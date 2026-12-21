package acmedns

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// googleDNS is Google Cloud DNS with a service account key (JWT bearer
// grant). A TXT record set holds every value; changes replace it.
type googleDNS struct {
	env     *env
	tokens  *tokenCache
	key     string
	sa      serviceAccount
	project string
}

type serviceAccount struct {
	Type        string `json:"type"`
	ProjectID   string `json:"project_id"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	key         *rsa.PrivateKey
}

// parseServiceAccount reads a service account JSON key; errors never
// include key material.
func parseServiceAccount(b []byte) (serviceAccount, error) {
	var sa serviceAccount
	if err := json.Unmarshal(b, &sa); err != nil {
		return sa, apiv1.NewError(apiv1.CodeInvalidArgument, "data.service_account_json is not a service account JSON key").WithField("data.service_account_json")
	}
	if sa.Type != "service_account" || sa.ClientEmail == "" || sa.PrivateKey == "" {
		return sa, apiv1.NewError(apiv1.CodeInvalidArgument, "data.service_account_json needs type service_account, client_email and private_key").
			WithField("data.service_account_json")
	}
	blk, _ := pem.Decode([]byte(sa.PrivateKey))
	if blk == nil {
		return sa, apiv1.NewError(apiv1.CodeInvalidArgument, "data.service_account_json private_key is not PEM").WithField("data.service_account_json")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		if k1, err1 := x509.ParsePKCS1PrivateKey(blk.Bytes); err1 == nil {
			k, err = k1, nil
		}
	}
	rk, ok := k.(*rsa.PrivateKey)
	if err != nil || !ok {
		return sa, apiv1.NewError(apiv1.CodeInvalidArgument, "data.service_account_json private_key is not an RSA key").WithField("data.service_account_json")
	}
	sa.key = rk
	return sa, nil
}

func gError(b []byte) string {
	var e struct {
		Error json.RawMessage `json:"error"`
		Desc  string          `json:"error_description"`
	}
	if json.Unmarshal(b, &e) != nil {
		return ""
	}
	var api struct{ Message, Status string }
	if json.Unmarshal(e.Error, &api) == nil && api.Message != "" {
		return strings.TrimSpace(api.Status + ": " + api.Message)
	}
	var code string
	_ = json.Unmarshal(e.Error, &code)
	return strings.TrimSpace(code + ": " + e.Desc)
}

const googleScope = "https://www.googleapis.com/auth/ndev.clouddns.readwrite"

func (g *googleDNS) token(ctx context.Context) (string, error) {
	if t, ok := g.tokens.get(g.key, g.env.now()); ok {
		return t, nil
	}
	now := g.env.now()
	b64 := base64.RawURLEncoding.EncodeToString
	head := b64([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iss": g.sa.ClientEmail, "scope": googleScope, "aud": g.env.ep.GoogleToken,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	unsigned := head + "." + b64(claims)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.sa.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {unsigned + "." + b64(sig)}}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if _, err := g.env.call(ctx, http.MethodPost, g.env.ep.GoogleToken, http.Header{"Content-Type": {"application/x-www-form-urlencoded"}},
		[]byte(form.Encode()), &out, gError); err != nil {
		return "", fmt.Errorf("google sign-in: %w", err)
	}
	if out.AccessToken == "" {
		return "", errors.New("google sign-in: no access token")
	}
	g.tokens.put(g.key, out.AccessToken, now.Add(time.Duration(max(out.ExpiresIn-120, 30))*time.Second))
	return out.AccessToken, nil
}

func (g *googleDNS) do(ctx context.Context, method, path string, body any, out any) error {
	tok, err := g.token(ctx)
	if err != nil {
		return err
	}
	hdr := http.Header{"Authorization": {"Bearer " + tok}}
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
		hdr.Set("Content-Type", "application/json")
	}
	if _, err := g.env.call(ctx, method, g.env.ep.GoogleDNS+"/projects/"+url.PathEscape(g.project)+path, hdr, b, out, gError); err != nil {
		return fmt.Errorf("google cloud dns: %w", err)
	}
	return nil
}

func (g *googleDNS) ZoneID(ctx context.Context, zone string) (string, error) {
	var out struct {
		ManagedZones []struct {
			Name, DNSName, Visibility string
		} `json:"managedZones"`
	}
	if err := g.do(ctx, http.MethodGet, "/managedZones?dnsName="+url.QueryEscape(fqdn(zone)), nil, &out); err != nil {
		return "", err
	}
	for _, z := range out.ManagedZones {
		if strings.EqualFold(z.DNSName, fqdn(zone)) && z.Visibility != "private" {
			return z.Name, nil
		}
	}
	return "", fmt.Errorf("google cloud dns: no public managed zone for %s in project %s", zone, g.project)
}

type gRRSet struct {
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	TTL     int      `json:"ttl"`
	RRDatas []string `json:"rrdatas"`
}

func (g *googleDNS) current(ctx context.Context, z zoneRef, name string) (*gRRSet, error) {
	return g.currentType(ctx, z, name, "TXT")
}

func (g *googleDNS) currentType(ctx context.Context, z zoneRef, name, typ string) (*gRRSet, error) {
	var out struct {
		RRSets []gRRSet `json:"rrsets"`
	}
	q := url.Values{"name": {fqdn(name)}, "type": {typ}}
	if err := g.do(ctx, http.MethodGet, "/managedZones/"+url.PathEscape(z.ID)+"/rrsets?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	for _, s := range out.RRSets {
		if strings.EqualFold(s.Name, fqdn(name)) && s.Type == typ {
			return &s, nil
		}
	}
	return nil, nil
}

// Records returns the values of name's typ record set.
func (g *googleDNS) Records(ctx context.Context, z zoneRef, name, typ string) ([]string, error) {
	cur, err := g.currentType(ctx, z, name, typ)
	if err != nil || cur == nil {
		return nil, err
	}
	return cur.RRDatas, nil
}

// SetRecords replaces name's typ record set in one change (deletion of
// the current set, addition of values; none when values is empty).
func (g *googleDNS) SetRecords(ctx context.Context, z zoneRef, name, typ string, values []string, ttl int) error {
	cur, err := g.currentType(ctx, z, name, typ)
	if err != nil {
		return err
	}
	var add *gRRSet
	if len(values) > 0 {
		add = &gRRSet{Name: fqdn(name), Type: typ, TTL: ttl, RRDatas: values}
	}
	if cur == nil && add == nil {
		return nil
	}
	return g.change(ctx, z, cur, add)
}

func (g *googleDNS) change(ctx context.Context, z zoneRef, del *gRRSet, add *gRRSet) error {
	body := map[string][]gRRSet{}
	if del != nil {
		body["deletions"] = []gRRSet{*del}
	}
	if add != nil {
		body["additions"] = []gRRSet{*add}
	}
	return g.do(ctx, http.MethodPost, "/managedZones/"+url.PathEscape(z.ID)+"/changes", body, nil)
}

func quoteAll(vs []string) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = quoteTXT(v)
	}
	return out
}

func (g *googleDNS) Add(ctx context.Context, z zoneRef, name string, values []string, ttl int) error {
	cur, err := g.current(ctx, z, name)
	if err != nil {
		return err
	}
	var have []string
	if cur != nil {
		for _, v := range cur.RRDatas {
			have = append(have, unquoteTXT(v))
		}
	}
	all := union(have, values)
	if cur != nil && len(all) == len(have) {
		return nil
	}
	return g.change(ctx, z, cur, &gRRSet{Name: fqdn(name), Type: "TXT", TTL: ttl, RRDatas: quoteAll(all)})
}

func (g *googleDNS) Remove(ctx context.Context, z zoneRef, name string, values []string) error {
	cur, err := g.current(ctx, z, name)
	if err != nil || cur == nil {
		return err
	}
	var have []string
	for _, v := range cur.RRDatas {
		have = append(have, unquoteTXT(v))
	}
	rest := minus(have, values)
	if len(rest) == len(have) {
		return nil
	}
	var add *gRRSet
	if len(rest) > 0 {
		add = &gRRSet{Name: cur.Name, Type: "TXT", TTL: cur.TTL, RRDatas: quoteAll(rest)}
	}
	return g.change(ctx, z, cur, add)
}

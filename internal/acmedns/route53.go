package acmedns

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// route53 is AWS Route 53 (REST/XML, Signature Version 4, us-east-1).
// A TXT record set holds every value; Add and Remove rewrite it and wait
// until the change is INSYNC.
type route53 struct {
	env          *env
	keys         awsKeys
	hostedZoneID string
}

type awsKeys struct{ AccessKeyID, SecretAccessKey, SessionToken string }

const r53Version = "/2013-04-01"

func r53Error(b []byte) string {
	var e struct {
		Error struct{ Code, Message string } `xml:"Error"`
	}
	if xml.Unmarshal(b, &e) != nil || e.Error.Code == "" {
		return ""
	}
	return e.Error.Code + ": " + e.Error.Message
}

func (r *route53) do(ctx context.Context, method, path string, q url.Values, body []byte, out any) error {
	u := r.env.ep.Route53 + r53Version + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequest(method, u, nil)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/xml")
	}
	signV4(req, body, r.keys, "us-east-1", "route53", r.env.now())
	b, err := r.env.call(ctx, method, u, req.Header, body, nil, r53Error)
	if err != nil {
		return fmt.Errorf("route53: %w", err)
	}
	if out != nil {
		if err := xml.Unmarshal(b, out); err != nil {
			return fmt.Errorf("route53: unexpected reply")
		}
	}
	return nil
}

func (r *route53) ZoneID(ctx context.Context, zone string) (string, error) {
	if r.hostedZoneID != "" {
		var out struct {
			HostedZone struct{ Id, Name string } `xml:"HostedZone"`
		}
		if err := r.do(ctx, http.MethodGet, "/hostedzone/"+r.hostedZoneID, nil, nil, &out); err != nil {
			return "", err
		}
		if !strings.EqualFold(strings.TrimSuffix(out.HostedZone.Name, "."), zone) {
			return "", fmt.Errorf("route53: hosted zone %s is %s, not %s", r.hostedZoneID, out.HostedZone.Name, zone)
		}
		return r.hostedZoneID, nil
	}
	var out struct {
		HostedZones []struct {
			Id, Name string
			Config   struct{ PrivateZone bool }
		} `xml:"HostedZones>HostedZone"`
	}
	if err := r.do(ctx, http.MethodGet, "/hostedzonesbyname", url.Values{"dnsname": {zone}, "maxitems": {"10"}}, nil, &out); err != nil {
		return "", err
	}
	for _, z := range out.HostedZones {
		if strings.EqualFold(strings.TrimSuffix(z.Name, "."), zone) && !z.Config.PrivateZone {
			return strings.TrimPrefix(z.Id, "/hostedzone/"), nil
		}
	}
	return "", fmt.Errorf("route53: no public hosted zone %s in this account", zone)
}

type r53Set struct {
	Name   string   `xml:"Name"`
	Type   string   `xml:"Type"`
	TTL    int      `xml:"TTL"`
	Values []string `xml:"ResourceRecords>ResourceRecord>Value"`
}

func (r *route53) current(ctx context.Context, z zoneRef, name string) (*r53Set, error) {
	return r.currentType(ctx, z, name, "TXT")
}

func (r *route53) currentType(ctx context.Context, z zoneRef, name, typ string) (*r53Set, error) {
	var out struct {
		Sets []r53Set `xml:"ResourceRecordSets>ResourceRecordSet"`
	}
	if err := r.do(ctx, http.MethodGet, "/hostedzone/"+z.ID+"/rrset", url.Values{"name": {fqdn(name)}, "type": {typ}, "maxitems": {"1"}}, nil, &out); err != nil {
		return nil, err
	}
	for _, s := range out.Sets {
		if strings.EqualFold(fqdn(s.Name), fqdn(name)) && s.Type == typ {
			return &s, nil
		}
	}
	return nil, nil
}

func (r *route53) change(ctx context.Context, z zoneRef, action string, set r53Set) error {
	typ, comment := set.Type, "Eridian managed zone DNS"
	if typ == "" || typ == "TXT" {
		typ, comment = "TXT", "Eridian ACME DNS-01"
	}
	var b strings.Builder
	b.WriteString(`<Change><Action>` + action + `</Action><ResourceRecordSet>`)
	b.WriteString("<Name>" + xmlText(fqdn(set.Name)) + "</Name><Type>" + typ + "</Type><TTL>" + strconv.Itoa(set.TTL) + "</TTL><ResourceRecords>")
	for _, v := range set.Values {
		b.WriteString("<ResourceRecord><Value>" + xmlText(v) + "</Value></ResourceRecord>")
	}
	b.WriteString("</ResourceRecords></ResourceRecordSet></Change>")
	return r.submit(ctx, z, comment, b.String())
}

// submit sends one change batch (changes: <Change> elements) and waits
// until Route 53 reports it INSYNC.
func (r *route53) submit(ctx context.Context, z zoneRef, comment, changes string) error {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ChangeResourceRecordSetsRequest xmlns="https://route53.amazonaws.com/doc/2013-04-01/">`)
	b.WriteString(`<ChangeBatch><Comment>` + xmlText(comment) + `</Comment><Changes>` + changes + `</Changes></ChangeBatch></ChangeResourceRecordSetsRequest>`)
	var out struct {
		ChangeInfo struct{ Id, Status string } `xml:"ChangeInfo"`
	}
	if err := r.do(ctx, http.MethodPost, "/hostedzone/"+z.ID+"/rrset/", nil, []byte(b.String()), &out); err != nil {
		return err
	}
	id := strings.TrimPrefix(out.ChangeInfo.Id, "/change/")
	for st := out.ChangeInfo.Status; st != "INSYNC"; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.env.poll):
		}
		var c struct {
			ChangeInfo struct{ Status string } `xml:"ChangeInfo"`
		}
		if err := r.do(ctx, http.MethodGet, "/change/"+id, nil, nil, &c); err != nil {
			return err
		}
		st = c.ChangeInfo.Status
	}
	return nil
}

func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// Records returns the values of name's typ record set.
func (r *route53) Records(ctx context.Context, z zoneRef, name, typ string) ([]string, error) {
	cur, err := r.currentType(ctx, z, name, typ)
	if err != nil || cur == nil {
		return nil, err
	}
	return cur.Values, nil
}

// SetRecords UPSERTs name's typ set with values, or DELETEs it (with its
// current values, as Route 53 requires) when values is empty.
func (r *route53) SetRecords(ctx context.Context, z zoneRef, name, typ string, values []string, ttl int) error {
	if len(values) == 0 {
		cur, err := r.currentType(ctx, z, name, typ)
		if err != nil || cur == nil {
			return err
		}
		return r.change(ctx, z, "DELETE", *cur)
	}
	return r.change(ctx, z, "UPSERT", r53Set{Name: name, Type: typ, TTL: ttl, Values: values})
}

func (r *route53) Add(ctx context.Context, z zoneRef, name string, values []string, ttl int) error {
	cur, err := r.current(ctx, z, name)
	if err != nil {
		return err
	}
	var have []string
	if cur != nil {
		for _, v := range cur.Values {
			have = append(have, unquoteTXT(v))
		}
	}
	all := union(have, values)
	if cur != nil && len(all) == len(have) {
		return nil
	}
	q := make([]string, len(all))
	for i, v := range all {
		q[i] = quoteTXT(v)
	}
	return r.change(ctx, z, "UPSERT", r53Set{Name: name, TTL: ttl, Values: q})
}

func (r *route53) Remove(ctx context.Context, z zoneRef, name string, values []string) error {
	cur, err := r.current(ctx, z, name)
	if err != nil || cur == nil {
		return err
	}
	var have []string
	for _, v := range cur.Values {
		have = append(have, unquoteTXT(v))
	}
	rest := minus(have, values)
	if len(rest) == len(have) {
		return nil
	}
	if len(rest) == 0 {
		return r.change(ctx, z, "DELETE", *cur)
	}
	q := make([]string, len(rest))
	for i, v := range rest {
		q[i] = quoteTXT(v)
	}
	return r.change(ctx, z, "UPSERT", r53Set{Name: name, TTL: cur.TTL, Values: q})
}

// ---- Signature Version 4 (header form) ----

func sha256Hex(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func hmacSHA256(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

func awsEscape(s string, path bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~', c == '/' && path:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// SigV4 returns the Authorization header value for req (headers host,
// content-type and x-amz-* signed). Exported for the test mock.
func SigV4(req *http.Request, body []byte, accessKey, secret, region, service string) string {
	hdrs := map[string]string{"host": req.URL.Host}
	for name, vs := range req.Header {
		ln := strings.ToLower(name)
		if ln == "content-type" || strings.HasPrefix(ln, "x-amz-") {
			hdrs[ln] = strings.Join(strings.Fields(strings.Join(vs, ",")), " ")
		}
	}
	names := make([]string, 0, len(hdrs))
	for n := range hdrs {
		names = append(names, n)
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, n := range names {
		ch.WriteString(n + ":" + hdrs[n] + "\n")
	}
	signed := strings.Join(names, ";")
	q := req.URL.Query()
	ks := make([]string, 0, len(q))
	for k := range q {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var qs []string
	for _, k := range ks {
		for _, v := range q[k] {
			qs = append(qs, awsEscape(k, false)+"="+awsEscape(v, false))
		}
	}
	path := req.URL.Path
	if path == "" {
		path = "/"
	}
	date := req.Header.Get("X-Amz-Date")
	creq := strings.Join([]string{req.Method, awsEscape(path, true), strings.Join(qs, "&"), ch.String(), signed, sha256Hex(body)}, "\n")
	scope := date[:8] + "/" + region + "/" + service + "/aws4_request"
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", date, scope, sha256Hex([]byte(creq))}, "\n")
	k := hmacSHA256([]byte("AWS4"+secret), date[:8])
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	k = hmacSHA256(k, "aws4_request")
	return "AWS4-HMAC-SHA256 Credential=" + accessKey + "/" + scope + ", SignedHeaders=" + signed + ", Signature=" + hex.EncodeToString(hmacSHA256(k, sts))
}

func signV4(req *http.Request, body []byte, k awsKeys, region, service string, now time.Time) {
	req.Header.Set("X-Amz-Date", now.UTC().Format("20060102T150405Z"))
	if k.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", k.SessionToken)
	}
	req.Header.Set("Authorization", SigV4(req, body, k.AccessKeyID, k.SecretAccessKey, region, service))
}

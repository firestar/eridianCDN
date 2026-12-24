package acmedns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Endpoints are the provider API base URLs (tests point them at mocks).
type Endpoints struct {
	Cloudflare  string // https://api.cloudflare.com/client/v4
	Route53     string // https://route53.amazonaws.com
	AzureLogin  string // https://login.microsoftonline.com
	AzureARM    string // https://management.azure.com
	GoogleToken string // https://oauth2.googleapis.com/token
	GoogleDNS   string // https://dns.googleapis.com/dns/v1
}

// DefaultEndpoints are the public provider APIs.
var DefaultEndpoints = Endpoints{
	Cloudflare:  "https://api.cloudflare.com/client/v4",
	Route53:     "https://route53.amazonaws.com",
	AzureLogin:  "https://login.microsoftonline.com",
	AzureARM:    "https://management.azure.com",
	GoogleToken: "https://oauth2.googleapis.com/token",
	GoogleDNS:   "https://dns.googleapis.com/dns/v1",
}

func (e Endpoints) withDefaults() Endpoints {
	d := DefaultEndpoints
	pick := func(v, def string) string {
		if v == "" {
			return def
		}
		return strings.TrimRight(v, "/")
	}
	return Endpoints{Cloudflare: pick(e.Cloudflare, d.Cloudflare), Route53: pick(e.Route53, d.Route53), AzureLogin: pick(e.AzureLogin, d.AzureLogin),
		AzureARM: pick(e.AzureARM, d.AzureARM), GoogleToken: pick(e.GoogleToken, d.GoogleToken), GoogleDNS: pick(e.GoogleDNS, d.GoogleDNS)}
}

// zoneRef is a zone and the provider's ID for it.
type zoneRef struct{ Name, ID string }

// zoneAPI changes TXT records in one provider account. Add keeps values
// already present (union); Remove deletes only the given values.
type zoneAPI interface {
	// ZoneID finds zone (and so proves the credential works).
	ZoneID(ctx context.Context, zone string) (string, error)
	Add(ctx context.Context, z zoneRef, name string, values []string, ttl int) error
	Remove(ctx context.Context, z zoneRef, name string, values []string) error
}

// addressAPI reads and replaces whole address record sets (A, AAAA) in
// one provider account (managed zone DNS records, v41). Records returns
// the values of name's typ set (none when it does not exist); SetRecords
// replaces the set with values (empty: delete the set).
type addressAPI interface {
	Records(ctx context.Context, z zoneRef, name, typ string) ([]string, error)
	SetRecords(ctx context.Context, z zoneRef, name, typ string, values []string, ttl int) error
}

// managedComment marks records Eridian created where the provider keeps
// a comment (Cloudflare) or a change comment (Route 53).
const managedComment = "eridian-managed"

// env is what adapters share.
type env struct {
	hc   *http.Client
	ep   Endpoints
	now  func() time.Time
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
	poll time.Duration
}

// apiError is a provider API failure; Message never carries secrets.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
}

func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// call sends a request and decodes a JSON reply into out (when set) and
// returns the raw body; msg extracts a provider error message. A rate
// limited request (HTTP 429) is sent again up to rateRetries times, after
// the Retry-After the provider asks for (at most maxRetryWait).
func (e *env) call(ctx context.Context, method, u string, hdr http.Header, body []byte, out any, msg func([]byte) string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		b, wait, err := e.callOnce(ctx, method, u, hdr, body, out, msg)
		if statusOf(err) != http.StatusTooManyRequests || attempt >= rateRetries {
			return b, err
		}
		if wait < 0 {
			wait = time.Duration(attempt+1) * 500 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return b, err
		case <-time.After(min(wait, maxRetryWait)):
		}
	}
}

// Rate limit retries of call.
const (
	rateRetries  = 3
	maxRetryWait = 10 * time.Second
)

// callOnce is one attempt of call; wait is the Retry-After of a 429
// (negative: none given).
func (e *env) callOnce(ctx context.Context, method, u string, hdr http.Header, body []byte, out any, msg func([]byte) string) ([]byte, time.Duration, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, -1, err
	}
	for k, vs := range hdr {
		req.Header[k] = vs
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		return nil, -1, fmt.Errorf("cannot reach %s: %w", req.URL.Host, unwrapURL(err))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		m := ""
		if msg != nil {
			m = msg(b)
		}
		wait := time.Duration(-1)
		if s, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && s >= 0 {
			wait = time.Duration(s) * time.Second
		}
		return b, wait, &apiError{Status: resp.StatusCode, Message: truncate(m, 300)}
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return b, -1, fmt.Errorf("unexpected reply from %s", req.URL.Host)
		}
	}
	return b, -1, nil
}

func unwrapURL(err error) error {
	type unwrapper interface{ Unwrap() error }
	if u, ok := err.(unwrapper); ok && u.Unwrap() != nil {
		return u.Unwrap()
	}
	return err
}

func truncate(s string, n int) string {
	s = strings.ToValidUTF8(strings.TrimSpace(s), "?")
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// relName is name relative to zone ("@" for the apex).
func relName(name, zone string) string {
	name, zone = strings.TrimSuffix(strings.ToLower(name), "."), strings.TrimSuffix(strings.ToLower(zone), ".")
	if name == zone {
		return "@"
	}
	return strings.TrimSuffix(name, "."+zone)
}

// quoteTXT quotes a TXT value for APIs that take presentation format.
func quoteTXT(v string) string { return `"` + v + `"` }

// unquoteTXT joins and unquotes presentation-format TXT strings.
func unquoteTXT(v string) string {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, `"`) {
		return v
	}
	var b strings.Builder
	for _, part := range strings.Split(v, `" "`) {
		b.WriteString(strings.Trim(part, `"`))
	}
	return b.String()
}

func union(have, add []string) []string {
	out := slices.Clone(have)
	for _, v := range add {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func minus(have, drop []string) []string {
	var out []string
	for _, v := range have {
		if !slices.Contains(drop, v) {
			out = append(out, v)
		}
	}
	return out
}

// tokenCache keeps OAuth tokens per credential until shortly before
// they expire.
type tokenCache struct {
	mu sync.Mutex
	m  map[string]cachedToken
}

type cachedToken struct {
	token string
	exp   time.Time
}

func (c *tokenCache) get(key string, now time.Time) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.m[key]
	if !ok || now.After(t.exp) {
		return "", false
	}
	return t.token, true
}

func (c *tokenCache) put(key, tok string, exp time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]cachedToken{}
	}
	c.m[key] = cachedToken{tok, exp}
}

func (c *tokenCache) drop(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.m {
		if strings.HasPrefix(k, prefix) {
			delete(c.m, k)
		}
	}
}

// newAPI builds the adapter of p with the credential data (as stored by
// prepareCredential).
func (s *Service) newAPI(p apiv1.DNSProvider, data map[string]string) (zoneAPI, error) {
	e := &s.env
	key := p.AuthRef + "/" + p.ID + "/"
	switch p.Kind {
	case apiv1.DNSCloudflare:
		return &cloudflare{env: e, token: data["api_token"]}, nil
	case apiv1.DNSRoute53:
		return &route53{env: e, keys: awsKeys{data["access_key_id"], data["secret_access_key"], data["session_token"]}, hostedZoneID: p.Settings.HostedZoneID}, nil
	case apiv1.DNSAzure:
		return &azureDNS{env: e, tokens: &s.tokens, key: key, tenant: data["tenant_id"], client: data["client_id"], secret: data["client_secret"],
			sub: p.Settings.SubscriptionID, rg: p.Settings.ResourceGroup}, nil
	case apiv1.DNSGoogle:
		sa, err := parseServiceAccount([]byte(data["service_account_json"]))
		if err != nil {
			return nil, err
		}
		proj := p.Settings.Project
		if proj == "" {
			proj = sa.ProjectID
		}
		if proj == "" {
			return nil, apiv1.NewError(apiv1.CodeFailedPrecondition, "set settings.project: the service account key names no project")
		}
		return &googleDNS{env: e, tokens: &s.tokens, key: key, sa: sa, project: proj}, nil
	case apiv1.DNSRFC2136:
		sec, err := decodeTSIGSecret(data["tsig_secret"])
		if err != nil {
			return nil, err
		}
		return &rfc2136{env: e, server: p.Settings.Server, keyName: p.Settings.TSIGKeyName, alg: p.Settings.TSIGAlgorithm, secret: sec}, nil
	}
	return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown DNS provider kind %q", p.Kind)
}

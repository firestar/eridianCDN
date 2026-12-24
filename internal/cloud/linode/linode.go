// Package linode is the Akamai Linode provisioning adapter (card B4,
// contract v49, docs/budget-clouds-contract.md). It speaks the Linode API
// v4 (https://api.linode.com/v4) through the shared restapi client with a
// personal access token: core regions with the Linodes, Metadata and Cloud
// Firewall capabilities, every Linode type with its included disk, its
// monthly transfer and its region-specific price, plan availability per
// region (sold-out plans are listed disabled), the public and private
// images that support cloud-init, and servers created with:
//
//   - a Cloud Firewall of their own (label eridian-<token hash>, inbound
//     policy DROP) attached in the create request itself, so the server is
//     never reachable unfiltered: firewall_id for legacy configuration
//     interfaces, interfaces[].firewall_id for Linode Interfaces. A Linode
//     can have only one enabled firewall, so the nameserver switch is
//     followed by changing that firewall's rules, and the firewall is
//     deleted with its server (lifetime deleted_with_server);
//   - first-boot data through the Metadata service (metadata.user_data,
//     base64, at most 65535 bytes encoded): cloud.LinuxUserData with the
//     controller-made SSH host key, prefixed with a line locking root's
//     password;
//   - a random root password the API requires a credential for (root_pass,
//     11-128 characters): generated per request, never stored, logged or
//     returned, and locked by the first-boot data;
//   - the tag eridian-t-<token hash> that Find looks up before every
//     create (the API has no idempotency key).
//
// Every call may be retried; see Create for what the provider really
// guarantees. Tests run against linodemock; this package never creates
// anything by itself.
package linode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// DefaultBaseURL is the Linode API v4 root.
const DefaultBaseURL = "https://api.linode.com/v4"

// Options configures the adapter. Zero values are production defaults.
type Options struct {
	Logger *slog.Logger
	// BaseURL is the API root (tests: a linodemock server).
	BaseURL string
	// HTTPClient is the transport (nil: a default client). Redirects are
	// always refused by restapi.
	HTTPClient *http.Client
	// Retries and Backoff of restapi (0: its defaults; Retries -1: none).
	Retries int
	Backoff time.Duration
	// Sleep waits between restapi retries (tests).
	Sleep func(ctx context.Context, d time.Duration) error
}

// Provider is the Akamai Linode adapter.
type Provider struct {
	opts Options
	log  *slog.Logger

	mu sync.Mutex
	// creating serializes Create (and Delete) per token hash, so
	// concurrent calls in this controller never create two servers.
	creating map[string]*sync.Mutex
	// generation remembers the interface generation that worked per
	// credential (legacy_config or linode).
	generation map[string]string
}

var (
	_ cloud.Provider           = (*Provider)(nil)
	_ cloud.RegionalProvider   = (*Provider)(nil)
	_ cloud.FirewallPlanner    = (*Provider)(nil)
	_ cloud.NameserverFirewall = (*Provider)(nil)
)

// New returns the adapter.
func New(opts Options) *Provider {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.BaseURL == "" {
		opts.BaseURL = DefaultBaseURL
	}
	return &Provider{opts: opts, log: opts.Logger, creating: map[string]*sync.Mutex{}, generation: map[string]string{}}
}

// Name implements cloud.Provider.
func (p *Provider) Name() apiv1.CloudProvider { return apiv1.CloudLinode }

// Token scopes (personal access token scopes) the adapter needs:
// linodes and firewalls are created, changed and deleted; images are read
// (private images, and the authenticated image list). Regions, types and
// availability are public.
const (
	ScopeLinodes   = "linodes:read_write"
	ScopeFirewalls = "firewall:read_write"
	ScopeImages    = "images:read_only"
)

// RequiredScopes are the smallest token scopes provisioning needs (the
// setup guide's list; card B6's permissions fixture).
func RequiredScopes() []string { return []string{ScopeLinodes, ScopeFirewalls, ScopeImages} }

// RequiredPermissions is RequiredScopes (the name the shared guide test
// uses for every adapter).
func RequiredPermissions() []string { return RequiredScopes() }

// RequiredGrants are the global grants a restricted Linode user needs
// (GET /profile/grants), besides read_write access to the Linodes and
// firewalls Eridian creates (granted automatically to their creator).
func RequiredGrants() []string { return []string{"add_linodes", "add_firewalls"} }

// account is a parsed credential.
type account struct {
	token string
	ref   string
	key   string // hash of the token (caches and locks)
}

func (p *Provider) account(cred cloud.Credential) (*account, error) {
	s := apiv1.NewCloudTokenSecret(apiv1.CloudLinode)
	dec := json.NewDecoder(strings.NewReader(string(cred.Data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(s); err != nil {
		return nil, cloud.CredentialError(apiv1.CloudLinode, cred.Ref, "", "the credential is not {\"api_token\": \"…\"} JSON")
	}
	if err := s.Validate(); err != nil {
		return nil, cloud.CredentialError(apiv1.CloudLinode, cred.Ref, "api_token", "api_token must be a Linode personal access token (64 hex digits)")
	}
	h := sha256.Sum256([]byte(s.APIToken))
	return &account{token: s.APIToken, ref: cred.Ref, key: hex.EncodeToString(h[:8])}, nil
}

// ctxKey carries per-request extras through restapi's Auth hook and the
// transport: the X-Filter header to send and where to put the scopes
// header of the answer.
type ctxKey int

const (
	filterKey ctxKey = iota
	scopesKey
)

func withFilter(ctx context.Context, f map[string]any) context.Context {
	b, _ := json.Marshal(f)
	return context.WithValue(ctx, filterKey, string(b))
}

// scopeHolder receives X-OAuth-Scopes of answers made with its context.
type scopeHolder struct {
	mu   sync.Mutex
	seen bool
	v    string
}

func withScopes(ctx context.Context, h *scopeHolder) context.Context {
	return context.WithValue(ctx, scopesKey, h)
}

// headerTransport records the scopes header for requests that ask.
type headerTransport struct{ base http.RoundTripper }

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err == nil {
		if h, ok := r.Context().Value(scopesKey).(*scopeHolder); ok {
			if v, present := resp.Header["X-Oauth-Scopes"]; present {
				h.mu.Lock()
				h.seen, h.v = true, strings.Join(v, " ")
				h.mu.Unlock()
			}
		}
	}
	return resp, err
}

// client returns a restapi client for a; extra are more secrets to keep
// out of errors (root password, user data).
func (p *Provider) client(a *account, extra ...string) (*restapi.Client, error) {
	hc := &http.Client{}
	if p.opts.HTTPClient != nil {
		cp := *p.opts.HTTPClient
		hc = &cp
	}
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = headerTransport{base: base}
	c, err := restapi.New(restapi.Options{Provider: apiv1.CloudLinode, BaseURL: p.opts.BaseURL, Secrets: append([]string{a.token}, extra...),
		HTTPClient: hc, Retries: p.opts.Retries, Backoff: p.opts.Backoff, Sleep: p.opts.Sleep,
		Auth: func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+a.token)
			if f, ok := r.Context().Value(filterKey).(string); ok && f != "" {
				r.Header.Set("X-Filter", f)
			}
		}})
	if err != nil {
		return nil, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "linode: "+err.Error()))
	}
	return c, nil
}

// tokenHash is the 20 hex digits derived from an idempotency token that
// name the server's tag and firewall.
func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:10])
}

// TokenTag is the tag of the server created for token.
func TokenTag(token string) string { return "eridian-t-" + tokenHash(token) }

// FirewallLabel is the label of the firewall of the server created for
// token (Cloud Firewall labels: 3-32 characters, unique per account).
func FirewallLabel(token string) string { return "eridian-" + tokenHash(token) }

// linodeTag marks a firewall with the server it belongs to.
func linodeTag(id int) string { return "eridian-linode-" + itoa(id) }

// lockToken returns the per-token mutex of a's token.
func (p *Provider) lockToken(a *account, token string) func() {
	k := a.key + "|" + tokenHash(token)
	p.mu.Lock()
	m, ok := p.creating[k]
	if !ok {
		m = &sync.Mutex{}
		p.creating[k] = m
	}
	p.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// page is the Linode list envelope.
type page[T any] struct {
	Data  []T `json:"data"`
	Page  int `json:"page"`
	Pages int `json:"pages"`
}

// list fetches every page of path (page_size 500, the maximum).
func list[T any](ctx context.Context, c *restapi.Client, path string) ([]T, error) {
	var out []T
	err := restapi.Pages(ctx, 0, func(ctx context.Context, n int) (bool, error) {
		var pg page[T]
		q := map[string][]string{"page": {itoa(n)}, "page_size": {"500"}}
		if err := c.Do(ctx, http.MethodGet, path, q, nil, &pg); err != nil {
			return false, err
		}
		out = append(out, pg.Data...)
		return pg.Pages > n, nil
	})
	return out, err
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func invalid(field, format string, a ...any) error {
	return cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, "linode: "+format, a...).WithField(field))
}

// Package hetzner is the Hetzner Cloud adapter (card B1, contract v49,
// docs/budget-clouds-contract.md). It provisions Linux servers through the
// Hetzner Cloud API (https://api.hetzner.cloud/v1) with one project API
// token (Read & Write), using internal/cloud/restapi for every call.
//
// Provider facts the adapter relies on, checked against the official
// OpenAPI spec https://docs.hetzner.cloud/cloud.spec.json on 2026-12-24
// (docs/evidence/b1-hetzner/README.md lists each with the spec text):
//
//   - a token is bound to one project; tokens are Read or Read & Write for
//     the whole project (no finer scopes);
//   - server names are unique per project (POST /servers answers 409
//     uniqueness_error for a taken name): the adapter names servers after
//     the idempotency token, so the project itself refuses a second server
//     for one token, also for concurrent calls;
//   - labels: keys/values up to 63 characters [a-zA-Z0-9._-]; the label
//     eridian-token is looked up (label_selector) before every create;
//   - firewalls can be given at create (applied to the public interface)
//     and report applied|pending per server; servers are created powered
//     off (start_after_create false) and powered on only once every
//     firewall reports applied, so a server is never reachable unfiltered;
//     a firewall without an inbound rule drops all inbound traffic, IPv4
//     and IPv6;
//   - prices are in the currency of the project owner's account
//     (GET /pricing currency), net and gross; the adapter uses net and the
//     currency the API reports, and adds the primary IPv4/IPv6 price of the
//     location (primary IPs are billed separately, hourly);
//   - user data is limited to 32 KiB;
//   - project limits are not readable over the API: exceeding one fails the
//     create with 403 resource_limit_exceeded;
//   - server types carry per-location availability and deprecation.
package hetzner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// DefaultBaseURL is the Hetzner Cloud API root.
const DefaultBaseURL = "https://api.hetzner.cloud/v1"

// UserDataLimit is the documented cloud-init user data limit (32 KiB).
const UserDataLimit = 32 << 10

// Labels the adapter sets and reads.
const (
	// TokenLabel carries the idempotency token on servers.
	TokenLabel = "eridian-token"
	// HeldLabel marks a server created powered off whose firewalls were
	// not yet confirmed applied; the adapter powers it on and removes the
	// label once they are.
	HeldLabel = "eridian-held"
	// ManagedLabel marks firewalls and the SSH key Eridian created.
	ManagedLabel = "eridian-managed"
	// PurposeLabel names a managed firewall's purpose.
	PurposeLabel = "eridian-firewall"
	// ImageLabel marks snapshots with Eridian preinstalled.
	ImageLabel = "eridian-image"
)

// NoLoginKeyName is the project SSH key every server is created with: a
// public key whose private key was discarded when it was made, so no one
// can log in with it and Hetzner does not generate a root password (it does
// when a server is created without SSH keys).
const NoLoginKeyName = "eridian-no-root-login"

// Options configures the adapter. Zero values are production defaults.
type Options struct {
	Logger *slog.Logger
	// BaseURL is the API root (tests: a mock on loopback).
	BaseURL string
	// HTTPClient is the transport (nil: a default client).
	HTTPClient *http.Client
	// Retries/Backoff tune restapi (0: its defaults).
	Retries int
	Backoff time.Duration
	// ActionTimeout bounds waiting for a create/delete action inside one
	// call (default 40s, below the engine's call timeout); ActionPoll is
	// the pause between action polls (default 1s).
	ActionTimeout time.Duration
	ActionPoll    time.Duration
	// CacheTTL caches managed firewall and SSH key IDs (default 10m).
	CacheTTL time.Duration
	Now      func() time.Time
	Sleep    func(ctx context.Context, d time.Duration) error
}

// Provider is the Hetzner Cloud adapter.
type Provider struct {
	opts Options
	log  *slog.Logger

	mu      sync.Mutex
	clients map[string]*restapi.Client // by credential hash
	cache   map[string]cached          // credential hash|object -> id
}

type cached struct {
	id    int64
	until time.Time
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
	if opts.ActionTimeout <= 0 {
		opts.ActionTimeout = 40 * time.Second
	}
	if opts.ActionPoll <= 0 {
		opts.ActionPoll = time.Second
	}
	if opts.CacheTTL <= 0 {
		opts.CacheTTL = 10 * time.Minute
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Provider{opts: opts, log: opts.Logger, clients: map[string]*restapi.Client{}, cache: map[string]cached{}}
}

// Name implements cloud.Provider.
func (p *Provider) Name() apiv1.CloudProvider { return apiv1.CloudHetzner }

// RequiredPermissions is what the token needs: Hetzner Cloud tokens are
// either Read or Read & Write for the whole project; provisioning needs
// Read & Write. The console guide lists exactly this.
func RequiredPermissions() []string { return []string{PermissionReadWrite} }

// PermissionReadWrite is the token permission the adapter needs.
const PermissionReadWrite = "Read & Write"

// account is a parsed credential with its client.
type account struct {
	c   *restapi.Client
	ck  string // credential hash (cache key)
	ref string
	fp  string // public token fingerprint (sha256 prefix), never the token
}

var tokenRe = regexp.MustCompile(`^[A-Za-z0-9]{64}$`)

func credKey(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// account parses cred ({"api_token": "..."}, the stored data of kind
// cloud.hetzner) and returns its client.
func (p *Provider) account(cred cloud.Credential) (*account, error) {
	var sec struct {
		APIToken string `json:"api_token"`
	}
	if err := json.Unmarshal(cred.Data, &sec); err != nil {
		return nil, cloud.CredentialError(apiv1.CloudHetzner, cred.Ref, "api_token", "not a Hetzner Cloud credential ({\"api_token\": \"...\"})")
	}
	tok := strings.TrimSpace(sec.APIToken)
	if !tokenRe.MatchString(tok) {
		return nil, cloud.CredentialError(apiv1.CloudHetzner, cred.Ref, "api_token",
			"api_token must be a Hetzner Cloud API token: 64 letters and digits (project > Security > API tokens, Read & Write)")
	}
	ck := credKey([]byte(tok))
	p.mu.Lock()
	c, ok := p.clients[ck]
	p.mu.Unlock()
	if !ok {
		var err error
		c, err = restapi.New(restapi.Options{Provider: apiv1.CloudHetzner, BaseURL: p.opts.BaseURL, Token: tok,
			HTTPClient: p.opts.HTTPClient, Retries: p.opts.Retries, Backoff: p.opts.Backoff, Sleep: p.opts.Sleep})
		if err != nil {
			return nil, cloud.Permanent(apiv1.Wrap(apiv1.CodeInternal, err, "hetzner API client"))
		}
		p.mu.Lock()
		p.clients[ck] = c
		p.mu.Unlock()
	}
	return &account{c: c, ck: ck, ref: cred.Ref, fp: "sha256:" + ck[:12]}, nil
}

// ---- errors ----

// hcode is the Hetzner error code of err ("" when none): restapi renders
// Hetzner error bodies as "<code>: <message>".
func hcode(err error) string {
	e, ok := restapi.AsError(err)
	if !ok {
		return ""
	}
	code, _, found := strings.Cut(e.Message, ": ")
	if !found || strings.ContainsAny(code, " ") {
		return ""
	}
	return code
}

// classify maps an API failure to the apiv1 error the engine acts on:
// permanent when retrying cannot help, with a message saying what to do.
// Messages come from restapi, which removed the token.
func classify(err error) error {
	if err == nil {
		return nil
	}
	e, ok := restapi.AsError(err)
	if !ok {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return apiv1.NewError(apiv1.CodeUnavailable, "hetzner API: "+err.Error())
		}
		return err
	}
	msg := e.Error()
	perm := func(code apiv1.Code, hint string) error {
		return cloud.Permanent(apiv1.NewError(code, msg+": "+hint).WithDetail("hetzner_code", hcode(err)))
	}
	retry := func(code apiv1.Code, hint string) error {
		return apiv1.NewError(code, msg+": "+hint).WithDetail("hetzner_code", hcode(err))
	}
	switch c := hcode(err); {
	case e.Status == http.StatusUnauthorized:
		return perm(apiv1.CodeFailedPrecondition, "the API token was rejected; create a new Read & Write token in the Hetzner Console (project > Security > API tokens) and update the credential")
	case c == "forbidden":
		return perm(apiv1.CodePermissionDenied, "the token may not do this; it must be a Read & Write token of the project")
	case c == "resource_limit_exceeded":
		return perm(apiv1.CodeResourceExhausted, "a project limit is reached (Hetzner does not report limits over the API); delete unused resources or ask Hetzner to raise the limit (Console > project > Limits)")
	case c == "resource_unavailable":
		return perm(apiv1.CodeResourceExhausted, "the server type is not available for order in this location right now (sold out); pick another size or location")
	case c == "maintenance":
		return retry(apiv1.CodeUnavailable, "Hetzner maintenance; retrying")
	case c == "rate_limit_exceeded" || e.Status == http.StatusTooManyRequests:
		return retry(apiv1.CodeResourceExhausted, "the project's API rate limit (3600 requests per hour by default) is exhausted; retrying later")
	case c == "conflict" || c == "locked" || e.Status == http.StatusLocked:
		return retry(apiv1.CodeUnavailable, "the resource is busy; retrying")
	case c == "placement_error":
		return retry(apiv1.CodeUnavailable, "Hetzner could not place the server; retrying")
	case c == "uniqueness_error":
		return perm(apiv1.CodeConflict, "the name is already used in the project")
	case c == "invalid_input" || c == "json_error":
		return perm(apiv1.CodeInvalidArgument, "Hetzner refused the request")
	}
	return e.API()
}

func invalid(field, format string, a ...any) error {
	return cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, format, a...).WithField(field))
}

// ---- small helpers ----

func (p *Provider) cached(a *account, key string) (int64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.cache[a.ck+"|"+key]
	if !ok || !p.opts.Now().Before(c.until) {
		return 0, false
	}
	return c.id, true
}

func (p *Provider) remember(a *account, key string, id int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cache[a.ck+"|"+key] = cached{id: id, until: p.opts.Now().Add(p.opts.CacheTTL)}
}

func (p *Provider) forget(a *account, key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cache, a.ck+"|"+key)
}

func (p *Provider) sleep(ctx context.Context, d time.Duration) error {
	if p.opts.Sleep != nil {
		return p.opts.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// labelValue fits s into a Hetzner label value: at most 63 characters of
// [a-zA-Z0-9._-], starting and ending alphanumeric.
func labelValue(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() == 63 {
			break
		}
	}
	return strings.Trim(b.String(), "-_.")
}

// labelKey fits s into a label key name (same rules, not empty).
func labelKey(s string) string {
	k := labelValue(s)
	if k == "" {
		k = "x"
	}
	return k
}

var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// serverName derives the server name (an RFC 1123 hostname label, unique
// per project) from the idempotency token ("cprv_<id>-<index>[-g<gen>]" ->
// "cprv-<id>-<index>[-g<gen>]"); long tokens are shortened with a hash.
func serverName(token string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(token) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	n := strings.Trim(b.String(), "-")
	for strings.Contains(n, "--") {
		n = strings.ReplaceAll(n, "--", "-")
	}
	if n == "" {
		return ""
	}
	if len(n) > 63 || !nameRe.MatchString(n) {
		h := sha256.Sum256([]byte(token))
		n = strings.TrimRight(n[:min(len(n), 50)], "-") + "-" + hex.EncodeToString(h[:6])
	}
	return n
}

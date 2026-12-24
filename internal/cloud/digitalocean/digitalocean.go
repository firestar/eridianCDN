// Package digitalocean is the DigitalOcean provisioning adapter (card B2,
// contract v49, docs/budget-clouds-contract.md). It speaks the DigitalOcean
// API v2 (https://api.digitalocean.com/v2) with one personal access token
// through the shared client internal/cloud/restapi (no redirects, retries,
// redaction). It creates Linux Droplets only, with:
//
//   - plan-sized disks and included transfer per size, USD list prices from
//     GET /v2/sizes (catalog prices included, no separate price call);
//   - Eridian's cloud firewalls bound to tags (eridian-node for the
//     controller's SSH and node control access, one per role port, web and
//     nameserver); the firewalls and their tags are made before the Droplet
//     and the Droplet is created carrying the tags, so it is never created
//     outside them (see firewall.go for what DigitalOcean guarantees);
//   - an SSH key nobody holds (eridian-no-password-login) so DigitalOcean
//     sets no root password and mails none;
//   - the controller-made SSH host key in the first-boot data (host key
//     mode generated: DigitalOcean has no API to read the console).
//
// DigitalOcean has no idempotency key for Droplet creation. Create tags the
// Droplet with eridian-token:<token>, looks it up by that tag (and by
// name) before creating, serializes calls for one token inside the
// adapter, and removes any duplicate it finds after creating, keeping the
// oldest. Tests run against digitaloceanmock; nothing here creates anything
// by itself.
package digitalocean

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// DefaultBaseURL is the API root.
const DefaultBaseURL = "https://api.digitalocean.com/v2"

// Tags and names the adapter manages.
const (
	// TokenTagPrefix + token tags the Droplet created with an idempotency
	// token (Find/Create).
	TokenTagPrefix = "eridian-token:"
	// NodeTag is on every Eridian Droplet; the controller access firewall
	// (eridian-control) is bound to it.
	NodeTag = "eridian-node"
	// WebTag opens 80/443 (edges that asked for it); DNSTag opens UDP and
	// TCP 53 while the server's nameserver switch is on.
	WebTag = "eridian-web"
	DNSTag = "eridian-dns"
	// ImageTag marks the account's own images with Eridian preinstalled.
	ImageTag = "eridian-image"
	// LockoutKeyName is the SSH key whose private half is thrown away when
	// it is made: attached to every Droplet so DigitalOcean sets (and
	// mails) no root password.
	LockoutKeyName = "eridian-no-password-login"
	// MaxUserData is DigitalOcean's user data limit ("may not exceed 64
	// KiB", droplet_create.yml).
	MaxUserData = 64 << 10
)

// requiredScopes is the smallest set of custom scopes the adapter needs,
// each from the "security" of the endpoints it calls (DigitalOcean OpenAPI
// specification, checked 2026-12-24):
//
//	account:read    GET  /v2/account (access check, droplet limit)
//	regions:read    GET  /v2/regions
//	sizes:read      GET  /v2/sizes
//	image:read      GET  /v2/images, /v2/images/{id}; droplet create "image"
//	vpc:read        GET  /v2/vpcs; droplet create "vpc_uuid"
//	ssh_key:read    GET  /v2/account/keys; droplet create "ssh_keys"
//	ssh_key:create  POST /v2/account/keys (the no-password key, once)
//	tag:read        firewall "tags" (Requires tag:read)
//	tag:create      POST /v2/tags; droplet create "tags"
//	tag:delete      DELETE /v2/tags/{tag} (the server's token tag on delete)
//	firewall:read   GET  /v2/firewalls
//	firewall:create POST /v2/firewalls
//	firewall:update PUT  /v2/firewalls/{id} (controller access follows the egress addresses)
//	droplet:read    GET  /v2/droplets, /v2/droplets/{id}
//	droplet:create  POST /v2/droplets
//	droplet:delete  DELETE /v2/droplets/{id}
var requiredScopes = []string{
	"account:read", "regions:read", "sizes:read", "image:read", "vpc:read",
	"ssh_key:read", "ssh_key:create",
	"tag:read", "tag:create", "tag:delete",
	"firewall:read", "firewall:create", "firewall:update",
	"droplet:read", "droplet:create", "droplet:delete",
}

// optionalScopes are needed only by nameserver servers: tagging an
// existing Droplet (POST/DELETE /v2/tags/{tag}/resources needs tag:create
// or tag:delete and droplet:update) and telling whether its address is a
// reserved IP (GET /v2/reserved_ips).
var optionalScopes = []string{"droplet:update", "reserved_ip:read"}

// RequiredScopes lists the token scopes the adapter needs (console guide
// web/src/cloud/guides/digitalocean.ts lists exactly these).
func RequiredScopes() []string { return append([]string(nil), requiredScopes...) }

// OptionalScopes lists scopes only nameserver servers need.
func OptionalScopes() []string { return append([]string(nil), optionalScopes...) }

// Options configures the adapter. Zero values are production defaults.
type Options struct {
	Logger *slog.Logger
	// BaseURL is the API root (default DefaultBaseURL; tests: a mock).
	BaseURL string
	// HTTPClient is the transport (nil: a default client).
	HTTPClient *http.Client
	// Retries, Backoff and Sleep are passed to restapi (tests).
	Retries int
	Backoff time.Duration
	Sleep   func(ctx context.Context, d time.Duration) error
	// FirewallTTL remembers firewalls checked or made (default 10m).
	FirewallTTL time.Duration
	Now         func() time.Time
}

// Provider is the DigitalOcean adapter.
type Provider struct {
	opts Options
	log  *slog.Logger

	mu sync.Mutex
	// setup serializes the team-wide check-then-create steps (firewalls,
	// tags, the no-password key) so concurrent Creates for different tokens
	// never make two firewalls of one name: a duplicate eridian-control
	// would keep old egress addresses open after the first is updated.
	setup     sync.Mutex
	clients   map[string]*restapi.Client // by credential hash
	creates   map[string]*sync.Mutex     // credential|token: one Create at a time
	firewalls map[string]time.Time       // credential|name|hash -> until
	lockout   map[string]int             // credential -> key ID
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
	if opts.FirewallTTL <= 0 {
		opts.FirewallTTL = 10 * time.Minute
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Provider{opts: opts, log: opts.Logger, clients: map[string]*restapi.Client{}, creates: map[string]*sync.Mutex{},
		firewalls: map[string]time.Time{}, lockout: map[string]int{}}
}

func (p *Provider) Name() apiv1.CloudProvider { return apiv1.CloudDigitalOcean }

// account is a parsed credential.
type account struct {
	c   *restapi.Client
	ck  string // credential hash
	ref string
}

func credKey(cred cloud.Credential) string {
	h := sha256.Sum256(cred.Data)
	return hex.EncodeToString(h[:])
}

// account parses the credential ({"api_token": "..."}, the stored secret
// and credential file format) and returns its client.
func (p *Provider) account(cred cloud.Credential) (*account, error) {
	ck := credKey(cred)
	p.mu.Lock()
	c, ok := p.clients[ck]
	p.mu.Unlock()
	if ok {
		return &account{c: c, ck: ck, ref: cred.Ref}, nil
	}
	sec := apiv1.NewCloudTokenSecret(apiv1.CloudDigitalOcean)
	dec := jsonDecoder(cred.Data)
	if err := dec.Decode(sec); err != nil {
		return nil, cloud.CredentialError(apiv1.CloudDigitalOcean, cred.Ref, "api_token", `not a token credential ({"api_token": "dop_v1_..."})`)
	}
	if err := sec.Validate(); err != nil {
		return nil, cloud.CredentialError(apiv1.CloudDigitalOcean, cred.Ref, "api_token",
			"must be a DigitalOcean personal access token (dop_v1_ followed by 64 hex digits)")
	}
	c, err := restapi.New(restapi.Options{Provider: apiv1.CloudDigitalOcean, BaseURL: p.opts.BaseURL, Token: sec.APIToken,
		HTTPClient: p.opts.HTTPClient, Retries: p.opts.Retries, Backoff: p.opts.Backoff, Sleep: p.opts.Sleep})
	if err != nil {
		return nil, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "digitalocean: "+err.Error()))
	}
	p.mu.Lock()
	p.clients[ck] = c
	p.mu.Unlock()
	return &account{c: c, ck: ck, ref: cred.Ref}, nil
}

// ---- errors ----

// Error reasons (apiv1.Error detail "reason").
const (
	ReasonTokenRejected = "token_rejected"
	ReasonMissingScope  = "missing_scope"
	ReasonDropletLimit  = "droplet_limit"
	ReasonSizeSoldOut   = "size_unavailable"
	ReasonRateLimited   = "rate_limited"
)

// classify turns a restapi error into the adapter's error: a bad token, a
// missing scope, the droplet limit and a sold-out size are permanent with
// text saying what to do; rate limits and server errors are retryable.
// The token never appears (restapi redacts it).
func classify(err error) error {
	if err == nil {
		return nil
	}
	e, ok := restapi.AsError(err)
	if !ok {
		var ae *apiv1.Error
		if errors.As(err, &ae) {
			return err
		}
		return apiv1.NewError(apiv1.CodeUnavailable, "digitalocean: "+err.Error())
	}
	msg := strings.ToLower(e.Message)
	what := e.Method + " " + e.Path
	switch {
	case e.Status == http.StatusUnauthorized:
		return cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"digitalocean: the API token was rejected (%s: %s); it may be expired, revoked or mistyped: create a new token under API > Tokens and update the credential",
			what, e.Message).WithDetail("reason", ReasonTokenRejected).WithDetail("http_status", "401"))
	case e.Status == http.StatusForbidden:
		return cloud.Permanent(apiv1.Errorf(apiv1.CodePermissionDenied,
			"digitalocean: the API token lacks the scope for %s (%s); give it the scopes listed in the setup guide", what, e.Message).
			WithDetail("reason", ReasonMissingScope).WithDetail("http_status", "403"))
	case e.Status == http.StatusUnprocessableEntity && strings.Contains(msg, "droplet limit"):
		return cloud.Permanent(apiv1.Errorf(apiv1.CodeResourceExhausted,
			"digitalocean: the team's droplet limit is reached (%s); delete Droplets or ask DigitalOcean to raise the limit", e.Message).
			WithDetail("reason", ReasonDropletLimit).WithDetail("http_status", "422"))
	case e.Status == http.StatusUnprocessableEntity && strings.Contains(msg, "size") &&
		(strings.Contains(msg, "not available") || strings.Contains(msg, "unavailable") || strings.Contains(msg, "sold out")):
		return cloud.Permanent(apiv1.Errorf(apiv1.CodeResourceExhausted,
			"digitalocean: the size is not available in this region right now (%s); pick another size or region", e.Message).
			WithDetail("reason", ReasonSizeSoldOut).WithDetail("http_status", "422"))
	case e.Status == http.StatusTooManyRequests:
		return apiv1.Errorf(apiv1.CodeResourceExhausted,
			"digitalocean: API rate limit reached (%s; 5,000 requests an hour and 250 a minute per team); retrying", what).
			WithDetail("reason", ReasonRateLimited).WithDetail("http_status", "429")
	}
	return e.API()
}

func invalid(field, format string, a ...any) error {
	return cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, format, a...).WithField(field))
}

// ---- paging ----

type links struct {
	Pages struct {
		Next string `json:"next"`
	} `json:"pages"`
}

// list fetches every page of path, calling each(page body).
func list[T any](ctx context.Context, a *account, path string, q url.Values, key func(*T) *links, each func(*T)) error {
	return restapi.Pages(ctx, 0, func(ctx context.Context, page int) (bool, error) {
		qq := url.Values{}
		for k, v := range q {
			qq[k] = v
		}
		qq.Set("per_page", "200")
		qq.Set("page", itoa(page))
		var out T
		if err := a.c.Do(ctx, http.MethodGet, path, qq, nil, &out); err != nil {
			return false, err
		}
		each(&out)
		return key(&out).Pages.Next != "", nil
	})
}

// ---- access check ----

type doAccount struct {
	Account struct {
		UUID         string `json:"uuid"`
		DropletLimit int    `json:"droplet_limit"`
		Status       string `json:"status"`
		StatusMsg    string `json:"status_message"`
		Team         *struct {
			UUID string `json:"uuid"`
			Name string `json:"name"`
		} `json:"team"`
	} `json:"account"`
}

// probe is one scope check.
type probe struct {
	scope  string
	method string
	path   string
	q      url.Values
	body   any
	// write probes send a request DigitalOcean must refuse for another
	// reason (an empty body, an ID that cannot exist): 403 proves the
	// scope missing; any other answer is not documented proof that it is
	// granted, so the scope is reported unverified.
	write bool
}

var nilUUID = "00000000-0000-0000-0000-000000000000"

func probes() []probe {
	one := url.Values{"per_page": {"1"}}
	return []probe{
		{scope: "regions:read", method: http.MethodGet, path: "/regions", q: one},
		{scope: "sizes:read", method: http.MethodGet, path: "/sizes", q: one},
		{scope: "image:read", method: http.MethodGet, path: "/images", q: url.Values{"per_page": {"1"}, "type": {"distribution"}}},
		{scope: "vpc:read", method: http.MethodGet, path: "/vpcs", q: one},
		{scope: "ssh_key:read", method: http.MethodGet, path: "/account/keys", q: one},
		{scope: "firewall:read", method: http.MethodGet, path: "/firewalls", q: one},
		{scope: "droplet:read", method: http.MethodGet, path: "/droplets", q: url.Values{"per_page": {"1"}, "tag_name": {NodeTag}}},
		// Free and needed anyway: the node tag every Eridian Droplet has.
		{scope: "tag:create", method: http.MethodPost, path: "/tags", body: map[string]string{"name": NodeTag}},
		{scope: "tag:read", method: http.MethodGet, path: "/tags/" + NodeTag},
		{scope: "droplet:create", method: http.MethodPost, path: "/droplets", body: map[string]any{}, write: true},
		// Droplet ID 0 never exists (IDs start at 1), so nothing can be deleted.
		{scope: "droplet:delete", method: http.MethodDelete, path: "/droplets/0", write: true},
		{scope: "firewall:create", method: http.MethodPost, path: "/firewalls", body: map[string]any{}, write: true},
		{scope: "firewall:update", method: http.MethodPut, path: "/firewalls/" + nilUUID, body: map[string]any{}, write: true},
		{scope: "ssh_key:create", method: http.MethodPost, path: "/account/keys", body: map[string]any{}, write: true},
		{scope: "tag:delete", method: http.MethodDelete, path: "/tags/eridian-scope-probe-never-created", write: true},
	}
}

// Validate checks the token (GET /v2/account) and each required scope:
// read scopes with a harmless read, tag:create by creating the node tag
// (free; every Eridian Droplet carries it), and the other write scopes
// with requests DigitalOcean refuses without changing anything (an empty
// body, an ID that does not exist). Only a 403 counts as missing; a
// refused write probe is reported unverified, never as passed, because
// DigitalOcean does not document that scopes are checked before the body.
// Nothing billable is created.
func (p *Provider) Validate(ctx context.Context, cred cloud.Credential) (cloud.Access, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Access{}, err
	}
	var acct doAccount
	if err := a.c.Do(ctx, http.MethodGet, "/account", nil, nil, &acct); err != nil {
		if restapi.Status(err) == http.StatusForbidden {
			return cloud.Access{Missing: []string{"account:read"}, Help: help([]string{"account:read"})}, nil
		}
		return cloud.Access{}, classify(err)
	}
	acc := cloud.Access{ProviderAccount: acct.Account.UUID}
	if acct.Account.Team != nil && acct.Account.Team.UUID != "" {
		acc.ProviderAccount = "team " + acct.Account.Team.UUID
	}
	if st := acct.Account.Status; st != "" && st != "active" {
		return cloud.Access{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"digitalocean: the account is %s (%s); new Droplets cannot be created until DigitalOcean lifts it", st, acct.Account.StatusMsg))
	}
	for _, pr := range probes() {
		err := a.c.Do(ctx, pr.method, pr.path, pr.q, pr.body, nil)
		switch st := restapi.Status(err); {
		case err == nil:
		case !pr.write && st == http.StatusNotFound:
			// Read allowed; the tag does not exist (tag:create missing).
		case st == http.StatusForbidden:
			acc.Missing = append(acc.Missing, pr.scope)
		case st == http.StatusUnauthorized:
			return cloud.Access{}, classify(err)
		case pr.write && st >= 400 && st < 500 && st != http.StatusTooManyRequests:
			acc.Unverified = append(acc.Unverified, pr.scope)
		default:
			return cloud.Access{}, classify(err)
		}
	}
	acc.Help = help(acc.Missing)
	return acc, nil
}

func help(missing []string) []apiv1.CloudAccessHelp {
	var out []apiv1.CloudAccessHelp
	for _, m := range missing {
		out = append(out, apiv1.CloudAccessHelp{Item: m, URL: "https://cloud.digitalocean.com/account/api/tokens",
			Text: "The API token lacks the " + m + " scope: use a custom-scoped token with every scope the setup guide lists " +
				"(API > Tokens), then update the credential."})
	}
	return out
}

// ---- small helpers ----

var (
	regionRe = regexp.MustCompile(`^[a-z]{3}[0-9]$`)
	slugRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,99}$`)
	uuidRe   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	idRe     = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	tagBadRe = regexp.MustCompile(`[^A-Za-z0-9_:-]`)
	nameBad  = regexp.MustCompile(`[^A-Za-z0-9.-]`)
)

// tagValue makes s a valid tag part (letters, digits, colons, dashes,
// underscores); anything else becomes "_" with a short hash added so
// different values stay different.
func tagValue(s string) string {
	clean := tagBadRe.ReplaceAllString(s, "_")
	if clean != s {
		h := sha256.Sum256([]byte(s))
		clean += "-" + hex.EncodeToString(h[:4])
	}
	if len(clean) > 200 {
		h := sha256.Sum256([]byte(s))
		clean = clean[:180] + "-" + hex.EncodeToString(h[:6])
	}
	return clean
}

// tokenTag is the tag of the Droplet created with token.
func tokenTag(token string) string { return TokenTagPrefix + tagValue(token) }

// dropletName makes a node name a valid Droplet name.
func dropletName(name, token string) string {
	n := strings.Trim(nameBad.ReplaceAllString(name, "-"), ".-")
	if n == "" {
		n = "eridian-" + strings.Trim(nameBad.ReplaceAllString(token, "-"), ".-")
	}
	if len(n) > 63 {
		n = strings.Trim(n[:63], ".-")
	}
	return n
}

func itoa(n int) string {
	return strconvItoa(n)
}

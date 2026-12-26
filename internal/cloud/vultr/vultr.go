// Package vultr is the Vultr adapter (card B3, contract v49,
// docs/budget-clouds-contract.md). It talks to the Vultr API v2
// (https://api.vultr.com/v2) with one API key through the shared
// restapi client: no redirects, the key removed from every error,
// retries only where they are safe.
//
// What it does, and what Vultr guarantees (docs/evidence/b3-vultr):
//
//   - Catalog: regions (GET /regions), plans (GET /plans, public) with the
//     included disk (GB) and monthly traffic (bandwidth, GB), USD prices
//     with location_cost overrides, and per-region stock
//     (GET /regions/{id}/availability). The free plan, IPv6-only plans
//     (-v6), GPU plans, block-storage-booted plans (vx1) and preemptible
//     prices are not offered. Linux images come from GET /os.
//   - Create: Vultr has no idempotency key. The adapter tags each
//     instance eridian-token=<token>, looks the tag up before creating,
//     serializes calls per token inside the controller, looks again after
//     a lost answer and, if two instances ever carry one token (another
//     process created one concurrently), keeps the oldest and deletes the
//     one it just made. Vultr itself guarantees none of this.
//   - Firewall: a Vultr instance has exactly one firewall group, given at
//     create (firewall_group_id), so the server never runs without it.
//     Groups are shared by servers with the same roles/web/nameserver
//     needs and kept when servers are deleted (FirewallLifetime kept).
//   - Delete removes the instance; nothing else is created per server.
package vultr

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the Vultr API root.
const DefaultBaseURL = "https://api.vultr.com/v2"

// TokenTag is the tag prefix carrying the idempotency token
// ("eridian-token=<provision id>-<index>").
const TokenTag = "eridian-token="

// Options configures the adapter. Zero values are production defaults.
type Options struct {
	Logger *slog.Logger
	// BaseURL is the API root (tests: the mock's URL + "/v2").
	BaseURL    string
	HTTPClient *http.Client
	Now        func() time.Time
	// Backoff is restapi's first retry wait; Retries its retry count
	// (0: restapi default, -1: none).
	Backoff time.Duration
	Retries int
	// CatalogTTL caches plans and images per key (default 10m) and
	// remembers firewall groups checked.
	CatalogTTL time.Duration
	// Sleep waits between retries (tests).
	Sleep func(ctx context.Context, d time.Duration) error
}

// Provider is the Vultr adapter.
type Provider struct {
	opts Options
	log  *slog.Logger

	mu       sync.Mutex
	clients  map[string]*account
	plans    map[string]cachedPlans
	images   map[string]cachedImages
	groups   map[string]cachedGroup // account|description -> group checked
	locks    map[string]*sync.Mutex // account|token or account|group
	lockRefs map[string]int
}

var (
	_ cloud.Provider           = (*Provider)(nil)
	_ cloud.RegionalProvider   = (*Provider)(nil)
	_ cloud.FirewallPlanner    = (*Provider)(nil)
	_ cloud.NameserverFirewall = (*Provider)(nil)
	_ cloud.BootstrapClearer   = (*Provider)(nil)
)

// New returns the adapter.
func New(opts Options) *Provider {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.BaseURL == "" {
		opts.BaseURL = DefaultBaseURL
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.CatalogTTL <= 0 {
		opts.CatalogTTL = 10 * time.Minute
	}
	return &Provider{opts: opts, log: opts.Logger, clients: map[string]*account{}, plans: map[string]cachedPlans{},
		images: map[string]cachedImages{}, groups: map[string]cachedGroup{}, locks: map[string]*sync.Mutex{},
		lockRefs: map[string]int{}}
}

// Name implements cloud.Provider.
func (p *Provider) Name() apiv1.CloudProvider { return apiv1.CloudVultr }

// account is one API key with its client.
type account struct {
	ck  string // hash of the key (cache and lock key, never the key)
	ref string
	c   *restapi.Client
}

// parseToken reads {"api_token": "..."} strictly.
func parseToken(cred cloud.Credential) (string, error) {
	sec := apiv1.NewCloudTokenSecret(apiv1.CloudVultr)
	dec := json.NewDecoder(strings.NewReader(string(cred.Data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(sec); err != nil {
		return "", cloud.CredentialError(apiv1.CloudVultr, cred.Ref, "", `the credential must be {"api_token": "<Vultr API key>"}`)
	}
	if err := sec.Validate(); err != nil {
		return "", cloud.CredentialError(apiv1.CloudVultr, cred.Ref, "api_token", "the API key is not a Vultr API key (36 uppercase letters and digits)")
	}
	return strings.TrimSpace(sec.APIToken), nil
}

func (p *Provider) account(cred cloud.Credential) (*account, error) {
	tok, err := parseToken(cred)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256([]byte("vultr\x00" + tok))
	ck := hex.EncodeToString(h[:12])
	p.mu.Lock()
	defer p.mu.Unlock()
	if a, ok := p.clients[ck]; ok {
		return a, nil
	}
	c, err := restapi.New(restapi.Options{Provider: apiv1.CloudVultr, BaseURL: p.opts.BaseURL, Token: tok,
		HTTPClient: p.opts.HTTPClient, Backoff: p.opts.Backoff, Retries: p.opts.Retries, Sleep: p.opts.Sleep,
		UserAgent: "eridian-controller (vultr adapter)"})
	if err != nil {
		return nil, cloud.Permanent(apiv1.Wrap(apiv1.CodeInternal, err, "vultr: API client"))
	}
	a := &account{ck: ck, ref: cred.Ref, c: c}
	p.clients[ck] = a
	return a, nil
}

// lock serializes work on key (per account) inside this controller.
func (p *Provider) lock(key string) func() {
	p.mu.Lock()
	m, ok := p.locks[key]
	if !ok {
		m = &sync.Mutex{}
		p.locks[key] = m
	}
	p.lockRefs[key]++
	p.mu.Unlock()
	m.Lock()
	return func() {
		m.Unlock()
		p.mu.Lock()
		if p.lockRefs[key]--; p.lockRefs[key] == 0 {
			delete(p.locks, key)
			delete(p.lockRefs, key)
		}
		p.mu.Unlock()
	}
}

// ---- errors ----

// Error reasons (apiv1.Error detail "reason").
const (
	ReasonBadKey       = "credential_rejected"
	ReasonIPNotAllowed = "ip_not_allowed"
	ReasonLimit        = "account_limit"
	ReasonSoldOut      = "sold_out"
	ReasonRateLimited  = "rate_limited"
	ReasonLocked       = "locked"
)

// classify turns a failed call into the error the engine acts on:
// permanent or retryable with text an operator can act on. Vultr answers
// errors as {"error": "...", "status": n}; the wording is matched loosely
// because Vultr does not document it (evidence: unverified wording).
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
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "vultr: "+err.Error())
	}
	msg := strings.ToLower(e.Message)
	perm := func(code apiv1.Code, reason, text string) error {
		return cloud.Permanent(apiv1.NewError(code, "vultr: "+text+" ("+e.Message+")").
			WithDetail("reason", reason).WithDetail("http_status", itoa(e.Status)))
	}
	switch {
	case e.Status == http.StatusUnauthorized && (strings.Contains(msg, "ip") && (strings.Contains(msg, "address") || strings.Contains(msg, "unauthorized ip"))):
		return perm(apiv1.CodeFailedPrecondition, ReasonIPNotAllowed,
			"the API key refused this controller's address: add the controller's egress address to the key's Access Control list (Vultr > Account > API)")
	case e.Status == http.StatusUnauthorized:
		return perm(apiv1.CodeFailedPrecondition, ReasonBadKey,
			"the API key was rejected: check that the API is enabled for the account and the key is current")
	case e.Status == http.StatusForbidden:
		return perm(apiv1.CodePermissionDenied, "permission_denied",
			"the API key's user lacks a permission (Vultr user ACLs: "+strings.Join(requiredACLs, ", ")+")")
	case e.Status == http.StatusTooManyRequests:
		return apiv1.NewError(apiv1.CodeResourceExhausted, "vultr: rate limited, retrying ("+e.Message+")").
			WithDetail("reason", ReasonRateLimited).WithDetail("http_status", "429")
	case (e.Status == http.StatusBadRequest || e.Status == http.StatusUnprocessableEntity || e.Status == http.StatusPaymentRequired) && limitMessage(msg):
		return perm(apiv1.CodeResourceExhausted, ReasonLimit,
			"an account limit was reached (instance count, monthly fee limit or balance); raise it with Vultr support or remove servers")
	case (e.Status == http.StatusBadRequest || e.Status == http.StatusUnprocessableEntity) && soldOutMessage(msg):
		return perm(apiv1.CodeUnavailable, ReasonSoldOut, "the plan is sold out in this region; pick another plan or region")
	case e.Status == http.StatusConflict && strings.Contains(msg, "locked"):
		// Card B8 (real API): "Server is currently locked" while a new
		// instance is being set up; it clears within minutes.
		return apiv1.NewError(apiv1.CodeUnavailable, "vultr: the server is locked while Vultr sets it up; retrying ("+e.Message+")").
			WithDetail("reason", ReasonLocked).WithDetail("http_status", "409")
	}
	return e.API()
}

func limitMessage(m string) bool {
	for _, s := range []string{"limit", "quota", "maximum", "balance", "exceed"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

func soldOutMessage(m string) bool {
	for _, s := range []string{"sold out", "out of stock", "not available", "unavailable", "insufficient"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

func itoa(n int) string { return strconv.Itoa(n) }

func invalid(field, format string, a ...any) error {
	return cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, "vultr: "+format, a...).WithField(field))
}

// ---- permissions ----

// requiredACLs are the Vultr user permissions (ACLs) the API key's user
// needs: read servers and reserved IPs (subscriptions_view), change and
// delete them (subscriptions), deploy them (provisioning) and manage
// firewall groups (firewall). The account owner and users with
// manage_users hold all of them.
var requiredACLs = []string{"subscriptions_view", "subscriptions", "provisioning", "firewall"}

// RequiredPermissions lists the Vultr user ACLs the adapter needs (the
// console guide is checked against it).
func RequiredPermissions() []string { return append([]string(nil), requiredACLs...) }

// RequiredScopes is RequiredPermissions: Vultr API keys have no scopes of
// their own; a key acts with its user's ACLs, limited by its Access
// Control IP list.
func RequiredScopes() []string { return RequiredPermissions() }

// unverifiedCreate is reported by Validate: deploying a server cannot be
// tested without creating (and paying for) one.
const unverifiedCreate = "instances.create (provisioning ACL; not testable without deploying a server)"

// Validate checks that the key works from this controller's address
// (GET /account), reads the user's ACLs, lists servers (read) and proves
// it can write by creating and deleting an empty firewall group (free:
// nothing billable is made). Deploying a server is reported unverified.
func (p *Provider) Validate(ctx context.Context, cred cloud.Credential) (cloud.Access, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Access{}, err
	}
	var acct struct {
		Account struct {
			Name  string   `json:"name"`
			Email string   `json:"email"`
			ACLs  []string `json:"acls"`
		} `json:"account"`
	}
	if err := a.c.Do(ctx, http.MethodGet, "/account", nil, nil, &acct); err != nil {
		return cloud.Access{}, classify(err)
	}
	acc := cloud.Access{ProviderAccount: acct.Account.Name}
	if acc.ProviderAccount == "" {
		acc.ProviderAccount = acct.Account.Email
	}
	if acct.Account.ACLs != nil && !contains(acct.Account.ACLs, "manage_users") {
		for _, acl := range requiredACLs {
			if !contains(acct.Account.ACLs, acl) {
				acc.Missing = append(acc.Missing, "acl:"+acl)
			}
		}
	}
	if acct.Account.ACLs == nil {
		acc.Unverified = append(acc.Unverified, "user ACLs (the account answer listed none)")
	}
	// Read.
	err = a.c.Do(ctx, http.MethodGet, "/instances", url.Values{"per_page": {"1"}}, nil, nil)
	switch {
	case restapi.Status(err) == http.StatusForbidden:
		acc.Missing = appendOnce(acc.Missing, "acl:subscriptions_view")
	case err != nil:
		return cloud.Access{}, classify(err)
	}
	// Write, without anything billable: an empty firewall group.
	var g struct {
		FirewallGroup group `json:"firewall_group"`
	}
	err = a.c.Do(ctx, http.MethodPost, "/firewalls", nil, map[string]string{"description": "eridian-validate " + randomHex(6) + " (safe to delete)"}, &g)
	switch {
	case restapi.Status(err) == http.StatusForbidden:
		acc.Missing = appendOnce(acc.Missing, "acl:firewall")
	case err != nil:
		return cloud.Access{}, classify(err)
	case g.FirewallGroup.ID == "":
		acc.Unverified = append(acc.Unverified, "firewall write (the API returned no group ID)")
	default:
		if derr := a.c.Do(ctx, http.MethodDelete, "/firewalls/"+url.PathEscape(g.FirewallGroup.ID), nil, nil, nil); derr != nil && restapi.Status(derr) != http.StatusNotFound {
			p.log.Warn("vultr: could not delete the validation firewall group; delete it by hand", "group", g.FirewallGroup.ID, "error", classify(derr))
		}
	}
	acc.Unverified = append(acc.Unverified, unverifiedCreate)
	for _, m := range acc.Missing {
		acc.Help = append(acc.Help, apiv1.CloudAccessHelp{Item: m, URL: "https://my.vultr.com/settings/#settingsusers",
			Text: "give the API key's user the permission " + strings.TrimPrefix(m, "acl:") + " (Account > Users), or use the account owner's key"})
	}
	return acc, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func appendOnce(list []string, s string) []string {
	if contains(list, s) {
		return list
	}
	return append(list, s)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

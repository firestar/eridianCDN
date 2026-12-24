// Package ovh is the OVHcloud Public Cloud adapter (card B5, contract v49,
// docs/budget-clouds-contract.md). It provisions Linux servers through
// OpenStack with the project's OpenStack user (Public Cloud > Users &
// Roles), using internal/cloud/restapi for every call:
//
//   - Keystone v3 password login scoped to the project; the token (valid
//     24 hours, docs "Managing tokens") is kept in memory only and renewed
//     before it expires or when a service answers 401;
//   - Nova (compute), Neutron (network) and Glance (image) endpoints per
//     region from the token's service catalog; only https endpoints on
//     OVHcloud hosts (*.ovh.net, *.ovh.us, *.ovh.ca, default port) are
//     used, so the token never leaves OVHcloud;
//   - prices from OVHcloud's public order catalog of the account's
//     subsidiary (no login), streamed and reduced to the hourly
//     ("consumption") plan of each flavor; a flavor without one safe
//     match has no price (never zero);
//   - inbound filtering with Neutron security groups given at create
//     (never the project's "default" group, which OVHcloud opens to all
//     inbound traffic), checked on the server's ports afterwards;
//   - the server's host keys from its console log (os-getConsoleOutput).
//
// OVH's own REST API (api.ovh.com/1.0/cloud.json) has no security group
// resource (checked 2026-12-24), which is why everything goes through
// OpenStack. Facts and what only a real account can prove:
// docs/evidence/b5-ovh/README.md.
package ovh

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Metadata keys and names the adapter sets and reads.
const (
	// TokenKey is the server metadata key carrying the idempotency token.
	TokenKey = "eridian-token"
	// LockPrefix names the Nova keypair that serialises creates of one
	// token (keypair names are unique per user: a second create of the
	// same name answers 409).
	LockPrefix = "eridian-lock-"
	// ManagedMarker starts the description of security groups Eridian
	// created.
	ManagedMarker = "eridian-managed"
	// ImageMarker marks images with Eridian preinstalled (image property
	// or tag eridian-image).
	ImageMarker = "eridian-image"
	// UserDataLimit is Nova's user_data limit (65535 bytes, base64).
	UserDataLimit = 65535
	// DefaultGroup is OpenStack's default security group (OVHcloud opens
	// it to all inbound traffic): never attached by Eridian.
	DefaultGroup = "default"
)

// Options configures the adapter. Zero values are production defaults.
type Options struct {
	Logger     *slog.Logger
	HTTPClient *http.Client
	// Retries/Backoff/Sleep tune restapi (0: its defaults).
	Retries int
	Backoff time.Duration
	Sleep   func(ctx context.Context, d time.Duration) error
	Now     func() time.Time
	// AuthURL replaces the credential's Keystone URL (tests and fixtures
	// only: a mock on loopback). AllowLoopback accepts http(s) endpoints
	// on 127.0.0.1/localhost from the service catalog (mocks only).
	AuthURL       string
	AllowLoopback bool
	// PriceBaseURL maps an OVHcloud API host (eu.api.ovh.com) to its API
	// root (default https://<host>/v1; tests: a mock).
	PriceBaseURL func(host string) string
	// CreateWait bounds waiting inside Create for the server to leave
	// scheduling (sold-out flavors fail there) and for Delete to finish
	// (default 30s); Poll is the pause between reads (default 1s).
	CreateWait time.Duration
	Poll       time.Duration
	// PriceTTL caches a subsidiary's reduced price list (default 1h);
	// CheckTTL caches per-region network checks and security group IDs
	// (default 10m); LockStale is when a create lock without a server is
	// taken over (default 15m); LostCreateWait is how long this process
	// sends no new create after a lost create answer whose server is not
	// listed (default 2m).
	PriceTTL       time.Duration
	CheckTTL       time.Duration
	LockStale      time.Duration
	LostCreateWait time.Duration
}

// Provider is the OVHcloud adapter.
type Provider struct {
	opts Options
	log  *slog.Logger
	// procKey makes this process's create locks recognisable (section
	// "idempotency" in servers.go); it never leaves the process.
	procKey []byte

	mu       sync.Mutex
	sessions map[string]*session // by credential hash
	cache    map[string]cached   // credential hash|key -> value
	prices   map[string]*priceEntry
	tokens   map[string]*sync.Mutex // create serialisation per token
	groups   map[string]*sync.Mutex // security group creation per name
	// lost is when a create answer of a token (credential|region|token)
	// was lost without the server being listed: no new create is sent
	// until LostCreateWait passes (the first may still appear).
	lost map[string]time.Time
}

type cached struct {
	val   string
	until time.Time
}

var (
	_ cloud.Provider           = (*Provider)(nil)
	_ cloud.RegionalProvider   = (*Provider)(nil)
	_ cloud.FirewallPlanner    = (*Provider)(nil)
	_ cloud.NameserverFirewall = (*Provider)(nil)
	_ cloud.HostKeyReader      = (*Provider)(nil)
)

// New returns the adapter.
func New(opts Options) *Provider {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.PriceBaseURL == nil {
		opts.PriceBaseURL = func(host string) string { return "https://" + host + "/v1" }
	}
	if opts.CreateWait <= 0 {
		opts.CreateWait = 30 * time.Second
	}
	if opts.Poll <= 0 {
		opts.Poll = time.Second
	}
	if opts.PriceTTL <= 0 {
		opts.PriceTTL = time.Hour
	}
	if opts.CheckTTL <= 0 {
		opts.CheckTTL = 10 * time.Minute
	}
	if opts.LockStale <= 0 {
		opts.LockStale = 15 * time.Minute
	}
	if opts.LostCreateWait <= 0 {
		opts.LostCreateWait = 2 * time.Minute
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return &Provider{opts: opts, log: opts.Logger, procKey: key, sessions: map[string]*session{}, cache: map[string]cached{},
		prices: map[string]*priceEntry{}, tokens: map[string]*sync.Mutex{}, groups: map[string]*sync.Mutex{}, lost: map[string]time.Time{}}
}

// Name implements cloud.Provider.
func (p *Provider) Name() apiv1.CloudProvider { return apiv1.CloudOVH }

// OVHcloud user roles (Public Cloud > Users & Roles) provisioning needs.
// "Administrator" covers all of them.
const (
	RoleCompute         = "Compute Operator"
	RoleNetwork         = "Network Operator"
	RoleNetworkSecurity = "Network Security Operator"
	RoleImage           = "Image Operator"
	RoleAdministrator   = "Administrator"
)

// RequiredPermissions is what the OpenStack user needs (the console guide
// lists exactly this): the four operator roles, or Administrator.
func RequiredPermissions() []string {
	return []string{RoleCompute, RoleNetwork, RoleNetworkSecurity, RoleImage}
}

// ---- credentials ----

// account is a parsed credential.
type account struct {
	ck      string // credential hash (cache key)
	ref     string
	sec     apiv1.CloudOVHSecret
	authURL string
}

func credKey(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// account parses cred (the stored data of kind cloud.ovh:
// {"user_name","password","project_id","auth_url","subsidiary"}).
func (p *Provider) account(cred cloud.Credential) (*account, error) {
	var sec apiv1.CloudOVHSecret
	if err := json.Unmarshal(cred.Data, &sec); err != nil {
		return nil, cloud.CredentialError(apiv1.CloudOVH, cred.Ref, "user_name",
			`not an OVHcloud credential ({"user_name": "user-…", "password": "…", "project_id": "…"})`)
	}
	if err := sec.Validate(); err != nil {
		var ae *apiv1.Error
		field, why := "", "the credential data is not valid"
		if errors.As(err, &ae) {
			field = strings.TrimPrefix(ae.Field, "data.")
			why = ae.Message
		}
		return nil, cloud.CredentialError(apiv1.CloudOVH, cred.Ref, field, why)
	}
	auth := sec.AuthEndpoint()
	if p.opts.AuthURL != "" {
		auth = p.opts.AuthURL
	}
	return &account{ck: credKey(cred.Data), ref: cred.Ref, sec: sec, authURL: strings.TrimSuffix(auth, "/")}, nil
}

// ---- Keystone ----

// Service types read from the catalog.
const (
	svcCompute = "compute"
	svcNetwork = "network"
	svcImage   = "image"
)

// session is one credential's Keystone token and service catalog.
type session struct {
	mu        sync.Mutex
	token     string
	expires   time.Time
	projectID string
	project   string
	user      string
	roles     []string
	// endpoints[service][region] = URL (validated).
	endpoints map[string]map[string]string
	rejected  []string // endpoints refused (host not OVHcloud)
	clients   map[string]*restapi.Client
	// password is removed from every error of the session's clients.
	password string
}

// ksToken is the part of a Keystone token body the adapter reads.
type ksToken struct {
	Token struct {
		ExpiresAt string `json:"expires_at"`
		Roles     []struct {
			Name string `json:"name"`
		} `json:"roles"`
		Project struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"project"`
		User struct {
			Name string `json:"name"`
		} `json:"user"`
		Catalog []struct {
			Type      string `json:"type"`
			Endpoints []struct {
				URL       string `json:"url"`
				Interface string `json:"interface"`
				Region    string `json:"region"`
				RegionID  string `json:"region_id"`
			} `json:"endpoints"`
		} `json:"catalog"`
	} `json:"token"`
}

// captureRT records the X-Subject-Token header of the Keystone answer
// (restapi returns bodies only). One per login.
type captureRT struct {
	base http.RoundTripper
	mu   sync.Mutex
	got  string
}

func (c *captureRT) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err == nil {
		c.mu.Lock()
		c.got = resp.Header.Get("X-Subject-Token")
		c.mu.Unlock()
	}
	return resp, err
}

func (p *Provider) transport() http.RoundTripper {
	if p.opts.HTTPClient != nil && p.opts.HTTPClient.Transport != nil {
		return p.opts.HTTPClient.Transport
	}
	return http.DefaultTransport
}

func (p *Provider) restOptions(base string, secrets []string) restapi.Options {
	return restapi.Options{Provider: apiv1.CloudOVH, BaseURL: base, Secrets: secrets, HTTPClient: p.opts.HTTPClient,
		Retries: p.opts.Retries, Backoff: p.opts.Backoff, Sleep: p.opts.Sleep}
}

func (p *Provider) sessionOf(a *account) *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.sessions[a.ck]
	if !ok {
		s = &session{}
		p.sessions[a.ck] = s
	}
	return s
}

// login returns a's session with a valid token, logging in when there is
// none, it expires within 5 minutes, or force is set (after a 401).
func (p *Provider) login(ctx context.Context, a *account, force bool) (*session, error) {
	s := p.sessionOf(a)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !force && s.token != "" && p.opts.Now().Add(5*time.Minute).Before(s.expires) {
		return s, nil
	}
	rt := &captureRT{base: p.transport()}
	o := p.restOptions(a.authURL, []string{a.sec.Password})
	o.HTTPClient = &http.Client{Transport: rt}
	if !p.allowedEndpoint(a.authURL) && !slices.Contains(apiv1.OVHAuthURLs, a.authURL) {
		return nil, cloud.CredentialError(apiv1.CloudOVH, a.ref, "auth_url", "the auth URL is not an OVHcloud Keystone endpoint")
	}
	c, err := restapi.New(o)
	if err != nil {
		return nil, cloud.Permanent(apiv1.Wrap(apiv1.CodeInternal, err, "ovh: Keystone client"))
	}
	body := map[string]any{"auth": map[string]any{
		"identity": map[string]any{"methods": []string{"password"}, "password": map[string]any{
			"user": map[string]any{"name": a.sec.UserName, "domain": map[string]string{"id": "default"}, "password": a.sec.Password}}},
		"scope": map[string]any{"project": map[string]string{"id": a.sec.ProjectID}}}}
	var tok ksToken
	if err := c.Do(ctx, http.MethodPost, "/auth/tokens", nil, body, &tok); err != nil {
		return nil, classifyLogin(err)
	}
	rt.mu.Lock()
	token := rt.got
	rt.mu.Unlock()
	if token == "" {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "ovh: Keystone answered without a token (X-Subject-Token)")
	}
	exp, err := time.Parse(time.RFC3339, tok.Token.ExpiresAt)
	if err != nil {
		exp = p.opts.Now().Add(time.Hour) // be conservative
	}
	if tok.Token.Project.ID != "" && tok.Token.Project.ID != a.sec.ProjectID {
		return nil, cloud.CredentialError(apiv1.CloudOVH, a.ref, "project_id", "Keystone scoped the token to another project")
	}
	s.token, s.expires, s.projectID, s.project, s.user = token, exp, a.sec.ProjectID, tok.Token.Project.Name, tok.Token.User.Name
	s.roles = s.roles[:0]
	for _, r := range tok.Token.Roles {
		s.roles = append(s.roles, r.Name)
	}
	s.endpoints, s.rejected, s.clients = map[string]map[string]string{}, nil, map[string]*restapi.Client{}
	s.password = a.sec.Password
	for _, svc := range tok.Token.Catalog {
		if svc.Type != svcCompute && svc.Type != svcNetwork && svc.Type != svcImage {
			continue
		}
		for _, e := range svc.Endpoints {
			if e.Interface != "public" {
				continue
			}
			region := e.RegionID
			if region == "" {
				region = e.Region
			}
			if !regionRe.MatchString(region) {
				continue
			}
			if !p.allowedEndpoint(e.URL) {
				s.rejected = append(s.rejected, svc.Type+" "+region)
				p.log.Warn("ovh: service catalog endpoint is not an OVHcloud https host; not used", "service", svc.Type, "region", region, "host", hostOf(e.URL))
				continue
			}
			if s.endpoints[svc.Type] == nil {
				s.endpoints[svc.Type] = map[string]string{}
			}
			s.endpoints[svc.Type][region] = strings.TrimSuffix(e.URL, "/")
		}
	}
	return s, nil
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "?"
	}
	return u.Host
}

// ovhHostRe: hosts the adapter sends the token to (default port only).
var ovhHostRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+ovh\.(net|us|ca)$`)

// allowedEndpoint reports whether raw is an https URL on an OVHcloud host
// without user info, query or fragment (mocks: loopback when allowed).
func (p *Provider) allowedEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if p.opts.AllowLoopback && (u.Scheme == "http" || u.Scheme == "https") {
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return true
		}
	}
	return u.Scheme == "https" && (u.Port() == "" || u.Port() == "443") && ovhHostRe.MatchString(host)
}

// regionRe: OpenStack region names as OVHcloud uses them (GRA11,
// EU-WEST-PAR, EU-WEST-LZ-BRU-A, US-EAST-VA-1).
var regionRe = regexp.MustCompile(`^[A-Z0-9][A-Z0-9-]{1,40}$`)

// endpoint returns the base URL of service in region.
func (s *session) endpoint(service, region string) (string, bool) {
	u, ok := s.endpoints[service][region]
	if !ok {
		return "", false
	}
	switch service {
	case svcNetwork:
		if !strings.HasSuffix(u, "/v2.0") {
			u += "/v2.0"
		}
	case svcImage:
		if !strings.HasSuffix(u, "/v2") {
			u += "/v2"
		}
	}
	return u, true
}

// client returns the restapi client of service in region for the
// session's current token.
func (p *Provider) client(s *session, service, region string) (*restapi.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := service + "|" + region
	if c, ok := s.clients[key]; ok {
		return c, nil
	}
	base, ok := s.endpoint(service, region)
	if !ok {
		return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "ovh: region %s has no %s service for this project", region, service).WithField("region"))
	}
	tok := s.token
	o := p.restOptions(base, []string{tok, s.password})
	o.Auth = func(r *http.Request) {
		r.Header.Set("X-Auth-Token", tok)
		if service == svcCompute {
			r.Header.Set("X-OpenStack-Nova-API-Version", "2.1")
		}
	}
	c, err := restapi.New(o)
	if err != nil {
		return nil, cloud.Permanent(apiv1.Wrap(apiv1.CodeInternal, err, "ovh: "+service+" client"))
	}
	s.clients[key] = c
	return c, nil
}

// do calls service in region; a 401 (token expired or revoked) logs in
// again once and repeats the call (a 401 means nothing was done).
func (p *Provider) do(ctx context.Context, a *account, service, region, method, path string, q url.Values, in, out any) error {
	for attempt := 0; ; attempt++ {
		s, err := p.login(ctx, a, attempt > 0)
		if err != nil {
			return err
		}
		c, err := p.client(s, service, region)
		if err != nil {
			return err
		}
		err = c.Do(ctx, method, path, q, in, out)
		if restapi.Status(err) == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		return err
	}
}

// regionsOf lists the regions whose catalog has compute, network and
// image endpoints.
func (s *session) regions() []string {
	var out []string
	for r := range s.endpoints[svcCompute] {
		if _, ok := s.endpoints[svcNetwork][r]; !ok {
			continue
		}
		if _, ok := s.endpoints[svcImage][r]; !ok {
			continue
		}
		out = append(out, r)
	}
	slices.Sort(out)
	return out
}

// ---- errors ----

// classifyLogin maps a Keystone failure.
func classifyLogin(err error) error {
	e, ok := restapi.AsError(err)
	if !ok {
		return classify(err, "")
	}
	switch e.Status {
	case http.StatusUnauthorized:
		return cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, e.Error()+
			": OVHcloud refused the login: check the OpenStack user name, its password (Public Cloud > Users & Roles > Generate a password) and that the project ID is this user's project").
			WithDetail("reason", "login_rejected"))
	case http.StatusForbidden:
		return cloud.Permanent(apiv1.NewError(apiv1.CodePermissionDenied, e.Error()+": the user may not use this project"))
	}
	return classify(err, "")
}

// roleFor names the OVHcloud role a refused call of service needs.
func roleFor(service, method string) string {
	switch service {
	case svcCompute:
		return RoleCompute
	case svcImage:
		return RoleImage
	case svcNetwork:
		if method == "security" {
			return RoleNetworkSecurity
		}
		return RoleNetwork
	}
	return RoleAdministrator
}

// classify maps an API failure to the error the engine acts on: permanent
// when retrying cannot help, with a message saying what to do. Messages
// come from restapi, which removed the password and token. role names the
// OVHcloud role a 403 points to ("" when unknown).
func classify(err error, role string) error {
	if err == nil {
		return nil
	}
	e, ok := restapi.AsError(err)
	if !ok {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return apiv1.NewError(apiv1.CodeUnavailable, "ovh API: "+err.Error())
		}
		return err
	}
	msg := e.Error()
	low := strings.ToLower(e.Message)
	perm := func(code apiv1.Code, hint string) error {
		return cloud.Permanent(apiv1.NewError(code, msg+": "+hint).WithDetail("http_status", itoa(e.Status)))
	}
	retry := func(code apiv1.Code, hint string) error {
		return apiv1.NewError(code, msg+": "+hint).WithDetail("http_status", itoa(e.Status))
	}
	switch {
	case strings.Contains(low, "quota exceeded") || strings.Contains(low, "quota") && (e.Status == 403 || e.Status == 413 || e.Status == 409):
		return perm(apiv1.CodeResourceExhausted, "a project quota is reached (instances, cores, RAM, ports or security groups); raise it in the OVHcloud Control Panel (Public Cloud > Quota and Regions) or delete unused resources")
	case strings.Contains(low, "no valid host"):
		return perm(apiv1.CodeResourceExhausted, "the flavor is sold out in this region right now; pick another size or region")
	case e.Status == http.StatusUnauthorized:
		return perm(apiv1.CodeFailedPrecondition, "OVHcloud refused the token; check the OpenStack user and its password")
	case e.Status == http.StatusForbidden:
		if role == "" {
			role = "the needed role"
		}
		return perm(apiv1.CodePermissionDenied, "the OpenStack user may not do this; give it the "+role+" role (or Administrator) in Public Cloud > Users & Roles")
	case e.Status == http.StatusTooManyRequests:
		return retry(apiv1.CodeResourceExhausted, "OVHcloud's API rate limit is reached; retrying later")
	case e.Status == http.StatusConflict:
		return retry(apiv1.CodeUnavailable, "the resource is busy; retrying")
	case e.Status == http.StatusBadRequest:
		return perm(apiv1.CodeInvalidArgument, "OVHcloud refused the request")
	}
	return e.API()
}

func itoa(n int) string { return strconv.Itoa(n) }

var currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)

func invalid(field, format string, a ...any) error {
	return cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, format, a...).WithField(field))
}

// ---- small helpers ----

func (p *Provider) cachedVal(a *account, key string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.cache[a.ck+"|"+key]
	if !ok || !p.opts.Now().Before(c.until) {
		return "", false
	}
	return c.val, true
}

func (p *Provider) remember(a *account, key, val string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cache[a.ck+"|"+key] = cached{val: val, until: p.opts.Now().Add(p.opts.CheckTTL)}
}

func (p *Provider) forget(a *account, prefix string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k := range p.cache {
		if strings.HasPrefix(k, a.ck+"|"+prefix) {
			delete(p.cache, k)
		}
	}
}

// lockOf returns the mutex of key in m (created on first use).
func (p *Provider) lockOf(m map[string]*sync.Mutex, key string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := m[key]
	if !ok {
		l = &sync.Mutex{}
		m[key] = l
	}
	return l
}

// markLost records a lost create answer of key (credential|region|token).
func (p *Provider) markLost(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lost[key] = p.opts.Now()
}

// lostRecently reports whether a create answer of key was lost less than
// LostCreateWait ago (expired entries are dropped).
func (p *Provider) lostRecently(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	at, ok := p.lost[key]
	if ok && p.opts.Now().Sub(at) >= p.opts.LostCreateWait {
		delete(p.lost, key)
		ok = false
	}
	return ok
}

func (p *Provider) clearLost(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.lost, key)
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

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// serverName derives the server name (a hostname label) from the
// idempotency token ("cprv_<id>-<index>[-g<gen>]" -> "cprv-<id>-<index>…");
// long tokens are shortened with a hash. Nova does not make names unique:
// the name narrows the lookup, the metadata decides.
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

// lockName is the create lock keypair of token (Nova keypair names: at
// most 255 characters of letters, digits, '-', '_', '.', ' ').
func lockName(token string) string { return LockPrefix + serverName(token) }

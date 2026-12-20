// Package mcpremote is the controller's remote MCP endpoint (card MCP5):
// the shared tool registry (internal/mcpserver) served over Streamable
// HTTP at <public_url>/mcp, with the controller as its own OAuth 2.1
// authorization server.
//
//   - Discovery: protected resource metadata (RFC 9728) at
//     /.well-known/oauth-protected-resource[/mcp], authorization server
//     metadata (RFC 8414) at /.well-known/oauth-authorization-server.
//   - Clients: dynamic registration (RFC 7591, /oauth/register) and
//     clients pre-registered in controller.mcp.clients. Public clients
//     only: PKCE S256 is mandatory, no client secrets.
//   - Consent: the console page /oauth/authorize, for a signed-in user;
//     it calls /api/v1/oauth/authorization{,/check} with the session.
//   - Tokens: /oauth/token issues short-lived ES256 access tokens bound to
//     the MCP resource and rotating refresh tokens (reuse revokes the
//     grant); /oauth/revoke (RFC 7009).
//   - The MCP endpoint verifies issuer, audience, expiry and the grant on
//     every HTTP request; every tool call re-reads the user, so access is
//     the grant's scopes ∩ the account's permissions at that moment. The
//     access token is never passed on: tools call the API in process with
//     a delegated principal (auth.WithDelegated).
package mcpremote

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"

	"eridian/internal/httpapi"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/mcpserver"
	"eridian/internal/store"
)

// Endpoint paths.
const (
	MCPPath           = "/mcp"
	AuthorizePath     = "/oauth/authorize" // console consent page
	TokenPath         = "/oauth/token"
	RegisterPath      = "/oauth/register"
	RevokePath        = "/oauth/revoke"
	JWKSPath          = "/oauth/jwks"
	ASMetadataPath    = "/.well-known/oauth-authorization-server"
	PRMetadataPath    = "/.well-known/oauth-protected-resource"
	codeTTL           = time.Minute
	maxCodes          = 10000
	maxClients        = 1000
	registrationsPerH = 10
	lastUsedEvery     = time.Minute
	sessionIdle       = 30 * time.Minute
	maxMCPBody        = 4 << 20
	grantRetention    = 30 * 24 * time.Hour
)

// Options configure a Service.
type Options struct {
	// Config is controller.mcp; PublicURL controller.public_url (issuer).
	Config *config.MCP
	// Live returns the current controller.mcp from the runtime settings
	// (card ST2). With Live the service always exists and its routes are
	// always mounted; they answer 404 while mcp.enabled is off, so turning
	// MCP on or off needs no restart. It replaces Config.
	Live      func() *config.MCP
	PublicURL string
	Auth      *auth.Service
	Store     auth.StoreSource
	// Modules are the tool modules (shared with `eridian mcp stdio`).
	Modules []mcpserver.Module
	Logger  *slog.Logger
	Now     func() time.Time
}

// Service is the remote MCP endpoint and its authorization server.
type Service struct {
	opts     Options
	cfg      config.MCP
	log      *slog.Logger
	now      func() time.Time
	// ep are the issuer, resource, metadata URL and allowed origins,
	// derived from controller.public_url; replaced when it changes (card
	// ST5, SetPublicURL).
	ep atomic.Pointer[endpoints]
	reg      *mcpserver.Registry
	keys     keyring

	mu    sync.Mutex
	codes map[string]*authCode
	regs  map[string][]time.Time // registrations per client IP

	api http.Handler
	mcp http.Handler

	// stopping closes when the API listener begins shutdown
	// (BeginShutdown): open event streams end so draining is not held up.
	stopping chan struct{}
	stopOnce sync.Once

	// off closes when MCP is turned off at runtime (Reconfigured): open
	// event streams end. Replaced when it is turned on again.
	off   chan struct{}
	wasOn bool
}

// conf is the live controller.mcp (never nil).
func (s *Service) conf() *config.MCP {
	if s.opts.Live != nil {
		if c := s.opts.Live(); c != nil {
			return c
		}
		return &config.MCP{}
	}
	return &s.cfg
}

// Enabled reports whether the endpoint answers now.
func (s *Service) Enabled() bool { return s != nil && s.conf().Enabled }

// Reconfigured is called after the settings changed (clustersettings
// OnChange): turning MCP off ends open event streams at once.
func (s *Service) Reconfigured() {
	if s == nil {
		return
	}
	on := s.Enabled()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wasOn && !on {
		close(s.off)
		s.off = make(chan struct{})
		s.log.Info("remote MCP endpoint turned off; open MCP sessions ended")
	} else if !s.wasOn && on {
		s.log.Info("remote MCP endpoint turned on", "resource", s.resource())
	}
	s.wasOn = on
}

func (s *Service) offChan() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.off
}

// gate answers 404 while MCP is off (routes stay mounted).
func (s *Service) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.Enabled() {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeNotFound, "the remote MCP endpoint is turned off (Settings > Remote MCP)"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// New returns the service, or nil when controller.mcp is not enabled and
// no Live source is given.
func New(o Options) *Service {
	if o.Live != nil {
		if o.Config = o.Live(); o.Config == nil {
			o.Config = &config.MCP{}
		}
	} else if o.Config == nil || !o.Config.Enabled {
		return nil
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Service{
		opts: o, cfg: *o.Config, log: o.Logger, now: func() time.Time { return o.Now().UTC() },
		reg:   mcpserver.NewRegistry(o.Modules...),
		codes: map[string]*authCode{}, regs: map[string][]time.Time{}, stopping: make(chan struct{}),
		off: make(chan struct{}), wasOn: o.Config.Enabled,
	}
	s.SetPublicURL(o.PublicURL)
	return s
}

// endpoints derive from the public URL.
type endpoints struct {
	issuer, resource, prmURL string
	origins                  map[string]bool
}

// SetPublicURL derives the issuer, MCP resource and allowed origins from
// publicURL (controller.public_url changed from the console, card ST5).
// Tokens and grants issued for the old resource stop verifying: MCP
// clients authorize again.
func (s *Service) SetPublicURL(publicURL string) {
	if s == nil {
		return
	}
	issuer := strings.TrimSuffix(publicURL, "/")
	if u, err := url.Parse(issuer); err == nil {
		u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
		issuer = u.String()
	}
	e := &endpoints{issuer: issuer, resource: issuer + MCPPath, prmURL: issuer + PRMetadataPath + MCPPath,
		origins: map[string]bool{strings.ToLower(auth.OriginOf(issuer)): true}}
	for _, og := range s.opts.Config.AllowedOrigins {
		e.origins[strings.ToLower(strings.TrimSuffix(og, "/"))] = true
	}
	s.ep.Store(e)
}

// Issuer is the OAuth issuer identifier; Resource the MCP resource URI.
func (s *Service) Issuer() string   { return s.ep.Load().issuer }
func (s *Service) Resource() string { return s.ep.Load().resource }

func (s *Service) issuer() string               { return s.ep.Load().issuer }
func (s *Service) resource() string             { return s.ep.Load().resource }
func (s *Service) prmURL() string               { return s.ep.Load().prmURL }
func (s *Service) origins() map[string]bool     { return s.ep.Load().origins }

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.mcp" }

// BeginShutdown ends every open MCP event stream (GET /mcp) at once.
// Register it as the API listener's OnShutdown: those streams stay open
// for the life of a client session and would otherwise hold graceful
// shutdown until the drain timeout. In-flight tool calls still complete;
// clients reconnect to the restarted controller. Safe on a nil Service.
func (s *Service) BeginShutdown() {
	if s != nil {
		s.stopOnce.Do(func() { close(s.stopping) })
	}
}

// Run loads the signing key once the store is open, then prunes expired
// codes, grants and unused registrations hourly.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.opts.Store.Ready():
	case <-ctx.Done():
		return nil
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	if err := s.keys.load(ctx, st, s.now()); err != nil {
		return err
	}
	c := s.conf()
	s.log.Info("remote MCP endpoint ready", "enabled", c.Enabled, "resource", s.resource(), "issuer", s.issuer(),
		"dynamic_registration", c.DynamicRegistrationEnabled(), "configured_clients", len(c.Clients))
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			s.pruneCodes()
			if err := s.prune(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("MCP OAuth pruning failed", "err", err)
			}
		}
	}
}

func (s *Service) store() (*store.Store, error) {
	if st := s.opts.Store.Store(); st != nil {
		return st, nil
	}
	return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
}

// ready returns the store with the signing key loaded.
func (s *Service) ready(ctx context.Context) (*store.Store, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	return st, s.keys.load(ctx, st, s.now())
}

// Mount registers the public endpoints on the controller's top-level mux.
// api is the full controller handler; tools call it in process.
// Every route is mounted even while MCP is off and gated at request time
// (card ST2), except revocation, which always works.
func (s *Service) Mount(mux *http.ServeMux, api http.Handler) {
	s.api = api
	s.mcp = s.mcpHandler()
	g := s.gate
	mux.Handle("GET "+PRMetadataPath+MCPPath, g(s.prmHandler()))
	mux.Handle("GET "+PRMetadataPath, g(s.prmHandler()))
	mux.Handle("GET "+ASMetadataPath, g(s.public(http.HandlerFunc(s.serveASMetadata))))
	mux.Handle("GET "+JWKSPath, g(s.public(http.HandlerFunc(s.serveJWKS))))
	for _, p := range []string{TokenPath, RegisterPath, RevokePath} {
		mux.Handle("OPTIONS "+p, s.cors(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })))
	}
	mux.Handle("POST "+TokenPath, g(s.cors(http.HandlerFunc(s.serveToken))))
	mux.Handle("POST "+RevokePath, s.cors(http.HandlerFunc(s.serveRevoke)))
	mux.Handle("POST "+RegisterPath, g(s.cors(http.HandlerFunc(s.serveRegister))))
	mux.Handle(MCPPath, g(s.cors(s.mcp)))
}

// ---- clients ----

// client is an OAuth client known to the authorization server.
type client struct {
	ID           string
	Name         string
	Kind         apiv1.MCPClientKind
	RedirectURIs []string
}

// lookupClient finds a configured or registered client.
func (s *Service) lookupClient(ctx context.Context, id string) (*client, error) {
	for _, c := range s.conf().Clients {
		if c.ID == id {
			return &client{ID: c.ID, Name: c.Name, Kind: apiv1.MCPClientConfigured, RedirectURIs: c.RedirectURIs}, nil
		}
	}
	if apiv1.ValidateID(id, apiv1.PrefixMCPClient) != nil {
		return nil, nil
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var (
		c    = client{ID: id, Kind: apiv1.MCPClientRegistered}
		uris string
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT name, redirect_uris FROM mcp_oauth_clients WHERE id = ?`, id).Scan(&c.Name, &uris)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, store.DBError(ctx, err, "read MCP client")
	}
	if err := json.Unmarshal([]byte(uris), &c.RedirectURIs); err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "decode MCP client")
	}
	return &c, nil
}

// redirectAllowed matches a requested redirect URI against the client's
// registered ones: exactly, except that loopback IP literal redirects may
// use any port (RFC 8252 §7.3; native apps bind an ephemeral port).
func (c *client) redirectAllowed(raw string) bool {
	if slices.Contains(c.RedirectURIs, raw) {
		return true
	}
	req, err := url.Parse(raw)
	if err != nil || req.Scheme != "http" {
		return false
	}
	ip := net.ParseIP(req.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	for _, r := range c.RedirectURIs {
		reg, err := url.Parse(r)
		if err != nil || reg.Scheme != "http" || reg.Hostname() != req.Hostname() {
			continue
		}
		if reg.Path == req.Path && reg.RawQuery == req.RawQuery {
			return true
		}
	}
	return false
}

func redirectHost(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	h := u.Hostname()
	ip := net.ParseIP(h)
	return u.Host, h == "localhost" || (ip != nil && ip.IsLoopback())
}

// ---- grants ----

// grant is a stored authorization.
type grant struct {
	ID, UserID, ClientID, ClientName, RedirectHost, Resource string
	ClientKind                                               apiv1.MCPClientKind
	Scopes                                                   []string
	Created, Expires, Used, Revoked                          int64
	LastIP, Reason                                           string
}

const grantCols = `id, user_id, client_id, client_name, client_kind, redirect_host, scopes, resource, created_at, expires_at, last_used_at, last_used_ip, revoked_at, revoke_reason`

func scanGrant(sc interface{ Scan(...any) error }) (grant, error) {
	var (
		g      grant
		scopes string
		kind   string
	)
	if err := sc.Scan(&g.ID, &g.UserID, &g.ClientID, &g.ClientName, &kind, &g.RedirectHost, &scopes, &g.Resource,
		&g.Created, &g.Expires, &g.Used, &g.LastIP, &g.Revoked, &g.Reason); err != nil {
		return g, err
	}
	g.ClientKind = apiv1.MCPClientKind(kind)
	if err := json.Unmarshal([]byte(scopes), &g.Scopes); err != nil {
		return g, apiv1.Wrap(apiv1.CodeInternal, err, "decode grant scopes")
	}
	return g, nil
}

func (g grant) live(now time.Time) bool {
	return g.Revoked == 0 && now.Before(store.FromNanos(g.Expires))
}

func optTime(n int64) *time.Time {
	if n == 0 {
		return nil
	}
	t := store.FromNanos(n)
	return &t
}

func (g grant) doc(u *apiv1.User, now time.Time) apiv1.MCPGrant {
	d := apiv1.MCPGrant{Schema: apiv1.SchemaMCPGrant, ID: g.ID, UserID: g.UserID, ClientID: g.ClientID, ClientName: g.ClientName,
		ClientKind: g.ClientKind, RedirectHost: g.RedirectHost, Scopes: slices.Clone(g.Scopes), EffectiveScopes: []string{},
		State: apiv1.MCPGrantActive, CreatedAt: store.FromNanos(g.Created), ExpiresAt: store.FromNanos(g.Expires),
		LastUsedAt: optTime(g.Used), LastUsedIP: g.LastIP, RevokedAt: optTime(g.Revoked), RevokeReason: g.Reason}
	if d.Scopes == nil {
		d.Scopes = []string{}
	}
	switch {
	case g.Revoked != 0:
		d.State = apiv1.MCPGrantRevoked
	case !now.Before(d.ExpiresAt):
		d.State = apiv1.MCPGrantExpired
	case u != nil:
		d.EffectiveScopes = auth.EffectiveScopes(*u, g.Scopes)
	}
	return d
}

func (s *Service) readGrant(ctx context.Context, id string) (grant, error) {
	st, err := s.store()
	if err != nil {
		return grant{}, err
	}
	var g grant
	err = st.View(ctx, func(r *store.ReadTx) error {
		var err error
		g, err = scanGrant(r.QueryRow(`SELECT `+grantCols+` FROM mcp_oauth_grants WHERE id = ?`, id))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return grant{}, errNoGrant
	}
	if err != nil {
		return grant{}, store.DBError(ctx, err, "read MCP grant")
	}
	return g, nil
}

var errNoGrant = apiv1.NewError(apiv1.CodeUnauthenticated, "the MCP authorization was revoked or has expired; reconnect the client")

func grantEvent(typ string, actor apiv1.Actor, id string, data map[string]any) apiv1.Event {
	ev := apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceMCPGrant, ID: id}}
	if data != nil {
		ev.Data, _ = json.Marshal(data)
	}
	return ev
}

func userActor(id string) apiv1.Actor { return apiv1.Actor{Kind: apiv1.ActorUser, ID: id} }

var systemActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "mcp.oauth"}

// revokeGrant revokes g (no-op when already revoked) and audits it.
func revokeGrant(tx *store.Tx, id, reason string, actor apiv1.Actor, data map[string]any) (bool, error) {
	n, err := tx.Exec(`UPDATE mcp_oauth_grants SET revoked_at = ?, revoke_reason = ? WHERE id = ? AND revoked_at = 0`,
		store.Nanos(tx.Now()), reason, id)
	if err != nil || n == 0 {
		return false, err
	}
	if data == nil {
		data = map[string]any{}
	}
	data["reason"] = reason
	_, err = tx.Append(grantEvent("mcp.grant_revoked", actor, id, data))
	return true, err
}

// prune drops grants expired or revoked long ago and registered clients
// that never got a live grant within a day.
func (s *Service) prune(ctx context.Context) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	cutoff := store.Nanos(s.now().Add(-grantRetention))
	return st.Update(ctx, func(tx *store.Tx) error {
		if _, err := tx.Exec(`DELETE FROM mcp_oauth_grants WHERE expires_at < ? OR (revoked_at != 0 AND revoked_at < ?)`, cutoff, cutoff); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM mcp_oauth_clients WHERE created_at < ? AND id NOT IN (SELECT client_id FROM mcp_oauth_grants)`,
			store.Nanos(s.now().Add(-24*time.Hour)))
		return err
	})
}

// ---- authorization codes (memory only) ----

type authCode struct {
	ClientID, RedirectURI, Challenge, UserID, Resource string
	Scopes                                             []string
	Expires                                            time.Time
	Used                                               bool
	GrantID                                            string
}

func (s *Service) putCode(c *authCode) (string, error) {
	code, err := newSecret(codePrefix)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneCodesLocked()
	if len(s.codes) >= maxCodes {
		return "", apiv1.NewError(apiv1.CodeResourceExhausted, "too many pending authorizations; try again in a minute")
	}
	s.codes[hashSecret(code)] = c
	return code, nil
}

func (s *Service) pruneCodes() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneCodesLocked()
}

func (s *Service) pruneCodesLocked() {
	now := s.now()
	for k, c := range s.codes {
		// Used codes stay until expiry so a replay is detected.
		if !now.Before(c.Expires) {
			delete(s.codes, k)
		}
	}
}

// ---- MCP sessions ----

// newSession builds an MCP server for the grant behind an authenticated
// request.
func (s *Service) newSession(req *http.Request, ti *tokenInfo) *mcp.Server {
	grantID, userID, scopes := ti.grantID, ti.userID, ti.scopes
	attach := func(ctx context.Context) (context.Context, error) {
		p, err := s.principal(ctx, grantID, userID, scopes)
		if err != nil {
			return nil, err
		}
		return auth.WithDelegated(ctx, p), nil
	}
	ctl := &mcpserver.HandlerController{API: s.api, Attach: attach, URL: s.issuer(), RemoteAddr: req.RemoteAddr}
	server, _ := s.reg.NewServer(req.Context(), mcpserver.SessionOptions{
		Controller: ctl, Transport: "streamable-http", Logger: s.log.With("component", "mcp"),
		Identity: func(ctx context.Context) (*apiv1.CredentialIdentity, error) { return s.identity(ctx, grantID, userID) },
	})
	return server
}

// principal re-validates the grant and the user for one API call.
func (s *Service) principal(ctx context.Context, grantID, userID string, scopes []string) (*auth.Principal, error) {
	g, err := s.readGrant(ctx, grantID)
	if err != nil {
		return nil, err
	}
	if !g.live(s.now()) || g.UserID != userID {
		return nil, errNoGrant
	}
	return s.opts.Auth.DelegatedPrincipal(ctx, userID, grantID, intersect(scopes, g.Scopes))
}

// identity describes the grant like an API credential identity, so the
// core tools (eridian_identity, eridian_discover, tool filtering) work
// unchanged.
func (s *Service) identity(ctx context.Context, grantID, userID string) (*apiv1.CredentialIdentity, error) {
	g, err := s.readGrant(ctx, grantID)
	if err != nil {
		return nil, err
	}
	if !g.live(s.now()) || g.UserID != userID {
		return nil, errNoGrant
	}
	p, err := s.opts.Auth.DelegatedPrincipal(ctx, userID, grantID, g.Scopes)
	if err != nil {
		return nil, err
	}
	d := g.doc(&p.User, s.now())
	state := apiv1.APICredentialActive
	return &apiv1.CredentialIdentity{Schema: apiv1.SchemaCredentialIdentity, User: p.User, ServerTime: s.now(),
		Credential: apiv1.APICredential{Schema: apiv1.SchemaAPICredential, ID: g.ID, UserID: g.UserID,
			Name: "MCP client: " + g.ClientName, Permissions: d.Scopes, EffectivePermissions: d.EffectiveScopes,
			Hint: "oauth", State: state, CreatedAt: d.CreatedAt, ExpiresAt: d.ExpiresAt, LastUsedAt: d.LastUsedAt, LastUsedIP: d.LastUsedIP}}, nil
}

func intersect(a, b []string) []string {
	out := []string{}
	for _, x := range a {
		if slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

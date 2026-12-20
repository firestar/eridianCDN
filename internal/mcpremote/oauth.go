package mcpremote

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	apiv1 "eridian/api/v1"
	mauth "eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// oauthError is an RFC 6749 §5.2 error answer.
type oauthError struct {
	Code        string `json:"error"`
	Description string `json:"error_description,omitempty"`
	status      int
}

func (e *oauthError) Error() string { return e.Code + ": " + e.Description }

func oerr(status int, code, desc string) *oauthError {
	return &oauthError{Code: code, Description: desc, status: status}
}

func writeOAuthError(w http.ResponseWriter, err error) {
	var oe *oauthError
	if !errors.As(err, &oe) {
		// Typed controller errors (store unavailable) keep their status.
		status := apiv1.CodeOf(err).HTTPStatus()
		if status < 500 {
			status = http.StatusBadRequest
		}
		oe = oerr(status, "server_error", "the authorization server could not complete the request")
		if apiv1.CodeOf(err) == apiv1.CodeUnavailable {
			oe.Code, oe.Description = "temporarily_unavailable", "the controller is starting; retry shortly"
		}
	}
	if oe.status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="eridian"`)
	}
	writeNoStore(w, oe.status, oe)
}

func writeNoStore(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	httpapi.WriteJSON(w, status, v)
}

// ---- origin and CORS ----

// originAllowed applies the Origin rule of the MCP and OAuth endpoints: no
// Origin (non-browser clients) or an allowed one.
func (s *Service) originAllowed(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return r.Header.Get("Sec-Fetch-Site") != "cross-site"
	}
	o = strings.ToLower(strings.TrimSuffix(o, "/"))
	if s.origins()[o] {
		return true
	}
	// Extra origins are live settings (card ST2).
	for _, a := range s.conf().AllowedOrigins {
		if strings.ToLower(strings.TrimSuffix(a, "/")) == o {
			return true
		}
	}
	return false
}

// cors refuses foreign browser origins (403, DNS rebinding and cross-site
// requests) and answers allowed ones with CORS headers.
func (s *Service) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.originAllowed(r) {
			s.log.Debug("MCP request from a refused origin", "origin", r.Header.Get("Origin"), "path", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32600,"message":"origin not allowed"}}`)
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", o)
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Session-Id, MCP-Protocol-Version, Mcp-Method, Mcp-Name, Last-Event-ID")
			h.Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
			h.Set("Access-Control-Max-Age", "600")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// public adds open CORS to public metadata (RFC 8414/9728 documents).
func (s *Service) public(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "public, max-age=300")
		next.ServeHTTP(w, r)
	})
}

// ---- metadata ----

func (s *Service) scopesSupported() []string { return mauth.GrantablePermissions() }

func (s *Service) prmHandler() http.Handler {
	return auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource: s.resource(), AuthorizationServers: []string{s.issuer()}, ScopesSupported: s.scopesSupported(),
		BearerMethodsSupported: []string{"header"}, ResourceName: "Eridian",
	})
}

func (s *Service) asMetadata() oauthex.AuthServerMeta {
	m := oauthex.AuthServerMeta{
		Issuer: s.issuer(), AuthorizationEndpoint: s.issuer() + AuthorizePath, TokenEndpoint: s.issuer() + TokenPath,
		JWKSURI: s.issuer() + JWKSPath, ScopesSupported: s.scopesSupported(),
		ResponseTypesSupported: []string{"code"}, ResponseModesSupported: []string{"query"},
		GrantTypesSupported:                        []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethodsSupported:          []string{"none"},
		RevocationEndpoint:                         s.issuer() + RevokePath,
		RevocationEndpointAuthMethodsSupported:     []string{"none"},
		CodeChallengeMethodsSupported:              []string{"S256"},
		AuthorizationResponseIssParameterSupported: true,
	}
	if s.conf().DynamicRegistrationEnabled() {
		m.RegistrationEndpoint = s.issuer() + RegisterPath
	}
	return m
}

func (s *Service) serveASMetadata(w http.ResponseWriter, r *http.Request) {
	httpapi.WriteJSON(w, http.StatusOK, s.asMetadata())
}

func (s *Service) serveJWKS(w http.ResponseWriter, r *http.Request) {
	if _, err := s.ready(r.Context()); err != nil {
		httpapi.WriteError(w, err)
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, s.keys.jwks())
}

// ---- dynamic client registration (RFC 7591) ----

type registration struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name,omitempty"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	ResponseTypes           []string `json:"response_types,omitempty"`
	Scope                   string   `json:"scope,omitempty"`
}

type registrationResponse struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
}

func clientIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

// allowRegistration rate-limits registrations per client address.
func (s *Service) allowRegistration(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	keep := s.regs[ip][:0]
	for _, t := range s.regs[ip] {
		if now.Sub(t) < time.Hour {
			keep = append(keep, t)
		}
	}
	if len(keep) >= registrationsPerH {
		s.regs[ip] = keep
		return false
	}
	s.regs[ip] = append(keep, now)
	if len(s.regs) > 10000 {
		clear(s.regs)
	}
	return true
}

func (s *Service) serveRegister(w http.ResponseWriter, r *http.Request) {
	if !s.conf().DynamicRegistrationEnabled() {
		writeNoStore(w, http.StatusForbidden, oerr(0, "access_denied", "dynamic client registration is disabled; ask the operator to add the client in Settings > Remote MCP"))
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		writeNoStore(w, http.StatusBadRequest, oerr(0, "invalid_client_metadata", "Content-Type must be application/json"))
		return
	}
	var reg registration
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil || json.Unmarshal(body, &reg) != nil {
		writeNoStore(w, http.StatusBadRequest, oerr(0, "invalid_client_metadata", "body must be a JSON client metadata document under 16 KiB"))
		return
	}
	if e := checkRegistration(&reg); e != nil {
		writeNoStore(w, http.StatusBadRequest, e)
		return
	}
	ip := clientIP(r)
	if !s.allowRegistration(ip) {
		w.Header().Set("Retry-After", "3600")
		writeNoStore(w, http.StatusTooManyRequests, oerr(0, "invalid_client_metadata", "too many registrations from this address; retry later"))
		return
	}
	st, err := s.store()
	if err != nil {
		writeOAuthError(w, err)
		return
	}
	id := apiv1.NewID(apiv1.PrefixMCPClient)
	now := s.now()
	uris, _ := json.Marshal(reg.RedirectURIs)
	err = st.Update(r.Context(), func(tx *store.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM mcp_oauth_clients`).Scan(&n); err != nil {
			return store.DBError(r.Context(), err, "count MCP clients")
		}
		if n >= maxClients {
			// Make room: registrations that never led to a grant.
			if _, err := tx.Exec(`DELETE FROM mcp_oauth_clients WHERE created_at < ? AND id NOT IN (SELECT client_id FROM mcp_oauth_grants)`,
				store.Nanos(now.Add(-time.Hour))); err != nil {
				return err
			}
			if err := tx.QueryRow(`SELECT COUNT(*) FROM mcp_oauth_clients`).Scan(&n); err != nil {
				return store.DBError(r.Context(), err, "count MCP clients")
			}
			if n >= maxClients {
				return oerr(http.StatusServiceUnavailable, "temporarily_unavailable", "client registration limit reached")
			}
		}
		if _, err := tx.Exec(`INSERT INTO mcp_oauth_clients (id, name, redirect_uris, created_at, client_ip) VALUES (?, ?, ?, ?, ?)`,
			id, reg.ClientName, string(uris), store.Nanos(now), truncate(ip, 64)); err != nil {
			return err
		}
		ev := apiv1.Event{Type: "mcp.client_registered", Source: apiv1.Source{Role: apiv1.RoleController}, Actor: systemActor,
			Subject: apiv1.Subject{Kind: apiv1.ResourceMCPClient, ID: id}}
		ev.Data, _ = json.Marshal(map[string]any{"client_name": reg.ClientName, "redirect_uris": reg.RedirectURIs,
			"client_ip": ip, "user_agent": truncate(r.UserAgent(), 256)})
		_, err := tx.Append(ev)
		return err
	})
	if err != nil {
		writeOAuthError(w, err)
		return
	}
	writeNoStore(w, http.StatusCreated, registrationResponse{ClientID: id, ClientIDIssuedAt: now.Unix(), ClientName: reg.ClientName,
		RedirectURIs: reg.RedirectURIs, TokenEndpointAuthMethod: "none",
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}})
}

func checkRegistration(reg *registration) *oauthError {
	bad := func(code, desc string) *oauthError { return oerr(0, code, desc) }
	if len(reg.RedirectURIs) == 0 || len(reg.RedirectURIs) > 10 {
		return bad("invalid_redirect_uri", "redirect_uris must list 1-10 URIs")
	}
	for _, u := range reg.RedirectURIs {
		if err := config.CheckRedirectURI(u); err != nil {
			return bad("invalid_redirect_uri", "redirect URI "+truncate(u, 200)+": "+err.Error())
		}
	}
	switch reg.TokenEndpointAuthMethod {
	case "", "none":
	default:
		return bad("invalid_client_metadata", "only public clients are supported: token_endpoint_auth_method must be none (PKCE is required)")
	}
	for _, g := range reg.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			return bad("invalid_client_metadata", "grant_types may only hold authorization_code and refresh_token")
		}
	}
	for _, t := range reg.ResponseTypes {
		if t != "code" {
			return bad("invalid_client_metadata", "response_types may only hold code")
		}
	}
	name := strings.TrimSpace(reg.ClientName)
	if name == "" {
		name = "Unnamed MCP client"
	}
	if utf8.RuneCountInString(name) > 100 || !utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return bad("invalid_client_metadata", "client_name must be at most 100 printable characters")
	}
	reg.ClientName = name
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// ---- token endpoint ----

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// formClient reads the public client's ID from the form (or HTTP Basic
// with an empty secret). Client secrets are refused: none were issued.
func formClient(r *http.Request) (string, *oauthError) {
	id := r.PostForm.Get("client_id")
	if u, p, ok := r.BasicAuth(); ok {
		if p != "" || (id != "" && id != u) {
			return "", oerr(http.StatusUnauthorized, "invalid_client", "public clients have no secret")
		}
		id = u
	}
	if r.PostForm.Get("client_secret") != "" {
		return "", oerr(http.StatusUnauthorized, "invalid_client", "public clients have no secret")
	}
	if id == "" {
		return "", oerr(http.StatusUnauthorized, "invalid_client", "client_id is required")
	}
	return id, nil
}

func (s *Service) parseForm(w http.ResponseWriter, r *http.Request) *oauthError {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/x-www-form-urlencoded" {
		return oerr(http.StatusBadRequest, "invalid_request", "Content-Type must be application/x-www-form-urlencoded")
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		return oerr(http.StatusBadRequest, "invalid_request", "malformed form body")
	}
	if len(r.URL.RawQuery) > 0 {
		return oerr(http.StatusBadRequest, "invalid_request", "parameters must be sent in the body, not the query string")
	}
	for k, v := range r.PostForm {
		if len(v) > 1 {
			return oerr(http.StatusBadRequest, "invalid_request", "parameter "+k+" is repeated")
		}
	}
	return nil
}

// checkResource enforces RFC 8707: a token is only for this MCP server.
func (s *Service) checkResource(v string) *oauthError {
	if v != "" && !sameResource(v, s.resource()) {
		return oerr(http.StatusBadRequest, "invalid_target", "resource must be "+s.resource())
	}
	return nil
}

// sameResource compares resource URIs, accepting uppercase scheme/host
// and a trailing slash.
func sameResource(got, want string) bool {
	got = strings.TrimSuffix(got, "/")
	if i := strings.Index(got, "://"); i > 0 {
		rest := got[i+3:]
		host, path, _ := strings.Cut(rest, "/")
		got = strings.ToLower(got[:i]) + "://" + strings.ToLower(host)
		if path != "" {
			got += "/" + path
		}
	}
	return got == want
}

func (s *Service) serveToken(w http.ResponseWriter, r *http.Request) {
	if e := s.parseForm(w, r); e != nil {
		writeOAuthError(w, e)
		return
	}
	cid, e := formClient(r)
	if e != nil {
		writeOAuthError(w, e)
		return
	}
	if e := s.checkResource(r.PostForm.Get("resource")); e != nil {
		writeOAuthError(w, e)
		return
	}
	ctx := r.Context()
	cl, err := s.lookupClient(ctx, cid)
	if err != nil {
		writeOAuthError(w, err)
		return
	}
	if cl == nil {
		writeOAuthError(w, oerr(http.StatusUnauthorized, "invalid_client", "unknown client"))
		return
	}
	var out tokenResponse
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		out, err = s.exchangeCode(ctx, r, cl)
	case "refresh_token":
		out, err = s.refresh(ctx, r, cl)
	case "":
		err = oerr(http.StatusBadRequest, "invalid_request", "grant_type is required")
	default:
		err = oerr(http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
	}
	if err != nil {
		writeOAuthError(w, err)
		return
	}
	writeNoStore(w, http.StatusOK, out)
}

var errBadCode = oerr(http.StatusBadRequest, "invalid_grant", "the authorization code is invalid, expired or already used")

func (s *Service) exchangeCode(ctx context.Context, r *http.Request, cl *client) (tokenResponse, error) {
	code, verifier := r.PostForm.Get("code"), r.PostForm.Get("code_verifier")
	if code == "" || verifier == "" {
		return tokenResponse{}, oerr(http.StatusBadRequest, "invalid_request", "code and code_verifier are required")
	}
	h := hashSecret(code)
	s.mu.Lock()
	ac := s.codes[h]
	var replay string
	switch {
	case ac == nil || !s.now().Before(ac.Expires):
		ac = nil
	case ac.Used:
		replay, ac = ac.GrantID, nil
	default:
		ac.Used = true // single use, even if what follows fails
	}
	s.mu.Unlock()
	if replay != "" {
		// A replayed code: revoke the grant it produced (OAuth 2.1 §4.1.3).
		s.revokeQuietly(ctx, replay, "code_replay")
	}
	if ac == nil {
		return tokenResponse{}, errBadCode
	}
	if ac.ClientID != cl.ID || r.PostForm.Get("redirect_uri") != ac.RedirectURI {
		return tokenResponse{}, errBadCode
	}
	if !validVerifier(verifier) || subtle.ConstantTimeCompare([]byte(pkceS256(verifier)), []byte(ac.Challenge)) != 1 {
		return tokenResponse{}, oerr(http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
	}
	if res := r.PostForm.Get("resource"); res != "" && !sameResource(res, ac.Resource) {
		return tokenResponse{}, oerr(http.StatusBadRequest, "invalid_target", "resource differs from the authorization request")
	}
	st, err := s.ready(ctx)
	if err != nil {
		return tokenResponse{}, err
	}
	p, err := s.opts.Auth.DelegatedPrincipal(ctx, ac.UserID, "", ac.Scopes)
	if err != nil {
		return tokenResponse{}, oerr(http.StatusBadRequest, "invalid_grant", "the approving account is no longer active")
	}
	refresh, err := newSecret(refreshPrefix)
	if err != nil {
		return tokenResponse{}, err
	}
	now := s.now()
	host, _ := redirectHost(ac.RedirectURI)
	g := grant{ID: apiv1.NewID(apiv1.PrefixMCPGrant), UserID: ac.UserID, ClientID: cl.ID, ClientName: cl.Name, ClientKind: cl.Kind,
		RedirectHost: host, Resource: s.resource(), Scopes: ac.Scopes, Created: store.Nanos(now), Expires: store.Nanos(now.Add(s.conf().RefreshTTL()))}
	scopes, _ := json.Marshal(g.Scopes)
	err = st.Update(ctx, func(tx *store.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM mcp_oauth_grants WHERE user_id = ? AND revoked_at = 0 AND expires_at > ?`,
			g.UserID, store.Nanos(now)).Scan(&n); err != nil {
			return store.DBError(ctx, err, "count MCP grants")
		}
		if n >= apiv1.MaxMCPGrants {
			return oerr(http.StatusBadRequest, "invalid_grant", "this account already has the maximum number of connected MCP clients; disconnect one under My account")
		}
		if _, err := tx.Exec(`INSERT INTO mcp_oauth_grants (id, user_id, client_id, client_name, client_kind, redirect_host, scopes, resource,
			refresh_hash, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			g.ID, g.UserID, g.ClientID, g.ClientName, string(g.ClientKind), g.RedirectHost, string(scopes), g.Resource,
			hashSecret(refresh), g.Created, g.Expires); err != nil {
			return err
		}
		if cl.Kind == apiv1.MCPClientRegistered {
			if _, err := tx.Exec(`UPDATE mcp_oauth_clients SET last_used_at = ? WHERE id = ?`, store.Nanos(now), cl.ID); err != nil {
				return err
			}
		}
		_, err := tx.Append(grantEvent("mcp.grant_created", userActor(g.UserID), g.ID, map[string]any{
			"client_id": cl.ID, "client_name": cl.Name, "client_kind": cl.Kind, "redirect_host": host, "scopes": g.Scopes,
			"effective_scopes": p.Session.Permissions, "client_ip": clientIP(r)}))
		return err
	})
	if err != nil {
		return tokenResponse{}, err
	}
	s.mu.Lock()
	ac.GrantID = g.ID
	s.mu.Unlock()
	return s.issue(g, refresh, g.Scopes)
}

// issue signs an access token for g.
func (s *Service) issue(g grant, refresh string, scopes []string) (tokenResponse, error) {
	now := s.now()
	ttl := s.conf().AccessTTL()
	scope := strings.Join(scopes, " ")
	tok, err := s.keys.sign(accessClaims{Issuer: s.issuer(), Audience: audience{s.resource()}, Subject: g.UserID, ClientID: g.ClientID,
		Scope: scope, ID: g.ID, IssuedAt: now.Unix(), Expires: now.Add(ttl).Unix()})
	if err != nil {
		return tokenResponse{}, err
	}
	return tokenResponse{AccessToken: tok, TokenType: "Bearer", ExpiresIn: int64(ttl.Seconds()), RefreshToken: refresh, Scope: scope}, nil
}

var errBadRefresh = oerr(http.StatusBadRequest, "invalid_grant", "the refresh token is invalid, expired or revoked; authorize again")

func (s *Service) refresh(ctx context.Context, r *http.Request, cl *client) (tokenResponse, error) {
	rt := r.PostForm.Get("refresh_token")
	if !strings.HasPrefix(rt, refreshPrefix) || len(rt) > 128 {
		return tokenResponse{}, errBadRefresh
	}
	st, err := s.ready(ctx)
	if err != nil {
		return tokenResponse{}, err
	}
	h := hashSecret(rt)
	next, err := newSecret(refreshPrefix)
	if err != nil {
		return tokenResponse{}, err
	}
	now := s.now()
	var (
		g      grant
		reused bool
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		var err error
		g, err = scanGrant(tx.QueryRow(`SELECT `+grantCols+` FROM mcp_oauth_grants WHERE refresh_hash = ?`, h))
		if errors.Is(err, sql.ErrNoRows) {
			// A rotated-out token presented again: someone holds a copy.
			// Revoke (committed: the closure returns nil) and refuse.
			var id string
			if e := tx.QueryRow(`SELECT id FROM mcp_oauth_grants WHERE prev_refresh_hash = ?`, h).Scan(&id); e == nil {
				reused = true
				_, e := revokeGrant(tx, id, "refresh_token_reuse", systemActor, map[string]any{"client_ip": clientIP(r)})
				return e
			}
			return errBadRefresh
		}
		if err != nil {
			return store.DBError(ctx, err, "read MCP grant")
		}
		if g.ClientID != cl.ID || !g.live(now) {
			return errBadRefresh
		}
		g.Expires = store.Nanos(now.Add(s.conf().RefreshTTL()))
		n, err := tx.Exec(`UPDATE mcp_oauth_grants SET prev_refresh_hash = refresh_hash, refresh_hash = ?, refreshed_at = ?, expires_at = ?
			WHERE id = ? AND refresh_hash = ? AND revoked_at = 0`, hashSecret(next), store.Nanos(now), g.Expires, g.ID, h)
		if err != nil {
			return err
		}
		if n == 0 {
			return errBadRefresh
		}
		return nil
	})
	if err == nil && reused {
		s.log.Warn("MCP refresh token reused; authorization revoked", "client_id", cl.ID, "client_ip", clientIP(r))
		return tokenResponse{}, errBadRefresh
	}
	if err != nil {
		return tokenResponse{}, err
	}
	if _, err := s.opts.Auth.DelegatedPrincipal(ctx, g.UserID, g.ID, g.Scopes); err != nil {
		return tokenResponse{}, errBadRefresh
	}
	scopes := g.Scopes
	if req := r.PostForm.Get("scope"); req != "" {
		// RFC 6749 §6: a refresh may narrow, never widen.
		asked := strings.Fields(req)
		for _, sc := range asked {
			if !slices.Contains(g.Scopes, sc) {
				return tokenResponse{}, oerr(http.StatusBadRequest, "invalid_scope", "a refresh cannot add scope "+truncate(sc, 64)+"; authorize again")
			}
		}
		scopes = intersect(g.Scopes, asked)
	}
	return s.issue(g, next, scopes)
}

func (s *Service) revokeQuietly(ctx context.Context, grantID, reason string) {
	st, err := s.store()
	if err == nil {
		err = st.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
			_, err := revokeGrant(tx, grantID, reason, systemActor, nil)
			return err
		})
	}
	if err != nil {
		s.log.Error("could not revoke MCP grant", "grant_id", grantID, "reason", reason, "err", err)
	}
}

// ---- revocation (RFC 7009) ----

func (s *Service) serveRevoke(w http.ResponseWriter, r *http.Request) {
	if e := s.parseForm(w, r); e != nil {
		writeOAuthError(w, e)
		return
	}
	cid, e := formClient(r)
	if e != nil {
		writeOAuthError(w, e)
		return
	}
	tok := r.PostForm.Get("token")
	if tok == "" {
		writeOAuthError(w, oerr(http.StatusBadRequest, "invalid_request", "token is required"))
		return
	}
	ctx := r.Context()
	st, err := s.ready(ctx)
	if err != nil {
		writeOAuthError(w, err)
		return
	}
	var grantID string
	if strings.HasPrefix(tok, refreshPrefix) {
		_ = st.View(ctx, func(rt *store.ReadTx) error {
			return rt.QueryRow(`SELECT id FROM mcp_oauth_grants WHERE refresh_hash = ? AND client_id = ?`, hashSecret(tok), cid).Scan(&grantID)
		})
	} else if c, err := s.keys.verify(tok, s.issuer(), s.resource(), s.now()); err == nil && c.ClientID == cid {
		grantID = c.ID
	}
	if grantID != "" {
		err = st.Update(ctx, func(tx *store.Tx) error {
			_, err := revokeGrant(tx, grantID, "revoked_by_client", systemActor, map[string]any{"client_id": cid, "client_ip": clientIP(r)})
			return err
		})
		if err != nil {
			writeOAuthError(w, err)
			return
		}
	}
	// RFC 7009 §2.2: unknown tokens are not an error.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

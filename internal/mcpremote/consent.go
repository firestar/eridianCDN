package mcpremote

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// Routes registers the console's OAuth consent and MCP grant API on the
// controller API mux (behind auth.Protect: browser session, CSRF on
// writes; API credentials and MCP grants are refused there by path).
//
//	POST   /api/v1/oauth/authorization/check  eridian.oauth_authorization_request/v1 -> eridian.oauth_authorization_prompt/v1
//	POST   /api/v1/oauth/authorization        eridian.oauth_authorization_decision/v1 -> eridian.oauth_authorization_result/v1
//	GET    /api/v1/me/mcp-grants              Page[eridian.mcp_grant/v1] (newest first)
//	DELETE /api/v1/me/mcp-grants/{id}         revoke -> 204
func (s *Service) Routes(mux *http.ServeMux) {
	mux.Handle("POST /api/v1/oauth/authorization/check", s.gate(session(func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		var req apiv1.OAuthAuthorizationRequest
		if err := readJSON(w, r, apiv1.SchemaOAuthAuthorizationRequest, &req); err != nil {
			return err
		}
		pr, err := s.prompt(r.Context(), p, req)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, pr)
		return nil
	})))
	mux.Handle("POST /api/v1/oauth/authorization", s.gate(session(func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		var d apiv1.OAuthAuthorizationDecision
		if err := readJSON(w, r, apiv1.SchemaOAuthAuthorizationDecision, &d); err != nil {
			return err
		}
		to, err := s.decide(r.Context(), p, d)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.OAuthAuthorizationResult{Schema: apiv1.SchemaOAuthAuthorizationResult, RedirectTo: to})
		return nil
	})))
	// MCP status for the consent page and the console (card ST2): whether
	// the endpoint is on and the live OAuth settings (no secrets).
	mux.Handle("GET /api/v1/oauth/mcp-status", session(func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		c := s.conf()
		st := apiv1.MCPStatus{Schema: apiv1.SchemaMCPStatus, Enabled: c.Enabled, Resource: s.resource(), Issuer: s.issuer(),
			DynamicRegistration: c.DynamicRegistrationEnabled(), Clients: len(c.Clients), AllowedOrigins: append([]string{}, c.AllowedOrigins...),
			AccessTokenTTLSeconds: int64(c.AccessTTL().Seconds()), RefreshTokenTTLSeconds: int64(c.RefreshTTL().Seconds()),
			CanEdit: auth.Allowed(p.User, auth.PermClusterEdit)}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, st)
		return nil
	}))
	mux.Handle("GET /api/v1/me/mcp-grants", session(func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		items, err := s.listGrants(r.Context(), p.User)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.MCPGrant]{Items: items})
		return nil
	}))
	mux.Handle("DELETE /api/v1/me/mcp-grants/{id}", session(func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		if err := s.userRevoke(r.Context(), p.User.ID, r.PathValue("id"), auth.Client(r)); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
}

// session runs f for a browser session principal.
func session(f func(http.ResponseWriter, *http.Request, *auth.Principal) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.PrincipalFrom(r.Context())
		if !ok || p.CredentialID() != "" {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnauthenticated, "sign in to the console first"))
			return
		}
		if err := f(w, r, p); err != nil {
			httpapi.WriteError(w, err)
		}
	})
}

func readJSON(w http.ResponseWriter, r *http.Request, want string, v any) error {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return apiv1.Decode(body, want, v)
}

// checked is a validated authorization request.
type checked struct {
	client   *client
	redirect string
	resource string
	scopes   []string // requested known scopes (defaults when none)
	// fail, when set, is the OAuth error to send back to the client.
	fail *oauthError
}

// check validates an authorization request. A missing or unknown client
// or an unregistered redirect URI is an API error: the browser must not be
// sent anywhere. Other problems are reported to the client through its
// redirect (checked.fail).
func (s *Service) check(ctx context.Context, req apiv1.OAuthAuthorizationRequest) (*checked, error) {
	if req.ClientID == "" {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "the request names no client (client_id is missing)").WithField("client_id")
	}
	cl, err := s.lookupClient(ctx, req.ClientID)
	if err != nil {
		return nil, err
	}
	if cl == nil {
		return nil, apiv1.NewError(apiv1.CodeNotFound, "this MCP client is not registered with this controller; reconnect it from the client").WithField("client_id")
	}
	if req.RedirectURI == "" || !cl.redirectAllowed(req.RedirectURI) {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "the redirect URI is not registered for this client; nothing was sent to it").WithField("redirect_uri")
	}
	c := &checked{client: cl, redirect: req.RedirectURI, resource: s.resource()}
	switch {
	case req.ResponseType != "code":
		c.fail = oerr(0, "unsupported_response_type", "response_type must be code")
	case req.CodeChallenge == "" || req.CodeChallengeMethod != "S256":
		c.fail = oerr(0, "invalid_request", "PKCE with code_challenge_method S256 is required")
	case !validVerifier(req.CodeChallenge):
		c.fail = oerr(0, "invalid_request", "code_challenge is malformed")
	case req.Resource != "" && !sameResource(req.Resource, s.resource()):
		c.fail = oerr(0, "invalid_target", "resource must be "+s.resource())
	}
	known := auth.GrantablePermissions()
	for _, sc := range strings.Fields(req.Scope) {
		// Unknown scopes (openid, offline_access, other servers') are
		// ignored: refresh tokens are always issued.
		if slices.Contains(known, sc) && !slices.Contains(c.scopes, sc) {
			c.scopes = append(c.scopes, sc)
		}
	}
	if len(c.scopes) == 0 {
		c.scopes = auth.DefaultGrants()
	}
	return c, nil
}

// callback builds the client redirect with params, the request's state and
// the issuer (RFC 9207).
func (s *Service) callback(redirect, state string, params url.Values) string {
	u, _ := url.Parse(redirect)
	q := u.Query()
	for k, v := range params {
		q[k] = v
	}
	if state != "" {
		q.Set("state", state)
	}
	q.Set("iss", s.issuer())
	u.RawQuery = q.Encode()
	return u.String()
}

func (s *Service) failURL(c *checked, state string) string {
	v := url.Values{"error": {c.fail.Code}}
	if c.fail.Description != "" {
		v.Set("error_description", c.fail.Description)
	}
	return s.callback(c.redirect, state, v)
}

// prompt describes the request for the consent page.
func (s *Service) prompt(ctx context.Context, p *auth.Principal, req apiv1.OAuthAuthorizationRequest) (apiv1.OAuthAuthorizationPrompt, error) {
	c, err := s.check(ctx, req)
	if err != nil {
		return apiv1.OAuthAuthorizationPrompt{}, err
	}
	host, loop := redirectHost(c.redirect)
	out := apiv1.OAuthAuthorizationPrompt{Schema: apiv1.SchemaOAuthAuthorizationPrompt, Resource: s.resource(), User: p.User,
		Client: apiv1.OAuthClientInfo{ID: c.client.ID, Name: c.client.Name, Kind: c.client.Kind, RedirectURI: c.redirect,
			RedirectHost: host, Loopback: loop}, Scopes: []apiv1.OAuthScopeChoice{}}
	if c.fail != nil {
		out.ErrorRedirect, out.ErrorMessage = s.failURL(c, req.State), c.fail.Description
		return out, nil
	}
	for _, sc := range auth.GrantablePermissions() {
		out.Scopes = append(out.Scopes, apiv1.OAuthScopeChoice{Name: sc, Requested: slices.Contains(c.scopes, sc),
			Held: auth.Allowed(p.User, auth.Permission(sc))})
	}
	return out, nil
}

// decide records the user's answer and returns where the browser goes.
func (s *Service) decide(ctx context.Context, p *auth.Principal, d apiv1.OAuthAuthorizationDecision) (string, error) {
	c, err := s.check(ctx, d.Request)
	if err != nil {
		return "", err
	}
	state := d.Request.State
	if c.fail != nil {
		return s.failURL(c, state), nil
	}
	if !d.Approve {
		ev := grantEvent("mcp.authorization_denied", userActor(p.User.ID), "", map[string]any{
			"client_id": c.client.ID, "client_name": c.client.Name})
		ev.Subject = apiv1.Subject{Kind: apiv1.ResourceMCPClient, ID: c.client.ID}
		s.audit(ctx, ev)
		return s.callback(c.redirect, state, url.Values{"error": {"access_denied"}, "error_description": {"the user declined"}}), nil
	}
	want := c.scopes
	if len(d.Scopes) > 0 {
		want = nil
		for _, sc := range d.Scopes {
			if !slices.Contains(auth.GrantablePermissions(), sc) {
				return "", apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown scope %q", truncate(sc, 64)).WithField("scopes")
			}
			if !slices.Contains(want, sc) {
				want = append(want, sc)
			}
		}
	}
	var granted []string
	for _, sc := range auth.GrantablePermissions() {
		if slices.Contains(want, sc) && auth.Allowed(p.User, auth.Permission(sc)) {
			granted = append(granted, sc)
		}
	}
	if len(granted) == 0 {
		return "", apiv1.NewError(apiv1.CodePermissionDenied, "select at least one permission your account holds").WithField("scopes")
	}
	if n, err := s.activeGrants(ctx, p.User.ID); err != nil {
		return "", err
	} else if n >= apiv1.MaxMCPGrants {
		return "", apiv1.Errorf(apiv1.CodeResourceExhausted, "you already have %d connected MCP clients; disconnect one under My account first", n)
	}
	code, err := s.putCode(&authCode{ClientID: c.client.ID, RedirectURI: c.redirect, Challenge: d.Request.CodeChallenge,
		UserID: p.User.ID, Resource: c.resource, Scopes: granted, Expires: s.now().Add(codeTTL)})
	if err != nil {
		return "", err
	}
	return s.callback(c.redirect, state, url.Values{"code": {code}}), nil
}

func (s *Service) audit(ctx context.Context, ev apiv1.Event) {
	st, err := s.store()
	if err == nil {
		_, err = st.Append(context.WithoutCancel(ctx), ev)
	}
	if err != nil {
		s.log.Error("audit write failed", "type", ev.Type, "err", err)
	}
}

func (s *Service) activeGrants(ctx context.Context, userID string) (int, error) {
	st, err := s.store()
	if err != nil {
		return 0, err
	}
	var n int
	err = st.View(ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT COUNT(*) FROM mcp_oauth_grants WHERE user_id = ? AND revoked_at = 0 AND expires_at > ?`,
			userID, store.Nanos(s.now())).Scan(&n)
	})
	return n, store.DBError(ctx, err, "count MCP grants")
}

func (s *Service) listGrants(ctx context.Context, u apiv1.User) ([]apiv1.MCPGrant, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	out := []apiv1.MCPGrant{}
	now := s.now()
	err = st.View(ctx, func(r *store.ReadTx) error {
		rows, err := r.Query(`SELECT `+grantCols+` FROM mcp_oauth_grants WHERE user_id = ? ORDER BY created_at DESC LIMIT 200`, u.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			g, err := scanGrant(rows)
			if err != nil {
				return store.DBError(ctx, err, "read MCP grants")
			}
			out = append(out, g.doc(&u, now))
		}
		return store.DBError(ctx, rows.Err(), "read MCP grants")
	})
	return out, err
}

func (s *Service) userRevoke(ctx context.Context, userID, id string, c auth.ClientInfo) error {
	if apiv1.ValidateID(id, apiv1.PrefixMCPGrant) != nil {
		return apiv1.Errorf(apiv1.CodeNotFound, "MCP authorization %s not found", truncate(id, 64))
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		var revok int64
		err := tx.QueryRow(`SELECT revoked_at FROM mcp_oauth_grants WHERE id = ? AND user_id = ?`, id, userID).Scan(&revok)
		if errors.Is(err, sql.ErrNoRows) {
			return apiv1.Errorf(apiv1.CodeNotFound, "MCP authorization %s not found", id)
		}
		if err != nil {
			return store.DBError(ctx, err, "read MCP grant")
		}
		_, err = revokeGrant(tx, id, "revoked_by_user", userActor(userID), map[string]any{"client_ip": c.IP})
		return err
	})
}

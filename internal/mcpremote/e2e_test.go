package mcpremote_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/httpapi"
	"eridian/internal/mcpremote"
	"eridian/internal/mcpserver"
	"eridian/internal/roles/controller"
	"eridian/internal/shares"
	"eridian/internal/store"
)

const password = "correct horse battery"

// redirect is the test client's loopback callback; nothing listens on it:
// the fetcher reads the code from the consent API's redirect target.
const redirect = "http://127.0.0.1:47123/callback"

type shareRow struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type listIn struct {
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type createIn struct {
	Name string `json:"name" jsonschema:"share name"`
}

// testModule is a feature-style module backed by real controller routes.
func testModule(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_test_shares", Description: "List shares.", Group: mcpserver.GroupFleet,
		Permissions: []string{"cluster.read"}, ReadOnly: true, Schema: mcpserver.PageSchema},
		func(ctx context.Context, c *mcpserver.Call, in listIn) (mcpserver.Page[shareRow], error) {
			return mcpserver.ListControllerPage[shareRow](ctx, c.Controller, "/api/v1/shares", nil, in.Cursor, in.Limit)
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_test_create_share", Description: "Create a share.", Group: mcpserver.GroupFleet,
		Permissions: []string{"cluster.edit"}},
		func(ctx context.Context, c *mcpserver.Call, in createIn) (shareRow, error) {
			var out shareRow
			err := c.Controller.Call(ctx, mcpserver.Request{Method: "POST", Path: "/api/v1/shares",
				Body: apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: in.Name}}, &out)
			return out, err
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_test_session", Description: "Calls a browser-only route.", Group: mcpserver.GroupFleet,
		Permissions: []string{"cluster.read"}, ReadOnly: true},
		func(ctx context.Context, c *mcpserver.Call, _ struct{}) (map[string]any, error) {
			var out map[string]any
			err := c.Controller.Call(ctx, mcpserver.Request{Path: "/api/v1/me/api-credentials"}, &out)
			return out, err
		})
}

// fixture: a real controller handler (auth, shares, remote MCP) on an
// isolated httptest TLS server; its URL is the OAuth issuer.
type fixture struct {
	t   *testing.T
	srv *httptest.Server
	st  *store.Store
	rm  *mcpremote.Service
}

type user struct {
	apiv1.User
	cookie *http.Cookie
	csrf   string
}

func newFixture(t *testing.T, mut func(*config.MCP)) *fixture {
	t.Helper()
	return newFixtureModules(t, mut, testModule)
}

// newFixtureModules serves modules on /mcp (parity_test.go: the real
// mcpmodules.All()).
func newFixtureModules(t *testing.T, mut func(*config.MCP), modules ...mcpserver.Module) *fixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	a := auth.New(auth.Static(st), auth.Options{Hasher: auth.Hasher{Iterations: 1000}})
	sh := shares.New(auth.Static(st), shares.Options{})
	health := httpapi.NewHealth(apiv1.RoleController)
	health.Set(apiv1.HealthOK)
	var h http.Handler
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	cfg := &config.MCP{Enabled: true}
	if mut != nil {
		mut(cfg)
	}
	rm := mcpremote.New(mcpremote.Options{Config: cfg, PublicURL: srv.URL, Auth: a, Store: auth.Static(st),
		Modules: modules})
	h = controller.HandlerMCP(health, a, rm, func(mux *http.ServeMux) { sh.Routes(mux, a) })
	return &fixture{t: t, srv: srv, st: st, rm: rm}
}

// owner bootstraps the owner account and returns its session.
func (f *fixture) owner() *user {
	f.t.Helper()
	a := auth.New(auth.Static(f.st), auth.Options{Hasher: auth.Hasher{Iterations: 1000}})
	tok, err := a.EnsureBootstrapToken(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	res, body := f.do(nil, "POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: tok,
		Email: "owner@example.com", DisplayName: "Owner", Password: password}, "")
	return f.session(res, body)
}

// member stores an operator/viewer account directly and signs it in.
func (f *fixture) member(email string, role apiv1.UserRole) *user {
	f.t.Helper()
	u := apiv1.User{Schema: apiv1.SchemaUser, ID: apiv1.NewID(apiv1.PrefixUser), Email: email, DisplayName: "Member",
		Role: role, Status: apiv1.UserActive}
	hash, _ := auth.Hasher{Iterations: 1000}.Hash(password)
	err := f.st.Update(context.Background(), func(tx *store.Tx) error {
		u.CreatedAt = tx.Now()
		doc, _ := json.Marshal(u)
		if _, err := tx.Create(apiv1.ResourceUser, u.ID, doc, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}}); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO auth_credentials (user_id, login, password_hash, updated_at) VALUES (?, ?, ?, 0)`, u.ID, u.Email, hash)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	res, body := f.do(nil, "POST", "/api/v1/session", apiv1.Login{Schema: apiv1.SchemaLogin, Email: email, Password: password}, "")
	return f.session(res, body)
}

func (f *fixture) session(res *http.Response, body []byte) *user {
	f.t.Helper()
	var sess apiv1.Session
	if err := apiv1.Decode(body, apiv1.SchemaSession, &sess); err != nil {
		f.t.Fatalf("sign in: %d %v %s", res.StatusCode, err, body)
	}
	u := &user{User: sess.User, csrf: sess.CSRFToken}
	for _, c := range res.Cookies() {
		if c.Name == auth.CookieName || c.Name == auth.SecureCookieName {
			u.cookie = c
		}
	}
	if u.cookie == nil {
		f.t.Fatal("no session cookie")
	}
	return u
}

// setUser changes a stored account (role or status), as an admin would.
func (f *fixture) setUser(id string, mut func(*apiv1.User)) {
	f.t.Helper()
	err := f.st.Update(context.Background(), func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceUser, id)
		if err != nil {
			return err
		}
		var u apiv1.User
		_ = json.Unmarshal(res.Data, &u)
		mut(&u)
		doc, _ := json.Marshal(u)
		_, err = tx.Update(apiv1.ResourceUser, id, res.Revision, doc, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// do sends a request as u (session cookie + CSRF), with a bearer token, or
// anonymously.
func (f *fixture) do(u *user, method, path string, body any, bearer string, hdr ...string) (*http.Response, []byte) {
	f.t.Helper()
	var rd io.Reader
	ct := ""
	switch b := body.(type) {
	case nil:
	case url.Values:
		rd, ct = strings.NewReader(b.Encode()), "application/x-www-form-urlencoded"
	case []byte:
		rd, ct = bytes.NewReader(b), "application/json"
	default:
		j, _ := json.Marshal(b)
		rd, ct = bytes.NewReader(j), "application/json"
	}
	req, _ := http.NewRequest(method, f.srv.URL+path, rd)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if u != nil {
		req.AddCookie(u.cookie)
		req.Header.Set(apiv1.CSRFHeader, u.csrf)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := f.srv.Client().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

// consent plays the console consent page for u: it approves (with scopes)
// or denies the authorization request in authURL and returns the redirect.
func (f *fixture) consent(u *user, authURL string, approve bool, scopes ...string) *url.URL {
	f.t.Helper()
	au, err := url.Parse(authURL)
	if err != nil || au.Path != mcpremote.AuthorizePath || !strings.HasPrefix(authURL, f.srv.URL) {
		f.t.Fatalf("authorization URL %q", authURL)
	}
	q := au.Query()
	req := apiv1.OAuthAuthorizationRequest{Schema: apiv1.SchemaOAuthAuthorizationRequest, ResponseType: q.Get("response_type"),
		ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"), Scope: q.Get("scope"), State: q.Get("state"),
		CodeChallenge: q.Get("code_challenge"), CodeChallengeMethod: q.Get("code_challenge_method"), Resource: q.Get("resource")}
	res, body := f.do(u, "POST", "/api/v1/oauth/authorization/check", req, "")
	var pr apiv1.OAuthAuthorizationPrompt
	if res.StatusCode != 200 || apiv1.Decode(body, apiv1.SchemaOAuthAuthorizationPrompt, &pr) != nil || pr.ErrorRedirect != "" {
		f.t.Fatalf("check: %d %s", res.StatusCode, body)
	}
	if pr.Client.Kind != apiv1.MCPClientRegistered || !pr.Client.Loopback || pr.Client.RedirectHost != "127.0.0.1:47123" || pr.Resource != f.srv.URL+"/mcp" {
		f.t.Fatalf("prompt: %+v", pr)
	}
	res, body = f.do(u, "POST", "/api/v1/oauth/authorization", apiv1.OAuthAuthorizationDecision{
		Schema: apiv1.SchemaOAuthAuthorizationDecision, Request: req, Approve: approve, Scopes: scopes}, "")
	var out apiv1.OAuthAuthorizationResult
	if res.StatusCode != 200 || apiv1.Decode(body, apiv1.SchemaOAuthAuthorizationResult, &out) != nil {
		f.t.Fatalf("decision: %d %s", res.StatusCode, body)
	}
	to, _ := url.Parse(out.RedirectTo)
	if !strings.HasPrefix(out.RedirectTo, redirect+"?") || to.Query().Get("state") != q.Get("state") || to.Query().Get("iss") != f.srv.URL {
		f.t.Fatalf("redirect %s", out.RedirectTo)
	}
	return to
}

// agent is a real SDK client authorizing with dynamic registration, PKCE
// and the resource parameter through the consent page as u.
type agent struct {
	cs      *mcp.ClientSession
	oauth   *sdkauth.AuthorizationCodeHandler
	mu      sync.Mutex
	changed int
	asks    int
}

func (f *fixture) connect(u *user, scopes ...string) *agent {
	f.t.Helper()
	ag := &agent{}
	oh, err := sdkauth.NewAuthorizationCodeHandler(&sdkauth.AuthorizationCodeHandlerConfig{
		DynamicClientRegistrationConfig: &sdkauth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			RedirectURIs: []string{redirect}, ClientName: "Test agent", TokenEndpointAuthMethod: "none",
			GrantTypes: []string{"authorization_code", "refresh_token"}}},
		RedirectURL: redirect, Client: f.srv.Client(),
		AuthorizationCodeFetcher: func(ctx context.Context, args *sdkauth.AuthorizationArgs) (*sdkauth.AuthorizationResult, error) {
			ag.mu.Lock()
			ag.asks++
			ag.mu.Unlock()
			to := f.consent(u, args.URL, true, scopes...)
			q := to.Query()
			return &sdkauth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
		},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	ag.oauth = oh
	c := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
			ag.mu.Lock()
			ag.changed++
			ag.mu.Unlock()
		}})
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: f.srv.URL + "/mcp",
		HTTPClient: f.srv.Client(), OAuthHandler: oh, MaxRetries: -1}, nil)
	if err != nil {
		f.t.Fatalf("connect: %v", err)
	}
	f.t.Cleanup(func() { cs.Close() })
	ag.cs = cs
	return ag
}

func (ag *agent) token(t *testing.T) (access, refresh string) {
	t.Helper()
	ts, err := ag.oauth.TokenSource(context.Background())
	if err != nil || ts == nil {
		t.Fatalf("token source: %v", err)
	}
	tok, err := ts.Token()
	if err != nil {
		t.Fatal(err)
	}
	return tok.AccessToken, tok.RefreshToken
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tl := range res.Tools {
		out = append(out, tl.Name)
	}
	return out
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := ""
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcp.TextContent); ok {
			text = tc.Text
		}
	}
	return res, text
}

// rawMCP posts one JSON-RPC message to /mcp with tok.
func (f *fixture) rawMCP(tok, session string, msg string, hdr ...string) (*http.Response, []byte) {
	h := append([]string{"Accept", "application/json, text/event-stream", "MCP-Protocol-Version", "2025-11-25"}, hdr...)
	if session != "" {
		h = append(h, "Mcp-Session-Id", session)
	}
	return f.do(nil, "POST", "/mcp", []byte(msg), tok, h...)
}

func TestDiscoveryAndChallenges(t *testing.T) {
	f := newFixture(t, nil)
	res, _ := f.do(nil, "POST", "/mcp", []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), "")
	www := res.Header.Get("WWW-Authenticate")
	if res.StatusCode != 401 || !strings.Contains(www, `resource_metadata="`+f.srv.URL+`/.well-known/oauth-protected-resource/mcp"`) ||
		!strings.Contains(www, `scope="audit.read team.read cluster.read customer.read service.read dns.read"`) {
		t.Fatalf("anonymous: %d %q", res.StatusCode, www)
	}
	for _, p := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"} {
		res, body := f.do(nil, "GET", p, nil, "")
		var prm oauthex.ProtectedResourceMetadata
		if res.StatusCode != 200 || json.Unmarshal(body, &prm) != nil || prm.Resource != f.srv.URL+"/mcp" ||
			!slices.Equal(prm.AuthorizationServers, []string{f.srv.URL}) || !slices.Contains(prm.ScopesSupported, "cluster.edit") {
			t.Fatalf("%s: %d %s", p, res.StatusCode, body)
		}
	}
	res, body := f.do(nil, "GET", "/.well-known/oauth-authorization-server", nil, "")
	var as oauthex.AuthServerMeta
	if res.StatusCode != 200 || json.Unmarshal(body, &as) != nil || as.Issuer != f.srv.URL || as.TokenEndpoint != f.srv.URL+"/oauth/token" ||
		as.AuthorizationEndpoint != f.srv.URL+"/oauth/authorize" || !slices.Equal(as.CodeChallengeMethodsSupported, []string{"S256"}) ||
		as.RegistrationEndpoint == "" || !as.AuthorizationResponseIssParameterSupported || slices.Contains(as.ScopesSupported, "team.manage") {
		t.Fatalf("AS metadata: %d %s", res.StatusCode, body)
	}
	if res, body := f.do(nil, "GET", "/oauth/jwks", nil, ""); res.StatusCode != 200 || !strings.Contains(string(body), `"crv":"P-256"`) {
		t.Fatalf("jwks: %d %s", res.StatusCode, body)
	}
	// A token in the query string is refused outright.
	if res, _ := f.do(nil, "POST", "/mcp?access_token=x", []byte(`{}`), ""); res.StatusCode != 400 {
		t.Fatalf("query token: %d", res.StatusCode)
	}
	// Foreign browser origins are refused before anything else.
	if res, _ := f.do(nil, "POST", "/mcp", []byte(`{}`), "", "Origin", "https://evil.example"); res.StatusCode != 403 {
		t.Fatalf("foreign origin: %d", res.StatusCode)
	}
	if res, _ := f.do(nil, "POST", "/oauth/token", url.Values{"grant_type": {"refresh_token"}}, "", "Origin", "https://evil.example"); res.StatusCode != 403 {
		t.Fatalf("foreign origin token endpoint: %d", res.StatusCode)
	}
	// The console page path is the SPA.
	if res, body := f.do(nil, "GET", "/oauth/authorize?client_id=x", nil, ""); res.StatusCode != 200 || !strings.Contains(string(body), "<div id=\"root\"") {
		t.Fatalf("consent page: %d", res.StatusCode)
	}
}

func TestRemoteMCPOAuthEndToEnd(t *testing.T) {
	f := newFixture(t, nil)
	owner := f.owner()
	op := f.member("op@example.com", apiv1.UserOperator)

	// Read-only authorization: the edit tool is not listed.
	ag := f.connect(op, "cluster.read")
	names := toolNames(t, ag.cs)
	if !slices.Contains(names, "eridian_test_shares") || slices.Contains(names, "eridian_test_create_share") {
		t.Fatalf("read-only tools: %v", names)
	}
	_, text := callTool(t, ag.cs, "eridian_identity", map[string]any{})
	var id struct {
		Credential apiv1.APICredential `json:"credential"`
		Owner      struct {
			ID   string `json:"id"`
			Role string `json:"role"`
		} `json:"owner"`
	}
	if err := json.Unmarshal([]byte(text), &id); err != nil || !strings.HasPrefix(id.Credential.ID, "mcpg_") || id.Owner.ID != op.ID ||
		!slices.Equal(id.Credential.EffectivePermissions, []string{"cluster.read"}) {
		t.Fatalf("identity: %v %s", err, text)
	}
	if res, text := callTool(t, ag.cs, "eridian_test_shares", map[string]any{}); res.IsError {
		t.Fatalf("list shares: %s", text)
	}
	// Browser-only routes stay closed to the delegated principal.
	if res, text := callTool(t, ag.cs, "eridian_test_session", map[string]any{}); !res.IsError || !strings.Contains(text, "permission_denied") {
		t.Fatalf("browser-only route: %s", text)
	}

	access, refresh := ag.token(t)
	// The access token is a JWT for this resource only: the controller API
	// refuses it (no passthrough into the REST API).
	if res, body := f.do(nil, "GET", "/api/v1/shares", nil, access); res.StatusCode != 401 {
		t.Fatalf("MCP token on the REST API: %d %s", res.StatusCode, body)
	}
	// An API credential is not accepted by the MCP endpoint.
	res, body := f.do(op, "POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
		Name: "script", Password: password}, "")
	var sec apiv1.APICredentialSecret
	if res.StatusCode != 201 || apiv1.Decode(body, apiv1.SchemaAPICredentialSecret, &sec) != nil {
		t.Fatalf("credential: %d %s", res.StatusCode, body)
	}
	if res, _ := f.rawMCP(sec.Token, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); res.StatusCode != 401 ||
		!strings.Contains(res.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("API credential on /mcp: %d", res.StatusCode)
	}
	// A tampered token fails signature checks.
	if res, _ := f.rawMCP(access[:len(access)-4]+"AAAA", "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); res.StatusCode != 401 {
		t.Fatalf("tampered token: %d", res.StatusCode)
	}

	// Step-up: calling a tool the account may use but the token lacks
	// scope for answers 403 insufficient_scope naming the union.
	for _, name := range []string{"eridian_test_create_share"} {
		res, _ = f.rawMCP(access, ag.cs.ID(), `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"`+name+`","arguments":{"name":"x"}}}`)
		if www := res.Header.Get("WWW-Authenticate"); res.StatusCode != 403 || !strings.Contains(www, `error="insufficient_scope"`) ||
			!strings.Contains(www, `scope="cluster.read cluster.edit"`) {
			t.Fatalf("step-up %s: %d %q", name, res.StatusCode, www)
		}
	}

	// Sessions are bound to their grant: another grant's token cannot use
	// this session ID.
	other := f.connect(owner)
	otherAccess, _ := other.token(t)
	if res, body := f.rawMCP(otherAccess, ag.cs.ID(), `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`); res.StatusCode != 403 {
		t.Fatalf("session hijack: %d %s", res.StatusCode, body)
	}

	// Refresh rotation; replaying the old refresh token revokes the grant.
	tr := func(v url.Values) (int, map[string]any) {
		res, body := f.do(nil, "POST", "/oauth/token", v, "")
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("token answer cacheable: %v", res.Header)
		}
		return res.StatusCode, m
	}
	clientID := func(tok string) string {
		parts := strings.Split(tok, ".")
		raw, _ := b64(parts[1])
		var c struct {
			ClientID string `json:"client_id"`
			Aud      string `json:"aud"`
			Iss      string `json:"iss"`
		}
		_ = json.Unmarshal(raw, &c)
		if c.Aud != f.srv.URL+"/mcp" || c.Iss != f.srv.URL {
			t.Fatalf("token claims: %+v", c)
		}
		return c.ClientID
	}(access)
	if code, m := tr(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID},
		"resource": {"https://elsewhere.example/mcp"}}); code != 400 || m["error"] != "invalid_target" {
		t.Fatalf("foreign resource: %d %v", code, m)
	}
	code, m := tr(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}, "resource": {f.srv.URL + "/mcp"}})
	if code != 200 || m["refresh_token"] == refresh || m["access_token"] == "" || m["token_type"] != "Bearer" {
		t.Fatalf("refresh: %d %v", code, m)
	}
	fresh := m["access_token"].(string)
	if res, _ := f.rawMCP(fresh, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); res.StatusCode == 401 {
		t.Fatal("refreshed token refused")
	}
	if code, m := tr(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}}); code != 400 || m["error"] != "invalid_grant" {
		t.Fatalf("refresh reuse: %d %v", code, m)
	}
	if res, _ := f.rawMCP(fresh, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); res.StatusCode != 401 {
		t.Fatalf("grant must be revoked after refresh reuse: %d", res.StatusCode)
	}
	var grants apiv1.Page[apiv1.MCPGrant]
	res, body = f.do(op, "GET", "/api/v1/me/mcp-grants", nil, "")
	if json.Unmarshal(body, &grants) != nil || len(grants.Items) != 1 || grants.Items[0].State != apiv1.MCPGrantRevoked ||
		grants.Items[0].RevokeReason != "refresh_token_reuse" || grants.Items[0].ClientName != "Test agent" {
		t.Fatalf("grants: %d %s", res.StatusCode, body)
	}
	evs := f.events("mcp.")
	if !slices.Contains(evs, "mcp.client_registered") || !slices.Contains(evs, "mcp.grant_created") || !slices.Contains(evs, "mcp.grant_revoked") {
		t.Fatalf("audit: %v", evs)
	}
}

func TestCurrentAccountScopesPerCall(t *testing.T) {
	f := newFixture(t, nil)
	f.owner()
	op := f.member("op@example.com", apiv1.UserOperator)
	ag := f.connect(op, "cluster.read", "cluster.edit")
	if names := toolNames(t, ag.cs); !slices.Contains(names, "eridian_test_create_share") {
		t.Fatalf("edit tool missing: %v", names)
	}
	if res, text := callTool(t, ag.cs, "eridian_test_create_share", map[string]any{"name": "first"}); res.IsError {
		t.Fatalf("create: %s", text)
	}
	// Demoted to viewer: the next call is refused by the controller even
	// though the grant still names cluster.edit.
	f.setUser(op.ID, func(u *apiv1.User) { u.Role = apiv1.UserViewer })
	if res, text := callTool(t, ag.cs, "eridian_test_create_share", map[string]any{"name": "second"}); !res.IsError || !strings.Contains(text, "permission_denied") {
		t.Fatalf("demoted call: %s", text)
	}
	if names := toolNames(t, ag.cs); slices.Contains(names, "eridian_test_create_share") {
		t.Fatalf("edit tool still listed after demotion: %v", names)
	}
	var grants apiv1.Page[apiv1.MCPGrant]
	_, body := f.do(op, "GET", "/api/v1/me/mcp-grants", nil, "")
	if json.Unmarshal(body, &grants) != nil || len(grants.Items) != 1 || !slices.Equal(grants.Items[0].EffectiveScopes, []string{"cluster.read"}) {
		t.Fatalf("effective scopes: %s", body)
	}
	// Disabled: every request is unauthenticated.
	access, _ := ag.token(t)
	f.setUser(op.ID, func(u *apiv1.User) { u.Status = apiv1.UserDisabled })
	if res, _ := f.rawMCP(access, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); res.StatusCode != 401 {
		t.Fatalf("disabled account: %d", res.StatusCode)
	}
}

func TestUserRevocationAndCodeRules(t *testing.T) {
	f := newFixture(t, nil)
	owner := f.owner()
	ag := f.connect(owner)
	access, _ := ag.token(t)
	var grants apiv1.Page[apiv1.MCPGrant]
	_, body := f.do(owner, "GET", "/api/v1/me/mcp-grants", nil, "")
	if json.Unmarshal(body, &grants) != nil || len(grants.Items) != 1 ||
		!slices.Equal(grants.Items[0].Scopes, []string{"audit.read", "team.read", "cluster.read", "customer.read", "service.read", "dns.read"}) {
		t.Fatalf("default scopes: %s", body)
	}
	// Grant management is browser-only: any bearer (MCP token or API
	// credential) is refused on /api/v1/me/... before authentication.
	for _, b := range []string{access, "erdk1_" + strings.Repeat("A", 43)} {
		if res, _ := f.do(nil, "GET", "/api/v1/me/mcp-grants", nil, b); res.StatusCode != 403 {
			t.Fatalf("bearer on grant list: %d", res.StatusCode)
		}
	}
	if res, body := f.do(owner, "DELETE", "/api/v1/me/mcp-grants/"+grants.Items[0].ID, nil, ""); res.StatusCode != 204 {
		t.Fatalf("revoke: %d %s", res.StatusCode, body)
	}
	if res, _ := f.rawMCP(access, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); res.StatusCode != 401 {
		t.Fatalf("revoked grant: %d", res.StatusCode)
	}

	// Manual flow: register, consent, then the code rules.
	res, body := f.do(nil, "POST", "/oauth/register", map[string]any{"redirect_uris": []string{redirect}, "client_name": "Manual"}, "")
	var reg struct {
		ClientID string `json:"client_id"`
	}
	if res.StatusCode != 201 || json.Unmarshal(body, &reg) != nil || !strings.HasPrefix(reg.ClientID, "mcpc_") {
		t.Fatalf("register: %d %s", res.StatusCode, body)
	}
	for name, md := range map[string]map[string]any{
		"http redirect":  {"redirect_uris": []string{"http://example.com/cb"}},
		"secret client":  {"redirect_uris": []string{redirect}, "token_endpoint_auth_method": "client_secret_basic"},
		"implicit grant": {"redirect_uris": []string{redirect}, "grant_types": []string{"implicit"}},
		"no redirect":    {"client_name": "x"},
	} {
		if res, body := f.do(nil, "POST", "/oauth/register", md, ""); res.StatusCode != 400 {
			t.Errorf("%s: %d %s", name, res.StatusCode, body)
		}
	}
	verifier := strings.Repeat("v", 50)
	sum := sha256Sum(verifier)
	authURL := f.srv.URL + "/oauth/authorize?" + url.Values{"response_type": {"code"}, "client_id": {reg.ClientID},
		"redirect_uri": {redirect}, "state": {"s1"}, "code_challenge": {sum}, "code_challenge_method": {"S256"},
		"resource": {f.srv.URL + "/mcp"}, "scope": {"cluster.read openid"}}.Encode()

	// Unknown redirect URIs never redirect.
	bad := apiv1.OAuthAuthorizationRequest{Schema: apiv1.SchemaOAuthAuthorizationRequest, ResponseType: "code", ClientID: reg.ClientID,
		RedirectURI: "https://attacker.example/cb", CodeChallenge: sum, CodeChallengeMethod: "S256"}
	if res, body := f.do(owner, "POST", "/api/v1/oauth/authorization/check", bad, ""); res.StatusCode != 400 {
		t.Fatalf("foreign redirect: %d %s", res.StatusCode, body)
	}
	// Missing PKCE is reported back to the client.
	bad.RedirectURI, bad.CodeChallenge, bad.State = redirect, "", "s2"
	var pr apiv1.OAuthAuthorizationPrompt
	_, body = f.do(owner, "POST", "/api/v1/oauth/authorization/check", bad, "")
	if json.Unmarshal(body, &pr) != nil || !strings.Contains(pr.ErrorRedirect, "error=invalid_request") || !strings.Contains(pr.ErrorRedirect, "state=s2") {
		t.Fatalf("no PKCE: %s", body)
	}
	// Consent needs a session; API credentials are refused by path.
	if res, _ := f.do(nil, "POST", "/api/v1/oauth/authorization/check", bad, ""); res.StatusCode != 401 {
		t.Fatalf("anonymous consent: %d", res.StatusCode)
	}
	// Deny.
	to := f.consent(owner, authURL, false)
	if to.Query().Get("error") != "access_denied" || to.Query().Get("code") != "" {
		t.Fatalf("deny: %s", to)
	}
	// Approve; the unknown openid scope is ignored.
	code := f.consent(owner, authURL, true).Query().Get("code")
	tok := func(v url.Values) (int, map[string]any) {
		res, body := f.do(nil, "POST", "/oauth/token", v, "")
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		return res.StatusCode, m
	}
	base := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {reg.ClientID}, "redirect_uri": {redirect},
		"resource": {f.srv.URL + "/mcp"}}
	wrong := url.Values{}
	for k, v := range base {
		wrong[k] = v
	}
	wrong.Set("code_verifier", strings.Repeat("w", 50))
	if c, m := tok(wrong); c != 400 || m["error"] != "invalid_grant" {
		t.Fatalf("bad verifier: %d %v", c, m)
	}
	// The code was burnt by the failed attempt (single use).
	base.Set("code_verifier", verifier)
	if c, m := tok(base); c != 400 || m["error"] != "invalid_grant" {
		t.Fatalf("code reuse after failure: %d %v", c, m)
	}
	code = f.consent(owner, authURL, true).Query().Get("code")
	base.Set("code", code)
	c, m := tok(base)
	if c != 200 || m["scope"] != "cluster.read" {
		t.Fatalf("exchange: %d %v", c, m)
	}
	access = m["access_token"].(string)
	// Replaying the code revokes what it produced.
	if c, _ := tok(base); c != 400 {
		t.Fatalf("code replay: %d", c)
	}
	if res, _ := f.rawMCP(access, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); res.StatusCode != 401 {
		t.Fatalf("grant must be revoked after code replay: %d", res.StatusCode)
	}
	// Revocation endpoint (RFC 7009) answers 200 for anything.
	if res, _ := f.do(nil, "POST", "/oauth/revoke", url.Values{"token": {"nonsense"}, "client_id": {reg.ClientID}}, ""); res.StatusCode != 200 {
		t.Fatalf("revoke unknown: %d", res.StatusCode)
	}
}

func TestConfiguredClientsOnly(t *testing.T) {
	f := newFixture(t, func(c *config.MCP) {
		off := false
		c.DynamicRegistration = &off
		c.Clients = []config.MCPClient{{ID: "desk-agent", Name: "Desk agent", RedirectURIs: []string{"http://127.0.0.1/callback"}}}
		c.AllowedOrigins = []string{"https://agent.example"}
	})
	owner := f.owner()
	if res, _ := f.do(nil, "POST", "/oauth/register", map[string]any{"redirect_uris": []string{redirect}}, ""); res.StatusCode != 403 {
		t.Fatalf("registration must be off: %d", res.StatusCode)
	}
	_, body := f.do(nil, "GET", "/.well-known/oauth-authorization-server", nil, "")
	if strings.Contains(string(body), "registration_endpoint") {
		t.Fatalf("metadata advertises registration: %s", body)
	}
	// Loopback IP redirect: any port (RFC 8252).
	req := apiv1.OAuthAuthorizationRequest{Schema: apiv1.SchemaOAuthAuthorizationRequest, ResponseType: "code", ClientID: "desk-agent",
		RedirectURI: "http://127.0.0.1:55555/callback", CodeChallenge: sha256Sum(strings.Repeat("v", 43)), CodeChallengeMethod: "S256"}
	var pr apiv1.OAuthAuthorizationPrompt
	res, body := f.do(owner, "POST", "/api/v1/oauth/authorization/check", req, "")
	if res.StatusCode != 200 || json.Unmarshal(body, &pr) != nil || pr.Client.Kind != apiv1.MCPClientConfigured || pr.Client.Name != "Desk agent" {
		t.Fatalf("configured client: %d %s", res.StatusCode, body)
	}
	req.RedirectURI = "http://127.0.0.1:55555/other"
	if res, _ := f.do(owner, "POST", "/api/v1/oauth/authorization/check", req, ""); res.StatusCode != 400 {
		t.Fatalf("other path: %d", res.StatusCode)
	}
	// Allowed origin gets CORS; preflight works.
	res, _ = f.do(nil, "OPTIONS", "/mcp", nil, "", "Origin", "https://agent.example", "Access-Control-Request-Method", "POST")
	if res.StatusCode != 204 || res.Header.Get("Access-Control-Allow-Origin") != "https://agent.example" {
		t.Fatalf("preflight: %d %v", res.StatusCode, res.Header)
	}
}

func (f *fixture) events(prefix string) []string {
	f.t.Helper()
	evs, err := f.st.Events(context.Background(), store.EventQuery{Type: prefix, Limit: 200})
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

var _ = time.Second

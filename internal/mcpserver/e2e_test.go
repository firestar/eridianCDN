package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/mcpserver"
	"eridian/internal/roles/controller"
	"eridian/internal/shares"
	"eridian/internal/store"
)

// anonymousTools are listed without a usable credential (tools/list is
// sorted by name).
const anonymousTools = "eridian_discover,eridian_identity,eridian_status"

const ownerPassword = "correct horse battery"

// fixture is a real controller (auth, shares) on httptest with an owner
// session that issues API credentials.
type fixture struct {
	t      *testing.T
	srv    *httptest.Server
	st     *store.Store
	cookie *http.Cookie
	csrf   string
	owner  apiv1.User
}

func newFixture(t *testing.T) *fixture {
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
	srv := httptest.NewServer(controller.Handler(health, a, func(mux *http.ServeMux) { sh.Routes(mux, a) }))
	t.Cleanup(srv.Close)
	f := &fixture{t: t, srv: srv, st: st}
	tok, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, body := f.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: tok,
		Email: "owner@example.com", DisplayName: "Owner", Password: ownerPassword}, "")
	var sess apiv1.Session
	if err := apiv1.Decode(body, apiv1.SchemaSession, &sess); err != nil {
		t.Fatalf("owner setup: %v %s", err, body)
	}
	for _, c := range res.Cookies() {
		if c.Name == auth.CookieName {
			f.cookie = c
		}
	}
	f.csrf, f.owner = sess.CSRFToken, sess.User
	return f
}

func (f *fixture) do(method, path string, body any, bearer string) (*http.Response, []byte) {
	f.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, f.srv.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	} else if f.cookie != nil {
		req.AddCookie(f.cookie)
		req.Header.Set(apiv1.CSRFHeader, f.csrf)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

func (f *fixture) issue(name string, perms ...string) apiv1.APICredentialSecret {
	f.t.Helper()
	res, body := f.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
		Name: name, Permissions: perms, Password: ownerPassword}, "")
	var out apiv1.APICredentialSecret
	if res.StatusCode != 201 || apiv1.Decode(body, apiv1.SchemaAPICredentialSecret, &out) != nil {
		f.t.Fatalf("issue %s: %d %s", name, res.StatusCode, body)
	}
	return out
}

func (f *fixture) revoke(id string) {
	f.t.Helper()
	if res, body := f.do("DELETE", "/api/v1/me/api-credentials/"+id, nil, ""); res.StatusCode != 204 {
		f.t.Fatalf("revoke: %d %s", res.StatusCode, body)
	}
}

func (f *fixture) share(name, bearer string) {
	f.t.Helper()
	if res, body := f.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: name}, bearer); res.StatusCode != 201 {
		f.t.Fatalf("share %s: %d %s", name, res.StatusCode, body)
	}
}

// testModule registers feature-style tools backed by real controller
// routes, as fleet/delivery modules will.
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
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_test_leak", Description: "Misbehaving tool.", Group: mcpserver.GroupFleet,
		Permissions: []string{"cluster.read"}, ReadOnly: true},
		func(ctx context.Context, c *mcpserver.Call, _ struct{}) (map[string]string, error) {
			return map[string]string{"oops": "erdk1_" + strings.Repeat("A", 43)}, nil
		})
}

// connect runs a server session for opts and returns an SDK client on it.
func connect(t *testing.T, opts mcpserver.SessionOptions, co *mcp.ClientOptions) (*mcp.ClientSession, *mcpserver.Session) {
	t.Helper()
	ctx := context.Background()
	reg := mcpserver.NewRegistry(testModule)
	server, sess := reg.NewServer(ctx, opts)
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, co).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs, sess
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	var names []string
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
	}
	return names
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	raw, _ := json.Marshal(res)
	return res, string(raw)
}

func structured[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	var v T
	b, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("structured content: %v: %s", err, b)
	}
	return v
}

func toolError(t *testing.T, res *mcp.CallToolResult) mcpserver.ErrorResult {
	t.Helper()
	if !res.IsError || len(res.Content) != 1 {
		t.Fatalf("want an error result, got %+v", res)
	}
	var er mcpserver.ErrorResult
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &er); err != nil {
		t.Fatalf("error text is not JSON: %v", err)
	}
	return er
}

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logBuf) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func sessionFor(t *testing.T, f *fixture, token string, log io.Writer) mcpserver.SessionOptions {
	t.Helper()
	cred, err := mcpserver.ParseCredential(token)
	if err != nil {
		t.Fatal(err)
	}
	c, err := mcpserver.NewClient(mcpserver.ClientOptions{BaseURL: f.srv.URL, Credential: cred})
	if err != nil {
		t.Fatal(err)
	}
	return mcpserver.SessionOptions{Controller: c, Credential: cred, Transport: "stdio",
		Source: &mcpserver.CredentialSource{Kind: "environment", Name: mcpserver.EnvCredential},
		Logger: slog.New(slog.NewJSONHandler(log, nil))}
}

// TestEndToEndWithController drives the MCP server with the SDK client
// against a real controller: permission-aware discovery from the
// credential's grants, identity and status, pagination through a real
// list route, writes attributed to the owner, structured errors, secret
// screening, audit context, and revocation taking effect mid-session.
func TestEndToEndWithController(t *testing.T) {
	f := newFixture(t)
	reader := f.issue("mcp reader") // default read-only grants
	editor := f.issue("mcp editor", "cluster.read", "cluster.edit")
	for i := range 5 {
		f.share("seed-"+string(rune('a'+i)), editor.Token)
	}
	logs := &logBuf{}
	cs, _ := connect(t, sessionFor(t, f, reader.Token, logs), nil)

	// Discovery follows grants: the reader sees read tools, not the write.
	names := strings.Join(toolNames(t, cs), ",")
	for _, want := range []string{"eridian_identity", "eridian_status", "eridian_discover", "eridian_test_shares"} {
		if !strings.Contains(names, want) {
			t.Errorf("tools/list lacks %s: %s", want, names)
		}
	}
	if strings.Contains(names, "eridian_test_create_share") {
		t.Errorf("reader lists the cluster.edit tool: %s", names)
	}
	for _, hidden := range []string{"eridian_test_create_share"} {
		if res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: hidden,
			Arguments: map[string]any{"name": "nope"}}); err == nil && !res.IsError {
			t.Errorf("hidden tool %s was callable", hidden)
		}
	}

	// Identity.
	res, raw := call(t, cs, "eridian_identity", map[string]any{})
	id := structured[mcpserver.IdentityOutput](t, res)
	if res.IsError || id.Credential.ID != reader.Credential.ID || id.Owner.ID != f.owner.ID || id.Owner.Role != "owner" ||
		id.Credential.State != "active" || id.Credential.ExpiresInDays < 88 || id.Source.Kind != "environment" {
		t.Fatalf("identity = %s", raw)
	}
	if !strings.Contains(strings.Join(id.Credential.EffectivePermissions, ","), "cluster.read") {
		t.Fatalf("effective permissions = %v", id.Credential.EffectivePermissions)
	}
	meta, _ := json.Marshal(res.Meta[mcpserver.MetaAudit])
	var ac mcpserver.AuditContext
	_ = json.Unmarshal(meta, &ac)
	if !strings.HasPrefix(ac.RequestID, "mcp_") || ac.Tool != "eridian_identity" || ac.CredentialID != reader.Credential.ID || ac.ActorUserID != f.owner.ID {
		t.Fatalf("audit meta = %s", meta)
	}

	// Status.
	res, raw = call(t, cs, "eridian_status", map[string]any{})
	stat := structured[mcpserver.StatusOutput](t, res)
	if !stat.Controller.Reachable || !stat.Controller.APICompatible || stat.Controller.Health != "ok" ||
		stat.Controller.Endpoint.Transport != "http-loopback" || !stat.Credential.Valid || !stat.Credential.Configured ||
		stat.Tools.Available >= stat.Tools.Total || stat.Server.Transport != "stdio" || stat.Server.Name != "eridian" {
		t.Fatalf("status = %s", raw)
	}
	// Discover explains the hidden tool, and paginates.
	res, raw = call(t, cs, "eridian_discover", map[string]any{"group": "fleet"})
	disc := structured[mcpserver.DiscoverOutput](t, res)
	found := false
	for _, ti := range disc.Items {
		if ti.Name == "eridian_test_create_share" {
			found = !ti.Available && len(ti.Missing) == 1 && ti.Missing[0] == "cluster.edit" && strings.Contains(ti.Reason, "cluster.edit")
		}
	}
	if !found || disc.Total != 3 {
		t.Fatalf("discover = %s", raw)
	}
	var seen []string
	cursor := ""
	for range 10 {
		args := map[string]any{"limit": 2}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res, _ = call(t, cs, "eridian_discover", args)
		page := structured[mcpserver.DiscoverOutput](t, res)
		for _, ti := range page.Items {
			seen = append(seen, ti.Name)
		}
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != 6 {
		t.Fatalf("paged discovery saw %v", seen)
	}
	res, _ = call(t, cs, "eridian_discover", map[string]any{"cursor": "bogus"})
	if er := toolError(t, res); er.Error.Code != apiv1.CodeInvalidArgument || er.Error.Field != "cursor" {
		t.Fatalf("bad cursor = %+v", er)
	}
	res, _ = call(t, cs, "eridian_discover", map[string]any{"limit": 999})
	if er := toolError(t, res); er.Error.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("limit 999 = %+v", er)
	}

	// Real controller pagination.
	seen = nil
	cursor = ""
	for range 10 {
		args := map[string]any{"limit": 2}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res, raw = call(t, cs, "eridian_test_shares", args)
		page := structured[mcpserver.Page[shareRow]](t, res)
		if res.IsError {
			t.Fatalf("shares: %s", raw)
		}
		for _, s := range page.Items {
			seen = append(seen, s.Name)
		}
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != 5 {
		t.Fatalf("paged shares = %v", seen)
	}

	// A result holding something shaped like a credential is withheld.
	res, raw = call(t, cs, "eridian_test_leak", map[string]any{})
	if er := toolError(t, res); er.Error.Code != apiv1.CodeInternal || strings.Contains(raw, "AAAAAAAA") {
		t.Fatalf("leak = %s", raw)
	}

	// The editor session writes; the controller attributes it to the owner.
	ecs, _ := connect(t, sessionFor(t, f, editor.Token, logs), nil)
	res, raw = call(t, ecs, "eridian_test_create_share", map[string]any{"name": "made-by-mcp"})
	if res.IsError {
		t.Fatalf("create: %s", raw)
	}
	res, _ = call(t, ecs, "eridian_test_create_share", map[string]any{"name": "made-by-mcp", "extra": 1})
	if er := toolError(t, res); er.Error.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("unknown argument accepted: %+v", er)
	}
	evs, err := f.st.Events(context.Background(), store.EventQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	attributed := false
	for _, ev := range evs {
		if ev.Subject.Kind == apiv1.ResourceShare && strings.Contains(string(ev.Data), "made-by-mcp") && ev.Actor.ID == f.owner.ID {
			attributed = true
		}
	}
	if !attributed {
		t.Error("MCP write not attributed to the credential's owner")
	}

	// Revocation: the next call fails with a structured, non-retryable
	// error and the tool list shrinks to the anonymous tools.
	f.revoke(reader.Credential.ID)
	res, raw = call(t, cs, "eridian_test_shares", map[string]any{})
	er := toolError(t, res)
	if er.Error.Code != apiv1.CodeUnauthenticated || er.Error.Retryable || !strings.Contains(er.Error.Hint, "API credentials") ||
		er.Audit.Tool != "eridian_test_shares" || er.Error.Details["http_status"] != "401" {
		t.Fatalf("after revoke = %s", raw)
	}
	names = strings.Join(toolNames(t, cs), ",")
	if names != anonymousTools {
		t.Fatalf("tools after revoke = %s", names)
	}
	res, _ = call(t, cs, "eridian_identity", map[string]any{})
	if er := toolError(t, res); er.Error.Code != apiv1.CodeUnauthenticated {
		t.Fatalf("identity after revoke = %+v", er)
	}
	res, raw = call(t, cs, "eridian_status", map[string]any{})
	stat = structured[mcpserver.StatusOutput](t, res)
	if res.IsError || !stat.Controller.Reachable || stat.Credential.Valid || stat.Credential.Error == nil ||
		stat.Credential.Error.Code != apiv1.CodeUnauthenticated {
		t.Fatalf("status after revoke = %s", raw)
	}

	// Logs name tools and outcomes, never secrets or arguments.
	out := logs.String()
	for _, secret := range []string{reader.Token, editor.Token, "made-by-mcp"} {
		if strings.Contains(out, secret) {
			t.Fatalf("log leaks %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, `"tool":"eridian_test_shares"`) || !strings.Contains(out, `"outcome":"unauthenticated"`) {
		t.Fatalf("log lacks call records: %s", out)
	}
}

// TestDiscoveryFollowsPermissionChanges: when the identity's effective
// permissions change, the next list adds or removes tools and the client
// is told the list changed.
func TestDiscoveryFollowsPermissionChanges(t *testing.T) {
	f := newFixture(t)
	cred := f.issue("changing", "cluster.read", "cluster.edit")
	base := sessionFor(t, f, cred.Token, io.Discard)
	var (
		mu    sync.Mutex
		perms = []string{"cluster.read"}
	)
	base.Identity = func(ctx context.Context) (*apiv1.CredentialIdentity, error) {
		var id apiv1.CredentialIdentity
		if err := mcpserver.Get(ctx, base.Controller, "/api/v1/credential", nil, &id); err != nil {
			return nil, err
		}
		mu.Lock()
		id.Credential.EffectivePermissions = append([]string(nil), perms...)
		mu.Unlock()
		return &id, nil
	}
	changed := make(chan struct{}, 8)
	cs, sess := connect(t, base, &mcp.ClientOptions{ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
		changed <- struct{}{}
	}})
	if strings.Contains(strings.Join(toolNames(t, cs), ","), "eridian_test_create_share") {
		t.Fatal("edit tool listed without cluster.edit")
	}
	mu.Lock()
	perms = []string{"cluster.read", "cluster.edit"}
	mu.Unlock()
	sess.Invalidate()
	if !strings.Contains(strings.Join(toolNames(t, cs), ","), "eridian_test_create_share") {
		t.Fatal("edit tool not listed after cluster.edit appeared")
	}
	select {
	case <-changed:
	case <-t.Context().Done():
		t.Fatal("no tools/list_changed notification")
	}
	mu.Lock()
	perms = nil
	mu.Unlock()
	sess.Invalidate()
	if names := strings.Join(toolNames(t, cs), ","); names != anonymousTools {
		t.Fatalf("tools without permissions = %s", names)
	}
}

package mcpremote_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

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

// TestInProcessToolCallsPassTheGuard (card D2 gap 1): the remote MCP tools
// call the API in process through the handler HandlerMCPGuarded wraps,
// so a guard around the controller API (the nameserver removal guard)
// covers tool calls as well as HTTP requests.
func TestInProcessToolCallsPassTheGuard(t *testing.T) {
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
	rm := mcpremote.New(mcpremote.Options{Config: &config.MCP{Enabled: true}, PublicURL: srv.URL, Auth: a, Store: auth.Static(st),
		Modules: []mcpserver.Module{testModule}})
	var refused atomic.Int32
	guard := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/shares" && r.URL.Query().Get("confirm") != "true" {
				refused.Add(1)
				httpapi.WriteError(w, apiv1.NewError(apiv1.CodeFailedPrecondition, "guarded").WithDetail("reason", "guarded"))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h = controller.HandlerMCPGuarded(health, a, rm, guard, func(mux *http.ServeMux) { sh.Routes(mux, a) })
	f := &fixture{t: t, srv: srv, st: st, rm: rm}
	owner := f.owner()
	// HTTP: refused by the guard.
	if res, body := f.do(owner, "POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "direct"}, ""); res.StatusCode != 422 {
		t.Fatalf("HTTP create: %d %s", res.StatusCode, body)
	}
	// In-process tool call: refused by the same guard.
	ag := f.connect(owner, "cluster.read", "cluster.edit")
	res, text := callTool(t, ag.cs, "eridian_test_create_share", map[string]any{"name": "via-mcp"})
	if !res.IsError || !strings.Contains(text, "guarded") {
		t.Fatalf("tool call bypassed the guard: %s", text)
	}
	if n := refused.Load(); n != 2 {
		t.Fatalf("guard saw %d refused requests, want 2", n)
	}
	// Reads pass through the guard to the API.
	if res, text := callTool(t, ag.cs, "eridian_test_shares", map[string]any{}); res.IsError {
		t.Fatalf("list through guard: %s", text)
	}
}

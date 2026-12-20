package mcpserver

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
)

var goodToken = apiv1.APICredentialTokenPrefix + strings.Repeat("Ab3_-", 8) + "xyz"

func TestParseCredential(t *testing.T) {
	if len(goodToken) != tokenLen {
		t.Fatalf("fixture token length %d", len(goodToken))
	}
	s, err := ParseCredential("  " + goodToken + "\n")
	if err != nil || s.Reveal() != goodToken {
		t.Fatalf("good token: %v", err)
	}
	for _, bad := range []string{"", "erdk1_short", "Bearer " + goodToken, goodToken + "x", strings.Replace(goodToken, "A", "!", 1), "erdk2_" + goodToken[6:]} {
		_, err := ParseCredential(bad)
		if !IsCode(err, apiv1.CodeInvalidArgument) || (bad != "" && strings.Contains(err.Error(), bad)) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestSecretNeverFormats(t *testing.T) {
	s, _ := ParseCredential(goodToken)
	var logs strings.Builder
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", "cred", s, "wrapped", struct{ S Secret }{s})
	b, _ := json.Marshal(map[string]any{"s": s})
	out := strings.Join([]string{fmt.Sprintf("%v %s %+v %#v %q", s, s, s, s, s), fmt.Sprint(s), logs.String(), string(b)}, "|")
	if strings.Contains(out, goodToken[6:]) {
		t.Fatalf("secret formatted: %s", out)
	}
}

func TestLoadCredential(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "cred")
	if err := os.WriteFile(good, []byte(goodToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	s, src, err := LoadCredential(good, env(nil))
	if err != nil || s.Reveal() != goodToken || src.Kind != "file" || src.Name != good {
		t.Fatalf("flag file: %v %+v", err, src)
	}
	s, src, err = LoadCredential("", env(map[string]string{EnvCredentialFile: good}))
	if err != nil || s.Reveal() != goodToken || src.Kind != "file" {
		t.Fatalf("env file: %v", err)
	}
	s, src, err = LoadCredential("", env(map[string]string{EnvCredential: goodToken}))
	if err != nil || s.Reveal() != goodToken || src.Kind != "environment" || src.Name != EnvCredential {
		t.Fatalf("env: %v", err)
	}
	if _, _, err := LoadCredential(good, env(map[string]string{EnvCredential: goodToken})); !IsCode(err, apiv1.CodeInvalidArgument) {
		t.Fatalf("both set: %v", err)
	}
	if _, _, err := LoadCredential("", env(nil)); !IsCode(err, apiv1.CodeUnauthenticated) || !strings.Contains(err.Error(), EnvCredentialFile) {
		t.Fatalf("none: %v", err)
	}
	if _, _, err := LoadCredential(filepath.Join(dir, "missing"), env(nil)); !IsCode(err, apiv1.CodeFailedPrecondition) {
		t.Fatalf("missing: %v", err)
	}
	if _, _, err := LoadCredential(dir, env(nil)); !IsCode(err, apiv1.CodeFailedPrecondition) {
		t.Fatalf("directory: %v", err)
	}
	malformed := filepath.Join(dir, "malformed")
	_ = os.WriteFile(malformed, []byte("hunter2-not-a-token"), 0o600)
	if _, _, err := LoadCredential(malformed, env(nil)); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("malformed: %v", err)
	}
	if runtime.GOOS != "windows" {
		open := filepath.Join(dir, "open")
		_ = os.WriteFile(open, []byte(goodToken), 0o644)
		_, _, err := LoadCredential(open, env(nil))
		if !IsCode(err, apiv1.CodeFailedPrecondition) || !strings.Contains(err.Error(), "chmod 600") || strings.Contains(err.Error(), goodToken) {
			t.Fatalf("world-readable file: %v", err)
		}
	}
}
func TestValidateBaseURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://eridian.example.net":          "https://eridian.example.net",
		"https://eridian.example.net/":         "https://eridian.example.net",
		"HTTPS://eridian.example.net:8443/ctl": "https://eridian.example.net:8443/ctl",
		"http://127.0.0.1:7400":                "http://127.0.0.1:7400",
		"http://[::1]:7400/":                   "http://[::1]:7400",
		"http://localhost:7400":                "http://localhost:7400",
	} {
		u, err := ValidateBaseURL(raw)
		if err != nil || u.String() != want {
			t.Errorf("%s: %v %v", raw, u, err)
		}
	}
	for _, raw := range []string{"", "eridian.example.net", "http://eridian.example.net", "http://10.0.0.5:7400",
		"ftp://x", "https://user:pw@eridian.example.net", "https://eridian.example.net/?a=1", "https://eridian.example.net/#f",
		"https://eridian.example.net/a/../b", "file:///etc/passwd", "https://"} {
		if _, err := ValidateBaseURL(raw); !IsCode(err, apiv1.CodeInvalidArgument) {
			t.Errorf("%q accepted: %v", raw, err)
		}
	}
}

func TestCheckPath(t *testing.T) {
	for _, ok := range []string{"/api/v1/credential", "/healthz", "/api/v1/shares/" + PathEscape("shr_x y")} {
		if err := checkPath(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	// IDs never contain slashes: an escaped one would split into two
	// segments on the controller.
	for _, bad := range []string{"/api/v2/x", "/setup", "api/v1/x", "/api/v1/../me", "/api/v1/x/%2e%2e/y", "/api/v1//x",
		"/api/v1/x?y=1", "/api/v1/x#y", `/api/v1/x\y`, "//evil.example/api/v1/x", "/api/v1/a%2Fb/../c", "/api/v1/nodes/" + PathEscape("a/b")} {
		if err := checkPath(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// writeCA saves srv's certificate as a PEM bundle.
func writeCA(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca.pem")
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestClientTLSAndDestination(t *testing.T) {
	cred, _ := ParseCredential(goodToken)
	var gotAuth, gotUA, gotReqID string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotUA, gotReqID = r.Header.Get("Authorization"), r.UserAgent(), r.Header.Get("X-Request-Id")
		switch r.URL.Path {
		case "/api/v1/redirect":
			http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
		case "/api/v1/denied":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"schema":"eridian.error/v1","error":{"code":"permission_denied","message":"this API credential is not granted cluster.edit","details":{"permission":"cluster.edit"}}}`))
		case "/api/v1/proxy-error":
			w.WriteHeader(502)
			_, _ = w.Write([]byte("<html>bad gateway</html>"))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	ctx := WithAudit(context.Background(), AuditContext{RequestID: "mcp_test", Tool: "eridian_x", Transport: "stdio"})

	// System roots do not trust the test CA: verification fails, nothing is sent.
	c, err := NewClient(ClientOptions{BaseURL: srv.URL, Credential: cred})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Call(ctx, Request{Path: "/api/v1/ok"}, nil)
	info := toErrorInfo(err)
	if info.Code != apiv1.CodeUnavailable || info.Retryable || !strings.Contains(info.Message, "TLS verification") || gotAuth != "" {
		t.Fatalf("untrusted TLS: %+v (auth sent: %q)", info, gotAuth)
	}

	// With the CA file the request succeeds and carries audit headers.
	c, err = NewClient(ClientOptions{BaseURL: srv.URL, Credential: cred, CAFile: writeCA(t, srv), UserAgent: "eridian-mcp/test"})
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ OK bool }
	if err := c.Call(ctx, Request{Path: "/api/v1/ok"}, &out); err != nil || !out.OK {
		t.Fatalf("trusted: %v", err)
	}
	if gotAuth != "Bearer "+goodToken || gotReqID != "mcp_test" || gotUA != "eridian-mcp/test (stdio; tool=eridian_x)" {
		t.Fatalf("headers: auth=%t ua=%q req=%q", gotAuth != "", gotUA, gotReqID)
	}
	if ep := c.Endpoint(); !ep.TLS || ep.CustomCA == "" || ep.Transport != "https" {
		t.Fatalf("endpoint = %+v", ep)
	}
	if err := c.Call(ctx, Request{Path: "/api/v1/ok", Anonymous: true}, nil); err != nil || gotAuth != "" {
		t.Fatalf("anonymous sent auth=%q: %v", gotAuth, err)
	}

	// Redirects are refused (the credential would follow them).
	err = c.Call(ctx, Request{Path: "/api/v1/redirect"}, nil)
	if !IsCode(err, apiv1.CodeFailedPrecondition) || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("redirect: %v", err)
	}

	// Controller errors keep code and details; non-JSON errors map by status.
	err = c.Call(ctx, Request{Path: "/api/v1/denied"}, nil)
	info = toErrorInfo(err)
	if info.Code != apiv1.CodePermissionDenied || info.Details["permission"] != "cluster.edit" || info.Details["http_status"] != "403" ||
		!strings.Contains(info.Hint, "cluster.edit") {
		t.Fatalf("denied: %+v", info)
	}
	if err := c.Call(ctx, Request{Path: "/api/v1/proxy-error"}, nil); !IsCode(err, apiv1.CodeInternal) || !strings.Contains(err.Error(), "502") {
		t.Fatalf("proxy error: %v", err)
	}
	if err := c.Call(ctx, Request{Path: "/api/v1/../setup"}, nil); err == nil {
		t.Fatal("unclean path accepted")
	}

	// Unreachable: retryable unavailable.
	dead, _ := NewClient(ClientOptions{BaseURL: "http://127.0.0.1:1", Credential: cred})
	if info := toErrorInfo(dead.Call(ctx, Request{Path: "/api/v1/ok"}, nil)); info.Code != apiv1.CodeUnavailable || !info.Retryable {
		t.Fatalf("unreachable: %+v", info)
	}
	if _, err := NewClient(ClientOptions{BaseURL: srv.URL, CAFile: filepath.Join(t.TempDir(), "none.pem")}); !IsCode(err, apiv1.CodeFailedPrecondition) {
		t.Fatalf("missing CA file: %v", err)
	}
}

func TestRegisterRefusesUnsafeTools(t *testing.T) {
	type withSecret struct {
		Name     string `json:"name"`
		APIToken string `json:"api_token"`
	}
	type nested struct {
		Target struct {
			Password string `json:"password"`
		} `json:"target"`
	}
	type safe struct {
		Footprint string `json:"footprint"`
		Cursor    string `json:"cursor,omitempty"`
	}
	noop := func(context.Context, *Call, safe) (struct{}, error) { return struct{}{}, nil }
	for name, reg := range map[string]func(r *Registry){
		"secret field": func(r *Registry) {
			Register(r, ToolSpec{Name: "eridian_x", Description: "x", Group: GroupCore},
				func(context.Context, *Call, withSecret) (struct{}, error) { return struct{}{}, nil })
		},
		"nested secret": func(r *Registry) {
			Register(r, ToolSpec{Name: "eridian_x", Description: "x", Group: GroupCore},
				func(context.Context, *Call, nested) (struct{}, error) { return struct{}{}, nil })
		},
		"bad name": func(r *Registry) { Register(r, ToolSpec{Name: "list_nodes", Description: "x", Group: GroupCore}, noop) },
		"other prefix": func(r *Registry) {
			Register(r, ToolSpec{Name: "other_x", Description: "x", Group: GroupCore}, noop)
		},
		"duplicate": func(r *Registry) {
			Register(r, ToolSpec{Name: "eridian_status", Description: "x", Group: GroupCore}, noop)
		},
		"unknown": func(r *Registry) {
			Register(r, ToolSpec{Name: "eridian_x", Description: "x", Group: GroupCore, Permissions: []string{"team.manage"}}, noop)
		},
		"no group": func(r *Registry) { Register(r, ToolSpec{Name: "eridian_x", Description: "x"}, noop) },
		"non-object": func(r *Registry) {
			Register(r, ToolSpec{Name: "eridian_x", Description: "x", Group: GroupCore}, func(context.Context, *Call, string) (int, error) { return 0, nil })
		},
		"secret input not a property": func(r *Registry) {
			Register(r, ToolSpec{Name: "eridian_x", Description: "x", Group: GroupCore, SecretInputs: []string{"secret_data"}}, noop)
		},
		"secret outside the marked input": func(r *Registry) {
			Register(r, ToolSpec{Name: "eridian_x", Description: "x", Group: GroupCore, SecretInputs: []string{"name"}},
				func(context.Context, *Call, withSecret) (struct{}, error) { return struct{}{}, nil })
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			NewRegistry(reg)
		}()
	}
	// The marked secret input is the only exception to the guard.
	type secretIn struct {
		SecretData map[string]any `json:"secret_data,omitempty"`
	}
	NewRegistry(func(r *Registry) {
		Register(r, ToolSpec{Name: "eridian_store", Description: "x", Group: GroupCore, SecretInputs: []string{"secret_data"}},
			func(context.Context, *Call, secretIn) (struct{}, error) { return struct{}{}, nil })
	})
	r := NewRegistry(func(r *Registry) {
		Register(r, ToolSpec{Name: "eridian_safe", Description: "x", Group: GroupCore, Schema: PageSchema, Permissions: []string{"cluster.read"}}, noop)
	})
	if len(r.Tools(nil)) != 4 {
		t.Fatalf("tools = %+v", r.Tools(nil))
	}
	if p, ok := r.ToolPermissions("eridian_safe"); !ok || !slices.Equal(p, []string{"cluster.read"}) {
		t.Errorf("permissions = %v %v", p, ok)
	}
	if _, ok := r.ToolPermissions("other_safe"); ok {
		t.Error("unknown tool has permissions")
	}
	for _, ti := range r.Tools(nil) {
		if !strings.HasPrefix(ti.Name, ToolPrefix) {
			t.Errorf("listed %s", ti.Name)
		}
	}
	r.NewServer(context.Background(), SessionOptions{Controller: nopController{}, SetupError: errNoCredential})
	func() {
		defer func() {
			if recover() == nil {
				t.Error("registry changed after NewServer")
			}
		}()
		Register(r, ToolSpec{Name: "eridian_late", Description: "x", Group: GroupCore}, noop)
	}()
}

type nopController struct{}

func (nopController) Call(context.Context, Request, any) error { return errNoCredential }
func (nopController) Endpoint() Endpoint                       { return Endpoint{URL: "http://127.0.0.1:1"} }

// KnownPermissions must match what the controller lets a credential hold.
func TestKnownPermissionsMatchController(t *testing.T) {
	if !slices.Equal(KnownPermissions, auth.GrantablePermissions()) {
		t.Fatalf("KnownPermissions %v, controller grants %v", KnownPermissions, auth.GrantablePermissions())
	}
}

func TestPaginateSlice(t *testing.T) {
	items := make([]int, 7)
	for i := range items {
		items[i] = i
	}
	var got []int
	cursor := ""
	for {
		p, err := PaginateSlice(items, cursor, 3)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, p.Items...)
		if !p.HasMore {
			break
		}
		cursor = p.NextCursor
	}
	if !slices.Equal(got, items) {
		t.Fatalf("got %v", got)
	}
	for _, c := range []string{"x", "bzE6OTk", "bzE6LTE"} { // garbage, offset 99, offset -1
		if _, err := PaginateSlice(items, c, 3); !IsCode(err, apiv1.CodeInvalidArgument) {
			t.Errorf("cursor %q: %v", c, err)
		}
	}
	if p, _ := PaginateSlice([]int{}, "", 0); p.Items == nil || p.HasMore {
		t.Fatalf("empty page = %+v", p)
	}
}

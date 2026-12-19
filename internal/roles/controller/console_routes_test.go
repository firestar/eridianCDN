package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
	"meridian/internal/store"
)

// testAuth opens a fresh store in a temp dir and returns an auth service
// over it with a fast password hasher.
func testAuth(t *testing.T, dir string) (*auth.Service, *store.Store) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(dir, store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return auth.New(auth.Static(st), auth.Options{Hasher: auth.Hasher{Iterations: 1000}}), st
}

// TestConsoleAndAPIRoutes checks the console owns only non-API paths: API
// and health routes keep their JSON contracts.
func TestConsoleAndAPIRoutes(t *testing.T) {
	health := httpapi.NewHealth(apiv1.RoleController)
	health.Set(apiv1.HealthOK)
	a, _ := testAuth(t, t.TempDir())
	srv := httptest.NewServer(Handler(health, a))
	defer srv.Close()

	fetch := func(path string) (*http.Response, string) {
		t.Helper()
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}

	res, body := fetch("/api/v1/version")
	var v apiv1.VersionInfo
	if res.StatusCode != 200 || json.Unmarshal([]byte(body), &v) != nil || v.Schema != apiv1.SchemaVersion {
		t.Fatalf("version: %d %s", res.StatusCode, body)
	}

	// Unknown API routes are not revealed to anonymous callers.
	res, body = fetch("/api/v1/nope")
	var env apiv1.ErrorEnvelope
	if res.StatusCode != 401 || json.Unmarshal([]byte(body), &env) != nil || env.Error.Code != apiv1.CodeUnauthenticated {
		t.Fatalf("unknown api route: %d %s", res.StatusCode, body)
	}

	res, body = fetch("/healthz")
	if res.StatusCode != 200 || !strings.Contains(body, apiv1.SchemaHealth) {
		t.Fatalf("healthz: %d %s", res.StatusCode, body)
	}

	for _, p := range []string{"/", "/servers", "/delivery/zones"} {
		res, body = fetch(p)
		if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") || !strings.Contains(body, `id="root"`) {
			t.Fatalf("console %s: %d %s", p, res.StatusCode, res.Header.Get("Content-Type"))
		}
	}
}

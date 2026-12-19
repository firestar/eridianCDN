package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/shares"
	"eridian/internal/store"
)

// TestAPICredentialRoutes drives card MCP1 through the real controller
// handler: a browser session issues credentials, bearer requests reach
// feature routes within their grants, never session/account/setup routes,
// and audit records the owner as actor without the secret.
func TestAPICredentialRoutes(t *testing.T) {
	ctx := context.Background()
	a, st := testAuth(t, t.TempDir())
	sh := shares.New(auth.Static(st), shares.Options{})
	srv := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) { sh.Routes(mux, a) }))
	defer srv.Close()
	anon := &apiCall{t: t, base: srv.URL}

	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	sess := decodeSession(t, r.body)
	owner := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: sess.CSRFToken}

	issue := func(name string, perms ...string) apiv1.APICredentialSecret {
		t.Helper()
		r := owner.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
			Name: name, Permissions: perms, Password: "correct horse battery"}, nil)
		var out apiv1.APICredentialSecret
		if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaAPICredentialSecret, &out) != nil {
			t.Fatalf("issue %s: %d %s", name, r.status, r.body)
		}
		return out
	}
	reader, editor := issue("mcp reader"), issue("mcp editor", "cluster.read", "cluster.edit", "audit.read")
	bearer := func(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }
	shareReq := apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "made-by-token"}

	for _, c := range []struct {
		method, path string
		tok          string
		body         any
		want         int
	}{
		{"GET", "/api/v1/version", reader.Token, nil, 200},
		{"GET", "/api/v1/shares", reader.Token, nil, 200},
		{"GET", "/api/v1/events", reader.Token, nil, 200},
		{"POST", "/api/v1/shares", reader.Token, shareReq, 403},
		{"POST", "/api/v1/shares", editor.Token, shareReq, 201},
		{"GET", "/api/v1/session", reader.Token, nil, 403},
		{"DELETE", "/api/v1/session", editor.Token, nil, 403},
		{"GET", "/api/v1/me", reader.Token, nil, 403},
		{"GET", "/api/v1/me/api-credentials", reader.Token, nil, 403},
		{"POST", "/api/v1/setup/owner", reader.Token, nil, 403},
		{"GET", "/api/v1/no-such-route", reader.Token, nil, 404},
		{"GET", "/api/v1/shares", "erdk1_" + strings.Repeat("x", 43), nil, 401},
		{"GET", "/api/v1/credential", reader.Token, nil, 200},
		{"GET", "/api/v1/credential", "erdk1_" + strings.Repeat("x", 43), nil, 401},
	} {
		r := anon.do(c.method, c.path, c.body, bearer(c.tok))
		if r.status != c.want {
			t.Errorf("%s %s: %d, want %d (%s)", c.method, c.path, r.status, c.want, r.body)
		}
	}

	// GET /api/v1/credential (card MCP4) describes the bearer credential
	// and its owner, never the secret; browser sessions are refused.
	r = anon.do("GET", "/api/v1/credential", nil, bearer(editor.Token))
	var id apiv1.CredentialIdentity
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaCredentialIdentity, &id) != nil {
		t.Fatalf("identity: %d %s", r.status, r.body)
	}
	if id.Credential.ID != editor.Credential.ID || id.User.ID != sess.User.ID || id.Credential.State != apiv1.APICredentialActive ||
		strings.Join(id.Credential.EffectivePermissions, ",") != "audit.read,cluster.read,cluster.edit" {
		t.Fatalf("identity = %+v", id)
	}
	if strings.Contains(r.body, editor.Token) {
		t.Fatal("identity leaks the secret")
	}
	owner.do("GET", "/api/v1/credential", nil, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	anon.do("GET", "/api/v1/credential", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)

	// The token-made share is attributed to the owner; no event carries a secret.
	evs, err := st.Events(ctx, store.EventQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	created := false
	for _, ev := range evs {
		for _, tok := range []string{reader.Token, editor.Token} {
			if strings.Contains(string(ev.Data), tok) {
				t.Fatalf("secret in %s: %s", ev.Type, ev.Data)
			}
		}
		if ev.Subject.Kind == apiv1.ResourceShare && ev.Actor.ID == sess.User.ID {
			created = true
		}
	}
	if !created {
		t.Fatal("no share event by the credential's owner")
	}

	// Revoke from the browser; the bearer stops at once.
	if r := owner.do("DELETE", "/api/v1/me/api-credentials/"+editor.Credential.ID, nil, nil); r.status != 204 {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	anon.do("GET", "/api/v1/shares", nil, bearer(editor.Token)).expectErr(t, 401, apiv1.CodeUnauthenticated)
	// Signing out ends the browser session but not credentials (they have their own lifecycle).
	if r := owner.do("DELETE", "/api/v1/session", nil, nil); r.status != 204 {
		t.Fatalf("logout: %d", r.status)
	}
	if r := anon.do("GET", "/api/v1/shares", nil, bearer(reader.Token)); r.status != 200 {
		t.Fatalf("reader after logout: %d", r.status)
	}
}

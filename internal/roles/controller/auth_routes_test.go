package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
)

type apiCall struct {
	t      *testing.T
	base   string
	cookie *http.Cookie
	csrf   string
}

type reply struct {
	status int
	body   string
	res    *http.Response
}

func (c *apiCall) do(method, path string, body any, hdr map[string]string) reply {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	if c.csrf != "" {
		req.Header.Set(apiv1.CSRFHeader, c.csrf)
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return reply{res.StatusCode, string(b), res}
}

func (r reply) code(t *testing.T) apiv1.Code {
	t.Helper()
	var env apiv1.ErrorEnvelope
	if err := json.Unmarshal([]byte(r.body), &env); err != nil || env.Error == nil {
		t.Fatalf("not an error envelope (%d): %s", r.status, r.body)
	}
	return env.Error.Code
}

func (r reply) expectErr(t *testing.T, status int, code apiv1.Code) {
	t.Helper()
	if r.status != status || r.code(t) != code {
		t.Fatalf("got %d %s, want %d %s", r.status, r.body, status, code)
	}
}

func sessionCookie(t *testing.T, res *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range res.Cookies() {
		if c.Name == auth.CookieName && c.Value != "" {
			if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
				t.Fatalf("session cookie attributes: %+v", c)
			}
			return c
		}
	}
	t.Fatalf("no session cookie in %v", res.Header["Set-Cookie"])
	return nil
}

func decodeSession(t *testing.T, body string) apiv1.Session {
	t.Helper()
	var s apiv1.Session
	if err := apiv1.Decode([]byte(body), apiv1.SchemaSession, &s); err != nil {
		t.Fatalf("session doc: %v: %s", err, body)
	}
	return s
}

// TestOwnerBootstrapAndSessions drives first boot, sign-in, CSRF, logout and
// a controller restart through the real controller routes.
func TestOwnerBootstrapAndSessions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	health := httpapi.NewHealth(apiv1.RoleController)
	a, st := testAuth(t, dir)
	srv := httptest.NewServer(Handler(health, a))
	defer srv.Close()
	anon := &apiCall{t: t, base: srv.URL}

	r := anon.do("GET", "/api/v1/setup", nil, nil)
	if r.status != 200 || !strings.Contains(r.body, `"bootstrapped":false`) {
		t.Fatalf("setup status: %d %s", r.status, r.body)
	}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil || token == "" {
		t.Fatalf("token: %q %v", token, err)
	}

	owner := apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "Owner@Example.com", DisplayName: "Ops Owner", Password: "correct horse battery"}
	login := apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@example.com", Password: owner.Password}

	// Nobody can sign in before setup, and protected routes need a session.
	anon.do("POST", "/api/v1/session", login, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	anon.do("GET", "/api/v1/session", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	anon.do("GET", "/api/v1/events", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)

	// Malformed, wrong-token and cross-site setup attempts are refused.
	anon.do("POST", "/api/v1/setup/owner", owner, map[string]string{"Content-Type": "text/plain"}).expectErr(t, 400, apiv1.CodeInvalidArgument)
	weak := owner
	weak.Password = "short"
	anon.do("POST", "/api/v1/setup/owner", weak, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	wrong := owner
	wrong.BootstrapToken = "not-the-token"
	anon.do("POST", "/api/v1/setup/owner", wrong, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	anon.do("POST", "/api/v1/setup/owner", owner, map[string]string{"Origin": "https://evil.example"}).expectErr(t, 403, apiv1.CodePermissionDenied)
	anon.do("POST", "/api/v1/setup/owner", owner, map[string]string{"Sec-Fetch-Site": "cross-site"}).expectErr(t, 403, apiv1.CodePermissionDenied)

	// The real setup creates the owner and signs them in.
	r = anon.do("POST", "/api/v1/setup/owner", owner, map[string]string{"Origin": srv.URL})
	if r.status != 201 {
		t.Fatalf("setup: %d %s", r.status, r.body)
	}
	if r.res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("session response cacheable")
	}
	sess := decodeSession(t, r.body)
	if sess.User.Role != apiv1.UserOwner || sess.User.Email != "owner@example.com" {
		t.Fatalf("owner: %+v", sess.User)
	}
	ownerCall := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res)}
	if strings.Contains(r.body, ownerCall.cookie.Value) || strings.Contains(r.body, owner.Password) {
		t.Fatal("session secret or password echoed in body")
	}

	// Replay of the consumed token fails, and setup stays closed.
	anon.do("POST", "/api/v1/setup/owner", owner, nil).expectErr(t, 409, apiv1.CodeConflict)
	if r := anon.do("GET", "/api/v1/setup", nil, nil); !strings.Contains(r.body, `"bootstrapped":true`) {
		t.Fatalf("setup status after: %s", r.body)
	}

	// The session works; unknown routes now 404.
	r = ownerCall.do("GET", "/api/v1/session", nil, nil)
	if r.status != 200 || decodeSession(t, r.body).CSRFToken != sess.CSRFToken {
		t.Fatalf("session: %d %s", r.status, r.body)
	}
	ownerCall.do("GET", "/api/v1/nope", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)

	// State changes need the CSRF token.
	ownerCall.do("DELETE", "/api/v1/session", nil, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	ownerCall.do("DELETE", "/api/v1/session", nil, map[string]string{apiv1.CSRFHeader: "forged"}).expectErr(t, 403, apiv1.CodePermissionDenied)

	// Audit trail: readable by the owner, free of secrets.
	r = ownerCall.do("GET", "/api/v1/events?limit=1000", nil, nil)
	if r.status != 200 {
		t.Fatalf("events: %d %s", r.status, r.body)
	}
	var page apiv1.Page[apiv1.Event]
	if err := json.Unmarshal([]byte(r.body), &page); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, ev := range page.Items {
		seen[ev.Type]++
	}
	for _, typ := range []string{"setup.token_issued", "setup.rejected", "user.created", "setup.completed", "session.created", "session.login_failed"} {
		if seen[typ] == 0 {
			t.Errorf("no %s event in %v", typ, seen)
		}
	}
	if seen["user.created"] != 1 || seen["setup.completed"] != 1 {
		t.Errorf("setup ran more than once: %v", seen)
	}
	for _, secret := range []string{owner.Password, token, ownerCall.cookie.Value, sess.CSRFToken} {
		if strings.Contains(r.body, secret) {
			t.Fatalf("audit log leaks a secret")
		}
	}

	// Logout revokes the session; the old cookie cannot be replayed.
	ownerCall.csrf = sess.CSRFToken
	r = ownerCall.do("DELETE", "/api/v1/session", nil, nil)
	if r.status != 204 {
		t.Fatalf("logout: %d %s", r.status, r.body)
	}
	ownerCall.csrf = ""
	ownerCall.do("GET", "/api/v1/session", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)

	// Password sign-in.
	bad := login
	bad.Password = "wrong password!!"
	anon.do("POST", "/api/v1/session", bad, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	r = anon.do("POST", "/api/v1/session", login, nil)
	if r.status != 201 {
		t.Fatalf("login: %d %s", r.status, r.body)
	}
	cookie := sessionCookie(t, r.res)
	csrf := decodeSession(t, r.body).CSRFToken

	// Restart: a new store and auth service over the same files keep the
	// owner, the closed setup and the live session.
	srv.Close()
	st.Close()
	a2, _ := testAuth(t, dir)
	if tok, err := a2.EnsureBootstrapToken(ctx); err != nil || tok != "" {
		t.Fatalf("token reissued after bootstrap: %q %v", tok, err)
	}
	srv2 := httptest.NewServer(Handler(health, a2))
	defer srv2.Close()
	after := &apiCall{t: t, base: srv2.URL, cookie: cookie}
	r = after.do("GET", "/api/v1/session", nil, nil)
	if r.status != 200 || decodeSession(t, r.body).User.ID != sess.User.ID {
		t.Fatalf("session after restart: %d %s", r.status, r.body)
	}
	(&apiCall{t: t, base: srv2.URL}).do("POST", "/api/v1/setup/owner", owner, nil).expectErr(t, 409, apiv1.CodeConflict)
	after.csrf = csrf
	if r := after.do("DELETE", "/api/v1/session", nil, nil); r.status != 204 {
		t.Fatalf("logout after restart: %d %s", r.status, r.body)
	}
}

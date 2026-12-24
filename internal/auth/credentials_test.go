package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

const credPW = "a long enough password"

func credReq(name string, perms ...string) apiv1.APICredentialRequest {
	return apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest, Name: name, Permissions: perms, Password: credPW}
}

// putTestUser stores a user with a password directly and returns it.
func putTestUser(t *testing.T, st *store.Store, u apiv1.User) apiv1.User {
	t.Helper()
	u.Schema, u.ID, u.DisplayName = apiv1.SchemaUser, apiv1.NewID(apiv1.PrefixUser), "U"
	h, _ := fast.Hash(credPW)
	err := st.Update(context.Background(), func(tx *store.Tx) error {
		u.CreatedAt = tx.Now()
		doc, _ := json.Marshal(u)
		if _, err := tx.Create(apiv1.ResourceUser, u.ID, doc, store.Change{Actor: systemActor}); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO auth_credentials (user_id, login, password_hash, updated_at) VALUES (?, ?, ?, 0)`, u.ID, u.Email, h)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func signIn(t *testing.T, s *Service, email string) (*Principal, string) {
	t.Helper()
	_, cookie, err := login(s, email, credPW, "")
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Authenticate(context.Background(), cookie)
	if err != nil {
		t.Fatal(err)
	}
	return p, cookie
}

func TestAPICredentialLifecycle(t *testing.T) {
	ctx := context.Background()
	s, st, clk, p := newSignedIn(t)
	c := ClientInfo{IP: "10.0.0.9"}

	// Default grants are read-only, the secret is shown once and stored hashed.
	sec, err := s.CreateAPICredential(ctx, p, credReq("CI reader"), c)
	if err != nil {
		t.Fatal(err)
	}
	cr := sec.Credential
	if !strings.HasPrefix(sec.Token, apiv1.APICredentialTokenPrefix) || len(sec.Token) != len(apiv1.APICredentialTokenPrefix)+43 ||
		cr.Hint != sec.Token[len(sec.Token)-4:] || cr.State != apiv1.APICredentialActive {
		t.Fatalf("secret: %+v", sec)
	}
	wantRead := []string{"audit.read", "team.read", "cluster.read", "customer.read", "service.read", "dns.read"}
	if !slices.Equal(cr.Permissions, wantRead) || !slices.Equal(cr.EffectivePermissions, wantRead) {
		t.Fatalf("default grants %v / %v", cr.Permissions, cr.EffectivePermissions)
	}
	if !cr.ExpiresAt.Equal(clk.Now().Add(90 * 24 * time.Hour)) {
		t.Fatalf("expiry %v", cr.ExpiresAt)
	}
	if err := cr.Validate(); err != nil {
		t.Fatal(err)
	}
	var stored string
	st.View(ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT token_hash FROM auth_api_credentials WHERE id = ?`, cr.ID).Scan(&stored)
	})
	if stored != tokenHash(sec.Token) || strings.Contains(stored, sec.Token) {
		t.Fatalf("stored %q", stored)
	}
	list, err := s.ListAPICredentials(ctx, p.User.ID)
	if err != nil || len(list) != 1 || list[0].ID != cr.ID {
		t.Fatalf("list %+v %v", list, err)
	}
	if b, _ := json.Marshal(list); strings.Contains(string(b), sec.Token) {
		t.Fatal("list leaks the secret")
	}

	// Re-authentication and grant bounds.
	bad := credReq("x")
	bad.Password = "wrong password!!"
	_, err = s.CreateAPICredential(ctx, p, bad, c)
	wantCode(t, err, apiv1.CodePermissionDenied)
	for _, perm := range []string{"team.manage", "setup.manage", "nope.read"} {
		_, err := s.CreateAPICredential(ctx, p, credReq("x", perm), c)
		wantCode(t, err, apiv1.CodeInvalidArgument)
	}
	edit, err := s.CreateAPICredential(ctx, p, credReq("deployer", "service.edit", "cluster.read"), c)
	if err != nil || !slices.Equal(edit.Credential.Permissions, []string{"cluster.read", "service.edit"}) {
		t.Fatalf("edit grants %+v %v", edit.Credential.Permissions, err)
	}

	// Authentication records last use; the principal cannot manage credentials.
	cp, err := s.AuthenticateCredential(ctx, sec.Token, ClientInfo{IP: "192.0.2.7"})
	if err != nil {
		t.Fatal(err)
	}
	if cp.CredentialID() != cr.ID || cp.User.ID != p.User.ID || !slices.Equal(cp.Session.Permissions, wantRead) {
		t.Fatalf("principal %+v", cp)
	}
	_, err = s.CreateAPICredential(ctx, cp, credReq("escalate"), c)
	wantCode(t, err, apiv1.CodePermissionDenied)
	_, err = s.RotateAPICredential(ctx, cp, cr.ID, apiv1.APICredentialRotate{Schema: apiv1.SchemaAPICredentialRotate, Password: credPW}, c)
	wantCode(t, err, apiv1.CodePermissionDenied)
	list, _ = s.ListAPICredentials(ctx, p.User.ID)
	for _, d := range list {
		if d.ID == cr.ID && (d.LastUsedAt == nil || d.LastUsedIP != "192.0.2.7") {
			t.Fatalf("last use not recorded: %+v", d)
		}
	}
	for _, tok := range []string{"", "erdk1_nope", "erdn1.x.y", strings.Repeat("a", 200)} {
		_, err := s.AuthenticateCredential(ctx, tok, c)
		wantCode(t, err, apiv1.CodeUnauthenticated)
	}

	// Rotation: same ID, new secret, old one dead at once.
	clk.Advance(time.Hour)
	rot, err := s.RotateAPICredential(ctx, p, cr.ID, apiv1.APICredentialRotate{Schema: apiv1.SchemaAPICredentialRotate, Password: credPW, ExpiresInDays: 7}, c)
	if err != nil {
		t.Fatal(err)
	}
	if rot.Credential.ID != cr.ID || rot.Token == sec.Token || rot.Credential.RotatedAt == nil ||
		!rot.Credential.ExpiresAt.Equal(clk.Now().Add(7*24*time.Hour)) {
		t.Fatalf("rotated %+v", rot.Credential)
	}
	_, err = s.AuthenticateCredential(ctx, sec.Token, c)
	wantCode(t, err, apiv1.CodeUnauthenticated)
	if _, err := s.AuthenticateCredential(ctx, rot.Token, c); err != nil {
		t.Fatal(err)
	}
	_, err = s.RotateAPICredential(ctx, p, "apic_missing", apiv1.APICredentialRotate{Schema: apiv1.SchemaAPICredentialRotate, Password: credPW}, c)
	wantCode(t, err, apiv1.CodeNotFound)

	// Expiry.
	short := credReq("short")
	short.ExpiresInDays = 1
	ss, err := s.CreateAPICredential(ctx, p, short, c)
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(25 * time.Hour)
	_, err = s.AuthenticateCredential(ctx, ss.Token, c)
	wantCode(t, err, apiv1.CodeUnauthenticated)

	// Revocation is immediate and final.
	if err := s.RevokeAPICredential(ctx, p.Actor(), p.User.ID, cr.ID, "revoked_by_user", c); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeAPICredential(ctx, p.Actor(), p.User.ID, cr.ID, "revoked_by_user", c); err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	_, err = s.AuthenticateCredential(ctx, rot.Token, c)
	wantCode(t, err, apiv1.CodeUnauthenticated)
	_, err = s.RotateAPICredential(ctx, p, cr.ID, apiv1.APICredentialRotate{Schema: apiv1.SchemaAPICredentialRotate, Password: credPW}, c)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	err = s.RevokeAPICredential(ctx, p.Actor(), "usr_other", edit.Credential.ID, "x", c)
	wantCode(t, err, apiv1.CodeNotFound)
	states := map[string]apiv1.APICredentialState{}
	list, _ = s.ListAPICredentials(ctx, p.User.ID)
	for _, d := range list {
		states[d.Name] = d.State
		if d.State != apiv1.APICredentialActive && len(d.EffectivePermissions) != 0 {
			t.Fatalf("ended credential has effective permissions: %+v", d)
		}
	}
	if states["CI reader"] != apiv1.APICredentialRevoked || states["short"] != apiv1.APICredentialExpired || states["deployer"] != apiv1.APICredentialActive {
		t.Fatalf("states %v", states)
	}

	// Audit: lifecycle events, never the secret.
	for typ, n := range map[string]int{"api_credential.created": 3, "api_credential.rotated": 1, "api_credential.revoked": 1} {
		if got := len(events(t, st, typ)); got != n {
			t.Errorf("%s: %d events, want %d", typ, got, n)
		}
	}
	all, _ := st.Events(ctx, store.EventQuery{Limit: 1000})
	for _, ev := range all {
		for _, tok := range []string{sec.Token, rot.Token, edit.Token, ss.Token} {
			if strings.Contains(string(ev.Data), tok) {
				t.Fatalf("secret in event %s: %s", ev.Type, ev.Data)
			}
		}
	}
	// Redaction catches a credential secret pasted under an innocent key.
	if out, changed, _ := store.Redact(json.RawMessage(`{"note":"curl -H 'Authorization: x ` + edit.Token + `'"}`)); !changed || strings.Contains(string(out), edit.Token) {
		t.Fatalf("not redacted: %s", out)
	}

	// Pruning drops long-ended rows.
	clk.Advance(credentialRetention + 91*24*time.Hour)
	if err := s.pruneSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.ListAPICredentials(ctx, p.User.ID); len(list) != 0 {
		t.Fatalf("%d credentials after prune", len(list))
	}
}

func TestAPICredentialLimitAndMFA(t *testing.T) {
	ctx := context.Background()
	s, _, clk, p := newSignedIn(t)
	c := ClientInfo{IP: "10.0.0.9"}
	for i := range apiv1.MaxAPICredentials {
		if _, err := s.CreateAPICredential(ctx, p, credReq("c"+string(rune('a'+i))), c); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.CreateAPICredential(ctx, p, credReq("one too many"), c)
	wantCode(t, err, apiv1.CodeFailedPrecondition)

	s2, _, clk2, p2 := newSignedIn(t)
	_ = clk
	setup, err := s2.BeginMFA(ctx, p2, apiv1.MFAChallenge{Schema: apiv1.SchemaMFAChallenge, Password: credPW}, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.EnableMFA(ctx, p2, apiv1.MFACode{Schema: apiv1.SchemaMFACode, Code: totpNow(t, setup.Secret, clk2.Now())}, c); err != nil {
		t.Fatal(err)
	}
	_, err = s2.CreateAPICredential(ctx, p2, credReq("needs mfa"), c)
	var ae *apiv1.Error
	if apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !asErr(err, &ae) || ae.Details["mfa_required"] != "true" {
		t.Fatalf("without code: %v", err)
	}
	clk2.Advance(30 * time.Second)
	bad := credReq("bad code")
	bad.Code = "000000"
	_, err = s2.CreateAPICredential(ctx, p2, bad, c)
	wantCode(t, err, apiv1.CodePermissionDenied)
	ok := credReq("with mfa")
	ok.Code = totpNow(t, setup.Secret, clk2.Now())
	if _, err := s2.CreateAPICredential(ctx, p2, ok, c); err != nil {
		t.Fatal(err)
	}
	// The same TOTP step cannot be replayed for a rotation.
	_, err = s2.RotateAPICredential(ctx, p2, "apic_x", apiv1.APICredentialRotate{Schema: apiv1.SchemaAPICredentialRotate, Password: credPW, Code: ok.Code}, c)
	wantCode(t, err, apiv1.CodePermissionDenied)
}

// TestAPICredentialHTTP covers bearer authentication through Protect:
// route exclusions, grant and owner bounds, customer scope, account
// changes, and that browser sessions keep their CSRF rules.
func TestAPICredentialHTTP(t *testing.T) {
	ctx := context.Background()
	s, st, _, owner := newSignedIn(t)
	_, ownerCookie, _ := login(s, "owner@example.com", credPW, "")
	ownerP, _ := s.Authenticate(ctx, ownerCookie)
	c := ClientInfo{IP: "10.0.0.9"}
	custA, custB := apiv1.NewID(apiv1.PrefixCustomer), apiv1.NewID(apiv1.PrefixCustomer)

	mux := http.NewServeMux()
	s.Routes(mux)
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := PrincipalFrom(r.Context()); !ok {
			writeError(w, errNoSession)
			return
		}
		w.WriteHeader(204)
	})
	mux.Handle("GET /api/v1/things", s.Require(PermClusterRead, ok))
	mux.Handle("POST /api/v1/things", s.Require(PermClusterEdit, ok))
	mux.Handle("GET /api/v1/ungated", ok)
	mux.Handle("GET /api/v1/customers/{id}", s.Require(PermCustomerRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.CheckCustomer(r, PermCustomerRead, r.PathValue("id"), apiv1.ResourceCustomer, r.PathValue("id")); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(204)
	})))
	h := s.Protect(mux)
	type call struct {
		method, path, bearer, cookie, csrf, origin, body string
	}
	do := func(cl call) *httptest.ResponseRecorder {
		body := cl.body
		if body == "" {
			body = "{}"
		}
		req := httptest.NewRequest(cl.method, cl.path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if cl.bearer != "" {
			req.Header.Set("Authorization", cl.bearer)
		}
		if cl.cookie != "" {
			req.AddCookie(&http.Cookie{Name: CookieName, Value: cl.cookie})
		}
		if cl.csrf != "" {
			req.Header.Set(apiv1.CSRFHeader, cl.csrf)
		}
		if cl.origin != "" {
			req.Header.Set("Origin", cl.origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Management happens from the browser session with CSRF.
	reqBody, _ := json.Marshal(credReq("reader"))
	if got := do(call{method: "POST", path: "/api/v1/me/api-credentials", cookie: ownerCookie, body: string(reqBody)}).Code; got != 403 {
		t.Fatalf("create without CSRF: %d", got)
	}
	rec := do(call{method: "POST", path: "/api/v1/me/api-credentials", cookie: ownerCookie, csrf: ownerP.Session.CSRFToken, body: string(reqBody)})
	var sec apiv1.APICredentialSecret
	if rec.Code != 201 || apiv1.Decode(rec.Body.Bytes(), apiv1.SchemaAPICredentialSecret, &sec) != nil {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	rec = do(call{method: "GET", path: "/api/v1/me/api-credentials", cookie: ownerCookie})
	if rec.Code != 200 || strings.Contains(rec.Body.String(), sec.Token) || !strings.Contains(rec.Body.String(), sec.Credential.ID) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	editSec, err := s.CreateAPICredential(ctx, owner, credReq("editor", "cluster.read", "cluster.edit"), c)
	if err != nil {
		t.Fatal(err)
	}
	rd, ed := "Bearer "+sec.Token, "Bearer "+editSec.Token

	for _, cl := range []struct {
		call
		want int
	}{
		{call{method: "GET", path: "/api/v1/things", bearer: rd}, 204},
		{call{method: "POST", path: "/api/v1/things", bearer: rd}, 403}, // read-only by default
		{call{method: "POST", path: "/api/v1/things", bearer: ed}, 204}, // granted: no CSRF needed
		{call{method: "POST", path: "/api/v1/things", bearer: ed, origin: "https://evil.example"}, 403},
		{call{method: "GET", path: "/api/v1/ungated", bearer: rd}, 401}, // no permission gate, no credential
		{call{method: "GET", path: "/api/v1/ungated", cookie: ownerCookie}, 204},
		{call{method: "GET", path: "/api/v1/me", bearer: rd}, 403},
		{call{method: "GET", path: "/api/v1/me/sessions", bearer: rd}, 403},
		{call{method: "PUT", path: "/api/v1/me/password", bearer: ed}, 403},
		{call{method: "GET", path: "/api/v1/session", bearer: rd}, 403},
		{call{method: "POST", path: "/api/v1/session", bearer: rd}, 403},
		{call{method: "DELETE", path: "/api/v1/session", bearer: rd}, 403},
		{call{method: "GET", path: "/api/v1/setup", bearer: rd}, 403},
		{call{method: "POST", path: "/api/v1/setup/owner", bearer: rd}, 403},
		{call{method: "POST", path: "/api/v1/team/invitations/accept", bearer: rd}, 403},
		{call{method: "GET", path: "/api/v1/me/api-credentials", bearer: rd}, 403},
		{call{method: "POST", path: "/api/v1/me/api-credentials", bearer: ed}, 403},
		{call{method: "GET", path: "/api/v1/users/" + owner.User.ID + "/api-credentials", bearer: rd}, 403},
		{call{method: "GET", path: "/api/v1/users", bearer: rd}, 200}, // team.read granted
		{call{method: "GET", path: "/api/v1/things", bearer: "Bearer erdk1_wrong"}, 401},
		{call{method: "GET", path: "/api/v1/things", bearer: "Basic Zm9vOmJhcg=="}, 401},
		{call{method: "GET", path: "/api/v1/things", bearer: "Bearer erdk1_wrong", cookie: ownerCookie}, 401}, // no fallback to the cookie
		{call{method: "GET", path: "/api/v1/version", bearer: rd}, 404},                                       // public routes still work (not on this mux)
		// Browser sessions keep CSRF.
		{call{method: "POST", path: "/api/v1/things", cookie: ownerCookie}, 403},
		{call{method: "POST", path: "/api/v1/things", cookie: ownerCookie, csrf: ownerP.Session.CSRFToken}, 204},
	} {
		rec := do(cl.call)
		if rec.Code != cl.want {
			t.Errorf("%s %s bearer=%q cookie=%v: %d, want %d (%s)", cl.method, cl.path, cl.bearer, cl.cookie != "", rec.Code, cl.want, rec.Body)
		}
		if rec.Code == 401 && cl.bearer != "" && !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") && cl.path != "/api/v1/ungated" {
			t.Errorf("%s: WWW-Authenticate %q", cl.path, rec.Header().Get("WWW-Authenticate"))
		}
	}
	denied := events(t, st, "access.denied")
	if len(denied) == 0 || !strings.Contains(string(denied[0].Data), `"via":"api_credential"`) ||
		!strings.Contains(string(denied[0].Data), sec.Credential.ID) {
		t.Fatalf("denial audit: %+v", denied)
	}

	// Account changes bound credentials at every request.
	op := putTestUser(t, st, apiv1.User{Email: "op@example.com", Role: apiv1.UserOperator, Status: apiv1.UserActive})
	opP, _ := signIn(t, s, "op@example.com")
	opSec, err := s.CreateAPICredential(ctx, opP, credReq("op edit", "cluster.read", "cluster.edit"), c)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateAPICredential(ctx, opP, credReq("op team", "team.read", "audit.read", "customer.manage"), c)
	if err != nil {
		t.Fatal(err)
	}
	opB := "Bearer " + opSec.Token
	if got := do(call{method: "POST", path: "/api/v1/things", bearer: opB}).Code; got != 204 {
		t.Fatalf("operator edit: %d", got)
	}
	update := func(role apiv1.UserRole, status apiv1.UserStatus, scope apiv1.UserScope, ids ...string) {
		t.Helper()
		_, rev, err := s.GetUser(ctx, op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.UpdateUser(ctx, owner, op.ID, rev, apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate, DisplayName: "U",
			Role: role, Status: status, Scope: scope, CustomerIDs: ids}, c); err != nil {
			t.Fatal(err)
		}
	}
	update(apiv1.UserViewer, apiv1.UserActive, "")
	if got := do(call{method: "POST", path: "/api/v1/things", bearer: opB}).Code; got != 403 {
		t.Fatalf("demoted owner's credential still edits: %d", got)
	}
	if got := do(call{method: "GET", path: "/api/v1/things", bearer: opB}).Code; got != 204 {
		t.Fatalf("demoted read: %d", got)
	}
	list, _ := s.ListAPICredentials(ctx, op.ID)
	for _, d := range list {
		if slices.Contains(d.EffectivePermissions, "cluster.edit") || slices.Contains(d.EffectivePermissions, "customer.manage") {
			t.Fatalf("effective after demotion: %+v", d)
		}
	}
	// Promotion back restores the stored grants, never more.
	update(apiv1.UserOperator, apiv1.UserActive, "")
	if got := do(call{method: "POST", path: "/api/v1/things", bearer: opB}).Code; got != 204 {
		t.Fatalf("restored edit: %d", got)
	}
	// Disabling revokes; re-enabling does not bring credentials back.
	// An already expired credential is revoked too, so rotation cannot revive it.
	if err := st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE auth_api_credentials SET expires_at = 1 WHERE user_id = ? AND name = 'op team'`, op.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	update(apiv1.UserOperator, apiv1.UserDisabled, "")
	if got := do(call{method: "GET", path: "/api/v1/things", bearer: opB}).Code; got != 401 {
		t.Fatalf("disabled owner's credential: %d", got)
	}
	update(apiv1.UserOperator, apiv1.UserActive, "")
	if got := do(call{method: "GET", path: "/api/v1/things", bearer: opB}).Code; got != 401 {
		t.Fatalf("revoked credential revived: %d", got)
	}
	list, _ = s.ListAPICredentials(ctx, op.ID)
	list, _ = s.ListAPICredentials(ctx, op.ID)
	if len(list) != 2 {
		t.Fatalf("after disable: %+v", list)
	}
	for _, d := range list {
		if d.State != apiv1.APICredentialRevoked || d.RevokeReason != "user_disabled" {
			t.Fatalf("after disable: %+v", d)
		}
	}
	// Owners see and revoke members' credentials (team.manage); removal deletes them.
	opP, _ = signIn(t, s, "op@example.com")
	again, err := s.CreateAPICredential(ctx, opP, credReq("again"), c)
	if err != nil {
		t.Fatal(err)
	}
	if got := do(call{method: "GET", path: "/api/v1/users/" + op.ID + "/api-credentials", cookie: ownerCookie}).Code; got != 200 {
		t.Fatalf("admin list: %d", got)
	}
	if got := do(call{method: "DELETE", path: "/api/v1/users/" + op.ID + "/api-credentials/" + again.Credential.ID, cookie: ownerCookie,
		csrf: ownerP.Session.CSRFToken}).Code; got != 204 {
		t.Fatalf("admin revoke: %d", got)
	}
	if got := do(call{method: "GET", path: "/api/v1/things", bearer: "Bearer " + again.Token}).Code; got != 401 {
		t.Fatalf("admin-revoked credential: %d", got)
	}
	_, rev, _ := s.GetUser(ctx, op.ID)
	if err := s.DeleteUser(ctx, owner, op.ID, rev, c); err != nil {
		t.Fatal(err)
	}
	var n int
	st.View(ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT count(*) FROM auth_api_credentials WHERE user_id = ?`, op.ID).Scan(&n)
	})
	if n != 0 {
		t.Fatalf("%d credentials left after removal", n)
	}

	// Customer scope follows the owner.
	putTestUser(t, st, apiv1.User{Email: "scoped@example.com", Role: apiv1.UserOperator, Status: apiv1.UserActive,
		Scope: apiv1.ScopeCustomers, CustomerIDs: []string{custA}})
	scP, _ := signIn(t, s, "scoped@example.com")
	_, err = s.CreateAPICredential(ctx, scP, credReq("cluster", "cluster.read"), c)
	wantCode(t, err, apiv1.CodePermissionDenied) // the owner does not hold it
	scSec, err := s.CreateAPICredential(ctx, scP, credReq("scoped"), c)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(scSec.Credential.Permissions, []string{"customer.read", "service.read"}) {
		t.Fatalf("scoped defaults %v", scSec.Credential.Permissions)
	}
	scB := "Bearer " + scSec.Token
	for path, want := range map[string]int{"/api/v1/customers/" + custA: 204, "/api/v1/customers/" + custB: 404, "/api/v1/things": 403} {
		if got := do(call{method: "GET", path: path, bearer: scB}).Code; got != want {
			t.Errorf("scoped %s: %d, want %d", path, got, want)
		}
	}
}

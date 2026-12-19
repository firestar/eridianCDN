package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

func TestEffectivePermissionMatrix(t *testing.T) {
	a, b := apiv1.NewID(apiv1.PrefixCustomer), apiv1.NewID(apiv1.PrefixCustomer)
	user := func(role apiv1.UserRole, scope apiv1.UserScope, ids ...string) apiv1.User {
		return apiv1.User{Role: role, Status: apiv1.UserActive, Scope: scope, CustomerIDs: ids}
	}
	for _, c := range []struct {
		name string
		u    apiv1.User
		perm Permission
		cust string
		want bool
	}{
		{"owner anything", user(apiv1.UserOwner, ""), PermTeamManage, "", true},
		{"owner ignores stray scope", user(apiv1.UserOwner, apiv1.ScopeCustomers, a), PermClusterEdit, "", true},
		{"operator infra cluster", user(apiv1.UserOperator, ""), PermClusterEdit, "", true},
		{"operator no team.manage", user(apiv1.UserOperator, ""), PermTeamManage, "", false},
		{"operator infra any customer", user(apiv1.UserOperator, apiv1.ScopeInfrastructure), PermCustomerEdit, b, true},
		{"viewer no edit", user(apiv1.UserViewer, ""), PermCustomerEdit, a, false},
		{"viewer no service edit", user(apiv1.UserViewer, ""), PermServiceEdit, a, false},
		{"scoped own customer", user(apiv1.UserOperator, apiv1.ScopeCustomers, a), PermCustomerEdit, a, true},
		{"scoped other customer", user(apiv1.UserOperator, apiv1.ScopeCustomers, a), PermCustomerEdit, b, false},
		{"scoped unowned", user(apiv1.UserOperator, apiv1.ScopeCustomers, a), PermServiceRead, "", false},
		{"scoped no cluster", user(apiv1.UserOperator, apiv1.ScopeCustomers, a), PermClusterRead, "", false},
		{"scoped no manage", user(apiv1.UserOperator, apiv1.ScopeCustomers, a), PermCustomerManage, a, false},
		{"scoped no audit", user(apiv1.UserViewer, apiv1.ScopeCustomers, a), PermAuditRead, "", false},
		{"scoped viewer reads own", user(apiv1.UserViewer, apiv1.ScopeCustomers, a, b), PermServiceRead, b, true},
		{"disabled nothing", apiv1.User{Role: apiv1.UserOwner, Status: apiv1.UserDisabled}, PermCustomerRead, a, false},
	} {
		if got := AllowedCustomer(c.u, c.perm, c.cust); got != c.want {
			t.Errorf("%s: AllowedCustomer = %v, want %v", c.name, got, c.want)
		}
	}
	e := Effective(user(apiv1.UserViewer, apiv1.ScopeCustomers, b, a))
	if e.Scope != apiv1.ScopeCustomers || len(e.Granted) != 2 || e.Granted[0].Scope != apiv1.ScopeCustomers ||
		!slices.IsSorted(e.CustomerIDs) || len(e.Denied) != len(AllPermissions)-2 {
		t.Fatalf("effective: %+v", e)
	}
	if got := PermissionNames(user(apiv1.UserOwner, "")); len(got) != len(AllPermissions) {
		t.Fatalf("owner names: %v", got)
	}
}

func newSignedIn(t *testing.T) (*Service, *store.Store, *clock, *Principal) {
	t.Helper()
	s, st, clk := newTest(t, Options{})
	_, cookie := setupOwner(t, s)
	p, err := s.Authenticate(context.Background(), cookie)
	if err != nil {
		t.Fatal(err)
	}
	return s, st, clk, p
}

func login(s *Service, email, password, code string) (apiv1.Session, string, error) {
	return s.Login(context.Background(), apiv1.Login{Schema: apiv1.SchemaLogin, Email: email, Password: password, MFACode: code}, ClientInfo{IP: "10.0.0.9"})
}

func totpNow(t *testing.T, secret string, now time.Time) string {
	t.Helper()
	key, err := totpEncoding.DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	return hotp(key, uint64(totpStep(now)))
}

func TestHOTPVectors(t *testing.T) {
	// RFC 4226 appendix D.
	key := []byte("12345678901234567890")
	for i, want := range []string{"755224", "287082", "359152", "969429", "338314"} {
		if got := hotp(key, uint64(i)); got != want {
			t.Fatalf("hotp(%d) = %s, want %s", i, got, want)
		}
	}
}

func TestMFAEnrollLoginRecoveryAndReset(t *testing.T) {
	ctx := context.Background()
	s, st, clk, p := newSignedIn(t)
	c := ClientInfo{IP: "10.0.0.9"}
	const pw = "a long enough password"
	ch := apiv1.MFAChallenge{Schema: apiv1.SchemaMFAChallenge, Password: pw}

	// A second session that enabling MFA must end.
	_, other, err := login(s, "owner@example.com", pw, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginMFA(ctx, p, apiv1.MFAChallenge{Schema: apiv1.SchemaMFAChallenge, Password: "wrong password!!"}, c); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("setup with wrong password: %v", err)
	}
	setup, err := s.BeginMFA(ctx, p, ch, c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(setup.OTPAuthURI, "otpauth://totp/Meridian:owner@example.com?") || setup.Digits != 6 || setup.Period != 30 {
		t.Fatalf("setup: %+v", setup)
	}
	// Pending setup is not enforced.
	if _, _, err := login(s, "owner@example.com", pw, ""); err != nil {
		t.Fatalf("login during pending setup: %v", err)
	}
	if _, err := s.EnableMFA(ctx, p, apiv1.MFACode{Schema: apiv1.SchemaMFACode, Code: "000000"}, c); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("enable with wrong code: %v", err)
	}
	rc, err := s.EnableMFA(ctx, p, apiv1.MFACode{Schema: apiv1.SchemaMFACode, Code: totpNow(t, setup.Secret, clk.Now())}, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(rc.Codes) != recoveryN {
		t.Fatalf("recovery codes: %v", rc.Codes)
	}
	if _, err := s.Authenticate(ctx, other); apiv1.CodeOf(err) != apiv1.CodeUnauthenticated {
		t.Fatalf("other session survived MFA enable: %v", err)
	}
	if u, _, _ := s.GetUser(ctx, p.User.ID); !u.MFAEnabled {
		t.Fatal("user doc not marked mfa_enabled")
	}
	if st, _ := s.MFAStatus(ctx, p.User.ID); !st.Enabled || st.RecoveryRemaining != recoveryN {
		t.Fatalf("status: %+v", st)
	}

	// Password alone now asks for a code, without counting a failure.
	_, _, err = login(s, "owner@example.com", pw, "")
	var ae *apiv1.Error
	if apiv1.CodeOf(err) != apiv1.CodeUnauthenticated || !asErr(err, &ae) || ae.Details["mfa_required"] != "true" {
		t.Fatalf("no code: %v", err)
	}
	// The code used to enable is already spent (replay); the next step works.
	clk.Advance(30 * time.Second)
	code := totpNow(t, setup.Secret, clk.Now())
	if _, _, err := login(s, "owner@example.com", pw, code); err != nil {
		t.Fatalf("login with TOTP: %v", err)
	}
	if _, _, err := login(s, "owner@example.com", pw, code); apiv1.CodeOf(err) != apiv1.CodeUnauthenticated {
		t.Fatalf("TOTP replay accepted: %v", err)
	}
	// Wrong password with a good code still fails.
	clk.Advance(30 * time.Second)
	if _, _, err := login(s, "owner@example.com", "wrong password!!", totpNow(t, setup.Secret, clk.Now())); apiv1.CodeOf(err) != apiv1.CodeUnauthenticated {
		t.Fatalf("bad password + code: %v", err)
	}
	// Recovery codes work once, in any case/format.
	rec := strings.ToUpper(rc.Codes[0])
	if _, _, err := login(s, "owner@example.com", pw, rec); err != nil {
		t.Fatalf("recovery login: %v", err)
	}
	if _, _, err := login(s, "owner@example.com", pw, rc.Codes[0]); apiv1.CodeOf(err) != apiv1.CodeUnauthenticated {
		t.Fatalf("recovery code reused: %v", err)
	}
	if st, _ := s.MFAStatus(ctx, p.User.ID); st.RecoveryRemaining != recoveryN-1 {
		t.Fatalf("remaining: %+v", st)
	}
	if n := len(events(t, st, "session.login_failed")); n < 2 {
		t.Fatalf("login_failed events: %d", n)
	}

	// Regenerating needs password + factor and invalidates old codes.
	clk.Advance(30 * time.Second)
	if _, err := s.RegenerateRecoveryCodes(ctx, p, ch, c); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("regenerate without code: %v", err)
	}
	ch.Code = totpNow(t, setup.Secret, clk.Now())
	rc2, err := s.RegenerateRecoveryCodes(ctx, p, ch, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := login(s, "owner@example.com", pw, rc.Codes[1]); apiv1.CodeOf(err) != apiv1.CodeUnauthenticated {
		t.Fatalf("old recovery code still valid: %v", err)
	}

	// Owner MFA reset for a member who lost the device: needs team.manage on
	// someone else; the member's sessions end and password alone works.
	addUser(t, s, st, "member@example.com", apiv1.UserOperator, apiv1.UserActive)
	_, mc, _ := login(s, "member@example.com", pw, "")
	mp, _ := s.Authenticate(ctx, mc)
	ms, err := s.BeginMFA(ctx, mp, apiv1.MFAChallenge{Schema: apiv1.SchemaMFAChallenge, Password: pw}, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnableMFA(ctx, mp, apiv1.MFACode{Schema: apiv1.SchemaMFACode, Code: totpNow(t, ms.Secret, clk.Now())}, c); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ResetMFA(ctx, p, p.User.ID, c); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("self reset: %v", err)
	}
	if _, _, err := s.ResetMFA(ctx, p, mp.User.ID, c); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, mc); apiv1.CodeOf(err) != apiv1.CodeUnauthenticated {
		t.Fatal("member session survived MFA reset")
	}
	if _, _, err := login(s, "member@example.com", pw, ""); err != nil {
		t.Fatalf("member login after reset: %v", err)
	}

	// Disabling own MFA with a recovery code.
	if _, err := s.DisableMFA(ctx, p, apiv1.MFAChallenge{Schema: apiv1.SchemaMFAChallenge, Password: pw, Code: rc2.Codes[3]}, c); err != nil {
		t.Fatal(err)
	}
	if _, _, err := login(s, "owner@example.com", pw, ""); err != nil {
		t.Fatalf("login after disable: %v", err)
	}
	// No secret leaks into the audit log.
	all, _ := st.Events(ctx, store.EventQuery{Limit: 1000})
	for _, ev := range all {
		for _, secret := range append([]string{setup.Secret, ms.Secret}, rc2.Codes...) {
			if strings.Contains(string(ev.Data), secret) {
				t.Fatalf("%s leaks MFA secret", ev.Type)
			}
		}
	}
}

func asErr(err error, out **apiv1.Error) bool {
	e, ok := err.(*apiv1.Error)
	if ok {
		*out = e
	}
	return ok
}

func TestMFACodeGuessingThrottled(t *testing.T) {
	ctx := context.Background()
	s, _, clk, p := newSignedIn(t)
	c := ClientInfo{IP: "10.0.0.9"}
	const pw = "a long enough password"
	setup, _ := s.BeginMFA(ctx, p, apiv1.MFAChallenge{Schema: apiv1.SchemaMFAChallenge, Password: pw}, c)
	if _, err := s.EnableMFA(ctx, p, apiv1.MFACode{Schema: apiv1.SchemaMFACode, Code: totpNow(t, setup.Secret, clk.Now())}, c); err != nil {
		t.Fatal(err)
	}
	attacker := ClientInfo{IP: "203.0.113.9"}
	for range accountMaxFailures {
		_, _, err := s.Login(ctx, apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@example.com", Password: pw, MFACode: "123456"}, attacker)
		if apiv1.CodeOf(err) != apiv1.CodeUnauthenticated {
			t.Fatalf("guess: %v", err)
		}
	}
	clk.Advance(30 * time.Second)
	_, _, err := s.Login(ctx, apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@example.com", Password: pw,
		MFACode: totpNow(t, setup.Secret, clk.Now())}, attacker)
	if apiv1.CodeOf(err) != apiv1.CodeResourceExhausted {
		t.Fatalf("known password lifted the code throttle: %v", err)
	}
}

func TestSessionsProfileAndPassword(t *testing.T) {
	ctx := context.Background()
	s, st, _, p := newSignedIn(t)
	c := ClientInfo{IP: "10.0.0.9", UserAgent: "test-browser"}
	const pw = "a long enough password"
	_, c2, _ := login(s, "owner@example.com", pw, "")
	_, c3, _ := login(s, "owner@example.com", pw, "")

	list, err := s.ListSessions(ctx, p.User.ID, p.Session.ID)
	if err != nil || len(list) != 3 {
		t.Fatalf("sessions: %v %+v", err, list)
	}
	cur := 0
	for _, si := range list {
		if si.Current {
			cur++
		}
	}
	if cur != 1 {
		t.Fatalf("current marks: %d", cur)
	}
	p2, _ := s.Authenticate(ctx, c2)
	if err := s.RevokeSession(ctx, p.Actor(), p.User.ID, p2.Session.ID, "revoked_by_user", c); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, c2); apiv1.CodeOf(err) != apiv1.CodeUnauthenticated {
		t.Fatal("revoked session still valid")
	}
	if err := s.RevokeSession(ctx, p.Actor(), "usr_other", p.Session.ID, "x", c); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("revoke someone else's session id: %v", err)
	}

	// Profile: name change is free, email change needs the password and
	// a free address; sign-in follows the new email.
	_, rev, _ := s.GetUser(ctx, p.User.ID)
	u, rev, err := s.UpdateProfile(ctx, p, rev, apiv1.ProfileUpdate{Schema: apiv1.SchemaProfileUpdate, DisplayName: "  Renamed ", Email: "owner@example.com"}, c)
	if err != nil || u.DisplayName != "Renamed" {
		t.Fatalf("rename: %v %+v", err, u)
	}
	addUser(t, s, st, "taken@example.com", apiv1.UserViewer, apiv1.UserActive)
	newEmail := apiv1.ProfileUpdate{Schema: apiv1.SchemaProfileUpdate, DisplayName: "Renamed", Email: "New@Example.com"}
	if _, _, err := s.UpdateProfile(ctx, p, rev, newEmail, c); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("email change without password: %v", err)
	}
	newEmail.CurrentPassword = "wrong password!!"
	if _, _, err := s.UpdateProfile(ctx, p, rev, newEmail, c); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("email change with wrong password: %v", err)
	}
	newEmail.CurrentPassword = pw
	taken := newEmail
	taken.Email = "taken@example.com"
	if _, _, err := s.UpdateProfile(ctx, p, rev, taken, c); apiv1.CodeOf(err) != apiv1.CodeConflict {
		t.Fatalf("taken email: %v", err)
	}
	if _, _, err := s.UpdateProfile(ctx, p, rev-1, newEmail, c); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale revision: %v", err)
	}
	if u, _, err = s.UpdateProfile(ctx, p, rev, newEmail, c); err != nil || u.Email != "new@example.com" {
		t.Fatalf("email change: %v %+v", err, u)
	}
	if _, _, err := login(s, "owner@example.com", pw, ""); apiv1.CodeOf(err) != apiv1.CodeUnauthenticated {
		t.Fatal("old email still signs in")
	}
	if _, _, err := login(s, "new@example.com", pw, ""); err != nil {
		t.Fatalf("new email: %v", err)
	}

	// Password change keeps this session, ends the others.
	p, _ = s.Authenticate(ctx, p.token)
	if _, err := s.ChangePassword(ctx, p, apiv1.PasswordChange{Schema: apiv1.SchemaPasswordChange, CurrentPassword: "nope nope nope", NewPassword: "another long password"}, c); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("wrong current password: %v", err)
	}
	n, err := s.ChangePassword(ctx, p, apiv1.PasswordChange{Schema: apiv1.SchemaPasswordChange, CurrentPassword: pw, NewPassword: "another long password"}, c)
	if err != nil || n < 2 {
		t.Fatalf("change password: %d %v", n, err)
	}
	if _, err := s.Authenticate(ctx, c3); apiv1.CodeOf(err) != apiv1.CodeUnauthenticated {
		t.Fatal("other session survived password change")
	}
	if _, err := s.Authenticate(ctx, p.token); err != nil {
		t.Fatalf("current session ended: %v", err)
	}
	if _, _, err := login(s, "new@example.com", "another long password", ""); err != nil {
		t.Fatal(err)
	}
	// Revoke all others.
	if n, err := s.RevokeSessions(ctx, p.Actor(), p.User.ID, p.Session.ID, "revoked_by_user", c); err != nil || n != 1 {
		t.Fatalf("revoke others: %d %v", n, err)
	}
}

// TestLastOwnerConcurrent: two owners demoting each other at once cannot
// both succeed.
func TestLastOwnerConcurrent(t *testing.T) {
	ctx := context.Background()
	s, st, _, p1 := newSignedIn(t)
	addUser(t, s, st, "second@example.com", apiv1.UserOwner, apiv1.UserActive)
	_, c2, _ := login(s, "second@example.com", "a long enough password", "")
	p2, _ := s.Authenticate(ctx, c2)
	var (
		wg   sync.WaitGroup
		errs [2]error
	)
	for i, pair := range [][2]*Principal{{p1, p2}, {p2, p1}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = s.UpdateUser(ctx, pair[0], pair[1].User.ID, 1, apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate,
				DisplayName: "Demoted", Role: apiv1.UserViewer, Status: apiv1.UserActive}, ClientInfo{})
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("demotions succeeded: %d (%v)", ok, errs)
	}
	owners := 0
	st.View(ctx, func(r *store.ReadTx) error {
		return eachUser(r, func(u apiv1.User) error {
			if isActiveOwner(u) {
				owners++
			}
			return nil
		})
	})
	if owners != 1 {
		t.Fatalf("%d active owners", owners)
	}
}

func TestInvitationExpiry(t *testing.T) {
	ctx := context.Background()
	s, _, clk, p := newSignedIn(t)
	inv, err := s.CreateInvitation(ctx, p, apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "late@example.com", Role: apiv1.UserViewer, TTLSeconds: 3600}, ClientInfo{})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Hour)
	acc := apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept, Token: inv.Token, Password: "a long enough password"}
	if _, _, err := s.AcceptInvitation(ctx, acc, ClientInfo{IP: "10.0.0.5"}); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("expired accept: %v", err)
	}
	list, _ := s.ListInvitations(ctx)
	if len(list) != 1 || list[0].State != apiv1.TeamInviteExpired {
		t.Fatalf("list: %+v", list)
	}
	// An expired invitation does not block a new one for the same email.
	if _, err := s.CreateInvitation(ctx, p, apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "late@example.com", Role: apiv1.UserViewer}, ClientInfo{}); err != nil {
		t.Fatal(err)
	}
	// Concurrent accepts of one token create one account.
	inv2, _ := s.CreateInvitation(ctx, p, apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "race@example.com", Role: apiv1.UserViewer}, ClientInfo{})
	var (
		wg sync.WaitGroup
		mu sync.Mutex
		ok int
	)
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := s.AcceptInvitation(ctx, apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept, Token: inv2.Token,
				Password: "a long enough password"}, ClientInfo{IP: "10.0.1." + string(rune('1'+i))})
			if err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d accepts succeeded", ok)
	}
}

// TestTeamRoutesAuthorization checks the HTTP gates on the team routes with
// a viewer and an anonymous caller (full flows live in the controller
// package's TestTeamAccessAPI).
func TestTeamRoutesAuthorization(t *testing.T) {
	s, st, _, _ := newSignedIn(t)
	addUser(t, s, st, "viewer@example.com", apiv1.UserViewer, apiv1.UserActive)
	_, vc, _ := login(s, "viewer@example.com", "a long enough password", "")
	vp, _ := s.Authenticate(context.Background(), vc)
	mux := http.NewServeMux()
	s.Routes(mux)
	h := s.Protect(mux)
	call := func(method, path, cookie, csrf string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: CookieName, Value: cookie})
		}
		if csrf != "" {
			req.Header.Set(apiv1.CSRFHeader, csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, c := range []struct {
		method, path, cookie, csrf string
		want                       int
	}{
		{"GET", "/api/v1/users", "", "", 401},
		{"GET", "/api/v1/me", "", "", 401},
		{"POST", "/api/v1/team/invitations/lookup", "", "", 400}, // public: reaches validation
		{"POST", "/api/v1/team/invitations/accept", "", "", 400},
		{"GET", "/api/v1/users", vc, "", 200},
		{"GET", "/api/v1/me/sessions", vc, "", 200},
		{"GET", "/api/v1/users/" + vp.User.ID + "/sessions", vc, "", 403},
		{"POST", "/api/v1/team/invitations", vc, vp.Session.CSRFToken, 403},
		{"DELETE", "/api/v1/me/sessions", vc, "", 403}, // CSRF
		{"DELETE", "/api/v1/me/sessions", vc, vp.Session.CSRFToken, 200},
	} {
		if got := call(c.method, c.path, c.cookie, c.csrf); got != c.want {
			t.Errorf("%s %s (cookie=%v csrf=%v): %d, want %d", c.method, c.path, c.cookie != "", c.csrf != "", got, c.want)
		}
	}
}

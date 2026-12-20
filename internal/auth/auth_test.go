package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var fast = Hasher{Iterations: 1000}

func newTest(t *testing.T, opts Options) (*Service, *store.Store, *clock) {
	t.Helper()
	clk := &clock{t: time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), store.FileName), store.Options{Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	opts.Now = clk.Now
	opts.Hasher = fast
	return New(Static(st), opts), st, clk
}

func wantCode(t *testing.T, err error, code apiv1.Code) {
	t.Helper()
	if got := apiv1.CodeOf(err); got != code {
		t.Fatalf("error %v: code %q, want %q", err, got, code)
	}
}

func ownerReq(token string) apiv1.OwnerSetup {
	return apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "a long enough password"}
}

func events(t *testing.T, st *store.Store, typ string) []apiv1.Event {
	t.Helper()
	evs, err := st.Events(context.Background(), store.EventQuery{Type: typ, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestPasswordHash(t *testing.T) {
	h := fast
	a, err := h.Hash("hunter2 hunter2")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := h.Hash("hunter2 hunter2")
	if a == b || !strings.HasPrefix(a, "pbkdf2-sha256$1000$") {
		t.Fatalf("hashes not salted or wrong format: %s %s", a, b)
	}
	if ok, rehash, err := h.Verify(a, "hunter2 hunter2"); !ok || rehash || err != nil {
		t.Fatalf("verify: %v %v %v", ok, rehash, err)
	}
	if ok, _, _ := h.Verify(a, "hunter2 hunter3"); ok {
		t.Fatal("wrong password accepted")
	}
	// Stronger settings ask for a rehash after a successful check.
	if ok, rehash, _ := (Hasher{Iterations: 2000}).Verify(a, "hunter2 hunter2"); !ok || !rehash {
		t.Fatal("weaker hash not flagged for rehash")
	}
	for _, bad := range []string{"", "plain", "pbkdf2-sha256$1$AAAA$AAAA", "bcrypt$10$x$y", strings.Replace(a, "$1000$", "$999999999$", 1)} {
		if ok, _, err := h.Verify(bad, "x"); ok || err == nil {
			t.Fatalf("malformed hash %q accepted", bad)
		}
	}
	// Production default stays at the OWASP figure.
	if (Hasher{}).iterations() != 600_000 {
		t.Fatal("default iterations changed")
	}
}

func TestConcurrentBootstrapCreatesOneOwner(t *testing.T) {
	ctx := context.Background()
	s, st, _ := newTest(t, Options{})
	token, err := s.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const n = 16
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		ok      int
		codes   = map[apiv1.Code]int{}
		start   = make(chan struct{})
		cookies = map[string]bool{}
	)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := ownerReq(token)
			req.Email = "owner" + string(rune('a'+i)) + "@example.com"
			<-start
			_, tok, err := s.Setup(ctx, req, ClientInfo{IP: "10.0.0.1"})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ok++
				cookies[tok] = true
			} else {
				codes[apiv1.CodeOf(err)]++
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok != 1 || codes[apiv1.CodeConflict] != n-1 {
		t.Fatalf("successes %d, failures %v", ok, codes)
	}
	var users []store.Resource
	st.View(ctx, func(r *store.ReadTx) error {
		users, err = r.List(apiv1.ResourceUser, "", 100)
		return err
	})
	if len(users) != 1 {
		t.Fatalf("%d users created", len(users))
	}
	if got := len(events(t, st, "setup.completed")); got != 1 {
		t.Fatalf("%d setup.completed events", got)
	}
	if got := len(events(t, st, "setup.rejected")); got != n-1 {
		t.Fatalf("%d setup.rejected events, want %d", got, n-1)
	}
	// Replay after the fact is refused too.
	_, _, err = s.Setup(ctx, ownerReq(token), ClientInfo{})
	wantCode(t, err, apiv1.CodeConflict)
}

func TestBootstrapTokenFileLifecycle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file := filepath.Join(dir, TokenFileName)
	s, _, clk := newTest(t, Options{TokenFile: file, BootstrapTTL: time.Hour})

	tok1, err := s.EnsureBootstrapToken(ctx)
	if err != nil || tok1 == "" {
		t.Fatalf("issue: %q %v", tok1, err)
	}
	b, err := os.ReadFile(file)
	if err != nil || strings.TrimSpace(string(b)) != tok1 {
		t.Fatalf("token file: %q %v", b, err)
	}
	if fi, _ := os.Stat(file); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode %v", fi.Mode().Perm())
	}
	// A restart (or periodic check) keeps a live token that is still on disk.
	if tok, err := s.EnsureBootstrapToken(ctx); tok != "" || err != nil {
		t.Fatalf("live token replaced: %q %v", tok, err)
	}

	// Expiry: the old token stops working and a new one is written.
	clk.Advance(time.Hour + time.Second)
	_, _, err = s.Setup(ctx, ownerReq(tok1), ClientInfo{})
	wantCode(t, err, apiv1.CodePermissionDenied)
	tok2, err := s.EnsureBootstrapToken(ctx)
	if err != nil || tok2 == "" || tok2 == tok1 {
		t.Fatalf("reissue after expiry: %q %v", tok2, err)
	}
	_, _, err = s.Setup(ctx, ownerReq(tok1), ClientInfo{})
	wantCode(t, err, apiv1.CodePermissionDenied)

	// Losing the file rotates the token as well.
	os.Remove(file)
	tok3, _ := s.EnsureBootstrapToken(ctx)
	if tok3 == "" || tok3 == tok2 {
		t.Fatal("token not rotated after file loss")
	}

	if _, _, err := s.Setup(ctx, ownerReq(tok3), ClientInfo{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("token file left after setup: %v", err)
	}
	if tok, err := s.EnsureBootstrapToken(ctx); tok != "" || err != nil {
		t.Fatalf("token issued after setup: %q %v", tok, err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("token file recreated after setup")
	}
}

func TestSetupBeforeTokenIssued(t *testing.T) {
	s, _, _ := newTest(t, Options{})
	_, _, err := s.Setup(context.Background(), ownerReq("anything"), ClientInfo{})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
}

func setupOwner(t *testing.T, s *Service) (apiv1.Session, string) {
	t.Helper()
	ctx := context.Background()
	tok, err := s.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sess, cookie, err := s.Setup(ctx, ownerReq(tok), ClientInfo{IP: "10.0.0.9"})
	if err != nil {
		t.Fatal(err)
	}
	return sess, cookie
}

func TestSessionIdleAndAbsoluteExpiry(t *testing.T) {
	ctx := context.Background()
	s, st, clk := newTest(t, Options{SessionIdle: time.Hour, SessionMax: 3 * time.Hour})
	sess, cookie := setupOwner(t, s)
	if !sess.IdleExpiresAt.Equal(sess.CreatedAt.Add(time.Hour)) || !sess.ExpiresAt.Equal(sess.CreatedAt.Add(3*time.Hour)) {
		t.Fatalf("expiry times: %+v", sess)
	}

	// Activity keeps the session alive past the idle limit...
	for range 5 {
		clk.Advance(50 * time.Minute)
		if _, err := s.Authenticate(ctx, cookie); err != nil && clk.Now().Before(sess.ExpiresAt) {
			t.Fatalf("active session dropped at %v: %v", clk.Now(), err)
		}
	}
	// ...but never past the absolute limit.
	_, err := s.Authenticate(ctx, cookie)
	wantCode(t, err, apiv1.CodeUnauthenticated)

	// An idle session expires.
	login := apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@example.com", Password: "a long enough password"}
	_, cookie2, err := s.Login(ctx, login, ClientInfo{IP: "10.0.0.9"})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Hour + time.Second)
	_, err = s.Authenticate(ctx, cookie2)
	wantCode(t, err, apiv1.CodeUnauthenticated)

	// Unknown or garbage cookies.
	for _, c := range []string{"", "x", strings.Repeat("a", 500)} {
		_, err := s.Authenticate(ctx, c)
		wantCode(t, err, apiv1.CodeUnauthenticated)
	}

	// Pruning removes long-dead rows.
	clk.Advance(sessionRetention + 4*time.Hour)
	if err := s.pruneSessions(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	st.View(ctx, func(r *store.ReadTx) error { return r.QueryRow(`SELECT count(*) FROM auth_sessions`).Scan(&n) })
	if n != 0 {
		t.Fatalf("%d sessions after prune", n)
	}
}

func TestLoginThrottleAndAudit(t *testing.T) {
	ctx := context.Background()
	s, st, clk := newTest(t, Options{})
	setupOwner(t, s)
	good := apiv1.Login{Schema: apiv1.SchemaLogin, Email: "OWNER@example.com", Password: "a long enough password"}
	bad := good
	bad.Password = "nope nope nope"
	attacker := ClientInfo{IP: "203.0.113.5", UserAgent: "curl"}
	for range accountMaxFailures {
		_, _, err := s.Login(ctx, bad, attacker)
		wantCode(t, err, apiv1.CodeUnauthenticated)
	}
	_, _, err := s.Login(ctx, good, attacker)
	wantCode(t, err, apiv1.CodeResourceExhausted)
	// The owner elsewhere is not locked out.
	if _, _, err := s.Login(ctx, good, ClientInfo{IP: "10.0.0.9"}); err != nil {
		t.Fatal(err)
	}
	// Unknown accounts look the same as bad passwords.
	_, _, err = s.Login(ctx, apiv1.Login{Schema: apiv1.SchemaLogin, Email: "ghost@example.com", Password: "whatever"}, ClientInfo{IP: "10.0.0.7"})
	if apiv1.CodeOf(err) != apiv1.CodeUnauthenticated || err.Error() != errBadLogin.Error() {
		t.Fatalf("unknown user: %v", err)
	}
	clk.Advance(failureWindow + time.Second)
	if _, _, err := s.Login(ctx, good, attacker); err != nil {
		t.Fatalf("lock did not lift: %v", err)
	}

	failed := events(t, st, "session.login_failed")
	if len(failed) != accountMaxFailures+1 {
		t.Fatalf("%d login_failed events", len(failed))
	}
	for _, ev := range failed {
		if strings.Contains(string(ev.Data), "nope") || strings.Contains(string(ev.Data), "whatever") {
			t.Fatalf("password in audit: %s", ev.Data)
		}
	}
}

func TestPasswordRehashOnLogin(t *testing.T) {
	ctx := context.Background()
	s, st, _ := newTest(t, Options{})
	setupOwner(t, s)
	s.opts.Hasher = Hasher{Iterations: 2000}
	if _, _, err := s.Login(ctx, apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@example.com", Password: "a long enough password"}, ClientInfo{}); err != nil {
		t.Fatal(err)
	}
	var h string
	st.View(ctx, func(r *store.ReadTx) error { return r.QueryRow(`SELECT password_hash FROM auth_credentials`).Scan(&h) })
	if !strings.HasPrefix(h, "pbkdf2-sha256$2000$") {
		t.Fatalf("hash not upgraded: %s", h)
	}
}

// addUser inserts a user with a password directly (team management is
// card 20).
func addUser(t *testing.T, s *Service, st *store.Store, email string, role apiv1.UserRole, status apiv1.UserStatus) {
	t.Helper()
	u := apiv1.User{Schema: apiv1.SchemaUser, ID: apiv1.NewID(apiv1.PrefixUser), Email: email, DisplayName: "U",
		Role: role, Status: status}
	h, _ := fast.Hash("a long enough password")
	err := st.Update(context.Background(), func(tx *store.Tx) error {
		u.CreatedAt = tx.Now()
		doc, _ := json.Marshal(u)
		if _, err := tx.Create(apiv1.ResourceUser, u.ID, doc, store.Change{Actor: systemActor}); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO auth_credentials (user_id, login, password_hash, updated_at) VALUES (?, ?, ?, 0)`, u.ID, email, h)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAuthorization(t *testing.T) {
	ctx := context.Background()
	s, st, _ := newTest(t, Options{})
	_, ownerCookie := setupOwner(t, s)
	addUser(t, s, st, "viewer@example.com", apiv1.UserViewer, apiv1.UserActive)
	addUser(t, s, st, "gone@example.com", apiv1.UserOperator, apiv1.UserDisabled)

	login := func(email string) (string, error) {
		_, c, err := s.Login(ctx, apiv1.Login{Schema: apiv1.SchemaLogin, Email: email, Password: "a long enough password"}, ClientInfo{IP: "10.0.0.1"})
		return c, err
	}
	viewerCookie, err := login("viewer@example.com")
	if err != nil {
		t.Fatal(err)
	}
	_, err = login("gone@example.com")
	wantCode(t, err, apiv1.CodeUnauthenticated)

	mux := http.NewServeMux()
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.Handle("GET /api/v1/team", s.Require(PermTeamManage, ok))
	mux.Handle("GET /api/v1/audit", s.Require(PermAuditRead, ok))
	h := s.Protect(mux)
	call := func(path, cookie string) int {
		req := httptest.NewRequest("GET", path, nil)
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: CookieName, Value: cookie})
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, c := range []struct {
		path, cookie string
		want         int
	}{
		{"/api/v1/team", "", 401},
		{"/api/v1/team", ownerCookie, 204},
		{"/api/v1/audit", ownerCookie, 204},
		{"/api/v1/team", viewerCookie, 403},
		{"/api/v1/audit", viewerCookie, 204},
	} {
		if got := call(c.path, c.cookie); got != c.want {
			t.Errorf("%s with cookie=%v: %d, want %d", c.path, c.cookie != "", got, c.want)
		}
	}
	denied := events(t, st, "access.denied")
	if len(denied) != 1 || !strings.Contains(string(denied[0].Data), `"team.manage"`) {
		t.Fatalf("access.denied events: %+v", denied)
	}

	// Disabling a user ends their live sessions at the next request.
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceUser, denied[0].Actor.ID)
		if err != nil {
			return err
		}
		var u apiv1.User
		json.Unmarshal(res.Data, &u)
		u.Status = apiv1.UserDisabled
		doc, _ := json.Marshal(u)
		_, err = tx.Update(apiv1.ResourceUser, u.ID, res.Revision, doc, store.Change{Actor: systemActor})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := call("/api/v1/audit", viewerCookie); got != 401 {
		t.Fatalf("disabled user's session: %d", got)
	}
	if Allowed(apiv1.User{Role: apiv1.UserOwner, Status: apiv1.UserDisabled}, PermAuditRead) {
		t.Fatal("disabled owner allowed")
	}
}

func TestCookieAttributes(t *testing.T) {
	s, _, _ := newTest(t, Options{SecureCookies: true})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/session", nil)
	s.setCookie(rec, req, "tok", time.Now().Add(time.Hour))
	c := rec.Result().Cookies()[0]
	if c.Name != SecureCookieName || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" {
		t.Fatalf("secure cookie: %+v", c)
	}
	// A plain-HTTP cookie is ignored when cookies must be Secure.
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "tok"})
	if s.sessionToken(req) != "" {
		t.Fatal("insecure cookie accepted")
	}
}
// TestTrialPublicURL (ST5 gap): while a public URL is tried its origin is
// accepted next to the current one and requests via it get its cookie
// mode; other requests keep theirs; confirming (SetPublicURL) or
// reverting ends the trial.
func TestTrialPublicURL(t *testing.T) {
	s, _, _ := newTest(t, Options{TrustedOrigins: []string{"http://ctl.example.com:7480"}})
	post := func(origin, host string) *http.Request {
		r := httptest.NewRequest("POST", "/api/v1/session", nil)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		return r
	}
	newO := "https://console.example.com"
	if s.sameOrigin(post(newO, "127.0.0.1:7480")) {
		t.Fatal("new origin accepted before the trial")
	}
	s.SetTrialPublicURL(newO + "/")
	if !s.sameOrigin(post(newO, "127.0.0.1:7480")) || !s.sameOrigin(post("http://ctl.example.com:7480", "127.0.0.1:7480")) {
		t.Fatal("trial and current origin must both pass")
	}
	if !s.secure(post(newO, "127.0.0.1:7480")) || s.secure(post("http://ctl.example.com:7480", "127.0.0.1:7480")) {
		t.Fatal("cookie mode: trial URL Secure, current plain")
	}
	get := httptest.NewRequest("GET", "/api/v1/settings/listen", nil)
	get.Host = "console.example.com"
	if !s.secure(get) {
		t.Fatal("GET via the trial host must use its cookie mode")
	}
	// Proxy rewrote Host: the Secure cookie set via the trial URL still counts.
	get = httptest.NewRequest("GET", "/api/v1/settings/listen", nil)
	get.AddCookie(&http.Cookie{Name: SecureCookieName, Value: "tok"})
	if s.sessionToken(get) != "tok" {
		t.Fatal("secure cookie via rewritten host ignored during the trial")
	}
	s.SetTrialPublicURL("") // revert
	if s.sameOrigin(post(newO, "127.0.0.1:7480")) || s.sessionToken(get) != "" {
		t.Fatal("trial origin still accepted after revert")
	}
	s.SetTrialPublicURL(newO)
	s.SetPublicURL(newO) // confirm
	if s.sameOrigin(post("http://ctl.example.com:7480", "127.0.0.1:7480")) || !s.sameOrigin(post(newO, "x")) || s.trial.Load() != nil {
		t.Fatal("after confirm only the new origin is trusted")
	}
}
// TestOriginOfDefaultPort: an explicit default port matches the Origin a
// browser sends (ST5 review: https://h:443 could never be kept).
func TestOriginOfDefaultPort(t *testing.T) {
	for in, want := range map[string]string{
		"https://Console.Example.com:443/": "https://console.example.com",
		"http://h:80":                      "http://h",
		"http://h:443":                     "http://h:443",
		"https://[::1]:443":                "https://[::1]",
		"https://h:8443":                   "https://h:8443",
		"h:80":                             "",
	} {
		if got := OriginOf(in); got != want {
			t.Errorf("OriginOf(%q) = %q, want %q", in, got, want)
		}
	}
	s, _, _ := newTest(t, Options{})
	s.SetTrialPublicURL("https://console.example.com:443")
	r := httptest.NewRequest("POST", "/api/v1/session", nil)
	r.Header.Set("Origin", "https://console.example.com")
	if !s.sameOrigin(r) || !s.secure(r) {
		t.Fatal("browser Origin without :443 must match the trial URL")
	}
	g := httptest.NewRequest("GET", "/", nil)
	g.Host = "console.example.com"
	if !s.secure(g) {
		t.Fatal("Host without :443 must match the trial URL")
	}
}


func TestSameOrigin(t *testing.T) {
	s, _, _ := newTest(t, Options{TrustedOrigins: []string{"https://eridian.example.com"}})
	for _, c := range []struct {
		origin, site string
		want         bool
	}{
		{"", "", true},
		{"http://ctl.local:7400", "same-origin", true},
		{"https://eridian.example.com", "", true},
		{"https://evil.example", "", false},
		{"null", "", false},
		{"", "cross-site", false},
		{"", "same-site", false},
	} {
		req := httptest.NewRequest("POST", "http://ctl.local:7400/api/v1/session", nil)
		if c.origin != "" {
			req.Header.Set("Origin", c.origin)
		}
		if c.site != "" {
			req.Header.Set("Sec-Fetch-Site", c.site)
		}
		if got := s.sameOrigin(req); got != c.want {
			t.Errorf("origin %q site %q: %v", c.origin, c.site, got)
		}
	}
}

func TestStoreNotReady(t *testing.T) {
	s := New(pending{}, Options{Hasher: fast})
	_, err := s.Bootstrapped(context.Background())
	wantCode(t, err, apiv1.CodeUnavailable)
	_, err = s.Authenticate(context.Background(), "tok")
	wantCode(t, err, apiv1.CodeUnavailable)
}

type pending struct{}

func (pending) Ready() <-chan struct{} { return make(chan struct{}) }
func (pending) Store() *store.Store    { return nil }

// TestRunIssuesTokenAndStops checks the lifecycle service end to end.
func TestRunIssuesTokenAndStops(t *testing.T) {
	file := filepath.Join(t.TempDir(), TokenFileName)
	s, _, _ := newTest(t, Options{TokenFile: file, Tick: 10 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(file); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("token file never written")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond) // a few ticks
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

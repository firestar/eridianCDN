package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// TokenFileName is the bootstrap token file inside <data_dir>/controller.
const TokenFileName = "bootstrap-token"

// Defaults for Options.
const (
	DefaultSessionIdle  = 12 * time.Hour
	DefaultSessionMax   = 7 * 24 * time.Hour
	DefaultBootstrapTTL = 24 * time.Hour
	// lastSeenEvery bounds how often an active session's idle timer is
	// written back, so reads don't turn into a write per request.
	lastSeenEvery = time.Minute
	// sessionRetention keeps expired or revoked session rows for audit
	// lookups before pruning.
	sessionRetention = 30 * 24 * time.Hour
)

// Sign-in throttling: per client address and per (address, email) pair, so
// a remote guesser cannot lock the owner out from elsewhere.
const (
	ipMaxFailures      = 20
	accountMaxFailures = 5
	failureWindow      = 15 * time.Minute
)

// StoreSource yields the controller store once it is open (store.Service).
type StoreSource interface {
	Ready() <-chan struct{}
	Store() *store.Store
}

// Options configure a Service. The zero value is valid for tests.
type Options struct {
	Logger *slog.Logger
	Now    func() time.Time
	Hasher Hasher
	// TokenFile receives the bootstrap token (0600). Empty: not written,
	// callers use the value EnsureBootstrapToken returns (tests).
	TokenFile string
	// SetupURL is logged next to the token file path so the operator knows
	// where to go. It never contains the token.
	SetupURL     string
	SessionIdle  time.Duration
	SessionMax   time.Duration
	BootstrapTTL time.Duration
	// SecureCookies marks session cookies Secure (with the __Host- prefix)
	// even on a plain-HTTP listener, for a TLS-terminating proxy in front
	// (public_url is https). Requests that arrive over TLS always get them.
	SecureCookies bool
	// TrustedOrigins are accepted in the Origin header of state-changing
	// requests besides the request's own origin (e.g. public_url's).
	TrustedOrigins []string
	// Tick is how often Run re-checks token expiry and prunes sessions
	// (default 1m).
	Tick time.Duration
}

// Service implements first-boot owner bootstrap, password sign-in,
// sessions, CSRF protection and authorization for the controller API.
type Service struct {
	src     StoreSource
	opts    Options
	log     *slog.Logger
	now     func() time.Time
	hashSem chan struct{}
	ipLim   *limiter
	acctLim *limiter
	dummy   string // hash verified for unknown emails, to equalize timing
	// live is the public URL changed at run time (card ST5).
	live atomic.Pointer[liveOrigin]
	// trial is a public URL being tried (not yet confirmed): accepted next
	// to the current origin so the operator can sign in on it and keep it.
	trial atomic.Pointer[liveOrigin]
	// consoleOrigins returns the extra console origins (setting
	// console.origins, card PD4), e.g. a LAN http address next to an
	// https public URL.
	consoleOrigins atomic.Pointer[func() []string]
}

// New returns a Service over src.
func New(src StoreSource, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.SessionIdle <= 0 {
		opts.SessionIdle = DefaultSessionIdle
	}
	if opts.SessionMax <= 0 {
		opts.SessionMax = DefaultSessionMax
	}
	if opts.SessionIdle > opts.SessionMax {
		opts.SessionIdle = opts.SessionMax
	}
	if opts.BootstrapTTL <= 0 {
		opts.BootstrapTTL = DefaultBootstrapTTL
	}
	if opts.Tick <= 0 {
		opts.Tick = time.Minute
	}
	s := &Service{
		src:     src,
		opts:    opts,
		log:     opts.Logger,
		now:     func() time.Time { return opts.Now().UTC() },
		hashSem: make(chan struct{}, max(2, runtime.NumCPU())),
	}
	s.ipLim = newLimiter(s.now, ipMaxFailures, failureWindow)
	s.acctLim = newLimiter(s.now, accountMaxFailures, failureWindow)
	dummy, err := opts.Hasher.Hash("eridian-timing-equalizer")
	if err != nil {
		panic(err) // only fails if the system random source fails
	}
	s.dummy = dummy
	return s
}

// Static adapts an already open store to StoreSource.
func Static(st *store.Store) StoreSource { return staticSource{st} }

type staticSource struct{ st *store.Store }

func (s staticSource) Ready() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}
func (s staticSource) Store() *store.Store { return s.st }

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.auth" }

// Run waits for the store, makes sure an unbootstrapped controller has a
// live bootstrap token, then keeps re-issuing expired tokens and pruning old
// sessions until ctx ends.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	if _, err := s.EnsureBootstrapToken(ctx); err != nil {
		return err
	}
	t := time.NewTicker(s.opts.Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if _, err := s.EnsureBootstrapToken(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("bootstrap token check failed", "err", err)
			}
			if err := s.pruneSessions(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("session pruning failed", "err", err)
			}
		}
	}
}

// Store returns the open store or an unavailable error while it starts.
func (s *Service) Store() (*store.Store, error) {
	if st := s.src.Store(); st != nil {
		return st, nil
	}
	return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
}

// ClientInfo identifies the remote side of a request for audit records.
type ClientInfo struct {
	IP        string
	UserAgent string
}

func (c ClientInfo) data(extra map[string]any) map[string]any {
	m := map[string]any{"client_ip": c.IP}
	if c.UserAgent != "" {
		m["user_agent"] = truncate(c.UserAgent, 256)
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

var (
	systemActor    = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "auth"}
	anonymousActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "auth.anonymous"}
	setupSubject   = apiv1.Subject{Kind: apiv1.ResourceSetup, ID: "owner"}
)

func userActor(id string) apiv1.Actor { return apiv1.Actor{Kind: apiv1.ActorUser, ID: id} }

// event builds a controller audit event; Append fills ID, time and schema.
func event(typ string, actor apiv1.Actor, subject apiv1.Subject, data map[string]any) apiv1.Event {
	ev := apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor, Subject: subject}
	if data != nil {
		ev.Data, _ = json.Marshal(data)
	}
	return ev
}

// audit records an event in its own transaction. Failures are logged: a
// rejected request must stay rejected even if its audit write fails.
func (s *Service) audit(ctx context.Context, ev apiv1.Event) {
	st, err := s.Store()
	if err == nil {
		_, err = st.Append(context.WithoutCancel(ctx), ev)
	}
	if err != nil {
		s.log.Error("audit write failed", "type", ev.Type, "err", err)
	}
}

// ---- bootstrap ----

type bootstrapRow struct {
	exists    bool
	hash      string
	expiresAt time.Time
	usedAt    time.Time
}

func readBootstrap(r *store.ReadTx) (bootstrapRow, bool, error) {
	var (
		b             bootstrapRow
		exp, used     int64
		credentialled bool
	)
	err := r.QueryRow(`SELECT token_hash, expires_at, used_at FROM auth_bootstrap WHERE id = 1`).Scan(&b.hash, &exp, &used)
	switch {
	case err == nil:
		b.exists, b.expiresAt, b.usedAt = true, store.FromNanos(exp), store.FromNanos(used)
	case errors.Is(err, sql.ErrNoRows):
	default:
		return b, false, store.DBError(r.Context(), err, "read bootstrap state")
	}
	// Any credential means an owner exists, whatever the bootstrap row says.
	if err := r.QueryRow(`SELECT EXISTS (SELECT 1 FROM auth_credentials)`).Scan(&credentialled); err != nil {
		return b, false, store.DBError(r.Context(), err, "read bootstrap state")
	}
	return b, credentialled || !b.usedAt.IsZero(), nil
}

// Bootstrapped reports whether the owner account exists.
func (s *Service) Bootstrapped(ctx context.Context) (done bool, err error) {
	st, err := s.Store()
	if err != nil {
		return false, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		_, done, err = readBootstrap(r)
		return err
	})
	return done, err
}

// EnsureBootstrapToken makes sure a controller without an owner has an
// unexpired bootstrap token, writing a new one to Options.TokenFile when
// needed, and returns the new token ("" when none was issued). Once the
// owner exists it removes the token file and does nothing else.
func (s *Service) EnsureBootstrapToken(ctx context.Context) (string, error) {
	st, err := s.Store()
	if err != nil {
		return "", err
	}
	var (
		b    bootstrapRow
		done bool
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		b, done, err = readBootstrap(r)
		return err
	}); err != nil {
		return "", err
	}
	if done {
		s.removeTokenFile()
		return "", nil
	}
	now := s.now()
	if b.exists && b.hash != "" && now.Before(b.expiresAt) && s.opts.TokenFile != "" {
		// Keep the current token across restarts while its file still
		// holds it.
		if cur, err := os.ReadFile(s.opts.TokenFile); err == nil && sameHash(tokenHash(strings.TrimSpace(string(cur))), b.hash) {
			return "", nil
		}
	}

	tok, err := newToken()
	if err != nil {
		return "", err
	}
	exp := now.Add(s.opts.BootstrapTTL)
	issued := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		_, done, err := readBootstrap(&tx.ReadTx)
		if err != nil || done {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO auth_bootstrap (id, token_hash, issued_at, expires_at) VALUES (1, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET token_hash = excluded.token_hash, issued_at = excluded.issued_at,
			expires_at = excluded.expires_at, used_at = 0, owner_id = ''`,
			tokenHash(tok), store.Nanos(now), store.Nanos(exp)); err != nil {
			return err
		}
		issued = true
		_, err = tx.Append(event("setup.token_issued", systemActor, setupSubject, map[string]any{"expires_at": exp}))
		return err
	})
	if err != nil || !issued {
		if err == nil { // owner appeared meanwhile
			s.removeTokenFile()
		}
		return "", err
	}
	// Written only after the hash is committed, so whoever reads the file
	// holds a token the API already accepts. A failed write leaves a hash
	// nobody can match; the next check rotates it.
	if err := s.writeTokenFile(tok); err != nil {
		return "", err
	}
	if s.opts.TokenFile != "" {
		s.log.Warn("owner setup pending: read the single-use bootstrap token from the token file and open the setup page",
			"token_file", s.opts.TokenFile, "setup_url", s.opts.SetupURL, "expires_at", exp.Format(time.RFC3339))
	}
	return tok, nil
}

// writeTokenFile atomically replaces the token file, owner-only.
func (s *Service) writeTokenFile(tok string) error {
	if s.opts.TokenFile == "" {
		return nil
	}
	dir := filepath.Dir(s.opts.TokenFile)
	f, err := os.CreateTemp(dir, ".bootstrap-token-*")
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write bootstrap token file")
	}
	name := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(name)
		}
	}()
	if err := f.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write bootstrap token file")
	}
	if _, err := f.WriteString(tok + "\n"); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write bootstrap token file")
	}
	if err := f.Sync(); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write bootstrap token file")
	}
	if err := f.Close(); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write bootstrap token file")
	}
	if err := os.Rename(name, s.opts.TokenFile); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write bootstrap token file")
	}
	ok = true
	return nil
}

func (s *Service) removeTokenFile() {
	if s.opts.TokenFile == "" {
		return
	}
	if err := os.Remove(s.opts.TokenFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.log.Warn("could not remove used bootstrap token file", "path", s.opts.TokenFile, "err", err)
	}
}

var (
	errSetupDone    = apiv1.NewError(apiv1.CodeConflict, "owner setup is already complete; sign in instead")
	errBadBootstrap = apiv1.NewError(apiv1.CodePermissionDenied, "bootstrap token is invalid or expired; use the current token from the controller's bootstrap-token file")
	errNoBootstrap  = apiv1.NewError(apiv1.CodeFailedPrecondition, "no bootstrap token has been issued yet; wait for the controller to finish starting")
)

// checkBootstrap validates token against the stored row.
func checkBootstrap(b bootstrapRow, done bool, token string, now time.Time) (reason string, err error) {
	switch {
	case done:
		return "already_completed", errSetupDone
	case !b.exists || b.hash == "":
		return "not_issued", errNoBootstrap
	case !sameHash(tokenHash(token), b.hash):
		return "invalid_token", errBadBootstrap
	case !now.Before(b.expiresAt):
		return "expired_token", errBadBootstrap
	}
	return "", nil
}

// Setup creates the owner with the single-use bootstrap token and signs
// them in. The token is consumed in the same transaction that creates the
// owner, so concurrent or repeated calls create at most one owner; every
// other call fails with conflict or permission_denied and is audited.
func (s *Service) Setup(ctx context.Context, req apiv1.OwnerSetup, c ClientInfo) (apiv1.Session, string, error) {
	if err := req.Validate(); err != nil {
		return apiv1.Session{}, "", err
	}
	if err := s.throttle(c.IP, ""); err != nil {
		return apiv1.Session{}, "", err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.Session{}, "", err
	}
	reject := func(reason string, err error) (apiv1.Session, string, error) {
		if reason == "invalid_token" || reason == "expired_token" {
			s.ipLim.fail("ip:" + c.IP)
		}
		s.audit(ctx, event("setup.rejected", anonymousActor, setupSubject, c.data(map[string]any{"reason": reason})))
		return apiv1.Session{}, "", err
	}

	// Cheap check first so a wrong token never costs a password hash.
	var (
		b    bootstrapRow
		done bool
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		b, done, err = readBootstrap(r)
		return err
	}); err != nil {
		return apiv1.Session{}, "", err
	}
	if reason, err := checkBootstrap(b, done, req.BootstrapToken, s.now()); err != nil {
		return reject(reason, err)
	}

	email, _ := apiv1.NormalizeEmail(req.Email)
	hash, err := s.hash(ctx, req.Password)
	if err != nil {
		return apiv1.Session{}, "", err
	}
	user := apiv1.User{
		Schema: apiv1.SchemaUser, ID: apiv1.NewID(apiv1.PrefixUser), Email: email,
		DisplayName: strings.TrimSpace(req.DisplayName), Role: apiv1.UserOwner, Status: apiv1.UserActive,
	}
	var (
		sess    apiv1.Session
		token   string
		failure string
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		b, done, err := readBootstrap(&tx.ReadTx)
		if err != nil {
			return err
		}
		if failure, err = checkBootstrap(b, done, req.BootstrapToken, tx.Now()); err != nil {
			return err
		}
		user.CreatedAt = tx.Now()
		doc, err := json.Marshal(user)
		if err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "encode user")
		}
		if _, err := tx.Create(apiv1.ResourceUser, user.ID, doc, store.Change{
			Actor: userActor(user.ID), Summary: "owner account created by first-boot setup",
			EventData: mustJSON(map[string]any{"role": user.Role}),
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO auth_credentials (user_id, login, password_hash, updated_at) VALUES (?, ?, ?, ?)`,
			user.ID, email, hash, store.Nanos(tx.Now())); err != nil {
			return err
		}
		n, err := tx.Exec(`UPDATE auth_bootstrap SET used_at = ?, owner_id = ?, token_hash = '' WHERE id = 1 AND used_at = 0`,
			store.Nanos(tx.Now()), user.ID)
		if err != nil {
			return err
		}
		if n != 1 {
			failure = "already_completed"
			return errSetupDone
		}
		if _, err := tx.Append(event("setup.completed", userActor(user.ID), setupSubject, c.data(map[string]any{"owner_id": user.ID}))); err != nil {
			return err
		}
		sess, token, err = s.createSession(tx, user, c, "setup")
		return err
	})
	if err != nil {
		if failure != "" {
			return reject(failure, err)
		}
		return apiv1.Session{}, "", err
	}
	s.removeTokenFile()
	s.log.Info("owner account created; first-boot setup closed", "user_id", user.ID)
	return sess, token, nil
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// hash runs the password KDF under a concurrency bound.
func (s *Service) hash(ctx context.Context, password string) (string, error) {
	if err := s.acquire(ctx); err != nil {
		return "", err
	}
	defer s.release()
	return s.opts.Hasher.Hash(password)
}

func (s *Service) acquire(ctx context.Context) error {
	select {
	case s.hashSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) release() { <-s.hashSem }

// throttle rejects a client (and, when login is set, a client/email pair)
// with too many recent failures.
func (s *Service) throttle(ip, login string) error {
	wait := s.ipLim.blocked("ip:" + ip)
	if login != "" {
		wait = max(wait, s.acctLim.blocked("acct:"+ip+"|"+login))
	}
	if wait <= 0 {
		return nil
	}
	secs := int(wait/time.Second) + 1
	return apiv1.NewError(apiv1.CodeResourceExhausted, "too many failed attempts; try again later").
		WithDetail("retry_after_seconds", strconv.Itoa(secs))
}

// ---- sessions ----

var errBadLogin = apiv1.NewError(apiv1.CodeUnauthenticated, "email or password is incorrect")

// Login checks an email and password and opens a new session. Unknown
// emails, wrong passwords and disabled accounts get the same error after
// the same amount of work; each failure is audited and throttled.
func (s *Service) Login(ctx context.Context, req apiv1.Login, c ClientInfo) (apiv1.Session, string, error) {
	if err := req.Validate(); err != nil {
		return apiv1.Session{}, "", err
	}
	login := strings.ToLower(strings.TrimSpace(req.Email))
	if err := s.throttle(c.IP, login); err != nil {
		return apiv1.Session{}, "", err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.Session{}, "", err
	}
	var (
		userID, stored string
		user           apiv1.User
		found          bool
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		err := r.QueryRow(`SELECT user_id, password_hash FROM auth_credentials WHERE login = ?`, login).Scan(&userID, &stored)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return store.DBError(ctx, err, "read credentials")
		}
		res, err := r.Get(apiv1.ResourceUser, userID)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(res.Data, &user); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode user")
		}
		found = true
		return nil
	})
	if err != nil {
		return apiv1.Session{}, "", err
	}
	if !found {
		stored = s.dummy
	}
	if err := s.acquire(ctx); err != nil {
		return apiv1.Session{}, "", err
	}
	ok, rehash, verr := s.opts.Hasher.Verify(stored, req.Password)
	s.release()
	if verr != nil {
		s.log.Error("password verification failed", "user_id", userID, "err", verr)
	}
	reason := ""
	switch {
	case !found:
		reason = "unknown_user"
	case !ok || verr != nil:
		reason = "bad_password"
	case user.Status != apiv1.UserActive:
		reason = "disabled"
	}
	if reason != "" {
		s.ipLim.fail("ip:" + c.IP)
		s.acctLim.fail("acct:" + c.IP + "|" + login)
		subject := apiv1.Subject{Kind: apiv1.ResourceUser, ID: "unknown"}
		if found {
			subject.ID = user.ID
		}
		s.audit(ctx, event("session.login_failed", anonymousActor, subject,
			c.data(map[string]any{"email": truncate(login, 254), "reason": reason})))
		return apiv1.Session{}, "", errBadLogin
	}
	var newHash string
	if rehash {
		if newHash, err = s.hash(ctx, req.Password); err != nil {
			return apiv1.Session{}, "", err
		}
	}
	var (
		sess    apiv1.Session
		token   string
		badCode bool
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		method := "password"
		on, err := mfaEnabled(&tx.ReadTx, user.ID)
		if err != nil {
			return err
		}
		if on {
			if strings.TrimSpace(req.MFACode) == "" {
				return errMFARequired
			}
			factor, err := useSecondFactor(tx, user.ID, req.MFACode)
			if err != nil {
				if badCode = apiv1.CodeOf(err) == apiv1.CodeUnauthenticated; badCode {
					return apiv1.NewError(apiv1.CodeUnauthenticated, errBadMFACode.Message).WithField("mfa_code")
				}
				return err
			}
			method = "password+" + factor
		}
		if newHash != "" {
			if _, err := tx.Exec(`UPDATE auth_credentials SET password_hash = ?, updated_at = ? WHERE user_id = ? AND password_hash = ?`,
				newHash, store.Nanos(tx.Now()), user.ID, stored); err != nil {
				return err
			}
		}
		sess, token, err = s.createSession(tx, user, c, method)
		return err
	})
	if badCode {
		s.ipLim.fail("ip:" + c.IP)
		s.acctLim.fail("acct:" + c.IP + "|" + login)
		s.audit(ctx, event("session.login_failed", anonymousActor, apiv1.Subject{Kind: apiv1.ResourceUser, ID: user.ID},
			c.data(map[string]any{"email": truncate(login, 254), "reason": "bad_mfa_code"})))
	}
	if err == nil {
		// Reset only after the second factor too, so a known password does
		// not lift the throttle on guessing codes.
		s.acctLim.reset("acct:" + c.IP + "|" + login)
	}
	return sess, token, err
}

// errMFARequired answers a correct password for an MFA user that came
// without a code; the console then asks for one.
var errMFARequired = apiv1.NewError(apiv1.CodeUnauthenticated, "enter the code from your authenticator app or a recovery code").
	WithField("mfa_code").WithDetail("mfa_required", "true")

// createSession inserts a session for u and audits it.
func (s *Service) createSession(tx *store.Tx, u apiv1.User, c ClientInfo, method string) (apiv1.Session, string, error) {
	token, err := newToken()
	if err != nil {
		return apiv1.Session{}, "", err
	}
	id := apiv1.NewID(apiv1.PrefixSession)
	now := tx.Now()
	exp := now.Add(s.opts.SessionMax)
	if _, err := tx.Exec(`INSERT INTO auth_sessions (id, token_hash, user_id, created_at, last_seen_at, expires_at, client_ip, user_agent)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, tokenHash(token), u.ID, store.Nanos(now), store.Nanos(now), store.Nanos(exp),
		truncate(c.IP, 64), truncate(c.UserAgent, 256)); err != nil {
		return apiv1.Session{}, "", err
	}
	if _, err := tx.Append(event("session.created", userActor(u.ID), apiv1.Subject{Kind: apiv1.ResourceSession, ID: id},
		c.data(map[string]any{"user_id": u.ID, "method": method, "expires_at": exp}))); err != nil {
		return apiv1.Session{}, "", err
	}
	return s.sessionDoc(id, u, token, now, now, exp), token, nil
}

func (s *Service) sessionDoc(id string, u apiv1.User, token string, created, lastSeen, exp time.Time) apiv1.Session {
	idle := lastSeen.Add(s.opts.SessionIdle)
	if idle.After(exp) {
		idle = exp
	}
	return apiv1.Session{
		Schema: apiv1.SchemaSession, ID: id, User: u, CSRFToken: csrfToken(token),
		CreatedAt: created, ExpiresAt: exp, IdleExpiresAt: idle, Permissions: PermissionNames(u),
	}
}

// Principal is an authenticated caller: a browser session or, when cred is
// set, an API credential acting for its owner.
type Principal struct {
	User    apiv1.User
	Session apiv1.Session
	token   string
	cred    *credential
	// gated is set once Require admitted a credential principal; only then
	// does PrincipalFrom hand it to handlers, so a route registered without
	// a permission gate is unreachable with a credential.
	gated atomic.Bool
}

// Actor is the principal as an audit actor. API credential requests act
// as their owner.
func (p *Principal) Actor() apiv1.Actor {
	if p == nil {
		return anonymousActor
	}
	return userActor(p.User.ID)
}

// CredentialID returns the API credential behind the request ("" for a
// browser session).
func (p *Principal) CredentialID() string {
	if p == nil || p.cred == nil {
		return ""
	}
	return p.cred.id
}

// allowed is Allowed for the principal: an API credential also needs the
// permission among its grants.
func (p *Principal) allowed(perm Permission) bool {
	return Allowed(p.User, perm) && (p.cred == nil || p.cred.grants[perm])
}

// Can reports whether the principal may perform perm now: the owner's
// role, status and scope and, for an API credential or MCP grant, its
// grants. Use it instead of Allowed(p.User, ...) in handlers so a
// credential never exceeds what it was granted.
func (p *Principal) Can(perm Permission) bool { return p != nil && p.allowed(perm) }

// Bearer reports whether the principal is an API credential or remote MCP
// grant rather than a browser session.
func (p *Principal) Bearer() bool { return p != nil && p.cred != nil }

var errNoSession = apiv1.NewError(apiv1.CodeUnauthenticated, "sign in required")

// Authenticate resolves a session cookie value. Unknown, revoked, idle or
// expired sessions and disabled users are all unauthenticated.
func (s *Service) Authenticate(ctx context.Context, token string) (*Principal, error) {
	if token == "" || len(token) > 128 {
		return nil, errNoSession
	}
	st, err := s.Store()
	if err != nil {
		return nil, err
	}
	var (
		id, userID                string
		created, seen, exp, revok int64
		user                      apiv1.User
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		err := r.QueryRow(`SELECT id, user_id, created_at, last_seen_at, expires_at, revoked_at FROM auth_sessions WHERE token_hash = ?`,
			tokenHash(token)).Scan(&id, &userID, &created, &seen, &exp, &revok)
		if errors.Is(err, sql.ErrNoRows) {
			return errNoSession
		}
		if err != nil {
			return store.DBError(ctx, err, "read session")
		}
		res, err := r.Get(apiv1.ResourceUser, userID)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return errNoSession
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(res.Data, &user); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode user")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	now := s.now()
	lastSeen, expires := store.FromNanos(seen), store.FromNanos(exp)
	if revok != 0 || !now.Before(expires) || !now.Before(lastSeen.Add(s.opts.SessionIdle)) || user.Status != apiv1.UserActive {
		return nil, errNoSession
	}
	if now.Sub(lastSeen) >= lastSeenEvery {
		err := st.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(`UPDATE auth_sessions SET last_seen_at = ? WHERE id = ? AND revoked_at = 0 AND last_seen_at < ?`,
				store.Nanos(now), id, store.Nanos(now))
			return err
		})
		if err != nil {
			s.log.Warn("could not extend session", "session_id", id, "err", err)
		} else {
			lastSeen = now
		}
	}
	return &Principal{User: user, Session: s.sessionDoc(id, user, token, store.FromNanos(created), lastSeen, expires), token: token}, nil
}

// Logout revokes the principal's session. Revoking twice is harmless.
func (s *Service) Logout(ctx context.Context, p *Principal, c ClientInfo) error {
	st, err := s.Store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		n, err := tx.Exec(`UPDATE auth_sessions SET revoked_at = ?, revoke_reason = 'logout' WHERE id = ? AND revoked_at = 0`,
			store.Nanos(tx.Now()), p.Session.ID)
		if err != nil || n == 0 {
			return err
		}
		_, err = tx.Append(event("session.revoked", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceSession, ID: p.Session.ID},
			c.data(map[string]any{"user_id": p.User.ID, "reason": "logout"})))
		return err
	})
}

// pruneSessions deletes session and API credential rows that ended long
// ago.
func (s *Service) pruneSessions(ctx context.Context) error {
	st, err := s.Store()
	if err != nil {
		return err
	}
	cutoff := store.Nanos(s.now().Add(-sessionRetention))
	credCutoff := store.Nanos(s.now().Add(-credentialRetention))
	return st.Update(ctx, func(tx *store.Tx) error {
		if _, err := tx.Exec(`DELETE FROM auth_sessions WHERE expires_at < ? OR (revoked_at != 0 AND revoked_at < ?)`, cutoff, cutoff); err != nil {
			return err
		}
		return pruneCredentials(tx, credCutoff)
	})
}

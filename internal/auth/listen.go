package auth

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// liveOrigin is the public URL in effect once it changed at run time
// (card ST5); unset: Options.SecureCookies and Options.TrustedOrigins.
type liveOrigin struct {
	secure  bool
	origins []string
	host    string // host[:port] of origins[0] (trial matching)
}

func newLiveOrigin(publicURL string) *liveOrigin {
	o := &liveOrigin{secure: strings.HasPrefix(publicURL, "https://")}
	if origin := OriginOf(publicURL); origin != "" {
		o.origins = []string{origin}
		if u, err := url.Parse(origin); err == nil {
			o.host = u.Host
		}
	}
	return o
}

// SetPublicURL switches the trusted origin and Secure-cookie mode to
// publicURL (controller.public_url changed from the console, card ST5).
// An https URL makes session cookies Secure; switching between http and
// https changes the cookie name, so existing sessions end. It ends any
// trial (SetTrialPublicURL).
func (s *Service) SetPublicURL(publicURL string) {
	s.live.Store(newLiveOrigin(publicURL))
	s.trial.Store(nil)
}

// SetTrialPublicURL accepts publicURL next to the current origin while a
// public_url change is being tried, so the operator can open the console
// on it, sign in and keep the change from there (proving the browser
// reaches it and keeps its session cookie). Requests coming via the trial
// URL get its Secure-cookie mode; every other request keeps the current
// one. "" ends the trial (revert).
func (s *Service) SetTrialPublicURL(publicURL string) {
	if OriginOf(publicURL) == "" {
		s.trial.Store(nil)
		return
	}
	s.trial.Store(newLiveOrigin(publicURL))
}

// viaTrial reports whether r came via the trial public URL: its Origin
// header (browsers send it on state changes) or, without one, its Host.
func (s *Service) viaTrial(r *http.Request) (*liveOrigin, bool) {
	t := s.trial.Load()
	if t == nil || len(t.origins) == 0 {
		return nil, false
	}
	if o := r.Header.Get("Origin"); o != "" {
		return t, strings.EqualFold(strings.TrimSuffix(o, "/"), t.origins[0])
	}
	return t, strings.EqualFold(r.Host, t.host)
}

func (s *Service) secureCookies() bool {
	if o := s.live.Load(); o != nil {
		return o.secure
	}
	return s.opts.SecureCookies
}

// SetConsoleOrigins installs the live list of extra console origins
// (setting console.origins, card PD4): addresses the console is opened at
// besides the public URL, http (LAN) or https. They are trusted for
// state-changing requests and pick the cookie mode of requests made at
// them.
func (s *Service) SetConsoleOrigins(fn func() []string) {
	if fn == nil {
		s.consoleOrigins.Store(nil)
		return
	}
	s.consoleOrigins.Store(&fn)
}

func (s *Service) extraOrigins() []string {
	p := s.consoleOrigins.Load()
	if p == nil {
		return nil
	}
	var out []string
	for _, o := range (*p)() {
		if n := OriginOf(o); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// requestOrigin is the console origin the browser made r from: the Origin
// header (browsers send it on state changes) or the console's own
// apiv1.ConsoleOriginHeader (sent on every API call; browsers never attach
// custom headers cross-site without a preflight, which is refused). It is
// only returned when it is r's own origin (scheme of the claim, r.Host) or
// a trusted origin, so a foreign claim cannot choose the cookie mode.
func (s *Service) requestOrigin(r *http.Request) string {
	o := r.Header.Get("Origin")
	if o == "" {
		o = r.Header.Get(apiv1.ConsoleOriginHeader)
	}
	o = OriginOf(strings.TrimSuffix(o, "/"))
	if o == "" {
		return ""
	}
	for _, self := range []string{OriginOf("http://" + r.Host), OriginOf("https://" + r.Host)} {
		if o == self {
			return o
		}
	}
	for _, t := range s.trustedOrigins() {
		if strings.EqualFold(o, OriginOf(t)) {
			return o
		}
	}
	return ""
}

// secureFor is the Secure-cookie mode for r (card PD4: per request). A
// trial URL keeps its mode. Otherwise the console origin the browser is
// on decides: https gets Secure __Host- cookies, http (e.g. the LAN
// address while public_url is https) plain ones, so sign-in works on
// both. Without a claim, a request whose Host is that of a known console
// origin takes its scheme; anything else the configured default.
func (s *Service) secureFor(r *http.Request) bool {
	if t, ok := s.viaTrial(r); ok {
		return t.secure
	}
	if o := s.requestOrigin(r); o != "" {
		return strings.HasPrefix(o, "https://")
	}
	for _, o := range s.trustedOrigins() {
		if u, err := url.Parse(OriginOf(o)); err == nil && strings.EqualFold(u.Host, r.Host) {
			return u.Scheme == "https"
		}
	}
	return s.secureCookies()
}

// httpsOrigin reports whether an https console address is in use or
// tried (Secure cookies are set somewhere).
func (s *Service) httpsOrigin() bool {
	if s.secureCookies() {
		return true
	}
	for _, o := range s.trustedOrigins() {
		if strings.HasPrefix(strings.ToLower(o), "https://") {
			return true
		}
	}
	return false
}

func (s *Service) trustedOrigins() []string {
	var out []string
	if o := s.live.Load(); o != nil {
		out = o.origins
	} else {
		out = s.opts.TrustedOrigins
	}
	if extra := s.extraOrigins(); len(extra) > 0 {
		out = append(append([]string(nil), out...), extra...)
	}
	if t := s.trial.Load(); t != nil && len(t.origins) > 0 {
		out = append(append([]string(nil), out...), t.origins...)
	}
	return out
}

// RevokeAllSessions signs every console user out (card ST5: the console
// origin or node listener changed). API credentials are not affected.
func (s *Service) RevokeAllSessions(ctx context.Context, actor apiv1.Actor, reason string) (int, error) {
	st, err := s.Store()
	if err != nil {
		return 0, err
	}
	var n int64
	err = st.Update(ctx, func(tx *store.Tx) error {
		var err error
		n, err = tx.Exec(`UPDATE auth_sessions SET revoked_at = ?, revoke_reason = ? WHERE revoked_at = 0`, store.Nanos(tx.Now()), reason)
		if err != nil || n == 0 {
			return err
		}
		_, err = tx.Append(event("session.revoked_all", actor, apiv1.Subject{Kind: apiv1.ResourceCluster, ID: "cluster"},
			ClientInfo{}.data(map[string]any{"reason": reason, "sessions": n})))
		return err
	})
	return int(n), err
}

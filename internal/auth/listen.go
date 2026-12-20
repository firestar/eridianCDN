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

// secureFor is the Secure-cookie mode for r (trial URL or current).
func (s *Service) secureFor(r *http.Request) bool {
	if t, ok := s.viaTrial(r); ok {
		return t.secure
	}
	return s.secureCookies()
}

func (s *Service) trustedOrigins() []string {
	var out []string
	if o := s.live.Load(); o != nil {
		out = o.origins
	} else {
		out = s.opts.TrustedOrigins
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

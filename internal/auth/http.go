package auth

import (
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
)

// Cookie names. The __Host- prefix makes browsers refuse the cookie unless
// it is Secure, host-only and Path=/, so a sibling subdomain or a plain-HTTP
// attacker cannot plant it.
const (
	CookieName       = "eridian_session"
	SecureCookieName = "__Host-eridian_session"
)

const maxBody = 64 << 10

// publicRoutes need no session. Everything else under /api/ does, so unknown
// API paths answer 401 to anonymous callers rather than revealing routes.
var publicRoutes = map[string]bool{
	"GET /api/v1/version":                  true,
	"HEAD /api/v1/version":                 true,
	"GET /api/v1/setup":                    true,
	"HEAD /api/v1/setup":                   true,
	"POST /api/v1/setup/owner":             true,
	"POST /api/v1/session":                 true,
	"POST /api/v1/team/invitations/lookup": true,
	"POST /api/v1/team/invitations/accept": true,
}

type ctxKey struct{}

// PrincipalFrom returns the authenticated caller stored by Protect. An API
// credential principal is returned only behind Require (see
// Principal.gated).
func PrincipalFrom(ctx context.Context) (*Principal, bool) {
	p, ok := principalFrom(ctx)
	if !ok || (p.cred != nil && !p.gated.Load()) {
		return nil, false
	}
	return p, true
}

func principalFrom(ctx context.Context) (*Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(*Principal)
	return p, ok && p != nil
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// Client returns audit details for r. Only the TCP peer address is used;
// forwarding headers are not trusted.
func Client(r *http.Request) ClientInfo {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return ClientInfo{IP: host, UserAgent: r.UserAgent()}
}

func (s *Service) secure(r *http.Request) bool { return r.TLS != nil || s.secureFor(r) }

func (s *Service) cookieName(r *http.Request) string {
	if s.secure(r) {
		return SecureCookieName
	}
	return CookieName
}

func (s *Service) sessionToken(r *http.Request) string {
	name := s.cookieName(r)
	if c, err := r.Cookie(name); err == nil {
		return c.Value
	}
	// A plain-mode request may carry the Secure (__Host-) cookie while an
	// https console address is in use or tried, e.g. via a proxy that
	// rewrote Host (card PD4: modes are per request); browsers only store
	// that cookie from a secure context, so it is accepted. Never the
	// reverse (a plain cookie where Secure ones are required).
	if name == CookieName && s.httpsOrigin() {
		if c, err := r.Cookie(SecureCookieName); err == nil {
			return c.Value
		}
	}
	return ""
}

func (s *Service) setCookie(w http.ResponseWriter, r *http.Request, token string, exp time.Time) {
	c := &http.Cookie{
		Name: s.cookieName(r), Value: token, Path: "/", HttpOnly: true, Secure: s.secure(r),
		SameSite: http.SameSiteStrictMode,
	}
	if token == "" {
		c.MaxAge = -1
	} else {
		c.Expires = exp
		c.MaxAge = int(time.Until(exp).Seconds())
		if c.MaxAge <= 0 {
			c.MaxAge = 1
		}
	}
	http.SetCookie(w, c)
}

// sameOrigin rejects state-changing requests sent by other sites. Browsers
// always send Origin on cross-origin POST/PUT/PATCH/DELETE; non-browser
// clients without Origin or Sec-Fetch-Site pass (they hold no cookies a
// third party could ride).
func (s *Service) sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" || site == "same-site" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if strings.EqualFold(origin, scheme+"://"+r.Host) {
		return true
	}
	for _, o := range s.trustedOrigins() {
		if strings.EqualFold(origin, strings.TrimSuffix(o, "/")) {
			return true
		}
	}
	return false
}

var (
	errCrossSite = apiv1.NewError(apiv1.CodePermissionDenied, "cross-site request refused")
	errCSRF      = apiv1.NewError(apiv1.CodePermissionDenied, "missing or invalid "+apiv1.CSRFHeader+" header")
	errCredRoute = apiv1.NewError(apiv1.CodePermissionDenied,
		"API credentials cannot call session, account, credential or setup endpoints; sign in with a browser")
)

// Protect wraps the API mux: it refuses cross-site state changes, requires
// a valid session for every non-public route and a matching CSRF token for
// every state-changing authenticated request, and stores the Principal in
// the request context.
//
// A request with an Authorization header is authenticated by API
// credential instead (Bearer erdk1_...; cookies are ignored, no CSRF token
// since browsers never attach it on their own). Credentials are refused on
// credentialExcluded routes, including public ones.
func (s *Service) Protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// In-process requests of the remote MCP endpoint (WithDelegated):
		// no header is read, so nothing from the network can claim this.
		if p, ok := delegatedFrom(r.Context()); ok {
			if credentialExcluded(r.URL.Path) {
				writeError(w, errCredRoute)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
			return
		}
		unsafe := !safeMethod(r.Method)
		if unsafe && !s.sameOrigin(r) {
			writeError(w, errCrossSite)
			return
		}
		if bearer, present := bearerToken(r.Header.Get("Authorization")); present {
			if credentialExcluded(r.URL.Path) {
				writeError(w, errCredRoute)
				return
			}
			p, err := s.AuthenticateCredential(r.Context(), bearer, Client(r))
			if err != nil {
				if apiv1.CodeOf(err) == apiv1.CodeUnauthenticated {
					w.Header().Set("WWW-Authenticate", `Bearer realm="eridian"`)
				}
				httpapi.WriteError(w, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
			return
		}
		if publicRoutes[r.Method+" "+r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		p, err := s.Authenticate(r.Context(), s.sessionToken(r))
		if err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeUnauthenticated && s.sessionToken(r) != "" {
				s.setCookie(w, r, "", time.Time{}) // drop a dead cookie
			}
			writeError(w, err)
			return
		}
		if unsafe && !validCSRF(p.token, r.Header.Get(apiv1.CSRFHeader)) {
			writeError(w, errCSRF)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
	})
}

// denyData is the audit data of an access.denied event for p.
func denyData(r *http.Request, p *Principal, extra map[string]any) map[string]any {
	m := map[string]any{"method": r.Method, "path": truncate(r.URL.Path, 256)}
	if p.cred != nil {
		m["via"] = p.cred.kind
		m["via_id"] = p.cred.id
	}
	for k, v := range extra {
		m[k] = v
	}
	return Client(r).data(m)
}

// Require runs h only for principals holding perm (for API credentials:
// granted to the credential and held by its owner now). Denials are
// audited. It must sit behind Protect.
func (s *Service) Require(perm Permission, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := principalFrom(r.Context())
		if !ok {
			writeError(w, errNoSession)
			return
		}
		if !p.allowed(perm) {
			s.AuditDenied(r, perm)
			writeError(w, p.Denied(perm))
			return
		}
		p.gated.Store(true)
		h.ServeHTTP(w, r)
	})
}

// Denied is the error of a caller without perm (as Require answers it).
func (p *Principal) Denied(perm Permission) *apiv1.Error {
	msg := apiv1.Errorf(apiv1.CodePermissionDenied, "your role does not allow %s", perm)
	switch {
	case p.cred != nil && Allowed(p.User, perm):
		msg = apiv1.Errorf(apiv1.CodePermissionDenied, "this API credential is not granted %s", perm)
	case p.User.Status == apiv1.UserActive && roleGrants(p.User, perm):
		msg = apiv1.Errorf(apiv1.CodePermissionDenied, "%s needs infrastructure scope; your access is limited to selected customers", perm)
	}
	return msg.WithDetail("permission", string(perm))
}

// AuditDenied records that r's caller lacks perm, for handlers that check a
// further permission than their route's (Require does it itself).
func (s *Service) AuditDenied(r *http.Request, perm Permission) {
	if p, ok := principalFrom(r.Context()); ok {
		s.audit(r.Context(), event("access.denied", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceUser, ID: p.User.ID},
			denyData(r, p, map[string]any{"permission": string(perm)})))
	}
}

func writeError(w http.ResponseWriter, err error) {
	if apiv1.CodeOf(err) == apiv1.CodeResourceExhausted {
		var e *apiv1.Error
		if errors.As(err, &e) && e.Details["retry_after_seconds"] != "" {
			w.Header().Set("Retry-After", e.Details["retry_after_seconds"])
		}
	}
	if apiv1.CodeOf(err) == apiv1.CodeUnauthenticated {
		w.Header().Set("WWW-Authenticate", `Cookie realm="eridian"`)
	}
	httpapi.WriteError(w, err)
}

// readJSON decodes a bounded JSON request body as the v1 document want.
func readJSON(w http.ResponseWriter, r *http.Request, want string, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return apiv1.Decode(body, want, v)
}

// Routes registers the setup and session endpoints on the API mux:
//
//	GET    /api/v1/setup        eridian.setup_status/v1 (public)
//	POST   /api/v1/setup/owner  eridian.owner_setup/v1 -> 201 eridian.session/v1 + cookie (public, single use)
//	POST   /api/v1/session      eridian.login/v1 -> 201 eridian.session/v1 + cookie (public)
//	GET    /api/v1/session      eridian.session/v1 for the caller
//	DELETE /api/v1/session      revoke the caller's session, clear cookie (CSRF)
func (s *Service) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/setup", func(w http.ResponseWriter, r *http.Request) {
		done, err := s.Bootstrapped(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.SetupStatus{Schema: apiv1.SchemaSetupStatus, Bootstrapped: done})
	})
	mux.HandleFunc("POST /api/v1/setup/owner", func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.OwnerSetup
		if err := readJSON(w, r, apiv1.SchemaOwnerSetup, &req); err != nil {
			writeError(w, err)
			return
		}
		sess, token, err := s.Setup(r.Context(), req, Client(r))
		if err != nil {
			writeError(w, err)
			return
		}
		s.setCookie(w, r, token, sess.ExpiresAt)
		httpapi.WriteJSON(w, http.StatusCreated, sess)
	})
	mux.HandleFunc("POST /api/v1/session", func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.Login
		if err := readJSON(w, r, apiv1.SchemaLogin, &req); err != nil {
			writeError(w, err)
			return
		}
		sess, token, err := s.Login(r.Context(), req, Client(r))
		if err != nil {
			writeError(w, err)
			return
		}
		s.setCookie(w, r, token, sess.ExpiresAt)
		httpapi.WriteJSON(w, http.StatusCreated, sess)
	})
	mux.HandleFunc("GET /api/v1/session", func(w http.ResponseWriter, r *http.Request) {
		p, ok := PrincipalFrom(r.Context())
		if !ok {
			writeError(w, errNoSession)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, p.Session)
	})
	mux.HandleFunc("DELETE /api/v1/session", func(w http.ResponseWriter, r *http.Request) {
		p, ok := PrincipalFrom(r.Context())
		if !ok {
			writeError(w, errNoSession)
			return
		}
		if err := s.Logout(r.Context(), p, Client(r)); err != nil {
			writeError(w, err)
			return
		}
		s.setCookie(w, r, "", time.Time{})
		w.WriteHeader(http.StatusNoContent)
	})
	s.teamRoutes(mux)
	s.credentialRoutes(mux)
}

// OriginOf returns the scheme://host[:port] origin of a URL, or "" when raw
// is empty or not absolute. It is serialized as browsers send it in Origin:
// lower case, without the scheme's default port (https://h:443 is
// https://h), so a public URL written with an explicit default port still
// matches (card ST5: public_url keep proof).
func OriginOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if p := u.Port(); (scheme == "http" && p == "80") || (scheme == "https" && p == "443") {
		host = strings.TrimSuffix(host, ":"+p)
	}
	return scheme + "://" + host
}

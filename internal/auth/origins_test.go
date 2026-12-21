package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestConsoleOriginsPickCookieModePerRequest (card PD4): with an https
// public URL (Secure cookies by default) the console still signs in on
// its LAN http address, because the cookie mode follows the console
// origin of each request; the public https address keeps Secure
// __Host- cookies, and a foreign claim cannot pick the mode.
func TestConsoleOriginsPickCookieModePerRequest(t *testing.T) {
	const lan, pub = "http://10.0.0.5:7400", "https://eridian.example.com"
	s, _, _ := newTest(t, Options{SecureCookies: true, TrustedOrigins: []string{pub}})
	req := func(method, host string, hdr map[string]string, cookies ...*http.Cookie) *http.Request {
		r := httptest.NewRequest(method, "/api/v1/session", nil)
		r.Host = host
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		for _, c := range cookies {
			r.AddCookie(c)
		}
		return r
	}
	plain := &http.Cookie{Name: CookieName, Value: "plain-tok"}
	secure := &http.Cookie{Name: SecureCookieName, Value: "secure-tok"}

	// LAN sign-in: the browser's Origin is the LAN http address.
	signIn := req("POST", "10.0.0.5:7400", map[string]string{"Origin": lan})
	if !s.sameOrigin(signIn) || s.secure(signIn) {
		t.Fatal("LAN http sign-in must be same-origin and plain")
	}
	rec := httptest.NewRecorder()
	s.setCookie(rec, signIn, "tok", time.Now().Add(time.Hour))
	if c := rec.Result().Cookies()[0]; c.Name != CookieName || c.Secure {
		t.Fatalf("LAN cookie must be plain (a browser refuses Secure cookies over http): %+v", c)
	}
	// Later API calls from the LAN console carry its origin header.
	if got := s.sessionToken(req("GET", "10.0.0.5:7400", map[string]string{apiv1.ConsoleOriginHeader: lan}, plain)); got != "plain-tok" {
		t.Fatalf("LAN session not read: %q", got)
	}
	// Without the header the default (Secure) applies until the LAN
	// address is configured as a console origin.
	if got := s.sessionToken(req("GET", "10.0.0.5:7400", nil, plain)); got != "" {
		t.Fatalf("plain cookie accepted in Secure mode: %q", got)
	}
	s.SetConsoleOrigins(func() []string { return []string{lan + "/"} })
	if got := s.sessionToken(req("GET", "10.0.0.5:7400", nil, plain)); got != "plain-tok" {
		t.Fatalf("configured LAN origin must select plain mode: %q", got)
	}
	// Configured origins are trusted for state changes behind a proxy.
	if !s.sameOrigin(req("POST", "127.0.0.1:7400", map[string]string{"Origin": lan})) {
		t.Fatal("configured console origin refused")
	}

	// Public https via a TLS proxy that rewrote Host: Secure only.
	viaProxy := req("POST", "127.0.0.1:7400", map[string]string{"Origin": pub}, plain)
	if !s.sameOrigin(viaProxy) || !s.secure(viaProxy) || s.sessionToken(viaProxy) != "" {
		t.Fatal("public https request must be Secure and ignore plain cookies")
	}
	if got := s.sessionToken(req("GET", "127.0.0.1:7400", map[string]string{apiv1.ConsoleOriginHeader: pub}, secure)); got != "secure-tok" {
		t.Fatalf("public session not read: %q", got)
	}
	// A foreign claim does not choose the mode: the public host stays Secure.
	foreign := req("GET", "eridian.example.com", map[string]string{apiv1.ConsoleOriginHeader: "http://evil.example"}, plain)
	if !s.secure(foreign) || s.sessionToken(foreign) != "" {
		t.Fatal("foreign origin claim picked plain mode")
	}
	if s.sameOrigin(req("POST", "eridian.example.com", map[string]string{"Origin": "http://evil.example"})) {
		t.Fatal("foreign origin trusted")
	}
	// Removing the LAN origin removes its trust.
	s.SetConsoleOrigins(nil)
	if s.sameOrigin(req("POST", "127.0.0.1:7400", map[string]string{"Origin": lan})) {
		t.Fatal("removed console origin still trusted")
	}
}

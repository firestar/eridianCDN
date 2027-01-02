package publish

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// Site delivery on the edge (contract v51 sections 3, 4 and 7).

const siteHost = "app.example.test"

// siteOrigin is an upstream that records every request it gets, body
// included.
type siteOrigin struct {
	*origin
	mu    sync.Mutex
	reqs  []seenReq
	reply http.HandlerFunc
}

type seenReq struct {
	method, path, query, host string
	header                    http.Header
	body                      string
	contentLength             int64
	te                        []string
}

func newSiteOrigin(t *testing.T, reply http.HandlerFunc) *siteOrigin {
	s := &siteOrigin{reply: reply}
	s.origin = newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, seenReq{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, host: r.Host, header: r.Header.Clone(),
			body: string(b), contentLength: r.ContentLength, te: r.TransferEncoding})
		h := s.reply
		s.mu.Unlock()
		h(w, r)
	})
	return s
}

func (s *siteOrigin) seen() []seenReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]seenReq(nil), s.reqs...)
}
func (s *siteOrigin) last() seenReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reqs) == 0 {
		return seenReq{}
	}
	return s.reqs[len(s.reqs)-1]
}
func (s *siteOrigin) setReply(h http.HandlerFunc) { s.mu.Lock(); s.reply = h; s.mu.Unlock() }

func siteNodeService(n int, domains []string, cache *apiv1.CachePolicy, eps ...apiv1.OriginEndpoint) apiv1.NodeService {
	sv := proxyService(n, domains[0], "/", cache, eps...)
	sv.Domains = domains
	sv.Delivery = &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, MaxBodyBytes: 1024}
	return sv
}

// doBody sends a request with body; chunked sends it without a length.
func (f *pfix) doBody(method, path string, body string, chunked bool, hdr ...string) resp {
	f.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
		if chunked {
			rd = io.MultiReader(rd) // no length known: Transfer-Encoding chunked
		}
	}
	req, _ := http.NewRequest(method, f.srv.URL+path, rd)
	req.Host = siteHost
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Add(hdr[i], hdr[i+1])
	}
	// Redirects are answers here; never followed.
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{code: res.StatusCode, body: string(b), h: res.Header}
}

// rawConn writes a request as bytes on a new connection and reads the
// answer.
func (f *pfix) rawConn(req string, pause time.Duration, rest string) *http.Response {
	f.t.Helper()
	c, err := net.Dial("tcp", f.srv.Listener.Addr().String())
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { c.Close() })
	io.WriteString(c, req)
	if pause > 0 {
		time.Sleep(pause)
		io.WriteString(c, rest)
	}
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body = io.NopCloser(bytes.NewReader(b))
	return res
}

func echo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "%s %s", r.Method, r.URL.Path)
}

// TestSiteMethodsReachOrigin: every site method reaches the origin with its
// body; others are 405 with the site's Allow; files mode is unchanged.
func TestSiteMethodsReachOrigin(t *testing.T) {
	o := newSiteOrigin(t, echo)
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)))
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		r := f.doBody(m, "/api/items?x=1", `{"n":1}`, false, "Content-Type", "application/json")
		if r.code != 200 || r.body != m+" /api/items" || r.h.Get("X-Cache") != "BYPASS" {
			t.Fatalf("%s: %d %q %q", m, r.code, r.body, r.h.Get("X-Cache"))
		}
		got := o.last()
		if got.method != m || got.body != `{"n":1}` || got.query != "x=1" || got.header.Get("Content-Type") != "application/json" {
			t.Fatalf("%s reached the origin as %+v", m, got)
		}
	}
	// A chunked body arrives whole.
	if r := f.doBody("POST", "/api/upload", strings.Repeat("a", 900), true); r.code != 200 || o.last().body != strings.Repeat("a", 900) {
		t.Fatalf("chunked POST: %d, origin got %d bytes", r.code, len(o.last().body))
	}
	for _, m := range []string{"GET", "HEAD", "OPTIONS"} {
		if r := f.do(m, siteHost, "/page"); r.code != 200 || o.last().method != m {
			t.Fatalf("%s: %d, origin saw %s", m, r.code, o.last().method)
		}
	}
	n := len(o.seen())
	for _, m := range []string{"TRACE", "CONNECT", "PROPFIND"} {
		r := f.do(m, siteHost, "/page")
		if r.code != 405 || r.h.Get("Allow") != "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS" {
			t.Fatalf("%s: %d Allow=%q", m, r.code, r.h.Get("Allow"))
		}
	}
	if len(o.seen()) != n {
		t.Fatal("a refused method reached the origin")
	}
}

// TestSiteFilesModeUnchanged: a files service next to a site still refuses
// POST and never forwards cookies or credentials.
func TestSiteFilesModeUnchanged(t *testing.T) {
	o := newSiteOrigin(t, echo)
	files := proxyService(2, "files.example.test", "/", policy(0), upstream("files", o.URL))
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)), files)
	if r := f.do("POST", "files.example.test", "/x"); r.code != 405 || r.h.Get("Allow") != "GET, HEAD" {
		t.Fatalf("files POST: %d %q", r.code, r.h.Get("Allow"))
	}
	if r := f.do("GET", "files.example.test", "/x", "Cookie", "sid=1", "Authorization", "Bearer t", "Upgrade", "websocket"); r.code != 200 {
		t.Fatalf("files GET: %d", r.code)
	}
	if h := o.last().header; h.Get("Cookie") != "" || h.Get("Authorization") != "" || h.Get("User-Agent") != "Eridian-Edge/1" {
		t.Fatalf("files mode forwarded %v", h)
	}
}

// TestSiteBodyLimit: a declared length over max_body_bytes is 413 before the
// origin is asked; a chunked body is counted and cut off at the limit.
func TestSiteBodyLimit(t *testing.T) {
	o := newSiteOrigin(t, echo)
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)))
	if r := f.doBody("POST", "/up", strings.Repeat("a", 1024), false); r.code != 200 {
		t.Fatalf("body at the limit: %d", r.code)
	}
	n := len(o.seen())
	r := f.doBody("POST", "/up", strings.Repeat("a", 1025), false)
	if r.code != 413 || !strings.Contains(r.body, reasonBodyTooLarge) || len(o.seen()) != n {
		t.Fatalf("length over the limit: %d %s, origin requests %d -> %d", r.code, r.body, n, len(o.seen()))
	}
	r = f.doBody("PUT", "/up", strings.Repeat("a", 5000), true)
	if r.code != 413 || !strings.Contains(r.body, reasonBodyTooLarge) {
		t.Fatalf("chunked over the limit: %d %s", r.code, r.body)
	}
	for _, s := range o.seen()[n:] {
		if len(s.body) > 1024 {
			t.Fatalf("origin got %d bytes of a body over the limit", len(s.body))
		}
	}
}

// TestSiteBodyTimeout: a body that stops arriving is 408.
func TestSiteBodyTimeout(t *testing.T) {
	o := newSiteOrigin(t, echo)
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)))
	f.proxy.siteBodyIdle = 200 * time.Millisecond
	res := f.rawConn("POST /up HTTP/1.1\r\nHost: "+siteHost+"\r\nContent-Length: 10\r\n\r\nabc", 0, "")
	if res.StatusCode != 408 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("stalled body: %d %s", res.StatusCode, b)
	}
	if b, _ := io.ReadAll(res.Body); !strings.Contains(string(b), reasonBodyTimeout) {
		t.Fatalf("408 without reason: %s", b)
	}
}

// TestSiteConflictingFraming: a request with both Content-Length and
// Transfer-Encoding is never passed on with both. Go's server takes the
// chunked framing and drops Content-Length (RFC 9112 6.3); the edge frames
// the origin request itself, so the origin sees one framing, and the limit
// still holds.
func TestSiteConflictingFraming(t *testing.T) {
	o := newSiteOrigin(t, echo)
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)))
	res := f.rawConn("POST /up HTTP/1.1\r\nHost: "+siteHost+"\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n", 0, "")
	got := o.last()
	if res.StatusCode != 200 || got.body != "hello" || got.contentLength != -1 {
		// -1: the edge sent the body chunked, as it came, not with the
		// client's Content-Length.
		t.Fatalf("CL+TE: %d, origin got %q CL=%q TE=%v", res.StatusCode, got.body, got.header.Get("Content-Length"), got.te)
	}
	big := strings.Repeat("a", 2000)
	res = f.rawConn(fmt.Sprintf("POST /up HTTP/1.1\r\nHost: %s\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", siteHost, len(big), big), 0, "")
	if res.StatusCode != 413 {
		t.Fatalf("CL+TE over the limit: %d", res.StatusCode)
	}
}

// TestSiteUpgradeRefused: WebSocket and any other upgrade are 501.
func TestSiteUpgradeRefused(t *testing.T) {
	o := newSiteOrigin(t, echo)
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)))
	for _, up := range []string{"websocket", "h2c"} {
		res := f.rawConn("GET /ws HTTP/1.1\r\nHost: "+siteHost+"\r\nConnection: Upgrade\r\nUpgrade: "+up+"\r\n\r\n", 0, "")
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != 501 || !strings.Contains(string(b), `"not_implemented"`) || !strings.Contains(string(b), reasonUpgrade) {
			t.Fatalf("%s: %d %s", up, res.StatusCode, b)
		}
	}
	if len(o.seen()) != 0 {
		t.Fatal("an upgrade reached the origin")
	}
}

// TestSiteCredentialsAndCookies: Cookie and Authorization reach the origin,
// every Set-Cookie comes back, and none of it is stored.
func TestSiteCredentialsAndCookies(t *testing.T) {
	o := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "sid=abc; Path=/; HttpOnly")
		w.Header().Add("Set-Cookie", "csrf=xyz; Path=/")
		w.Header().Set("Cache-Control", "max-age=600")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		w.Header().Set("X-App", "1")
		fmt.Fprint(w, "logged in")
	})
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, policy(0), upstream("app", o.URL)))
	r := f.doBody("POST", "/login", "user=a&pass=b", false, "Cookie", "pre=1", "Authorization", "Basic eDp5", "Content-Type", "application/x-www-form-urlencoded")
	if r.code != 200 || len(r.h.Values("Set-Cookie")) != 2 || r.h.Get("X-App") != "1" || r.h.Get("Content-Security-Policy") == "" {
		t.Fatalf("login answer %d %v", r.code, r.h)
	}
	if h := o.last().header; h.Get("Cookie") != "pre=1" || h.Get("Authorization") != "Basic eDp5" || o.last().body != "user=a&pass=b" {
		t.Fatalf("origin got %v %q", h, o.last().body)
	}
	// An anonymous GET whose answer sets a cookie is relayed and not kept,
	// although it has max-age.
	for i := 0; i < 2; i++ {
		r := f.do("GET", siteHost, "/home")
		if r.code != 200 || len(r.h.Values("Set-Cookie")) != 2 || r.h.Get("X-Cache") == "HIT" {
			t.Fatalf("GET %d: %d %v", i, r.code, r.h)
		}
	}
	if n := len(o.seen()); n != 3 {
		t.Fatalf("answer with Set-Cookie was cached: %d origin requests", n)
	}
	if n, _ := f.proxy.CacheStats(); n != 0 {
		t.Fatalf("%d entries stored", n)
	}
}

// TestSiteCacheRules: section 4.1 and 4.2 case by case.
func TestSiteCacheRules(t *testing.T) {
	o := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		switch r.URL.Path {
		case "/static/app.js":
			w.Header().Set("Cache-Control", "public, max-age=600")
			w.Header().Set("X-Build", "42")
		case "/vary-cookie":
			w.Header().Set("Cache-Control", "max-age=600")
			w.Header().Set("Vary", "Cookie")
		case "/vary-origin":
			w.Header().Set("Cache-Control", "max-age=600")
			w.Header().Set("Vary", "Origin")
		case "/private":
			w.Header().Set("Cache-Control", "private, max-age=600")
		case "/no-cache":
			w.Header().Set("Cache-Control", "no-cache, max-age=600")
			w.Header().Set("ETag", `"1"`)
		case "/rule/x":
			w.Header().Set("ETag", `"r"`)
		}
		fmt.Fprintf(w, "%s for %s", r.URL.Path, r.Header.Get("Cookie"))
	})
	sv := siteNodeService(1, []string{siteHost}, policy(0), upstream("app", o.URL))
	sv.Rules = []apiv1.PathRule{{Name: "ttl", Match: apiv1.PathMatch{Kind: apiv1.PathMatchPrefix, Path: "/rule/"}, Cache: &apiv1.PathCache{Mode: apiv1.PathCacheTTL, TTLSeconds: 60}}}
	f := newProxyFixture(t, "", sv)
	count := func(path string) int {
		n := 0
		for _, s := range o.seen() {
			if s.path == path {
				n++
			}
		}
		return n
	}

	// An anonymous static file with a lifetime is cached.
	f.expect(f.do("GET", siteHost, "/static/app.js"), 200, "/static/app.js for ", "MISS")
	r := f.do("GET", siteHost, "/static/app.js")
	f.expect(r, 200, "/static/app.js for ", "HIT")
	if r.h.Get("X-Build") != "42" {
		t.Fatalf("stored entry lost the origin's headers: %v", r.h)
	}
	// A request with a cookie (also an empty one) or credentials gets the
	// origin's answer although an entry is there, and writes none.
	f.expect(f.do("GET", siteHost, "/static/app.js", "Cookie", "sid=alice"), 200, "/static/app.js for sid=alice", "BYPASS")
	f.expect(f.do("GET", siteHost, "/static/app.js", "Cookie", ""), 200, "", "BYPASS")
	f.expect(f.do("GET", siteHost, "/static/app.js", "Authorization", "Bearer t"), 200, "/static/app.js for ", "BYPASS")
	f.expect(f.do("GET", siteHost, "/static/app.js"), 200, "/static/app.js for ", "HIT")
	if n := count("/static/app.js"); n != 4 {
		t.Fatalf("origin requests for the static file: %d", n)
	}
	// Two users never see each other's answer, and the anonymous entry is
	// theirs to neither.
	for i := 0; i < 2; i++ {
		f.expect(f.do("GET", siteHost, "/me", "Cookie", "sid=alice"), 200, "/me for sid=alice", "BYPASS")
		f.expect(f.do("GET", siteHost, "/me", "Cookie", "sid=bob"), 200, "/me for sid=bob", "BYPASS")
	}
	// Without a cache header nothing is kept (no default lifetime).
	f.expect(f.do("GET", siteHost, "/page"), 200, "", "")
	f.expect(f.do("GET", siteHost, "/page"), 200, "", "")
	if n := count("/page"); n != 2 {
		t.Fatalf("answer without cache headers was stored: %d", n)
	}
	// Vary: Cookie, Vary: Origin, private, no-cache: not kept.
	for _, p := range []string{"/vary-cookie", "/vary-origin", "/private", "/no-cache"} {
		f.do("GET", siteHost, p)
		if r := f.do("GET", siteHost, p); r.h.Get("X-Cache") == "HIT" || count(p) != 2 {
			t.Fatalf("%s was stored: %q, %d origin requests", p, r.h.Get("X-Cache"), count(p))
		}
	}
	// A path rule with ttl keeps an answer without a lifetime.
	f.expect(f.do("GET", siteHost, "/rule/x"), 200, "", "MISS")
	f.expect(f.do("GET", siteHost, "/rule/x"), 200, "", "HIT")
	// POST is never answered from the cache.
	if r := f.doBody("POST", "/static/app.js", "x", false); r.h.Get("X-Cache") != "BYPASS" {
		t.Fatalf("POST from the cache: %q", r.h.Get("X-Cache"))
	}
}

// TestSiteKeyHostScheme: with host_from_client the host is in the key and
// goes upstream; the scheme is always in a site's key.
func TestSiteKeyHostScheme(t *testing.T) {
	o := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=600")
		fmt.Fprintf(w, "page of %s", r.Host)
	})
	ep := upstream("app", o.URL)
	ep.HostFromClient = true
	sv := siteNodeService(1, []string{siteHost, "www.example.test"}, policy(0), ep)
	f := newProxyFixture(t, "", sv)
	f.expect(f.do("GET", siteHost, "/"), 200, "page of "+siteHost, "MISS")
	f.expect(f.do("GET", "www.example.test:80", "/"), 200, "page of www.example.test", "MISS")
	f.expect(f.do("GET", siteHost, "/"), 200, "page of "+siteHost, "HIT")
	if o.last().header.Get("X-Forwarded-Host") != "www.example.test" {
		t.Fatalf("forwarded host %q", o.last().header.Get("X-Forwarded-Host"))
	}
	plain := sv
	plain.Delivery = nil
	u, _ := url.Parse("http://" + siteHost + "/")
	req := &http.Request{Host: siteHost, URL: u, Header: http.Header{}}
	s1, h1 := siteKeyParts(&sv, req)
	if s1 != "http" || h1 != siteHost {
		t.Fatalf("key parts %q %q", s1, h1)
	}
	if s, h := siteKeyParts(&plain, req); s != "" || h != "" {
		t.Fatal("files mode has site key parts")
	}
	if cacheKeyAt(&sv, "a", "", nil, "http", "") == cacheKeyAt(&sv, "a", "", nil, "https", "") ||
		cacheKeyAt(&plain, "a", "", nil, "", "") != cacheKey(&plain, "a", "", nil) {
		t.Fatal("scheme not in the key, or files keys changed")
	}
}

// TestSiteRequestHeaders: forged forwarding headers are replaced, hop-by-hop
// and host-claiming ones dropped, the rest passes.
func TestSiteRequestHeaders(t *testing.T) {
	o := newSiteOrigin(t, echo)
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)))
	f.do("GET", siteHost, "/x", "X-Forwarded-For", "6.6.6.6", "X-Forwarded-Host", "evil.test", "X-Forwarded-Proto", "https",
		"Forwarded", "for=6.6.6.6", "X-Real-IP", "6.6.6.6", "X-Original-URL", "/admin", "Eridian-Cache-Fill", "peer",
		"Connection", "X-Secret", "X-Secret", "s", "Referer", "https://app.example.test/", "Origin", "https://app.example.test",
		"X-Custom", "c", "User-Agent", "browser/1", "Accept-Language", "de")
	h, got := o.last().header, o.last()
	if h.Get("X-Forwarded-For") != "127.0.0.1" || h.Get("X-Forwarded-Host") != siteHost || h.Get("X-Forwarded-Proto") != "http" {
		t.Fatalf("forwarding headers %v", h)
	}
	for _, k := range []string{"Forwarded", "X-Real-Ip", "X-Original-Url", "Eridian-Cache-Fill", "X-Secret", "Eridian-Site-Request"} {
		if h.Get(k) != "" {
			t.Errorf("%s forwarded", k)
		}
	}
	for k, v := range map[string]string{"Referer": "https://app.example.test/", "Origin": "https://app.example.test", "X-Custom": "c",
		"User-Agent": "browser/1", "Accept-Language": "de"} {
		if h.Get(k) != v {
			t.Errorf("%s = %q", k, h.Get(k))
		}
	}
	if got.host != strings.TrimPrefix(o.URL, "http://") {
		t.Errorf("upstream host %q", got.host)
	}
	// host_header still wins where it is set.
	ep := upstream("app", o.URL)
	ep.HostHeader = "app.internal"
	f2 := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, ep))
	f2.do("GET", siteHost, "/x")
	if o.last().host != "app.internal" {
		t.Errorf("host_header: %q", o.last().host)
	}
}

// TestSiteConnectionHidesKeyHeader: a request whose Connection header names
// a key header never touches the cache; the origin does not see that header,
// so its answer must not be kept under the header's value.
func TestSiteConnectionHidesKeyHeader(t *testing.T) {
	o := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=600")
		fmt.Fprintf(w, "lang=%s", r.Header.Get("Accept-Language"))
	})
	pol := policy(0)
	pol.KeyHeaders = []string{"Accept-Language"}
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, pol, upstream("app", o.URL)))
	poison := func() resp {
		return f.do("GET", siteHost, "/", "Connection", "x-other, accept-language", "Accept-Language", "de")
	}
	f.expect(poison(), 200, "lang=", "BYPASS")
	if n, _ := f.proxy.CacheStats(); n != 0 {
		t.Fatalf("%d entries stored", n)
	}
	f.expect(f.do("GET", siteHost, "/", "Accept-Language", "de"), 200, "lang=de", "MISS")
	f.expect(poison(), 200, "lang=", "BYPASS") // nor is it answered from the cache
	f.expect(f.do("GET", siteHost, "/", "Accept-Language", "de"), 200, "lang=de", "HIT")
	// Connection naming other headers does not matter.
	f.expect(f.do("GET", siteHost, "/", "Connection", "X-Other", "Accept-Language", "de"), 200, "lang=de", "HIT")
}

// TestSiteHTTP3GetCached: HTTP/3 requests without Content-Length have length
// -1; a GET or HEAD among them has no body and uses the cache.
func TestSiteHTTP3GetCached(t *testing.T) {
	o := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=600")
		fmt.Fprint(w, "page")
	})
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, policy(0), upstream("app", o.URL)))
	do := func(method string, major int) resp {
		r := httptest.NewRequest(method, "http://"+siteHost+"/", strings.NewReader(""))
		r.ProtoMajor, r.ProtoMinor, r.Proto, r.ContentLength = major, 0, fmt.Sprintf("HTTP/%d.0", major), -1
		w := httptest.NewRecorder()
		f.srv.Config.Handler.ServeHTTP(w, r)
		return resp{code: w.Code, body: w.Body.String(), h: w.Header()}
	}
	f.expect(do("GET", 3), 200, "page", "MISS")
	f.expect(do("GET", 3), 200, "page", "HIT")
	f.expect(do("HEAD", 3), 200, "", "HIT")
	if n := len(o.seen()); n != 1 {
		t.Fatalf("%d origin requests", n)
	}
	// Other methods and versions: an unknown length still means a body.
	f.expect(do("POST", 3), 200, "page", "BYPASS")
	f.expect(do("GET", 2), 200, "page", "BYPASS")
}

// TestSiteSpoofedHeadersDropped: headers that claim a client, host, URL or
// method do not reach the origin, also spelled with underscores.
func TestSiteSpoofedHeadersDropped(t *testing.T) {
	o := newSiteOrigin(t, echo)
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)))
	names := []string{"X_Forwarded_For", "x-forwarded_proto", "X-Forwarded-Prefix", "X-Original-Host", "X-Original-Url", "X-Rewrite-Url",
		"X-Http-Method-Override", "X-Real-Ip", "X_Real_Ip", "True-Client-Ip", "Cf-Connecting-Ip", "X-Cluster-Client-Ip", "Forwarded"}
	var hdr []string
	for _, k := range names {
		hdr = append(hdr, k, "spoofed")
	}
	if r := f.do("GET", siteHost, "/x", append(hdr, "X_Custom", "c")...); r.code != 200 {
		t.Fatalf("GET: %d", r.code)
	}
	h := o.last().header
	for k, vs := range h {
		if strings.Contains(strings.Join(vs, ","), "spoofed") {
			t.Errorf("%s forwarded: %q", k, vs)
		}
	}
	if h.Get("X_Custom") != "c" || h.Get("X-Forwarded-For") != "127.0.0.1" {
		t.Errorf("origin got %v", h)
	}
}

// TestSiteAnswerHeaders: hop-by-hop headers of the answer and the edge's own
// are not relayed; origin CORS passes when the service has none.
func TestSiteAnswerHeaders(t *testing.T) {
	o := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Connection", "X-Hop")
		h.Set("X-Hop", "1")
		h.Set("Keep-Alive", "timeout=5")
		h.Set("X-Cache", "HIT")
		h.Set("X-Eridian-Node", "x")
		h.Set("Access-Control-Allow-Origin", "https://other.test")
		h.Set("Location", "https://app.internal/next")
		w.WriteHeader(302)
	})
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)))
	r := f.doBody("POST", "/login", "a=1", false)
	if r.code != 302 || r.h.Get("X-Hop") != "" || r.h.Get("Keep-Alive") != "" || r.h.Get("X-Eridian-Node") != "" ||
		r.h.Get("X-Cache") != "BYPASS" || r.h.Get("Access-Control-Allow-Origin") != "https://other.test" ||
		r.h.Get("Location") != "https://app.internal/next" {
		t.Fatalf("answer %d %v", r.code, r.h)
	}
}

// TestSiteCORSAndOptions: with cors the edge answers preflights for every
// site method; other OPTIONS requests reach the origin.
func TestSiteCORSAndOptions(t *testing.T) {
	o := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(200)
	})
	sv := siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL))
	sv.CORS = &apiv1.CORS{Origins: []string{"*"}}
	f := newProxyFixture(t, "", sv)
	r := f.do("OPTIONS", siteHost, "/api", "Origin", "https://x.test", "Access-Control-Request-Method", "POST")
	if r.code != 204 || r.h.Get("Access-Control-Allow-Methods") != siteCORSMethods || len(o.seen()) != 0 {
		t.Fatalf("preflight %d %v, origin %d", r.code, r.h, len(o.seen()))
	}
	r = f.do("OPTIONS", siteHost, "/api")
	if r.code != 200 || r.h.Get("Allow") != "GET, POST" || len(o.seen()) != 1 {
		t.Fatalf("OPTIONS %d %v", r.code, r.h)
	}
}

// TestSiteNoUnsafeRetry: a POST is never sent twice. It goes to the next
// endpoint only when no connection to the first was made; after that the
// failure is the client's answer. A GET still fails over on a 5xx.
func TestSiteNoUnsafeRetry(t *testing.T) {
	good := newSiteOrigin(t, echo)
	// broken accepts, reads the request and closes without an answer.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var accepted sync.WaitGroup
	hits := 0
	var hmu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			hmu.Lock()
			hits++
			hmu.Unlock()
			accepted.Add(1)
			go func() {
				defer accepted.Done()
				c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
				io.ReadAll(io.LimitReader(c, 64))
				c.Close()
			}()
		}
	}()
	// dead refuses connections.
	dl, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "http://" + dl.Addr().String()
	dl.Close()

	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("broken", "http://"+ln.Addr().String()), upstream("good", good.URL)))
	r := f.doBody("POST", "/pay", "amount=10", false)
	if r.code != 502 || len(good.seen()) != 0 {
		t.Fatalf("POST after a written request: %d, second endpoint got %d", r.code, len(good.seen()))
	}
	hmu.Lock()
	if hits != 1 {
		t.Fatalf("POST sent %d times", hits)
	}
	hmu.Unlock()
	if r := f.do("DELETE", siteHost, "/item"); r.code != 502 || len(good.seen()) != 0 {
		t.Fatalf("DELETE: %d, second endpoint got %d", r.code, len(good.seen()))
	}

	f2 := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("dead", dead), upstream("good", good.URL)))
	if r := f2.doBody("POST", "/pay", "amount=10", false); r.code != 200 || good.last().body != "amount=10" {
		t.Fatalf("POST to a refused connection did not go on: %d %q", r.code, good.last().body)
	}

	flaky := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	f3 := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("flaky", flaky.URL), upstream("good", good.URL)))
	if r := f3.do("GET", siteHost, "/page"); r.code != 200 || len(flaky.seen()) != 1 {
		t.Fatalf("GET fail-over: %d", r.code)
	}
	n := len(good.seen())
	if r := f3.doBody("POST", "/pay", "x", false); r.code != 503 || len(good.seen()) != n {
		t.Fatalf("POST answered 503 by the origin: %d, second endpoint %d", r.code, len(good.seen())-n)
	}
	// The application's own 500 is relayed, not replaced.
	app := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500); io.WriteString(w, "app error") })
	f4 := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", app.URL)))
	if r := f4.do("GET", siteHost, "/page"); r.code != 500 || r.body != "app error" {
		t.Fatalf("app 500: %d %q", r.code, r.body)
	}
}

// TestSiteStreamsUnbuffered: an event stream reaches the client as it is
// sent.
func TestSiteStreamsUnbuffered(t *testing.T) {
	release := make(chan struct{})
	o := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "data: two\n\n")
	})
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)))
	req, _ := http.NewRequest("GET", f.srv.URL+"/events", nil)
	req.Host = siteHost
	req.Header.Set("Cookie", "sid=1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	got := make(chan string, 1)
	go func() {
		b := make([]byte, 64)
		n, _ := res.Body.Read(b)
		got <- string(b[:n])
	}()
	select {
	case s := <-got:
		if s != "data: one\n\n" {
			t.Fatalf("first event %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first event held back")
	}
	close(release)
	rest, _ := io.ReadAll(res.Body)
	if string(rest) != "data: two\n\n" {
		t.Fatalf("rest %q", rest)
	}
}

// TestSiteAccessLog: method and request bytes are logged, never a cookie,
// credentials or the query.
func TestSiteAccessLog(t *testing.T) {
	o := newSiteOrigin(t, echo)
	sv := siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL))
	logOn(&sv, apiv1.LogClientIPFull)
	f := newProxyFixture(t, "", sv)
	lines, raw := withLogs(t, f.edge)
	f.doBody("POST", "/login?token=secretquery", "user=a&pass=secretbody", false, "Cookie", "sid=secretcookie", "Authorization", "Bearer secretauth")
	ls := lines()
	if len(ls) != 1 || ls[0].Method != "POST" || ls[0].RequestBytes != int64(len("user=a&pass=secretbody")) || ls[0].Path != "/login" {
		t.Fatalf("lines %+v", ls)
	}
	for _, s := range []string{"secretquery", "secretbody", "secretcookie", "secretauth"} {
		if strings.Contains(raw(), s) {
			t.Fatalf("log holds %s", s)
		}
	}
}

// TestSiteServedWithFeature: an edge with site delivery serves the site,
// one that lacks it answers 503, and a site without a proxy origin is not
// served at all.
func TestSiteServedWithFeature(t *testing.T) {
	o := newSiteOrigin(t, echo)
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, upstream("app", o.URL)))
	if r := f.do("GET", siteHost, "/"); r.code != 200 {
		t.Fatalf("built edge: %d %s", r.code, r.body)
	}
	if ok, why := f.edge.ServiceStatus(id(apiv1.PrefixService, 1)); !ok {
		t.Fatalf("not serving: %s", why)
	}
	f.edge.Features = v50Features()
	if r := f.do("GET", siteHost, "/"); r.code != 503 || !strings.Contains(r.body, string(apiv1.FeatureSite)) {
		t.Fatalf("edge without the feature: %d %s", r.code, r.body)
	}
	f.edge.Features = nil
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Revision++
		s.Services[0].Endpoints[0].Kind = apiv1.EndpointObject
	})
	if r := f.do("GET", siteHost, "/"); r.code != 503 {
		t.Fatalf("site with an object endpoint: %d", r.code)
	}
}

// TestSitePreviewNotes: signed links and origin_security drop are noted.
func TestSitePreviewNotes(t *testing.T) {
	sv := &apiv1.Service{Delivery: &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite}}
	sv.SignedURLs = &apiv1.SignedURLs{}
	sv.Headers = &apiv1.HeaderRules{OriginSecurity: apiv1.OriginSecurityDrop}
	ps, _ := previewSite(&previewInput{next: sv})
	if len(ps) != 2 || ps[0].Details["reason"] != "site_signed" || ps[1].Details["reason"] != "site_origin_security" || ps[0].Severity != apiv1.SeverityWarning {
		t.Fatalf("problems %+v", ps)
	}
	sv.Delivery = nil
	if ps, _ := previewSite(&previewInput{next: sv}); len(ps) != 0 {
		t.Fatalf("files mode: %+v", ps)
	}
}

// TestSiteAnnounce: a site's announcement carries scheme and host, and a
// receiver only takes it with the same key.
func TestSiteAnnounce(t *testing.T) {
	ep := upstream("app", "http://127.0.0.1:1")
	ep.HostFromClient = true
	sv := siteNodeService(1, []string{siteHost}, policy(0), ep)
	sv.Cache.Sync = &apiv1.CacheSync{Mode: apiv1.CacheSyncPush, MaxObjectBytes: 1 << 20}
	now := t0
	ann := &apiv1.CacheAnnounce{ServiceID: sv.ServiceID, Path: "/a.js", ObjectPath: "a.js", Size: 1, Scheme: "https", Host: siteHost,
		Header: http.Header{"Cache-Control": {"max-age=60"}}, StoredAt: now, ExpiresAt: now.Add(time.Hour)}
	ann.Key = cacheKeyAt(&sv, "a.js", "", nil, "https", siteHost)
	c := &CacheSync{Now: func() time.Time { return now }}
	if why := c.storable(&sv, ann, now); why != "" {
		t.Fatalf("site announce refused: %s", why)
	}
	other := *ann
	other.Scheme, other.Host = "", ""
	if why := c.storable(&sv, &other, now); why == "" {
		t.Fatal("announce without scheme taken for a site")
	}
	cookie := *ann
	cookie.Header = http.Header{"Set-Cookie": {"a=1"}}
	if why := c.storable(&sv, &cookie, now); why == "" {
		t.Fatal("announce with Set-Cookie taken for a site")
	}
	bad := *ann
	bad.Schema, bad.SHA256, bad.Scheme = apiv1.SchemaCacheAnnounce, strings.Repeat("a", 64), "ftp"
	if err := bad.Validate(); err == nil {
		t.Fatal("scheme ftp valid")
	}
}

// TestSiteTimeoutAfterBody: timeout_seconds counts from the last body byte,
// so a slow upload is not cut off; a slow answer after it is 504 and the
// request is not sent again.
func TestSiteTimeoutAfterBody(t *testing.T) {
	var slow sync.Mutex
	delay := time.Duration(0)
	o := newSiteOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		slow.Lock()
		d := delay
		slow.Unlock()
		time.Sleep(d)
		echo(w, r)
	})
	ep := upstream("app", o.URL)
	ep.TimeoutSeconds = 1
	other := newSiteOrigin(t, echo)
	f := newProxyFixture(t, "", siteNodeService(1, []string{siteHost}, nil, ep, upstream("other", other.URL)))
	res := f.rawConn("POST /up HTTP/1.1\r\nHost: "+siteHost+"\r\nContent-Length: 6\r\n\r\nabc", 1500*time.Millisecond, "def")
	if res.StatusCode != 200 || o.last().body != "abcdef" {
		t.Fatalf("slow upload: %d, origin got %q", res.StatusCode, o.last().body)
	}
	slow.Lock()
	delay = 1500 * time.Millisecond
	slow.Unlock()
	if r := f.doBody("POST", "/up", "x", false); r.code != 504 || len(other.seen()) != 0 {
		t.Fatalf("slow answer: %d, other endpoint %d", r.code, len(other.seen()))
	}
}

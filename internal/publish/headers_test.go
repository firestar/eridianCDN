package publish

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

func intPtr(n int) *int { return &n }

func edits(remove []string, set ...string) apiv1.HeaderEdits {
	e := apiv1.HeaderEdits{Remove: remove}
	for i := 0; i+1 < len(set); i += 2 {
		e.Set = append(e.Set, apiv1.HeaderValue{Name: set[i], Value: set[i+1]})
	}
	return e
}

// ask sends one request straight to e's listener kind.
func ask(e *Edge, kind apiv1.ListenerKind, method, host, path string, hdr ...string) *sendfileWriter {
	w := &sendfileWriter{ResponseRecorder: httptest.NewRecorder()}
	r := httptest.NewRequest(method, path, nil)
	r.Host = host
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Add(hdr[i], hdr[i+1])
	}
	e.Handler(kind).ServeHTTP(w, r)
	return w
}

var bothListeners = []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}

// TestHeadersOnShareAnswers: which answers get custom headers, HSTS and
// CORS, by status.
func TestHeadersOnShareAnswers(t *testing.T) {
	f := newFixture(t)
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		sv := &s.Services[1]
		sv.Headers = &apiv1.HeaderRules{HSTS: &apiv1.HSTS{MaxAgeSeconds: intPtr(86400), IncludeSubdomains: true},
			HeaderEdits: edits([]string{"X-Gone"}, "Cache-Control", "public, max-age=300", "X-Gone", "set wins")}
		sv.CORS = &apiv1.CORS{Origins: []string{"*"}, ExposeHeaders: []string{"X-Gone"}}
	})
	const host = "b.example.test"
	etag := ask(f.edge, apiv1.ListenerHTTP, "GET", host, "/files/data.bin").Header().Get("ETag")
	for _, c := range []struct {
		name, method, path string
		code               int
		custom             bool
		hdr                []string
	}{
		{"200", "GET", "/files/data.bin", 200, true, nil},
		{"HEAD", "HEAD", "/files/data.bin", 200, true, nil},
		{"206", "GET", "/files/data.bin", 206, true, []string{"Range", "bytes=1-2"}},
		{"304", "GET", "/files/data.bin", 304, true, []string{"If-None-Match", etag}},
		{"redirect", "GET", "/files", 308, true, nil},
		{"404", "GET", "/files/none", 404, false, nil},
		{"416", "GET", "/files/data.bin", 416, false, []string{"Range", "bytes=99-"}},
		{"405", "POST", "/files/data.bin", 405, false, nil},
		{"OPTIONS", "OPTIONS", "/files/data.bin", 405, false, nil},
		{"OPTIONS with Origin only", "OPTIONS", "/files/data.bin", 405, false, []string{"Origin", "https://a.example"}},
	} {
		for _, kind := range bothListeners {
			w := ask(f.edge, kind, c.method, host, c.path, c.hdr...)
			h := w.Header()
			hsts := ""
			if kind == apiv1.ListenerHTTPS {
				hsts = "max-age=86400; includeSubDomains"
			}
			if w.Code != c.code || h.Get(hstsHeader) != hsts || h.Get("Access-Control-Allow-Origin") != "*" || h.Get("Access-Control-Expose-Headers") != "X-Gone" || h.Get("Vary") != "" {
				t.Errorf("%s on %s: %d %v", c.name, kind, w.Code, h)
			}
			if (h.Get("X-Gone") == "set wins") != c.custom || (h.Get("Cache-Control") == "public, max-age=300") != c.custom {
				t.Errorf("%s on %s: custom headers %v", c.name, kind, h)
			}
			if c.name == "200" && !w.sentFile() {
				t.Errorf("sendfile lost on %s", kind)
			}
		}
	}
	// Refusals of the gate and of a suspended customer.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[1].Suspended = apiv1.SuspendedByOperator })
	if w := ask(f.edge, apiv1.ListenerHTTPS, "GET", host, "/files/data.bin"); w.Code != 403 || w.Header().Get(hstsHeader) == "" || w.Header().Get("Access-Control-Allow-Origin") != "*" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("suspended: %d %v", w.Code, w.Header())
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[1].Suspended, s.Node.Delivery = "", apiv1.DeliveryHeld
	})
	if w := ask(f.edge, apiv1.ListenerHTTPS, "GET", host, "/files/data.bin"); w.Code != 503 || w.Header().Get(hstsHeader) == "" || w.Header().Get("Access-Control-Allow-Origin") != "*" || w.Header().Get("X-Gone") != "" {
		t.Errorf("held: %d %v", w.Code, w.Header())
	}
	// The other service has none of it.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Node.Delivery = apiv1.DeliveryActive })
	if w := ask(f.edge, apiv1.ListenerHTTP, "GET", "a.example.test", "/"); w.Code != 200 || w.Header().Get("Cache-Control") != "" || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("other service: %d %v", w.Code, w.Header())
	}
}

// TestHTTPSRedirectHeaders: the redirect to HTTPS has custom and CORS
// headers, no HSTS, and stays no-store, or it could not be taken back.
func TestHTTPSRedirectHeaders(t *testing.T) {
	f := newFixture(t)
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		sv := &s.Services[1]
		sv.TLS = &apiv1.ServiceTLS{RedirectHTTP: true}
		sv.Headers = &apiv1.HeaderRules{HSTS: &apiv1.HSTS{MaxAgeSeconds: intPtr(1)}, HeaderEdits: edits(nil, "Cache-Control", "max-age=9", "X-A", "1")}
		sv.CORS = &apiv1.CORS{Origins: []string{"https://a.example"}}
	})
	h := ask(f.edge, apiv1.ListenerHTTP, "GET", "b.example.test", "/files/data.bin", "Origin", "https://a.example")
	if h.Code != 308 || h.Header().Get("Cache-Control") != "no-store" || h.Header().Get("X-A") != "1" || h.Header().Get(hstsHeader) != "" ||
		h.Header().Get("Access-Control-Allow-Origin") != "https://a.example" || h.Header().Get("Vary") != "Origin" {
		t.Errorf("%d %v", h.Code, h.Header())
	}
}

// secure answers with security headers and a max-age.
func secure(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "max-age=60")
	h.Set("ETag", `"v1"`)
	h.Add("Content-Security-Policy", "default-src 'self'")
	h.Add("Content-Security-Policy", "img-src *")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Strict-Transport-Security", `Max-Age="31536000" ; includeSubDomains; preload`)
	h.Set("X-Powered-By", "never relayed")
	h.Set("Access-Control-Allow-Origin", "https://origin-says.example")
	h.Set("Access-Control-Allow-Credentials", "true")
	switch {
	case r.URL.Path == "/none":
		w.WriteHeader(404)
	case r.Header.Get("If-None-Match") == `"v1"`:
		w.WriteHeader(304)
		return
	}
	io.WriteString(w, "page")
}

func TestOriginSecurityHeaders(t *testing.T) {
	o := newOrigin(t, secure)
	cached := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL))
	uncached := proxyService(2, "u.example.test", "/", nil, upstream("o", o.URL))
	cached.Listeners, uncached.Listeners = bothListeners, bothListeners
	f := newProxyFixture(t, "", cached, uncached)
	security := func(h http.Header) (n int) {
		for _, k := range securityHeaders {
			n += len(h.Values(k))
		}
		return n
	}
	// Dropped by default, but stored: pass applies to the same entry.
	for _, host := range []string{"p.example.test", "u.example.test"} {
		if w := ask(f.edge, apiv1.ListenerHTTPS, "GET", host, "/x"); w.Code != 200 || security(w.Header()) != 0 {
			t.Errorf("%s, drop: %d %v", host, w.Code, w.Header())
		}
	}
	pass := func(h *apiv1.HSTS) {
		f.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Services = slices.Clone(s.Services)
			for i := range s.Services {
				s.Services[i].Headers = &apiv1.HeaderRules{OriginSecurity: apiv1.OriginSecurityPass, HSTS: h, HeaderEdits: edits([]string{"Referrer-Policy"}, "X-Frame-Options", "SAMEORIGIN")}
			}
		})
	}
	pass(nil)
	for _, host := range []string{"p.example.test", "u.example.test"} {
		for _, path := range []string{"/x", "/none"} { // the origin's own error page is content
			for _, kind := range bothListeners {
				h := ask(f.edge, kind, "GET", host, path).Header()
				hsts := ""
				if kind == apiv1.ListenerHTTPS {
					hsts = "max-age=31536000"
				}
				if h.Get(hstsHeader) != hsts || len(h.Values("Content-Security-Policy")) != 2 || h.Get("X-Frame-Options") != "SAMEORIGIN" ||
					h.Get("Referrer-Policy") != "" || h.Get("Cross-Origin-Opener-Policy") != "same-origin" || h.Get("X-Powered-By") != "" ||
					h.Get("Access-Control-Allow-Origin") != "https://origin-says.example" || h.Get("Access-Control-Allow-Credentials") != "" {
					t.Errorf("%s%s on %s: %v", host, path, kind, h)
				}
			}
		}
	}
	if w := ask(f.edge, apiv1.ListenerHTTPS, "GET", "p.example.test", "/x"); w.Header().Get("X-Cache") != "HIT" {
		t.Errorf("X-Cache %q", w.Header().Get("X-Cache"))
	}
	pass(&apiv1.HSTS{MaxAgeSeconds: intPtr(0)})
	if h := ask(f.edge, apiv1.ListenerHTTPS, "GET", "p.example.test", "/x").Header(); !slices.Equal(h.Values(hstsHeader), []string{"max-age=0"}) {
		t.Errorf("own HSTS: %v", h)
	}
	// A 304 of the origin renews the policy with the entry.
	pass(nil)
	o.set(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == "" {
			t.Error("not revalidated")
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'")
		w.WriteHeader(304)
	})
	f.advance(2 * time.Minute)
	h := ask(f.edge, apiv1.ListenerHTTP, "GET", "p.example.test", "/x").Header()
	if h.Get("X-Cache") != "REVALIDATED" || !slices.Equal(h.Values("Content-Security-Policy"), []string{"default-src 'none'"}) || h.Get("Cross-Origin-Opener-Policy") != "same-origin" {
		t.Errorf("revalidated: %v", h)
	}
}

func TestReducedHSTS(t *testing.T) {
	for in, want := range map[string]string{
		"max-age=5; includeSubDomains; preload": "max-age=5", `includeSubDomains;MAX-AGE = "7"`: "max-age=7", "max-age=0": "max-age=0",
		"": "", "includeSubDomains": "", "max-age=x": "", "max-age=-1": "", "max-age=1; max-age=2": "", "max-age=1\r\nX: y": "",
	} {
		if got := reducedHSTS(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// TestKeptHeaderLimits: too large security headers are left out as a whole,
// and never cost an entry its place in cache sync.
func TestKeptHeaderLimits(t *testing.T) {
	announce := func(h http.Header) error {
		return (&apiv1.CacheAnnounce{Schema: apiv1.SchemaCacheAnnounce, ServiceID: apiv1.NewID(apiv1.PrefixService), Key: strings.Repeat("0", 64),
			SHA256: strings.Repeat("0", 64), Path: "/x", ObjectPath: "x", StoredAt: t0, ExpiresAt: t0.Add(time.Hour), Header: h}).Validate()
	}
	const csp = "Content-Security-Policy"
	for _, c := range []struct {
		name           string
		csp, extra     int
		stored, shared bool
	}{
		{"small", 100, 0, true, true}, {"8 KiB with the names", maxSecurityBytes - len(csp) - len("X-Frame-Options") - len("DENY"), 0, true, true},
		{"over 8 KiB", maxSecurityBytes, 0, false, true}, {"over 16 KiB together", 7 << 10, 10 << 10, false, true}, {"too large without them", 10, 17 << 10, false, false},
	} {
		h := http.Header{csp: {strings.Repeat("a", c.csp)}, "X-Frame-Options": {"DENY"}, "Content-Type": {"text/html"}}
		if c.extra > 0 {
			h.Set("Content-Disposition", strings.Repeat("b", c.extra))
		}
		kept := keptHeaders(h)
		if (kept.Get(csp) != "") != c.stored || (kept.Get("X-Frame-Options") != "") != c.stored || kept.Get("Content-Type") == "" {
			t.Errorf("%s: kept %d bytes", c.name, headerBytes(kept))
		}
		if err := announce(kept); (err == nil) != c.shared {
			t.Errorf("%s: announcement %v", c.name, err)
		}
	}
}

// TestSecurityHeadersSynced: peers get the security headers. An older peer
// reads the same announcement and keeps only the headers it knows.
func TestSecurityHeadersSynced(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Cache-Control", "max-age=300")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		io.WriteString(w, "x")
	})
	c := newSyncCluster(t, o.URL, 2)
	c.publish(func(s *apiv1.NodeService) { s.Headers = &apiv1.HeaderRules{OriginSecurity: apiv1.OriginSecurityPass} })
	c.edges[0].get(t, "/v/a.txt")
	waitFor(t, "the peer to store the entry", func() bool { return counters(c.edges[1]).SyncIn == 1 })
	r := c.edges[1].get(t, "/v/a.txt")
	if r.h.Get(apiv1.HeaderCacheFill) != "peer" || r.h.Get("Content-Security-Policy") != "default-src 'self'" || o.count() != 1 {
		t.Errorf("peer: %v, %d origin requests", r.h, o.count())
	}
	// What release 1.1.14 does with an announcement: Decode, then
	// pick(ann.Header, storedHeaders).
	ann := apiv1.CacheAnnounce{Schema: apiv1.SchemaCacheAnnounce, ServiceID: c.svc.ServiceID, Key: strings.Repeat("0", 64), SHA256: strings.Repeat("0", 64),
		Path: "/v/a.txt", ObjectPath: "a.txt", StoredAt: t0, ExpiresAt: t0.Add(time.Hour),
		Header: keptHeaders(http.Header{"Content-Type": {"text/plain"}, "X-Frame-Options": {"DENY"}, hstsHeader: {"max-age=1"}})}
	b, err := json.Marshal(ann)
	if err != nil {
		t.Fatal(err)
	}
	var got apiv1.CacheAnnounce
	if err := apiv1.Decode(b, apiv1.SchemaCacheAnnounce, &got); err != nil {
		t.Fatal(err)
	}
	if old := pick(got.Header, storedHeaders); len(old) != 1 || old.Get("Content-Type") != "text/plain" {
		t.Errorf("an old peer keeps %v", old)
	}
}

func TestSignedCacheControl(t *testing.T) {
	for _, c := range []struct {
		in   string
		left time.Duration
		want string
	}{
		{"", time.Hour, "private, max-age=300"}, {"", 9 * time.Second, "private, max-age=9"}, {"public, max-age=3600, s-maxage=9999", 100 * time.Second, "private, max-age=100"},
		{"max-age=20", time.Hour, "private, max-age=20"}, {"no-store", time.Hour, "no-store"}, {"public, no-cache", time.Hour, "public, no-cache"},
		{`no-cache="X-A", max-age=5`, time.Hour, "private, max-age=5"}, {"max-age=20", -time.Second, "private, max-age=0"},
	} {
		h := http.Header{"Age": {"5"}, "Cache-Control": {c.in}}
		for range 2 {
			signedCacheControl(h, c.left)
			if h.Get("Cache-Control") != c.want || h.Get("Age") != "" {
				t.Errorf("%q with %s left: %v", c.in, c.left, h)
			}
		}
	}
	// It wins over a custom Cache-Control.
	e := &Edge{Now: func() time.Time { return t0 }}
	st := &reqState{rt: &route{rules: &edgeRules{headers: &headerPlan{edits: compileEdits(&apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "Cache-Control", Value: "public, max-age=9999"}}})}}}, expires: t0.Add(time.Minute)}
	h := http.Header{}
	e.finishHeaders(h, 200, httptest.NewRequest("GET", "/", nil), st)
	if h.Get("Cache-Control") != "private, max-age=60" {
		t.Errorf("signed with a custom Cache-Control: %v", h)
	}
}

// TestUnreadableHeaders: names and values that could change the answer's
// framing switch the feature off; the service goes on.
func TestUnreadableHeaders(t *testing.T) {
	f := newFixture(t)
	for _, x := range [][2]string{{"X-A", "a\r\nSet-Cookie: b=1"}, {"X-A\r\nX-B", "1"}, {"x-lower", "1"}, {"Content-Length", "1"}, {"Set-Cookie", "a=1"}, {"X-Cache", "HIT"}} {
		f.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Services[1].Headers = &apiv1.HeaderRules{HeaderEdits: edits(nil, "X-Good", "1", x[0], x[1])}
		})
		if w := ask(f.edge, apiv1.ListenerHTTP, "GET", "b.example.test", "/files/data.bin"); w.Code != 200 || w.Header().Get("X-Good") != "" || w.Header().Get("Set-Cookie") != "" {
			t.Errorf("%q: %d %v", x, w.Code, w.Header())
		}
	}
}

func warningReasons(ps []apiv1.ValidationProblem) []string {
	out := []string{}
	for _, p := range ps {
		if p.Severity != apiv1.SeverityWarning {
			out = append(out, "not a warning")
		}
		out = append(out, p.Details["reason"])
	}
	return out
}

func TestPreviewHeaders(t *testing.T) {
	with := func(sec apiv1.OriginSecurityMode, age int, sub bool) *apiv1.HeaderRules {
		h := &apiv1.HeaderRules{OriginSecurity: sec}
		if age >= 0 {
			h.HSTS = &apiv1.HSTS{MaxAgeSeconds: &age, IncludeSubdomains: sub}
		}
		return h
	}
	svc := func(h *apiv1.HeaderRules, redirect bool) *apiv1.Service {
		return &apiv1.Service{Listeners: bothListeners, TLS: &apiv1.ServiceTLS{RedirectHTTP: redirect}, Cache: policy(60), EdgeFeatures: apiv1.EdgeFeatures{Headers: h}}
	}
	pass, drop := apiv1.OriginSecurityPass, apiv1.OriginSecurityDrop
	for name, c := range map[string]struct {
		cur, next *apiv1.Service
		want      []string
	}{
		"none":              {svc(nil, false), svc(nil, false), nil},
		"pass, new service": {nil, svc(with(pass, -1, false), true), nil},
		"pass turned on":    {svc(nil, true), svc(with(pass, -1, false), true), []string{"cached_without_headers"}},
		"pass stays":        {svc(with(pass, -1, false), true), svc(with(pass, -1, false), true), nil},
		"one day":           {nil, svc(with(drop, 86400, false), true), nil},
		"long, first time":  {svc(with(drop, 86400, false), true), svc(with(drop, 86401, false), true), []string{"hsts_long"}},
		"long, again":       {svc(with(drop, 86401, false), true), svc(with(drop, 9999999, false), true), nil},
		"subdomains, http":  {nil, svc(with(drop, 60, true), false), []string{"hsts_subdomains", "hsts_without_redirect"}},
		"undo":              {svc(with(drop, 9999999, true), false), svc(with(drop, 0, true), false), nil},
	} {
		got, err := previewHeaders(&previewInput{cur: c.cur, next: c.next})
		if err != nil || !slices.Equal(warningReasons(got), c.want) {
			t.Errorf("%s: %v %v, want %v", name, warningReasons(got), err, c.want)
		}
	}
}

// TestSignedDropsCDNCacheHeaders: another CDN in front must not be told to
// keep an answer past the link's end, not even with no-store.
func TestSignedDropsCDNCacheHeaders(t *testing.T) {
	for _, cc := range []string{"", "no-store", "no-cache"} {
		h := http.Header{}
		if cc != "" {
			h.Set("Cache-Control", cc)
		}
		names := []string{"CDN-Cache-Control", "Cloudflare-CDN-Cache-Control", "Surrogate-Control"}
		for _, k := range names {
			h.Set(k, "max-age=86400")
		}
		signedCacheControl(h, time.Minute)
		for _, k := range names {
			if h.Get(k) != "" {
				t.Errorf("%q: %s kept", cc, k)
			}
		}
	}
}

package publish

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

const siteA, siteB = "https://a.example", "http://b.example:8080"

func TestCORSPreflight(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") })
	sv := proxyService(1, "p.example.test", "/v/", policy(60), upstream("o", o.URL))
	sv.CORS = &apiv1.CORS{Origins: []string{siteA, siteB}, AllowHeaders: []string{"Range", "X-Token"}, ExposeHeaders: []string{"Content-Range"}, MaxAgeSeconds: intPtr(0)}
	sv.Headers = &apiv1.HeaderRules{HeaderEdits: edits(nil, "X-A", "1")}
	f := newProxyFixture(t, "", sv, proxyService(2, "plain.example.test", "/", policy(60), upstream("o", o.URL)))
	for _, c := range []struct {
		name, origin, headers string
		allowed, withHeaders  bool
	}{
		{"listed", siteA, "", true, true}, {"listed with port", siteB, "x-token,range", true, true}, {"spaces, letter case", siteA, " X-TOKEN , Range ,", true, true},
		{"one header not listed", siteA, "range,x-other", true, false}, {"flood", siteA, strings.Repeat("range,", 1000), true, false},
		{"not listed", "https://evil.example", "range", false, false}, {"null", "null", "", false, false}, {"other scheme", "http://a.example", "", false, false},
		{"letter case", "https://A.example", "", false, false}, {"longer host", siteA + ".evil.example", "", false, false},
	} {
		hdr := []string{"Origin", c.origin, "Access-Control-Request-Method", "GET"}
		if c.headers != "" {
			hdr = append(hdr, "Access-Control-Request-Headers", c.headers)
		}
		for _, path := range []string{"/v/x", "/v"} { // before the prefix redirect
			w := ask(f.edge, apiv1.ListenerHTTP, "OPTIONS", "p.example.test", path, hdr...)
			h := w.Header()
			want := map[string]string{"Vary": "Origin", "X-A": "", "Access-Control-Expose-Headers": "", "Access-Control-Allow-Credentials": "",
				"Access-Control-Allow-Origin": "", "Access-Control-Allow-Methods": "", "Access-Control-Allow-Headers": "", "Access-Control-Max-Age": ""}
			if c.allowed {
				want["Access-Control-Allow-Origin"], want["Access-Control-Allow-Methods"], want["Access-Control-Max-Age"] = c.origin, "GET, HEAD", "0"
			}
			if c.withHeaders {
				want["Access-Control-Allow-Headers"] = "Range, X-Token"
			}
			for k, v := range want {
				if h.Get(k) != v {
					t.Errorf("%s: %s = %q, want %q", c.name, k, h.Get(k), v)
				}
			}
			if w.Code != 204 || w.Body.Len() != 0 {
				t.Errorf("%s: %d %q", c.name, w.Code, w.Body)
			}
		}
	}
	// Two Origin headers match nothing.
	if h := ask(f.edge, apiv1.ListenerHTTP, "GET", "p.example.test", "/v/", "Origin", siteA, "Origin", siteB).Header(); h.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("two origins: %v", h)
	}
	n := o.count()
	for _, c := range [][]string{{"p.example.test", "Origin", siteA}, {"p.example.test", "Access-Control-Request-Method", "GET"},
		{"plain.example.test", "Origin", siteA, "Access-Control-Request-Method", "GET"}} {
		if w := ask(f.edge, apiv1.ListenerHTTP, "OPTIONS", c[0], "/v/x", c[1:]...); w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("%v: %d %v", c, w.Code, w.Header())
		}
	}
	if o.count() != n {
		t.Error("an OPTIONS request reached the origin")
	}
	// The gates come first; the refusal is readable for the script.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Node.Delivery = apiv1.DeliveryHeld })
	if w := ask(f.edge, apiv1.ListenerHTTP, "OPTIONS", "p.example.test", "/v/x", "Origin", siteA, "Access-Control-Request-Method", "GET"); w.Code != 503 || w.Header().Get("Access-Control-Allow-Origin") != siteA {
		t.Errorf("held: %d %v", w.Code, w.Header())
	}
	if o.count() != n || n != 1 {
		t.Errorf("%d origin requests, want the one GET", o.count())
	}
}

// TestCORSVaryOrigin: an origin that varies on Origin is cached once, and
// the entry is right for every site.
func TestCORSVaryOrigin(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			t.Error("the client's Origin was forwarded")
		}
		w.Header().Set("Vary", "Accept-Encoding, origin")
		w.Header().Set("Access-Control-Allow-Origin", "https://origin-says.example")
		w.Header().Set("Access-Control-Expose-Headers", "X-Secret")
		io.WriteString(w, "body")
	})
	sv := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL))
	sv.CORS = &apiv1.CORS{Origins: []string{siteA, siteB}}
	f := newProxyFixture(t, "", sv, proxyService(2, "plain.example.test", "/", policy(60), upstream("o", o.URL)))
	state := "MISS"
	for _, site := range []string{siteA, siteB, "https://evil.example", "null", "", siteA} {
		var hdr []string
		if site != "" {
			hdr = []string{"Origin", site}
		}
		want := site
		if site != siteA && site != siteB {
			want = ""
		}
		w := ask(f.edge, apiv1.ListenerHTTP, "GET", "p.example.test", "/x", hdr...)
		h := w.Header()
		if w.Body.String() != "body" || h.Get("X-Cache") != state || h.Get("Access-Control-Allow-Origin") != want || h.Get("Access-Control-Expose-Headers") != "" ||
			!slices.Equal(h.Values("Vary"), []string{"Accept-Encoding, origin"}) {
			t.Errorf("site %q: %v", site, h)
		}
		state = "HIT"
	}
	if o.count() != 1 {
		t.Errorf("%d origin requests, want 1", o.count())
	}
	// Without cors the origin's header passes as before.
	if h := ask(f.edge, apiv1.ListenerHTTP, "GET", "plain.example.test", "/x", "Origin", siteA).Header(); h.Get("Access-Control-Allow-Origin") != "https://origin-says.example" {
		t.Errorf("without cors: %v", h)
	}
	// freshness and fillShareable agree, also with Origin as a key header.
	for _, vary := range []string{"Origin", "ORIGIN, accept-encoding", "User-Agent", "*"} {
		h := http.Header{"Vary": {vary}}
		pol := policy(600)
		_, stored := freshness(pol, h, t0)
		shared := fillShareable(pol, &cacheMeta{FreshTill: t0.Add(secs(600))}, &fillInfo{shared: true, header: h}, t0, 1, 0) == ""
		if want := vary != "*" && vary != "User-Agent"; stored != want || shared != want {
			t.Errorf("Vary %q: stored %v, shared %v", vary, stored, shared)
		}
	}
}

func TestAddVary(t *testing.T) {
	for _, c := range [][2]string{{"", "Origin"}, {"origin", "origin"}, {"*", "*"}, {"Accept, ORIGIN", "Accept, ORIGIN"}, {"X-Origin", "X-Origin|Origin"}} {
		h := http.Header{}
		if c[0] != "" {
			h.Set("Vary", c[0])
		}
		addVary(h, "Origin")
		if got := strings.Join(h.Values("Vary"), "|"); got != c[1] {
			t.Errorf("%q: %q", c[0], got)
		}
	}
}

func TestPreviewCORSZone(t *testing.T) {
	f := newRolloutFixture(t, 1)
	f.pub.opts.BuiltFeatures = apiv1.EdgeFeatureList
	spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	sv, err := f.pub.CreateService(f.ctx, f.owner, spec)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool, origins ...string) {
		t.Helper()
		r := spec
		r.CORS = &apiv1.CORS{Origins: origins}
		p := find(f.preview(f.draft(sv.ID, r)), "cors_zone")
		if (p != nil) != want || want && (p.Severity != apiv1.SeverityWarning || p.Field != "cors.origins" || !strings.Contains(p.Message, "dl.example.test") || p.Details["zone_id"] == "") {
			t.Errorf("origins %v: %+v", origins, p)
		}
	}
	check(false, siteA)
	zone := vid(apiv1.PrefixZone, 1)
	f.put(apiv1.ResourceZone, zone, apiv1.ZoneRoute{ID: zone, ServiceID: sv.ID, SiteID: vid(apiv1.PrefixSite, 1), Hostname: "dl.example.test"})
	check(true, siteA)
	check(false, "*")
}

func BenchmarkCORSHeaders(b *testing.B) {
	p := newCORSPlan(&apiv1.CORS{Origins: []string{siteB, siteA}})
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Origin", siteA)
	b.ReportAllocs()
	for b.Loop() {
		p.apply(http.Header{}, r)
	}
}

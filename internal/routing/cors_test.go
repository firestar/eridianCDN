package routing

import (
	"net/http/httptest"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestLookupCORS: a lookup answers preflights itself and puts the CORS
// headers on every answer of a route with cors, on others none.
func TestLookupCORS(t *testing.T) {
	const site, base = "https://app.example", "http://sfo.cdn.mysite.com/share/test/"
	w := newWorld(t, false, func(ca *testCA, lid string) []*testEdge {
		e := newEdge(t, ca, "e1", siteSFO, lid)
		e.write("a.txt")
		return []*testEdge{e}
	})
	w.waitReady()
	w.waitStatus(307, base+"a.txt")
	do := func(method, url string, hdr ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, url, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		rec := httptest.NewRecorder()
		w.lookup.Handler().ServeHTTP(rec, r)
		return rec
	}
	preflight := []string{"Origin", site, "Access-Control-Request-Method", "GET", "Access-Control-Request-Headers", "range"}
	if r := do("OPTIONS", base+"a.txt", preflight...); r.Code != 405 || r.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("without cors: %d %v", r.Code, r.Header())
	}
	for _, c := range []struct{ origins, origin, allow, vary string }{
		{"*", site, "*", ""}, {"*", "null", "*", ""}, {site, site, site, "Origin"}, {site, "null", "", "Origin"}, {site, "https://evil.example", "", "Origin"},
	} {
		w.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Routes[0].CORS = &apiv1.CORS{Origins: []string{c.origins}, AllowHeaders: []string{"Range"}, ExposeHeaders: []string{"Content-Range"}}
		})
		p := append([]string{"Origin", c.origin}, preflight[2:]...)
		r := do("OPTIONS", base+"a.txt", p...)
		h := r.Header()
		methods, headers, age := "", "", ""
		if c.allow != "" {
			methods, headers, age = "GET, HEAD", "Range", "600"
		}
		if r.Code != 204 || r.Body.Len() != 0 || h.Get("Location") != "" || h.Get("Access-Control-Allow-Origin") != c.allow || h.Get("Vary") != c.vary ||
			h.Get("Access-Control-Allow-Methods") != methods || h.Get("Access-Control-Allow-Headers") != headers || h.Get("Access-Control-Max-Age") != age {
			t.Errorf("%+v preflight: %d %v", c, r.Code, h)
		}
		for path, code := range map[string]int{"a.txt": 307, "missing": 404} {
			r := do("GET", base+path, "Origin", c.origin)
			h := r.Header()
			if r.Code != code || h.Get("Access-Control-Allow-Origin") != c.allow || h.Get("Vary") != c.vary || h.Get("Cache-Control") != "no-store" || h.Get("Access-Control-Allow-Methods") != "" ||
				(h.Get("Access-Control-Expose-Headers") != "") != (c.allow != "") {
				t.Errorf("%+v GET %s: %d %v", c, path, r.Code, h)
			}
		}
		if r := do("OPTIONS", base+"a.txt", "Origin", c.origin); r.Code != 405 {
			t.Errorf("OPTIONS without a requested method: %d", r.Code)
		}
	}
}

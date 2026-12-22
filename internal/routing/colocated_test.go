package routing

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestColocatedSendsZoneHostsToLookup: on a node running lookup and edge,
// the edge listeners hand the lookup's zone hostnames (any port, any
// case) to the lookup and every other host to the edge. Without a
// registered lookup, or with a nil Colocated, everything is the edge's.
func TestColocatedSendsZoneHostsToLookup(t *testing.T) {
	snap := &fakeSnap{}
	snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Routes = []apiv1.NodeRoute{{Hostname: "eu.cdn.example.com"}}
	})
	edge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	get := func(h http.Handler, host string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/a.png", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	var none *Colocated
	if w := get(none.Wrap(apiv1.ListenerHTTP, edge), "eu.cdn.example.com"); w.Code != http.StatusTeapot {
		t.Fatalf("nil colocated: %d", w.Code)
	}
	c := &Colocated{}
	h := c.Wrap(apiv1.ListenerHTTP, edge)
	if w := get(h, "eu.cdn.example.com"); w.Code != http.StatusTeapot {
		t.Fatalf("before Set: %d", w.Code)
	}
	l := &Lookup{Snapshots: snap}
	c.Set(l)
	// The lookup has not started: it answers 503 "starting" itself.
	for _, host := range []string{"eu.cdn.example.com", "EU.cdn.example.com:443", "eu.cdn.example.com:80"} {
		w := get(h, host)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "lookup is starting") {
			t.Fatalf("%s: %d %s", host, w.Code, w.Body.String())
		}
	}
	for _, host := range []string{"cloud-01.cdn.example.com", "files.example.com", "cdn.example.com"} {
		if w := get(h, host); w.Code != http.StatusTeapot {
			t.Fatalf("%s went to the lookup: %d", host, w.Code)
		}
	}
}

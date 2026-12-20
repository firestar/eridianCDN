package routing

import (
	"net/http"
	"testing"
)

// TestProbeHeadersCache: a route test reports the edge cache state of
// proxy services (X-Cache, Age; card PG4) and still drops unlisted headers.
func TestProbeHeadersCache(t *testing.T) {
	h := http.Header{}
	h.Set("X-Cache", "HIT")
	h.Set("Age", "42")
	h.Set("Content-Type", "text/css")
	h.Set("Set-Cookie", "a=b")
	got := pickHeaders(h)
	if got["X-Cache"] != "HIT" || got["Age"] != "42" || got["Content-Type"] != "text/css" {
		t.Fatalf("headers: %v", got)
	}
	if _, ok := got["Set-Cookie"]; ok {
		t.Fatalf("unlisted header reported: %v", got)
	}
}

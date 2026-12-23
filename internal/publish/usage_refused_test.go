package publish

import (
	"io"
	"net/http"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestRefusedRequestsAreNoUsage: whoever has no right to the content must
// not be able to use up the customer's quota.
func TestRefusedRequestsAreNoUsage(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "content") })
	const host = "s.example.test"
	sv := proxyService(1, host, "/media/", policy(60), upstream("o", o.URL))
	sv.EdgeFeatures = signing(keyID1)
	sv.CORS = &apiv1.CORS{Origins: []string{"https://app.example.com"}}
	f := newProxyFixture(t, "", sv)
	keys := &keyring{m: map[string][]byte{keyID1: signKey1}}
	f.edge.Keys = keys
	usage := func() (requests, bytes uint64) {
		for _, u := range f.edge.Usage() {
			requests, bytes = requests+u.Requests, bytes+u.Bytes
		}
		return requests, bytes
	}
	good := link(sv.ServiceID, "/media/a", "", signKey1)
	none := func(what string, want int, r resp) {
		t.Helper()
		if n, b := usage(); r.code != want || n != 0 || b != 0 {
			t.Errorf("%s: %d, want %d; %d requests and %d bytes counted", what, r.code, want, n, b)
		}
	}
	none("unsigned", 403, f.do("GET", host, "/media/a"))
	none("wrong signature", 403, f.do("GET", host, link(sv.ServiceID, "/media/a", "", signKey2)))
	none("encoded slash", 403, rawPath(t, f.srv, host, below(good, "/media/a%2Fb")))
	none("dot segment", 403, rawPath(t, f.srv, host, below(good, "/media/..;/b")))
	none("method", 405, f.do("POST", host, good))
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].GuardedPrefixes = []string{"/media/private/"} })
	none("guarded path", 403, f.do("GET", host, "/media/private/x"))
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[0].Access = &apiv1.AccessRules{DenyIPs: []string{"127.0.0.0/8"}}
	})
	none("denied address", 403, f.do("GET", host, good))
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[0].Access, s.Services[0].EdgeFeatures.SignedURLs = nil, signing(keyID1, keyID2).SignedURLs
	})
	none("a key is not here yet", 503, f.do("GET", host, link(sv.ServiceID, "/media/a", "", signKey2)))

	counted := func(want uint64, what string, code int, r resp) {
		t.Helper()
		if n, b := usage(); r.code != code || n != want || b == 0 {
			t.Errorf("%s: %d; %d requests and %d bytes counted", what, r.code, n, b)
		}
	}
	counted(1, "miss", 200, f.do("GET", host, good))
	counted(2, "hit", 200, f.do("GET", host, good))
	counted(3, "prefix redirect", 308, rawPath(t, f.srv, host, "/media"))
	counted(4, "preflight", 204, f.do("OPTIONS", host, good, "Origin", "https://app.example.com", "Access-Control-Request-Method", "GET"))
	before, _ := usage()
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[0].RateLimit = &apiv1.RateLimit{Requests: 1, WindowSeconds: 60}
	})
	limited := 0
	for range 5 {
		if r := f.do("GET", host, good); r.code == 429 {
			limited++
		}
	}
	if n, _ := usage(); limited == 0 || n != before+uint64(5-limited) {
		t.Errorf("rate limit: %d of 5 refused, %d counted", limited, n-before)
	}
}

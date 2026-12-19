package publish

import (
	"encoding/json"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// TestEdgeSuspensionAndUsage: a suspended customer's service is refused
// with 403 and its reason while another customer's service on the same
// edge keeps serving; only served requests are metered (requests and body
// bytes, per service); an edge that never learns of a suspension stops at
// the latest after the policy TTL without controller contact.
func TestEdgeSuspensionAndUsage(t *testing.T) {
	f := newFixture(t)
	custA, custB := id(apiv1.PrefixCustomer, 1), id(apiv1.PrefixCustomer, 2)
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[0].CustomerID, s.Services[1].CustomerID = custA, custB
	})
	if r := f.do("GET", "b.example.test", "/files/data.bin"); r.code != 200 {
		t.Fatalf("before: %+v", r)
	}
	f.do("GET", "b.example.test", "/files/data.bin", "Range", "bytes=0-3")
	f.do("HEAD", "b.example.test", "/files/data.bin")
	f.do("GET", "b.example.test", "/files/missing")
	f.do("GET", "a.example.test", "/docs/guide.txt")

	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[1].Suspended = apiv1.SuspendedOverQuota })
	r := f.do("GET", "b.example.test", "/files/data.bin")
	var env apiv1.ErrorEnvelope
	if r.code != 403 || json.Unmarshal([]byte(r.body), &env) != nil || env.Error.Code != apiv1.CodePermissionDenied ||
		env.Error.Details["reason"] != string(apiv1.SuspendedOverQuota) || r.h.Get("Cache-Control") != "no-store" {
		t.Fatalf("suspended: %+v", r)
	}
	if r := f.do("GET", "b.example.test", "/files"); r.code != 403 {
		t.Fatalf("suspended prefix redirect: %+v", r)
	}
	if r := f.do("GET", "a.example.test", "/docs/guide.txt"); r.code != 200 {
		t.Fatalf("other customer on the same edge: %+v", r)
	}

	us := f.edge.Usage()
	if len(us) != 2 || us[0].ServiceID != id(apiv1.PrefixService, 1) || us[1].ServiceID != id(apiv1.PrefixService, 2) {
		t.Fatalf("usage: %+v", us)
	}
	// B: full GET (16 bytes), range (4), HEAD (0), 404 (error body) — the
	// suspended requests are not counted.
	if us[1].Requests != 4 || us[1].Bytes < 20 {
		t.Fatalf("b usage: %+v", us[1])
	}
	if us[0].Requests != 2 || us[0].Bytes != 2*uint64(len("guide")) {
		t.Fatalf("a usage: %+v", us[0])
	}

	// Resume: served again. A partitioned edge (no contact beyond the
	// policy TTL) stops on its own even without the suspension.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[1].Suspended = "" })
	if r := f.do("GET", "b.example.test", "/files/data.bin"); r.code != 200 {
		t.Fatalf("resumed: %+v", r)
	}
	f.now = t0.Add(301 * time.Second)
	if r := f.do("GET", "b.example.test", "/files/data.bin"); r.code != 503 {
		t.Fatalf("stale policy: %+v", r)
	}
}

package publish

import (
	"fmt"
	"net/http"
	"testing"

	apiv1 "meridian/api/v1"
)

// Edge telemetry (card 35): served requests, bytes, 5xx answers, latency
// and cache answers by X-Cache state, cumulative since process start.
func TestEdgeTelemetryCounters(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/down" {
			panic(http.ErrAbortHandler) // origin connection breaks
		}
		w.Header().Set("Cache-Control", "max-age=60")
		fmt.Fprint(w, "payload")
	})
	svc := proxyService(1, "t.example.test", "/", policy(60), upstream("o", o.URL))
	f := newProxyFixture(t, "", svc)
	f.expect(f.do("GET", "t.example.test", "/x"), 200, "payload", "MISS")
	f.expect(f.do("GET", "t.example.test", "/x"), 200, "payload", "HIT")
	if r := f.do("GET", "t.example.test", "/down"); r.code < 500 {
		t.Fatalf("broken origin answered %d", r.code)
	}
	ec, cc := f.edge.Telemetry()
	if ec.Requests != 3 || ec.Bytes < 14 || ec.Errors != 1 || ec.LatencyMicros == 0 {
		t.Fatalf("edge counters %+v", ec)
	}
	if cc == nil || cc.Hits != 1 || cc.Misses != 1 || cc.Entries != 1 || cc.Bytes == 0 {
		t.Fatalf("cache counters %+v", cc)
	}
	rep := apiv1.TelemetryReport{Edge: &ec, Cache: cc}
	if err := rep.Validate(); err != nil {
		t.Fatal(err)
	}
	// An edge without a proxy reports no cache section.
	if _, cc := (&Edge{}).Telemetry(); cc != nil {
		t.Fatalf("cache section without proxy: %+v", cc)
	}
}

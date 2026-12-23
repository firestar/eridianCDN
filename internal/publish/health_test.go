package publish

import (
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

type healthSim struct {
	t   *testing.T
	b   healthBook
	svc apiv1.NodeService
	now time.Time
}

func newHealthSim(t *testing.T, hc *apiv1.OriginHealthCheck) *healthSim {
	svc := proxyService(1, "h.example.test", "/", nil, upstream("p", "http://p"), upstream("b", "http://b"))
	svc.HealthCheck = hc
	return &healthSim{t: t, svc: svc, now: t0}
}

func (s *healthSim) note(n int, r checkResult) {
	for range n {
		s.b.record(&s.svc, s.svc.Endpoints[0], r, "x", s.now)
	}
}
func (s *healthSim) up() bool { return s.b.status(&s.svc)[0].Healthy }

// halfOpen lets one request per interval through to a down endpoint, each
// ending in r, until it is up, and returns how many it took.
func (s *healthSim) halfOpen(r checkResult) int {
	s.t.Helper()
	for n := 1; n <= 100; n++ {
		s.now = s.now.Add(11 * time.Second)
		if s.b.order(&s.svc, s.now)[0].Name != "p" {
			s.t.Fatal("no half-open request")
		}
		s.note(1, r)
		if s.up() {
			return n
		}
	}
	s.t.Fatal("never recovered")
	return 0
}

func TestHealthNoBodyAnswers(t *testing.T) {
	s := newHealthSim(t, nil)
	// Failures of different kinds far apart do not add up.
	s.note(1, checkBodyFailed)
	s.note(1, checkFailed)
	s.note(1000, checkNoBody)
	s.note(1, checkFailed)
	s.note(1000, checkNoBody)
	s.note(1, checkFailed)
	if !s.up() {
		t.Fatal("one cut body and spread timeouts took the endpoint down")
	}
	// Good no-body answers do not hide cut bodies.
	s.note(1, checkBodyFailed)
	s.note(10, checkNoBody)
	s.note(1, checkBodyFailed)
	if s.up() {
		t.Fatal("three cut bodies: still up")
	}
	// 304-only traffic brings it back.
	if n := s.halfOpen(checkNoBody); n != apiv1.DefaultHealthyThreshold {
		t.Fatalf("recovered after %d answers", n)
	}
	// It still cuts: down at the first cut body, and back more slowly each
	// time, up to 8 times healthy_threshold.
	for _, want := range []int{4, 8, 16, 16} {
		s.note(1, checkBodyFailed)
		if s.up() {
			t.Fatal("unproven endpoint stayed up after a cut body")
		}
		if n := s.halfOpen(checkNoBody); n != want {
			t.Fatalf("recovered after %d answers, want %d", n, want)
		}
	}
	// Whole bodies prove it: normal rules again.
	s.note(1, checkOK)
	s.note(2, checkBodyFailed)
	if !s.up() {
		t.Fatal("proven endpoint down after two cut bodies")
	}
	s.note(1, checkBodyFailed)
	if n := s.halfOpen(checkOK); n != apiv1.DefaultHealthyThreshold {
		t.Fatalf("whole bodies: recovered after %d", n)
	}
}

// With active probes only those (and whole bodies) bring back an endpoint
// that cut bodies.
func TestHealthNoBodyWithProbes(t *testing.T) {
	s := newHealthSim(t, &apiv1.OriginHealthCheck{Path: "healthz", IntervalSeconds: 5, TimeoutSeconds: 1, UnhealthyThreshold: 3, HealthyThreshold: 2})
	s.note(3, checkBodyFailed)
	s.note(10, checkNoBody)
	if s.up() {
		t.Fatal("304 answers overruled the probes")
	}
	s.note(2, checkProbeOK)
	if !s.up() {
		t.Fatal("probes did not bring it back")
	}
	s.note(1, checkBodyFailed)
	s.note(2, checkProbeOK)
	if s.up() {
		t.Fatal("an endpoint that still cuts bodies flaps with every two probes")
	}
	s.note(2, checkProbeOK)
	if !s.up() {
		t.Fatal("probes did not bring it back")
	}
}

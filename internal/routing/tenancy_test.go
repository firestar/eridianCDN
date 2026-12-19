package routing

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// TestLookupSuspension (card 19b): one lookup routes customer A
// (sfo.cdn.mysite.com/share/test/) and customer B (beta.cdn.mysite.com
// plus a catch-all "/" on A's host). Suspending a customer answers its
// routes with the edge's 403 envelope (permission_denied, details.reason,
// no-store, no Location), never falls through to B's catch-all on the
// same host, and leaves the other customer routing. Resume routes again;
// past policy_ttl_seconds without controller contact the lookup answers
// 503 for everyone.
func TestLookupSuspension(t *testing.T) {
	svcB := apiv1.NewID(apiv1.PrefixService)
	w := newWorld(t, false, func(ca *testCA, lid string) []*testEdge {
		e := newEdge(t, ca, "sfo-edge-01", siteSFO, lid)
		e.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Services = append(s.Services, apiv1.NodeService{ServiceID: svcB, ShareID: testShare,
				LookupNodeIDs: []string{lid}, EdgeHosts: []string{e.host}})
		})
		e.write("a.jpg")
		e.write("c.jpg")
		e.write("share/test/a.jpg") // B's catch-all would redirect A's URL if it fell through
		return []*testEdge{e}
	})
	w.snap.update(func(s *apiv1.ClusterSnapshot) {
		b := s.Routes[0]
		b.RouteID, b.ServiceID, b.Hostname = apiv1.NewID(apiv1.PrefixZone), svcB, "beta.cdn.mysite.com"
		c := b
		c.RouteID, c.Hostname, c.PathPrefix = apiv1.NewID(apiv1.PrefixZone), "sfo.cdn.mysite.com", "/"
		s.Routes = append(s.Routes, b, c)
	})
	w.waitReady()
	const (
		urlA     = "http://sfo.cdn.mysite.com/share/test/a.jpg"
		urlB     = "http://beta.cdn.mysite.com/share/test/a.jpg"
		urlBHost = "http://sfo.cdn.mysite.com/c.jpg" // B's catch-all on A's host
	)
	for _, u := range []string{urlA, urlB, urlBHost} {
		location(t, w.waitStatus(http.StatusTemporaryRedirect, u))
	}

	suspend := func(svc string, why apiv1.SuspensionReason) {
		w.snap.update(func(s *apiv1.ClusterSnapshot) {
			for i := range s.Routes {
				if svc == "" || s.Routes[i].ServiceID == svc {
					s.Routes[i].Suspended = why
				}
			}
		})
	}
	forbidden := func(method, u string, why apiv1.SuspensionReason) {
		t.Helper()
		rec := w.get(method, u)
		if rec.Code != http.StatusForbidden || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Location") != "" {
			t.Fatalf("%s %s: want 403 no-store without Location, got %d %v", method, u, rec.Code, rec.Header())
		}
		if method == http.MethodHead {
			return
		}
		var env apiv1.ErrorEnvelope
		if json.Unmarshal(rec.Body.Bytes(), &env) != nil || env.Error == nil || env.Error.Code != apiv1.CodePermissionDenied ||
			env.Error.Details["reason"] != string(why) {
			t.Fatalf("%s: envelope %s", u, rec.Body.String())
		}
	}

	// Operator suspension of A: A refused (no fall-through to B's
	// catch-all on the same host), B unaffected on both hosts.
	suspend(testService, apiv1.SuspendedByOperator)
	forbidden(http.MethodGet, urlA, apiv1.SuspendedByOperator)
	forbidden(http.MethodHead, urlA, apiv1.SuspendedByOperator)
	forbidden(http.MethodGet, "http://sfo.cdn.mysite.com/share/test/", apiv1.SuspendedByOperator)
	location(t, w.get("GET", urlB))
	location(t, w.get("GET", urlBHost))

	// Quota suspension of B instead: B refused with quota_exceeded, A resumes.
	suspend("", "")
	suspend(svcB, apiv1.SuspendedOverQuota)
	location(t, w.get("GET", urlA))
	forbidden(http.MethodGet, urlB, apiv1.SuspendedOverQuota)
	forbidden(http.MethodGet, urlBHost, apiv1.SuspendedOverQuota)

	// Resume: everything routes again.
	suspend("", "")
	for _, u := range []string{urlA, urlB, urlBHost} {
		location(t, w.get("GET", u))
	}

	// Partition: within policy_ttl_seconds (60s) the last snapshot still
	// routes; beyond it the lookup stops answering (503), and a suspended
	// customer stays refused.
	w.contact.Store(time.Now().Add(-50 * time.Second).UnixNano())
	location(t, w.get("GET", urlB))
	w.contact.Store(time.Now().Add(-2 * time.Minute).UnixNano())
	for _, u := range []string{urlA, urlB, urlBHost} {
		if rec := w.get("GET", u); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || rec.Header().Get("Location") != "" {
			t.Fatalf("partitioned %s: %d %v", u, rec.Code, rec.Header())
		}
	}
	suspend(testService, apiv1.SuspendedByOperator)
	forbidden(http.MethodGet, urlA, apiv1.SuspendedByOperator)
	if rec := w.get("GET", urlB); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("partitioned B: %d", rec.Code)
	}
}

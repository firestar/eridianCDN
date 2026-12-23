package publish

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestProxyBecomesUncacheable: when the origin answers an expired entry
// with an answer that may not be stored, the entry goes, range requests
// stop asking for the whole object, stale-if-error has nothing to serve
// and no older copy from the share or a peer brings it back.
func TestProxyBecomesUncacheable(t *testing.T) {
	for _, notModified := range []bool{false, true} {
		var nostore, down atomic.Bool
		o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
			if down.Load() {
				w.WriteHeader(503)
				return
			}
			w.Header().Set("Cache-Control", "max-age=100")
			if nostore.Load() {
				w.Header().Set("Cache-Control", "no-store")
			}
			w.Header().Set("ETag", `"v1"`)
			if nostore.Load() && !notModified {
				w.Header().Set("ETag", `"v2"`)
			}
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader("0123456789"))
		})
		svc := shareSvc(t.TempDir(), true, o.URL)
		svc.Cache.StaleIfErrorSeconds = 3600
		a, b := shareFixture(t, 1, svc), shareFixture(t, 2, svc)
		const host, path = "c.example.test", "/v/a.txt"
		a.expect(a.do("GET", host, path), 200, "0123456789", "MISS")
		shareIdle(t, a)
		// B refreshes the share copy later, so it outlives A's entry.
		b.advance(101 * time.Second)
		b.do("GET", host, path)
		shareIdle(t, b)
		key := cacheKey(&svc, "a.txt", "", http.Header{})
		if m := readMetaFile(t, svc.CacheShare.Path, key); !m.ExpiresAt.After(t0.Add(150 * time.Second)) {
			t.Fatalf("share copy not refreshed: %+v", m)
		}

		nostore.Store(true)
		a.advance(102 * time.Second)
		n := o.count()
		for range 5 {
			a.expect(a.do("GET", host, path, "Range", "bytes=2-3"), 206, "23", "BYPASS")
		}
		if got := o.count() - n; got > 6 {
			t.Errorf("304 %v: 5 range requests took %d origin requests, want at most 6", notModified, got)
		}
		a.expect(a.do("GET", host, path), 200, "0123456789", "BYPASS")
		if _, err := readShareMeta(svc.CacheShare.Path, key); err == nil {
			t.Errorf("304 %v: outdated share copy kept", notModified)
		}
		// A peer still offering its older copy.
		now := a.clock()
		cs := &CacheSync{Now: a.clock}
		ss := svc
		ss.Cache = syncPolicy()
		ann := apiv1.CacheAnnounce{ServiceID: svc.ServiceID, Key: cacheKey(&ss, "a.txt", "", nil), Path: path, ObjectPath: "a.txt", Size: 10,
			Header: http.Header{}, StoredAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Hour)}
		if d, why := cs.decide(a.proxy, &ss, &ann); d != apiv1.CacheAnnounceSkip {
			t.Errorf("older peer copy accepted: %s %s", d, why)
		}
		ann.StoredAt = now.Add(time.Second)
		if d, why := cs.decide(a.proxy, &ss, &ann); d != apiv1.CacheAnnouncePull {
			t.Errorf("newer peer copy refused: %s", why)
		}
		down.Store(true)
		if r := a.do("GET", host, path); r.code != 502 {
			t.Errorf("304 %v: origin down: %d %q %s", notModified, r.code, r.body, r.h.Get("X-Cache"))
		}
	}
}

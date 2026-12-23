package publish

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestProxyLargeObjectRanges: requests for objects over max_object_bytes
// get the origin's 206, 416 and 304 answers with If-Range honoured, and a
// known too large object is not downloaded into the cache again.
func TestProxyLargeObjectRanges(t *testing.T) {
	const host = "l.example.test"
	big := strings.Repeat("0123456789", 100000)
	var mu sync.Mutex
	body, etag, chunked := big, `"v1"`, false
	full := 0 // GETs without a range: whole downloads
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		b, e, c := body, etag, chunked
		if r.Method == http.MethodGet && r.Header.Get("Range") == "" && r.Header.Get("If-None-Match") == "" {
			full++
		}
		mu.Unlock()
		w.Header().Set("ETag", e)
		w.Header().Set("Cache-Control", "max-age=600")
		if c && r.Header.Get("Range") == "" && r.Header.Get("If-None-Match") != e {
			for ; len(b) > 0; b = b[min(len(b), 10000):] {
				if _, err := w.Write([]byte(b[:min(len(b), 10000)])); err != nil {
					return
				}
				w.(http.Flusher).Flush()
			}
			return
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(b))
	})
	for _, stream := range []bool{false, true} {
		pol := policy(60)
		pol.MaxObjectBytes = 100000
		f := newProxyFixture(t, "", proxyService(1, host, "/", pol, upstream("o", o.URL)))
		mu.Lock()
		body, etag, chunked, full = big, `"v1"`, stream, 0
		mu.Unlock()
		downloads := func() int { mu.Lock(); defer mu.Unlock(); return full }

		whole := func(r resp) {
			t.Helper()
			if r.code != 200 || r.body != big || r.h.Get("X-Cache") != "BYPASS" {
				t.Fatalf("%d, %d bytes, %v", r.code, len(r.body), r.h)
			}
		}

		r := f.do("GET", host, "/f", "Range", "bytes=500000-500009")
		if len(r.body) > 100 {
			t.Fatalf("asked for 10 bytes: %d with %d bytes", r.code, len(r.body))
		}
		f.expect(r, 206, "0123456789", "BYPASS")
		if r.h.Get("Content-Range") != "bytes 500000-500009/1000000" {
			t.Fatalf("Content-Range %q", r.h.Get("Content-Range"))
		}
		f.expect(f.do("GET", host, "/f", "Range", "bytes=-3"), 206, "789", "BYPASS")
		f.expect(f.do("GET", host, "/f", "Range", "bytes=2000000-"), 416, "", "BYPASS")
		f.expect(f.do("GET", host, "/f", "If-None-Match", `"v1"`), 304, "", "BYPASS")
		f.expect(f.do("GET", host, "/f", "Range", "bytes=5-6", "If-Range", `"v1"`), 206, "56", "BYPASS")
		whole(f.do("GET", host, "/f", "Range", "bytes=5-6", "If-Range", `"old"`))
		if n := downloads(); n != 1 {
			t.Errorf("chunked %v: %d whole downloads started, want 1", stream, n)
		}
		whole(f.do("GET", host, "/f"))
		// 304 on a cold large object, from its first request.
		f.expect(f.do("GET", host, "/cold", "If-None-Match", `W/"x", "v1"`), 304, "", "BYPASS")

		// The object shrinks: cached again once the edge can tell. A purge
		// always makes it look afresh.
		mu.Lock()
		body, etag, chunked = "small", `"v2"`, false
		mu.Unlock()
		if stream {
			f.snap.update(func(s *apiv1.ClusterSnapshot) {
				s.Services[0].PurgeSeq, s.Services[0].Purges = 1, []apiv1.NodePurge{{Seq: 1, Paths: []string{"/f"}}}
			})
		} else {
			f.expect(f.do("GET", host, "/f"), 200, "small", "BYPASS")
		}
		f.expect(f.do("GET", host, "/f"), 200, "small", "MISS")
		f.expect(f.do("GET", host, "/f", "Range", "bytes=1-2"), 206, "ma", "HIT")
	}
}

// TestProxyUncacheableRanges: ranges and conditions also hold for answers
// that may not be stored.
func TestProxyUncacheableRanges(t *testing.T) {
	const host = "n.example.test"
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Cache-Control", "no-store")
		http.ServeContent(w, r, "", t0, strings.NewReader("0123456789"))
	})
	f := newProxyFixture(t, "", proxyService(1, host, "/", policy(60), upstream("o", o.URL)))
	f.expect(f.do("GET", host, "/f", "Range", "bytes=2-3"), 206, "23", "BYPASS")
	f.expect(f.do("GET", host, "/f", "Range", "bytes=50-"), 416, "", "BYPASS")
	n := o.count()
	f.expect(f.do("GET", host, "/f", "If-None-Match", `"v1"`), 304, "", "BYPASS")
	f.expect(f.do("GET", host, "/f", "If-Modified-Since", t0.Format(http.TimeFormat)), 304, "", "BYPASS")
	f.expect(f.do("GET", host, "/f", "If-None-Match", `"v0"`), 200, "0123456789", "BYPASS")
	if o.count() != n+3 {
		t.Fatalf("conditional requests took %d origin requests, want 3", o.count()-n)
	}
}

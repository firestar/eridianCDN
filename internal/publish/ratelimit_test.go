package publish

import (
	"encoding/binary"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

func rule(t testing.TB, requests, window int) *rateRule {
	t.Helper()
	r, err := compileRate(&apiv1.NodeService{EdgeFeatures: apiv1.EdgeFeatures{RateLimit: &apiv1.RateLimit{Requests: requests, WindowSeconds: window}}})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// manualLimiter has a clock that only the test moves.
func manualLimiter() (*rateLimiter, *atomic.Int64) {
	now := &atomic.Int64{}
	return &rateLimiter{clock: func() time.Duration { return time.Duration(now.Load()) }}, now
}

func (l *rateLimiter) size() (n int) {
	for i := range l.shards {
		n += len(l.shards[i].buckets)
	}
	return n
}

func TestTokenBucket(t *testing.T) {
	a := netip.MustParseAddr(addrDE)
	for _, c := range []struct{ requests, window int }{{1, 1}, {1, 60}, {3, 10}, {7, 60}, {600, 60}, {1000000, 1}} {
		l, now := manualLimiter()
		r := rule(t, c.requests, c.window)
		n := min(c.requests, 5000)
		if n < c.requests { // the big one: start nearly empty
			l.take("s", a, r)
			s := &l.shards[0]
			for i := range l.shards {
				if len(l.shards[i].buckets) > 0 {
					s = &l.shards[i]
				}
			}
			s.lru.next.full = time.Duration(c.requests-n) * r.every
		}
		for i := range n {
			if w := l.take("s", a, r); w != 0 {
				t.Fatalf("%+v: request %d waits %v", c, i, w)
			}
		}
		w := l.take("s", a, r)
		if w <= 0 || w > r.every {
			t.Fatalf("%+v: request over the limit waits %v", c, w)
		}
		// Refusals cost nothing, and the time told is right.
		now.Add(int64(w) - 1)
		if got := l.take("s", a, r); got != 1 {
			t.Errorf("%+v: just before: %v", c, got)
		}
		now.Add(1)
		if got := l.take("s", a, r); got != 0 {
			t.Errorf("%+v: at the time told: %v", c, got)
		}
		if l.take("s", a, r) == 0 {
			t.Errorf("%+v: two for one token", c)
		}
		// Never more than the capacity, however long the pause.
		now.Add(int64(24 * time.Hour))
		served := 0
		for range min(c.requests, 5000) + 10 {
			if l.take("s", a, r) == 0 {
				served++
			}
		}
		if c.requests <= 5000 && served != c.requests {
			t.Errorf("%+v: %d served after a pause", c, served)
		}
	}
}

func TestRateKeys(t *testing.T) {
	l, _ := manualLimiter()
	r := rule(t, 1, 60)
	for _, c := range []struct {
		service, addr string
		served        bool
	}{
		{"s", "192.0.2.1", true}, {"s", "192.0.2.1", false}, {"s", "192.0.2.2", true}, {"other", "192.0.2.1", true},
		{"s", "2001:db8:0:1::1", true}, {"s", "2001:db8:0:1:ffff::2", false}, {"s", "2001:db8:0:2::1", true},
	} {
		if got := l.take(c.service, netip.MustParseAddr(c.addr), r) == 0; got != c.served {
			t.Errorf("%s %s: served %v", c.service, c.addr, got)
		}
	}
	if l.take("s", netip.Addr{}, r) != 0 || l.take("s", netip.Addr{}, r) == 0 {
		t.Error("unknown addresses must share one bucket")
	}
}

// TestLimitChanges: a changed limit applies to the buckets there are.
func TestLimitChanges(t *testing.T) {
	a := netip.MustParseAddr(addrDE)
	l, now := manualLimiter()
	slow := rule(t, 2, 60)
	l.take("s", a, slow)
	l.take("s", a, slow)
	if w := l.take("s", a, slow); w != 30*time.Second {
		t.Fatalf("wait %v", w)
	}
	// A shorter window: nobody waits for what the old one would have taken.
	if w := l.take("s", a, rule(t, 10, 1)); w != 100*time.Millisecond {
		t.Errorf("after the limit became wider: %v", w)
	}
	// A clock that runs backwards locks nobody out for longer than a window.
	now.Store(int64(-time.Hour))
	if w := l.take("s", a, slow); w > 30*time.Second {
		t.Errorf("after the clock went back: %v", w)
	}
}

// TestLimitChangeKeepsTheShare: what a client used of the old limit counts
// for the same share of the new one, in both directions, and changing back
// and forth gives no new burst.
func TestLimitChangeKeepsTheShare(t *testing.T) {
	a := netip.MustParseAddr(addrDE)
	served := func(l *rateLimiter, r *rateRule) (n int) {
		for n < 5000 && l.take("s", a, r) == 0 {
			n++
		}
		return n
	}
	for _, c := range []struct {
		was, now   [2]int
		used, left int
	}{
		{[2]int{60, 60}, [2]int{100, 1}, 10, 83}, // 1/6 used
		{[2]int{100, 1}, [2]int{60, 60}, 50, 30},
		{[2]int{100, 1}, [2]int{60, 60}, 1, 59},
		{[2]int{60, 60}, [2]int{600, 60}, 30, 300},
		{[2]int{600, 60}, [2]int{6, 60}, 0, 6},
		{[2]int{10, 10}, [2]int{10, 60}, 10, 0},
	} {
		l, _ := manualLimiter()
		was, now := rule(t, c.was[0], c.was[1]), rule(t, c.now[0], c.now[1])
		for range c.used {
			l.take("s", a, was)
		}
		if n := served(l, now); n != c.left {
			t.Errorf("%v to %v after %d requests: %d more, want %d", c.was, c.now, c.used, n, c.left)
		}
		if n := served(l, was) + served(l, now) + served(l, was); n != 0 {
			t.Errorf("%v to %v and back: %d more", c.was, c.now, n)
		}
	}
	// The largest values do not overflow.
	l, _ := manualLimiter()
	l.take("s", a, rule(t, 1, 60))
	if w := l.take("s", a, rule(t, 1000000, 60)); w <= 0 || w > time.Millisecond {
		t.Errorf("wait %v", w)
	}
}

func v6(n uint64) netip.Addr {
	var b [16]byte
	b[0] = 0x20
	binary.BigEndian.PutUint32(b[4:], uint32(n))
	return netip.AddrFrom16(b)
}

// TestBucketMemory: many addresses cannot use up memory, idle buckets go
// first, and a client that keeps sending keeps its bucket.
func TestBucketMemory(t *testing.T) {
	const limit = rateShards * maxShardBuckets
	l, now := manualLimiter()
	r := rule(t, 2, 60)
	busy := netip.MustParseAddr(addrDE)
	l.take("s", busy, r)
	l.take("s", busy, r)
	for i := range uint64(3 * limit) {
		l.take("s", v6(i), r)
		if i%1000 == 0 && l.take("s", busy, r) == 0 {
			t.Fatalf("the busy client's bucket was dropped after %d others", i)
		}
	}
	if n := l.size(); n > limit || n < limit*9/10 {
		t.Errorf("%d buckets, limit %d", n, limit)
	}
	for i := range l.shards {
		n := 0
		for b := l.shards[i].lru.next; b != &l.shards[i].lru; b = b.next {
			n++
		}
		if n != len(l.shards[i].buckets) {
			t.Fatalf("shard %d: %d in the list, %d in the map", i, n, len(l.shards[i].buckets))
		}
	}
	// All idle now: one new address per shard clears it.
	now.Add(int64(time.Hour))
	for i := range uint64(4000) {
		l.take("s", v6(1<<31+i), r)
	}
	if n := l.size(); n > 4000 {
		t.Errorf("%d buckets after an hour of silence", n)
	}
}

// TestBucketConcurrency: exactly the capacity is served, whoever asks.
func TestBucketConcurrency(t *testing.T) {
	l, _ := manualLimiter()
	r := rule(t, 500, 60)
	var served [4]atomic.Int64
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 1000 {
				k := i % len(served)
				if l.take("s", netip.AddrFrom4([4]byte{192, 0, 2, byte(k)}), r) == 0 {
					served[k].Add(1)
				}
				l.take("s", v6(uint64(i)), r)
			}
		}()
	}
	wg.Wait()
	for k := range served {
		if n := served[k].Load(); n != 500 {
			t.Errorf("client %d: %d served, want 500", k, n)
		}
	}
}

func TestEdgeRateLimit(t *testing.T) {
	f := newFixture(t)
	l, now := manualLimiter()
	f.edge.limits.clock = l.clock
	const host, path = "b.example.test", "/files/data.bin"
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[1].RateLimit = &apiv1.RateLimit{Requests: 4, WindowSeconds: 10}
	})
	etag := f.from(addrFR, "GET", host, path).h.Get("ETag")
	usage := func() (n uint64) {
		for _, u := range f.edge.Usage() {
			n += u.Requests
		}
		return n
	}
	before := usage()
	for i, c := range []struct {
		method string
		hdr    []string
		want   int
	}{{"GET", nil, 200}, {"HEAD", nil, 200}, {"GET", []string{"Range", "bytes=0-1"}, 206}, {"GET", []string{"If-None-Match", etag}, 304}} {
		if r := f.from(addrDE, c.method, host, path, c.hdr...); r.code != c.want {
			t.Fatalf("request %d: %d", i, r.code)
		}
	}
	limited := func(want string) {
		t.Helper()
		r := f.from(addrDE, "GET", host, path, "X-Forwarded-For", addrXX)
		if r.code != 429 || r.h.Get("Retry-After") != want || r.h.Get("Cache-Control") != "no-store" || !strings.Contains(r.body, `"code":"resource_exhausted"`) {
			t.Errorf("limited: %d, Retry-After %q (want %s) %s", r.code, r.h.Get("Retry-After"), want, r.body)
		}
	}
	limited("3") // 2.5 s, rounded up
	now.Add(int64(2 * time.Second))
	limited("1")
	if n := usage() - before; n != 4 {
		t.Errorf("%d requests counted as usage, want 4", n)
	}
	if r := f.from(addrFR, "GET", host, path); r.code != 200 {
		t.Errorf("another client: %d", r.code)
	}
	if r := f.from(addrDE, "GET", "a.example.test", "/"); r.code != 200 {
		t.Errorf("another service: %d", r.code)
	}
	// A new snapshot with the same limit gives no new tokens, nor does the
	// system clock.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[1].Revision++ })
	f.now = f.now.Add(time.Minute)
	limited("1")
	// Denied addresses do not take tokens of the ones next to them.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[1].Access = &apiv1.AccessRules{DenyIPs: []string{addrDE}} })
	if r := f.from(addrDE, "GET", host, path); !refused(r, reasonAddressDenied) {
		t.Errorf("access rules come first: %d", r.code)
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[1].Access, s.Services[1].RateLimit = nil, nil })
	if r := f.from(addrDE, "GET", host, path); r.code != 200 {
		t.Errorf("limit taken away: %d", r.code)
	}
}

func BenchmarkRateLimit(b *testing.B) {
	r := rule(b, 1000000, 1)
	b.Run("one client", func(b *testing.B) {
		var l rateLimiter
		a := netip.MustParseAddr(addrDE)
		b.ReportAllocs()
		for range b.N {
			l.take("s", a, r)
		}
	})
	b.Run("flood", func(b *testing.B) {
		var l rateLimiter
		slow := rule(b, 1, 60)
		b.ReportAllocs()
		for i := range b.N {
			l.take("s", v6(uint64(i)), slow)
		}
	})
	b.Run("parallel", func(b *testing.B) {
		var l rateLimiter
		var n atomic.Uint64
		b.RunParallel(func(pb *testing.PB) {
			a := v6(n.Add(1))
			for pb.Next() {
				l.take("s", a, r)
			}
		})
	})
}

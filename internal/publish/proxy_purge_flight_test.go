package publish

import (
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestPurgeDuringFill: requests made after a purge do not join the fill
// that began before it; they share one new fill, unrelated purges keep
// everyone on the first, and the old fill never replaces the new content.
func TestPurgeDuringFill(t *testing.T) {
	var mu sync.Mutex
	started := make(chan string, 8)
	release := map[string]chan struct{}{"v1": make(chan struct{}), "v2": make(chan struct{})}
	version := "v1"
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		v := version
		mu.Unlock()
		started <- v
		<-release[v]
		w.Header().Set("Cache-Control", "max-age=600")
		w.Header().Set("ETag", `"`+v+`"`)
		io.WriteString(w, v)
	})
	f := newProxyFixture(t, "", proxyService(1, "p.example.test", "/", policy(0), upstream("o", o.URL)))
	end := map[string]func(){}
	for v, c := range release {
		end[v] = sync.OnceFunc(func() { close(c) })
		defer end[v]()
	}
	ask := func(n int) chan resp {
		out := make(chan resp, n)
		for range n {
			go func() { out <- f.do("GET", "p.example.test", "/a") }()
		}
		return out
	}
	begun := func(want string) {
		t.Helper()
		select {
		case v := <-started:
			if v != want {
				t.Fatalf("origin request for %s, want %s", v, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no origin request for %s: the request joined the old fill", want)
		}
	}
	purge := func(seq uint64, path string) {
		f.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Services[0].PurgeSeq = seq
			s.Services[0].Purges = append(s.Services[0].Purges, apiv1.NodePurge{Seq: seq, Paths: []string{path}})
		})
	}
	first := ask(1)
	begun("v1")
	purge(1, "/other")
	joined := ask(3)
	waitFor(t, "requests to arrive", func() bool { return f.edge.InFlight() == 4 })
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	version = "v2"
	mu.Unlock()
	purge(2, "/a")
	late := ask(5)
	begun("v2")
	waitFor(t, "requests to arrive", func() bool { return f.edge.InFlight() == 9 })
	time.Sleep(50 * time.Millisecond)

	// The new fill ends first, then the old one.
	end["v2"]()
	for range 5 {
		if r := <-late; r.code != 200 || r.body != "v2" {
			t.Fatalf("after the purge: %d %q", r.code, r.body)
		}
	}
	end["v1"]()
	for range 4 {
		var r resp
		select {
		case r = <-first:
		case r = <-joined:
		}
		if r.code != 200 || (r.body != "v1" && r.body != "v2") || r.h.Get("Etag") != `"`+r.body+`"` {
			t.Fatalf("before the purge: %d %q %v", r.code, r.body, r.h)
		}
	}
	if o.count() != 2 {
		t.Fatalf("%d origin requests, want 2", o.count())
	}
	if r := f.do("GET", "p.example.test", "/a"); r.body != "v2" {
		t.Fatalf("old fill came back: %q", r.body)
	}
	f.proxy.fmu.Lock()
	defer f.proxy.fmu.Unlock()
	if len(f.proxy.flights) != 0 {
		t.Fatalf("%d flights left", len(f.proxy.flights))
	}
}

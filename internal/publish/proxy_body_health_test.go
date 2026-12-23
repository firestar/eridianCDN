package publish

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

func (f *pfix) health(svc, ep int) EndpointStatus {
	f.t.Helper()
	st := f.proxy.Status(&f.snap.snap)
	for _, s := range st {
		if s.ServiceID == f.snap.snap.Services[svc].ServiceID && s.Endpoint == f.snap.snap.Services[svc].Endpoints[ep].Name {
			return s
		}
	}
	f.t.Fatalf("no status for service %d endpoint %d", svc, ep)
	return EndpointStatus{}
}

// cut sends GET and reports whether the client saw the answer break off.
func (f *pfix) cut(host, path string) bool {
	f.t.Helper()
	req, _ := http.NewRequest("GET", f.srv.URL+path, nil)
	req.Host = host
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return true
	}
	defer res.Body.Close()
	_, err = io.ReadAll(res.Body)
	return err != nil
}

// TestProxyBodyFailuresFailOver: a cacheable body the origin cuts is
// fetched from the next endpoint, and the endpoint cutting every body is
// marked down after unhealthy_threshold failures.
func TestProxyBodyFailuresFailOver(t *testing.T) {
	for _, length := range []bool{true, false} {
		hdr := []string{"Cache-Control", "max-age=60"}
		if length {
			hdr = append(hdr, "Content-Length", "5000")
		}
		primary := newOrigin(t, cutting(1000, hdr...))
		backup := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "max-age=60")
			io.WriteString(w, "backup")
		})
		f := newProxyFixture(t, "", proxyService(1, "c.example.test", "/", policy(60), upstream("primary", primary.URL), upstream("backup", backup.URL)))
		for _, p := range []string{"/1", "/2", "/3", "/4", "/5"} {
			f.expect(f.do("GET", "c.example.test", p), 200, "backup", "MISS")
		}
		if primary.count() != 3 || backup.count() != 5 {
			t.Fatalf("primary %d requests, backup %d; want 3 and 5", primary.count(), backup.count())
		}
		if st := f.health(0, 0); st.Healthy || !strings.HasPrefix(st.LastError, "body: ") {
			t.Fatalf("status %+v", st)
		}
	}
}

// TestProxyPassthroughBodyHealth: uncached streams count too. HEAD, 304
// and probe answers say nothing about bodies: they do not hide body
// failures. A client that leaves is nobody's failure.
func TestProxyPassthroughBodyHealth(t *testing.T) {
	good := func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }
	cut := cutting(1000)
	primary := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz" || r.Method == http.MethodHead:
			w.WriteHeader(200)
		case r.Header.Get("If-None-Match") != "":
			w.WriteHeader(304)
		default:
			cut(w, r)
		}
	})
	backup := newOrigin(t, good)
	svc := proxyService(1, "d.example.test", "/", nil, upstream("primary", primary.URL), upstream("backup", backup.URL))
	svc.HealthCheck = &apiv1.OriginHealthCheck{Path: "healthz", IntervalSeconds: 5, TimeoutSeconds: 2, UnhealthyThreshold: 3, HealthyThreshold: 2}
	f := newProxyFixture(t, "", svc)
	var last time.Time
	probe := func() {
		f.advance(6 * time.Second)
		f.proxy.tick(t.Context(), &f.snap.snap, &last, map[string]uint64{})
		f.proxy.bg.Wait()
	}
	for i := range 3 {
		if !f.cut("d.example.test", "/x") {
			t.Fatalf("request %d: cut body looked complete", i)
		}
		if i < 2 {
			f.do("HEAD", "d.example.test", "/x")
			f.do("GET", "d.example.test", "/x", "If-None-Match", `"v"`)
			probe()
		}
	}
	if st := f.health(0, 0); st.Healthy {
		t.Fatalf("cutting endpoint healthy: %+v", st)
	}
	f.expect(f.do("GET", "d.example.test", "/x"), 200, "ok", "BYPASS")
	// Probes bring a down endpoint back, as configured.
	probe()
	probe()
	if st := f.health(0, 0); !st.Healthy || st.Failures != 0 {
		t.Fatalf("probes did not recover the endpoint: %+v", st)
	}

	// A probe whose body breaks off is a failed probe.
	primary.set(cut)
	for range 3 {
		probe()
	}
	if st := f.health(0, 0); st.Healthy {
		t.Fatal("probes with cut bodies kept the endpoint healthy")
	}
}

func TestProxyClientLeavingIsNoFailure(t *testing.T) {
	gone := make(chan struct{}, 8)
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		for r.Context().Err() == nil {
			if _, err := io.WriteString(w, strings.Repeat("x", 32<<10)); err != nil {
				break
			}
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
		gone <- struct{}{}
	})
	f := newProxyFixture(t, "", proxyService(1, "a.example.test", "/", policy(60), upstream("o", o.URL)),
		proxyService(2, "b.example.test", "/", nil, upstream("o", o.URL)))
	for i, host := range []string{"a.example.test", "b.example.test"} {
		for range 4 {
			ctx, cancel := context.WithCancel(t.Context())
			req, _ := http.NewRequestWithContext(ctx, "GET", f.srv.URL+"/x", nil)
			req.Host = host
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			io.CopyN(io.Discard, res.Body, 1000)
			cancel()
			res.Body.Close()
			select {
			case <-gone:
			case <-time.After(5 * time.Second):
				t.Fatal("origin download went on without the client")
			}
		}
		waitFor(t, "requests to end", func() bool { return f.edge.InFlight() == 0 })
		if st := f.health(i, 0); !st.Healthy || st.Failures != 0 {
			t.Fatalf("%s: client disconnects counted: %+v", host, st)
		}
	}
}

// TestProxyStalledFill: a fill gives up an endpoint that stops sending and
// asks the next one; without one the client gets a 504.
func TestProxyStalledFill(t *testing.T) {
	stalled := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "5000")
		io.WriteString(w, "start")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	slow := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		for range 8 {
			io.WriteString(w, "x")
			w.(http.Flusher).Flush()
			time.Sleep(200 * time.Millisecond)
		}
	})
	ep := upstream("stalled", stalled.URL)
	ep.TimeoutSeconds = 1
	next := upstream("slow", slow.URL)
	next.TimeoutSeconds = 1
	f := newProxyFixture(t, "", proxyService(1, "a.example.test", "/", policy(60), ep, next), proxyService(2, "b.example.test", "/", policy(60), ep))
	f.proxy.minBodyIdle = time.Millisecond // the endpoint timeout decides
	start := time.Now()
	f.expect(f.do("GET", "a.example.test", "/x"), 200, "xxxxxxxx", "MISS")
	if d := time.Since(start); d > 8*time.Second {
		t.Fatalf("took %s", d)
	}
	if st := f.health(0, 0); st.Failures != 1 || !strings.Contains(st.LastError, "no data") {
		t.Fatalf("%+v", st)
	}
	if r := f.do("GET", "b.example.test", "/x"); r.code != 504 {
		t.Fatalf("stalled without a backup: %d", r.code)
	}
}

// TestProxyStalledStream: an uncached stream the origin stops sending is
// aborted after relayIdle; a client reading slowly is not.
func TestProxyStalledStream(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/big" {
			io.WriteString(w, strings.Repeat("x", 16<<20))
			return
		}
		if r.URL.Path == "/over" {
			w.Header().Set("Cache-Control", "max-age=60")
		}
		io.WriteString(w, strings.Repeat("x", 3000))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	pol := policy(60)
	pol.MaxObjectBytes = 2000
	f := newProxyFixture(t, "", proxyService(1, "a.example.test", "/", pol, upstream("o", o.URL)),
		proxyService(2, "b.example.test", "/", nil, upstream("o", o.URL)))
	f.proxy.relayIdle = 300 * time.Millisecond
	for _, u := range [][2]string{{"a.example.test", "/x"}, {"a.example.test", "/over"}, {"b.example.test", "/x"}} {
		done := make(chan bool, 1)
		go func() { done <- f.cut(u[0], u[1]) }()
		select {
		case cut := <-done:
			if !cut {
				t.Errorf("%v: stalled stream looked complete", u)
			}
		case <-time.After(5 * time.Second):
			o.CloseClientConnections()
			t.Fatalf("%v: held open by a stalled origin", u)
		}
	}
	waitFor(t, "requests to end", func() bool { return f.edge.InFlight() == 0 })
	for _, host := range []string{"a.example.test", "b.example.test"} {
		req, _ := http.NewRequest("GET", f.srv.URL+"/big", nil)
		req.Host = host
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second) // buffers are full: the edge waits for this client
		n, err := io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if n != 16<<20 || err != nil {
			t.Errorf("%s: slow client got %d bytes, %v", host, n, err)
		}
	}
}

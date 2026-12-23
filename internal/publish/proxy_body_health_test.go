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

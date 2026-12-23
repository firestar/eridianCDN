package publish

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

const negHost = "p.example.test"

// negativeService keeps 404 for 60 s and redirects for 600 s.
func negativeService(eps ...apiv1.OriginEndpoint) apiv1.NodeService {
	sv := proxyService(1, negHost, "/", policy(300), eps...)
	sv.Cache.Negative = &apiv1.NegativeCache{NotFoundTTLSeconds: 60, RedirectTTLSeconds: 600}
	return sv
}

// getAs asks f's edge like do, with any scheme and without following
// redirects.
func (f *pfix) getAs(scheme, host, path string) resp {
	r := httptest.NewRequest("GET", path, nil)
	r.Host = host
	kind := apiv1.ListenerHTTP
	if scheme == "https" {
		r.TLS, kind = &tls.ConnectionState{ServerName: host}, apiv1.ListenerHTTPS
	}
	w := httptest.NewRecorder()
	f.edge.Handler(kind).ServeHTTP(w, r)
	return resp{w.Code, w.Body.String(), w.Header()}
}

func TestNegativeCache(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/x-missing")
		w.Header().Set("X-Secret", "not relayed")
		w.WriteHeader(404)
		io.WriteString(w, "no "+r.URL.Path)
	})
	f := newProxyFixture(t, "", negativeService(upstream("o", o.URL)))
	f.expect(f.do("GET", negHost, "/a"), 404, "no /a", "BYPASS")
	f.advance(7 * time.Second)
	r := f.do("GET", negHost, "/a")
	f.expect(r, 404, "no /a", "HIT")
	if r.h.Get("Age") != "7" || r.h.Get("Content-Type") != "text/x-missing" || r.h.Get("X-Secret") != "" || r.h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %v", r.h)
	}
	if r = f.do("HEAD", negHost, "/a"); r.code != 404 || r.h.Get("X-Cache") != "HIT" || r.h.Get("Content-Length") != "5" {
		t.Errorf("HEAD: %d %v", r.code, r.h)
	}
	if o.count() != 1 {
		t.Fatalf("%d origin requests", o.count())
	}
	if cc := f.proxy.CacheCounters(); cc.Hits != 2 || cc.Entries != 0 {
		t.Errorf("counters %+v", cc)
	}
	f.advance(53 * time.Second) // 60 s old
	f.expect(f.do("GET", negHost, "/a"), 404, "no /a", "BYPASS")

	// A setting that is lowered or removed applies to what is stored.
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		c := *s.Services[0].Cache
		c.Negative = &apiv1.NegativeCache{NotFoundTTLSeconds: 5}
		s.Services[0].Cache = &c
	})
	f.expect(f.do("GET", negHost, "/a"), 404, "", "HIT")
	f.advance(5 * time.Second)
	f.expect(f.do("GET", negHost, "/a"), 404, "", "BYPASS")
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		c := *s.Services[0].Cache
		c.Negative = nil
		s.Services[0].Cache = &c
	})
	f.expect(f.do("GET", negHost, "/a"), 404, "", "BYPASS")
}

func TestNegativeStatusesAndOriginSay(t *testing.T) {
	type h = map[string]string
	for _, c := range []struct {
		name   string
		status int
		h      h
		keep   int // seconds; 0: not kept
	}{
		{"404", 404, nil, 60}, {"410", 410, nil, 60}, {"301", 301, h{"Location": "/n"}, 600}, {"308", 308, h{"Location": "/n"}, 600},
		{"302", 302, h{"Location": "/n"}, 0}, {"307", 307, h{"Location": "/n"}, 0}, {"403", 403, nil, 0}, {"401", 401, nil, 0}, {"400", 400, nil, 0},
		{"no-store", 404, h{"Cache-Control": "no-store"}, 0}, {"private", 301, h{"Cache-Control": "max-age=9, private"}, 0},
		{"no-cache", 404, h{"Cache-Control": "no-cache"}, 0}, {"max-age=0", 404, h{"Cache-Control": "max-age=0", "ETag": `"x"`}, 0},
		{"Set-Cookie", 404, h{"Set-Cookie": "a=b"}, 0}, {"Vary", 404, h{"Vary": "Accept-Language"}, 0}, {"Vary encoding", 404, h{"Vary": "Accept-Encoding"}, 60},
		{"shorter", 404, h{"Cache-Control": "max-age=10"}, 10}, {"longer", 404, h{"Cache-Control": "max-age=86400"}, 60},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
				for k, v := range c.h {
					w.Header().Set(k, v)
				}
				w.WriteHeader(c.status)
			})
			f := newProxyFixture(t, "", negativeService(upstream("o", o.URL)))
			ask := func(want string) {
				t.Helper()
				r := f.getAs("http", negHost, "/a")
				if r.code != c.status || r.h.Get("X-Cache") != want || r.h.Get("Location") != c.h["Location"] {
					t.Fatalf("%d %v, want %s", r.code, r.h, want)
				}
			}
			ask("BYPASS")
			if c.keep == 0 {
				ask("BYPASS")
				return
			}
			f.advance(time.Duration(c.keep)*time.Second - time.Millisecond)
			ask("HIT")
			f.advance(time.Millisecond)
			ask("BYPASS")
		})
	}
}

// TestNegativeKeyHasHostAndScheme: the origin builds Location from both.
func TestNegativeKeyHasHostAndScheme(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", r.Header.Get("X-Forwarded-Proto")+"://"+r.Header.Get("X-Forwarded-Host")+"/new")
		w.WriteHeader(301)
	})
	sv := negativeService(upstream("o", o.URL))
	sv.Domains, sv.Listeners = []string{negHost, "q.example.test"}, []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}
	f := newProxyFixture(t, "", sv)
	for _, state := range []string{"BYPASS", "HIT"} {
		for _, host := range sv.Domains {
			for _, scheme := range []string{"http", "https"} {
				r := f.getAs(scheme, host, "/a")
				if r.code != 301 || r.h.Get("X-Cache") != state || r.h.Get("Location") != scheme+"://"+host+"/new" {
					t.Errorf("%s %s %s: %d %v", state, scheme, host, r.code, r.h)
				}
			}
		}
	}
	if o.count() != 4 {
		t.Errorf("%d origin requests", o.count())
	}
	// A stored 200 replaces the entries of every host and scheme.
	o.set(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "now here") })
	f.advance(10 * time.Minute)
	f.expect(f.getAs("http", negHost, "/a"), 200, "now here", "MISS")
	if n := len(f.proxy.negative.byKey); n != 0 {
		t.Errorf("%d keys left", n)
	}
	f.expect(f.getAs("https", "q.example.test", "/a"), 200, "now here", "HIT")
}

func TestNegativePurge(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	sv := negativeService(upstream("o", o.URL))
	sv.IndexDocument = "index.html"
	f := newProxyFixture(t, "", sv)
	paths := []string{"/a", "/d/", "/d/index.html", "/d/x%20y", "/e/index.html", "/other"}
	seq := uint64(0)
	for _, c := range []struct {
		purge apiv1.NodePurge
		gone  string // paths fetched again
	}{
		{apiv1.NodePurge{Paths: []string{"/a"}}, "/a"},
		{apiv1.NodePurge{Paths: []string{"/a?x"}}, ""},
		{apiv1.NodePurge{Paths: []string{"/d/index.html"}}, "/d/ /d/index.html"}, // one entry, two names
		{apiv1.NodePurge{Paths: []string{"/e/"}}, "/e/index.html"},
		{apiv1.NodePurge{Paths: []string{"/d/x%20y"}}, "/d/x%20y"},
		{apiv1.NodePurge{Prefixes: []string{"/d/"}}, "/d/ /d/index.html /d/x%20y"},
		{apiv1.NodePurge{All: true}, strings.Join(paths, " ")},
	} {
		for _, p := range paths {
			f.do("GET", negHost, p)
		}
		seq++
		c.purge.Seq = seq
		f.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Services[0].PurgeSeq, s.Services[0].Purges = seq, append(s.Services[0].Purges, c.purge)
		})
		for _, p := range paths {
			before := o.count()
			f.do("GET", negHost, p)
			again := o.count() > before
			// The two names of the folder share an entry: the first asks.
			want := strings.Contains(" "+c.gone+" ", " "+p+" ") && p != "/d/index.html"
			if again != want {
				t.Errorf("purge %+v, %s: fetched again %v", c.purge, p, again)
			}
		}
	}
	// The floor of dropped purges, and a controller that went back.
	for _, edit := range []func(sv *apiv1.NodeService){
		func(sv *apiv1.NodeService) { sv.PurgeSeq, sv.PurgeFloor, sv.Purges = 50, 50, nil },
		func(sv *apiv1.NodeService) { sv.PurgeSeq, sv.PurgeFloor = 3, 0 },
	} {
		f.expect(f.do("GET", negHost, "/a"), 404, "", "HIT")
		f.snap.update(func(s *apiv1.ClusterSnapshot) { edit(&s.Services[0]) })
		f.expect(f.do("GET", negHost, "/a"), 404, "", "BYPASS")
	}
}

// TestNegativePurgeDuringFetch: a 404 asked for before a purge is not kept
// for requests after it, and those that waited for it do not ask again.
func TestNegativePurgeDuringFetch(t *testing.T) {
	started, release := make(chan struct{}, 9), make(chan struct{})
	end := sync.OnceFunc(func() { close(release) })
	defer end()
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		w.WriteHeader(404)
		io.WriteString(w, "old")
	})
	f := newProxyFixture(t, "", negativeService(upstream("o", o.URL)))
	answers := make(chan resp, 5)
	for range 5 {
		go func() { answers <- f.do("GET", negHost, "/a") }()
	}
	<-started
	waitFor(t, "requests to arrive", func() bool { return f.edge.InFlight() == 5 })
	time.Sleep(50 * time.Millisecond)
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[0].PurgeSeq, s.Services[0].Purges = 1, []apiv1.NodePurge{{Seq: 1, Paths: []string{"/a"}}}
	})
	end()
	hits := 0
	for range 5 {
		r := <-answers
		if r.code != 404 || r.body != "old" {
			t.Errorf("waiting request: %d %q", r.code, r.body)
		}
		if r.h.Get("X-Cache") == "HIT" {
			hits++
		}
	}
	if o.count() != 1 || hits != 4 {
		t.Errorf("%d origin requests, %d hits, want 1 and 4", o.count(), hits)
	}
	o.set(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "new") })
	f.expect(f.do("GET", negHost, "/a"), 200, "new", "MISS")
}

// TestNegativeReplacesExpiredObject: an object that is gone at the origin
// becomes a kept 404, and one that comes back replaces that.
func TestNegativeReplacesExpiredObject(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "v1") })
	f := newProxyFixture(t, "", negativeService(upstream("o", o.URL)))
	f.expect(f.do("GET", negHost, "/a"), 200, "v1", "MISS")
	o.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	f.expect(f.do("GET", negHost, "/a"), 200, "v1", "HIT") // the normal entry comes first
	f.advance(301 * time.Second)
	f.expect(f.do("GET", negHost, "/a"), 404, "", "BYPASS")
	f.expect(f.do("GET", negHost, "/a"), 404, "", "HIT")
	o.set(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "v2") })
	f.advance(61 * time.Second)
	f.expect(f.do("GET", negHost, "/a"), 200, "v2", "MISS")
	if f.proxy.negative.entries != 0 || f.proxy.negative.bytes != 0 {
		t.Errorf("%d entries, %d bytes left", f.proxy.negative.entries, f.proxy.negative.bytes)
	}
}

// TestNegativeReplacesExpiredWithRedirect: an object that became a permanent
// redirect is asked for once, not on every request. One whose redirect is
// not kept stays for stale_if_error.
func TestNegativeReplacesExpiredWithRedirect(t *testing.T) {
	for _, c := range []struct {
		status int
		kept   bool
	}{{301, true}, {308, true}, {302, false}} {
		o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "v1") })
		sv := negativeService(upstream("o", o.URL))
		sv.Cache.StaleIfErrorSeconds = 3600
		f := newProxyFixture(t, "", sv)
		f.expect(f.getAs("http", negHost, "/a"), 200, "v1", "MISS")
		o.set(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/b")
			w.WriteHeader(c.status)
		})
		f.advance(301 * time.Second)
		before := o.count()
		f.expect(f.getAs("http", negHost, "/a"), c.status, "", "BYPASS")
		for range 3 {
			r := f.getAs("http", negHost, "/a")
			if r.code != c.status || r.h.Get("Location") != "/b" || (r.h.Get("X-Cache") == "HIT") != c.kept {
				t.Errorf("%d: %d %v", c.status, r.code, r.h)
			}
		}
		if n := o.count() - before; (n == 1) != c.kept {
			t.Errorf("%d: %d origin requests", c.status, n)
		}
		o.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
		if r := f.getAs("http", negHost, "/a"); !c.kept && (r.code != 200 || r.h.Get("X-Cache") != "STALE") {
			t.Errorf("%d, then the origin fails: %d %v", c.status, r.code, r.h)
		}
	}
}
func TestNegativeBodies(t *testing.T) {
	big := strings.Repeat("x", negMaxBody+1)
	body := big
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("len") {
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		}
		w.WriteHeader(404)
		io.WriteString(w, body)
	})
	f := newProxyFixture(t, "", negativeService(upstream("o", o.URL)))
	for _, p := range []string{"/big", "/big?len"} {
		for range 2 {
			if r := f.do("GET", negHost, p); r.code != 404 || r.body != big || r.h.Get("X-Cache") != "BYPASS" {
				t.Errorf("%s: %d, %d bytes, %s", p, r.code, len(r.body), r.h.Get("X-Cache"))
			}
		}
	}
	body = big[1:]
	f.expect(f.do("GET", negHost, "/fits"), 404, body, "BYPASS")
	f.expect(f.do("GET", negHost, "/fits"), 404, body, "HIT")
	// An origin that breaks off: the client's answer breaks off, too, and
	// nothing is kept.
	o.set(func(w http.ResponseWriter, r *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack()
		io.WriteString(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 100\r\n\r\npart")
		c.Close()
	})
	res, err := http.DefaultClient.Do(func() *http.Request {
		r, _ := http.NewRequest("GET", f.srv.URL+"/cut", nil)
		r.Host = negHost
		return r
	}())
	if err == nil {
		b, rerr := io.ReadAll(bufio.NewReader(res.Body))
		res.Body.Close()
		if rerr == nil || string(b) != "part" {
			t.Errorf("broken body: %q %v", b, rerr)
		}
	}
	if len(f.proxy.negative.byKey) != 1 {
		t.Errorf("%d entries", len(f.proxy.negative.byKey))
	}
}

// TestNegativeObjectStorage: a missing key is kept, a refused one (which
// may be a wrong credential) is not, although clients see 404 for both.
func TestNegativeObjectStorage(t *testing.T) {
	status := 404
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, "<Error>bucket secret</Error>")
	})
	ep := apiv1.OriginEndpoint{Name: "s3", Kind: apiv1.EndpointObject, URL: o.URL, Bucket: "b", TimeoutSeconds: 2}
	f := newProxyFixture(t, "", negativeService(ep))
	r := f.do("GET", negHost, "/a")
	if r.code != 404 || strings.Contains(r.body, "secret") {
		t.Fatalf("%d %s", r.code, r.body)
	}
	f.expect(f.do("GET", negHost, "/a"), 404, r.body, "HIT")
	for _, status = range []int{403, 301, 410} {
		p := fmt.Sprintf("/s%d", status)
		f.do("GET", negHost, p)
		before := o.count()
		if f.do("GET", negHost, p); o.count() != before+1 {
			t.Errorf("%d was kept", status)
		}
	}
}

// TestNegativeLimits floods one service: it evicts only its own entries,
// nothing goes to disk and good entries stay.
func TestNegativeLimits(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/good") {
			io.WriteString(w, "good")
			return
		}
		w.WriteHeader(404)
	})
	a, b := negativeService(upstream("o", o.URL)), negativeService(upstream("o", o.URL))
	b.ServiceID, b.Domains = id(apiv1.PrefixService, 2), []string{"q.example.test"}
	dir := t.TempDir()
	f := newProxyFixture(t, dir, a, b)
	files := func() (n int) {
		filepath.WalkDir(dir, func(_ string, d os.DirEntry, _ error) error {
			if d != nil && !d.IsDir() {
				n++
			}
			return nil
		})
		return n
	}
	f.expect(f.getAs("http", negHost, "/good"), 200, "good", "MISS")
	f.getAs("http", "q.example.test", "/missing")
	f.getAs("http", negHost, "/hot")
	before, entries := files(), f.proxy.CacheCounters().Entries
	for i := range negMaxServiceEntries + 100 {
		f.getAs("http", negHost, fmt.Sprintf("/junk/%d?q=%d", i, i))
		if i%500 == 0 {
			f.expect(f.getAs("http", negHost, "/hot"), 404, "", "HIT") // used entries stay
		}
	}
	if files() != before || f.proxy.CacheCounters().Entries != entries {
		t.Errorf("the flood changed the disk: %d files, before %d", files(), before)
	}
	f.expect(f.getAs("http", negHost, "/good"), 200, "good", "HIT")
	f.expect(f.getAs("http", "q.example.test", "/missing"), 404, "", "HIT")
	f.expect(f.getAs("http", negHost, "/hot"), 404, "", "HIT")
	if n := f.proxy.negative.services[a.ServiceID].used.Len(); n != negMaxServiceEntries {
		t.Errorf("%d entries of the flooded service", n)
	}

	// Sweeps forget what expired and services that are gone.
	svcs := map[string]*apiv1.NodeService{b.ServiceID: &b}
	f.proxy.sweepNegative(svcs)
	if n := f.proxy.negative.entries; n != 1 {
		t.Errorf("%d entries after the service was removed", n)
	}
	f.advance(time.Minute)
	f.proxy.sweepNegative(svcs)
	if c := &f.proxy.negative; c.entries != 0 || c.bytes != 0 || len(c.byKey) != 0 || len(c.services) != 0 {
		t.Errorf("left after expiry: %d entries, %d bytes", c.entries, c.bytes)
	}
}

func TestNegativeEdgeLimits(t *testing.T) {
	var c negativeCache
	put := func(svc, n int, size int64) {
		c.put(&negEntry{key: negKey{key: fmt.Sprintf("%d/%d", svc, n)}, service: fmt.Sprint(svc), size: size})
	}
	check := func() {
		t.Helper()
		entries, bytes := 0, int64(0)
		for id, s := range c.services {
			sum := int64(0)
			for e := s.used.Front(); e != nil; e = e.Next() {
				sum += e.Value.(*negEntry).size
			}
			if s.used.Len() > negMaxServiceEntries || sum > negMaxServiceBytes || sum != s.bytes || s.used.Len() == 0 {
				t.Fatalf("service %s: %d entries, %d bytes, counted %d", id, s.used.Len(), sum, s.bytes)
			}
			entries, bytes = entries+s.used.Len(), bytes+sum
		}
		if entries != c.entries || bytes != c.bytes || len(c.byKey) != entries || entries > negMaxEntries || bytes > negMaxBytes {
			t.Fatalf("%d entries (counted %d, keys %d), %d bytes (counted %d)", entries, c.entries, len(c.byKey), bytes, c.bytes)
		}
	}
	// Many small ones of twelve services, then a small service.
	for svc := range 12 {
		for n := range negMaxServiceEntries + 5 {
			put(svc, n, 600)
		}
		check()
	}
	if c.entries != negMaxEntries {
		t.Errorf("%d entries", c.entries)
	}
	put(100, 1, 600)
	for n := range negMaxServiceEntries {
		put(3, 5000+n, 600)
	}
	if check(); c.services["100"] == nil {
		t.Error("a flood of one service evicted another's only entry")
	}
	// Large ones: the bytes limit.
	for svc := range 6 {
		for n := range 100 {
			put(svc, n, negMaxEntryBytes)
		}
		check()
	}
	if c.services["100"] == nil {
		t.Error("large entries evicted a small service")
	}
	c.drop("100/1")
	if check(); c.services["100"] != nil {
		t.Error("dropped entry still there")
	}
}

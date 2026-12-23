package publish

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	apiv1 "eridian/api/v1"
)

// raw sends the request target exactly as given.
func (f *pfix) raw(host, target string) resp {
	f.t.Helper()
	req, err := http.NewRequest("GET", f.srv.URL+target, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	req.Host = host
	if got := req.URL.RequestURI(); got != target {
		f.t.Fatalf("client would send %q, not %q", got, target)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{code: res.StatusCode, body: string(b), h: res.Header}
}

// TestProxyEncodedPaths: an encoded slash reaches an upstream as sent and
// has its own entry; other encodings of the same characters share one;
// nothing encoded escapes the service prefix or the origin's base path.
func TestProxyEncodedPaths(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=600")
		io.WriteString(w, r.URL.EscapedPath())
	})
	a := proxyService(1, "a.example.test", "/v/", policy(0), upstream("o", o.URL+"/base"))
	a.IndexDocument = "index.html"
	direct := proxyService(2, "d.example.test", "/", nil, upstream("o", o.URL))
	other := proxyService(3, "a.example.test", "/v/tenant/", policy(0), upstream("o", o.URL+"/other"))
	f := newProxyFixture(t, "", a, direct, other)
	const host = "a.example.test"

	f.expect(f.raw(host, "/v/enc%2Fslash.txt"), 200, "/base/enc%2Fslash.txt", "MISS")
	f.expect(f.raw(host, "/v/enc%2fslash.txt"), 200, "/base/enc%2Fslash.txt", "HIT")
	f.expect(f.raw(host, "/v/enc/slash.txt"), 200, "/base/enc/slash.txt", "MISS")
	f.expect(f.raw(host, "/v/enc%252Fslash.txt"), 200, "/base/enc%252Fslash.txt", "MISS")
	f.expect(f.raw("d.example.test", "/x%2Fy%20z"), 200, "/x%2Fy%20z", "BYPASS")
	// A name ending in an encoded slash is not a directory.
	f.expect(f.raw(host, "/v/dir%2F"), 200, "/base/dir%2F", "MISS")
	f.expect(f.raw(host, "/v/dir/"), 200, "/base/dir/index.html", "MISS")

	// Equivalent encodings share one entry.
	f.expect(f.raw(host, "/v/a%20b/~c.txt"), 200, "/base/a%20b/~c.txt", "MISS")
	for _, p := range []string{"/v/%61%20b/%7Ec.txt", "/v/%61%20%62/%7ec%2Etxt", "/%76/a%20b/~c.txt"} {
		f.expect(f.raw(host, p), 200, "/base/a%20b/~c.txt", "HIT")
	}

	// Refused before any origin request.
	n := o.count()
	for _, p := range []string{"/v/%2e%2e/secret", "/v/a/%2E%2E/%2e%2e/secret", "/v/a%2F..%2F..%2Fsecret", "/v/..%2Fsecret", "/v/a%2F%2e%2e",
		"/v/a%2F%2Fb", "/v/%2Fetc", "/v/a%5Cb", "/v/..%5Csecret", "/v/a%00b", "/v/a%01b", "/v/a%2F.%2Fb"} {
		if r := f.raw(host, p); r.code != 404 {
			t.Errorf("%s: %d %q", p, r.code, r.body)
		}
	}
	// Double encoding stays one literal name.
	if o.count() != n {
		t.Errorf("refused paths reached the origin %d times", o.count()-n)
	}
	f.expect(f.raw(host, "/v/%252e%252e/secret"), 200, "/base/%252e%252e/secret", "MISS")
	f.expect(f.raw(host, "/v/%252e%252e%252Fsecret"), 200, "/base/%252e%252e%252Fsecret", "MISS")
	// The path prefix, encoded or not, selects the same service.
	f.expect(f.raw(host, "/v/tenant/x"), 200, "/other/x", "MISS")
	f.expect(f.raw(host, "/v/tenant%2Fx"), 200, "/other/x", "HIT")

	// Purges: the path as sent or decoded, and prefixes.
	purge := uint64(0)
	for _, p := range []apiv1.NodePurge{{Paths: []string{"/v/enc%2Fslash.txt"}}, {Paths: []string{"/v/enc%2fslash.txt"}},
		{Paths: []string{"/v/enc/slash.txt"}}, {Prefixes: []string{"/v/enc/"}}, {Prefixes: []string{"/v/enc%2F"}}, {All: true}} {
		f.expect(f.raw(host, "/v/enc%2Fslash.txt"), 200, "", "HIT")
		purge++
		p.Seq = purge
		f.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Services[0].PurgeSeq, s.Services[0].Purges = purge, append(s.Services[0].Purges, p)
		})
		if r := f.raw(host, "/v/enc%2Fslash.txt"); r.h.Get("X-Cache") != "MISS" {
			t.Errorf("purge %+v: %s", p, r.h.Get("X-Cache"))
		}
		f.raw(host, "/v/enc/slash.txt")
	}
	f.raw(host, "/v/a%20b/~c.txt")
	purge++
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[0].PurgeSeq, s.Services[0].Purges = purge, append(s.Services[0].Purges, apiv1.NodePurge{Seq: purge, Paths: []string{"/v/a%20b/~c.txt"}})
	})
	f.expect(f.raw(host, "/v/a%20b/~c.txt"), 200, "", "MISS")
}

// TestCacheKeyStable: entries on disk from before encoded slashes were
// told apart hold what a plain slash fetches, and keep their keys.
func TestCacheKeyStable(t *testing.T) {
	svc := proxyService(1, "a.example.test", "/v/", policy(60), upstream("o", "http://127.0.0.1:1"))
	for target, want := range map[string]string{"/v/a%20b/c.txt": "a b/c.txt", "/v/a/b%252Fc": "a/b%2Fc", "/v/%61": "a"} {
		r := httptest.NewRequest("GET", target, nil)
		if got := objectPath(r.URL, r.URL.Path[len("/v/"):]); cacheKey(&svc, got, "", nil) != cacheKey(&svc, want, "", nil) {
			t.Errorf("%s keyed as %q, want %q", target, got, want)
		}
	}
}

// TestEncodedSlashObjectStorage: object keys have no encoded slash; both
// spellings are one key, one entry and one valid signature.
func TestEncodedSlashObjectStorage(t *testing.T) {
	s3 := &fakeS3{t: t, objects: map[string]string{"/public/v1/a/b c.txt": "object"}}
	srv := httptest.NewServer(s3)
	defer srv.Close()
	ep := apiv1.OriginEndpoint{Name: "s3", Kind: apiv1.EndpointObject, URL: srv.URL, Bucket: "public", Region: "eu-west-1", KeyPrefix: "v1", TimeoutSeconds: 2}
	mixed := proxyService(2, "m.example.test", "/", policy(60), ep, upstream("u", "http://127.0.0.1:1"))
	f := newProxyFixture(t, "", proxyService(1, "o.example.test", "/", policy(60), ep), mixed)
	f.expect(f.raw("o.example.test", "/a%2Fb%20c.txt"), 200, "object", "MISS")
	f.expect(f.raw("o.example.test", "/a/b%20c.txt"), 200, "object", "HIT")
	f.expect(f.raw("m.example.test", "/a%2Fb%20c.txt"), 200, "object", "MISS")
	for _, p := range s3.paths {
		if p != "/public/v1/a/b%20c.txt" {
			t.Errorf("object request %s", p)
		}
	}
}

// TestCacheSyncEncodedSlash: peers keep both spellings apart too.
func TestCacheSyncEncodedSlash(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=600")
		io.WriteString(w, r.URL.EscapedPath())
	})
	c := newSyncCluster(t, o.URL, 2)
	a, b := c.edges[0], c.edges[1]
	a.get(t, "/v/x%2Fy")
	waitFor(t, "the peer to store the fill", func() bool { return counters(b).SyncIn == 1 })
	if r := b.get(t, "/v/x%2Fy"); r.h.Get("X-Cache") != "HIT" || r.body != "/x%2Fy" {
		t.Fatalf("synced: %q %v", r.body, r.h)
	}
	if r := b.get(t, "/v/x/y"); r.h.Get("X-Cache") != "MISS" || r.body != "/x/y" {
		t.Fatalf("plain slash: %q %v", r.body, r.h)
	}
	if _, ok := shareFile(&c.svc, "/v/x"+slashMark+"y", "", nil); ok {
		t.Error("an encoded slash was mapped to a share file")
	}
}

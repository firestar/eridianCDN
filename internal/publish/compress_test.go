package publish

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"

	apiv1 "eridian/api/v1"
)

var gzipBr = apiv1.EdgeFeatures{Compression: &apiv1.Compression{Mode: apiv1.CompressionGzipBr}}

func encode(t testing.TB, coding, body string) string {
	t.Helper()
	var (
		b   bytes.Buffer
		enc encoders
	)
	w := enc.start(coding, &b)
	io.WriteString(w, body)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func decode(t testing.TB, coding, body string) string {
	t.Helper()
	var r io.Reader = strings.NewReader(body)
	switch coding {
	case codingGzip:
		zr, err := gzip.NewReader(r)
		if err != nil {
			t.Fatal(err)
		}
		r = zr
	case codingBrotli:
		r = brotli.NewReader(r)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("decode %s: %v", coding, err)
	}
	return string(b)
}

// page is text that compresses about as well as real pages.
func page(seed, size int) string {
	rnd := rand.New(rand.NewSource(int64(seed)))
	var b strings.Builder
	for b.Len() < size {
		fmt.Fprintf(&b, "<li class=\"item\"><a href=\"/p/%d\">Product %x</a> %d</li>\n", rnd.Intn(1000), rnd.Int63(), rnd.Intn(100))
	}
	return b.String()[:size]
}

// idle waits until the worker has nothing to do.
func (v *variantStore) idle(t testing.TB) {
	t.Helper()
	for end := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Millisecond) {
		v.mu.Lock()
		busy := v.running
		v.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the compression worker does not finish")
		}
	}
}

func cacheDir(t *testing.T) string { return filepath.Join(t.TempDir(), "edge", "cache") }

func newCompressFixture(t *testing.T, dir string, svcs ...apiv1.NodeService) *pfix {
	if dir == "" {
		dir = cacheDir(t)
	}
	f := newProxyFixture(t, dir, svcs...)
	t.Cleanup(f.proxy.variants.stop)
	if err := f.proxy.init(); err != nil {
		t.Fatal(err)
	}
	return f
}

// get asks without the Go client's own Accept-Encoding.
func (f *pfix) get(method, path, accept string, hdr ...string) resp {
	f.t.Helper()
	return fetch(f.t, f.srv, "p.example.test", method, path, accept, hdr...)
}

func fetch(t testing.TB, srv *httptest.Server, host, method, path, accept string, hdr ...string) resp {
	t.Helper()
	r, _ := http.NewRequest(method, srv.URL+path, nil)
	r.Host = host
	if accept != "" {
		r.Header.Set("Accept-Encoding", accept)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	tr := &http.Transport{DisableCompression: true, DisableKeepAlives: true}
	res, err := tr.RoundTrip(r)
	if err != nil {
		return resp{-1, err.Error(), http.Header{}} // broken off early
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return resp{-1, string(b), res.Header} // broken off
	}
	if res.ContentLength >= 0 && method == http.MethodGet && res.ContentLength != int64(len(b)) {
		t.Errorf("%s: length %d, got %d bytes", path, res.ContentLength, len(b))
	}
	return resp{res.StatusCode, string(b), res.Header}
}

func (r resp) coding() string { return r.h.Get("Content-Encoding") }

func TestNegotiate(t *testing.T) {
	for _, c := range []struct{ accept, br, gz string }{
		{"-", "", ""}, {"", "", ""}, {"gzip, deflate, br, zstd", "br", "gzip"}, {"gzip", "gzip", "gzip"}, {"GZIP", "gzip", "gzip"}, {"x-gzip", "gzip", "gzip"},
		{"br", "br", ""}, {"br;q=0.5, gzip;q=0.8", "gzip", "gzip"}, {"br;q=0.8,gzip;q=0.8", "br", "gzip"}, {"br;q=0, gzip", "gzip", "gzip"},
		{"gzip;q=0", "", ""}, {"*", "br", "gzip"}, {"*;q=0", "", ""}, {"*;q=0, gzip", "gzip", "gzip"}, {"*, br;q=0", "gzip", "gzip"},
		{"gzip;q=0.5, *;q=0.1", "gzip", "gzip"}, {"gzip;q=0.1, *;q=0.5", "br", ""}, {"identity", "", ""}, {"identity;q=0", "", ""}, {"identity;q=0, gzip", "gzip", "gzip"},
		{"identity, br;q=0.5, gzip;q=0.5", "", ""}, {"identity, br", "br", ""}, {"identity;q=0.5, gzip;q=0.5", "gzip", "gzip"}, {"zstd, deflate", "", ""},
		{"br ; q=1.000 , gzip; Q=0.9", "br", "gzip"}, {"br;q=0.001", "br", ""}, {"br;q=0.000", "", ""},
		// Unreadable or contradicting weights: not accepted.
		{"br;q=x, gzip", "gzip", "gzip"}, {"br;q=1.5", "", ""}, {"br;q=-1", "", ""}, {"br;q=0.5555", "", ""}, {"br;q=", "", ""}, {"br;level=3", "", ""}, {"br, br;q=0", "", ""}, {",,;q=1,", "", ""},
	} {
		var h []string
		if c.accept != "-" {
			h = []string{c.accept}
		}
		if got := (&compressionPlan{br: true}).negotiate(h); got != c.br {
			t.Errorf("gzip_br, %q: %q, want %q", c.accept, got, c.br)
		}
		if got := (&compressionPlan{}).negotiate(h); got != c.gz {
			t.Errorf("gzip, %q: %q, want %q", c.accept, got, c.gz)
		}
	}
	if got := (&compressionPlan{br: true}).negotiate([]string{"gzip;q=0.5", "br"}); got != "br" {
		t.Errorf("two header lines: %q", got)
	}
}

func TestCodedTag(t *testing.T) {
	for _, c := range [][2]string{{`"v1"`, `"v1-br"`}, {`W/"v1"`, `W/"v1-br"`}, {`""`, `"-br"`}} {
		if got := codedTag(c[0], "br", "id"); got != c[1] {
			t.Errorf("%s: %s, want %s", c[0], got, c[1])
		}
	}
	made := codedTag("", "br", "id")
	for _, bad := range []string{"v1", `"`, `W/"`, `v1"`} {
		if got := codedTag(bad, "br", "id"); got != made {
			t.Errorf("%s: %s, want %s", bad, got, made)
		}
	}
	if len(made) < 10 || made == codedTag("", "br", "id2") || made == codedTag("", "gzip", "id") || codedTag("", "br", "") != "" {
		t.Errorf("made tag %s", made)
	}
}

func TestCompressible(t *testing.T) {
	for _, s := range []string{"text/html; charset=utf-8", "TEXT/CSS", "application/javascript", "application/json", "application/manifest+json", "application/xml",
		"application/wasm", "application/ld+json", "image/svg+xml", "font/ttf", "font/otf"} {
		if !compressible(s) {
			t.Errorf("%s is not compressed", s)
		}
	}
	for _, s := range []string{"", "image/png", "video/mp4", "font/woff2", "application/octet-stream", "application/zip", "application/pdf"} {
		if compressible(s) {
			t.Errorf("%s is compressed", s)
		}
	}
}

func TestCompressedVariants(t *testing.T) {
	body := page(1, 40000)
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if !strings.HasPrefix(r.URL.Path, "/untagged") {
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Last-Modified", t0.Format(http.TimeFormat))
		}
		io.WriteString(w, body)
	})
	sv := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL))
	sv.EdgeFeatures = gzipBr
	f := newCompressFixture(t, "", sv)

	const chrome = "gzip, deflate, br, zstd"
	r := f.get("GET", "/a", chrome)
	if r.code != 200 || r.body != body || r.coding() != "" || r.h.Get("Vary") != "Accept-Encoding" || r.h.Get("ETag") != `"v1"` || r.h.Get("X-Cache") != "MISS" {
		t.Fatalf("first: %d %v", r.code, r.h)
	}
	if ae := o.header().Get("Accept-Encoding"); ae != "" {
		t.Errorf("a fill asks for %q", ae)
	}
	f.proxy.variants.idle(t)
	for coding, accept := range map[string]string{"br": chrome, "gzip": "gzip"} {
		if coding == "gzip" {
			if r := f.get("GET", "/a", accept); r.coding() != "" || r.body != body {
				t.Fatalf("no gzip variant yet: %v", r.h)
			}
			f.proxy.variants.idle(t)
		}
		tag := `"v1-` + coding + `"`
		r = f.get("GET", "/a", accept)
		if r.code != 200 || r.coding() != coding || r.h.Get("ETag") != tag || r.h.Get("Vary") != "Accept-Encoding" || r.h.Get("Accept-Ranges") != "none" ||
			r.h.Get("Content-Type") != "text/html" || r.h.Get("X-Cache") != "HIT" || r.h.Get("Content-Length") != strconv.Itoa(len(r.body)) || len(r.body) > len(body)/2 {
			t.Fatalf("%s: %d %v", coding, r.code, r.h)
		}
		if decode(t, coding, r.body) != body {
			t.Fatalf("%s: another body", coding)
		}
		h := f.get("HEAD", "/a", accept)
		for _, k := range []string{"Content-Length", "Content-Encoding", "ETag", "Vary", "Accept-Ranges", "Content-Type", "Last-Modified"} {
			if h.h.Get(k) != r.h.Get(k) {
				t.Errorf("HEAD %s %q, GET %q", k, h.h.Get(k), r.h.Get(k))
			}
		}
		// Its own tag, also weak or in a list, and nothing else.
		for inm, code := range map[string]int{tag: 304, "W/" + tag: 304, `"x", ` + tag: 304, "*": 304, `"v1"`: 200, `"v1-identity"`: 200} {
			if x := f.get("GET", "/a", accept, "If-None-Match", inm); x.code != code || (code == 304 && (x.body != "" || x.h.Get("ETag") != tag || x.h.Get("Vary") == "" || x.coding() != "")) {
				t.Errorf("%s, If-None-Match %s: %d %v", coding, inm, x.code, x.h)
			}
		}
		if x := f.get("GET", "/a", "", "If-None-Match", tag); x.code != 200 || x.body != body {
			t.Errorf("a plain client with the tag of %s: %d", coding, x.code)
		}
		if x := f.get("GET", "/a", accept, "If-Match", `"v1"`); x.code != 412 {
			t.Errorf("If-Match with the plain tag: %d", x.code)
		}
		// Ranges are of the plain body, also for a client that has a variant.
		if x := f.get("GET", "/a", accept, "Range", "bytes=100-199"); x.code != 206 || x.body != body[100:200] || x.coding() != "" || x.h.Get("ETag") != `"v1"` || x.h.Get("Vary") == "" {
			t.Errorf("range: %d %v", x.code, x.h)
		}
		if x := f.get("GET", "/a", accept, "Range", "bytes=100-199", "If-Range", tag); x.code != 200 || x.body != body || x.coding() != "" {
			t.Errorf("If-Range with a variant's tag: %d %v", x.code, x.h)
		}
		if x := f.get("GET", "/a", accept, "Range", "bytes=100-199", "If-Range", `"v1"`); x.code != 206 || x.body != body[100:200] {
			t.Errorf("If-Range with the plain tag: %d %v", x.code, x.h)
		}
	}
	// A body without a tag gets one from its identity.
	f.get("GET", "/untagged", "br")
	f.proxy.variants.idle(t)
	r = f.get("GET", "/untagged", "br")
	if tag := r.h.Get("ETag"); r.coding() != "br" || !strings.HasSuffix(tag, `-br"`) || f.get("GET", "/untagged", "br", "If-None-Match", tag).code != 304 {
		t.Errorf("untagged: %v", r.h)
	}
	if o.count() != 2 {
		t.Errorf("origin asked %d times", o.count())
	}
}

func TestNotCompressed(t *testing.T) {
	small, large, noise := page(1, variantMinSize-1), page(2, variantMaxSize+1), make([]byte, 20000)
	rand.New(rand.NewSource(1)).Read(noise)
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		b := page(3, 20000)
		switch r.URL.Path {
		case "/small":
			b = small
		case "/large":
			b = large
		case "/noise":
			b = string(noise)
		case "/png":
			w.Header().Set("Content-Type", "image/png")
		case "/no-transform":
			w.Header().Set("Cache-Control", "public, No-Transform")
		case "/missing":
			w.WriteHeader(404)
		}
		io.WriteString(w, b)
	})
	on, gz, off := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL)), proxyService(2, "gz.example.test", "/", policy(60), upstream("o", o.URL)),
		proxyService(3, "off.example.test", "/", policy(60), upstream("o", o.URL))
	on.EdgeFeatures = gzipBr
	gz.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzip}
	off.Compression = &apiv1.Compression{Mode: apiv1.CompressionOff}
	f := newCompressFixture(t, "", on, gz, off)
	twice := func(host, path, accept string) resp {
		fetch(t, f.srv, host, "GET", path, accept)
		f.proxy.variants.idle(t)
		return fetch(t, f.srv, host, "GET", path, accept)
	}
	for path, vary := range map[string]string{"/small": "Accept-Encoding", "/large": "Accept-Encoding", "/noise": "Accept-Encoding", "/no-transform": "Accept-Encoding", "/png": "", "/missing": "Accept-Encoding"} {
		if r := twice("p.example.test", path, "br"); r.coding() != "" || r.h.Get("Vary") != vary {
			t.Errorf("%s: %v", path, r.h)
		}
	}
	if n := len(f.proxy.variants.useless); n != 1 {
		t.Errorf("%d bodies remembered as not useful", n)
	}
	if r := twice("gz.example.test", "/x", "br, gzip;q=0.1"); r.coding() != "gzip" {
		t.Errorf("mode gzip: %v", r.h)
	}
	if r := twice("off.example.test", "/x", "br, gzip"); r.coding() != "" || r.h.Get("Vary") != "" {
		t.Errorf("mode off: %v", r.h)
	}
	if n, _ := f.proxy.variants.disk.Load().stats(); n != 1 {
		t.Errorf("%d variants", n)
	}
}

// TestVariantNeverOutlivesItsBody: purge and replacement between the body
// and its variant.
func TestVariantNeverOutlivesItsBody(t *testing.T) {
	version := 1
	o := newOrigin(t, nil)
	serve := func(v int) {
		version = v
		o.set(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/css")
			w.Header().Set("ETag", `"same"`) // even with a tag that does not change
			if r.Header.Get("If-None-Match") != "" && v < 0 {
				w.WriteHeader(304)
				return
			}
			io.WriteString(w, page(v, 30000))
		})
	}
	serve(1)
	sv := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL))
	sv.EdgeFeatures = gzipBr
	f := newCompressFixture(t, "", sv)
	check := func(what string, compressed bool) {
		t.Helper()
		r := f.get("GET", "/a.css", "br")
		if (r.coding() == "br") != compressed || decode(t, r.coding(), r.body) != page(version, 30000) {
			t.Fatalf("%s: encoding %q, right body: %v", what, r.coding(), decode(t, r.coding(), r.body) == page(version, 30000))
		}
	}
	check("miss", false)
	f.proxy.variants.idle(t)
	check("variant", true)

	purge := func(seq uint64) {
		f.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Services[0].PurgeSeq = seq
			s.Services[0].Purges = append(s.Services[0].Purges, apiv1.NodePurge{Seq: seq, Paths: []string{"/a.css"}})
		})
	}
	serve(2)
	purge(1)
	check("purged", false)
	f.proxy.variants.idle(t)
	check("variant of the new body", true)

	// Expired and replaced.
	serve(3)
	f.advance(61 * time.Second)
	check("replaced", false)
	f.proxy.variants.idle(t)
	check("variant of the replacement", true)

	// Revalidated: the same body keeps its variant.
	o.set(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != `"same"` {
			t.Errorf("revalidation with %q", r.Header.Get("If-None-Match"))
		}
		w.WriteHeader(304)
	})
	f.advance(61 * time.Second)
	check("revalidated", true)

	// The sweep takes the variants of bodies that are gone off the disk.
	d := f.proxy.variants.disk.Load()
	if n, _ := d.stats(); n != 3 {
		t.Fatalf("%d variants before the sweep", n)
	}
	tick := func() {
		snap, _ := f.snap.Snapshot()
		f.proxy.tick(context.Background(), &snap, new(time.Time), map[string]uint64{})
	}
	tick()
	if n, _ := d.stats(); n != 1 {
		t.Errorf("%d variants after the sweep", n)
	}
	check("after the sweep", true)
	purge(2)
	tick()
	if n, b := d.stats(); n != 0 || b != 0 {
		t.Errorf("%d variants (%d bytes) of purged content", n, b)
	}
	if left := bodies(t, d.dir); len(left) != 0 {
		t.Errorf("files left: %v", left)
	}

	// Purged after the job was queued: nothing is kept.
	serve(4)
	check("filled again", false)
	f.proxy.variants.idle(t)
	body := ""
	f.proxy.cache.mu.Lock()
	for _, e := range f.proxy.cache.idx {
		body = e.meta.Body
	}
	f.proxy.cache.mu.Unlock()
	f.proxy.cache.remove(bodyKey(body))
	var enc encoders
	if err, broken := f.proxy.makeVariant(&variantJob{key: strings.Repeat("a", 64), coding: codingBrotli, size: 30000, body: body}, &enc); err != errBodyChanged || broken {
		t.Errorf("job of a purged body: %v %v", err, broken)
	}
}

func bodies(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestSweepUnusedVariants(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		io.WriteString(w, page(1, 5000))
	})
	sv := proxyService(1, "p.example.test", "/", policy(3600), upstream("o", o.URL))
	sv.EdgeFeatures = gzipBr
	f := newCompressFixture(t, "", sv)
	for _, ae := range []string{"br", "gzip"} {
		f.get("GET", "/a", ae)
		f.proxy.variants.idle(t)
	}
	for _, c := range []struct {
		edit func(s *apiv1.ClusterSnapshot)
		want int
	}{
		{func(s *apiv1.ClusterSnapshot) {}, 2},
		{func(s *apiv1.ClusterSnapshot) {
			s.Services[0].Compression = &apiv1.Compression{Mode: apiv1.CompressionGzip}
		}, 1},
		{func(s *apiv1.ClusterSnapshot) { s.Services[0].Compression = nil }, 0},
	} {
		f.snap.update(c.edit)
		snap, _ := f.snap.Snapshot()
		f.proxy.tick(context.Background(), &snap, new(time.Time), map[string]uint64{})
		if n, _ := f.proxy.variants.disk.Load().stats(); n != c.want {
			t.Errorf("%d variants, want %d", n, c.want)
		}
	}
	// A service that is gone.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].EdgeFeatures = gzipBr })
	f.get("GET", "/a", "br")
	f.proxy.variants.idle(t)
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services = nil })
	snap, _ := f.snap.Snapshot()
	f.proxy.tick(context.Background(), &snap, new(time.Time), map[string]uint64{})
	if n, _ := f.proxy.variants.disk.Load().stats(); n != 0 {
		t.Errorf("%d variants of an unpublished service", n)
	}
}

func TestShareVariants(t *testing.T) {
	f := newFixture(t)
	f.edge.Proxy = &Proxy{Dir: cacheDir(t), Snapshots: f.snap}
	v := &f.edge.Proxy.variants
	t.Cleanup(v.stop)
	const host = "a.example.test"
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].EdgeFeatures = gzipBr })
	file := filepath.Join(f.dirA, "site", "app.js")
	put := func(seed int, age time.Duration) string {
		b := page(seed, 20000)
		write(t, file, b)
		at := time.Now().Add(-age)
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
		return b
	}
	get := func(hdr ...string) resp { return fetch(t, f.srv, host, "GET", "/app.js", "gzip, br", hdr...) }

	one := put(1, time.Hour)
	plain := get()
	if plain.body != one || plain.coding() != "" || plain.h.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("first: %v", plain.h)
	}
	v.idle(t)
	r := get()
	if r.coding() != "br" || decode(t, "br", r.body) != one || r.h.Get("Content-Type") != plain.h.Get("Content-Type") || r.h.Get("Last-Modified") != plain.h.Get("Last-Modified") ||
		r.h.Get("ETag") != strings.TrimSuffix(plain.h.Get("ETag"), `"`)+`-br"` {
		t.Fatalf("variant: %v, plain %v", r.h, plain.h)
	}
	if x := get("Range", "bytes=5-9"); x.code != 206 || x.body != one[5:10] {
		t.Errorf("range: %d %v", x.code, x.h)
	}
	// Index documents and types found from the content.
	write(t, filepath.Join(f.dirA, "site", "index.html"), "<!DOCTYPE html>"+one)
	write(t, filepath.Join(f.dirA, "site", "README"), one)
	for _, p := range []string{"/", "/README"} {
		os.Chtimes(filepath.Join(f.dirA, "site", "index.html"), t0, t0)
		os.Chtimes(filepath.Join(f.dirA, "site", "README"), t0, t0)
		a := fetch(t, f.srv, host, "GET", p, "gzip")
		v.idle(t)
		b := fetch(t, f.srv, host, "GET", p, "gzip")
		if b.coding() != "gzip" || decode(t, "gzip", b.body) != a.body || a.h.Get("Content-Type") != b.h.Get("Content-Type") {
			t.Errorf("%s: %v, plain %v", p, b.h, a.h)
		}
	}

	// A changed file is served at once, and compressed only when it has
	// been at rest.
	two := put(2, 0)
	for range 2 {
		if r = get(); r.body != two || r.coding() != "" {
			t.Fatalf("just changed: %v", r.h)
		}
		v.idle(t)
	}
	two = put(3, time.Minute)
	get()
	v.idle(t)
	if r = get(); r.coding() != "br" || decode(t, "br", r.body) != two {
		t.Fatalf("changed: %v", r.h)
	}

	// Changed or exchanged between the request and the job, or during it.
	open := func() *variantJob {
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		return &variantJob{key: strings.Repeat("b", 64), service: id(apiv1.PrefixService, 1), coding: codingGzip, size: fi.Size(), path: file, info: fi}
	}
	refused := func(what string, job *variantJob) {
		t.Helper()
		var enc encoders
		if err, broken := f.edge.Proxy.makeVariant(job, &enc); err != errBodyChanged || broken {
			t.Errorf("%s: %v %v", what, err, broken)
		}
		if _, _, ok := f.edge.Proxy.variant(job.key); ok {
			t.Errorf("%s: a variant was stored", what)
		}
	}
	job := open()
	put(4, 2*time.Minute)
	refused("rewritten", job)
	job = open()
	secret := filepath.Join(f.outside, "secret")
	write(t, secret, strings.Repeat("s", 20000))
	os.Chtimes(secret, job.info.ModTime(), job.info.ModTime())
	os.Remove(file)
	if err := os.Symlink(secret, file); err != nil {
		t.Skip("no symbolic links")
	}
	refused("a link to a file with the same size and time", job)
	os.Remove(file)
	refused("deleted", job)

	// The sweep finds files that are gone; the others stay.
	d := v.disk.Load()
	before, _ := d.stats()
	f.edge.Proxy.sweepVariants(nil)
	after, _ := d.stats()
	if before != 4 || after != 2 {
		t.Errorf("%d variants, %d after the sweep", before, after)
	}
}

func TestVariantsSurviveRestart(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, page(1, 20000))
	})
	sv := proxyService(1, "p.example.test", "/", policy(3600), upstream("o", o.URL))
	sv.EdgeFeatures = gzipBr
	dir := cacheDir(t)
	f := newCompressFixture(t, dir, sv)
	f.get("GET", "/a", "br")
	f.proxy.variants.idle(t)
	f.proxy.variants.stop()

	// What a crash leaves: a partial file, a body without metadata, and
	// metadata of a body that is too short.
	vdir := filepath.Join(filepath.Dir(dir), "variants")
	partial, orphan := filepath.Join(vdir, "tmp", "0123456789abcdef"), filepath.Join(vdir, "ab", strings.Repeat("ab", 32)+"-1.body")
	write(t, partial, "part")
	write(t, orphan, "part")
	good := bodies(t, vdir)
	g := newCompressFixture(t, dir, sv)
	snap, _ := g.snap.Snapshot()
	g.proxy.tick(context.Background(), &snap, new(time.Time), map[string]uint64{})
	if left := bodies(t, vdir); len(left) != len(good)-2 {
		t.Errorf("before the restart %v, after it %v", good, left)
	}
	if r := g.get("GET", "/a", "br"); r.coding() != "br" || r.h.Get("X-Cache") != "HIT" || decode(t, "br", r.body) != page(1, 20000) {
		t.Errorf("after a restart: %v", r.h)
	}
	g.proxy.variants.stop()
	for _, p := range bodies(t, vdir) {
		if strings.HasSuffix(p, bodySuffix) {
			os.Truncate(p, 10)
		}
	}
	h := newCompressFixture(t, dir, sv)
	h.proxy.tick(context.Background(), &snap, new(time.Time), map[string]uint64{})
	if r := h.get("GET", "/a", "br"); r.coding() != "" || r.body != page(1, 20000) {
		t.Errorf("with a cut variant: %v", r.h)
	}
}

func TestVariantQueueAndStop(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		io.WriteString(w, page(len(r.URL.Path), 2000))
	})
	sv := proxyService(1, "p.example.test", "/", policy(3600), upstream("o", o.URL))
	sv.EdgeFeatures = gzipBr
	f := newCompressFixture(t, "", sv)
	v := &f.proxy.variants
	// A worker that does not get on: the queue fills and requests are
	// still answered.
	v.mu.Lock()
	v.running = true
	v.mu.Unlock()
	for i := range variantQueue + 10 {
		for range 2 {
			if r := f.get("GET", "/"+strconv.Itoa(i), "br"); r.code != 200 || r.coding() != "" {
				t.Fatalf("%d: %d %v", i, r.code, r.h)
			}
		}
	}
	v.mu.Lock()
	if len(v.queue) != variantQueue || len(v.pending) != variantQueue {
		t.Errorf("%d queued, %d pending", len(v.queue), len(v.pending))
	}
	v.wg.Add(1)
	v.mu.Unlock()
	go f.proxy.makeVariants()
	time.Sleep(20 * time.Millisecond)
	done := make(chan struct{})
	go func() { v.stop(); v.stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop waits for the queue")
	}
	if tmp, _ := os.ReadDir(filepath.Join(v.disk.Load().dir, "tmp")); len(tmp) != 0 {
		t.Errorf("%d partial files after a stop", len(tmp))
	}
	f.get("GET", "/after", "br")
	v.mu.Lock()
	if v.running || len(v.queue) != 0 {
		t.Error("jobs are taken after the stop")
	}
	v.mu.Unlock()
	stacks := make([]byte, 1<<20)
	if s := string(stacks[:runtime.Stack(stacks, true)]); strings.Contains(s, "makeVariant") {
		t.Errorf("the worker still runs:\n%s", s)
	}
}

func TestVariantStopDuringJob(t *testing.T) {
	quit := make(chan struct{})
	close(quit)
	p := &Proxy{Dir: cacheDir(t)}
	p.variants.quit = quit
	file := filepath.Join(t.TempDir(), "a.js")
	write(t, file, page(1, 100000))
	os.Chtimes(file, t0, t0)
	fi, _ := os.Stat(file)
	var enc encoders
	job := &variantJob{key: strings.Repeat("c", 64), coding: codingBrotli, size: fi.Size(), path: file, info: fi}
	if err, broken := p.makeVariant(job, &enc); err != errStopping || broken {
		t.Errorf("%v %v", err, broken)
	}
	if left := bodies(t, p.variants.disk.Load().dir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

func TestVariantDiskCap(t *testing.T) {
	if variantLimit(10<<30) != 1<<30 || variantLimit(16<<20) != 64<<20 {
		t.Error("variantLimit")
	}
	file := filepath.Join(t.TempDir(), "a.js")
	write(t, file, page(1, 200000))
	os.Chtimes(file, t0, t0)
	fi, _ := os.Stat(file)
	now := t0
	p := &Proxy{Dir: cacheDir(t), Now: func() time.Time { now = now.Add(time.Second); return now }}
	d, err := p.openVariants(true)
	if err != nil {
		t.Fatal(err)
	}
	var enc encoders
	key := func(i int) string { return fmt.Sprintf("%064x", i) }
	for i := range 10 {
		if i == 1 { // room for a few
			_, one := d.stats()
			d.resize(4 * one)
			p.cache.max = 0
		}
		job := &variantJob{key: key(i), coding: codingGzip, size: fi.Size(), path: file, info: fi}
		// openVariants would set the bound back.
		limit := d.limit()
		if err, _ := p.makeVariant(job, &enc); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			d.resize(limit)
			if _, b := d.stats(); b > limit {
				t.Fatalf("%d bytes, limit %d", b, limit)
			}
		}
	}
	if _, _, ok := p.variant(key(9)); !ok {
		t.Error("the newest variant is gone")
	}
	if _, _, ok := p.variant(key(0)); ok {
		t.Error("the oldest variant is still there")
	}
	// The bound follows the cache size.
	p.cache.resize(20 << 30)
	if _, err := p.openVariants(false); err != nil || d.limit() != 2<<30 {
		t.Errorf("limit %d, %v", d.limit(), err)
	}
}

func TestVariantStoreBroken(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		io.WriteString(w, page(1, 5000))
	})
	sv := proxyService(1, "p.example.test", "/", policy(3600), upstream("o", o.URL))
	sv.EdgeFeatures = gzipBr
	dir := cacheDir(t)
	write(t, filepath.Join(filepath.Dir(dir), "variants"), "not a folder")
	f := newCompressFixture(t, dir, sv)
	for range 3 {
		if r := f.get("GET", "/a", "br"); r.code != 200 || r.body != page(1, 5000) {
			t.Fatalf("%d", r.code)
		}
		f.proxy.variants.idle(t)
	}
	if v := &f.proxy.variants; !v.retry.After(time.Now()) {
		t.Error("no pause after the store failed")
	}
}

// ---- origins that always compress ----

// Clients of an origin that always compresses. "" is no Accept-Encoding.
const chromeMedia = "identity;q=1, *;q=0"

// same asks with GET and HEAD and wants the same headers of both.
func same(t *testing.T, srv *httptest.Server, host, path, accept string, hdr ...string) resp {
	t.Helper()
	g, h := fetch(t, srv, host, "GET", path, accept, hdr...), fetch(t, srv, host, "HEAD", path, accept, hdr...)
	if g.code != h.code {
		t.Errorf("%s%s, accept %q: GET %d, HEAD %d", host, path, accept, g.code, h.code)
	}
	for _, k := range []string{"Content-Encoding", "Content-Length", "Content-Range", "Content-Type", "ETag", "Accept-Ranges", "Vary", "Cache-Control"} {
		if k == "Content-Length" && h.h.Get(k) == "" && len(g.body) < 2048 {
			continue // net/http adds it to a short answer by itself
		}
		if g.h.Get(k) != h.h.Get(k) {
			t.Errorf("%s%s, accept %q, %v: %s is %q for GET, %q for HEAD", host, path, accept, hdr, k, g.h.Get(k), h.h.Get(k))
		}
	}
	return g
}

func TestDecodeForPlainClients(t *testing.T) {
	body := page(7, 300000)
	encoded := map[string]string{"br": encode(t, "br", body), "gzip": encode(t, "gzip", body), "x-gzip": encode(t, "gzip", body)}
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		c := strings.Trim(r.URL.Path, "/")
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Encoding", c)
		w.Header().Set("ETag", `W/"e"`)
		http.ServeContent(w, r, "", t0, strings.NewReader(encoded[c]))
	})
	cached, direct := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL)), proxyService(2, "d.example.test", "/", nil, upstream("o", o.URL))
	on, onDirect := proxyService(3, "on.example.test", "/", policy(60), upstream("o", o.URL)), proxyService(4, "ond.example.test", "/", nil, upstream("o", o.URL))
	on.EdgeFeatures, onDirect.EdgeFeatures = gzipBr, gzipBr
	f := newCompressFixture(t, "", cached, direct, on, onDirect)
	const tag = `W/"e-identity"`
	for _, host := range []string{"p.example.test", "d.example.test", "on.example.test", "ond.example.test"} {
		compress, stored := strings.HasPrefix(host, "on"), !strings.Contains(host, "d.")
		if stored {
			for c := range encoded {
				fetch(t, f.srv, host, "GET", "/"+c, "") // HEAD does not fill
			}
		}
		for c, raw := range encoded {
			isDecoded := func(what string, r resp) {
				t.Helper()
				if r.code != 200 || r.body != body || r.coding() != "" || r.h.Get("ETag") != tag || r.h.Get("Accept-Ranges") != "none" ||
					r.h.Get("Content-Length") != "" || r.h.Get("Vary") != "Accept-Encoding" || r.h.Get("Content-Type") != "text/html" {
					t.Errorf("%s/%s, %s, want it decoded: %d, %d bytes %v", host, c, what, r.code, len(r.body), r.h)
				}
			}
			isRaw := func(what string, r resp) {
				t.Helper()
				if r.code != 200 || r.body != raw || r.coding() != c || r.h.Get("ETag") != `W/"e"` || r.h.Get("Vary") != "Accept-Encoding" || r.h.Get("Accept-Ranges") != "bytes" {
					t.Errorf("%s/%s, %s, want it unchanged: %d, %d bytes %v", host, c, what, r.code, len(r.body), r.h)
				}
			}
			for _, accept := range []string{"deflate", "zstd, identity", c + ";q=0", "*;q=0, identity, deflate"} {
				isDecoded(accept, same(t, f.srv, host, "/"+c, accept))
			}
			// No coding is named.
			for _, accept := range []string{"", "identity", "identity;q=0.5", "*;q=0, identity", chromeMedia} {
				if r := same(t, f.srv, host, "/"+c, accept); compress {
					isDecoded(accept, r)
				} else {
					isRaw(accept, r)
				}
			}
			for _, accept := range []string{"gzip, br", "*", "identity;q=0", "*;q=0"} { // the last two refuse the plain body as well
				isRaw(accept, same(t, f.srv, host, "/"+c, accept))
			}
			for _, accept := range []string{"", "gzip, br", "deflate", "identity", chromeMedia} {
				if r := same(t, f.srv, host, "/"+c, accept, "Range", "bytes=0-9"); r.code != 206 || r.body != raw[:10] || r.coding() != c || r.h.Get("Vary") != "Accept-Encoding" {
					t.Errorf("%s/%s range, accept %q: %d %v", host, c, accept, r.code, r.h)
				}
			}
			if r := same(t, f.srv, host, "/"+c, chromeMedia, "Range", "bytes=0-"); r.code != 206 || r.body != raw {
				t.Errorf("%s/%s media request: %d %v", host, c, r.code, r.h)
			}
			// A part of another form than the client has is never sent.
			isDecoded("If-Range", same(t, f.srv, host, "/"+c, "deflate", "Range", "bytes=5-9", "If-Range", tag))
			if stored {
				if r := same(t, f.srv, host, "/"+c, "deflate", "If-None-Match", tag); r.code != 304 || r.h.Get("ETag") != tag || r.h.Get("Vary") == "" {
					t.Errorf("%s/%s 304: %d %v", host, c, r.code, r.h)
				}
				isDecoded("the encoded body's tag", same(t, f.srv, host, "/"+c, "deflate", "If-None-Match", `W/"e"`))
				if r := fetch(t, f.srv, host, "GET", "/"+c, "deflate", "Range", "bytes=9999999-"); r.code != 416 {
					t.Errorf("%s/%s beyond the end: %d", host, c, r.code)
				}
			}
		}
	}
	f.proxy.variants.idle(t)
	if d := f.proxy.variants.disk.Load(); d != nil {
		t.Error("an encoded body was compressed again")
	}
}

// TestDownloadsStayAsStored: archives and compressed files that their origin
// labels with an encoding keep their bytes, and with them their checksum,
// for every client, whether the service compresses or not.
func TestDownloadsStayAsStored(t *testing.T) {
	const wget = "identity" // what wget sends
	body := page(3, 200000)
	stored := map[string]string{"gzip": encode(t, "gzip", body), "br": encode(t, "br", body)}
	files := map[string]struct {
		coding, contentType string
		decoded             bool // for clients that need it
	}{
		"/x.tar.gz": {"gzip", "application/octet-stream", false}, "/X.TGZ": {"gzip", "text/plain", false}, "/app.js.br": {"br", "text/javascript", false}, "/x.zst": {"gzip", "text/plain", false},
		"/a": {"gzip", "application/gzip", false}, "/b": {"gzip", "Application/X-Gzip; x=1", false}, "/c": {"gzip", "application/x-tar", false}, "/d": {"gzip", "application/x-gtar", false},
		"/e": {"br", "application/x-brotli", false}, "/logo.svgz": {"gzip", "image/svg+xml", true}, "/gz": {"gzip", "text/plain", true}, "/x.gz/page": {"gzip", "text/html", true},
	}
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		x := files[r.URL.Path]
		w.Header().Set("Content-Type", x.contentType)
		w.Header().Set("Content-Encoding", x.coding)
		w.Header().Set("ETag", `"f"`)
		http.ServeContent(w, r, "", t0, strings.NewReader(stored[x.coding]))
	})
	svcs := []apiv1.NodeService{proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL)), proxyService(2, "d.example.test", "/", nil, upstream("o", o.URL)),
		proxyService(3, "on.example.test", "/", policy(60), upstream("o", o.URL)), proxyService(4, "ond.example.test", "/", nil, upstream("o", o.URL))}
	svcs[2].EdgeFeatures, svcs[3].EdgeFeatures = gzipBr, gzipBr
	f := newCompressFixture(t, "", svcs...)
	for _, sv := range svcs {
		host, on := sv.Domains[0], sv.Compression != nil
		for path, x := range files {
			fetch(t, f.srv, host, "GET", path, "gzip, br")
			raw := stored[x.coding]
			for _, accept := range []string{"", wget, chromeMedia, "deflate", "gzip, br"} {
				r := same(t, f.srv, host, path, accept)
				if x.decoded && (accept == "deflate" || on && accept != "gzip, br") {
					if r.code != 200 || r.body != body || r.coding() != "" || r.h.Get("ETag") != `"f-identity"` {
						t.Errorf("%s%s, accept %q, want it decoded: %d %v", host, path, accept, r.code, r.h)
					}
					continue
				}
				if r.code != 200 || r.body != raw || r.coding() != x.coding || r.h.Get("ETag") != `"f"` {
					t.Errorf("%s%s, accept %q, want it unchanged: %d, same bytes %v, %v", host, path, accept, r.code, r.body == raw, r.h)
				}
				if resumed := same(t, f.srv, host, path, accept, "Range", "bytes=1000-"); resumed.code != 206 || resumed.body != raw[1000:] {
					t.Errorf("%s%s, accept %q, resumed: %d", host, path, accept, resumed.code)
				}
				// The answer depends on the client only when some get it decoded.
				if got := r.h.Get("Vary") != ""; got != (x.decoded || on && compressible(x.contentType)) {
					t.Errorf("%s%s: Vary %q", host, path, r.h.Get("Vary"))
				}
			}
		}
	}
}

func TestNamesCoding(t *testing.T) {
	for v, want := range map[string]bool{"": false, "identity": false, "Identity;q=1, *;q=0": false, "*": false, " , ;q=1": false, "gzip": true, "identity, br;q=0": true} {
		if namesCoding([]string{v}) != want {
			t.Errorf("%q: %v", v, !want)
		}
	}
	if namesCoding(nil) || !namesCoding([]string{"identity", "gzip"}) {
		t.Error("no header, or two")
	}
}

// TestUndecodableStaysAsItIs: a body the edge cannot decode reaches every
// client as the origin sent and labelled it.
func TestUndecodableStaysAsItIs(t *testing.T) {
	body, video := page(7, 300000), "\x00\x00\x00\x18ftypmp42"+strings.Repeat("video", 10000)
	br, gz := encode(t, "br", body), encode(t, "gzip", body)
	answers := map[string][2]string{
		"/zstd": {"zstd", video}, "/deflate": {"deflate", video}, "/aws": {"aws-chunked", video}, "/utf8": {"utf-8", video}, "/unknown": {"x-own", video}, "/two": {"gzip, br", video},
		"/video-gzip": {"gzip", video}, "/video-br": {"br", video}, "/window": {"br", "\x11\x1e" + video}, "/short": {"gzip", gz[:5]}, "/one": {"br", br[:1]}, "/cut-early": {"gzip", gz[:200]},
		"/empty-br": {"br", ""}, "/empty-gzip": {"gzip", ""},
	}
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		a := answers[r.URL.Path]
		w.Header().Set("Content-Encoding", a[0])
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"o"`)
		if r.URL.Query().Has("404") {
			w.Header().Set("Content-Length", strconv.Itoa(len(a[1])))
			w.WriteHeader(404)
			io.WriteString(w, a[1])
			return
		}
		http.ServeContent(w, r, "", t0, strings.NewReader(a[1]))
	})
	on := proxyService(3, "on.example.test", "/", policy(60), upstream("o", o.URL))
	on.EdgeFeatures = gzipBr
	f := newCompressFixture(t, "", proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL)), proxyService(2, "d.example.test", "/", nil, upstream("o", o.URL)), on)
	for path, a := range answers {
		for _, host := range []string{"p.example.test", "d.example.test", "on.example.test"} {
			fetch(t, f.srv, host, "GET", path, "")
			for _, accept := range []string{"", "gzip, br", "x-other", "identity", chromeMedia, "identity;q=0"} {
				get := func(hdr ...string) resp { return same(t, f.srv, host, path, accept, hdr...) }
				if host == "d.example.test" && decodable(a[0]) {
					// Uncached, only a GET sees that the label is wrong.
					get = func(hdr ...string) resp { return fetch(t, f.srv, host, "GET", path, accept, hdr...) }
				}
				if r := get(); r.code != 200 || r.body != a[1] || r.coding() != a[0] || r.h.Get("ETag") != `"o"` {
					t.Errorf("%s%s, accept %q: %d, %d bytes %v", host, path, accept, r.code, len(r.body), r.h)
				}
				if len(a[1]) > 1000 {
					if r := get("Range", "bytes=0-"); r.code != 206 || r.body != a[1] || r.coding() != a[0] {
						t.Errorf("%s%s, accept %q, range: %d %v", host, path, accept, r.code, r.h)
					}
				}
			}
			if !decodable(a[0]) {
				if r := fetch(t, f.srv, host, "GET", path, "identity"); r.h.Get("Vary") != "" {
					t.Errorf("%s%s does not depend on the client: %v", host, path, r.h)
				}
			}
		}
	}
	// Only complete 200 answers are decoded.
	answers["/page"] = [2]string{"br", br}
	for _, host := range []string{"p.example.test", "d.example.test", "on.example.test"} {
		if r := same(t, f.srv, host, "/page?404", "identity"); r.code != 404 || r.body != br || r.coding() != "br" {
			t.Errorf("%s: encoded error page: %d %v", host, r.code, r.h)
		}
	}
}

// TestDecodeBrokenLater: once decoded data was sent, a broken body must not
// look complete; an origin that breaks off never does.
func TestDecodeBrokenLater(t *testing.T) {
	body := page(7, 300000)
	br, gz := encode(t, "br", body), encode(t, "gzip", body)
	late := []byte(gz)
	copy(late[len(late)/2:], bytes.Repeat([]byte{0xff}, 2000))
	answers := map[string][2]string{"/late": {"gzip", string(late)}, "/cut-br": {"br", br[:len(br)-20]}, "/cut-gzip": {"gzip", gz[:len(gz)-20]}, "/off": {"gzip", gz[:5]}}
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		a, extra := answers[r.URL.Path], 0
		if r.URL.Path == "/off" {
			extra = 10
		}
		w.Header().Set("Content-Encoding", a[0])
		w.Header().Set("Content-Length", strconv.Itoa(len(a[1])+extra))
		io.WriteString(w, a[1])
	})
	f := newCompressFixture(t, "", proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL)), proxyService(2, "d.example.test", "/", nil, upstream("o", o.URL)))
	for path := range answers {
		for _, host := range []string{"p.example.test", "d.example.test"} {
			want := -1
			if path == "/off" && host == "p.example.test" {
				want = 502 // as every fill that breaks off
			}
			r := fetch(t, f.srv, host, "GET", path, "deflate")
			if r.code != want {
				t.Errorf("%s%s: %d %v", host, path, r.code, r.h)
			}
			if strings.HasPrefix(path, "/cut") && !strings.HasPrefix(body, r.body) {
				t.Errorf("%s%s: wrong bytes were sent", host, path)
			}
		}
	}
	if decodeInUse.Load() != 0 {
		t.Errorf("%d bytes of decode memory not given back", decodeInUse.Load())
	}
}

func TestReplayReader(t *testing.T) {
	const text = "0123456789"
	in := &replayReader{r: strings.NewReader(text)}
	io.ReadFull(in, make([]byte, 4))
	if b, err := io.ReadAll(in.replay(io.NopCloser(in.r))); string(b) != text || err != nil {
		t.Errorf("%q %v", b, err)
	}
	big := strings.Repeat("x", replayMax+100)
	in = &replayReader{r: strings.NewReader(big)}
	if n, err := io.Copy(io.Discard, in); n != replayMax || err == nil {
		t.Errorf("%d bytes kept, %v", n, err)
	}
	if b, err := io.ReadAll(in.replay(io.NopCloser(in.r))); string(b) != big || err != nil {
		t.Errorf("%d bytes %v", len(b), err)
	}
}

// TestDecodeLimits: a small body that decodes to a huge one ends at the
// limit, which a small max_object_bytes does not lower.
func TestDecodeLimits(t *testing.T) {
	defer func(n int64) { maxDecoded = n }(maxDecoded)
	maxDecoded = 4 << 20
	zeros := strings.Repeat("0", 64<<20)
	bomb := map[string]string{"br": encode(t, "br", zeros), "gzip": encode(t, "gzip", zeros), "fits": encode(t, "gzip", zeros[:3<<20])}
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		c := r.URL.Path[1:]
		w.Header().Set("Content-Encoding", strings.Replace(c, "fits", "gzip", 1))
		io.WriteString(w, bomb[c])
	})
	sv := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL))
	sv.Cache.MaxObjectBytes = 1 << 20
	on := proxyService(2, "on.example.test", "/", policy(60), upstream("o", o.URL))
	on.EdgeFeatures = gzipBr
	f := newCompressFixture(t, "", sv, on)
	for c, b := range bomb {
		if len(b) > 1<<20 {
			t.Fatalf("%s: %d bytes", c, len(b))
		}
		for range 2 {
			r := f.get("GET", "/"+c, "deflate")
			if c == "fits" {
				if r.code != 200 || len(r.body) != 3<<20 {
					t.Errorf("%s: %d, %d bytes", c, r.code, len(r.body))
				}
			} else if r.code != -1 || int64(len(r.body)) > maxDecoded {
				t.Errorf("%s: %d, %d bytes", c, r.code, len(r.body))
			}
		}
	}

	// Windows of slow clients are bounded together.
	for b, want := range map[byte]int64{0x00: 1 << 16, 0x01: 1 << 17, 0x21: 1 << 10, 0x71: 1 << 15, 0x03: 1 << 18, 0x0f: 1 << 24} {
		if got, err := brotliWindowSize(b); got != want || err != nil {
			t.Errorf("window of %#x: %d %v", b, got, err)
		}
	}
	for _, win := range []int{10, 15, 16, 17, 18, 22, 24} {
		var out bytes.Buffer
		w := brotli.NewWriterOptions(&out, brotli.WriterOptions{Quality: 5, LGWin: win})
		io.WriteString(w, page(1, 100))
		w.Close()
		if got, err := brotliWindowSize(out.Bytes()[0]); got != 1<<win || err != nil {
			t.Errorf("window %d: %d %v", win, got, err)
		}
	}
	decodeInUse.Add(decodeMemory)
	r, unchanged := fetch(t, f.srv, "on.example.test", "GET", "/br", "deflate"), f.get("GET", "/br", "deflate")
	decodeInUse.Add(-decodeMemory)
	if r.code != 503 || r.h.Get("Retry-After") == "" || r.coding() != "" || r.h.Get("ETag") != "" {
		t.Errorf("without decode memory, compression on: %d %v", r.code, r.h)
	}
	if unchanged.code != 200 || unchanged.body != bomb["br"] || unchanged.coding() != "br" || unchanged.h.Get("Vary") == "" {
		t.Errorf("without decode memory, compression off: %d %v", unchanged.code, unchanged.h)
	}
	if decodeInUse.Load() != 0 {
		t.Error("decode memory not given back")
	}
}

func TestPassthroughEncoding(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "br") {
			w.Header().Set("Content-Encoding", "br")
			io.WriteString(w, encode(t, "br", "hello"))
			return
		}
		io.WriteString(w, "hello")
	})
	on, off, cached := proxyService(1, "p.example.test", "/", nil, upstream("o", o.URL)), proxyService(2, "off.example.test", "/", nil, upstream("o", o.URL)),
		proxyService(3, "c.example.test", "/", policy(60), upstream("o", o.URL))
	on.EdgeFeatures, cached.EdgeFeatures = gzipBr, gzipBr
	f := newCompressFixture(t, "", on, off, cached)
	for _, c := range []struct{ method, host, accept, rng, want string }{
		{"GET", "p.example.test", "gzip, deflate, br, zstd", "", "br, gzip"}, {"HEAD", "p.example.test", "gzip, br", "", "br, gzip"}, {"GET", "p.example.test", "gzip;q=0.5", "", "gzip"},
		{"GET", "p.example.test", "br", "", "br"}, {"GET", "p.example.test", "*", "", "br, gzip"}, {"GET", "p.example.test", "", "", ""}, {"GET", "p.example.test", "zstd", "", ""},
		{"GET", "p.example.test", "identity, gzip;q=0.5", "", ""}, {"GET", "p.example.test", "gzip, br", "bytes=0-1", ""},
		{"GET", "off.example.test", "gzip, br", "", ""}, {"HEAD", "c.example.test", "gzip, br", "", ""},
	} {
		var hdr []string
		if c.rng != "" {
			hdr = []string{"Range", c.rng}
		}
		r := fetch(t, f.srv, c.host, c.method, "/", c.accept, hdr...)
		if got := o.header().Get("Accept-Encoding"); got != c.want {
			t.Errorf("%+v: the origin saw %q", c, got)
		}
		wantVary := "Accept-Encoding"
		if c.host == "off.example.test" {
			wantVary = ""
		}
		if r.h.Get("Vary") != wantVary || r.h.Get("X-Cache") != "BYPASS" {
			t.Errorf("%+v: %v", c, r.h)
		}
		if c.method == "GET" && decode(t, r.coding(), r.body) != "hello" {
			t.Errorf("%+v: %v", c, r.h)
		}
	}
}

func TestVaryIsMerged(t *testing.T) {
	for in, want := range map[string]string{"": "Accept-Encoding", "Origin": "Origin|Accept-Encoding", "accept-encoding, Origin": "accept-encoding, Origin", "*": "*"} {
		h := http.Header{}
		if in != "" {
			h.Set("Vary", in)
		}
		addVary(h, "Accept-Encoding")
		addVary(h, "Accept-Encoding")
		if got := strings.Join(h["Vary"], "|"); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// TestVariantKeepsSendfile: a variant goes out like any other file.
func TestVariantKeepsSendfile(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		io.WriteString(w, page(1, 5000))
	})
	sv := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL))
	sv.EdgeFeatures = gzipBr
	f := newCompressFixture(t, "", sv)
	f.get("GET", "/x", "br")
	f.proxy.variants.idle(t)
	w := &sendfileWriter{ResponseRecorder: httptest.NewRecorder()}
	r := httptest.NewRequest("GET", "/x", nil)
	r.Host = "p.example.test"
	r.Header.Set("Accept-Encoding", "br")
	f.edge.Handler(apiv1.ListenerHTTP).ServeHTTP(w, r)
	if w.Header().Get("Content-Encoding") != "br" || !w.sentFile() {
		t.Errorf("%v, ReadFrom got %T", w.Header(), w.from)
	}
}

// TestCompressionWithHeadersAndCORS: custom headers, security headers, CORS
// and rule headers on variants, decoded bodies, 304s and kept 404s.
func TestCompressionWithHeadersAndCORS(t *testing.T) {
	body := page(1, 20000)
	encoded := encode(t, "gzip", body)
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/css")
		h.Set("ETag", `"v1"`)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Robots-Tag", "noindex")
		h.Set("Vary", "Origin")
		switch {
		case strings.HasPrefix(r.URL.Path, "/missing"):
			h.Set("Content-Encoding", "gzip")
			w.WriteHeader(404)
			io.WriteString(w, encoded)
		case strings.HasPrefix(r.URL.Path, "/gz"):
			h.Set("Content-Encoding", "gzip")
			io.WriteString(w, encoded)
		default:
			io.WriteString(w, body)
		}
	})
	const site = "https://app.example.com"
	sv := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL))
	sv.Cache.Negative = &apiv1.NegativeCache{NotFoundTTLSeconds: 30}
	sv.EdgeFeatures = apiv1.EdgeFeatures{
		Compression: &apiv1.Compression{Mode: apiv1.CompressionGzipBr},
		Headers: &apiv1.HeaderRules{OriginSecurity: apiv1.OriginSecurityPass,
			HeaderEdits: apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "X-Own", Value: "service"}}, Remove: []string{"X-Robots-Tag"}}},
		CORS: &apiv1.CORS{Origins: []string{site}, ExposeHeaders: []string{"Content-Encoding"}},
		Rules: []apiv1.PathRule{{Name: "css", Match: apiv1.PathMatch{Kind: apiv1.PathMatchSuffix, Path: ".css"},
			Headers: &apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "X-Own", Value: "rule"}, {Name: "Cache-Control", Value: "public, max-age=99"}}}}},
	}
	f := newCompressFixture(t, "", sv)
	check := func(what string, r resp, code int, coding, tag, own, content string) {
		t.Helper()
		vary := strings.Join(r.h.Values("Vary"), ", ")
		cc := ""
		if own == "rule" {
			cc = "public, max-age=99"
		}
		if r.code != code || r.coding() != coding || r.h.Get("ETag") != tag || r.h.Get("X-Own") != own || r.h.Get("Cache-Control") != cc ||
			r.h.Get("X-Frame-Options") != "DENY" || r.h.Get("X-Robots-Tag") != "" || r.h.Get("Access-Control-Allow-Origin") != site ||
			r.h.Get("Access-Control-Expose-Headers") != "Content-Encoding" || strings.Count(vary, "Origin") != 1 || strings.Count(vary, "Accept-Encoding") != 1 {
			t.Errorf("%s: %d %v", what, r.code, r.h)
		}
		if content != "" && decode(t, r.coding(), r.body) != content {
			t.Errorf("%s: another body", what)
		}
	}
	for path, own := range map[string]string{"/a.css": "rule", "/a": "service"} {
		get := func(method, accept string, hdr ...string) resp {
			return f.get(method, path, accept, append(hdr, "Origin", site)...)
		}
		check("plain", get("GET", "br"), 200, "", `"v1"`, own, body)
		f.proxy.variants.idle(t)
		check("variant", get("GET", "br"), 200, "br", `"v1-br"`, own, body)
		check("variant, HEAD", get("HEAD", "br"), 200, "br", `"v1-br"`, own, "")
		check("variant, 304", get("GET", "br", "If-None-Match", `"v1-br"`), 304, "", `"v1-br"`, own, "")
		check("range", get("GET", "br", "Range", "bytes=0-9"), 206, "", `"v1"`, own, body[:10])
		if r := f.get("GET", path, "br", "Origin", "https://other.example.com"); r.coding() != "br" || r.h.Get("Access-Control-Allow-Origin") != "" || !strings.Contains(strings.Join(r.h.Values("Vary"), ","), "Origin") {
			t.Errorf("a site that is not listed: %v", r.h)
		}
	}
	for path, own := range map[string]string{"/gz.css": "rule", "/gz": "service"} {
		get := func(method, accept string, hdr ...string) resp {
			return f.get(method, path, accept, append(hdr, "Origin", site)...)
		}
		check("encoded", get("GET", "gzip"), 200, "gzip", `"v1"`, own, body)
		check("decoded", get("GET", "identity"), 200, "", `"v1-identity"`, own, body)
		check("decoded, HEAD", get("HEAD", "identity"), 200, "", `"v1-identity"`, own, "")
		check("decoded, 304", get("GET", "identity", "If-None-Match", `"v1-identity"`), 304, "", `"v1-identity"`, own, "")
	}
	// A 404 is no complete 200: unchanged, from the origin and from memory.
	for path, own := range map[string]string{"/missing.css": "rule", "/missing": "service"} {
		for _, state := range []string{"BYPASS", "HIT", "HIT"} {
			r := f.get("GET", path, "identity", "Origin", site)
			check("404 "+state, r, 404, "gzip", `"v1"`, own, body)
			if r.h.Get("X-Cache") != state || r.body != encoded {
				t.Errorf("%s: X-Cache %q, want %q; same bytes %v", path, r.h.Get("X-Cache"), state, r.body == encoded)
			}
		}
		h := f.get("HEAD", path, "", "Origin", site)
		check("404 HEAD", h, 404, "gzip", `"v1"`, own, "")
		if h.h.Get("Content-Length") != strconv.Itoa(len(encoded)) {
			t.Errorf("404 HEAD: length %q", h.h.Get("Content-Length"))
		}
	}
	// The edge's own error has CORS headers, but is not the origin's content.
	decodeInUse.Add(decodeMemory)
	defer decodeInUse.Add(-decodeMemory)
	o.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "br")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, encode(t, "br", body))
	})
	r := f.get("GET", "/busy.css", "identity", "Origin", site)
	if r.code != 503 || r.h.Get("X-Own") != "" || r.h.Get("Cache-Control") != "no-store" || r.h.Get("Access-Control-Allow-Origin") != site {
		t.Errorf("busy: %d %v", r.code, r.h)
	}
}

// TestVaryOnUncacheable304: a 304 the edge makes from a full answer it may
// not store says the same in Vary as the 200 would.
func TestVaryOnUncacheable304(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "private")
		w.Header().Set("ETag", `"v1"`)
		if r.URL.Path != "/plain" {
			w.Header().Set("Content-Encoding", "br")
		}
		io.WriteString(w, encode(t, "br", "hello"))
	})
	f := newCompressFixture(t, "", proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL)))
	for path, vary := range map[string]string{"/page": "Accept-Encoding", "/file.br": "", "/plain": ""} {
		if r := f.get("GET", path, "br"); r.code != 200 || r.h.Get("Vary") != vary {
			t.Errorf("%s: %d %v", path, r.code, r.h)
		}
		if r := f.get("GET", path, "br", "If-None-Match", `"v1"`); r.code != 304 || r.h.Get("Vary") != vary || r.coding() != "" {
			t.Errorf("%s, 304: %d %v", path, r.code, r.h)
		}
	}
}

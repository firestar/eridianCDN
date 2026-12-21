package publish

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

var cacheShareID = id(apiv1.PrefixShare, 4) // 0, 4, 8: well-formed IDs

// shareSvc is proxy service 8 on c.example.test/v/ with cache to share
// into folder dir (written when write).
func shareSvc(dir string, write bool, originURL string) apiv1.NodeService {
	pol := policy(0)
	pol.Share = &apiv1.CacheShare{ShareID: cacheShareID, MaxObjectBytes: 1 << 20, MaxTotalBytes: 1 << 30}
	s := proxyService(8, "c.example.test", "/v/", pol, upstream("o", originURL))
	s.CacheShare = &apiv1.NodeCacheShare{ShareID: cacheShareID, Path: dir, Write: write}
	return s
}

// nodeN is a well-formed node ID numbered n (0-9).
func nodeN(n int) string {
	return apiv1.PrefixNode + "_" + strings.Repeat("0", 24) + string(rune('0'+n)) + "0"
}

// shareFixture is a proxy edge (node n) with its own cache.
func shareFixture(t *testing.T, n int, svc apiv1.NodeService) *pfix {
	f := newProxyFixture(t, "", svc)
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.NodeID = nodeN(n); s.Node.ID = s.NodeID })
	return f
}

// shareIdle waits until f's share queue is empty and its worker done.
func shareIdle(t *testing.T, f *pfix) {
	t.Helper()
	waitFor(t, "share writes", func() bool {
		f.proxy.share.mu.Lock()
		defer f.proxy.share.mu.Unlock()
		return !f.proxy.share.running && len(f.proxy.share.jobs) == 0
	})
}

func readMetaFile(t *testing.T, dir, key string) apiv1.CacheShareMeta {
	t.Helper()
	m, err := readShareMeta(dir, key)
	if err != nil {
		t.Fatalf("meta %s: %v", key, err)
	}
	return m
}

func sum(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// noTemps fails when an in-progress file was left in dir.
func noTemps(t *testing.T, dir string) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), inventory.PartialPrefix) {
			t.Errorf("temporary file left: %s", p)
		}
		return nil
	})
}

// versioned is an origin serving body under etag with max-age 300 and
// answering 304 to a matching If-None-Match.
type versioned struct {
	mu         sync.Mutex
	etag, body string
	conds      []string
}

func (v *versioned) set(etag, body string) { v.mu.Lock(); v.etag, v.body = etag, body; v.mu.Unlock() }

func (v *versioned) handler(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	etag, body := v.etag, v.body
	v.conds = append(v.conds, r.Header.Get("If-None-Match"))
	v.mu.Unlock()
	w.Header().Set("Cache-Control", "max-age=300")
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	fmt.Fprint(w, body)
}

func TestShareFileMapping(t *testing.T) {
	svc := shareSvc("/x", true, "http://o")
	withIndex := svc
	withIndex.IndexDocument = "default.htm"
	keyed := svc
	kp := *svc.Cache
	kp.KeyHeaders = []string{"Accept-Language"}
	keyed.Cache = &kp
	q := "w=10"
	qh := short(q)
	for _, c := range []struct {
		svc   apiv1.NodeService
		path  string
		query string
		hdr   http.Header
		want  string // "" = refused
	}{
		{svc, "/v/a.txt", "", nil, "v/a.txt"},
		{svc, "/v/img/a.jpg", q, nil, "v/img/a@q-" + qh + ".jpg"},
		{svc, "/v/README", q, nil, "v/README@q-" + qh},
		{svc, "/v/.htaccess", q, nil, "v/.htaccess@q-" + qh},
		{svc, "/v/", "", nil, "v/index.html"},
		{svc, "/", "", nil, "index.html"},
		{withIndex, "/v/docs/", "", nil, "v/docs/default.htm"},
		{svc, "/v/../../etc/passwd", "", nil, ""},
		{svc, "/v/./a", "", nil, ""},
		{svc, "/v//a", "", nil, ""},
		{svc, "/v/.eridian-cache/x.json", "", nil, ""},
		{svc, "/v/.Eridian-partial-x", "", nil, ""},
		{svc, "/v/a:b", "", nil, ""},
		{svc, "/v/con.txt", "", nil, ""},
		{svc, "/v/trailing.", "", nil, ""},
		{svc, "v/relative", "", nil, ""},
		{keyed, "/v/a.txt", "", http.Header{}, "v/a.txt"},
		{keyed, "/v/a.txt", "", http.Header{"Accept-Language": {"de"}}, "v/a@h-" + short("Accept-Language\x00de\x00") + ".txt"},
	} {
		got, ok := shareFile(&c.svc, c.path, c.query, c.hdr)
		if c.want == "" {
			if ok {
				t.Errorf("%s?%s mapped to %q, want refused", c.path, c.query, got)
			}
			continue
		}
		if !ok || got != c.want {
			t.Errorf("%s?%s -> %q %v, want %q", c.path, c.query, got, ok, c.want)
		}
	}
	if len(qh) != 12 {
		t.Fatalf("query hash %q", qh)
	}
}

func TestShareWriteAtomic(t *testing.T) {
	dir := t.TempDir()
	n, h, err := writeAtomic(dir, "f.bin", strings.NewReader("hello"), 5)
	if err != nil || n != 5 || h != sum("hello") {
		t.Fatalf("%d %s %v", n, h, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f.bin")); string(b) != "hello" {
		t.Fatalf("content %q", b)
	}
	// A short body never replaces the file and leaves no temporary.
	if _, _, err := writeAtomic(dir, "f.bin", strings.NewReader("bye"), 5); err == nil {
		t.Fatal("short body accepted")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f.bin")); string(b) != "hello" {
		t.Fatalf("replaced by a failed write: %q", b)
	}
	noTemps(t, dir)
	// Links on the way are refused.
	out := t.TempDir()
	if err := os.Symlink(out, filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	if _, err := shareDir(dir, "link/sub", true); err == nil {
		t.Fatal("wrote through a symlink")
	}
	if _, err := os.Stat(filepath.Join(out, "sub")); err == nil {
		t.Fatal("directory created outside the share")
	}
}

func TestShareFilters(t *testing.T) {
	svc := shareSvc("/x", true, "http://o")
	pol := svc.Cache
	now := t0
	base := func() (cacheMeta, fillInfo) {
		return cacheMeta{Key: strings.Repeat("a", 64), Path: "/v/a", Size: 10, FreshTill: now.Add(time.Hour)},
			fillInfo{shared: true, header: http.Header{"Cache-Control": {"max-age=3600"}}}
	}
	ok := func(m cacheMeta, f fillInfo) bool {
		return fillShareable(pol, &m, &f, now, pol.Share.MaxObjectBytes, apiv1.CacheShareMinTTL*time.Second) == ""
	}
	if m, f := base(); !ok(m, f) {
		t.Fatal("plain fill refused")
	}
	for name, mod := range map[string]func(*cacheMeta, *fillInfo){
		"authorization": func(m *cacheMeta, f *fillInfo) { f.shared = false },
		"cookie":        func(m *cacheMeta, f *fillInfo) { f.header.Set("Set-Cookie", "a=1") },
		"private":       func(m *cacheMeta, f *fillInfo) { f.header.Set("Cache-Control", "private, max-age=60") },
		"no-store":      func(m *cacheMeta, f *fillInfo) { f.header.Set("Cache-Control", "no-store") },
		"vary":          func(m *cacheMeta, f *fillInfo) { f.header.Set("Vary", "User-Agent") },
		"vary star":     func(m *cacheMeta, f *fillInfo) { f.header.Set("Vary", "*") },
		"size":          func(m *cacheMeta, f *fillInfo) { m.Size = pol.Share.MaxObjectBytes + 1 },
		"freshness":     func(m *cacheMeta, f *fillInfo) { m.FreshTill = now.Add(30 * time.Second) },
		"from share":    func(m *cacheMeta, f *fillInfo) { m.FromShare = true },
		"from peer":     func(m *cacheMeta, f *fillInfo) { m.Synced = true },
	} {
		m, f := base()
		mod(&m, &f)
		if ok(m, f) {
			t.Errorf("%s: written", name)
		}
	}
	m, f := base()
	f.header.Set("Vary", "Accept-Encoding")
	if !ok(m, f) {
		t.Error("Vary: Accept-Encoding refused")
	}
}

// TestShareWriteServeRevalidate: a fill is written atomically with its
// metadata; another edge on the same folder serves it as a HIT from the
// share without the origin; past expiry it revalidates (304 refreshes the
// metadata, 200 replaces file and metadata).
func TestShareWriteServeRevalidate(t *testing.T) {
	v := &versioned{etag: `"v1"`, body: "first body"}
	o := newOrigin(t, v.handler)
	dir := t.TempDir()
	a := shareFixture(t, 1, shareSvc(dir, true, o.URL))
	a.expect(a.do("GET", "c.example.test", "/v/a.txt"), 200, "first body", "MISS")
	shareIdle(t, a)
	if b, err := os.ReadFile(filepath.Join(dir, "v", "a.txt")); err != nil || string(b) != "first body" {
		t.Fatalf("share file %q %v", b, err)
	}
	svc := shareSvc(dir, true, o.URL)
	key := cacheKey(&svc, "a.txt", "", http.Header{})
	m := readMetaFile(t, dir, key)
	if m.ServiceID != svc.ServiceID || m.Path != "/v/a.txt" || m.File != "v/a.txt" || m.Status != 200 || m.ETag != `"v1"` ||
		m.SHA256 != sum("first body") || m.Size != 10 || m.WriterNodeID != nodeN(1) ||
		m.Header.Get("Content-Type") != "text/plain" || !m.ExpiresAt.After(m.StoredAt) || m.PurgeMark != 0 {
		t.Fatalf("meta %+v", m)
	}
	noTemps(t, dir)
	if k := a.proxy.CacheCounters(); k.ShareWritten != 1 || k.ShareDropped != 0 {
		t.Fatalf("counters %+v", k)
	}

	// B: same folder (as replicated), own cache: HIT from the share.
	b := shareFixture(t, 2, shareSvc(dir, true, o.URL))
	r := b.do("GET", "c.example.test", "/v/a.txt")
	b.expect(r, 200, "first body", "HIT")
	if r.h.Get(apiv1.HeaderCacheFill) != "share" || r.h.Get("Etag") != `"v1"` {
		t.Fatalf("B headers %v", r.h)
	}
	if o.count() != 1 {
		t.Fatalf("origin requests %d", o.count())
	}
	if k := b.proxy.CacheCounters(); k.ShareHits != 1 || k.ShareWritten != 0 || k.Hits != 1 {
		t.Fatalf("B counters %+v", k)
	}
	shareIdle(t, b)

	// C, past the expiry: revalidated with the share's validator; 304
	// refreshes the metadata's expiry.
	c := shareFixture(t, 3, shareSvc(dir, true, o.URL))
	c.advance(10 * time.Minute)
	r = c.do("GET", "c.example.test", "/v/a.txt")
	c.expect(r, 200, "first body", "REVALIDATED")
	if r.h.Get(apiv1.HeaderCacheFill) != "share" || o.count() != 2 || v.conds[1] != `"v1"` {
		t.Fatalf("C: %v, origin %d, conditions %q", r.h, o.count(), v.conds)
	}
	shareIdle(t, c)
	if m2 := readMetaFile(t, dir, key); !m2.ExpiresAt.After(m.ExpiresAt) || m2.SHA256 != m.SHA256 || m2.WriterNodeID != m.WriterNodeID {
		t.Fatalf("304 did not refresh the metadata: %+v", m2)
	}

	// D, later still, the origin changed: 200 replaces file and metadata.
	v.set(`"v2"`, "second body!")
	d := shareFixture(t, 4, shareSvc(dir, true, o.URL))
	d.advance(30 * time.Minute)
	d.expect(d.do("GET", "c.example.test", "/v/a.txt"), 200, "second body!", "MISS")
	shareIdle(t, d)
	if b, _ := os.ReadFile(filepath.Join(dir, "v", "a.txt")); string(b) != "second body!" {
		t.Fatalf("file not replaced: %q", b)
	}
	if m3 := readMetaFile(t, dir, key); m3.ETag != `"v2"` || m3.SHA256 != sum("second body!") || m3.WriterNodeID != nodeN(4) {
		t.Fatalf("meta not replaced: %+v", m3)
	}
	noTemps(t, dir)
}

// TestShareRejectsAndPurges: a copy whose SHA-256 does not match, or that
// a purge covers, is never served; purges delete share copies.
func TestShareRejectsAndPurges(t *testing.T) {
	v := &versioned{etag: `"v1"`, body: "0123456789"}
	o := newOrigin(t, v.handler)
	dir := t.TempDir()
	a := shareFixture(t, 1, shareSvc(dir, true, o.URL))
	a.do("GET", "c.example.test", "/v/a.txt")
	a.do("GET", "c.example.test", "/v/b.txt")
	shareIdle(t, a)

	// Same size, other bytes: not served, fetched from the origin.
	os.WriteFile(filepath.Join(dir, "v", "a.txt"), []byte("9876543210"), 0o644)
	ro := shareFixture(t, 2, shareSvc(dir, false, o.URL))
	ro.expect(ro.do("GET", "c.example.test", "/v/a.txt"), 200, "0123456789", "MISS")
	if o.count() != 3 {
		t.Fatalf("origin requests %d", o.count())
	}

	// A purge of /v/b.txt: an edge with it in its snapshot ignores and
	// deletes the older share copy (even read-only), then fetches.
	purgedSvc := func(write bool) apiv1.NodeService {
		s := shareSvc(dir, write, o.URL)
		s.PurgeSeq, s.Purges = 1, []apiv1.NodePurge{{Seq: 1, Paths: []string{"/v/b.txt"}}}
		return s
	}
	p := shareFixture(t, 3, purgedSvc(false))
	p.expect(p.do("GET", "c.example.test", "/v/b.txt"), 200, "0123456789", "MISS")
	if _, err := os.Stat(filepath.Join(dir, "v", "b.txt")); err == nil {
		t.Fatal("purged share file kept")
	}
	svc := shareSvc(dir, true, o.URL)
	if _, err := readShareMeta(dir, cacheKey(&svc, "b.txt", "", http.Header{})); err == nil {
		t.Fatal("purged metadata kept")
	}
	// A copy marked above this edge's purge sequence (the writer saw a
	// newer purge) is ignored, never deleted.
	ka := cacheKey(&svc, "a.txt", "", http.Header{})
	ma := readMetaFile(t, dir, ka)
	ma.PurgeMark = 7
	if err := writeShareMeta(dir, ma); err != nil {
		t.Fatal(err)
	}
	if c, _ := p.proxy.share.lookup(&svc, ka, "a.txt", "", http.Header{}, t0); c != nil {
		t.Fatal("copy from a newer purge sequence used")
	}
	if _, err := readShareMeta(dir, ka); err != nil {
		t.Fatal("copy from a newer purge sequence deleted")
	}

	// Purge all through the sweep: every copy of the service goes.
	a.do("GET", "c.example.test", "/v/c.txt")
	shareIdle(t, a)
	all := shareSvc(dir, true, o.URL)
	all.PurgeSeq, all.Purges = 8, []apiv1.NodePurge{{Seq: 8, All: true}}
	a.proxy.share.sweep([]apiv1.NodeService{all})
	ents, _ := os.ReadDir(filepath.Join(dir, apiv1.CacheShareMetaDir))
	if len(ents) != 0 {
		t.Fatalf("metadata left after purge all: %v", ents)
	}
	if _, err := os.Stat(filepath.Join(dir, "v", "c.txt")); err == nil {
		t.Fatal("file left after purge all")
	}
}

// TestShareCapEvicts: beyond max_total_bytes an edge removes its least
// recently accessed files, never another edge's.
func TestShareCapEvicts(t *testing.T) {
	v := &versioned{etag: `"v1"`, body: strings.Repeat("x", 100)}
	o := newOrigin(t, v.handler)
	dir := t.TempDir()
	svc := shareSvc(dir, true, o.URL)
	svc.Cache.Share.MaxTotalBytes = 250
	// Another edge's file must survive.
	other := shareFixture(t, 2, svc)
	other.do("GET", "c.example.test", "/v/other.txt")
	shareIdle(t, other)

	a := shareFixture(t, 1, svc)
	for i, p := range []string{"/v/1.txt", "/v/2.txt"} {
		a.advance(time.Duration(i+1) * time.Second)
		a.do("GET", "c.example.test", p)
		shareIdle(t, a)
	}
	// Access 1.txt again through the share (fresh edge cache): 2.txt is
	// now the least recently accessed.
	a.proxy.cache.remove(cacheKey(&svc, "1.txt", "", http.Header{}))
	a.advance(time.Second)
	a.expect(a.do("GET", "c.example.test", "/v/1.txt"), 200, "", "HIT")
	shareIdle(t, a)
	a.advance(time.Second)
	a.do("GET", "c.example.test", "/v/3.txt")
	shareIdle(t, a)
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(dir, "v", name)); return err == nil }
	if !exists("1.txt") || exists("2.txt") || !exists("3.txt") || !exists("other.txt") {
		t.Fatalf("after eviction: 1 %v 2 %v 3 %v other %v", exists("1.txt"), exists("2.txt"), exists("3.txt"), exists("other.txt"))
	}
	if k := a.proxy.CacheCounters(); k.ShareEvicted != 1 || k.ShareWritten != 3 {
		t.Fatalf("counters %+v", k)
	}
	// The sweep rebuilds the index from the metadata and keeps the cap.
	a.proxy.share.sweep([]apiv1.NodeService{svc})
	a.proxy.share.mu.Lock()
	ix := a.proxy.share.idx[svc.ServiceID]
	a.proxy.share.mu.Unlock()
	if ix == nil || len(ix.files) != 2 || ix.total != 200 {
		t.Fatalf("index %+v", ix)
	}
}

// TestShareQueueDropsOldest: a full queue drops its oldest job.
func TestShareQueueDropsOldest(t *testing.T) {
	p := &Proxy{Dir: t.TempDir()}
	if err := p.init(); err != nil {
		t.Fatal(err)
	}
	s := &p.share
	s.queueLimit = 2
	s.mu.Lock()
	s.running = true // no worker: jobs stay queued
	s.mu.Unlock()
	for i := range 5 {
		s.enqueue(shareJob{kind: shareJobWrite, m: cacheMeta{Key: fmt.Sprint(i)}})
	}
	s.mu.Lock()
	keys := []string{s.jobs[0].m.Key, s.jobs[1].m.Key}
	n := len(s.jobs)
	s.mu.Unlock()
	if n != 2 || keys[0] != "3" || keys[1] != "4" {
		t.Fatalf("queue %d %v", n, keys)
	}
	if k := p.CacheCounters(); k.ShareDropped != 3 {
		t.Fatalf("dropped %d", k.ShareDropped)
	}
}

// mirror makes dst a copy of src as share replication would (finished
// files only; deletions included).
func mirror(t *testing.T, src, dst string) {
	t.Helper()
	want := map[string]bool{}
	filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || strings.HasPrefix(d.Name(), inventory.PartialPrefix) {
			return nil
		}
		rel, _ := filepath.Rel(src, p)
		want[rel] = true
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	filepath.WalkDir(dst, func(p string, d fs.DirEntry, err error) error {
		if rel, _ := filepath.Rel(dst, p); err == nil && !d.IsDir() && !want[rel] {
			os.Remove(p)
		}
		return nil
	})
}

// TestShareThreeSites: edges A, B, C in three sites with their own share
// folders kept in sync by copying. A fill at A is written to its folder,
// the copy appears at B, B serves it as HIT (X-Cache-Fill: share) with one
// origin request in total; a purge removes it everywhere, and a late copy
// from before the purge is ignored and deleted at C.
func TestShareThreeSites(t *testing.T) {
	v := &versioned{etag: `"v1"`, body: "shared video segment"}
	o := newOrigin(t, v.handler)
	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	edges := make([]*pfix, 3)
	for i := range edges {
		edges[i] = shareFixture(t, i+1, shareSvc(dirs[i], true, o.URL))
		edges[i].snap.update(func(s *apiv1.ClusterSnapshot) { s.Node.SiteID = id(apiv1.PrefixSite, i+1) })
	}
	a, b, c := edges[0], edges[1], edges[2]

	a.expect(a.do("GET", "c.example.test", "/v/seg/1.ts?w=10"), 200, "shared video segment", "MISS")
	shareIdle(t, a)
	svc := shareSvc(dirs[0], true, o.URL)
	file := filepath.Join("v", "seg", "1@q-"+short("w=10")+".ts")
	if _, err := os.Stat(filepath.Join(dirs[0], file)); err != nil {
		t.Fatalf("A did not write %s: %v", file, err)
	}
	before := t.TempDir() // the folder as it was before the purge
	mirror(t, dirs[0], before)
	mirror(t, dirs[0], dirs[1])
	if _, err := os.Stat(filepath.Join(dirs[1], file)); err != nil {
		t.Fatal("copy missing at B")
	}
	r := b.do("GET", "c.example.test", "/v/seg/1.ts?w=10")
	b.expect(r, 200, "shared video segment", "HIT")
	if r.h.Get(apiv1.HeaderCacheFill) != "share" || o.count() != 1 {
		t.Fatalf("B: %v, origin requests %d", r.h, o.count())
	}

	// Purge at every edge; A's sweep deletes its copy, the deletion
	// replicates to B.
	for i, e := range edges {
		s := shareSvc(dirs[i], true, o.URL)
		s.PurgeSeq, s.Purges = 1, []apiv1.NodePurge{{Seq: 1, Prefixes: []string{"/v/seg/"}}}
		e.snap.update(func(sn *apiv1.ClusterSnapshot) { sn.Services = []apiv1.NodeService{s} })
		if e.proxy.cache != nil {
			e.proxy.cache.remove(cacheKey(&svc, "seg/1.ts", "w=10", http.Header{})) // the edge cache purge
		}
	}
	purged := func(i int) apiv1.NodeService {
		s, _ := edges[i].snap.Snapshot()
		return s.Services[0]
	}
	a.proxy.share.sweep([]apiv1.NodeService{purged(0)})
	if _, err := os.Stat(filepath.Join(dirs[0], file)); err == nil {
		t.Fatal("A kept the purged file")
	}
	mirror(t, dirs[0], dirs[1])
	if _, err := os.Stat(filepath.Join(dirs[1], file)); err == nil {
		t.Fatal("deletion did not reach B")
	}
	// A late replicated copy from before the purge reaches C: ignored and
	// deleted, the request goes to the origin.
	mirror(t, before, dirs[2])
	c.expect(c.do("GET", "c.example.test", "/v/seg/1.ts?w=10"), 200, "shared video segment", "MISS")
	if o.count() != 2 {
		t.Fatalf("origin requests %d", o.count())
	}
	shareIdle(t, c)
	m := readMetaFile(t, dirs[2], cacheKey(&svc, "seg/1.ts", "w=10", http.Header{}))
	if m.PurgeMark != 1 || m.WriterNodeID != nodeN(3) {
		t.Fatalf("C did not replace the late copy: %+v", m)
	}
}

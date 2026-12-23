package publish

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestPurgeIndexForms: /dir/ and /dir/index.html are one entry; an exact
// purge of either removes it, however it was filled, also from peers and
// the cache share.
func TestPurgeIndexForms(t *testing.T) {
	const dir, idx = "/v/docs/", "/v/docs/index.html"
	for _, c := range []struct{ fill, purge string }{{dir, idx}, {idx, dir}, {"/v/", "/v/index.html"}, {"/v/index.html", "/v/"}} {
		o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "max-age=600")
			io.WriteString(w, r.URL.Path)
		})
		pu := []apiv1.NodePurge{{Seq: 1, Paths: []string{c.purge}}}

		// Own fills and the cache share.
		folder := t.TempDir()
		svc := shareSvc(folder, true, o.URL)
		svc.IndexDocument = "index.html"
		f := shareFixture(t, 1, svc)
		f.do("GET", "c.example.test", c.fill)
		f.expect(f.do("GET", "c.example.test", c.purge), 200, "", "HIT")
		shareIdle(t, f)
		purge := func(s *apiv1.ClusterSnapshot) { s.Services[0].PurgeSeq, s.Services[0].Purges = 1, pu }
		reader := *svc.CacheShare // reads only: f must not get the refilled copy
		reader.Write = false
		svc.CacheShare = &reader
		svc.PurgeSeq, svc.Purges = 1, pu
		other := shareFixture(t, 2, svc)
		other.expect(other.do("GET", "c.example.test", c.fill), 200, "", "MISS")
		f.snap.update(purge)
		f.expect(f.do("GET", "c.example.test", c.fill), 200, "", "MISS")

		// Peers.
		cl := newSyncCluster(t, o.URL, 2)
		cl.publish(func(s *apiv1.NodeService) { s.IndexDocument = "index.html" })
		a, b := cl.edges[0], cl.edges[1]
		a.get(t, c.fill)
		waitFor(t, "the peer to store the fill", func() bool { return counters(b).SyncIn == 1 })
		cl.publish(func(s *apiv1.NodeService) { s.PurgeSeq, s.Purges = 1, pu })
		if r := b.get(t, c.purge); r.h.Get("X-Cache") != "MISS" {
			t.Errorf("fill %s, purge %s: peer copy %s", c.fill, c.purge, r.h.Get("X-Cache"))
		}
	}
}

// TestPurgeIndexFormsScope: only the index document has two forms.
func TestPurgeIndexFormsScope(t *testing.T) {
	svc := apiv1.NodeService{PathPrefix: "/", IndexDocument: "index.html", PurgeSeq: 1}
	for _, c := range []struct {
		path, purge string
		want        bool
	}{
		{"/dir/", "/dir/index.html", true}, {"/dir/index.html", "/dir/", true}, {"/", "/index.html", true},
		{"/dir/index.html", "/dir/index.html", true}, {"/dir/", "/dir", false}, {"/dir/other.html", "/dir/", false},
		{"/dir/", "/dir/other.html", false}, {"/dir/myindex.html", "/dir/my", false}, {"/dir/index.html", "/", false},
		{"/dir", "/dir/index.html", false},
	} {
		svc.Purges = []apiv1.NodePurge{{Seq: 1, Paths: []string{c.purge}}}
		if got := purged(&svc, &cacheMeta{Path: c.path}); got != c.want {
			t.Errorf("entry %s, purge %s: %v", c.path, c.purge, got)
		}
	}
	svc.IndexDocument = ""
	svc.Purges = []apiv1.NodePurge{{Seq: 1, Paths: []string{"/dir/index.html"}}}
	if purged(&svc, &cacheMeta{Path: "/dir/"}) {
		t.Error("without an index document /dir/ is not /dir/index.html")
	}
	// The file kept in a share goes with the sweep.
	folder := t.TempDir()
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=600")
		io.WriteString(w, "x")
	})
	s := shareSvc(folder, true, o.URL)
	s.IndexDocument = "index.html"
	f := shareFixture(t, 1, s)
	f.do("GET", "c.example.test", "/v/")
	shareIdle(t, f)
	s.PurgeSeq, s.Purges = 1, []apiv1.NodePurge{{Seq: 1, Paths: []string{"/v/index.html"}}}
	f.proxy.share.sweep([]apiv1.NodeService{s})
	if _, err := os.Stat(filepath.Join(folder, "v", "index.html")); err == nil {
		t.Error("purged share file kept")
	}
}

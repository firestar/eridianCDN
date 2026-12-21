package telemetry

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// Cache to share counters (v43) land in node, fleet and site history and
// in the per-edge summary; nodes without them leave the fields out.
func TestCacheShareCounters(t *testing.T) {
	s, c := newTest(t, Options{})
	a := &cacheAgent{agent: newAgent(1, 1)}
	plain := newAgent(3, 2)
	a.cache = apiv1.CacheCounters{Misses: 10, ShareWritten: 10, ShareHits: 3}
	a.send(s, c)
	plain.send(s, c)
	c.Add(30 * time.Second)
	a.cache.Misses += 4
	a.cache.Hits += 2
	a.cache.ShareWritten += 4
	a.cache.ShareHits += 2
	a.cache.ShareDropped++
	a.cache.ShareEvicted += 3
	plain.serve(1, 0, 0, 0)
	a.send(s, c)
	plain.send(s, c)
	s.Drain()

	n, err := s.Node(a.id, apiv1.Range1h)
	if err != nil {
		t.Fatal(err)
	}
	if p := n.Points[len(n.Points)-1]; p.CacheShareWritten != 4 || p.CacheShareHits != 2 || p.CacheShareDropped != 1 || p.CacheShareEvicted != 3 {
		t.Fatalf("node point: %+v", p)
	}
	f, err := s.Fleet(apiv1.Range1h)
	if err != nil {
		t.Fatal(err)
	}
	if p := f.Points[len(f.Points)-1]; p.CacheShareWritten != 4 || p.CacheShareEvicted != 3 {
		t.Fatalf("fleet point: %+v", p)
	}
	for _, st := range f.Sites {
		if st.SiteID == siteID(1) && (st.CacheShareWritten != 4 || st.CacheShareHits != 2) {
			t.Fatalf("site: %+v", st)
		}
	}
	sum := s.ServiceRates().CacheSync
	want := apiv1.CacheSyncNode{NodeID: a.id, CacheHits: 2, CacheShareWritten: 4, CacheShareHits: 2, CacheShareDropped: 1, CacheShareEvicted: 3}
	if sum == nil || len(sum.Nodes) != 1 || sum.Nodes[0] != want {
		t.Fatalf("summary %+v, want %+v", sum, want)
	}
	pn, _ := s.Node(plain.id, apiv1.Range1h)
	doc, _ := json.Marshal(pn)
	if strings.Contains(string(doc), "cache_share") {
		t.Fatalf("cache share fields without cache share: %s", doc)
	}
}

package telemetry

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// cacheAgent is an agent that also reports proxy cache counters.
type cacheAgent struct {
	*agent
	cache apiv1.CacheCounters
}

func (a *cacheAgent) send(s *Service, c *clock) {
	hb := a.heartbeat(c.Now())
	k := a.cache
	hb.Telemetry.Cache = &k
	s.Observe(a.id, a.site, hb, c.Now())
	s.Drain()
}

// Cache sync counters (v42) land in node, fleet and site history and in
// the per-edge summary of the service rates; nodes without them leave the
// fields out.
func TestCacheSyncCounters(t *testing.T) {
	s, c := newTest(t, Options{})
	a, b := &cacheAgent{agent: newAgent(1, 1)}, &cacheAgent{agent: newAgent(2, 2)}
	plain := newAgent(3, 2)
	// Cumulative since boot: the first report is only a baseline.
	a.cache = apiv1.CacheCounters{Misses: 40, SyncOut: 40}
	b.cache = apiv1.CacheCounters{Hits: 100, SyncIn: 40, PeerHits: 30}
	a.send(s, c)
	b.send(s, c)
	plain.send(s, c)
	s.Drain()
	if r := s.ServiceRates(); r.CacheSync != nil {
		t.Fatalf("cache sync summary from baselines: %+v", r.CacheSync)
	}
	c.Add(30 * time.Second)
	a.cache.Misses += 6
	a.cache.SyncOut += 5
	a.cache.SyncDropped++
	b.cache.Hits += 8
	b.cache.Stale += 2
	b.cache.SyncIn += 5
	b.cache.PeerHits += 4
	plain.serve(1, 0, 0, 0)
	a.send(s, c)
	b.send(s, c)
	plain.send(s, c)
	s.Drain()

	n, err := s.Node(b.id, apiv1.Range1h)
	if err != nil {
		t.Fatal(err)
	}
	if p := n.Points[len(n.Points)-1]; p.CacheSyncIn != 5 || p.PeerHits != 4 || p.CacheHits != 10 || p.CacheSyncOut != 0 || p.CacheSyncDropped != 0 {
		t.Fatalf("node point: %+v", p)
	}
	for _, r := range []apiv1.TelemetryRange{apiv1.Range15m, apiv1.Range1h} {
		f, err := s.Fleet(r)
		if err != nil {
			t.Fatal(err)
		}
		if p := f.Points[len(f.Points)-1]; p.CacheSyncOut != 5 || p.CacheSyncIn != 5 || p.CacheSyncDropped != 1 || p.PeerHits != 4 {
			t.Fatalf("%s fleet point: %+v", r, p)
		}
		sites := map[string]apiv1.SiteTelemetry{}
		for _, st := range f.Sites {
			sites[st.SiteID] = st
		}
		if st := sites[siteID(1)]; st.CacheSyncOut != 5 || st.CacheSyncDropped != 1 || st.CacheSyncIn != 0 || st.PeerHits != 0 {
			t.Fatalf("%s announcing site: %+v", r, st)
		}
		if st := sites[siteID(2)]; st.CacheSyncIn != 5 || st.PeerHits != 4 || st.CacheSyncOut != 0 {
			t.Fatalf("%s receiving site: %+v", r, st)
		}
	}

	sum := s.ServiceRates().CacheSync
	if sum == nil || sum.WindowSeconds != 3600 || len(sum.Nodes) != 2 {
		t.Fatalf("summary: %+v", sum)
	}
	got := map[string]apiv1.CacheSyncNode{}
	for i, x := range sum.Nodes {
		got[x.NodeID] = x
		if i > 0 && sum.Nodes[i-1].NodeID >= x.NodeID {
			t.Fatalf("summary not in node ID order: %+v", sum.Nodes)
		}
	}
	if want := (apiv1.CacheSyncNode{NodeID: a.id, CacheSyncOut: 5, CacheSyncDropped: 1}); got[a.id] != want {
		t.Fatalf("announcer: %+v, want %+v", got[a.id], want)
	}
	if want := (apiv1.CacheSyncNode{NodeID: b.id, CacheSyncIn: 5, PeerHits: 4, CacheHits: 10}); got[b.id] != want {
		t.Fatalf("receiver: %+v, want %+v", got[b.id], want)
	}

	// A node without cache sync leaves the fields out.
	pn, _ := s.Node(plain.id, apiv1.Range1h)
	doc, _ := json.Marshal(pn)
	for _, k := range []string{"cache_sync_out", "cache_sync_in", "cache_sync_dropped", "peer_hits"} {
		if strings.Contains(string(doc), k) {
			t.Fatalf("%s present without cache sync: %s", k, doc)
		}
	}

	// Past the hour the summary disappears (unknown, not zero).
	c.Add(2 * time.Hour)
	if r := s.ServiceRates(); r.CacheSync != nil {
		t.Fatalf("stale summary: %+v", r.CacheSync)
	}
}

// A series persisted before the cache sync counters existed has no
// baseline for them: the first report after the upgrade sets it instead of
// counting everything the edge synced since its boot.
func TestCacheSyncLegacyBaseline(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s, c := newTest(t, Options{Path: path})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	<-s.Ready()
	a := &cacheAgent{agent: newAgent(1, 1)}
	a.cache = apiv1.CacheCounters{Hits: 10}
	a.send(s, c)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// Rewrite the row as a controller before v42 wrote it.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var data string
	if err := db.QueryRow(`SELECT data FROM nodes WHERE node_id = ?`, a.id).Scan(&data); err != nil {
		t.Fatal(err)
	}
	var row map[string]json.RawMessage
	var base []uint64
	if err := json.Unmarshal([]byte(data), &row); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(row["base"], &base); err != nil || len(base) != nCounters || string(row["nc"]) != fmt.Sprint(nCounters) {
		t.Fatalf("persisted row: %s (%v)", data, err)
	}
	row["base"], _ = json.Marshal(base[:legacyCounters])
	delete(row, "nc")
	legacy, _ := json.Marshal(row)
	if _, err := db.Exec(`UPDATE nodes SET data = ? WHERE node_id = ?`, string(legacy), a.id); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s2 := New(Options{Path: path, Now: c.Now})
	run(t, s2)
	c.Add(30 * time.Second)
	a.cache.Hits += 3
	a.cache.SyncIn, a.cache.PeerHits = 500, 200 // synced before the controller knew the counters
	a.send(s2, c)
	c.Add(30 * time.Second)
	a.cache.Hits++
	a.cache.SyncIn += 2
	a.cache.PeerHits++
	a.send(s2, c)
	sum := s2.ServiceRates().CacheSync
	want := apiv1.CacheSyncNode{NodeID: a.id, CacheSyncIn: 2, PeerHits: 1, CacheHits: 4}
	if sum == nil || len(sum.Nodes) != 1 || sum.Nodes[0] != want {
		t.Fatalf("after upgrade: %+v, want %+v", sum, want)
	}
}

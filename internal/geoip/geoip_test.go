package geoip

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/geoip/mmdbtest"
	"eridian/internal/store"
)

type snapSrc struct {
	mu sync.Mutex
	g  *apiv1.NodeGeoIP
}

func (s *snapSrc) Snapshot() (apiv1.ClusterSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return apiv1.ClusterSnapshot{Revision: 1, GeoIP: s.g}, true
}

func (s *snapSrc) set(g *apiv1.NodeGeoIP) {
	s.mu.Lock()
	s.g = g
	s.mu.Unlock()
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// TestNodeFetchVerifyLoad: a lookup fetches the database its snapshot
// names (resuming a partial file), verifies the digest, maps it, swaps to
// a new one and drops it when no global zone is left.
func TestNodeFetchVerifyLoad(t *testing.T) {
	db1, _ := mmdbtest.Build(24, 1_766_000_000, testCities...)
	db2, _ := mmdbtest.Build(28, 1_766_100_000, mmdbtest.City{Prefix: "203.0.113.0/24", Country: "FR", City: "Paris", Latitude: 48.85, Longitude: 2.35})
	files := map[string][]byte{digest(db1): db1, digest(db2): db2}
	var offsets []int64
	fetch := func(_ context.Context, sum string, off, limit int64, dst io.Writer) (int64, error) {
		offsets = append(offsets, off)
		b, ok := files[sum]
		if !ok {
			return 0, apiv1.NewError(apiv1.CodeNotFound, "no such database")
		}
		n, err := dst.Write(b[off:])
		return int64(n), err
	}
	dir := t.TempDir()
	src := &snapSrc{}
	n := &Node{Snapshots: src, Fetch: fetch, Dir: dir}
	ctx := context.Background()
	if _, ok, why := n.Locate(netip.MustParseAddr("203.0.113.1")); ok || !strings.Contains(why, "not loaded") {
		t.Fatalf("before load: %v %s", ok, why)
	}
	// A partial download from an earlier run is resumed.
	half := len(db1) / 2
	if err := os.WriteFile(filepath.Join(dir, digest(db1)+".mmdb.part"), db1[:half], 0o600); err != nil {
		t.Fatal(err)
	}
	src.set(&apiv1.NodeGeoIP{SHA256: digest(db1), Size: int64(len(db1)), Version: "2026-12"})
	n.Step(ctx)
	if len(offsets) != 1 || offsets[0] != int64(half) {
		t.Fatalf("fetch offsets %v", offsets)
	}
	loc, ok, _ := n.Locate(netip.MustParseAddr("203.0.113.1"))
	if !ok || loc.City != "Frankfurt am Main" || loc.Source != apiv1.GeoSourceIP || n.Version() != "2026-12" {
		t.Fatalf("loaded: %+v %v %s", loc, ok, n.Version())
	}
	// Restart: the stored file is used without a download.
	n2 := &Node{Snapshots: src, Fetch: fetch, Dir: dir}
	n2.Step(ctx)
	if len(offsets) != 1 {
		t.Fatal("stored database downloaded again")
	}
	n2.close()

	// A file that does not match its digest is refused; the old database
	// stays in use.
	files[strings.Repeat("a", 64)] = db2
	src.set(&apiv1.NodeGeoIP{SHA256: strings.Repeat("a", 64), Size: int64(len(db2))})
	n.Step(ctx)
	if sum, _, lastErr := n.Status(); sum != digest(db1) || !strings.Contains(lastErr, "digest") {
		t.Fatalf("bad digest: %s %q", sum, lastErr)
	}
	// Swap to a new database (after the retry delay).
	n.next = time.Time{}
	src.set(&apiv1.NodeGeoIP{SHA256: digest(db2), Size: int64(len(db2)), Version: "2027-01"})
	n.Step(ctx)
	if loc, _, _ := n.Locate(netip.MustParseAddr("203.0.113.1")); loc.City != "Paris" {
		t.Fatalf("after swap: %+v", loc)
	}
	if _, err := os.Stat(filepath.Join(dir, digest(db1)+".mmdb")); !os.IsNotExist(err) {
		t.Fatal("old database file kept")
	}
	// No global zone left: unmapped and removed.
	src.set(nil)
	n.Step(ctx)
	if sum, _, _ := n.Status(); sum != "" {
		t.Fatal("database still loaded")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("files left: %v", entries)
	}
}

type fakeAlerts struct {
	mu   sync.Mutex
	open map[string]string
}

func (f *fakeAlerts) RaiseAlert(_ context.Context, a apiv1.Alert) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.open[a.Key] = a.Message
	return nil
}

func (f *fakeAlerts) ResolveAlert(_ context.Context, key, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.open, key)
	return nil
}

func (f *fakeAlerts) has(k string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.open[k]
	return ok
}

func gz(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

// TestControllerDownload: the controller downloads only while a global
// zone exists, falls back to the previous month's file, keeps the last
// good copy on a bad download, records status and raises missing/stale
// alerts.
func TestControllerDownload(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "eridian.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	fresh, _ := mmdbtest.Build(24, uint64(now.Add(-10*24*time.Hour).Unix()), testCities...)
	files := map[string][]byte{"/free/dbip-city-lite-2026-11.mmdb.gz": gz(fresh)}
	var mu sync.Mutex
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		hits = append(hits, r.URL.Path)
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	defer srv.Close()
	al := &fakeAlerts{open: map[string]string{}}
	dir := t.TempDir()
	c := NewController(auth.Static(st), ControllerOptions{Dir: dir, Now: func() time.Time { return now }, Alerts: al,
		URLTemplate: func() string { return srv.URL + "/free/dbip-city-lite-{year}-{month}.mmdb.gz" }})

	// No global zone: nothing downloaded.
	if err := c.step(ctx, false); err != nil {
		t.Fatal(err)
	}
	if s, _ := c.Status(ctx); s.State != apiv1.GeoIPNotNeeded || len(hits) != 0 {
		t.Fatalf("not needed: %+v hits %v", s, hits)
	}
	if _, err := c.StartRefresh(ctx); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("refresh without global zone: %v", err)
	}

	// A global zone: this month's file is not out yet, last month's is.
	z := apiv1.ZoneRoute{Schema: apiv1.SchemaZoneRoute, ID: apiv1.NewID(apiv1.PrefixZone), ServiceID: apiv1.NewID(apiv1.PrefixService),
		Scope: apiv1.ZoneScopeGlobal, Hostname: "cdn.example.com", EdgeDomain: "edge.example.com", LookupNodeIDs: []string{},
		Strategy: apiv1.StrategyLeastUtilization, Revision: 1}
	data, _ := json.Marshal(z)
	if err := st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceZone, z.ID, data, store.Change{Actor: systemActor, Summary: "test"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.step(ctx, false); err != nil {
		t.Fatal(err)
	}
	s, _ := c.Status(ctx)
	if s.State != apiv1.GeoIPOK || s.Version != "2026-11" || s.SHA256 != digest(fresh) || s.Size != int64(len(fresh)) ||
		s.AgeDays != 10 || s.Attribution != apiv1.GeoIPAttribution || s.NextCheck == nil {
		t.Fatalf("status %+v", s)
	}
	if p := c.File(s.SHA256); p == "" {
		t.Fatal("file not held")
	}
	if len(hits) != 2 || !strings.HasSuffix(hits[0], "2026-12.mmdb.gz") {
		t.Fatalf("hits %v", hits)
	}
	if al.has(apiv1.AlertGeoIPMissing) || al.has(apiv1.AlertGeoIPStale) {
		t.Fatalf("alerts %v", al.open)
	}
	// Not due again before the refresh interval.
	if err := c.step(ctx, false); err != nil || len(hits) != 2 {
		t.Fatalf("refreshed early: %v %v", err, hits)
	}

	// A broken file is refused: the last good copy stays.
	files["/free/dbip-city-lite-2026-12.mmdb.gz"] = gz([]byte("not a database"))
	if err := c.step(ctx, true); err == nil {
		t.Fatal("bad download accepted")
	}
	s2, _ := c.Status(ctx)
	if s2.SHA256 != s.SHA256 || s2.Error == "" || c.File(s.SHA256) == "" || s2.State != apiv1.GeoIPOK {
		t.Fatalf("after bad download: %+v", s2)
	}

	// Months later, refreshes still failing: stale alert.
	now = now.Add(70 * 24 * time.Hour)
	delete(files, "/free/dbip-city-lite-2026-11.mmdb.gz")
	delete(files, "/free/dbip-city-lite-2026-12.mmdb.gz")
	_ = c.step(ctx, false)
	if s3, _ := c.Status(ctx); s3.State != apiv1.GeoIPStale || !al.has(apiv1.AlertGeoIPStale) {
		t.Fatalf("stale: %+v alerts %v", s3, al.open)
	}

	// The file is lost (e.g. restored backup without it): missing.
	os.Remove(c.File(s.SHA256))
	_ = c.step(ctx, true)
	if s4, _ := c.Status(ctx); s4.State != apiv1.GeoIPMissing || !al.has(apiv1.AlertGeoIPMissing) || al.has(apiv1.AlertGeoIPStale) {
		t.Fatalf("missing: %+v alerts %v", s4, al.open)
	}

	// Disabled: no alerts.
	c.opts.Enabled = func() bool { return false }
	_ = c.step(ctx, false)
	if s5, _ := c.Status(ctx); s5.State != apiv1.GeoIPDisabled || len(al.open) != 0 {
		t.Fatalf("disabled: %+v alerts %v", s5, al.open)
	}
}

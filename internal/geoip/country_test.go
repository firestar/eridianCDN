package geoip

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/geoip/mmdbtest"
	"eridian/internal/store"
)

type countrySnap struct {
	snap apiv1.ClusterSnapshot
}

func (s *countrySnap) Snapshot() (apiv1.ClusterSnapshot, bool) { return s.snap, true }

func database(t *testing.T, country string) ([]byte, *apiv1.NodeGeoIP) {
	t.Helper()
	b, err := mmdbtest.Build(24, 1_766_000_000, mmdbtest.City{Prefix: "203.0.113.0/24", Country: country}, mmdbtest.City{Prefix: "2001:db8::/32", Country: country})
	if err != nil {
		t.Fatal(err)
	}
	return b, &apiv1.NodeGeoIP{SHA256: digest(b), Size: int64(len(b)), Version: "2026-12"}
}

// TestNodeCountry: an edge keeps an old database for as long as it has no
// newer one, whatever happens to the controller or to itself.
func TestNodeCountry(t *testing.T) {
	old, oldRef := database(t, "DE")
	next, nextRef := database(t, "FR")
	files, fetches := map[string][]byte{oldRef.SHA256: old}, 0
	fetch := func(_ context.Context, sum string, off, limit int64, dst io.Writer) (int64, error) {
		fetches++
		if files[sum] == nil {
			return 0, errors.New("unreachable")
		}
		n, err := dst.Write(files[sum][off:])
		return int64(n), err
	}
	ctx, dir, now, changes := context.Background(), t.TempDir(), time.Unix(1_766_000_000, 0), 0
	src := &countrySnap{}
	src.snap.Services = []apiv1.NodeService{{EdgeFeatures: apiv1.EdgeFeatures{Access: &apiv1.AccessRules{DenyCountries: []string{"FR"}}}}}
	start := func() *Node {
		return &Node{Snapshots: src, Fetch: fetch, Dir: dir, Now: func() time.Time { return now }, Changed: func() { changes++ }}
	}
	n := start()
	country := func(n *Node, want string, loaded bool, sum string) {
		t.Helper()
		for _, a := range []string{"203.0.113.9", "::ffff:203.0.113.9", "2001:db8::9"} {
			if c, ok := n.Country(netip.MustParseAddr(a)); c != want || ok != loaded || n.SHA256() != sum {
				t.Errorf("%s: %q %v, database %q", a, c, ok, n.SHA256())
			}
		}
	}
	n.Step(ctx)
	country(n, "", false, "")
	src.snap.GeoIP = oldRef
	n.Step(ctx)
	country(n, "DE", true, oldRef.SHA256)
	if changes != 1 {
		t.Errorf("%d change calls", changes)
	}
	if c, ok := n.Country(netip.MustParseAddr("192.0.2.1")); c != "" || !ok {
		t.Errorf("an address the database lacks: %q %v", c, ok)
	}
	// The new one cannot be fetched; nor after a restart.
	src.snap.GeoIP = nextRef
	n.Step(ctx)
	country(n, "DE", true, oldRef.SHA256)
	n.close()
	n = start()
	n.Step(ctx)
	country(n, "DE", true, oldRef.SHA256)
	// The controller has none at all any more.
	n.close()
	src.snap.GeoIP = nil
	n = start()
	n.Step(ctx)
	country(n, "DE", true, oldRef.SHA256)
	// A new name is tried at once, not after the delay for the failed one.
	src.snap.GeoIP = &apiv1.NodeGeoIP{SHA256: strings.Repeat("b", 64), Size: 1}
	n.Step(ctx)
	files[nextRef.SHA256], src.snap.GeoIP = next, nextRef
	n.Step(ctx)
	country(n, "FR", true, nextRef.SHA256)
	if _, err := os.Stat(filepath.Join(dir, oldRef.SHA256+".mmdb")); !os.IsNotExist(err) {
		t.Error("the old file is still there")
	}
	// Not needed any more.
	src.snap = apiv1.ClusterSnapshot{}
	n.Step(ctx)
	country(n, "", false, "")
	if l, _ := os.ReadDir(dir); len(l) != 0 {
		t.Errorf("files left: %v", l)
	}
}

// TestControllerNeededForCountries: a service or a draft with country rules
// makes the controller keep the database, as a global zone does.
func TestControllerNeededForCountries(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "eridian.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	al := &fakeAlerts{open: map[string]string{}}
	c := NewController(auth.Static(st), ControllerOptions{Alerts: al})
	put := func(kind apiv1.ResourceKind, id, doc string) {
		t.Helper()
		if err := st.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.Create(kind, id, []byte(doc), store.Change{Actor: systemActor})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	drop := func(kind apiv1.ResourceKind, id string) {
		t.Helper()
		if err := st.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.Delete(kind, id, 1, store.Change{Actor: systemActor})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	needed := func(want bool) {
		t.Helper()
		if s, err := c.Status(ctx); err != nil || s.Needed != want {
			t.Errorf("needed %v %v, want %v", s.Needed, err, want)
		}
	}
	svc, draft := apiv1.NewID(apiv1.PrefixService), apiv1.NewID(apiv1.PrefixDraft)
	put(apiv1.ResourceService, svc, `{"access":{"deny_ips":["192.0.2.1"]}}`)
	needed(false)
	if _, err := c.StartRefresh(ctx); err == nil || !strings.Contains(err.Error(), "country rules") {
		t.Errorf("refusal %v", err)
	}
	put(apiv1.ResourceServiceDraft, draft, `{"spec":{"access":{"allow_countries":["DE"]}}}`)
	needed(true)
	_ = c.step(ctx, false) // no directory: the download fails
	if msg := al.open[apiv1.AlertGeoIPMissing]; !strings.Contains(msg, "country rules") || strings.Contains(msg, "Global zones") {
		t.Errorf("alert %q", msg)
	}
	drop(apiv1.ResourceServiceDraft, draft)
	needed(false)
	put(apiv1.ResourceService, apiv1.NewID(apiv1.PrefixService), `{"access":{"deny_countries":["FR"]}}`)
	needed(true)
}

// TestControllerCountry: the controller answers from its current database and
// follows a refresh.
func TestControllerCountry(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "eridian.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c := NewController(auth.Static(st), ControllerOptions{Dir: dir})
	expect := func(want string, loaded bool, sum string) {
		t.Helper()
		if got, ok := c.Country(netip.MustParseAddr("203.0.113.9")); got != want || ok != loaded || c.SHA256() != sum {
			t.Errorf("%q %v, database %q", got, ok, c.SHA256())
		}
	}
	expect("", false, "")
	for _, country := range []string{"DE", "FR"} {
		b, ref := database(t, country)
		if err := os.WriteFile(filepath.Join(dir, ref.SHA256+".mmdb"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.write(ctx, apiv1.GeoIPRecord{SHA256: ref.SHA256, Size: ref.Size, Version: ref.Version}, "test"); err != nil {
			t.Fatal(err)
		}
		expect(country, true, ref.SHA256)
	}
}

package control

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/routing"
	"eridian/internal/store"
)

// TestGeoIPDelivery (contract v44): the lookup of a global zone gets the
// zone with every site's edges and locations and the geolocation
// database's digest in its snapshot (other nodes do not), and fetches
// the file over the node listener; it may fetch only the file its
// snapshot names, resuming with a range.
func TestGeoIPDelivery(t *testing.T) {
	f := newFixture(t)
	ctx := f.ctx
	c, lk := f.node("fra-lookup-01")
	_, edge := f.node("sfo-edge-01")
	fra, sfo := apiv1.NewID(apiv1.PrefixSite), apiv1.NewID(apiv1.PrefixSite)
	share, svcID := apiv1.NewID(apiv1.PrefixShare), apiv1.NewID(apiv1.PrefixService)
	db := bytes.Repeat([]byte("geo"), 1000)
	sum := sha256.Sum256(db)
	digest := hex.EncodeToString(sum[:])
	path := filepath.Join(t.TempDir(), digest+".mmdb")
	if err := os.WriteFile(path, db, 0o600); err != nil {
		t.Fatal(err)
	}
	f.svc.opts.GeoIPFile = func(s string) string {
		if s == digest {
			return path
		}
		return ""
	}
	err := f.st.Update(ctx, func(tx *store.Tx) error {
		put := func(kind apiv1.ResourceKind, id string, v any) error {
			b, _ := json.Marshal(v)
			_, err := tx.Create(kind, id, b, store.Change{Actor: f.owner})
			return err
		}
		move := func(id, site string, roles ...apiv1.Role) error {
			res, err := tx.Get(apiv1.ResourceNode, id)
			if err != nil {
				return err
			}
			var n apiv1.NodeIdentity
			json.Unmarshal(res.Data, &n)
			n.SiteID, n.Roles, n.Delivery = site, roles, apiv1.DeliveryActive
			b, _ := json.Marshal(n)
			_, err = tx.Update(apiv1.ResourceNode, id, res.Revision, b, store.Change{Actor: f.owner})
			return err
		}
		for _, s := range []struct{ id, name string }{{fra, "FRA"}, {sfo, "SFO"}} {
			if err := put(apiv1.ResourceSite, s.id, apiv1.Site{Schema: apiv1.SchemaSite, ID: s.id, Name: s.name}); err != nil {
				return err
			}
		}
		if err := move(lk.ID, fra, apiv1.RoleAgent, apiv1.RoleLookup); err != nil {
			return err
		}
		if err := move(edge.ID, sfo, apiv1.RoleAgent, apiv1.RoleEdge); err != nil {
			return err
		}
		if err := put(apiv1.ResourceShare, share, apiv1.Share{Schema: apiv1.SchemaShare, ID: share, Name: "web", Policy: apiv1.DefaultSharePolicy()}); err != nil {
			return err
		}
		if err := put(apiv1.ResourceShareMember, apiv1.ShareMemberID(edge.ID, share), apiv1.ShareMember{Schema: apiv1.SchemaShareMember,
			ShareID: share, NodeID: edge.ID, Role: apiv1.ShareReadWrite, Path: "/srv/web", OS: "linux"}); err != nil {
			return err
		}
		if err := put(apiv1.ResourceService, svcID, apiv1.Service{Schema: apiv1.SchemaService, ID: svcID, Name: "web",
			Domains: []string{"cdn.mysite.com"}, PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
			Origin: apiv1.ServiceOrigin{ShareID: share}, Targets: apiv1.ServiceTargets{SiteIDs: []string{fra, sfo}},
			PolicyTTLSeconds: 3600, Revision: 1}); err != nil {
			return err
		}
		return put(apiv1.ResourceGeoIP, apiv1.GeoIPRecordID, apiv1.GeoIPRecord{SHA256: digest, Size: int64(len(db)), Version: "2026-12"})
	})
	if err != nil {
		t.Fatal(err)
	}
	zr := routing.New(auth.Static(f.st), routing.Options{Changed: f.svc.Notify})
	// The lookup may be in another site than any edge.
	if _, err := zr.CreateRoute(ctx, f.owner, apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: svcID,
		Scope: apiv1.ZoneScopeGlobal, Hostname: "cdn.mysite.com", EdgeDomain: "edge.mysite.com", LookupNodeIDs: []string{lk.ID}}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	snap, ok := f.svc.Snapshot(lk.ID)
	if !ok || len(snap.Routes) != 1 || snap.GeoIP == nil || snap.GeoIP.SHA256 != digest || snap.GeoIP.Version != "2026-12" {
		t.Fatalf("lookup snapshot: routes %+v geoip %+v", snap.Routes, snap.GeoIP)
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("lookup snapshot invalid: %v", err)
	}
	r := snap.Routes[0]
	if r.Scope != apiv1.ZoneScopeGlobal || len(r.Edges) != 1 || r.Edges[0].SiteID != sfo || len(r.Sites) != 2 {
		t.Fatalf("route %+v", r)
	}
	for _, s := range r.Sites {
		if !s.Located() || (s.Name != "FRA" && s.Name != "SFO") {
			t.Fatalf("site %+v", s)
		}
	}
	if es, _ := f.svc.Snapshot(edge.ID); es.GeoIP != nil || len(es.Services) != 1 || !slices.Contains(es.Services[0].LookupNodeIDs, lk.ID) {
		t.Fatalf("edge snapshot: geoip %+v services %+v", es.GeoIP, es.Services)
	}

	a := f.agent(c, "fra-lookup-01")
	run(t, a)
	waitFor(t, "lookup snapshot with the database", func() bool {
		s, ok := a.Snapshot()
		return ok && s.GeoIP != nil
	})
	var buf bytes.Buffer
	if n, err := a.FetchGeoIP(ctx, digest, 0, int64(len(db)), &buf); err != nil || n != int64(len(db)) || !bytes.Equal(buf.Bytes(), db) {
		t.Fatalf("fetch: %d %v", n, err)
	}
	buf.Reset()
	if _, err := a.FetchGeoIP(ctx, digest, 100, int64(len(db)), &buf); err != nil || !bytes.Equal(buf.Bytes(), db[100:]) {
		t.Fatalf("resume: %v", err)
	}
	other := strings.Repeat("b", 64)
	if _, err := a.FetchGeoIP(ctx, other, 0, 10, &buf); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("other database: %v", err)
	}
	if _, err := a.FetchGeoIP(ctx, digest, 0, 10, &buf); apiv1.CodeOf(err) != apiv1.CodeResourceExhausted {
		t.Fatalf("over limit: %v", err)
	}
}

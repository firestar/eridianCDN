package control

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

func (f *fixture) store(kind apiv1.ResourceKind, id string, doc any) {
	f.t.Helper()
	b, err := json.Marshal(doc)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(kind, id, b, store.Change{Actor: f.owner})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func proxied(name, prefix, node string) apiv1.Service {
	return apiv1.Service{Schema: apiv1.SchemaService, ID: apiv1.NewID(apiv1.PrefixService), Name: name, Revision: 1, Domains: []string{"www.example.test"},
		PathPrefix: prefix, Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, PolicyTTLSeconds: 3600, Targets: apiv1.ServiceTargets{NodeIDs: []string{node}},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "o", Kind: apiv1.EndpointUpstream,
			URL: "https://o.example.test", TimeoutSeconds: 5}}}}
}

func delivered(t *testing.T, s *Service, node string) map[string]apiv1.NodeService {
	t.Helper()
	snap, ok := s.Snapshot(node)
	if !ok {
		t.Fatal("no snapshot")
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("snapshot invalid: %v", err)
	}
	out := map[string]apiv1.NodeService{}
	for _, sv := range snap.Services {
		out[sv.Name] = sv
	}
	return out
}

// TestEdgeReportsDecideDelivery: a server that says it lacks a protecting
// feature loses the protected service and its parent at once, gets both
// back after the upgrade, and a restarted controller remembers.
func TestEdgeReportsDecideDelivery(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("sfo-edge-01")
	root, private, other := proxied("root", "/", n.ID), proxied("private", "/private/", n.ID), proxied("other", "/", n.ID)
	private.Access = &apiv1.AccessRules{DenyIPs: []string{"192.0.2.0/24"}}
	other.Domains = []string{"other.example.test"}
	for _, sv := range []apiv1.Service{root, private, other} {
		f.store(apiv1.ResourceService, sv.ID, sv)
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	// Never heard from: everything is sent, protected by the wire form.
	d := delivered(t, f.svc, n.ID)
	if len(d) != 3 || !slices.Equal(d["root"].GuardedPrefixes, []string{"/private/"}) || !slices.Equal(d["root"].Requires, []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}) ||
		!slices.Equal(d["private"].Requires, []apiv1.EdgeFeature{apiv1.FeatureAccessRules}) || d["other"].Requires != nil || d["other"].GuardedPrefixes != nil {
		t.Fatalf("before the first heartbeat: %+v", d)
	}
	seq := uint64(0)
	beat := func(rep *apiv1.EdgeReport) {
		t.Helper()
		seq++
		hb := heartbeat(n, "boot-aaaaaaaa", seq, 0)
		hb.Roles, hb.Edge = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, rep
		if err := hb.Validate(); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Exchange(f.ctx, n, hb); err != nil {
			t.Fatal(err)
		}
	}
	names := func(want ...string) func() bool {
		return func() bool {
			var got []string
			for name := range delivered(t, f.svc, n.ID) {
				got = append(got, name)
			}
			slices.Sort(got)
			return slices.Equal(got, want)
		}
	}
	beat(nil) // release 1.1.14
	waitFor(t, "the old edge to lose both", names("other"))
	if rep, known := f.svc.EdgeReport(n.ID); !known || len(rep.Features) != 0 {
		t.Errorf("report %+v %v", rep, known)
	}
	if _, acks := f.svc.ServiceAcks(private.ID); acks[n.ID].Desired != 0 {
		t.Errorf("acks %+v", acks[n.ID])
	}
	beat(&apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}})
	waitFor(t, "the parent to come back", names("other", "root"))
	beat(&apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes, apiv1.FeatureAccessRules, "future"}, GeoIPSHA256: strings.Repeat("a", 64), LogDropped: 7})
	waitFor(t, "both to come back", names("other", "private", "root"))
	beat(&apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}}) // downgraded
	waitFor(t, "the protected service to go", names("other", "root"))

	// A restarted controller has the last report before any heartbeat.
	saved := func() bool {
		var features string
		_ = f.st.View(f.ctx, func(r *store.ReadTx) error {
			return r.QueryRow(`SELECT features FROM control_node_edge WHERE node_id = ?`, n.ID).Scan(&features)
		})
		return features == `["guarded_prefixes"]`
	}
	waitFor(t, "the report to be stored", saved)
	c := New(auth.Static(f.st), testOptions(f.clock))
	if err := c.Start(f.ctx); err != nil {
		t.Fatal(err)
	}
	if d := delivered(t, c, n.ID); len(d) != 2 || d["private"].Name != "" {
		t.Errorf("after a restart: %v", d)
	}
}

// TestIrrelevantReportsRebuildNothing: first reports after an upgrade of
// the controller must not rebuild every snapshot when no service needs a
// protecting feature.
func TestIrrelevantReportsRebuildNothing(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("sfo-edge-01")
	sv := proxied("root", "/", n.ID)
	f.store(apiv1.ResourceService, sv.ID, sv)
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	before, _ := f.svc.Snapshot(n.ID)
	hb := heartbeat(n, "boot-aaaaaaaa", 1, 0)
	hb.Roles = []apiv1.Role{apiv1.RoleEdge}
	f.svc.mu.Lock()
	f.svc.observeLocked(n, hb, f.clock.Now())
	f.svc.mu.Unlock()
	if f.svc.edgeDirty.Load() {
		t.Error("a report nobody needs marks snapshots dirty")
	}
	if after, _ := f.svc.Snapshot(n.ID); after.Revision != before.Revision {
		t.Error("the snapshot has a new revision")
	}
}

// TestHeldServiceGuardsItsPath: a protected service that is held from
// delivery, or whose record is not valid, still keeps its path closed.
func TestHeldServiceGuardsItsPath(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("sfo-edge-01")
	root, held, invalid := proxied("root", "/", n.ID), proxied("held", "/held/", n.ID), proxied("invalid", "/invalid/", n.ID)
	rules := &apiv1.AccessRules{DenyIPs: []string{"192.0.2.0/24"}}
	held.Access, invalid.Access, invalid.PolicyTTLSeconds = rules, rules, 1
	held.Origin.Endpoints = []apiv1.OriginEndpoint{{Name: "s3", Kind: apiv1.EndpointObject, URL: "https://s3.eu-west-1.amazonaws.com", Bucket: "bucket",
		Region: "eu-west-1", CredentialRef: "beta-ro", TimeoutSeconds: 2}}
	for _, sv := range []apiv1.Service{root, held, invalid} {
		f.store(apiv1.ResourceService, sv.ID, sv)
	}
	opts := testOptions(f.clock)
	opts.OriginCredentials = map[string][]string{"beta-ro": {apiv1.NewID(apiv1.PrefixCustomer)}} // not for an unowned service
	c := New(auth.Static(f.st), opts)
	if err := c.Start(f.ctx); err != nil {
		t.Fatal(err)
	}
	d := delivered(t, c, n.ID)
	if len(d) != 1 || !slices.Equal(d["root"].GuardedPrefixes, []string{"/held/", "/invalid/"}) {
		t.Errorf("delivered %+v", d)
	}
}

// TestCountryRulesNeedTheDatabase: an edge with country rules gets the
// database reference that so far only lookups got.
func TestCountryRulesNeedTheDatabase(t *testing.T) {
	cs := goldenState()
	cs.geoip = &apiv1.NodeGeoIP{SHA256: strings.Repeat("b", 64), Size: 1, Version: "2026-12"}
	edge := cs.nodes[0]
	if snap, _ := buildMode(cs, edge, true); snap.GeoIP != nil {
		t.Error("an edge without country rules gets the database")
	}
	cs.services = slices.Clone(cs.services)
	cs.services[1].Access = &apiv1.AccessRules{DenyCountries: []string{"FR"}, UnknownCountry: apiv1.UnknownCountryAllow}
	snap, _ := buildMode(cs, edge, true)
	if snap.GeoIP == nil || snap.GeoIP.SHA256 != cs.geoip.SHA256 {
		t.Error("an edge with country rules does not get the database")
	}
	snap.Revision = 1
	if err := snap.Validate(); err != nil {
		t.Error(err)
	}
}

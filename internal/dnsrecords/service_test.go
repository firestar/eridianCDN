package dnsrecords

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/auth"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

var owner = apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}

// fakeAlerts records the open alerts by key.
type fakeAlerts struct {
	mu   sync.Mutex
	open map[string]apiv1.Alert
}

func (a *fakeAlerts) RaiseAlert(_ context.Context, al apiv1.Alert) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open[al.Key] = al
	return nil
}

func (a *fakeAlerts) ResolveAlert(_ context.Context, key, _ string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.open, key)
	return nil
}

func (a *fakeAlerts) has(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.open[key]
	return ok
}

type fixture struct {
	t      *testing.T
	ctx    context.Context
	st     *store.Store
	dns    *dnstest.Server
	acme   *acmedns.Service
	svc    *Service
	alerts *fakeAlerts
	now    time.Time
	reach  map[string]apiv1.NodeReach
	prov   apiv1.DNSProvider
	sfo    string
	lax    string
	svcID  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), dns: dnstest.New(t, "example.com"), alerts: &fakeAlerts{open: map[string]apiv1.Alert{}},
		now: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), reach: map[string]apiv1.NodeReach{},
		sfo: apiv1.NewID(apiv1.PrefixSite), lax: apiv1.NewID(apiv1.PrefixSite), svcID: apiv1.NewID(apiv1.PrefixService)}
	st, err := store.Open(f.ctx, filepath.Join(t.TempDir(), "eridian.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(t.TempDir(), "secrets")})
	f.acme = acmedns.New(auth.Static(st), acmedns.Options{Secrets: sec, Endpoints: f.dns.Endpoints(), Poll: 20 * time.Millisecond})
	f.acme.Register()
	b, _ := json.Marshal(f.dns.Credential("cloudflare"))
	cred, _, err := sec.Create(f.ctx, owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "cf", Data: b}, "password")
	if err != nil {
		t.Fatal(err)
	}
	f.prov, err = f.acme.Create(f.ctx, owner, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "cf", Kind: apiv1.DNSCloudflare,
		AuthRef: cred.ID, Zones: []string{"example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	f.svc = f.newService()
	f.put(apiv1.ResourceSite, f.sfo, apiv1.Site{Schema: apiv1.SchemaSite, ID: f.sfo, Name: "sfo"})
	f.put(apiv1.ResourceSite, f.lax, apiv1.Site{Schema: apiv1.SchemaSite, ID: f.lax, Name: "lax"})
	return f
}

func (f *fixture) newService() *Service {
	return New(auth.Static(f.st), Options{DNS: f.acme, Alerts: f.alerts, Now: func() time.Time { return f.now },
		Reach:   func(*store.ReadTx) (map[string]apiv1.NodeReach, error) { return f.reach, nil },
		Backoff: time.Minute})
}

func (f *fixture) put(kind apiv1.ResourceKind, id string, v any) {
	f.t.Helper()
	b, _ := json.Marshal(v)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		res, err := tx.Get(kind, id)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			_, err = tx.Create(kind, id, b, store.Change{Actor: owner})
			return err
		}
		if err != nil {
			return err
		}
		_, err = tx.Update(kind, id, res.Revision, b, store.Change{Actor: owner})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) del(kind apiv1.ResourceKind, id string) {
	f.t.Helper()
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		res, err := tx.Get(kind, id)
		if err != nil {
			return err
		}
		_, err = tx.Delete(kind, id, res.Revision, store.Change{Actor: owner})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

// node stores an approved node with a public reach address per family.
func (f *fixture) node(name, site string, role apiv1.Role, v4, v6 string) apiv1.NodeIdentity {
	f.t.Helper()
	n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: name + ".internal",
		Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleAgent, role}, SiteID: site, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive,
		Version: "test", EnrolledAt: f.now}
	f.put(apiv1.ResourceNode, n.ID, n)
	rec := apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: n.ID}
	reachRole := apiv1.ReachRoleEdgeHTTP
	if role == apiv1.RoleLookup {
		reachRole = apiv1.ReachRoleLookupHTTP
	}
	if v4 != "" {
		rec.Addresses = append(rec.Addresses, apiv1.ReachAddress{Role: reachRole, LAN: "10.0.0.1:7480", Public: v4 + ":80"})
	}
	if v6 != "" {
		rec.Addresses = append(rec.Addresses, apiv1.ReachAddress{Role: apiv1.ReachRoleControl, Public: "[" + v6 + "]:7405"})
	}
	f.reach[n.ID] = rec
	return n
}

func (f *fixture) zone(id string, lookups []string, d *apiv1.ZoneDNS) apiv1.ZoneRoute {
	f.t.Helper()
	z := apiv1.ZoneRoute{Schema: apiv1.SchemaZoneRoute, ID: id, ServiceID: f.svcID, SiteID: f.sfo, Hostname: "sfo.cdn.example.com",
		EdgeDomain: "cdn.example.com", LookupNodeIDs: lookups, Strategy: apiv1.StrategyLeastUtilization, FallbackSiteID: f.lax, DNS: d, Revision: 1}
	if err := z.Validate(); err != nil {
		f.t.Fatal(err)
	}
	f.put(apiv1.ResourceZone, z.ID, z)
	return z
}

func (f *fixture) pass(manual bool) {
	f.t.Helper()
	if err := f.svc.pass(f.ctx, "", manual, false); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) status(id string) apiv1.ZoneDNSStatus {
	f.t.Helper()
	st, err := f.svc.Status(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func record(st apiv1.ZoneDNSStatus, name, typ string) apiv1.ZoneDNSRecord {
	for _, r := range st.Records {
		if r.Name == name && r.Type == typ {
			return r
		}
	}
	return apiv1.ZoneDNSRecord{}
}

// TestDesiredCreateFamiliesAndStale: the zone hostname points at its
// lookups (A and AAAA), each approved edge of the site and fallback site
// gets its edge host (held edges too; pending nodes and nodes without a
// public address do not get a value), Cloudflare records are marked
// eridian-managed, families ipv4 removes the AAAA records Eridian created
// and a removed edge's record is deleted.
func TestDesiredCreateFamiliesAndStale(t *testing.T) {
	f := newFixture(t)
	lk := f.node("sfo-lookup-01", f.sfo, apiv1.RoleLookup, "203.0.113.10", "2001:db8::10")
	e1 := f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "")
	e2 := f.node("sfo-edge-02", f.sfo, apiv1.RoleEdge, "203.0.113.12", "2001:db8::12")
	e2.Delivery = apiv1.DeliveryHeld
	f.put(apiv1.ResourceNode, e2.ID, e2)
	fb := f.node("lax-edge-01", f.lax, apiv1.RoleEdge, "203.0.113.20", "")
	pend := f.node("sfo-edge-09", f.sfo, apiv1.RoleEdge, "203.0.113.99", "")
	pend.Membership, pend.Delivery = apiv1.MembershipPending, apiv1.DeliveryHeld
	f.put(apiv1.ResourceNode, pend.ID, pend)
	noAddr := f.node("sfo-edge-03", f.sfo, apiv1.RoleEdge, "", "")
	zid := apiv1.NewID(apiv1.PrefixZone)
	z := f.zone(zid, []string{lk.ID}, &apiv1.ZoneDNS{ProviderID: f.prov.ID})

	if st := f.status(zid); st.Pending == 0 || st.InSync != 0 {
		t.Fatalf("before the first pass: %+v", st)
	}
	f.pass(false)
	st := f.status(zid)
	want := map[[2]string][]string{
		{"sfo.cdn.example.com", "A"}: {"203.0.113.10"}, {"sfo.cdn.example.com", "AAAA"}: {"2001:db8::10"},
		{"sfo-edge-01.cdn.example.com", "A"}: {"203.0.113.11"}, {"sfo-edge-02.cdn.example.com", "A"}: {"203.0.113.12"},
		{"sfo-edge-02.cdn.example.com", "AAAA"}: {"2001:db8::12"}, {"lax-edge-01.cdn.example.com", "A"}: {"203.0.113.20"},
	}
	for k, vs := range want {
		if got := f.dns.Address(k[0], k[1]); !slices.Equal(got, vs) {
			t.Fatalf("%v: %v", k, got)
		}
		r := record(st, k[0], k[1])
		if r.State != apiv1.ZoneDNSInSync || !r.Managed || !slices.Equal(r.Wanted, vs) {
			t.Fatalf("%v status %+v", k, r)
		}
	}
	if c := f.dns.AddressComments("sfo-edge-01.cdn.example.com", "A"); !slices.Equal(c, []string{"eridian-managed"}) {
		t.Fatalf("comment %v", c)
	}
	if r := record(st, "lax-edge-01.cdn.example.com", "A"); r.Role != apiv1.ZoneDNSRoleFallbackEdge || r.NodeIDs[0] != fb.ID {
		t.Fatalf("fallback %+v", r)
	}
	if r := record(st, "sfo.cdn.example.com", "A"); r.Role != apiv1.ZoneDNSRoleZone || r.NodeNames[0] != "sfo-lookup-01" {
		t.Fatalf("zone record %+v", r)
	}
	if r := record(st, "sfo-edge-03.cdn.example.com", "A"); r.State != apiv1.ZoneDNSNoAddress || r.NodeIDs[0] != noAddr.ID {
		t.Fatalf("no address %+v", r)
	}
	if r := record(st, "sfo-edge-09.cdn.example.com", "A"); r.Name != "" {
		t.Fatalf("pending node published %+v", r)
	}
	if st.InSync != 6 || st.Pending != 1 || st.Conflicts != 0 || st.Errors != 0 || st.LastSync == nil || st.ProviderName != "cf" {
		t.Fatalf("counts %+v", st)
	}

	// IPv4 only: the AAAA records Eridian created go away.
	z.DNS.Families = apiv1.DNSFamiliesIPv4
	z.Revision = 2
	f.put(apiv1.ResourceZone, zid, z)
	f.pass(false)
	for _, n := range []string{"sfo.cdn.example.com", "sfo-edge-02.cdn.example.com"} {
		if got := f.dns.Address(n, "AAAA"); len(got) != 0 {
			t.Fatalf("AAAA %s kept: %v", n, got)
		}
	}
	// A removed edge's record is deleted; the others stay.
	e1.Membership, e1.Delivery = apiv1.MembershipRevoked, apiv1.DeliveryHeld
	f.put(apiv1.ResourceNode, e1.ID, e1)
	f.pass(false)
	if got := f.dns.Address("sfo-edge-01.cdn.example.com", "A"); len(got) != 0 {
		t.Fatalf("revoked edge kept %v", got)
	}
	if got := f.dns.Address("sfo-edge-02.cdn.example.com", "A"); !slices.Equal(got, []string{"203.0.113.12"}) {
		t.Fatalf("other edge %v", got)
	}
	// A new lookup address replaces the managed value.
	r := f.reach[lk.ID]
	r.Addresses[0].Public = "203.0.113.50:80"
	f.reach[lk.ID] = r
	f.pass(false)
	if got := f.dns.Address("sfo.cdn.example.com", "A"); !slices.Equal(got, []string{"203.0.113.50"}) {
		t.Fatalf("updated zone record %v", got)
	}

	// After a restart the status comes from the store.
	f.svc = f.newService()
	if r := record(f.status(zid), "sfo-edge-02.cdn.example.com", "A"); r.State != apiv1.ZoneDNSInSync || !r.Managed || r.CheckedAt == nil {
		t.Fatalf("after restart %+v", r)
	}
}

// TestInternalServersStayOutOfPublicDNS: servers whose exposure is
// internal (their site's, group's or own reach record) take clients on
// private networks only, so their addresses are never published; public
// servers of the same zone still are.
func TestInternalServersStayOutOfPublicDNS(t *testing.T) {
	f := newFixture(t)
	lk := f.node("sfo-lookup-01", f.sfo, apiv1.RoleLookup, "203.0.113.10", "")
	pub := f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "")
	priv := f.node("sfo-edge-02", f.sfo, apiv1.RoleEdge, "203.0.113.12", "")
	rec := f.reach[priv.ID]
	rec.Exposure = apiv1.ExposureInternal
	f.reach[priv.ID] = rec
	// The whole fallback site is internal.
	f.put(apiv1.ResourceSite, f.lax, apiv1.Site{Schema: apiv1.SchemaSite, ID: f.lax, Name: "lax", Exposure: apiv1.ExposureInternal})
	f.node("lax-edge-01", f.lax, apiv1.RoleEdge, "203.0.113.20", "")
	zid := apiv1.NewID(apiv1.PrefixZone)
	f.zone(zid, []string{lk.ID}, &apiv1.ZoneDNS{ProviderID: f.prov.ID})
	f.pass(false)
	if got := f.dns.Address("sfo-edge-01.cdn.example.com", "A"); !slices.Equal(got, []string{"203.0.113.11"}) || pub.ID == "" {
		t.Fatalf("public edge %v", got)
	}
	for _, n := range []string{"sfo-edge-02.cdn.example.com", "lax-edge-01.cdn.example.com"} {
		if got := f.dns.Address(n, "A"); len(got) != 0 {
			t.Fatalf("internal server published at %s: %v", n, got)
		}
	}
}

// TestConflictAdoptAndOff: records with other values Eridian did not
// write are conflicts (alert, left alone) until the operator adopts one
// record or the zone adopts all; equal values are adopted silently. DNS
// off removes only Eridian's records; so does deleting the zone.
func TestConflictAdoptAndOff(t *testing.T) {
	f := newFixture(t)
	lk := f.node("sfo-lookup-01", f.sfo, apiv1.RoleLookup, "203.0.113.10", "")
	f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "")
	f.node("sfo-edge-02", f.sfo, apiv1.RoleEdge, "203.0.113.12", "")
	f.node("lax-edge-01", f.lax, apiv1.RoleEdge, "203.0.113.20", "")
	f.dns.SetAddress("sfo-edge-01.cdn.example.com", "A", "198.51.100.1")
	f.dns.SetAddress("sfo-edge-02.cdn.example.com", "A", "198.51.100.2")
	f.dns.SetAddress("lax-edge-01.cdn.example.com", "A", "203.0.113.20") // already right
	f.dns.SetAddress("www.example.com", "A", "198.51.100.80")            // unrelated
	zid := apiv1.NewID(apiv1.PrefixZone)
	z := f.zone(zid, []string{lk.ID}, &apiv1.ZoneDNS{ProviderID: f.prov.ID, TTL: 60})
	creates := f.dns.Calls("cf.create")
	f.pass(false)
	st := f.status(zid)
	if st.Conflicts != 2 || st.InSync != 2 {
		t.Fatalf("status %+v", st)
	}
	r := record(st, "sfo-edge-01.cdn.example.com", "A")
	if r.State != apiv1.ZoneDNSConflict || r.Managed || !slices.Equal(r.Found, []string{"198.51.100.1"}) || !strings.Contains(r.Reason, "adopt") {
		t.Fatalf("conflict %+v", r)
	}
	if got := f.dns.Address("sfo-edge-01.cdn.example.com", "A"); !slices.Equal(got, []string{"198.51.100.1"}) {
		t.Fatalf("conflict overwritten %v", got)
	}
	if r := record(st, "lax-edge-01.cdn.example.com", "A"); r.State != apiv1.ZoneDNSInSync || !r.Managed {
		t.Fatalf("equal values not adopted %+v", r)
	}
	if f.dns.Calls("cf.create") != creates+1 { // the zone hostname only
		t.Fatalf("creates %d", f.dns.Calls("cf.create")-creates)
	}
	if !f.alerts.has(apiv1.AlertZoneDNSConflict+":"+zid) || f.alerts.has(apiv1.AlertZoneDNSError+":"+zid) {
		t.Fatalf("alerts %+v", f.alerts.open)
	}

	// Adopting one record takes it over.
	if _, err := f.svc.Adopt(f.ctx, owner, zid, apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: "www.example.com", Type: "A"}); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("adopt of a name the zone does not want: %v", err)
	}
	st, err := f.svc.Adopt(f.ctx, owner, zid, apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: "SFO-Edge-01.cdn.example.com.", Type: "A"})
	if err != nil {
		t.Fatal(err)
	}
	if r := record(st, "sfo-edge-01.cdn.example.com", "A"); r.State != apiv1.ZoneDNSInSync || !r.Managed {
		t.Fatalf("adopted %+v", r)
	}
	if got := f.dns.Address("sfo-edge-01.cdn.example.com", "A"); !slices.Equal(got, []string{"203.0.113.11"}) {
		t.Fatalf("adopted values %v", got)
	}
	if !f.alerts.has(apiv1.AlertZoneDNSConflict + ":" + zid) {
		t.Fatal("conflict alert resolved while one conflict remains")
	}
	// The zone's adopt flag takes over the rest.
	z.DNS.Adopt, z.Revision = true, 2
	f.put(apiv1.ResourceZone, zid, z)
	f.pass(false)
	if got := f.dns.Address("sfo-edge-02.cdn.example.com", "A"); !slices.Equal(got, []string{"203.0.113.12"}) {
		t.Fatalf("adopt flag %v", got)
	}
	if st := f.status(zid); st.Conflicts != 0 || st.InSync != 4 || f.alerts.has(apiv1.AlertZoneDNSConflict+":"+zid) {
		t.Fatalf("after adopt %+v %+v", st, f.alerts.open)
	}

	// DNS off: Eridian's records are removed, others stay.
	z.DNS, z.Revision = nil, 3
	f.put(apiv1.ResourceZone, zid, z)
	f.pass(false)
	if got := f.dns.AddressNames(); !slices.Equal(got, []string{"A www.example.com"}) {
		t.Fatalf("after dns off %v", got)
	}
	if st := f.status(zid); len(st.Records) != 0 || st.DNS != nil {
		t.Fatalf("status after off %+v", st)
	}

	// Zone deleted: its records go too.
	z.DNS, z.Revision = &apiv1.ZoneDNS{ProviderID: f.prov.ID}, 4
	f.put(apiv1.ResourceZone, zid, z)
	f.pass(false)
	if len(f.dns.AddressNames()) != 5 {
		t.Fatalf("re-created %v", f.dns.AddressNames())
	}
	f.del(apiv1.ResourceZone, zid)
	f.pass(false)
	if got := f.dns.AddressNames(); !slices.Equal(got, []string{"A www.example.com"}) {
		t.Fatalf("after zone delete %v", got)
	}
	if _, err := f.svc.Status(f.ctx, zid); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("status of a deleted zone: %v", err)
	}
	if len(f.alerts.open) != 0 {
		t.Fatalf("alerts left %+v", f.alerts.open)
	}
}

// TestProviderErrorBackoff: a failing provider puts records in error
// (alert) and retries them only after the backoff, which grows; a manual
// sync retries at once; recovery clears the error.
func TestProviderErrorBackoff(t *testing.T) {
	f := newFixture(t)
	lk := f.node("sfo-lookup-01", f.sfo, apiv1.RoleLookup, "203.0.113.10", "")
	zid := apiv1.NewID(apiv1.PrefixZone)
	f.zone(zid, []string{lk.ID}, &apiv1.ZoneDNS{ProviderID: f.prov.ID})
	f.dns.SetFailing(true)
	f.pass(false)
	st := f.status(zid)
	if r := record(st, "sfo.cdn.example.com", "A"); r.State != apiv1.ZoneDNSError || !strings.Contains(r.Reason, "503") || st.LastError == "" {
		t.Fatalf("error %+v / %q", r, st.LastError)
	}
	if !f.alerts.has(apiv1.AlertZoneDNSError + ":" + zid) {
		t.Fatal("no error alert")
	}
	if st.NextSync == nil || !st.NextSync.Equal(f.now.Add(time.Minute)) {
		t.Fatalf("next sync %v", st.NextSync)
	}
	calls := f.dns.Calls("fail")
	f.now = f.now.Add(30 * time.Second)
	f.pass(false)
	if f.dns.Calls("fail") != calls {
		t.Fatal("retried during backoff")
	}
	f.now = f.now.Add(31 * time.Second)
	f.pass(false)
	if f.dns.Calls("fail") == calls {
		t.Fatal("not retried after backoff")
	}
	if b := f.svc.retry[recKey{zid, "sfo.cdn.example.com", "A"}]; b.fails != 2 || !b.next.Equal(f.now.Add(2*time.Minute)) {
		t.Fatalf("backoff %+v", b)
	}
	f.dns.SetFailing(false)
	st, err := f.svc.Sync(f.ctx, zid) // manual: no wait
	if err != nil {
		t.Fatal(err)
	}
	if r := record(st, "sfo.cdn.example.com", "A"); r.State != apiv1.ZoneDNSInSync || st.LastError != "" {
		t.Fatalf("recovered %+v", st)
	}
	if f.alerts.has(apiv1.AlertZoneDNSError + ":" + zid) {
		t.Fatal("error alert not resolved")
	}
}

// TestUncoveredNameAndKick: a name outside the provider's zones is an
// error with the reason; change-triggered passes are skipped while
// nothing the zones want changed.
func TestUncoveredNameAndKick(t *testing.T) {
	f := newFixture(t)
	lk := f.node("sfo-lookup-01", f.sfo, apiv1.RoleLookup, "203.0.113.10", "")
	zid := apiv1.NewID(apiv1.PrefixZone)
	z := f.zone(zid, []string{lk.ID}, &apiv1.ZoneDNS{ProviderID: f.prov.ID})
	z.Hostname, z.EdgeDomain = "sfo.cdn.example.org", "cdn.example.org"
	f.put(apiv1.ResourceZone, zid, z)
	f.pass(false)
	if r := record(f.status(zid), "sfo.cdn.example.org", "A"); r.State != apiv1.ZoneDNSError || !strings.Contains(r.Reason, "none of DNS provider cf's zones") {
		t.Fatalf("uncovered %+v", r)
	}
	z.Hostname, z.EdgeDomain = "sfo.cdn.example.com", "cdn.example.com"
	f.put(apiv1.ResourceZone, zid, z)
	if err := f.svc.pass(f.ctx, "", false, true); err != nil {
		t.Fatal(err)
	}
	if got := f.dns.Address("sfo.cdn.example.com", "A"); len(got) != 1 {
		t.Fatalf("change pass %v", got)
	}
	f.dns.SetAddress("sfo.cdn.example.com", "A", "198.51.100.1") // drift; nothing the zones want changed
	if err := f.svc.pass(f.ctx, "", false, true); err != nil {
		t.Fatal(err)
	}
	if got := f.dns.Address("sfo.cdn.example.com", "A"); !slices.Equal(got, []string{"198.51.100.1"}) {
		t.Fatalf("unchanged change pass ran: %v", got)
	}
	f.pass(false) // the interval pass repairs drift of managed records
	if got := f.dns.Address("sfo.cdn.example.com", "A"); !slices.Equal(got, []string{"203.0.113.10"}) {
		t.Fatalf("drift kept %v", got)
	}
}

// TestRun: the lifecycle service passes at start and on Kick.
func TestRun(t *testing.T) {
	f := newFixture(t)
	f.svc = New(auth.Static(f.st), Options{DNS: f.acme, Reach: func(*store.ReadTx) (map[string]apiv1.NodeReach, error) { return f.reach, nil }})
	lk := f.node("sfo-lookup-01", f.sfo, apiv1.RoleLookup, "203.0.113.10", "")
	zid := apiv1.NewID(apiv1.PrefixZone)
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan error, 1)
	go func() { done <- f.svc.Run(ctx) }()
	defer func() { cancel(); <-done }()
	f.zone(zid, []string{lk.ID}, &apiv1.ZoneDNS{ProviderID: f.prov.ID})
	deadline := time.Now().Add(10 * time.Second)
	for len(f.dns.Address("sfo.cdn.example.com", "A")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no record after Kick")
		}
		f.svc.Kick()
		time.Sleep(20 * time.Millisecond)
	}
}

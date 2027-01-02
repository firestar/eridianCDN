package dnsrecords

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Site DNS (contract v51 section 5.2): record planning and reconciling.

// site stores a valid site service on domains with delivery.dns d,
// targeting site of the fixture.
func (f *fixture) site(id string, domains []string, site string, d *apiv1.ZoneDNS) apiv1.Service {
	f.t.Helper()
	sv := f.siteSpec(id, domains, site, d)
	f.put(apiv1.ResourceService, id, sv)
	return sv
}

// siteSpec is site without storing it (a draft's service).
func (f *fixture) siteSpec(id string, domains []string, site string, d *apiv1.ZoneDNS) apiv1.Service {
	f.t.Helper()
	req := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "app-" + id[len(id)-6:], Domains: domains,
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTPS},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "app", Kind: apiv1.EndpointUpstream,
			URL: "https://app.internal:8443"}}},
		Targets:  apiv1.ServiceTargets{SiteIDs: []string{site}},
		Delivery: &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, DNS: d}}
	sv := req.Service(id, 1)
	if err := sv.Validate(); err != nil {
		f.t.Fatal(err)
	}
	return sv
}

// siteFixture adds live and edge feature views to the fixture's service.
type siteFixture struct {
	*fixture
	down    map[string]bool // not live
	without map[string]bool // known to lack site delivery
	silent  map[string]bool // never reported features (before v47)
}

func newSiteFixture(t *testing.T) *siteFixture {
	f := &siteFixture{fixture: newFixture(t), down: map[string]bool{}, without: map[string]bool{}, silent: map[string]bool{}}
	f.svc.opts.Live = func(id string) bool { return !f.down[id] }
	f.svc.opts.EdgeReports = func(id string) (apiv1.EdgeReport, bool) {
		if f.silent[id] {
			return apiv1.EdgeReport{}, false
		}
		if f.without[id] {
			return apiv1.EdgeReport{}, true // an older edge: reports no features
		}
		return apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureSite}}, true
	}
	return f
}

func (f *siteFixture) serviceStatus(id string) apiv1.ServiceDNSStatus {
	f.t.Helper()
	st, err := f.svc.ServiceStatus(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func srecord(st apiv1.ServiceDNSStatus, name, typ string) apiv1.ZoneDNSRecord {
	return record(apiv1.ZoneDNSStatus{Records: st.Records}, name, typ)
}

func (f *siteFixture) wantAddr(name, typ string, want ...string) {
	f.t.Helper()
	if got := f.dns.Address(name, typ); !slices.Equal(got, want) {
		f.t.Fatalf("%s %s = %v, want %v", name, typ, got, want)
	}
}

// TestSiteDNSPlan: every domain, the apex included, gets A (and AAAA) of
// the edges serving the site: delivered (site targets), approved, active,
// not in maintenance, live and with site delivery. Held, draining,
// offline, failing-over, unsupported, other-site and lookup nodes are not
// listed. Rows are owner_kind service. An edge that goes offline or is
// held leaves the set; with no edge left the records keep their last
// values (kept, alert service_dns_no_edge) and come back with the edge.
func TestSiteDNSPlan(t *testing.T) {
	f := newSiteFixture(t)
	e1 := f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "2001:db8::11")
	e2 := f.node("sfo-edge-02", f.sfo, apiv1.RoleEdge, "203.0.113.12", "")
	held := f.node("sfo-edge-03", f.sfo, apiv1.RoleEdge, "203.0.113.13", "")
	held.Delivery = apiv1.DeliveryHeld
	f.put(apiv1.ResourceNode, held.ID, held)
	drain := f.node("sfo-edge-04", f.sfo, apiv1.RoleEdge, "203.0.113.14", "")
	drain.Delivery = apiv1.DeliveryDraining
	f.put(apiv1.ResourceNode, drain.ID, drain)
	maint := f.node("sfo-edge-05", f.sfo, apiv1.RoleEdge, "203.0.113.15", "")
	maint.Maintenance = true
	f.put(apiv1.ResourceNode, maint.ID, maint)
	off := f.node("sfo-edge-06", f.sfo, apiv1.RoleEdge, "203.0.113.16", "")
	f.down[off.ID] = true
	silent := f.node("sfo-edge-08", f.sfo, apiv1.RoleEdge, "203.0.113.18", "")
	f.silent[silent.ID] = true
	old := f.node("sfo-edge-07", f.sfo, apiv1.RoleEdge, "203.0.113.17", "")
	f.without[old.ID] = true
	f.node("lax-edge-01", f.lax, apiv1.RoleEdge, "203.0.113.20", "")
	f.node("sfo-lookup-01", f.sfo, apiv1.RoleLookup, "203.0.113.30", "")

	sid := apiv1.NewID(apiv1.PrefixService)
	sv := f.site(sid, []string{"example.com", "www.example.com"}, f.sfo, &apiv1.ZoneDNS{ProviderID: f.prov.ID})
	f.pass(false)
	for _, name := range []string{"example.com", "www.example.com"} {
		f.wantAddr(name, "A", "203.0.113.11", "203.0.113.12")
		f.wantAddr(name, "AAAA", "2001:db8::11")
		if got := f.dns.Address(name, "CNAME"); len(got) != 0 {
			t.Fatalf("CNAME written for %s: %v", name, got)
		}
	}
	st := f.serviceStatus(sid)
	r := srecord(st, "example.com", "A")
	wantIDs := []string{e1.ID, e2.ID}
	slices.Sort(wantIDs) // node IDs are random; the record lists them sorted
	if r.Role != apiv1.ZoneDNSRoleSite || r.State != apiv1.ZoneDNSInSync || !r.Managed || !slices.Equal(r.NodeIDs, wantIDs) {
		t.Fatalf("apex record %+v", r)
	}
	if st.InSync != 4 || st.Pending != 0 || st.Schema != apiv1.SchemaServiceDNSStatus || st.DNS == nil || st.DNS.TTL != apiv1.DefaultSiteDNSTTL ||
		st.ProviderName != "cf" || st.LastSync == nil {
		t.Fatalf("status %+v", st)
	}
	var kinds []string
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		rows, err := r.Query(`SELECT DISTINCT owner_kind FROM dns_managed_records WHERE zone_id = ?`, sid)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				return err
			}
			kinds = append(kinds, k)
		}
		return rows.Err()
	}); err != nil || !slices.Equal(kinds, []string{"service"}) {
		t.Fatalf("owner_kind %v %v", kinds, err)
	}

	// e1 goes offline: its A and the only AAAA leave the set.
	f.down[e1.ID] = true
	f.pass(false)
	f.wantAddr("example.com", "A", "203.0.113.12")
	f.wantAddr("example.com", "AAAA")
	// e2 is held: no edge may serve the site. The records keep their
	// last values, nothing is written, the no-edge alert is raised.
	e2.Delivery = apiv1.DeliveryHeld
	f.put(apiv1.ResourceNode, e2.ID, e2)
	f.pass(false)
	f.wantAddr("example.com", "A", "203.0.113.12")
	f.wantAddr("www.example.com", "A", "203.0.113.12")
	st = f.serviceStatus(sid)
	if r := srecord(st, "example.com", "A"); r.State != apiv1.ZoneDNSKept || !slices.Equal(r.Wanted, []string{"203.0.113.12"}) ||
		!strings.Contains(r.Reason, "keeps its last values") || len(r.NodeIDs) != 0 {
		t.Fatalf("kept %+v", r)
	}
	key := apiv1.AlertServiceDNSNoEdge + ":" + sid
	if !f.alerts.has(key) || f.alerts.open[key].Source != apiv1.AlertSourceServiceDNS || f.alerts.open[key].Subject.Kind != apiv1.ResourceService {
		t.Fatalf("no-edge alert %+v", f.alerts.open)
	}
	// A second pass keeps them too (never an empty set).
	f.pass(true)
	f.wantAddr("example.com", "A", "203.0.113.12")
	// e1 comes back: A and AAAA return, the alert resolves.
	f.down[e1.ID] = false
	f.pass(false)
	f.wantAddr("example.com", "A", "203.0.113.11")
	f.wantAddr("example.com", "AAAA", "2001:db8::11")
	if f.alerts.has(key) {
		t.Fatal("no-edge alert stays open")
	}
	// e2 is released: both edges listed. e2 then drains, and later goes
	// into maintenance: each time it leaves the set and comes back after.
	active := e1.Delivery
	setE2 := func(delivery apiv1.DeliveryState, maintenance bool, want ...string) {
		t.Helper()
		e2.Delivery, e2.Maintenance = delivery, maintenance
		f.put(apiv1.ResourceNode, e2.ID, e2)
		f.pass(false)
		f.wantAddr("example.com", "A", want...)
		f.wantAddr("www.example.com", "A", want...)
	}
	setE2(active, false, "203.0.113.11", "203.0.113.12")
	setE2(apiv1.DeliveryDraining, false, "203.0.113.11")
	setE2(active, false, "203.0.113.11", "203.0.113.12")
	setE2(active, true, "203.0.113.11")
	setE2(active, false, "203.0.113.11", "203.0.113.12")
	setE2(apiv1.DeliveryHeld, false, "203.0.113.11")
	// IPv4 only: the AAAA sets Eridian wrote go.
	sv.Delivery.DNS.Families = apiv1.DNSFamiliesIPv4
	sv.Revision = 2
	f.put(apiv1.ResourceService, sid, sv)
	f.pass(false)
	f.wantAddr("example.com", "AAAA")
	f.wantAddr("www.example.com", "AAAA")
	f.wantAddr("www.example.com", "A", "203.0.113.11")
	// A domain dropped from the service loses its records; dropping
	// delivery.dns removes the rest.
	sv.Domains, sv.Revision = []string{"example.com"}, 3
	f.put(apiv1.ResourceService, sid, sv)
	f.pass(false)
	f.wantAddr("www.example.com", "A")
	f.wantAddr("example.com", "A", "203.0.113.11")
	// Dropping delivery.dns removes the rest; so does deleting the service.
	sv.Delivery.DNS, sv.Revision = nil, 4
	f.put(apiv1.ResourceService, sid, sv)
	f.pass(false)
	f.wantAddr("example.com", "A")
	f.del(apiv1.ResourceService, sid)
	f.pass(false)
	f.wantAddr("example.com", "A")
	if _, err := f.svc.ServiceStatus(f.ctx, sid); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("status of a deleted service: %v", err)
	}
}

// TestSiteDNSConflictAdopt: a record already there with other values is a
// conflict (alert service_dns_conflict) until adopted; adopt on the
// service takes it over at once. A zone hostname that a stored site also
// lists stays the zone's.
func TestSiteDNSConflictAdopt(t *testing.T) {
	f := newSiteFixture(t)
	f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "")
	f.dns.SetAddress("www.example.com", "A", "198.51.100.7")
	sid := apiv1.NewID(apiv1.PrefixService)
	sv := f.site(sid, []string{"www.example.com", "app.example.com"}, f.sfo, &apiv1.ZoneDNS{ProviderID: f.prov.ID, Families: apiv1.DNSFamiliesIPv4})
	f.pass(false)
	f.wantAddr("www.example.com", "A", "198.51.100.7")
	f.wantAddr("app.example.com", "A", "203.0.113.11")
	st := f.serviceStatus(sid)
	if r := srecord(st, "www.example.com", "A"); r.State != apiv1.ZoneDNSConflict || r.Managed || st.Conflicts != 1 {
		t.Fatalf("conflict %+v", st)
	}
	if !f.alerts.has(apiv1.AlertServiceDNSConflict + ":" + sid) {
		t.Fatalf("conflict alert %+v", f.alerts.open)
	}
	if _, err := f.svc.ServiceAdopt(f.ctx, owner, sid, apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: "nope.example.com", Type: "A"}); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("adopt of an unwanted name: %v", err)
	}
	st, err := f.svc.ServiceAdopt(f.ctx, owner, sid, apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: "WWW.example.com", Type: "A"})
	if err != nil || srecord(st, "www.example.com", "A").State != apiv1.ZoneDNSInSync {
		t.Fatalf("adopt %v %+v", err, st)
	}
	f.wantAddr("www.example.com", "A", "203.0.113.11")
	if f.alerts.has(apiv1.AlertServiceDNSConflict + ":" + sid) {
		t.Fatal("conflict alert stays open")
	}
	var adopted bool
	_ = f.st.View(f.ctx, func(r *store.ReadTx) error {
		evs, err := r.Events(store.EventQuery{Type: "service.dns_adopted", Limit: 1000})
		for _, e := range evs {
			adopted = adopted || (e.Type == "service.dns_adopted" && e.Subject.ID == sid)
		}
		return err
	})
	if !adopted {
		t.Fatal("service.dns_adopted not audited")
	}

	// Adopt on the service: an existing set is replaced without asking.
	f.dns.SetAddress("api.example.com", "A", "198.51.100.8")
	sv.Domains = append(sv.Domains, "api.example.com")
	sv.Delivery.DNS.Adopt, sv.Revision = true, 2
	f.put(apiv1.ResourceService, sid, sv)
	f.pass(false)
	f.wantAddr("api.example.com", "A", "203.0.113.11")

	// Stored data with a zone hostname that is also a site domain (the
	// write is refused with 409 now): the zone keeps the name.
	lk := f.node("sfo-lookup-01", f.sfo, apiv1.RoleLookup, "203.0.113.30", "")
	zid := apiv1.NewID(apiv1.PrefixZone)
	z := f.zone(zid, []string{lk.ID}, &apiv1.ZoneDNS{ProviderID: f.prov.ID})
	sv.Domains, sv.Revision = append(sv.Domains, z.Hostname), 3
	f.put(apiv1.ResourceService, sid, sv)
	f.pass(false)
	f.wantAddr(z.Hostname, "A", "203.0.113.30")
	if r := srecord(f.serviceStatus(sid), z.Hostname, "A"); r.Name != "" {
		t.Fatalf("site wants the zone hostname: %+v", r)
	}
}

// TestSiteDNSPreview: a draft names what its DNS would change before it
// is published.
func TestSiteDNSPreview(t *testing.T) {
	f := newSiteFixture(t)
	f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "")
	sid := apiv1.NewID(apiv1.PrefixService)
	next := f.siteSpec(sid, []string{"example.com"}, f.sfo, &apiv1.ZoneDNS{ProviderID: f.prov.ID}) // a new service: only the draft
	var probs []apiv1.ValidationProblem
	if err := f.st.View(f.ctx, func(r *store.ReadTx) (err error) {
		probs, err = f.svc.PreviewSite(r, nil, next)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(probs) != 1 || probs[0].Details["reason"] != "site_dns_change" || probs[0].Details["values"] != "203.0.113.11" ||
		!strings.Contains(probs[0].Message, "example.com A will be set to 203.0.113.11 (sfo-edge-01), now none") || probs[0].Severity != apiv1.SeverityWarning {
		t.Fatalf("preview %+v", probs)
	}
	// Published and in sync: turning DNS off names the records it removes.
	f.put(apiv1.ResourceService, sid, next)
	f.pass(false)
	off := next
	off.Delivery = &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, MaxBodyBytes: apiv1.DefaultSiteMaxBody}
	if err := f.st.View(f.ctx, func(r *store.ReadTx) (err error) {
		probs, err = f.svc.PreviewSite(r, &next, off)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(probs) != 1 || probs[0].Details["reason"] != "site_dns_remove" || probs[0].Details["name"] != "example.com" {
		t.Fatalf("remove preview %+v", probs)
	}
	// Files services without DNS have nothing to preview.
	plain := next
	plain.Delivery = nil
	if err := f.st.View(f.ctx, func(r *store.ReadTx) (err error) {
		probs, err = f.svc.PreviewSite(r, nil, plain)
		return err
	}); err != nil || len(probs) != 0 {
		t.Fatalf("files preview %v %+v", err, probs)
	}
}

// TestSiteDNSUnreadableService: the records of a stored service that does
// not decode or validate are left alone (not removed, not written, one
// warning per pass); once it reads again they are managed as before, and
// they go when the service is really deleted.
func TestSiteDNSUnreadableService(t *testing.T) {
	for _, c := range []struct {
		name   string
		broken func(sv apiv1.Service) any
	}{
		{"undecodable", func(apiv1.Service) any { return json.RawMessage(`{"domains":5}`) }},
		{"invalid", func(sv apiv1.Service) any {
			sv.Delivery = sv.Delivery.Clone()
			sv.Delivery.Mode = "future"
			return sv
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newSiteFixture(t)
			var logs bytes.Buffer
			f.svc.log = slog.New(slog.NewTextHandler(&logs, nil))
			e1 := f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "2001:db8::11")
			f.node("sfo-edge-02", f.sfo, apiv1.RoleEdge, "203.0.113.12", "")
			sid := apiv1.NewID(apiv1.PrefixService)
			domains := []string{"example.com", "www.example.com"}
			sv := f.site(sid, domains, f.sfo, &apiv1.ZoneDNS{ProviderID: f.prov.ID})
			f.pass(false)

			f.put(apiv1.ResourceService, sid, c.broken(sv))
			f.down[e1.ID] = true // would change the set if the service were read
			for i, pass := range []func(){
				func() { f.pass(false) },
				func() { f.pass(true) },
				func() {
					if err := f.svc.pass(f.ctx, sid, true, false); err != nil {
						t.Fatal(err)
					}
				},
			} {
				logs.Reset()
				pass()
				for _, name := range domains {
					f.wantAddr(name, "A", "203.0.113.11", "203.0.113.12")
					f.wantAddr(name, "AAAA", "2001:db8::11")
				}
				if n := strings.Count(logs.String(), "stored services cannot be read"); n != 1 || !strings.Contains(logs.String(), sid) {
					t.Fatalf("pass %d: %d warnings: %s", i, n, logs.String())
				}
			}

			// Readable again: the rows are still Eridian's.
			f.down[e1.ID] = false
			f.put(apiv1.ResourceService, sid, sv)
			logs.Reset()
			f.pass(false)
			if st := f.serviceStatus(sid); st.InSync != 4 || strings.Contains(logs.String(), "cannot be read") {
				t.Fatalf("readable again: %+v, log %s", st, logs.String())
			}
			f.del(apiv1.ResourceService, sid)
			f.pass(false)
			for _, name := range domains {
				f.wantAddr(name, "A")
				f.wantAddr(name, "AAAA")
			}
		})
	}
}

// wantKept checks that record name typ keeps want at the provider, in
// state kept, with the no-edge alert open.
func (f *siteFixture) wantKept(sid, name, typ string, want ...string) {
	f.t.Helper()
	f.wantAddr(name, typ, want...)
	r := srecord(f.serviceStatus(sid), name, typ)
	if r.State != apiv1.ZoneDNSKept || !r.Managed || !slices.Equal(r.Wanted, want) || len(r.NodeIDs) != 0 {
		f.t.Fatalf("%s %s not kept: %+v", name, typ, r)
	}
	if !f.alerts.has(apiv1.AlertServiceDNSNoEdge + ":" + sid) {
		f.t.Fatalf("no no-edge alert: %+v", f.alerts.open)
	}
}

// TestSiteDNSKeepsIPv6OnlySite: an AAAA-only site whose eligible edge has
// no known public address any more keeps its AAAA set.
func TestSiteDNSKeepsIPv6OnlySite(t *testing.T) {
	f := newSiteFixture(t)
	e1 := f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "", "2001:db8::11")
	sid := apiv1.NewID(apiv1.PrefixService)
	f.site(sid, []string{"example.com"}, f.sfo, &apiv1.ZoneDNS{ProviderID: f.prov.ID})
	f.pass(false)
	f.wantAddr("example.com", "AAAA", "2001:db8::11")
	// No A was ever written: nothing to keep, no alert.
	if r := srecord(f.serviceStatus(sid), "example.com", "A"); r.State != apiv1.ZoneDNSNoAddress || !slices.Equal(r.NodeIDs, []string{e1.ID}) {
		t.Fatalf("A %+v", r)
	}
	key := apiv1.AlertServiceDNSNoEdge + ":" + sid
	if f.alerts.has(key) {
		t.Fatalf("alert %+v", f.alerts.open)
	}

	reach := f.reach[e1.ID]
	delete(f.reach, e1.ID)
	for range 2 {
		f.pass(false)
		f.wantKept(sid, "example.com", "AAAA", "2001:db8::11")
		f.wantAddr("example.com", "A")
	}
	reach.Addresses[0].Public = "[2001:db8::12]:7405"
	f.reach[e1.ID] = reach
	f.pass(false)
	f.wantAddr("example.com", "AAAA", "2001:db8::12")
	if f.alerts.has(key) {
		t.Fatal("no-edge alert stays open")
	}
}

// failFamily fails writes of non-empty sets of type typ.
type failFamily struct {
	DNS
	typ string
}

func (d *failFamily) SetZoneAddressRecords(ctx context.Context, id, zoneID, name, typ string, values []string, ttl int) error {
	if typ == d.typ && len(values) > 0 {
		return apiv1.NewError(apiv1.CodeUnavailable, "write refused")
	}
	return d.DNS.SetZoneAddressRecords(ctx, id, zoneID, name, typ, values, ttl)
}

// TestSiteDNSKeepsFamily: with dual stack, records of a family no
// eligible edge has an address of are removed while the other family is
// live (only once that set exists); when no family has an address both
// keep their last set and raise the alert. An edge lists only under the
// families it has.
func TestSiteDNSKeepsFamily(t *testing.T) {
	f := newSiteFixture(t)
	e1 := f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "2001:db8::11")
	sid := apiv1.NewID(apiv1.PrefixService)
	f.site(sid, []string{"example.com"}, f.sfo, &apiv1.ZoneDNS{ProviderID: f.prov.ID})
	f.pass(false)
	key := apiv1.AlertServiceDNSNoEdge + ":" + sid
	set := func(public string) {
		f.reach[e1.ID] = apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: e1.ID,
			Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleEdgeHTTPS, Public: public}}}
	}

	// No address in any family: both sets stay, with the alert.
	delete(f.reach, e1.ID)
	for range 2 {
		f.pass(false)
		f.wantKept(sid, "example.com", "A", "203.0.113.11")
		f.wantKept(sid, "example.com", "AAAA", "2001:db8::11")
	}
	// IPv6 only, at a new address: the A set goes, no alert.
	set("[2001:db8::12]:443")
	for range 2 {
		f.pass(false)
		f.wantAddr("example.com", "A")
		f.wantAddr("example.com", "AAAA", "2001:db8::12")
		if f.alerts.has(key) {
			t.Fatal("no-edge alert while AAAA is live")
		}
	}
	// Then IPv4 only, but the A set cannot be written: the AAAA set stays
	// until it can, so the domain never has no records.
	set("203.0.113.12:443")
	real := f.svc.opts.DNS
	f.svc.opts.DNS = &failFamily{DNS: real, typ: "A"}
	for range 2 {
		f.pass(true)
		f.wantAddr("example.com", "A")
		f.wantAddr("example.com", "AAAA", "2001:db8::12")
	}
	f.svc.opts.DNS = real
	f.pass(true)
	f.wantAddr("example.com", "A", "203.0.113.12")
	f.wantAddr("example.com", "AAAA")
	// A second edge brings IPv6 back: each record names its own edges.
	e2 := f.node("sfo-edge-02", f.sfo, apiv1.RoleEdge, "", "2001:db8::22")
	f.pass(false)
	f.wantAddr("example.com", "A", "203.0.113.12")
	f.wantAddr("example.com", "AAAA", "2001:db8::22")
	st := f.serviceStatus(sid)
	if a, aaaa := srecord(st, "example.com", "A"), srecord(st, "example.com", "AAAA"); st.InSync != 2 ||
		!slices.Equal(a.NodeIDs, []string{e1.ID}) || !slices.Equal(aaaa.NodeIDs, []string{e2.ID}) {
		t.Fatalf("status %+v", st)
	}
	if f.alerts.has(key) {
		t.Fatal("no-edge alert stays open")
	}
}

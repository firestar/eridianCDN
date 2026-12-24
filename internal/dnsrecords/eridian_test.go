package dnsrecords

import (
	"slices"
	"strings"
	"testing"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/hostedtest"
	"eridian/internal/store"
)

// markState overwrites the state of one managed record row (as a failed
// write would leave it).
func (f *fixture) markState(zone, name, typ string, s apiv1.ZoneDNSState) {
	f.t.Helper()
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE dns_managed_records SET state = ? WHERE zone_id = ? AND name = ? AND type = ?`, string(s), zone, name, typ)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

// hosted adds hosted domain example.com on two running nameservers and a
// DNS provider of kind eridian for it to the fixture.
func (f *fixture) hosted() (*hostedtest.Env, apiv1.DNSProvider) {
	f.t.Helper()
	env := hostedtest.New(f.t, f.st, "example.com", 2)
	f.acme.UseHosted(env.Hosted)
	p, err := f.acme.Create(f.ctx, owner, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "hosted", Kind: apiv1.DNSEridian,
		Zones: []string{"example.com"}})
	if err != nil {
		f.t.Fatal(err)
	}
	return env, p
}

// served waits until both nameservers answer the domain's serial and
// returns what the first answers for name's typ.
func served(t *testing.T, env *hostedtest.Env, name string, typ uint16) []string {
	t.Helper()
	if err := env.WaitSerial(env.Current().Serial); err != nil {
		t.Fatal(err)
	}
	var first []string
	for i, sv := range env.Servers {
		got, _, err := sv.Query(name, typ)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if i == 0 {
			first = got
		} else if !slices.Equal(got, first) {
			t.Fatalf("%s answers %v, %s %v", env.Servers[0].Name, first, sv.Name, got)
		}
	}
	return first
}

// TestEridianZoneRecords: a zone whose DNS provider is kind eridian gets
// its address records as sets owned by the zone in the hosted domain,
// answered by the nameservers: create, update, conflict with a user set,
// adopt, equal values adopted silently (and locked), removal when the
// zone stops managing DNS. The hosted domain cannot be deleted while the
// zone uses it, and the refusal names the zone.
func TestEridianZoneRecords(t *testing.T) {
	f := newFixture(t)
	env, p := f.hosted()
	lk := f.node("sfo-lookup-01", f.sfo, apiv1.RoleLookup, "203.0.113.10", "")
	f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "")
	// A user set the zone will want later with other values (conflict)
	// and one with the same values (adopted silently); a user set the
	// zone never wants (left alone).
	for _, c := range [][3]string{{"sfo-edge-02.cdn", "198.51.100.7"}, {"sfo-edge-03.cdn", "203.0.113.13"}, {"www", "198.51.100.80"}} {
		if err := env.UserSet(c[0], apiv1.RecordA, c[1]); err != nil {
			t.Fatal(err)
		}
	}
	zid := apiv1.NewID(apiv1.PrefixZone)
	z := f.zone(zid, []string{lk.ID}, &apiv1.ZoneDNS{ProviderID: p.ID})

	f.pass(false)
	st := f.status(zid)
	if st.ProviderKind != apiv1.DNSEridian || st.InSync != 2 || st.Conflicts != 0 || st.Errors != 0 {
		t.Fatalf("status %+v", st)
	}
	for name, want := range map[string]string{"sfo.cdn": "203.0.113.10", "sfo-edge-01.cdn": "203.0.113.11"} {
		rs := env.Set(name, apiv1.RecordA)
		if rs == nil || rs.Owner != apiv1.OwnerZone || rs.OwnerRef != zid || !slices.Equal(rs.Values, []string{want}) || rs.TTL != apiv1.DefaultZoneDNSTTL {
			t.Fatalf("%s: %+v", name, rs)
		}
		if got := served(t, env, name+".example.com", dns.TypeA); !slices.Equal(got, []string{want}) {
			t.Fatalf("%s answered %v", name, got)
		}
	}
	if h := env.History(); h[0].Kind != apiv1.HistoryZone {
		t.Fatalf("history %+v", h[0])
	}
	// The records editor refuses to change them, naming the zone.
	err := env.UserSet("sfo.cdn", apiv1.RecordA, "192.0.2.1")
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), zid) {
		t.Fatalf("user change of a zone set: %v", err)
	}

	// Two more edges: one meets a user set with other values (conflict,
	// left alone), one a user set with its own value (adopted, locked).
	f.node("sfo-edge-02", f.sfo, apiv1.RoleEdge, "203.0.113.12", "")
	f.node("sfo-edge-03", f.sfo, apiv1.RoleEdge, "203.0.113.13", "")
	f.pass(false)
	st = f.status(zid)
	if r := record(st, "sfo-edge-02.cdn.example.com", "A"); r.State != apiv1.ZoneDNSConflict || r.Managed || !slices.Equal(r.Found, []string{"198.51.100.7"}) {
		t.Fatalf("conflict %+v", r)
	}
	if rs := env.Set("sfo-edge-02.cdn", apiv1.RecordA); rs.Owner != apiv1.OwnerUser || rs.Values[0] != "198.51.100.7" {
		t.Fatalf("conflicting user set changed: %+v", rs)
	}
	if !f.alerts.has(apiv1.AlertZoneDNSConflict + ":" + zid) {
		t.Fatal("no conflict alert")
	}
	if r := record(st, "sfo-edge-03.cdn.example.com", "A"); r.State != apiv1.ZoneDNSInSync || !r.Managed {
		t.Fatalf("silent adopt %+v", r)
	}
	if rs := env.Set("sfo-edge-03.cdn", apiv1.RecordA); rs.Owner != apiv1.OwnerZone || rs.OwnerRef != zid {
		t.Fatalf("equal values not taken over: %+v", rs)
	}
	// Adopting the conflict takes the user set over.
	if _, err := f.svc.Adopt(f.ctx, owner, zid, apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: "sfo-edge-02.cdn.example.com", Type: "A"}); err != nil {
		t.Fatal(err)
	}
	if rs := env.Set("sfo-edge-02.cdn", apiv1.RecordA); rs.Owner != apiv1.OwnerZone || !slices.Equal(rs.Values, []string{"203.0.113.12"}) {
		t.Fatalf("adopted %+v", rs)
	}
	if got := served(t, env, "sfo-edge-02.cdn.example.com", dns.TypeA); !slices.Equal(got, []string{"203.0.113.12"}) {
		t.Fatalf("adopted record answered %v", got)
	}

	// A new lookup address updates the owned set; a second pass with
	// nothing new writes nothing (same serial).
	r := f.reach[lk.ID]
	r.Addresses[0].Public = "203.0.113.50:80"
	f.reach[lk.ID] = r
	f.pass(false)
	if got := served(t, env, "sfo.cdn.example.com", dns.TypeA); !slices.Equal(got, []string{"203.0.113.50"}) {
		t.Fatalf("updated record answered %v", got)
	}
	serial := env.Current().Serial
	f.pass(true)
	if env.Current().Serial != serial {
		t.Fatal("a pass without changes moved the serial")
	}

	// The hosted domain is in use: deleting it is refused naming the zone.
	err = env.Hosted.Delete(f.ctx, owner, env.Domain.ID, env.Current().Revision)
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "zone route(s) "+zid) || !strings.Contains(err.Error(), p.ID) {
		t.Fatalf("delete of a domain in use: %v", err)
	}

	// DNS off: the zone's sets go; user sets stay.
	z.DNS, z.Revision = nil, 2
	f.put(apiv1.ResourceZone, zid, z)
	f.pass(false)
	for _, n := range []string{"sfo.cdn", "sfo-edge-01.cdn", "sfo-edge-02.cdn", "sfo-edge-03.cdn"} {
		if rs := env.Set(n, apiv1.RecordA); rs != nil {
			t.Fatalf("%s kept after DNS off: %+v", n, rs)
		}
	}
	if rs := env.Set("www", apiv1.RecordA); rs == nil || rs.Owner != apiv1.OwnerUser {
		t.Fatalf("user set touched: %+v", rs)
	}
	if got, rc, _ := env.Servers[1].Query("sfo.cdn.example.com", dns.TypeA); len(got) != 0 || rc != dns.RcodeNameError {
		if err := env.WaitSerial(env.Current().Serial); err != nil {
			t.Fatal(err)
		}
		if got, rc, _ = env.Servers[1].Query("sfo.cdn.example.com", dns.TypeA); len(got) != 0 || rc != dns.RcodeNameError {
			t.Fatalf("removed record still answered %v (rcode %d)", got, rc)
		}
	}
}

// TestZoneMovesToHostedDomain: a zone switched from Cloudflare to a hosted
// domain gets its records in the hosted domain first; the Cloudflare
// records stay until the operator confirms (removal refused while the
// new records are not in sync), then go. Moving back takes over the kept
// records.
func TestZoneMovesToHostedDomain(t *testing.T) {
	f := newFixture(t)
	env, p := f.hosted()
	lk := f.node("sfo-lookup-01", f.sfo, apiv1.RoleLookup, "203.0.113.10", "")
	f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "")
	zid := apiv1.NewID(apiv1.PrefixZone)
	z := f.zone(zid, []string{lk.ID}, &apiv1.ZoneDNS{ProviderID: f.prov.ID})
	f.pass(false)
	if got := f.dns.Address("sfo.cdn.example.com", "A"); !slices.Equal(got, []string{"203.0.113.10"}) {
		t.Fatalf("cloudflare record %v", got)
	}
	cfCalls := f.dns.Calls("cf.delete")

	// Move to the hosted domain.
	z.DNS, z.Revision = &apiv1.ZoneDNS{ProviderID: p.ID}, 2
	f.put(apiv1.ResourceZone, zid, z)
	f.pass(false)
	if rs := env.Set("sfo.cdn", apiv1.RecordA); rs == nil || rs.Owner != apiv1.OwnerZone || rs.Values[0] != "203.0.113.10" {
		t.Fatalf("hosted record %+v", rs)
	}
	if got := f.dns.Address("sfo.cdn.example.com", "A"); !slices.Equal(got, []string{"203.0.113.10"}) || f.dns.Calls("cf.delete") != cfCalls {
		t.Fatalf("cloudflare record touched before confirmation: %v", got)
	}
	st := f.status(zid)
	if st.InSync != 2 || st.ProviderKind != apiv1.DNSEridian {
		t.Fatalf("status %+v", st)
	}
	var kept []apiv1.ZoneDNSRecord
	for _, r := range st.Records {
		if r.Role == apiv1.ZoneDNSRoleStale {
			kept = append(kept, r)
		}
	}
	if len(kept) != 2 || kept[0].State != apiv1.ZoneDNSRemoving || !strings.Contains(kept[0].Reason, "previous DNS provider cf") ||
		!strings.Contains(kept[0].Reason, "remove_previous=true") {
		t.Fatalf("kept records %+v", kept)
	}
	// Passes keep them.
	f.pass(true)
	if got := f.dns.Address("sfo-edge-01.cdn.example.com", "A"); len(got) != 1 {
		t.Fatal("kept record removed by a pass")
	}
	// The Cloudflare records editor still shows them as the zone's.
	sets, err := f.acme.ListRecords(f.ctx, f.prov.ID, "example.com", acmedns.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sets.Sets {
		if s.Name == "sfo.cdn" && s.Type == apiv1.RecordA && (s.Owner != apiv1.OwnerZone || s.OwnerRef != zid) {
			t.Fatalf("kept record owner at cloudflare: %+v", s)
		}
	}

	// Removal is refused while a new record is not in sync (a provider
	// error at the new provider, say).
	f.markState(zid, "sfo.cdn.example.com", "A", apiv1.ZoneDNSError)
	if _, err := f.svc.RemovePrevious(f.ctx, owner, zid); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "not in sync") {
		t.Fatalf("removal while not in sync: %v", err)
	}
	if got := f.dns.Address("sfo.cdn.example.com", "A"); len(got) != 1 {
		t.Fatal("refused removal touched cloudflare")
	}
	// The next pass brings it back in sync (the lookup moved meanwhile).
	r := f.reach[lk.ID]
	r.Addresses[0].Public = "203.0.113.60:80"
	f.reach[lk.ID] = r
	f.pass(true)
	f.pass(true)
	st, err = f.svc.RemovePrevious(f.ctx, owner, zid)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"sfo.cdn.example.com", "sfo-edge-01.cdn.example.com"} {
		if got := f.dns.Address(n, "A"); len(got) != 0 {
			t.Fatalf("%s kept at cloudflare after confirmation: %v", n, got)
		}
	}
	for _, r := range st.Records {
		if r.Role == apiv1.ZoneDNSRoleStale {
			t.Fatalf("kept record still listed: %+v", r)
		}
	}
	if got := served(t, env, "sfo.cdn.example.com", dns.TypeA); !slices.Equal(got, []string{"203.0.113.60"}) {
		t.Fatalf("hosted answer %v", got)
	}

	// Moving back to Cloudflare: the hosted records stay until confirmed
	// too; Cloudflare gets them again.
	z.DNS, z.Revision = &apiv1.ZoneDNS{ProviderID: f.prov.ID}, 3
	f.put(apiv1.ResourceZone, zid, z)
	f.pass(false)
	if got := f.dns.Address("sfo.cdn.example.com", "A"); !slices.Equal(got, []string{"203.0.113.60"}) {
		t.Fatalf("cloudflare after moving back %v", got)
	}
	if rs := env.Set("sfo.cdn", apiv1.RecordA); rs == nil || rs.Owner != apiv1.OwnerZone {
		t.Fatalf("hosted record removed before confirmation: %+v", rs)
	}
	// And forth again: the kept hosted rows are taken back.
	z.DNS, z.Revision = &apiv1.ZoneDNS{ProviderID: p.ID}, 4
	f.put(apiv1.ResourceZone, zid, z)
	f.pass(false)
	if r := record(f.status(zid), "sfo.cdn.example.com", "A"); r.State != apiv1.ZoneDNSInSync || !r.Managed {
		t.Fatalf("moved back %+v", r)
	}
	if _, err := f.svc.RemovePrevious(f.ctx, owner, zid); err != nil {
		t.Fatal(err)
	}
	if got := f.dns.Address("sfo.cdn.example.com", "A"); len(got) != 0 {
		t.Fatalf("cloudflare kept %v", got)
	}
	if rs := env.Set("sfo.cdn", apiv1.RecordA); rs == nil || rs.Owner != apiv1.OwnerZone {
		t.Fatalf("hosted record lost: %+v", rs)
	}
}

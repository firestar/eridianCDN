package dnshost

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/control"
	"eridian/internal/nsauto"
	"eridian/internal/store"
)

// stored is the stored (not derived) set of a hosted domain (nil: none).
func (f *fixture) stored(id, name string, typ apiv1.RecordType) *apiv1.DNSRecordSet {
	f.t.Helper()
	var out *apiv1.DNSRecordSet
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		sets, err := loadSets(r, id)
		for i := range sets {
			if sets[i].Name == name && sets[i].Type == typ {
				out = &sets[i]
			}
		}
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fixture) count(table string) int {
	f.t.Helper()
	n := 0
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error { return r.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n) }); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// TestAdoptedHostedStays: a set that was there before with the wanted
// values is given back when the name is not needed any more; sets Eridian
// created or an operator let it take over are removed.
func TestAdoptedHostedStays(t *testing.T) {
	f := newFixture(t)
	host := f.server("host", f.sfo, "192.0.2.50", "dns.example.net", nsf)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.ams, "192.0.2.2", "", nsf)
	c := f.server("c", f.ams, "192.0.2.3", "", nsf)
	d := f.hosted("example.com", host.ID)
	was := upsert("ns1", apiv1.RecordA, "192.0.2.1")
	was.TTL = 120
	f.apply(d.ID, was, upsert("ns3", apiv1.RecordA, "203.0.113.7"))
	f.nameserverDomain(d.ID)
	f.sync()
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
	f.want(b.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)
	f.want(c.ID, "ns3.example.com", apiv1.NameSourceAuto, 3, apiv1.NSRecordClash)
	if _, err := f.svc.TakeOver(f.ctx, owner, c.ID); err != nil {
		t.Fatal(err)
	}
	if f.stored(d.ID, "ns1", apiv1.RecordA) != nil || f.count("dns_nameserver_adopted") != 1 {
		t.Fatalf("ns1 not adopted (%d remembered)", f.count("dns_nameserver_adopted"))
	}

	f.nameserverDomain("")
	f.sync()
	rs := f.stored(d.ID, "ns1", apiv1.RecordA)
	if rs == nil || rs.Owner != apiv1.OwnerUser || rs.TTL != 120 || !slices.Equal(rs.Values, []string{"192.0.2.1"}) {
		t.Fatalf("the user's ns1 after switching off: %+v", rs)
	}
	if got := f.served(d.ID, "ns1", apiv1.RecordA); !slices.Equal(got, []string{"192.0.2.1"}) {
		t.Fatalf("ns1 served as %v", got)
	}
	for _, n := range []string{"ns2", "ns3"} { // created; taken over
		if got := f.served(d.ID, n, apiv1.RecordA); got != nil {
			t.Fatalf("%s left: %v", n, got)
		}
	}
	if n := f.count("dns_nameserver_adopted"); n != 0 {
		t.Fatalf("%d adopted rows left", n)
	}
	// It is an ordinary record again.
	f.apply(d.ID, upsert("ns1", apiv1.RecordTXT, "mine"))

	// Adopted again, then the server moves: the record follows while
	// Eridian keeps it and stays with the last address after that.
	f.nameserverDomain(d.ID)
	f.sync()
	f.address(a.ID, "192.0.2.11")
	f.sync()
	if got := f.served(d.ID, "ns1", apiv1.RecordA); !slices.Equal(got, []string{"192.0.2.11"}) {
		t.Fatalf("moved: %v", got)
	}
	// Losing every address for a while forgets nothing.
	f.address(a.ID)
	f.sync()
	f.address(a.ID, "192.0.2.11")
	f.sync()
	f.enable(a.ID, false)
	f.sync()
	if rs := f.stored(d.ID, "ns1", apiv1.RecordA); rs == nil || rs.TTL != 120 || !slices.Equal(rs.Values, []string{"192.0.2.11"}) {
		t.Fatalf("after the server was switched off: %+v", rs)
	}
	// The freed number's next holder finds a record that is not Eridian's.
	e := f.server("e", f.sfo, "192.0.2.5", "", nsf)
	f.sync()
	if n := f.want(e.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordClash); !n.CanTakeOver {
		t.Fatalf("not replaceable: %+v", n)
	}
	// Nothing is written twice.
	h, _ := f.svc.History(f.ctx, d.ID, HistoryQuery{})
	f.sync()
	if h2, _ := f.svc.History(f.ctx, d.ID, HistoryQuery{}); h2.Items[0].Seq != h.Items[0].Seq {
		t.Fatalf("a pass without a change wrote history %+v", h2.Items[0])
	}
}

// TestAdoptedHostedDomainMove: the same when another domain is chosen.
func TestAdoptedHostedDomainMove(t *testing.T) {
	f := newFixture(t)
	host := f.server("host", f.sfo, "192.0.2.50", "dns.example.org", nsf)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	d1, d2 := f.hosted("example.com", host.ID), f.hosted("example.net", host.ID)
	f.apply(d1.ID, upsert("ns1", apiv1.RecordA, "192.0.2.1"))
	f.nameserverDomain(d1.ID)
	f.sync()
	f.nameserverDomain(d2.ID)
	f.sync()
	f.want(a.ID, "ns1.example.net", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
	if f.stored(d1.ID, "ns1", apiv1.RecordA) == nil {
		t.Fatal("the adopted record was deleted with the change of domain")
	}
	f.nameserverDomain("")
	f.sync()
	if f.served(d2.ID, "ns1", apiv1.RecordA) != nil {
		t.Fatal("the record Eridian created was left")
	}
}

// TestAdoptedProviderStays: the same at a DNS provider.
func TestAdoptedProviderStays(t *testing.T) {
	f := newProviderFixture(t, apiv1.DNSCloudflare)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.ams, "192.0.2.2", "", nsf)
	c := f.server("c", f.ams, "192.0.2.3", "", nsf)
	e := f.server("e", f.ams, "192.0.2.4", "", nsf)
	f.dns.SetRecord("ns2.example.com", "A", 300, "192.0.2.2")   // adopted
	f.dns.SetRecord("ns3.example.com", "A", 300, "203.0.113.7") // taken over
	f.dns.SetRecord("ns4.example.com", "A", 300, "192.0.2.4")   // adopted, then deleted by someone
	f.nameserverDomain(f.dom.ID)
	f.sync()
	for i, id := range []string{a.ID, b.ID, c.ID, e.ID} {
		st := apiv1.NSRecordInSync
		if id == c.ID {
			st = apiv1.NSRecordClash
		}
		f.want(id, apiv1.AutoNameserverName(i+1, "example.com"), apiv1.NameSourceAuto, i+1, st)
	}
	if _, err := f.svc.TakeOver(f.ctx, owner, c.ID); err != nil {
		t.Fatal(err)
	}
	f.address(b.ID, "192.0.2.22") // an adopted record is kept current
	f.dns.SetRecord("ns4.example.com", "A", 300)
	f.advance(apiv1.ZoneDNSInterval)
	f.sync()
	f.at("ns2.example.com", "A", "192.0.2.22")
	f.at("ns4.example.com", "A", "192.0.2.4") // written again: Eridian's own now

	f.nameserverDomain("")
	f.sync()
	f.at("ns1.example.com", "A")
	f.at("ns2.example.com", "A", "192.0.2.22")
	f.at("ns3.example.com", "A")
	f.at("ns4.example.com", "A")
	if n := f.count("dns_nameserver_records"); n != 0 {
		t.Fatalf("%d rows left", n)
	}
	if rs, err := f.acme.ReadRecordSet(f.ctx, f.prov.ID, "example.com", "ns2", apiv1.RecordA); err != nil || rs == nil || rs.Owner == apiv1.OwnerNameserver {
		t.Fatalf("ns2 still owned: %+v %v", rs, err)
	}
}

// TestTypedNameRules: a typed name inside the chosen domain follows the
// same clash, take-over and adoption rules, hosted and at a provider.
func TestTypedNameRules(t *testing.T) {
	check := func(t *testing.T, f *fixture, a apiv1.NodeIdentity, record func() []string) {
		t.Helper()
		f.sync()
		if n := f.want(a.ID, "dns.example.com", apiv1.NameSourceManual, 0, apiv1.NSRecordClash); !n.CanTakeOver {
			t.Fatalf("clash: %+v", n)
		}
		if got := record(); !slices.Equal(got, []string{"203.0.113.7"}) {
			t.Fatalf("changed without a take-over: %v", got)
		}
		if _, err := f.svc.TakeOver(f.ctx, owner, a.ID); err != nil {
			t.Fatal(err)
		}
		f.want(a.ID, "dns.example.com", apiv1.NameSourceManual, 0, apiv1.NSRecordInSync)
		if got := record(); !slices.Equal(got, []string{"192.0.2.1"}) {
			t.Fatalf("after the take-over: %v", got)
		}
		f.setName(a.ID, "dns.example.net")
		f.sync()
		if got := record(); len(got) != 0 {
			t.Fatalf("left after the name moved away: %v", got)
		}
	}
	t.Run("hosted", func(t *testing.T) {
		f := newFixture(t)
		host := f.server("host", f.sfo, "192.0.2.50", "dns.example.org", nsf)
		a := f.server("a", f.sfo, "192.0.2.1", "dns.example.com", nsf)
		d := f.hosted("example.com", host.ID)
		f.apply(d.ID, upsert("dns", apiv1.RecordA, "203.0.113.7"))
		f.nameserverDomain(d.ID)
		check(t, f, a, func() []string { return f.served(d.ID, "dns", apiv1.RecordA) })
	})
	t.Run("provider", func(t *testing.T) {
		f := newProviderFixture(t, apiv1.DNSCloudflare)
		a := f.server("a", f.sfo, "192.0.2.1", "dns.example.com", nsf)
		f.dns.SetRecord("dns.example.com", "A", 300, "203.0.113.7")
		f.nameserverDomain(f.dom.ID)
		check(t, f.fixture, a, func() []string { _, v := f.dns.Record("dns.example.com", "A"); return v })
	})
}

// TestOfflineServerKeepsNumber: being offline or draining frees nothing,
// also after a restart of the controller; revoking does.
func TestOfflineServerKeepsNumber(t *testing.T) {
	f := newFixture(t)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.ams, "192.0.2.2", "", nsf)
	d := f.hosted("example.com")
	f.nameserverDomain(d.ID)
	f.sync()
	f.nodes.set(a.ID, func(v *control.NameserverView) { *v = control.NameserverView{Conn: apiv1.ConnOffline} })
	a.Delivery = apiv1.DeliveryDraining
	f.put(apiv1.ResourceNode, a.ID, a)
	f.advance(48 * time.Hour)
	f.svc = f.newService()
	c := f.server("c", f.sfo, "192.0.2.3", "", nsf)
	f.sync()
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordPending)
	f.want(b.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordPending)
	f.want(c.ID, "ns3.example.com", apiv1.NameSourceAuto, 3, apiv1.NSRecordPending)

	a.Membership = apiv1.MembershipRevoked
	f.put(apiv1.ResourceNode, a.ID, a)
	e := f.server("e", f.sfo, "192.0.2.4", "", nsf)
	f.sync()
	f.want(e.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordPending)
}

// TestNameChangeGuard: storing another nameserver domain needs a
// confirmation when, and only when, a nameserver is renamed or loses its
// name; the refusal lists the servers and the domains left without one.
func TestNameChangeGuard(t *testing.T) {
	f := newFixture(t)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.ams, "192.0.2.2", "", nsf)
	typed := f.server("typed", f.ams, "192.0.2.9", "dns.example.org", nsf)
	d1, d2 := f.hosted("example.com"), f.hosted("example.net")
	check := func(id string) error {
		return f.svc.checkNameChange(f.ctx, func(*store.ReadTx) (string, bool, error) { return id, true, nil })
	}
	pass := func(what, id string) {
		t.Helper()
		if err := check(id); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	pass("the first domain", d1.ID)
	f.nameserverDomain(d1.ID)
	f.sync()
	pass("the same domain", d1.ID)
	pass("a domain that does not exist", apiv1.NewID(apiv1.PrefixDNSDomain)) // the route refuses it
	only := f.hosted("only-auto.example", a.ID, b.ID)
	mixed := f.hosted("mixed.example", a.ID, typed.ID)

	refused := func(id, domains, orphaned string, want ...Rename) {
		t.Helper()
		err := check(id)
		e, ok := err.(*apiv1.Error)
		if !ok || e.Code != apiv1.CodeFailedPrecondition || e.Field != ConfirmNameserver || e.Details["reason"] != "nameserver_renamed" {
			t.Fatalf("change to %q: %v", id, err)
		}
		var got []Rename
		if json.Unmarshal([]byte(e.Details["servers"]), &got) != nil {
			t.Fatalf("servers: %s", e.Details["servers"])
		}
		slices.SortFunc(got, func(x, y Rename) int { return strings.Compare(x.NodeName, y.NodeName) })
		if !slices.Equal(got, want) || e.Details["domains"] != domains || e.Details["domains_without_nameservers"] != orphaned {
			t.Fatalf("change to %q: %+v", id, e.Details)
		}
		for _, r := range want {
			if !strings.Contains(e.Message, r.NodeName) || !strings.Contains(e.Message, r.From) {
				t.Fatalf("message %q lacks %+v", e.Message, r)
			}
		}
	}
	both := only.Name + "," + mixed.Name
	if only.Name > mixed.Name {
		both = mixed.Name + "," + only.Name
	}
	refused(d2.ID, both, "", Rename{a.ID, "a", "ns1.example.com", "ns1.example.net"}, Rename{b.ID, "b", "ns2.example.com", "ns2.example.net"})
	refused("", both, only.Name, Rename{a.ID, "a", "ns1.example.com", ""}, Rename{b.ID, "b", "ns2.example.com", ""})

	// Only servers that change are named; typed names never change.
	f.setName(a.ID, "ns1.example.net")
	f.setName(b.ID, "ns2.example.com")
	pass("typed names", d2.ID)
	pass("typed names, off", "")

	// A rollback is checked by the version it stores again.
	f.setName(a.ID, "")
	f.sync()
	f.put(apiv1.ResourceSettings, apiv1.SettingsScopeCluster, map[string]any{
		"current": map[string]any{"revision": 3, "values": map[string]any{apiv1.SettingDNSNameserverDomain: d1.ID}},
		"history": []any{map[string]any{"revision": 2, "values": map[string]any{apiv1.SettingDNSNameserverDomain: d2.ID}},
			map[string]any{"revision": 1, "values": map[string]any{apiv1.SettingDNSNameserverDomain: d1.ID}}}})
	for rev, want := range map[uint64]string{0: ReasonNameserverRenamed, 1: "", 2: ReasonNameserverRenamed, 9: ""} {
		err := f.svc.checkNameChange(f.ctx, func(r *store.ReadTx) (string, bool, error) { return nsauto.SettingDomainIDAt(r, rev) })
		if reasonOf(err) != want || (want == "") != (err == nil) {
			t.Errorf("rollback to %d: %v, want %q", rev, err, want)
		}
	}
}

// TestNameRecordAlerts: a clash and a record error raise their alert after
// the grace period and resolve it when taken over or fixed.
func TestNameRecordAlerts(t *testing.T) {
	f := newProviderFixture(t, apiv1.DNSCloudflare)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.sfo, "192.0.2.2", "", nsf)
	f.address(b.ID)
	f.dns.SetRecord("ns1.example.com", "A", 300, "203.0.113.7")
	f.nameserverDomain(f.dom.ID)
	clash, broken := apiv1.AlertDNSNameserverClash+":"+a.ID, apiv1.AlertDNSNameserverRecord+":"+b.ID
	eval := func() {
		t.Helper()
		f.sync()
		if err := f.svc.EvaluateAlerts(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	eval()
	if f.alerts.has(clash) || f.alerts.has(broken) {
		t.Fatal("raised without the grace period")
	}
	f.advance(6 * time.Minute)
	eval()
	al := f.alerts.open[clash]
	if al.Source != apiv1.AlertSourceDNS || al.Condition != "dns_nameserver_clash" || al.Subject != (apiv1.Subject{Kind: apiv1.ResourceNode, ID: a.ID}) ||
		!strings.Contains(al.Message, "ns1.example.com") || !strings.Contains(al.Message, "203.0.113.7") {
		t.Fatalf("clash alert %+v", al)
	}
	if al := f.alerts.open[broken]; al.Condition != "dns_nameserver_record" || !strings.Contains(al.Message, "ns2.example.com") {
		t.Fatalf("record alert %+v", al)
	}
	if f.alerts.has(apiv1.AlertDNSNameserverRecord+":"+a.ID) || f.alerts.has(apiv1.AlertDNSNameserverClash+":"+b.ID) {
		t.Fatal("wrong kind raised")
	}
	if _, err := f.svc.TakeOver(f.ctx, owner, a.ID); err != nil {
		t.Fatal(err)
	}
	f.address(b.ID, "192.0.2.2")
	eval()
	if f.alerts.has(clash) || f.alerts.has(broken) {
		t.Fatalf("not resolved: %v", f.alerts.open)
	}
	// Switching the feature off resolves as well.
	f.dns.SetRecord("ns3.example.com", "A", 300, "203.0.113.8")
	c := f.server("c", f.sfo, "192.0.2.3", "", nsf)
	eval()
	f.advance(6 * time.Minute)
	eval()
	if !f.alerts.has(apiv1.AlertDNSNameserverClash + ":" + c.ID) {
		t.Fatal("no alert for c")
	}
	f.nameserverDomain("")
	eval()
	if f.alerts.has(apiv1.AlertDNSNameserverClash + ":" + c.ID) {
		t.Fatal("alert left after switching off")
	}
}

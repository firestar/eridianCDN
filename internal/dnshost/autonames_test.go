package dnshost

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/auth"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// Automatic nameserver names (contract v50).

// nameserverDomain stores setting dns.nameserver_domain = id.
func (f *fixture) nameserverDomain(id string) {
	f.t.Helper()
	f.put(apiv1.ResourceSettings, apiv1.SettingsScopeCluster, map[string]any{"current": map[string]any{
		"values": map[string]any{apiv1.SettingDNSNameserverDomain: id}}})
}

// setName sets server id's own nameserver.public_name ("": none).
func (f *fixture) setName(id, name string) {
	f.setValue(id, apiv1.NodeKeyNameserverPublicName, `"`+name+`"`)
}

func (f *fixture) enable(id string, on bool) {
	f.setValue(id, apiv1.NodeKeyNameserverEnabled, map[bool]string{true: "true", false: "false"}[on])
}

func (f *fixture) setValue(id, key, v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.agent[id]
	vals := map[string]json.RawMessage{}
	for k, old := range rec.Values {
		vals[k] = old
	}
	vals[key] = json.RawMessage(v)
	rec.Values = vals
	f.agent[id] = rec
}

// address replaces server id's public addresses.
func (f *fixture) address(id string, public ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: id}
	for _, p := range public {
		if strings.Contains(p, ":") {
			p = "[" + p + "]"
		}
		r.Addresses = append(r.Addresses, apiv1.ReachAddress{Role: apiv1.ReachRoleDNS, Public: p + ":53"})
	}
	f.reach[id] = r
}

func (f *fixture) sync() {
	f.t.Helper()
	if err := f.svc.Refresh(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	if err := f.svc.SyncNameRecords(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) nameservers() map[string]apiv1.DNSNameserver {
	f.t.Helper()
	l, err := f.svc.Nameservers(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	return byNode(l)
}

func byNode(l apiv1.DNSNameserverList) map[string]apiv1.DNSNameserver {
	out := map[string]apiv1.DNSNameserver{}
	for _, n := range l.Items {
		out[n.NodeID] = n
	}
	return out
}

// want checks a server's name, source, number and record state.
func (f *fixture) want(id, name string, src apiv1.NameserverNameSource, number int, state apiv1.NameserverRecordState) apiv1.DNSNameserver {
	f.t.Helper()
	n := f.nameservers()[id]
	if n.PublicName != name || n.PublicNameSource != src || n.Number != number || n.RecordState != state {
		f.t.Fatalf("%s: name %q source %q number %d state %q (%s); want %q %q %d %q", n.NodeName, n.PublicName, n.PublicNameSource,
			n.Number, n.RecordState, n.RecordError, name, src, number, state)
	}
	return n
}

func (f *fixture) served(id, name string, typ apiv1.RecordType) []string {
	f.t.Helper()
	var out []string
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		z, err := readContent(r, id)
		if z != nil {
			for _, rs := range z.RecordSets {
				if rs.Name == name && rs.Type == typ {
					out = rs.Values
				}
			}
		}
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func reasonOf(err error) string {
	if e, ok := err.(*apiv1.Error); ok {
		return e.Details["reason"]
	}
	return ""
}

const nsf = apiv1.FeatureNameserver

// TestAutoNamesHosted: off changes nothing; numbers are assigned, stay,
// are freed and reused; every name has its addresses in the hosted domain
// whether the server is one of its nameservers or not.
func TestAutoNamesHosted(t *testing.T) {
	f := newFixture(t)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.ams, "192.0.2.2", "", nsf)
	off := f.server("off", f.ams, "192.0.2.9", "", nsf)
	f.enable(off.ID, false)
	d := f.hosted("example.com")
	f.sync()
	if n := f.want(a.ID, "", "", 0, ""); !slices.Contains(n.Problems, problemNoName) {
		t.Fatalf("feature off: %v", n.Problems)
	}
	if l, _ := f.svc.Nameservers(f.ctx); l.NameserverDomainID != "" || l.NameserverDomainName != "" {
		t.Fatalf("feature off: %+v", l)
	}

	f.nameserverDomain(d.ID)
	f.sync()
	if l, _ := f.svc.Nameservers(f.ctx); l.NameserverDomainID != d.ID || l.NameserverDomainName != "example.com" {
		t.Fatalf("domain of the list: %+v", l)
	}
	// Nothing answers for the domain yet: assign the named servers.
	if n := f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordPending); n.RecordError == "" || len(n.Problems) != 0 {
		t.Fatalf("pending: %+v", n)
	}
	d, _ = f.svc.Get(f.ctx, d.ID)
	if _, err := f.svc.Update(f.ctx, owner, d.ID, d.Revision, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: d.Name,
		Backend: d.Backend, NameserverNodeIDs: []string{a.ID}}); err != nil {
		t.Fatal(err)
	}
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
	f.want(b.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync) // not a nameserver of the domain
	f.want(off.ID, "", "", 0, "")
	if got := f.served(d.ID, "ns2", apiv1.RecordA); !slices.Equal(got, []string{"192.0.2.2"}) {
		t.Fatalf("ns2 served as %v", got)
	}
	l, _ := f.svc.Records(f.ctx, d.ID, RecordQuery{})
	for _, rs := range l.Items {
		if rs.Name == "@" && rs.Type == apiv1.RecordNS && !slices.Equal(rs.Values, []string{"ns1.example.com"}) {
			t.Fatalf("only assigned servers are NS: %v", rs.Values)
		}
		if rs.Name == "ns2" && rs.Owner != apiv1.OwnerSystem {
			t.Fatalf("ns2 owner %s", rs.Owner)
		}
	}
	// Users change neither the address nor the other family or a CNAME.
	d, _ = f.svc.Get(f.ctx, d.ID)
	for _, ch := range []apiv1.DNSChange{upsert("ns2", apiv1.RecordA, "203.0.113.1"), upsert("ns2", apiv1.RecordAAAA, "2001:db8::1"),
		upsert("ns2", apiv1.RecordCNAME, "x.example.net")} {
		if _, err := f.svc.Apply(f.ctx, owner, d.ID, cs(d.Revision, ch)); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
			t.Fatalf("%s at a nameserver name: %v", ch.Type, err)
		}
	}
	f.apply(d.ID, upsert("ns2", apiv1.RecordTXT, "a note")) // other types are fine

	// Addresses follow the server.
	f.address(b.ID, "192.0.2.22", "2001:db8::22")
	f.sync()
	if v4, v6 := f.served(d.ID, "ns2", apiv1.RecordA), f.served(d.ID, "ns2", apiv1.RecordAAAA); !slices.Equal(v4, []string{"192.0.2.22"}) || !slices.Equal(v6, []string{"2001:db8::22"}) {
		t.Fatalf("moved: %v %v", v4, v6)
	}

	// Switching a off frees 1 for the next new server; b keeps 2.
	f.enable(a.ID, false)
	f.sync()
	f.want(a.ID, "", "", 0, "")
	f.want(b.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordPending) // no nameserver with a name left
	f.enable(off.ID, true)
	f.sync()
	f.want(off.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordPending)
	f.enable(a.ID, true)
	f.sync()
	f.want(a.ID, "ns3.example.com", apiv1.NameSourceAuto, 3, apiv1.NSRecordInSync)
	// Decommissioning b frees 2 and drops its address.
	b.Membership = apiv1.MembershipDecommissioned
	f.put(apiv1.ResourceNode, b.ID, b)
	c := f.server("c", f.sfo, "192.0.2.3", "", nsf)
	f.sync()
	f.want(c.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)
	if got := f.served(d.ID, "ns2", apiv1.RecordA); !slices.Equal(got, []string{"192.0.2.3"}) {
		t.Fatalf("ns2 after reuse %v", got)
	}
}

// TestAutoNamesManual: a typed name wins and clearing it returns to the
// automatic one; typed ns<N> names keep their numbers.
func TestAutoNamesManual(t *testing.T) {
	f := newFixture(t)
	n3 := f.server("x3", f.sfo, "192.0.2.3", "ns3.example.com", nsf)
	n1 := f.server("x1", f.sfo, "192.0.2.1", "ns1.example.com", nsf)
	auto := f.server("new", f.ams, "192.0.2.2", "", nsf)
	other := f.server("other", f.ams, "192.0.2.4", "dns.example.net", nsf)
	d := f.hosted("example.com", n1.ID)
	f.nameserverDomain(d.ID)
	f.sync()
	f.want(n1.ID, "ns1.example.com", apiv1.NameSourceManual, 1, apiv1.NSRecordInSync)
	f.want(n3.ID, "ns3.example.com", apiv1.NameSourceManual, 3, apiv1.NSRecordInSync)
	f.want(auto.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)
	f.want(other.ID, "dns.example.net", apiv1.NameSourceManual, 0, "")

	f.setName(n3.ID, "") // clearing keeps the number
	f.sync()
	f.want(n3.ID, "ns3.example.com", apiv1.NameSourceAuto, 3, apiv1.NSRecordInSync)
	f.setName(n3.ID, "special.example.net")
	f.sync()
	f.want(n3.ID, "special.example.net", apiv1.NameSourceManual, 3, "")
	if got := f.served(d.ID, "ns3", apiv1.RecordA); got != nil {
		t.Fatalf("ns3 still published: %v", got)
	}
	f.setName(other.ID, "")
	f.sync()
	f.want(other.ID, "ns4.example.com", apiv1.NameSourceAuto, 4, apiv1.NSRecordInSync)

	// A typed name wins over an automatic one, which moves.
	f.setName(n3.ID, "ns2.example.com")
	f.sync()
	f.want(n3.ID, "ns2.example.com", apiv1.NameSourceManual, 2, apiv1.NSRecordInSync)
	f.want(auto.ID, "ns3.example.com", apiv1.NameSourceAuto, 3, apiv1.NSRecordInSync)
	if got := f.served(d.ID, "ns2", apiv1.RecordA); !slices.Equal(got, []string{"192.0.2.3"}) {
		t.Fatalf("ns2 %v", got)
	}

	// The same name typed twice (stored before that was refused) is
	// reported, not shared: the server that has it keeps the records.
	f.setName(other.ID, "ns2.example.com")
	f.sync()
	if n := f.want(other.ID, "ns2.example.com", apiv1.NameSourceManual, 4, apiv1.NSRecordError); !strings.Contains(n.RecordError, "x3") || len(n.Problems) == 0 {
		t.Fatalf("duplicate: %+v", n)
	}
	f.want(n3.ID, "ns2.example.com", apiv1.NameSourceManual, 2, apiv1.NSRecordInSync)
	if _, err := f.svc.TakeOver(f.ctx, owner, other.ID); reasonOf(err) != "duplicate_public_name" {
		t.Fatalf("take-over of a duplicate: %v", err)
	}
}

// TestAutoNamesHostedClash: a user's record at a name is reported and left
// alone until it is taken over; equal values are adopted silently.
func TestAutoNamesHostedClash(t *testing.T) {
	f := newFixture(t)
	host := f.server("host", f.sfo, "192.0.2.50", "dns.example.net", nsf)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.ams, "192.0.2.2", "", nsf)
	c := f.server("c", f.ams, "192.0.2.3", "", nsf)
	d := f.hosted("example.com", host.ID)
	f.apply(d.ID, upsert("ns1", apiv1.RecordA, "203.0.113.7"), upsert("ns2", apiv1.RecordA, "192.0.2.2"), upsert("ns3", apiv1.RecordCNAME, "x.example.net"))
	f.nameserverDomain(d.ID)
	f.sync()

	n := f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordClash)
	if !n.CanTakeOver || len(n.RecordFound) != 1 || !slices.Equal(n.RecordFound[0].Values, []string{"203.0.113.7"}) || len(n.Problems) != 1 || !strings.Contains(n.Problems[0], "203.0.113.7") {
		t.Fatalf("clash: %+v", n)
	}
	f.want(b.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)
	if l, _ := f.svc.Records(f.ctx, d.ID, RecordQuery{Name: "ns2"}); len(l.Items) != 1 || l.Items[0].Owner != apiv1.OwnerSystem {
		t.Fatalf("ns2 not adopted: %+v", l.Items)
	}
	if n := f.want(c.ID, "ns3.example.com", apiv1.NameSourceAuto, 3, apiv1.NSRecordClash); n.CanTakeOver {
		t.Fatal("a CNAME cannot be taken over")
	}
	if got := f.served(d.ID, "ns1", apiv1.RecordA); !slices.Equal(got, []string{"203.0.113.7"}) {
		t.Fatalf("the user's ns1 changed: %v", got)
	}

	if _, err := f.svc.TakeOver(f.ctx, owner, c.ID); reasonOf(err) != "not_replaceable" {
		t.Fatalf("CNAME: %v", err)
	}
	if _, err := f.svc.TakeOver(f.ctx, owner, host.ID); reasonOf(err) != "no_record_name" {
		t.Fatalf("name elsewhere: %v", err)
	}
	if _, err := f.svc.TakeOver(f.ctx, owner, apiv1.NewID(apiv1.PrefixNode)); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("unknown server: %v", err)
	}
	l, err := f.svc.TakeOver(f.ctx, owner, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := byNode(l)[a.ID]; n.RecordState != apiv1.NSRecordInSync || n.CanTakeOver || n.RecordFound != nil {
		t.Fatalf("after take-over: %+v", n)
	}
	if got := f.served(d.ID, "ns1", apiv1.RecordA); !slices.Equal(got, []string{"192.0.2.1"}) {
		t.Fatalf("ns1 %v", got)
	}
	evs, _ := f.st.Events(f.ctx, store.EventQuery{Type: apiv1.AuditDNSNameserverTakeOver})
	if len(evs) != 1 || evs[0].Actor.ID != owner.ID || evs[0].Subject.ID != a.ID || !strings.Contains(string(evs[0].Data), "203.0.113.7") {
		t.Fatalf("audit %+v", evs)
	}
	if _, err := f.svc.TakeOver(f.ctx, owner, a.ID); err != nil { // nothing left to do
		t.Fatal(err)
	}
	if evs, _ := f.st.Events(f.ctx, store.EventQuery{Type: apiv1.AuditDNSNameserverTakeOver}); len(evs) != 1 {
		t.Fatalf("a no-op was audited: %d", len(evs))
	}
	h, _ := f.svc.History(f.ctx, d.ID, HistoryQuery{})
	if e := h.Items[0]; e.Kind != apiv1.HistorySettings || len(e.Items) == 0 || e.Items[0].Before == nil || e.Items[0].Before.Values[0] != "203.0.113.7" {
		t.Fatalf("history %+v", e)
	}
}

// TestAutoNamesDomainChange: another domain gets the same numbers, the old
// one loses the derived records only, a chosen domain cannot be deleted.
func TestAutoNamesDomainChange(t *testing.T) {
	f := newFixture(t)
	host := f.server("host", f.sfo, "192.0.2.50", "dns.example.org", nsf)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.ams, "192.0.2.2", "", nsf)
	d1, d2 := f.hosted("example.com", host.ID), f.hosted("example.net", host.ID)
	f.apply(d1.ID, upsert("www", apiv1.RecordA, "203.0.113.7"))
	f.nameserverDomain(d1.ID)
	f.sync()
	f.enable(a.ID, false)
	f.sync()
	f.want(b.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)

	d1, _ = f.svc.Get(f.ctx, d1.ID)
	if err := f.svc.Delete(f.ctx, owner, d1.ID, d1.Revision); reasonOf(err) != "nameserver_domain" || err.(*apiv1.Error).Details["settings"] != apiv1.SettingDNSNameserverDomain {
		t.Fatalf("delete while chosen: %v", err)
	}
	f.nameserverDomain(d2.ID)
	f.sync()
	f.want(b.ID, "ns2.example.net", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)
	if f.served(d1.ID, "ns2", apiv1.RecordA) != nil || !slices.Equal(f.served(d1.ID, "www", apiv1.RecordA), []string{"203.0.113.7"}) {
		t.Fatal("old domain not cleaned up, or too much")
	}
	d1, _ = f.svc.Get(f.ctx, d1.ID)
	if err := f.svc.Delete(f.ctx, owner, d1.ID, d1.Revision); err != nil {
		t.Fatal(err)
	}
	f.nameserverDomain("")
	f.sync()
	f.want(b.ID, "", "", 0, "")
	if f.served(d2.ID, "ns2", apiv1.RecordA) != nil {
		t.Fatal("ns2 left after switching off")
	}
	if _, err := f.svc.TakeOver(f.ctx, owner, b.ID); reasonOf(err) != "feature_off" {
		t.Fatalf("take-over while off: %v", err)
	}
	f.nameserverDomain(d2.ID)
	f.sync()
	f.want(b.ID, "ns2.example.net", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)
}

// TestAutoNamesGuard: switching off an assigned server named automatically
// still needs the confirmation.
func TestAutoNamesGuard(t *testing.T) {
	f := newFixture(t)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	d := f.hosted("example.com")
	f.nameserverDomain(d.ID)
	f.sync()
	served := f.hosted("customer.example", a.ID) // an automatic name is a public name
	if _, ok := f.nameservers()[a.ID]; !ok || !slices.Contains(f.nameservers()[a.ID].DomainIDs, served.ID) {
		t.Fatal("not assigned")
	}
	rec := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{apiv1.NodeKeyNameserverEnabled: json.RawMessage(`false`)}}
	if err := f.svc.checkSwitchOff(f.ctx, a.ID, rec); reasonOf(err) != "nameserver_assigned" {
		t.Fatalf("switch off: %v", err)
	}
	if err := f.svc.CheckRemoval(f.ctx, a.ID, "revoking", false); reasonOf(err) != "nameserver_assigned" {
		t.Fatalf("removal: %v", err)
	}
}

// ---- at a DNS provider ----

type providerFixture struct {
	*fixture
	dns  *dnstest.Server
	acme *acmedns.Service
	prov apiv1.DNSProvider
	dom  apiv1.DNSDomain
}

// newProviderFixture keeps example.com at the mock provider of kind.
func newProviderFixture(t *testing.T, kind apiv1.DNSProviderKind) *providerFixture {
	t.Helper()
	f := &providerFixture{fixture: newFixture(t), dns: dnstest.New(t, "example.com", "example.net")}
	sec := secrets.New(auth.Static(f.st), secrets.Options{Dir: filepath.Join(t.TempDir(), "secrets")})
	f.acme = acmedns.New(auth.Static(f.st), acmedns.Options{Secrets: sec, Endpoints: f.dns.Endpoints(), Poll: 10 * time.Millisecond})
	f.acme.Register()
	f.svc.opts.Providers = ProviderFuncs{Preview: f.acme.PreviewChanges, Apply: f.acme.ApplyChanges, Read: f.acme.ReadRecordSet, WriteNameserver: f.acme.WriteNameserverSet}
	b, _ := json.Marshal(f.dns.Credential(string(kind)))
	cred, chk, err := sec.Create(f.ctx, owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: kind.CredentialKind(),
		Name: string(kind) + " key", Data: b}, "password")
	if err != nil {
		t.Fatalf("credential: %v (%+v)", err, chk)
	}
	req := apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "dns_" + string(kind), Kind: kind, AuthRef: cred.ID,
		Zones: []string{"example.com", "example.net"}, Nameservers: []string{f.dns.DNSAddr()}, PropagationSeconds: 10}
	switch kind {
	case apiv1.DNSAzure:
		req.Settings = apiv1.DNSProviderSettings{SubscriptionID: f.dns.AzureSub, ResourceGroup: f.dns.AzureRG}
	case apiv1.DNSRFC2136:
		req.Settings = apiv1.DNSProviderSettings{Server: f.dns.TCPAddr(), TSIGKeyName: f.dns.TSIGName}
	}
	if f.prov, err = f.acme.Create(f.ctx, owner, req); err != nil {
		t.Fatal(err)
	}
	f.dom = f.atProvider("example.com")
	return f
}

func (f *providerFixture) atProvider(name string) apiv1.DNSDomain {
	f.t.Helper()
	d, err := f.svc.Create(f.ctx, owner, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: name, Backend: apiv1.DNSBackendProvider, ProviderID: f.prov.ID})
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

// at checks name's set at the provider (no values: none).
func (f *providerFixture) at(name, typ string, values ...string) {
	f.t.Helper()
	_, got := f.dns.Record(name, typ)
	slices.Sort(got)
	if !slices.Equal(got, values) {
		f.t.Fatalf("%s %s at the provider: %v, want %v", name, typ, got, values)
	}
}

// TestAutoNamesProvider runs every provider kind: names are created,
// updated and removed; other sets are never touched; a clash is reported,
// equal values are adopted, a take-over replaces.
func TestAutoNamesProvider(t *testing.T) {
	for _, kind := range apiv1.DNSProviderKinds() {
		if kind == apiv1.DNSEridian {
			continue
		}
		t.Run(string(kind), func(t *testing.T) {
			f := newProviderFixture(t, kind)
			a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
			b := f.server("b", f.ams, "192.0.2.2", "", nsf)
			c := f.server("c", f.ams, "192.0.2.3", "", nsf)
			f.address(a.ID, "192.0.2.1", "2001:db8::1")
			f.dns.SetRecord("www.example.com", "A", 300, "203.0.113.80")
			f.dns.SetRecord("ns2.example.com", "A", 300, "203.0.113.7")
			f.dns.SetRecord("ns3.example.com", "A", 300, "192.0.2.3")
			f.nameserverDomain(f.dom.ID)
			if err := f.svc.Refresh(f.ctx); err != nil {
				t.Fatal(err)
			}
			f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordPending)
			f.sync()
			f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
			f.at("ns1.example.com", "A", "192.0.2.1")
			f.at("ns1.example.com", "AAAA", "2001:db8::1")
			n := f.want(b.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordClash)
			if !n.CanTakeOver || len(n.RecordFound) != 1 || !slices.Equal(n.RecordFound[0].Values, []string{"203.0.113.7"}) || len(n.Problems) == 0 {
				t.Fatalf("clash %+v", n)
			}
			f.at("ns2.example.com", "A", "203.0.113.7")
			f.want(c.ID, "ns3.example.com", apiv1.NameSourceAuto, 3, apiv1.NSRecordInSync)

			// Ownership shows in the editor, which refuses to change the set.
			rs, err := f.acme.ReadRecordSet(f.ctx, f.prov.ID, "example.com", "ns1", apiv1.RecordA)
			if err != nil || rs == nil || rs.Owner != apiv1.OwnerNameserver || rs.OwnerRef != a.ID {
				t.Fatalf("owner: %+v %v", rs, err)
			}
			if _, err := f.svc.Apply(f.ctx, owner, f.dom.ID, cs(0, upsert("ns1", apiv1.RecordA, "203.0.113.9"))); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
				t.Fatalf("editing an owned set: %v", err)
			}
			if err := f.acme.SetZoneAddressRecords(f.ctx, f.prov.ID, "zone_x", "ns1.example.com", "A", []string{"203.0.113.9"}, 300); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
				t.Fatalf("a zone route took a nameserver's name: %v", err)
			}

			l, err := f.svc.TakeOver(f.ctx, owner, b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if n := byNode(l)[b.ID]; n.RecordState != apiv1.NSRecordInSync {
				t.Fatalf("after take-over %+v", n)
			}
			f.at("ns2.example.com", "A", "192.0.2.2")
			if evs, _ := f.st.Events(f.ctx, store.EventQuery{Type: apiv1.AuditDNSNameserverTakeOver}); len(evs) != 1 || !strings.Contains(string(evs[0].Data), "203.0.113.7") {
				t.Fatalf("audit %+v", evs)
			}

			// An address change is written; the lost family goes.
			f.address(a.ID, "192.0.2.11")
			f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordPending)
			f.sync()
			f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
			f.at("ns1.example.com", "A", "192.0.2.11")
			f.at("ns1.example.com", "AAAA")

			// Switched off: its records go. A set someone changed since
			// stays, it is not Eridian's any more.
			f.dns.SetRecord("ns2.example.com", "A", 300, "203.0.113.99")
			f.enable(a.ID, false)
			f.enable(b.ID, false)
			f.sync()
			f.at("ns1.example.com", "A")
			f.at("ns2.example.com", "A", "203.0.113.99")
			f.at("ns3.example.com", "A", "192.0.2.3")

			// Another domain: same numbers there, owned records leave here.
			d2 := f.atProvider("example.net")
			f.nameserverDomain(d2.ID)
			f.sync()
			f.want(c.ID, "ns3.example.net", apiv1.NameSourceAuto, 3, apiv1.NSRecordInSync)
			f.at("ns3.example.net", "A", "192.0.2.3")
			f.at("ns3.example.com", "A", "192.0.2.3") // adopted because it matched: not Eridian's to delete
			f.nameserverDomain("")
			f.sync()
			f.at("ns3.example.net", "A")
			f.at("www.example.com", "A", "203.0.113.80")
			var left int
			if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
				return r.QueryRow(`SELECT COUNT(*) FROM dns_nameserver_records`).Scan(&left)
			}); err != nil || left != 0 {
				t.Fatalf("%d rows left: %v", left, err)
			}
		})
	}
}

// TestAutoNamesProviderEdges: failures back off and are shown; CNAMEs,
// proxied records and zone records are not taken; a set that changes
// between reading and writing is left alone; an externally changed owned
// set is written again.
func TestAutoNamesProviderEdges(t *testing.T) {
	f := newProviderFixture(t, apiv1.DNSCloudflare)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	f.nameserverDomain(f.dom.ID)
	f.dns.DenyWrites(true)
	f.sync()
	if n := f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordError); n.RecordError == "" || len(n.Problems) == 0 {
		t.Fatalf("failure hidden: %+v", n)
	}
	f.dns.DenyWrites(false)
	f.sync() // backing off
	f.at("ns1.example.com", "A")
	f.advance(time.Minute)
	f.sync()
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
	f.at("ns1.example.com", "A", "192.0.2.1")

	// Within the interval nothing is asked again.
	calls := f.dns.Calls("cf.list")
	f.sync()
	if n := f.dns.Calls("cf.list"); n != calls {
		t.Fatalf("%d provider calls without a change", n-calls)
	}
	f.dns.SetRecord("ns1.example.com", "A", 300, "203.0.113.1")
	f.advance(apiv1.ZoneDNSInterval)
	f.sync()
	f.at("ns1.example.com", "A", "192.0.2.1")

	// Losing every address leaves the published record.
	f.address(a.ID)
	f.sync()
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordError)
	f.at("ns1.example.com", "A", "192.0.2.1")
	f.address(a.ID, "192.0.2.1")

	// Equal but proxied: resolvers would get Cloudflare's addresses.
	f.dns.SetRecord("ns2.example.com", "A", 300, "192.0.2.2")
	f.dns.SetProxied("ns2.example.com", "A", "192.0.2.2", true)
	b := f.server("b", f.sfo, "192.0.2.2", "", nsf)
	f.dns.SetRecord("ns3.example.com", "CNAME", 300, "x.example.net")
	c := f.server("c", f.sfo, "192.0.2.3", "", nsf)
	f.sync()
	if n := f.want(b.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordClash); !n.CanTakeOver || !n.RecordFound[0].Proxied {
		t.Fatalf("proxied: %+v", n)
	}
	if _, err := f.svc.TakeOver(f.ctx, owner, b.ID); err != nil {
		t.Fatal(err)
	}
	if rs, err := f.acme.ReadRecordSet(f.ctx, f.prov.ID, "example.com", "ns2", apiv1.RecordA); err != nil || *rs.Proxied {
		t.Fatalf("still proxied: %+v %v", rs, err)
	}
	if n := f.want(c.ID, "ns3.example.com", apiv1.NameSourceAuto, 3, apiv1.NSRecordClash); n.CanTakeOver {
		t.Fatal("CNAME can be taken over")
	}
	if _, err := f.svc.TakeOver(f.ctx, owner, c.ID); reasonOf(err) != "not_replaceable" {
		t.Fatalf("CNAME: %v", err)
	}
	f.at("ns3.example.com", "A")

	// A zone route's managed record is its own.
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO dns_managed_records (zone_id, name, type, provider_id, managed, created_at) VALUES ('zone_x', 'ns4.example.com', 'A', ?, 1, 1)`, f.prov.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.dns.SetRecord("ns4.example.com", "A", 300, "203.0.113.4")
	e := f.server("e", f.sfo, "192.0.2.4", "", nsf)
	f.sync()
	if n := f.want(e.ID, "ns4.example.com", apiv1.NameSourceAuto, 4, apiv1.NSRecordClash); n.CanTakeOver || n.RecordFound[0].Owner != apiv1.OwnerZone {
		t.Fatalf("zone record: %+v", n)
	}
	if _, err := f.svc.TakeOver(f.ctx, owner, e.ID); reasonOf(err) != "not_replaceable" {
		t.Fatalf("zone record: %v", err)
	}
	f.at("ns4.example.com", "A", "203.0.113.4")

	// A stale version never overwrites.
	if err := f.acme.WriteNameserverSet(f.ctx, f.prov.ID, "example.com", "www2.example.com", apiv1.RecordA, []string{"192.0.2.5"}, 300, "stale"); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale version: %v", err)
	}
	f.dns.SetRecord("www2.example.com", "A", 300, "203.0.113.5")
	if err := f.acme.WriteNameserverSet(f.ctx, f.prov.ID, "example.com", "www2.example.com", apiv1.RecordA, []string{"192.0.2.5"}, 300, ""); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("create over an existing set: %v", err)
	}
	f.at("www2.example.com", "A", "203.0.113.5")

	// The domain cannot be deleted while chosen, whatever its backend.
	d, _ := f.svc.Get(f.ctx, f.dom.ID)
	if err := f.svc.Delete(f.ctx, owner, d.ID, d.Revision); reasonOf(err) != "nameserver_domain" {
		t.Fatalf("delete: %v", err)
	}
}

// TestSyncNames: the kick path does the work once per change and nothing
// while the feature was never used.
func TestSyncNames(t *testing.T) {
	f := newFixture(t)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	changed := 0
	f.svc.opts.Changed = func() { changed++ }
	step := func(want int) {
		t.Helper()
		if err := f.svc.syncNames(f.ctx); err != nil {
			t.Fatal(err)
		}
		if changed != want {
			t.Fatalf("changed %d times, want %d", changed, want)
		}
	}
	step(0)
	d := f.hosted("example.com")
	changed = 0
	f.nameserverDomain(d.ID)
	step(1)
	step(1)
	step(1)
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordPending)
	f.enable(a.ID, false)
	step(2)
	f.want(a.ID, "", "", 0, "")
}

package dnshost

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// distinctNames fails when two servers have the same nameserver name.
func (f *fixture) distinctNames(when string) {
	f.t.Helper()
	seen := map[string]string{}
	for _, n := range f.nameservers() {
		if n.PublicName == "" {
			continue
		}
		if o := seen[n.PublicName]; o != "" {
			f.t.Fatalf("%s: %s and %s are both %s", when, o, n.NodeName, n.PublicName)
		}
		seen[n.PublicName] = n.NodeName
	}
}

func (f *fixture) renamed(err error) []Rename {
	f.t.Helper()
	e, ok := err.(*apiv1.Error)
	if !ok || e.Code != apiv1.CodeFailedPrecondition || e.Details["reason"] != ReasonNameserverRenamed || e.Field != ConfirmNameserver {
		f.t.Fatalf("not refused as a rename: %v", err)
	}
	var out []Rename
	if err := json.Unmarshal([]byte(e.Details["servers"]), &out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// TestTypedNameWinsOnDomainChange: names typed in the domain that is
// chosen next keep their numbers; an automatic server in their way moves to
// the lowest free number, and the refusal shows the name it really gets.
func TestTypedNameWinsOnDomainChange(t *testing.T) {
	f := newFixture(t)
	host := f.server("host", f.sfo, "192.0.2.50", "dns.example.org", nsf)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	c := f.server("c", f.ams, "192.0.2.3", "", nsf)
	d1, d2 := f.hosted("example.com", host.ID), f.hosted("example.net", host.ID)
	f.nameserverDomain(d1.ID)
	f.sync()
	b := f.server("b", f.ams, "192.0.2.2", "ns1.example.net", nsf)
	f.sync()
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
	f.want(b.ID, "ns1.example.net", apiv1.NameSourceManual, 0, "")

	err := f.svc.checkNameChange(f.ctx, func(*store.ReadTx) (string, bool, error) { return d2.ID, true, nil })
	got := f.renamed(err)
	slices.SortFunc(got, func(x, y Rename) int { return int(x.NodeName[0]) - int(y.NodeName[0]) })
	if want := []Rename{{a.ID, "a", "ns1.example.com", "ns3.example.net"}, {c.ID, "c", "ns2.example.com", "ns2.example.net"}}; !slices.Equal(got, want) {
		t.Fatalf("refusal lists %+v, want %+v", got, want)
	}

	f.nameserverDomain(d2.ID)
	f.distinctNames("before the numbers are assigned")
	f.sync()
	f.distinctNames("after the change")
	f.want(b.ID, "ns1.example.net", apiv1.NameSourceManual, 1, apiv1.NSRecordInSync)
	f.want(c.ID, "ns2.example.net", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)
	f.want(a.ID, "ns3.example.net", apiv1.NameSourceAuto, 3, apiv1.NSRecordInSync)
	for name, addr := range map[string]string{"ns1": "192.0.2.2", "ns2": "192.0.2.3", "ns3": "192.0.2.1"} {
		if v := f.served(d2.ID, name, apiv1.RecordA); !slices.Equal(v, []string{addr}) {
			t.Fatalf("%s leads to %v, want %s", name, v, addr)
		}
	}
}

// TestTypedNameTakesAutomaticOne: a name typed later that another server
// has automatically wins too; at no moment do both have it, and a server
// whose nameserver is off keeps its typed name for itself.
func TestTypedNameTakesAutomaticOne(t *testing.T) {
	f := newFixture(t)
	host := f.server("host", f.sfo, "192.0.2.50", "dns.example.org", nsf)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.ams, "192.0.2.2", "", nsf)
	d := f.hosted("example.com", host.ID)
	f.nameserverDomain(d.ID)
	f.sync()
	f.setName(b.ID, "ns1.example.com")
	f.distinctNames("before the numbers are assigned")
	f.sync()
	f.want(b.ID, "ns1.example.com", apiv1.NameSourceManual, 1, apiv1.NSRecordInSync)
	f.want(a.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)
	if v := f.served(d.ID, "ns1", apiv1.RecordA); !slices.Equal(v, []string{"192.0.2.2"}) {
		t.Fatalf("ns1 leads to %v", v)
	}
	evs, _ := f.st.Events(f.ctx, store.EventQuery{Type: apiv1.AuditDNSNameserverNumber})
	if len(evs) != 4 { // 1 and 2 assigned, then both moved
		t.Fatalf("%d number events", len(evs))
	}

	// Off: the number is free, the typed name is not.
	f.enable(b.ID, false)
	c := f.server("c", f.sfo, "192.0.2.3", "", nsf)
	f.sync()
	f.distinctNames("while the typed server is off")
	f.want(c.ID, "ns3.example.com", apiv1.NameSourceAuto, 3, apiv1.NSRecordInSync)
	f.enable(b.ID, true)
	f.sync()
	f.want(b.ID, "ns1.example.com", apiv1.NameSourceManual, 1, apiv1.NSRecordInSync)
	f.want(a.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)
}

// TestTypedNameGuard: typing a name another server has automatically is
// refused until confirmed, like a change of the domain; the list has the
// name the other server really gets. Names nobody has, one's own and typed
// names pass.
func TestTypedNameGuard(t *testing.T) {
	f := newFixture(t)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.ams, "192.0.2.2", "", nsf)
	c := f.server("c", f.ams, "192.0.2.3", "ns4.example.com", nsf)
	d := f.hosted("example.com")
	check := func(id, name string) error {
		v, _ := json.Marshal(name)
		return f.svc.checkSettings(f.ctx, id, apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
			apiv1.NodeKeyNameserverEnabled: json.RawMessage("true"), apiv1.NodeKeyNameserverPublicName: v}})
	}
	if err := check(b.ID, "ns1.example.com"); err != nil {
		t.Fatalf("feature off: %v", err)
	}
	f.nameserverDomain(d.ID)
	f.sync()
	served := f.hosted("customer.example", a.ID)
	for id, name := range map[string]string{a.ID: "ns1.example.com", b.ID: "ns9.example.com", c.ID: "ns4.example.com"} {
		if err := check(id, name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := check(b.ID, "dns.example.org"); err != nil {
		t.Fatalf("another domain: %v", err)
	}
	err := check(b.ID, "NS1.example.com")
	if got := f.renamed(err); !slices.Equal(got, []Rename{{a.ID, "a", "ns1.example.com", "ns2.example.com"}}) {
		t.Fatalf("refusal lists %+v", got)
	}
	if e := err.(*apiv1.Error); e.Details["domains"] != served.Name || e.Details["domains_without_nameservers"] != "" {
		t.Fatalf("details %+v", e.Details)
	}

	// Confirmed: that is what happens, and the delegation of the domain it
	// answers for is checked soon.
	f.svc.mu.Lock()
	delete(f.svc.nextCheck, served.ID)
	f.svc.mu.Unlock()
	f.setName(b.ID, "ns1.example.com")
	f.sync()
	f.want(a.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordPending)
	f.svc.mu.Lock()
	next, ok := f.svc.nextCheck[served.ID]
	f.svc.mu.Unlock()
	if !ok || next.After(f.now.Add(f.svc.opts.CheckAfter)) {
		t.Fatalf("no delegation check after the rename: %v %v", next, ok)
	}
}

// TestDomainWarningIsTheRefusal: validate warns exactly when storing the
// setting is refused, and says the same.
func TestDomainWarningIsTheRefusal(t *testing.T) {
	f := newFixture(t)
	a := f.server("a", f.sfo, "192.0.2.1", "dns1.example.org", nsf)
	d1, d2 := f.hosted("example.com"), f.hosted("example.net")
	compare := func(id string, want bool) {
		t.Helper()
		var warning string
		if err := f.st.View(f.ctx, func(r *store.ReadTx) (err error) {
			warning, err = f.svc.NameserverDomainWarning(f.ctx, r, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		refusal := f.svc.checkNameChange(f.ctx, func(*store.ReadTx) (string, bool, error) { return id, true, nil })
		if (warning != "") != want || (refusal != nil) != want {
			t.Fatalf("change to %q: warning %q, refusal %v", id, warning, refusal)
		}
		if want {
			for _, rn := range f.renamed(refusal) {
				if !strings.Contains(warning, rn.NodeName+" ("+rn.From+" to ") {
					t.Fatalf("%q does not name %+v", warning, rn)
				}
			}
		}
	}
	f.nameserverDomain(d1.ID)
	f.setName(a.ID, "")
	f.sync() // a has number 1 ...
	f.setName(a.ID, "dns1.example.org")
	f.sync() // ... and keeps it behind its typed name
	f.want(a.ID, "dns1.example.org", apiv1.NameSourceManual, 1, "")
	compare(d2.ID, false)
	compare("", false)
	compare(d1.ID, false)
	f.setName(a.ID, "")
	compare(d2.ID, true)
	compare("", true)
	compare(d1.ID, false)
}

// TestProblemsSpeakPlainly: no setting key or role identifier stands alone
// in what a nameserver's problems and alerts say.
func TestProblemsSpeakPlainly(t *testing.T) {
	f := newFixture(t)
	a := f.server("a", f.sfo, "", "", nsf)
	b := f.server("b", f.sfo, "", "", nsf)
	f.agent[apiv1.NodeDefaultsID] = apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
		apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"ns.example.org"`)}}
	plain := func(texts ...string) {
		t.Helper()
		for _, s := range texts {
			rest := strings.ReplaceAll(s, "Nameserver name (nameserver.public_name)", "")
			if strings.Contains(rest, "nameserver.") || strings.Contains(rest, "role dns") || strings.Contains(rest, "reach record") {
				t.Errorf("internal identifier in %q", s)
			}
		}
	}
	if ps := f.nameservers()[a.ID].Problems; len(ps) != 3 {
		t.Fatalf("problems %q", ps)
	}
	plain(f.nameservers()[a.ID].Problems...)
	d := f.hosted("example.com")
	f.nameserverDomain(d.ID)
	f.sync()
	n := f.want(b.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordError)
	plain(append(n.Problems, n.RecordError)...)
	if !slices.Contains(n.Problems, n.RecordError) {
		t.Errorf("the console shows it twice: %q beside %q", n.RecordError, n.Problems)
	}
	for range 2 {
		if err := f.svc.EvaluateAlerts(f.ctx); err != nil {
			t.Fatal(err)
		}
		f.advance(6 * time.Minute)
	}
	if len(f.alerts.open) == 0 {
		t.Fatal("no alert")
	}
	for _, al := range f.alerts.open {
		plain(al.Message)
	}
}

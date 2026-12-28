package mcpdns_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpdns"
	"eridian/internal/store"
)

// TestTakeOverRecords: a record at a server's nameserver name shows as a
// clash; take_over_records previews what it replaces, needs dns.edit and a
// confirmation, and refuses when there is nothing to take over.
func TestTakeOverRecords(t *testing.T) {
	f, owner := newFixture(t)
	ed := f.connect(owner, "dns.read", "dns.edit", "cluster.read", "cluster.edit")
	ed.call("eridian_dns_nameserver_change", map[string]any{"node_id": f.ns1, "action": "enable"}, nil)
	ed.call("eridian_dns_nameserver_change", map[string]any{"node_id": f.ns1, "action": "set_public_name", "public_name": "ns1.example.test"}, nil)
	var created change
	ed.call("eridian_dns_domain_change", map[string]any{"action": "create", "fields": map[string]any{"name": "example.test", "backend": "eridian"}}, &created)
	var dom apiv1.DNSDomain
	must(t, json.Unmarshal(created.Result, &dom))
	code, body, _ := owner.do("POST", "/api/v1/dns/domains/"+dom.ID+"/changes", apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, ExpectedRevision: dom.Revision,
		Changes: []apiv1.DNSChange{{Op: apiv1.DNSUpsert, Name: "ns1", Type: apiv1.RecordA, Values: []string{"203.0.113.7"}}}}, nil)
	if code != 200 {
		t.Fatalf("seed record: %d %s", code, body)
	}
	take := map[string]any{"node_id": f.ns1, "action": "take_over_records"}
	reason(t, ed.fail("eridian_dns_nameserver_change", take), apiv1.CodeFailedPrecondition, "no_clash")

	doc, _ := json.Marshal(map[string]any{"current": map[string]any{"values": map[string]any{apiv1.SettingDNSNameserverDomain: dom.ID}}})
	must(t, f.st.Update(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceSettings, apiv1.SettingsScopeCluster, doc, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
		return err
	}))
	var l mcpdns.NameserversOut
	ed.call("eridian_dns_nameservers", map[string]any{"node_id": f.ns1}, &l)
	if n := l.Items[0]; n.RecordState != apiv1.NSRecordClash || !n.CanTakeOver {
		t.Fatalf("clash %+v", n)
	}
	pv := ed.preview("eridian_dns_nameserver_change", take)
	if !pv.Impact.Disruptive || !strings.Contains(strings.Join(pv.Impact.Warnings, " "), "203.0.113.7") {
		t.Fatalf("impact %+v", pv.Impact)
	}
	// The route needs dns.edit, which the tool's own permissions do not.
	noEdit := f.connect(owner, "dns.read", "cluster.read", "cluster.edit")
	npv := noEdit.preview("eridian_dns_nameserver_change", take)
	reason(t, noEdit.fail("eridian_dns_nameserver_change", with(take, "confirm", npv.Confirmation.Code)), apiv1.CodePermissionDenied, "")

	var after apiv1.DNSNameserver
	ed.confirm("eridian_dns_nameserver_change", take, pv, &after)
	if after.RecordState == apiv1.NSRecordClash || !slices.Equal(after.Addresses, []string{"198.51.100.1"}) {
		t.Fatalf("after %+v", after)
	}
	reason(t, ed.fail("eridian_dns_nameserver_change", take), apiv1.CodeFailedPrecondition, "no_clash")

	// Automatic names: enable needs no name, an empty public_name returns
	// to the automatic one, the list names the domain.
	if l.NameserverDomainID != dom.ID || l.NameserverDomainName != "example.test" {
		t.Fatalf("nameserver domain of the list: %q %q", l.NameserverDomainID, l.NameserverDomainName)
	}
	summary := func(node string, args map[string]any) string {
		t.Helper()
		var c change
		ed.call("eridian_dns_nameserver_change", with(args, "node_id", node), &c)
		return strings.Join(append(slices.Clone(c.Impact.Summary), c.Impact.Warnings...), " ")
	}
	if s := summary(f.ns1, map[string]any{"action": "set_public_name", "public_name": ""}); !strings.Contains(s, "ns1.example.test (automatic)") {
		t.Fatalf("back to the automatic name: %s", s)
	}
	if s := summary(f.ns2, map[string]any{"action": "enable"}); !strings.Contains(s, "lowest free ns<N>.example.test") || strings.Contains(s, "no public name yet") {
		t.Fatalf("enable without a name: %s", s)
	}
	// A name another server has automatically is taken from it only after
	// a confirmation; the controller asks for the same one.
	var l2 mcpdns.NameserversOut
	ed.call("eridian_dns_nameservers", map[string]any{"node_id": f.ns1}, &l2)
	if n := l2.Items[0]; n.PublicName != "ns1.example.test" || n.PublicNameSource != apiv1.NameSourceAuto {
		t.Fatalf("ns1 %+v", n)
	}
	typed := map[string]any{"node_id": f.ns2, "action": "set_public_name", "public_name": "ns1.example.test"}
	tpv := ed.preview("eridian_dns_nameserver_change", typed)
	if s := strings.Join(tpv.Impact.Warnings, " "); !tpv.Impact.Disruptive || !strings.Contains(s, l2.Items[0].NodeName+" has this name automatically") {
		t.Fatalf("typed over an automatic name: %+v", tpv.Impact)
	}
	ed.confirm("eridian_dns_nameserver_change", typed, tpv, &after)
	if after.PublicName != "ns1.example.test" || after.PublicNameSource != apiv1.NameSourceManual {
		t.Fatalf("typed name %+v", after)
	}
	must(t, f.dns.Refresh(context.Background()))
	ed.call("eridian_dns_nameservers", map[string]any{"node_id": f.ns1}, &l2)
	if n := l2.Items[0]; n.PublicName != "ns2.example.test" {
		t.Fatalf("ns1 was not renumbered: %+v", n)
	}
	if s := summary(f.ns1, map[string]any{"action": "disable"}); !strings.Contains(s, "ns2.example.test is freed") {
		t.Fatalf("disable: %s", s)
	}
}

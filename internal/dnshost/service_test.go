package dnshost

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/store"
)

// TestNameserverAssignment: only approved servers reporting the feature
// with a public name and a public address; warnings for one server or one
// site; name and backend never change.
func TestNameserverAssignment(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.com", apiv1.FeatureNameserver, apiv1.FeatureDNSAlias)
	b := f.server("ns-b", f.ams, "203.0.113.2", "ns2.example.net", apiv1.FeatureNameserver)
	old := f.server("old", f.sfo, "203.0.113.3", "ns3.example.com")                     // 1.2.1: no report
	nameless := f.server("nameless", f.sfo, "203.0.113.4", "", apiv1.FeatureNameserver) // no public name
	noaddr := f.server("noaddr", f.sfo, "", "ns5.example.com", apiv1.FeatureNameserver) // no public address
	req := func(name string, ids ...string) apiv1.DNSDomainRequest {
		return apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: name, Backend: apiv1.DNSBackendEridian, NameserverNodeIDs: ids}
	}
	for _, c := range []struct {
		id, reason string
	}{{old.ID, "unsupported"}, {nameless.ID, "no_public_name"}, {noaddr.ID, "no_public_address"}, {apiv1.NewID(apiv1.PrefixNode), "not_approved"}} {
		_, err := f.svc.Create(f.ctx, owner, req("bad.example", a.ID, c.id))
		e, _ := err.(*apiv1.Error)
		if e == nil || e.Code != apiv1.CodeFailedPrecondition || e.Field != "nameserver_node_ids[1]" || e.Details["reason"] != c.reason {
			t.Errorf("%s: %v", c.reason, err)
		}
	}
	d := f.hosted("Example.COM", a.ID, b.ID)
	if d.Name != "example.com" || d.Serial != 2026122101 || d.SHA256 == "" || d.Revision != 1 || d.Delegation != apiv1.DelegationUnchecked {
		t.Fatalf("created %+v", d)
	}
	if _, err := f.svc.Create(f.ctx, owner, req("example.com", a.ID)); apiv1.CodeOf(err) != apiv1.CodeAlreadyExists {
		t.Errorf("duplicate: %v", err)
	}
	r := req("example.org", a.ID)
	r.Name = "example.com"
	if _, err := f.svc.Update(f.ctx, owner, d.ID, d.Revision, req("example.org", a.ID)); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("rename: %v", err)
	}
	if _, err := f.svc.Update(f.ctx, owner, d.ID, d.Revision, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: "example.com",
		Backend: apiv1.DNSBackendProvider, ProviderID: apiv1.NewID(apiv1.PrefixDNSProvider)}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("backend change: %v", err)
	}
	// Warnings: one server; then two in one site.
	one := f.hosted("one.example", a.ID)
	list, err := f.svc.Records(f.ctx, one.ID, RecordQuery{})
	if err != nil || !slices.ContainsFunc(list.Warnings, func(w apiv1.DNSWarning) bool { return w.Code == apiv1.WarnFewNameservers }) {
		t.Errorf("one server: %v %+v", err, list.Warnings)
	}
	c := f.server("ns-c", f.sfo, "203.0.113.6", "ns6.example.net", apiv1.FeatureNameserver)
	same := f.hosted("same.example", a.ID, c.ID)
	list, _ = f.svc.Records(f.ctx, same.ID, RecordQuery{})
	if !slices.ContainsFunc(list.Warnings, func(w apiv1.DNSWarning) bool {
		return w.Code == apiv1.WarnFewNameservers && strings.Contains(w.Message, "same site")
	}) {
		t.Errorf("one site: %+v", list.Warnings)
	}
	// An offline server is allowed with nameserver_not_serving.
	f.nodes.set(b.ID, func(v *control.NameserverView) { v.Conn = apiv1.ConnOffline })
	list, _ = f.svc.Records(f.ctx, d.ID, RecordQuery{})
	if !slices.ContainsFunc(list.Warnings, func(w apiv1.DNSWarning) bool { return w.Code == apiv1.WarnNameserverNotServing }) {
		t.Errorf("offline: %+v", list.Warnings)
	}
	// Records list: SOA, apex NS and the glue of ns1.example.com.
	var keys []string
	for _, rs := range list.Items {
		keys = append(keys, rs.Key()+"="+strings.Join(rs.Values, ","))
	}
	want := []string{"@/NS=ns1.example.com,ns2.example.net", "ns1/A=203.0.113.1"}
	for _, w := range want {
		if !slices.Contains(keys, w) {
			t.Errorf("records %v lack %s", keys, w)
		}
	}
	if !slices.ContainsFunc(list.Items, func(rs apiv1.DNSRecordSet) bool { return rs.Type == "SOA" && rs.ReadOnly }) {
		t.Error("no SOA in the list")
	}
	// Removal guard.
	if err := f.svc.CheckRemoval(f.ctx, a.ID, "deleting", false); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("guard: %v", err)
	}
	if err := f.svc.CheckRemoval(f.ctx, a.ID, "deleting", true); err != nil {
		t.Errorf("confirmed: %v", err)
	}
	if err := f.svc.CheckRemoval(f.ctx, old.ID, "deleting", false); err != nil {
		t.Errorf("unassigned: %v", err)
	}
}

// TestChangeSetRules walks contract section 4.1 rule by rule.
func TestChangeSetRules(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.com", apiv1.FeatureNameserver)
	b := f.server("ns-b", f.ams, "203.0.113.2", "ns2.example.net", apiv1.FeatureNameserver)
	d := f.hosted("example.com", a.ID, b.ID)
	prev := func(changes ...apiv1.DNSChange) apiv1.DNSChangePreview {
		t.Helper()
		cur, _ := f.svc.Get(f.ctx, d.ID)
		p, err := f.svc.Preview(f.ctx, d.ID, cs(cur.Revision, changes...))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	problem := func(p apiv1.DNSChangePreview, code apiv1.Code, field string) {
		t.Helper()
		if !slices.ContainsFunc(p.Problems, func(x apiv1.DNSProblem) bool { return x.Code == code && x.Field == field }) {
			t.Errorf("want %s at %s, got %+v", code, field, p.Problems)
		}
	}
	// 1: form and values.
	if _, err := f.svc.Preview(f.ctx, d.ID, apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Errorf("empty: %v", err)
	}
	problem(prev(upsert("www", apiv1.RecordA, "not-an-ip")), apiv1.CodeInvalidArgument, "changes[0].values[0]")
	// 2: two changes of one set.
	problem(prev(upsert("www", apiv1.RecordA, "192.0.2.1"), upsert("WWW", apiv1.RecordA, "192.0.2.2")), apiv1.CodeInvalidArgument, "changes[1]")
	// 3: derived sets (apex NS, nameserver address) and owned sets.
	problem(prev(upsert("@", apiv1.RecordNS, "ns9.example.net")), apiv1.CodeFailedPrecondition, "changes[0].name")
	problem(prev(upsert("ns1", apiv1.RecordA, "192.0.2.9")), apiv1.CodeFailedPrecondition, "changes[0].name")
	zone := apiv1.NewID(apiv1.PrefixZone)
	if _, err := f.svc.WriteOwned(f.ctx, owner, d.ID, OwnedChange{Owner: apiv1.OwnerZone, Ref: zone,
		Upserts: []apiv1.DNSRecordSet{{Name: "cdn", Type: apiv1.RecordA, Values: []string{"198.51.100.1"}}}}); err != nil {
		t.Fatal(err)
	}
	problem(prev(upsert("cdn", apiv1.RecordA, "192.0.2.1")), apiv1.CodeFailedPrecondition, "changes[0].name")
	problem(prev(apiv1.DNSChange{Op: apiv1.DNSDelete, Name: "cdn", Type: apiv1.RecordA}), apiv1.CodeFailedPrecondition, "changes[0].name")
	// A user CNAME may not shadow the owned A either (rule 5).
	// Nor may a delegation cover an owned set, in either order (card D8
	// security review: an NS set would hand the zone's name to other
	// nameservers without changing it).
	if _, err := f.svc.WriteOwned(f.ctx, owner, d.ID, OwnedChange{Owner: apiv1.OwnerZone, Ref: zone,
		Upserts: []apiv1.DNSRecordSet{{Name: "sfo.edge", Type: apiv1.RecordA, Values: []string{"198.51.100.3"}}}}); err != nil {
		t.Fatal(err)
	}
	problem(prev(upsert("edge", apiv1.RecordNS, "ns.elsewhere.example.net")), apiv1.CodeFailedPrecondition, "changes[0].name")
	problem(prev(upsert("cdn", apiv1.RecordNS, "ns.elsewhere.example.net")), apiv1.CodeFailedPrecondition, "changes[0].name")
	f.apply(d.ID, upsert("lab", apiv1.RecordNS, "ns.elsewhere.example.net"))
	if _, err := f.svc.WriteOwned(f.ctx, owner, d.ID, OwnedChange{Owner: apiv1.OwnerZone, Ref: zone,
		Upserts: []apiv1.DNSRecordSet{{Name: "h.lab", Type: apiv1.RecordA, Values: []string{"198.51.100.4"}}}}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("owned set below a user delegation: %v", err)
	}
	f.apply(d.ID, apiv1.DNSChange{Op: apiv1.DNSDelete, Name: "lab", Type: apiv1.RecordNS})
	if p := prev(upsert("cdn", apiv1.RecordCNAME, "elsewhere.example.net")); len(p.Problems) == 0 {
		t.Error("CNAME beside an owned set accepted")
	}
	// Owned records never shadow user ones.
	f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.1"))
	if _, err := f.svc.WriteOwned(f.ctx, owner, d.ID, OwnedChange{Owner: apiv1.OwnerACME, Ref: "cert_x",
		Upserts: []apiv1.DNSRecordSet{{Name: "www", Type: apiv1.RecordA, Values: []string{"198.51.100.2"}}}}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("owned over user: %v", err)
	}
	// 4: version.
	list, _ := f.svc.Records(f.ctx, d.ID, RecordQuery{Name: "www"})
	v := list.Items[0].Version
	stale := upsert("www", apiv1.RecordA, "192.0.2.5")
	stale.Version = "0000000000000000"
	problem(prev(stale), apiv1.CodeRevisionMismatch, "changes[0].version")
	gone := upsert("api", apiv1.RecordA, "192.0.2.5")
	gone.Version = v
	problem(prev(gone), apiv1.CodeRevisionMismatch, "changes[0].version")
	fresh := upsert("www", apiv1.RecordA, "192.0.2.5")
	fresh.Version = v
	if p := prev(fresh); len(p.Problems) != 0 || p.Items[0].Action != apiv1.DNSUpdate {
		t.Errorf("fresh version: %+v", p)
	}
	// 5: rules between sets, naming the change.
	problem(prev(upsert("www", apiv1.RecordCNAME, "target.example.net")), apiv1.CodeInvalidArgument, "changes[0].type")
	// 6: ALIAS needs feature alias on every nameserver.
	problem(prev(upsert("@", apiv1.RecordALIAS, "lb.example.net")), apiv1.CodeFailedPrecondition, "changes[0].type")
	// Warnings.
	p := prev(upsert("@", apiv1.RecordMX, "10 mail.example.com"), upsert("*.dev", apiv1.RecordA, "192.0.2.7"), upsert("cdn", apiv1.RecordTXT, "x"))
	for i, code := range []string{apiv1.WarnMailRecords, apiv1.WarnWildcard, apiv1.WarnOwnedRecord} {
		if !slices.ContainsFunc(p.Items[i].Warnings, func(w apiv1.DNSWarning) bool { return w.Code == code }) {
			t.Errorf("item %d lacks %s: %+v", i, code, p.Items[i].Warnings)
		}
	}
	// 7: expected_revision on apply.
	if _, err := f.svc.Apply(f.ctx, owner, d.ID, cs(0, upsert("x", apiv1.RecordA, "192.0.2.1"))); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Errorf("revision 0: %v", err)
	}
	if _, err := f.svc.Apply(f.ctx, owner, d.ID, cs(1, upsert("x", apiv1.RecordA, "192.0.2.1"))); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Errorf("stale revision: %v", err)
	}
	// Apply refuses what preview reports.
	cur, _ := f.svc.Get(f.ctx, d.ID)
	if _, err := f.svc.Apply(f.ctx, owner, d.ID, cs(cur.Revision, upsert("ns1", apiv1.RecordA, "192.0.2.9"))); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("apply of a problem: %v", err)
	}
	// All unchanged: a no-op (same revision and serial, no history).
	res, err := f.svc.Apply(f.ctx, owner, d.ID, cs(cur.Revision, upsert("www", apiv1.RecordA, "192.0.2.1")))
	if err != nil || res.Revision != cur.Revision || res.Serial != cur.Serial || res.HistorySeq != 0 || res.Items[0].Action != apiv1.DNSUnchanged {
		t.Errorf("no-op: %+v %v", res, err)
	}
}

// TestSerialContentAndOwned: every content change raises the serial, the
// content is a valid NameserverZone, owned writes have their history kind.
func TestSerialContentAndOwned(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.com", apiv1.FeatureNameserver)
	d := f.hosted("example.com", a.ID)
	r1 := f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.1"), upsert("@", apiv1.RecordTXT, "v=spf1 -all"))
	if r1.Serial != 2026122102 || r1.Revision != 2 || r1.HistorySeq != 1 {
		t.Fatalf("first change %+v", r1)
	}
	f.advance(24 * time.Hour)
	r2 := f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.2"))
	if r2.Serial != 2026122200 {
		t.Errorf("next day serial %d", r2.Serial)
	}
	if nextSerial(4294967295, f.now) != 2026122200 || nextSerial(2027010105, f.now) != 2027010106 {
		t.Error("nextSerial")
	}
	var body []byte
	var sha string
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT content, sha256 FROM dns_zone_content WHERE domain_id = ?`, d.ID).Scan(&body, &sha)
	}); err != nil {
		t.Fatal(err)
	}
	var z apiv1.NameserverZone
	if err := apiv1.Decode(body, apiv1.SchemaNameserverZone, &z); err != nil || apiv1.NameserverZoneDigest(body) != sha || z.Serial != r2.Serial {
		t.Fatalf("content: %v %+v", err, z)
	}
	if z.SOA.PrimaryNS != "ns1.example.com" || !slices.Equal(z.Nameservers, []string{"ns1.example.com"}) ||
		!slices.ContainsFunc(z.RecordSets, func(rs apiv1.NameserverRecordSet) bool { return rs.Name == "ns1" && rs.Values[0] == "203.0.113.1" }) {
		t.Errorf("zone %+v", z)
	}
	cur, _ := f.svc.Get(f.ctx, d.ID)
	if cur.SHA256 != sha || cur.RecordSets != 2 {
		t.Errorf("domain %+v", cur)
	}
	zone := apiv1.NewID(apiv1.PrefixZone)
	res, err := f.svc.WriteOwned(f.ctx, owner, d.ID, OwnedChange{Owner: apiv1.OwnerZone, Ref: zone,
		Upserts: []apiv1.DNSRecordSet{{Name: "cdn.example.com.", Type: apiv1.RecordA, Values: []string{"198.51.100.1"}}}})
	if err != nil || res.Serial <= r2.Serial {
		t.Fatalf("owned: %+v %v", res, err)
	}
	h, _ := f.svc.History(f.ctx, d.ID, HistoryQuery{})
	if h.Items[0].Kind != apiv1.HistoryZone || h.Items[0].Items[0].After.Owner != apiv1.OwnerZone || h.Items[0].Items[0].After.OwnerRef != zone {
		t.Errorf("owned history %+v", h.Items[0])
	}
	// Deleting what the owner does not hold is a no-op.
	if res, err := f.svc.WriteOwned(f.ctx, owner, d.ID, OwnedChange{Owner: apiv1.OwnerZone, Ref: zone,
		Deletes: []apiv1.DNSRecordSet{{Name: "www", Type: apiv1.RecordA}}}); err != nil || res.HistorySeq != 0 {
		t.Errorf("foreign delete: %+v %v", res, err)
	}
	// Changing the nameservers is a settings entry with a new serial.
	b := f.server("ns-b", f.ams, "203.0.113.2", "ns2.example.net", apiv1.FeatureNameserver)
	before, _ := f.svc.Get(f.ctx, d.ID)
	up, err := f.svc.Update(f.ctx, owner, d.ID, before.Revision, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: d.Name,
		Backend: apiv1.DNSBackendEridian, NameserverNodeIDs: []string{a.ID, b.ID}})
	if err != nil || up.Serial <= before.Serial {
		t.Fatalf("update: %+v %v", up, err)
	}
	h, _ = f.svc.History(f.ctx, d.ID, HistoryQuery{})
	if h.Items[0].Kind != apiv1.HistorySettings || !slices.ContainsFunc(h.Items[0].Items, func(it apiv1.DNSChangeItem) bool { return it.Type == apiv1.RecordNS }) {
		t.Errorf("settings entry %+v", h.Items[0])
	}
	// A changed public address refreshes the content (history settings).
	f.mu.Lock()
	rec := f.reach[a.ID]
	rec.Addresses[0].Public = "203.0.113.99:53"
	f.reach[a.ID] = rec
	f.mu.Unlock()
	if err := f.svc.Refresh(f.ctx); err != nil {
		t.Fatal(err)
	}
	after, _ := f.svc.Get(f.ctx, d.ID)
	if after.Serial <= up.Serial || after.SHA256 == up.SHA256 {
		t.Errorf("refresh: %d -> %d", up.Serial, after.Serial)
	}
	// Delete drops records, content and history.
	if err := f.svc.Delete(f.ctx, owner, d.ID, after.Revision); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = f.st.View(f.ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT (SELECT COUNT(*) FROM dns_records) + (SELECT COUNT(*) FROM dns_history) + (SELECT COUNT(*) FROM dns_zone_content)`).Scan(&n)
	})
	if n != 0 {
		t.Errorf("%d rows left", n)
	}
}

// TestHistoryPruneAndUndo: 1000 entries kept; undo restores and refuses
// a set changed since.
func TestHistoryPruneAndUndo(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.com", apiv1.FeatureNameserver)
	d := f.hosted("example.com", a.ID)
	first := f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.1"), upsert("api", apiv1.RecordA, "192.0.2.10"))
	f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.2"))
	// Undo of the first entry: www changed since.
	p, err := f.svc.Undo(f.ctx, d.ID, first.HistorySeq)
	if err != nil {
		t.Fatal(err)
	}
	if p.ChangeSet == nil || p.ChangeSet.UndoOf != first.HistorySeq || !slices.ContainsFunc(p.Problems, func(x apiv1.DNSProblem) bool { return x.Code == apiv1.CodeRevisionMismatch }) {
		t.Fatalf("undo of a changed set: %+v", p)
	}
	// Undo of the last entry applies (kind undo).
	h, _ := f.svc.History(f.ctx, d.ID, HistoryQuery{})
	p, err = f.svc.Undo(f.ctx, d.ID, h.Items[0].Seq)
	if err != nil || len(p.Problems) != 0 {
		t.Fatalf("undo: %+v %v", p, err)
	}
	res, err := f.svc.Apply(f.ctx, owner, d.ID, *p.ChangeSet)
	if err != nil {
		t.Fatal(err)
	}
	list, _ := f.svc.Records(f.ctx, d.ID, RecordQuery{Name: "www"})
	if list.Items[0].Values[0] != "192.0.2.1" {
		t.Errorf("after undo %v", list.Items[0].Values)
	}
	h, _ = f.svc.History(f.ctx, d.ID, HistoryQuery{Limit: 1})
	if h.Items[0].Kind != apiv1.HistoryUndo || h.Items[0].UndoOf == 0 || h.Items[0].Seq != res.HistorySeq || h.NextCursor == "" {
		t.Errorf("undo entry %+v", h)
	}
	// Zone entries cannot be undone.
	zr, _ := f.svc.WriteOwned(f.ctx, owner, d.ID, OwnedChange{Owner: apiv1.OwnerZone, Ref: apiv1.NewID(apiv1.PrefixZone),
		Upserts: []apiv1.DNSRecordSet{{Name: "cdn", Type: apiv1.RecordA, Values: []string{"198.51.100.1"}}}})
	if _, err := f.svc.Undo(f.ctx, d.ID, zr.HistorySeq); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("undo of zone entry: %v", err)
	}
	// Pruning: at most 1000 entries per domain.
	for i := range 1000 {
		f.apply(d.ID, upsert("loop", apiv1.RecordTXT, fmt.Sprint("n", i)))
	}
	var count, oldest int
	_ = f.st.View(f.ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT COUNT(*), MIN(seq) FROM dns_history WHERE domain_id = ?`, d.ID).Scan(&count, &oldest)
	})
	if count != apiv1.MaxDNSHistoryEntries || oldest != 5 { // 4 entries before the loop, 1004 written
		t.Errorf("history %d entries from %d", count, oldest)
	}
	if _, err := f.svc.Undo(f.ctx, d.ID, 1); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Errorf("pruned entry: %v", err)
	}
}

const bindZone = `; example.com, as BIND keeps it
$ORIGIN example.com.
$TTL 1h
@	IN	SOA	ns1.provider.net. hostmaster.example.com. (
		2024010101 ; serial
		3600 600 1209600 300 )
	IN	NS	ns1.provider.net.
	IN	NS	ns2.provider.net.
@	300	IN	A	192.0.2.10
	IN	MX	10 mail
	IN	MX	20 mail.backup.example.net.
	IN	TXT	"v=spf1 include:_spf.example.net" " -all"
www	IN	CNAME	@
mail	IN	A	192.0.2.20
_sip._tcp	SRV	10 5 5060 sip.example.com.
@	CAA	0 issue "letsencrypt.org"
*.dev	IN	A	192.0.2.30
quoted	IN	TXT	"say \"hi\" \\ \195\169"
short	10	IN	A	192.0.2.40
dup	IN	A	192.0.2.50
dup	IN	A	192.0.2.50
other.example.org.	IN	A	192.0.2.60
$INCLUDE other.zone
loc	IN	LOC	52 22 23.000 N 4 53 32.000 E -2.00m
bad	IN	A	300.1.2.3
`

// Cloudflare's "Export" format (BIND-like, TTL 1 = automatic).
const cloudflareZone = `;;
;; Domain:     example.com.
;; Exported:   2024-01-01 00:00:00
;;
;; SOA Record
example.com	3600	IN	SOA	ada.ns.cloudflare.com. dns.cloudflare.com. 2045934291 10000 2400 604800 3600

;; NS Records
example.com.	86400	IN	NS	ada.ns.cloudflare.com.
example.com.	86400	IN	NS	bob.ns.cloudflare.com.

;; A Records
example.com.	1	IN	A	192.0.2.10
api.example.com.	300	IN	A	192.0.2.11

;; CNAME Records
www.example.com.	1	IN	CNAME	example.com.

;; TXT Records
example.com.	1	IN	TXT	"google-site-verification=abc"
`

// TestZoneFileImportExport: a BIND file and a Cloudflare export import
// with per-line errors and warnings; export then import is a no-op.
func TestZoneFileImportExport(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.com", apiv1.FeatureNameserver)
	d := f.hosted("example.com", a.ID)
	imp := func(content string, mode apiv1.DNSImportMode) apiv1.DNSChangePreview {
		t.Helper()
		p, err := f.svc.Import(f.ctx, d.ID, apiv1.DNSImportRequest{Schema: apiv1.SchemaDNSImportRequest, Source: apiv1.ImportZoneFile, Content: content, Mode: mode})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := imp(bindZone, "")
	codes := map[string]int{}
	for _, w := range p.Skipped {
		codes[w.Code]++
	}
	for _, c := range []string{apiv1.WarnSOAIgnored, apiv1.WarnApexNSReplaced, apiv1.WarnOutOfZone, apiv1.WarnUnsupportedType, apiv1.WarnTTLRaised, apiv1.WarnDuplicateMerged} {
		if codes[c] == 0 {
			t.Errorf("no skipped %s: %+v", c, p.Skipped)
		}
	}
	if len(p.Problems) != 1 || !strings.HasPrefix(p.Problems[0].Message, "line 25: bad A") {
		t.Errorf("problems %+v", p.Problems)
	}
	if p.ChangeSet == nil || p.ChangeSet.Kind != apiv1.ChangeKindImport {
		t.Fatalf("change set %+v", p.ChangeSet)
	}
	res, err := f.svc.Apply(f.ctx, owner, d.ID, *p.ChangeSet)
	if err != nil {
		t.Fatal(err)
	}
	list, _ := f.svc.Records(f.ctx, d.ID, RecordQuery{})
	got := map[string]string{}
	for _, rs := range list.Items {
		got[rs.Key()] = strings.Join(rs.Values, "|")
	}
	for k, v := range map[string]string{
		"@/A":           "192.0.2.10",
		"@/MX":          "10 mail.example.com|20 mail.backup.example.net",
		"@/TXT":         "v=spf1 include:_spf.example.net -all",
		"www/CNAME":     "example.com",
		"_sip._tcp/SRV": "10 5 5060 sip.example.com",
		"@/CAA":         `0 issue "letsencrypt.org"`,
		"*.dev/A":       "192.0.2.30",
		"quoted/TXT":    `say "hi" \ é`,
		"short/A":       "192.0.2.40",
	} {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	h, _ := f.svc.History(f.ctx, d.ID, HistoryQuery{Limit: 1})
	if h.Items[0].Kind != apiv1.HistoryImport || h.Items[0].Seq != res.HistorySeq {
		t.Errorf("import entry %+v", h.Items[0])
	}
	// Export, then import of the same file: nothing to change.
	text, err := f.svc.ZoneFile(f.ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "$ORIGIN example.com.") || !strings.Contains(text, `"say \"hi\" \\ \195\169"`) || !strings.Contains(text, "www\t") {
		t.Errorf("export:\n%s", text)
	}
	if p := imp(text, apiv1.ImportReplace); len(p.ChangeSet.Changes) != 0 || len(p.Problems) != 0 {
		t.Errorf("re-import changes %+v problems %+v", p.ChangeSet.Changes, p.Problems)
	}
	// The Cloudflare export, replacing: sets the file lacks are deleted.
	p = imp(cloudflareZone, apiv1.ImportReplace)
	if len(p.Problems) != 0 {
		t.Fatalf("cloudflare problems %+v", p.Problems)
	}
	if _, err := f.svc.Apply(f.ctx, owner, d.ID, *p.ChangeSet); err != nil {
		t.Fatal(err)
	}
	list, _ = f.svc.Records(f.ctx, d.ID, RecordQuery{})
	var user []string
	for _, rs := range list.Items {
		if rs.Owner == apiv1.OwnerUser {
			user = append(user, fmt.Sprintf("%s:%d", rs.Key(), rs.TTL))
		}
	}
	if !slices.Equal(user, []string{"@/A:30", "@/TXT:30", "api/A:300", "www/CNAME:30"}) {
		t.Errorf("after cloudflare import %v", user)
	}
	// Size limit.
	if _, err := f.svc.Import(f.ctx, d.ID, apiv1.DNSImportRequest{Schema: apiv1.SchemaDNSImportRequest, Source: apiv1.ImportZoneFile,
		Content: strings.Repeat("x", apiv1.MaxZoneFileBytes+1)}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Errorf("4 MiB limit: %v", err)
	}
}

// TestDelegationCheck runs against a fake parent and fake nameservers.
func TestDelegationCheck(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.com", apiv1.FeatureNameserver)
	b := f.server("ns-b", f.ams, "203.0.113.2", "ns2.example.net", apiv1.FeatureNameserver)
	d := f.hosted("example.com", a.ID, b.ID)
	check := func() apiv1.DNSDelegationCheck {
		t.Helper()
		del, err := f.svc.CheckDelegation(f.ctx, owner, d.ID)
		if err != nil || del.Check == nil {
			t.Fatal(err)
		}
		return *del.Check
	}
	// Not delegated: the parent lists the old provider.
	f.dns.parent["example.com"] = []string{"ns1.provider.net", "ns2.provider.net"}
	if c := check(); c.State != apiv1.DelegationNotDelegated {
		t.Errorf("not delegated: %+v", c)
	}
	// Mismatch: only one of ours.
	f.dns.parent["example.com"] = []string{"ns1.example.com", "ns9.provider.net"}
	f.dns.glue["ns1.example.com"] = "203.0.113.1"
	if c := check(); c.State != apiv1.DelegationMismatch || !slices.Equal(c.Missing, []string{"ns2.example.net"}) || !slices.Equal(c.Extra, []string{"ns9.provider.net"}) {
		t.Errorf("mismatch: %+v", c)
	}
	// Lame: delegated, servers do not answer.
	f.dns.parent["example.com"] = []string{"ns1.example.com", "ns2.example.net"}
	if c := check(); c.State != apiv1.DelegationLame {
		t.Errorf("lame: %+v", c)
	}
	cur, _ := f.svc.Get(f.ctx, d.ID)
	f.dns.servers["203.0.113.1:53"] = &fakeZone{authoritative: true, soaSerial: cur.Serial}
	f.dns.servers["203.0.113.2:53"] = &fakeZone{authoritative: true, soaSerial: cur.Serial - 1}
	if c := check(); c.State != apiv1.DelegationStaleSerial {
		t.Errorf("stale: %+v", c)
	}
	f.dns.servers["203.0.113.2:53"].soaSerial = cur.Serial
	if c := check(); c.State != apiv1.DelegationOK || !c.GlueOK || c.DSAtParent {
		t.Errorf("ok: %+v", c)
	}
	// Wrong glue at the parent.
	f.dns.glue["ns1.example.com"] = "198.51.100.1"
	if c := check(); c.State != apiv1.DelegationMismatch || c.GlueOK {
		t.Errorf("glue: %+v", c)
	}
	f.dns.glue["ns1.example.com"] = "203.0.113.1"
	// DS at the parent: told first in the instructions.
	f.dns.ds["example.com"] = true
	del, err := f.svc.CheckDelegation(f.ctx, owner, d.ID)
	if err != nil || !del.Check.DSAtParent || !strings.Contains(del.Instructions[0], "DS") {
		t.Errorf("ds: %+v %v", del, err)
	}
	if !slices.ContainsFunc(del.Instructions, func(s string) bool { return strings.Contains(s, "ns1.example.com → 203.0.113.1") }) {
		t.Errorf("glue instruction: %v", del.Instructions)
	}
	got, _ := f.svc.Get(f.ctx, d.ID)
	if got.Delegation != apiv1.DelegationOK {
		t.Errorf("domain delegation %s", got.Delegation)
	}
	// The parent cannot be found: state error.
	f.res.Parent = func(context.Context, string) (string, []string, error) { return "", nil, fmt.Errorf("no parent") }
	if c := check(); c.State != apiv1.DelegationError {
		t.Errorf("error: %+v", c)
	}
}

// TestMoveCheck compares the current provider with Eridian per record.
func TestMoveCheck(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.net", apiv1.FeatureNameserver)
	d := f.hosted("example.com", a.ID)
	f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.1"), upsert("@", apiv1.RecordTXT, "hello"))
	f.dns.parent["example.com"] = []string{"ns1.provider.net"}
	f.dns.glue["ns1.provider.net"] = "198.51.100.53"
	f.dns.servers["198.51.100.53:53"] = provider(map[string]string{"www.example.com/TypeA": "192.0.2.1", "example.com/TypeTXT": "hello", "example.com/TypeA": "192.0.2.80"})
	f.dns.servers["203.0.113.1:53"] = provider(map[string]string{"www.example.com/TypeA": "192.0.2.1", "example.com/TypeTXT": "hello"})
	c, err := f.svc.MoveCheck(f.ctx, d.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]apiv1.DNSMoveState{}
	for _, r := range c.Records {
		states[r.Name+"/"+string(r.Type)] = r.State
	}
	if states["www/A"] != apiv1.MoveSame || states["@/TXT"] != apiv1.MoveSame || states["@/A"] != apiv1.MoveOnlyCurrent || c.Ready || c.Differing != 1 {
		t.Errorf("move check %+v", c)
	}
	// Same answers everywhere: ready, unless the parent has DS records.
	f.apply(d.ID, upsert("@", apiv1.RecordA, "192.0.2.80"))
	f.dns.servers["203.0.113.1:53"] = f.dns.servers["198.51.100.53:53"]
	if c, err := f.svc.MoveCheck(f.ctx, d.ID, nil); err != nil || !c.Ready {
		t.Errorf("same answers: %+v %v", c, err)
	}
	f.dns.ds["example.com"] = true
	if c, err := f.svc.MoveCheck(f.ctx, d.ID, nil); err != nil || c.Ready || !strings.Contains(c.Message, "DS") {
		t.Errorf("DS at the parent: %+v %v", c, err)
	}
}

// TestAlertsGrace: raised only after the grace period, resolved when clear.
func TestAlertsGrace(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.com", apiv1.FeatureNameserver)
	b := f.server("ns-b", f.ams, "203.0.113.2", "ns2.example.net", apiv1.FeatureNameserver)
	d := f.hosted("example.com", a.ID, b.ID)
	f.serving(a.ID, d, d.Serial)
	f.serving(b.ID, d, d.Serial)
	down := apiv1.AlertDNSNameserverDown + ":" + d.ID
	staleKey := apiv1.AlertDNSCopyStale + ":" + d.ID
	if err := f.svc.EvaluateAlerts(f.ctx); err != nil || len(f.alerts.open) != 0 {
		t.Fatalf("clean: %v %v", err, f.alerts.open)
	}
	f.nodes.set(b.ID, func(v *control.NameserverView) { v.Conn = apiv1.ConnOffline })
	_ = f.svc.EvaluateAlerts(f.ctx)
	f.advance(4 * time.Minute)
	_ = f.svc.EvaluateAlerts(f.ctx)
	if f.alerts.has(down) {
		t.Error("raised before the grace period")
	}
	f.advance(2 * time.Minute)
	_ = f.svc.EvaluateAlerts(f.ctx)
	if !f.alerts.has(down) {
		t.Error("not raised after 5 minutes")
	}
	f.nodes.set(b.ID, func(v *control.NameserverView) { v.Conn = apiv1.ConnOnline })
	_ = f.svc.EvaluateAlerts(f.ctx)
	if f.alerts.has(down) {
		t.Error("not resolved")
	}
	// A copy out of date for 10 minutes.
	f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.1"))
	_ = f.svc.EvaluateAlerts(f.ctx)
	f.advance(11 * time.Minute)
	_ = f.svc.EvaluateAlerts(f.ctx)
	if !f.alerts.has(staleKey) {
		t.Error("stale copy not raised")
	}
	cur, _ := f.svc.Get(f.ctx, d.ID)
	f.serving(a.ID, cur, cur.Serial)
	f.serving(b.ID, cur, cur.Serial)
	_ = f.svc.EvaluateAlerts(f.ctx)
	if f.alerts.has(staleKey) {
		t.Error("stale copy not resolved")
	}
	// Delegation wrong for an hour.
	f.dns.parent["example.com"] = []string{"ns1.example.com"}
	f.dns.glue["ns1.example.com"] = "203.0.113.1"
	if _, err := f.svc.CheckDelegation(f.ctx, owner, d.ID); err != nil {
		t.Fatal(err)
	}
	_ = f.svc.EvaluateAlerts(f.ctx)
	f.advance(61 * time.Minute)
	_ = f.svc.EvaluateAlerts(f.ctx)
	if !f.alerts.has(apiv1.AlertDNSDelegation + ":" + d.ID) {
		t.Error("delegation alert not raised")
	}
	// A nameserver's public address changes.
	f.svc.noteAddresses(mustFleet(t, f))
	f.mu.Lock()
	rec := f.reach[a.ID]
	rec.Addresses[0].Public = "203.0.113.77:53"
	f.reach[a.ID] = rec
	f.mu.Unlock()
	f.svc.Step(f.ctx)
	f.advance(11 * time.Minute)
	_ = f.svc.EvaluateAlerts(f.ctx)
	if !f.alerts.has(apiv1.AlertDNSNameserverAddress + ":" + a.ID) {
		t.Errorf("address alert not raised: %v", f.alerts.open)
	}
}

func mustFleet(t *testing.T, f *fixture) *fleet {
	t.Helper()
	var fl *fleet
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		var err error
		fl, err = f.svc.readFleet(r)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return fl
}

// TestConcurrentApply: two editors with the same expected revision, one wins.
func TestConcurrentApply(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.com", apiv1.FeatureNameserver)
	d := f.hosted("example.com", a.ID)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = f.svc.Apply(f.ctx, owner, d.ID, cs(d.Revision, upsert("www", apiv1.RecordA, fmt.Sprintf("192.0.2.%d", i+1))))
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch apiv1.CodeOf(err) {
		case "":
			ok++
		case apiv1.CodeRevisionMismatch:
		default:
			t.Errorf("unexpected %v", err)
		}
	}
	cur, _ := f.svc.Get(f.ctx, d.ID)
	h, _ := f.svc.History(f.ctx, d.ID, HistoryQuery{})
	if ok != 1 || cur.Revision != d.Revision+1 || len(h.Items) != 1 {
		t.Errorf("%d winners, revision %d, %d entries", ok, cur.Revision, len(h.Items))
	}
}

// TestRestartAndRestore: a new service over the same store, and a store
// restored from a VACUUM INTO backup, see the same domains and content.
func TestRestartAndRestore(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.com", apiv1.FeatureNameserver)
	d := f.hosted("example.com", a.ID)
	f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.1"))
	want, _ := f.svc.Get(f.ctx, d.ID)
	f.svc = f.newService()
	if err := f.svc.Refresh(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.svc.Get(f.ctx, d.ID); got.Serial != want.Serial || got.SHA256 != want.SHA256 || got.Revision != want.Revision {
		t.Errorf("restart moved the domain: %+v", got)
	}
	backup := t.TempDir() + "/backup.db"
	if err := store.SnapshotFile(f.ctx, f.dbPath, backup); err != nil {
		t.Fatal(err)
	}
	f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.2")) // after the backup
	rst, err := store.Open(f.ctx, backup, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer rst.Close()
	f.st = rst
	f.svc = f.newService()
	got, err := f.svc.Get(f.ctx, d.ID)
	if err != nil || got.Serial != want.Serial || got.SHA256 != want.SHA256 {
		t.Fatalf("restored %+v %v", got, err)
	}
	list, _ := f.svc.Records(f.ctx, d.ID, RecordQuery{Name: "www"})
	h, _ := f.svc.History(f.ctx, d.ID, HistoryQuery{})
	if list.Items[0].Values[0] != "192.0.2.1" || len(h.Items) != 1 {
		t.Errorf("restored records %+v history %d", list.Items, len(h.Items))
	}
	// Changes go on from the restored serial.
	if r := f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.3")); r.Serial <= want.Serial {
		t.Errorf("serial after restore %d", r.Serial)
	}
	_ = json.Marshal
	_ = auth.Static
}

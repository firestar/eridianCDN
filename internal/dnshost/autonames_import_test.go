package dnshost

import (
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestImportBesideNameserverNames: a zone file with an address of the other
// family or a CNAME at a name Eridian keeps is imported without those sets,
// not refused as a whole.
func TestImportBesideNameserverNames(t *testing.T) {
	f := newFixture(t)
	host := f.server("host", f.sfo, "192.0.2.50", "dns.example.org", nsf)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	b := f.server("b", f.sfo, "192.0.2.2", "", nsf)
	d := f.hosted("example.com", host.ID)
	f.nameserverDomain(d.ID)
	f.sync()
	p, err := f.svc.Import(f.ctx, d.ID, apiv1.DNSImportRequest{Schema: apiv1.SchemaDNSImportRequest, Source: apiv1.ImportZoneFile,
		Content: "$ORIGIN example.com.\n$TTL 300\nns1 IN A 203.0.113.7\nns1 IN AAAA 2001:db8::7\nns1 IN TXT \"a note\"\nns2 IN CNAME old.example.net.\nwww IN A 203.0.113.80\n"})
	if err != nil || len(p.Problems) != 0 {
		t.Fatalf("import: %v, problems %+v", err, p.Problems)
	}
	var skipped []string
	for _, w := range p.Skipped {
		skipped = append(skipped, apiv1.RecordKey(w.Name, w.Type))
	}
	slices.Sort(skipped)
	if want := []string{apiv1.RecordKey("ns1", apiv1.RecordA), apiv1.RecordKey("ns1", apiv1.RecordAAAA), apiv1.RecordKey("ns2", apiv1.RecordCNAME)}; !slices.Equal(skipped, want) {
		t.Fatalf("skipped %v, want %v", skipped, want)
	}
	if _, err := f.svc.Apply(f.ctx, owner, d.ID, *p.ChangeSet); err != nil {
		t.Fatal(err)
	}
	if v := f.served(d.ID, "www", apiv1.RecordA); !slices.Equal(v, []string{"203.0.113.80"}) {
		t.Fatalf("www %v", v)
	}
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
	f.want(b.ID, "ns2.example.com", apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync)
}

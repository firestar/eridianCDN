package dnshost

import (
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// TestAutoNamesProviderMove: when the nameserver domain moves to another
// DNS provider account, the names are kept through the new one and the
// records at the previous one stay (resolvers use them until the delegation
// changed) until the names are not needed any more.
func TestAutoNamesProviderMove(t *testing.T) {
	f := newProviderFixture(t, apiv1.DNSCloudflare)
	a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
	f.nameserverDomain(f.dom.ID)
	f.sync()
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)

	next, err := f.acme.Create(f.ctx, owner, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "second", Kind: apiv1.DNSCloudflare,
		AuthRef: f.prov.AuthRef, Zones: []string{"example.com"}, Nameservers: []string{f.dns.DNSAddr()}, PropagationSeconds: 10})
	if err != nil {
		t.Fatal(err)
	}
	d, _ := f.svc.Get(f.ctx, f.dom.ID)
	if _, err := f.svc.Update(f.ctx, owner, d.ID, d.Revision, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: d.Name,
		Backend: d.Backend, ProviderID: next.ID}); err != nil {
		t.Fatal(err)
	}
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordPending)
	owned := func() map[string]int {
		t.Helper()
		out := map[string]int{}
		if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
			rows, err := readNSRows(r)
			for k, w := range rows {
				if w.managed {
					out[k.provider]++
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	f.sync()
	f.sync()
	f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
	f.at("ns1.example.com", "A", "192.0.2.1")
	if o := owned(); o[f.prov.ID] != 1 || o[next.ID] != 1 {
		t.Fatalf("owned after the move: %v", o)
	}
	f.nameserverDomain("")
	f.sync()
	f.at("ns1.example.com", "A")
	if o := owned(); len(o) != 0 {
		t.Fatalf("owned after switching off: %v", o)
	}
}

package controller

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/auth"
	"eridian/internal/dnshost"
	"eridian/internal/secrets"
)

// TestDNSProviderDomain: a provider domain is read and edited through the
// DNS provider adapters (card D3, mock provider), and a provider zone
// imports into a hosted domain of the same name.
func TestDNSProviderDomain(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	_, st := testAuth(t, dir)
	mock := dnstest.New(t, "example.test")
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "controller", secrets.DirName)})
	dnsp := acmedns.New(auth.Static(st), acmedns.Options{Secrets: sec, Endpoints: mock.Endpoints(), Poll: 20 * time.Millisecond})
	dnsp.Register()
	owner := apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	data, _ := json.Marshal(mock.Credential("cloudflare"))
	cred, _, err := sec.Create(ctx, owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "cloudflare", Data: data}, "password")
	if err != nil {
		t.Fatal(err)
	}
	p, err := dnsp.Create(ctx, owner, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "cf", Kind: apiv1.DNSCloudflare,
		AuthRef: cred.ID, Zones: []string{"example.test"}})
	if err != nil {
		t.Fatal(err)
	}
	mock.SetRecord("www.example.test", "A", 300, "192.0.2.1")
	svc := dnshost.New(auth.Static(st), dnshost.Options{Providers: dnshost.ProviderFuncs{
		List: func(ctx context.Context, id, zone string) ([]apiv1.DNSRecordSet, error) {
			zr, err := dnsp.ListRecords(ctx, id, zone, acmedns.ListOptions{})
			return zr.Sets, err
		},
		Preview: dnsp.PreviewChanges, Apply: dnsp.ApplyChanges,
		Import: func(ctx context.Context, id, domain string) ([]apiv1.DNSRecordSet, []apiv1.DNSWarning, []apiv1.DNSWarning, error) {
			pi, err := dnsp.ImportFromProvider(ctx, id, domain)
			return pi.Sets, pi.Skipped, pi.Warnings, err
		}},
		Resolver: &dnshost.Resolver{Parent: func(context.Context, string) (string, []string, error) {
			return "", nil, &apiv1.Error{Code: apiv1.CodeUnavailable, Message: "no DNS in tests"}
		}}})
	d, err := svc.Create(ctx, owner, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: "example.test",
		Backend: apiv1.DNSBackendProvider, ProviderID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	list, err := svc.Records(ctx, d.ID, dnshost.RecordQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(list.Items, func(rs apiv1.DNSRecordSet) bool { return rs.Key() == "www/A" && rs.Values[0] == "192.0.2.1" }) || list.ReadAt == nil {
		t.Fatalf("provider records %+v", list)
	}
	cs := apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, Changes: []apiv1.DNSChange{{Op: apiv1.DNSUpsert, Name: "api", Type: apiv1.RecordA, TTL: 300, Values: []string{"192.0.2.2"}}}}
	prev, err := svc.Preview(ctx, d.ID, cs)
	if err != nil || prev.DomainID != d.ID || len(prev.Items) != 1 || prev.Items[0].Action != apiv1.DNSCreate {
		t.Fatalf("preview %+v %v", prev, err)
	}
	res, err := svc.Apply(ctx, owner, d.ID, cs)
	if err != nil || res.Items[0].Error != nil {
		t.Fatalf("apply %+v %v", res, err)
	}
	if _, v := mock.Record("api.example.test", "A"); !slices.Equal(v, []string{"192.0.2.2"}) {
		t.Errorf("at the provider: %v", v)
	}
	if _, err := svc.History(ctx, d.ID, dnshost.HistoryQuery{}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("history of a provider domain: %v", err)
	}
	// Move to Eridian: forget the provider domain, add a hosted one and
	// import the provider zone.
	if err := svc.Delete(ctx, owner, d.ID, d.Revision); err != nil {
		t.Fatal(err)
	}
	h, err := svc.Create(ctx, owner, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: "example.test", Backend: apiv1.DNSBackendEridian})
	if err != nil {
		t.Fatal(err)
	}
	imp, err := svc.Import(ctx, h.ID, apiv1.DNSImportRequest{Schema: apiv1.SchemaDNSImportRequest, Source: apiv1.ImportProvider, ProviderID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, ch := range imp.ChangeSet.Changes {
		keys = append(keys, apiv1.RecordKey(ch.Name, ch.Type))
	}
	if !slices.Contains(keys, "www/A") || !slices.Contains(keys, "api/A") || len(imp.Problems) != 0 {
		t.Fatalf("import %v %+v", keys, imp.Problems)
	}
	if r, err := svc.Apply(ctx, owner, h.ID, *imp.ChangeSet); err != nil || r.HistorySeq == 0 {
		t.Fatalf("apply import %+v %v", r, err)
	}
}

package acmedns_test

import (
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestAddressRecords (v41 managed zone DNS) runs every provider kind
// against its mock: an existing set is read, a new A set and an AAAA set
// are created, replaced and deleted, TXT records on the same name are
// untouched, and Covers follows the provider's zones. Cloudflare records
// are DNS-only and carry the comment "eridian-managed".
func TestAddressRecords(t *testing.T) {
	for _, kind := range apiv1.DNSProviderKinds() {
		t.Run(string(kind), func(t *testing.T) {
			f := newFixture(t)
			p := f.provider(kind, f.credential(kind, f.dns.Credential(string(kind))).ID)
			ctx := f.ctx

			f.dns.SetAddress("old.example.com", "A", "198.51.100.9")
			if got, err := f.svc.AddressRecords(ctx, p.ID, "old.example.com", "A"); err != nil || !slices.Equal(got, []string{"198.51.100.9"}) {
				t.Fatalf("existing set: %v %v", got, err)
			}
			if got, err := f.svc.AddressRecords(ctx, p.ID, "none.example.com", "A"); err != nil || len(got) != 0 {
				t.Fatalf("missing set: %v %v", got, err)
			}

			if err := f.svc.Present(ctx, p.ID, "www.example.com", []string{"txt-value"}); err != nil {
				t.Fatal(err)
			}
			name := "_acme-challenge.www.example.com"
			want := []string{"203.0.113.1", "203.0.113.2"}
			if err := f.svc.SetAddressRecords(ctx, p.ID, name, "A", []string{"203.0.113.2", "203.0.113.1"}, 300); err != nil {
				t.Fatal(err)
			}
			if got := f.dns.Address(name, "A"); !slices.Equal(got, want) {
				t.Fatalf("created A %v", got)
			}
			if got, err := f.svc.AddressRecords(ctx, p.ID, name, "A"); err != nil || !slices.Equal(got, want) {
				t.Fatalf("read back %v %v", got, err)
			}
			if got := f.dns.Records(name); !slices.Equal(got, []string{"txt-value"}) {
				t.Fatalf("TXT changed: %v", got)
			}
			if kind == apiv1.DNSCloudflare {
				if c := f.dns.AddressComments(name, "A"); !slices.Equal(c, []string{"eridian-managed", "eridian-managed"}) {
					t.Fatalf("cloudflare comments %v", c)
				}
			}
			if err := f.svc.SetAddressRecords(ctx, p.ID, name, "AAAA", []string{"2001:DB8::1"}, 300); err != nil {
				t.Fatal(err)
			}
			if got := f.dns.Address(name, "AAAA"); !slices.Equal(got, []string{"2001:db8::1"}) {
				t.Fatalf("AAAA %v", got)
			}
			if err := f.svc.SetAddressRecords(ctx, p.ID, name, "A", []string{"203.0.113.2", "203.0.113.3"}, 60); err != nil {
				t.Fatal(err)
			}
			if got := f.dns.Address(name, "A"); !slices.Equal(got, []string{"203.0.113.2", "203.0.113.3"}) {
				t.Fatalf("replaced A %v", got)
			}
			for _, typ := range []string{"A", "AAAA"} {
				if err := f.svc.SetAddressRecords(ctx, p.ID, name, typ, nil, 60); err != nil {
					t.Fatal(err)
				}
				// Deleting a set that is gone is not an error.
				if err := f.svc.SetAddressRecords(ctx, p.ID, name, typ, nil, 60); err != nil {
					t.Fatal(err)
				}
			}
			if got := f.dns.AddressNames(); !slices.Equal(got, []string{"A old.example.com"}) {
				t.Fatalf("sets left %v", got)
			}
			if err := f.svc.SetAddressRecords(ctx, p.ID, name, "A", []string{"2001:db8::1"}, 60); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
				t.Fatalf("IPv6 in A: %v", err)
			}
			if !f.svc.Covers(ctx, p.ID, "a.b.example.net") || f.svc.Covers(ctx, p.ID, "example.org") || f.svc.Covers(ctx, "dnsp_missing", "example.com") {
				t.Fatal("covers")
			}
			f.dns.SetFailing(true)
			if _, err := f.svc.AddressRecords(ctx, p.ID, "old.example.com", "A"); err == nil {
				t.Fatal("failing provider read succeeded")
			}
		})
	}
}

package dnsrecords

import (
	"slices"
	"testing"
	"time"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/auth"
)

// Site DNS and DNS-01 on the same provider (contract v51 section 5.3: "S3
// tests both with the site DNS"). A certificate's _acme-challenge TXT and
// the site's A sets live side by side in one zone: the challenge is
// written and removed without touching the site's addresses, site DNS
// passes during the challenge leave the TXT alone, and the owners never
// clash (acme for the challenge, service for the site's sets).

func findSet(sets []apiv1.DNSRecordSet, name string, typ apiv1.RecordType) *apiv1.DNSRecordSet {
	for i := range sets {
		if sets[i].Name == name && sets[i].Type == typ {
			return &sets[i]
		}
	}
	return nil
}

// TestSiteDNSWithDNS01 (Cloudflare mock): DNS-01 for the apex and a
// subdomain of a site whose delivery.dns manages both at the same
// provider.
func TestSiteDNSWithDNS01(t *testing.T) {
	f := newSiteFixture(t)
	// The propagation check asks the mock's nameserver (no NS lookup).
	req := apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: f.prov.Name, Kind: f.prov.Kind, AuthRef: f.prov.AuthRef,
		Zones: f.prov.Zones, Nameservers: []string{f.dns.DNSAddr()}, PropagationSeconds: 10}
	p, err := f.acme.Update(f.ctx, owner, f.prov.ID, f.prov.Revision, req)
	if err != nil {
		t.Fatal(err)
	}
	f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "")
	f.node("sfo-edge-02", f.sfo, apiv1.RoleEdge, "203.0.113.12", "")
	sid := apiv1.NewID(apiv1.PrefixService)
	f.site(sid, []string{"example.com", "shop.example.com"}, f.sfo, &apiv1.ZoneDNS{ProviderID: p.ID, Families: apiv1.DNSFamiliesIPv4})
	f.pass(false)
	addrs := []string{"203.0.113.11", "203.0.113.12"}
	wantSite := func(when string) {
		t.Helper()
		for _, name := range []string{"example.com", "shop.example.com"} {
			if got := f.dns.Address(name, "A"); !slices.Equal(got, addrs) {
				t.Fatalf("%s: %s A = %v, want %v", when, name, got, addrs)
			}
		}
		st := f.serviceStatus(sid)
		if st.InSync != 2 || st.Conflicts != 0 || st.Errors != 0 {
			t.Fatalf("%s: site DNS status %+v", when, st)
		}
	}
	wantSite("before the challenge")
	writes := func() int { return f.dns.Calls("cf.create") + f.dns.Calls("cf.patch") + f.dns.Calls("cf.delete") }
	aWrites := writes()

	if err := f.acme.Present(f.ctx, p.ID, "shop.example.com", []string{"tok-shop"}); err != nil {
		t.Fatal(err)
	}
	if err := f.acme.Present(f.ctx, p.ID, "example.com", []string{"tok-apex"}); err != nil {
		t.Fatal(err)
	}
	if got := f.dns.TXT("_acme-challenge.shop.example.com"); !slices.Equal(got, []string{"tok-shop"}) {
		t.Fatalf("shop challenge TXT %v", got)
	}
	if got := f.dns.TXT("_acme-challenge.example.com"); !slices.Equal(got, []string{"tok-apex"}) {
		t.Fatalf("apex challenge TXT %v", got)
	}
	wantSite("challenge published")
	// Owners side by side: acme for the challenges, service for the
	// site's address sets.
	zr, err := f.acme.ListRecords(f.ctx, p.ID, "example.com", acmedns.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		typ   apiv1.RecordType
		owner apiv1.RecordOwner
		ref   string
	}{{"_acme-challenge.shop", apiv1.RecordTXT, apiv1.OwnerACME, ""}, {"_acme-challenge", apiv1.RecordTXT, apiv1.OwnerACME, ""},
		{"shop", apiv1.RecordA, apiv1.OwnerService, sid}, {"@", apiv1.RecordA, apiv1.OwnerService, sid}} {
		rs := findSet(zr.Sets, c.name, c.typ)
		if rs == nil && c.name == "@" {
			rs = findSet(zr.Sets, "", c.typ)
		}
		if rs == nil || rs.Owner != c.owner || (c.ref != "" && rs.OwnerRef != c.ref) {
			t.Fatalf("%s %s: %+v (sets %+v)", c.name, c.typ, rs, zr.Sets)
		}
	}
	// Site DNS passes while the challenge runs (a timed one, a manual
	// sync) neither touch the TXT nor rewrite the unchanged A sets.
	f.pass(false)
	f.pass(true)
	if got := f.dns.TXT("_acme-challenge.shop.example.com"); !slices.Equal(got, []string{"tok-shop"}) {
		t.Fatalf("site DNS pass changed the challenge: %v", got)
	}
	wantSite("site DNS pass during the challenge")
	if n := writes(); n != aWrites+2 { // the two TXT records only
		t.Fatalf("writes during the challenge: %d, want %d", n, aWrites+2)
	}

	for _, d := range [][2]string{{"shop.example.com", "tok-shop"}, {"example.com", "tok-apex"}} {
		if err := f.acme.CleanUp(f.ctx, p.ID, d[0], []string{d[1]}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"_acme-challenge.shop.example.com", "_acme-challenge.example.com"} {
		if got := f.dns.TXT(name); len(got) != 0 {
			t.Fatalf("%s left: %v", name, got)
		}
	}
	wantSite("challenge removed")
	f.pass(true)
	wantSite("site DNS pass after the challenge")
}

// TestSiteDNSWithDNS01Eridian (kind eridian hosted domain): the challenge
// set is owned by acme and the site's sets by the service in the same
// hosted domain; neither write takes or drops the other's set, the
// nameservers answer both, and cleanup leaves the site's addresses.
func TestSiteDNSWithDNS01Eridian(t *testing.T) {
	f := newSiteFixture(t)
	env, p := f.hosted()
	f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "")
	f.node("sfo-edge-02", f.sfo, apiv1.RoleEdge, "203.0.113.12", "")
	sid := apiv1.NewID(apiv1.PrefixService)
	f.site(sid, []string{"example.com", "shop.example.com"}, f.sfo, &apiv1.ZoneDNS{ProviderID: p.ID, Families: apiv1.DNSFamiliesIPv4})
	f.pass(false)
	addrs := []string{"203.0.113.11", "203.0.113.12"}
	wantSite := func(when string) {
		t.Helper()
		rs := env.Set("shop", apiv1.RecordA)
		if rs == nil || rs.Owner != apiv1.OwnerService || rs.OwnerRef != sid || !slices.Equal(rs.Values, addrs) {
			t.Fatalf("%s: shop A set %+v", when, rs)
		}
		if got := served(t, env, "shop.example.com", dns.TypeA); !slices.Equal(got, addrs) {
			t.Fatalf("%s: shop answered %v", when, got)
		}
		if got := served(t, env, "example.com", dns.TypeA); !slices.Equal(got, addrs) {
			t.Fatalf("%s: apex answered %v", when, got)
		}
		st := f.serviceStatus(sid)
		if st.InSync != 2 || st.Conflicts != 0 || st.Errors != 0 {
			t.Fatalf("%s: site DNS status %+v", when, st)
		}
	}
	wantSite("before the challenge")

	// The certificate side (certs.DNS): the controller's DNS provider
	// service, whose propagation check reaches the test nameservers
	// through env.Dial (as the acmedns hosted tests wire it).
	ch := acmedns.New(auth.Static(f.st), acmedns.Options{Poll: 20 * time.Millisecond, Dial: env.Dial})
	ch.UseHosted(env.Hosted)
	if err := ch.Present(f.ctx, p.ID, "shop.example.com", []string{"tok-shop"}); err != nil {
		t.Fatal(err)
	}
	if err := ch.Present(f.ctx, p.ID, "example.com", []string{"tok-apex"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"_acme-challenge.shop", "tok-shop"}, {"_acme-challenge", "tok-apex"}} {
		rs := env.Set(c[0], apiv1.RecordTXT)
		if rs == nil || rs.Owner != apiv1.OwnerACME || rs.OwnerRef == sid || !slices.Equal(rs.Values, []string{c[1]}) {
			t.Fatalf("challenge set %s: %+v", c[0], rs)
		}
	}
	if got := served(t, env, "_acme-challenge.shop.example.com", dns.TypeTXT); !slices.Equal(got, []string{"tok-shop"}) {
		t.Fatalf("challenge answered %v", got)
	}
	wantSite("challenge published")
	// A site DNS pass during the challenge keeps the acme set.
	f.pass(true)
	if rs := env.Set("_acme-challenge.shop", apiv1.RecordTXT); rs == nil || rs.Owner != apiv1.OwnerACME {
		t.Fatalf("site DNS pass took the challenge set: %+v", rs)
	}
	wantSite("site DNS pass during the challenge")

	for _, d := range [][2]string{{"shop.example.com", "tok-shop"}, {"example.com", "tok-apex"}} {
		if err := ch.CleanUp(f.ctx, p.ID, d[0], []string{d[1]}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"_acme-challenge.shop", "_acme-challenge"} {
		if rs := env.Set(name, apiv1.RecordTXT); rs != nil {
			t.Fatalf("challenge %s left: %+v", name, rs)
		}
	}
	wantSite("challenge removed")
	f.pass(true)
	wantSite("site DNS pass after the challenge")
}

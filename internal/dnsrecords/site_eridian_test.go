package dnsrecords

import (
	"slices"
	"strings"
	"testing"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
)

// TestSiteDNSEridian: a site whose DNS provider is kind eridian gets its
// domains (the apex included) as sets owned by the service in the hosted
// domain, answered by the nameservers; a user set is a conflict until
// adopted, the records editor refuses to change the site's sets, and an
// edge leaving takes its address out of what the nameservers answer.
func TestSiteDNSEridian(t *testing.T) {
	f := newSiteFixture(t)
	env, p := f.hosted()
	e1 := f.node("sfo-edge-01", f.sfo, apiv1.RoleEdge, "203.0.113.11", "")
	f.node("sfo-edge-02", f.sfo, apiv1.RoleEdge, "203.0.113.12", "")
	if err := env.UserSet("shop", apiv1.RecordA, "198.51.100.7"); err != nil {
		t.Fatal(err)
	}
	sid := apiv1.NewID(apiv1.PrefixService)
	f.site(sid, []string{"example.com", "shop.example.com"}, f.sfo, &apiv1.ZoneDNS{ProviderID: p.ID, Families: apiv1.DNSFamiliesIPv4})
	f.pass(false)
	rs := env.Set("", apiv1.RecordA)
	if rs == nil {
		rs = env.Set("@", apiv1.RecordA)
	}
	if rs == nil || rs.Owner != apiv1.OwnerService || rs.OwnerRef != sid || !slices.Equal(rs.Values, []string{"203.0.113.11", "203.0.113.12"}) ||
		rs.TTL != apiv1.DefaultSiteDNSTTL {
		t.Fatalf("apex set %+v; status %+v", rs, f.serviceStatus(sid))
	}
	if got := served(t, env, "example.com", dns.TypeA); !slices.Equal(got, []string{"203.0.113.11", "203.0.113.12"}) {
		t.Fatalf("apex answered %v", got)
	}
	st := f.serviceStatus(sid)
	if st.ProviderKind != apiv1.DNSEridian || srecord(st, "shop.example.com", "A").State != apiv1.ZoneDNSConflict {
		t.Fatalf("status %+v", st)
	}
	if rs := env.Set("shop", apiv1.RecordA); rs.Owner != apiv1.OwnerUser {
		t.Fatalf("user set taken without adopt: %+v", rs)
	}
	if err := env.UserSet("shop", apiv1.RecordA, "198.51.100.9"); err != nil {
		t.Fatal(err) // still the user's
	}
	if _, err := f.svc.ServiceAdopt(f.ctx, owner, sid, apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: "shop.example.com", Type: "A"}); err != nil {
		t.Fatal(err)
	}
	if rs := env.Set("shop", apiv1.RecordA); rs.Owner != apiv1.OwnerService || rs.OwnerRef != sid {
		t.Fatalf("adopted %+v", rs)
	}
	// The records editor refuses to change a site's set, naming it.
	err := env.UserSet("shop", apiv1.RecordA, "192.0.2.1")
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), sid) {
		t.Fatalf("user change of a site set: %v", err)
	}
	// e1 goes offline: the nameservers stop answering its address.
	f.down[e1.ID] = true
	f.pass(false)
	if got := served(t, env, "example.com", dns.TypeA); !slices.Equal(got, []string{"203.0.113.12"}) {
		t.Fatalf("after e1 left: %v", got)
	}
}

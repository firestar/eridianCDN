package publish

import (
	"context"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// Site domains against zones and other sites (contract v51 section 5.1).

func siteRequest(name string, domains []string, nodes []string, d *apiv1.ZoneDNS) apiv1.ServiceRequest {
	rq := proxyRequest(name, domains, nodes)
	rq.Delivery = &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, DNS: d}
	return rq
}

// svcOf is rq stored as service n.
func svcOf(rq apiv1.ServiceRequest, n int) apiv1.Service {
	return rq.Service(vid(apiv1.PrefixService, n), 1)
}

func (f *rolloutFixture) zoneRoute(n int, svc, hostname, edgeDomain string) apiv1.ZoneRoute {
	f.t.Helper()
	z := apiv1.ZoneRoute{Schema: apiv1.SchemaZoneRoute, ID: vid(apiv1.PrefixZone, n), ServiceID: svc, SiteID: vid(apiv1.PrefixSite, 1),
		Hostname: hostname, EdgeDomain: edgeDomain, LookupNodeIDs: []string{f.nodes[0]}, Strategy: apiv1.StrategyLeastUtilization, Revision: 1}
	f.put(apiv1.ResourceZone, z.ID, z)
	return z
}

func (f *rolloutFixture) conflictOf(may func(string) bool, sv apiv1.Service) *apiv1.Error {
	f.t.Helper()
	var got error
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		got = conflictCheck(may)(r, &sv)
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
	e, _ := got.(*apiv1.Error)
	if got != nil && e == nil {
		f.t.Fatalf("not an API error: %v", got)
	}
	return e
}

// TestSiteDomainConflicts: the 409 and 422 of the contract's table on the
// service side; files services keep today's rules.
func TestSiteDomainConflicts(t *testing.T) {
	f := newRolloutFixture(t, 1)
	all := func(string) bool { return true }
	files := svcOf(proxyRequest("files", []string{"files.example.test"}, f.nodes), 1)
	f.put(apiv1.ResourceService, files.ID, files)
	f.zoneRoute(1, files.ID, "zone.example.test", "cdn.example.test")

	site := func(n int, domains ...string) apiv1.Service {
		return svcOf(siteRequest("site"+strings.Repeat("x", n), domains, f.nodes, nil), 10+n)
	}
	for _, c := range []struct {
		domains       []string
		field, reason string
		code          apiv1.Code
	}{
		{[]string{"app.example.test", "zone.example.test"}, "domains[1]", "zone_hostname", apiv1.CodeConflict},
		{[]string{"eu.cdn.example.test"}, "domains[0]", "edge_domain", apiv1.CodeConflict},
	} {
		e := f.conflictOf(all, site(1, c.domains...))
		if e == nil || e.Code != c.code || e.Field != c.field || e.Details["reason"] != c.reason || e.Details["zone_id"] != vid(apiv1.PrefixZone, 1) ||
			e.Code.HTTPStatus() != 409 {
			t.Fatalf("%v: %+v", c.domains, e)
		}
	}
	// Two labels below the edge domain, or the edge domain itself, is fine;
	// so is the same name on a files service (the lookup keeps it).
	if e := f.conflictOf(all, site(1, "a.b.cdn.example.test", "cdn.example.test")); e != nil {
		t.Fatalf("not an edge host name: %+v", e)
	}
	if e := f.conflictOf(all, svcOf(proxyRequest("other", []string{"zone.example.test"}, f.nodes), 2)); e != nil {
		t.Fatalf("files service on a zone hostname: %+v", e)
	}

	// Switching a routed service to site mode: 422 site_has_zones.
	routed := files
	routed.Delivery = &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, MaxBodyBytes: apiv1.DefaultSiteMaxBody}
	e := f.conflictOf(all, routed)
	if e == nil || e.Code != apiv1.CodeFailedPrecondition || e.Field != "delivery.mode" || e.Details["reason"] != "site_has_zones" ||
		e.Details["zone_ids"] != vid(apiv1.PrefixZone, 1) || e.Code.HTTPStatus() != 422 {
		t.Fatalf("site_has_zones %+v", e)
	}

	// Two services with delivery.dns on one domain: 409 domain_dns_owner,
	// naming the other only to a caller who may read it.
	dns := &apiv1.ZoneDNS{ProviderID: vid(apiv1.PrefixDNSProvider, 1)}
	theirs := svcOf(siteRequest("theirs", []string{"shop.example.test"}, f.nodes, dns), 3)
	theirs.CustomerID = vid(apiv1.PrefixCustomer, 2)
	f.put(apiv1.ResourceService, theirs.ID, theirs)
	mine := svcOf(siteRequest("mine", []string{"www.example.test", "shop.example.test"}, f.nodes, dns), 4)
	mine.PathPrefix = "/app/" // not the same binding: only the DNS owner conflicts
	e = f.conflictOf(all, mine)
	if e == nil || e.Code != apiv1.CodeConflict || e.Field != "domains[1]" || e.Details["reason"] != "domain_dns_owner" || e.Details["service_id"] != theirs.ID {
		t.Fatalf("domain_dns_owner %+v", e)
	}
	member := auth.ScopeOf(apiv1.User{Scope: apiv1.ScopeCustomers, CustomerIDs: []string{vid(apiv1.PrefixCustomer, 1)}}).Has
	if e = f.conflictOf(member, mine); e == nil || e.Details["service_id"] != "" || strings.Contains(e.Message, theirs.ID) {
		t.Fatalf("hidden owner %+v", e)
	}
	// Without DNS on one side, both may serve the domain (other prefixes).
	mine.Delivery.DNS, mine.PathPrefix = nil, "/shop/"
	if e := f.conflictOf(all, mine); e != nil {
		t.Fatalf("no DNS: %+v", e)
	}
}

// TestSiteDNSProviderChecks: delivery.dns names an existing provider whose
// zones cover every domain.
func TestSiteDNSProviderChecks(t *testing.T) {
	f := newRolloutFixture(t, 1)
	pid := vid(apiv1.PrefixDNSProvider, 1)
	check := func(sv apiv1.Service) *apiv1.Error {
		var got error
		_ = f.st.View(f.ctx, func(r *store.ReadTx) error { got = checkSiteDNS(context.Background(), r, &sv); return nil })
		e, _ := got.(*apiv1.Error)
		return e
	}
	sv := svcOf(siteRequest("app", []string{"example.test", "www.example.test"}, f.nodes, &apiv1.ZoneDNS{ProviderID: pid}), 1)
	if e := check(sv); e == nil || e.Code != apiv1.CodeInvalidArgument || e.Field != "delivery.dns.provider_id" || !strings.Contains(e.Message, "does not exist") {
		t.Fatalf("missing provider %+v", e)
	}
	f.put(apiv1.ResourceDNSProvider, pid, apiv1.DNSProvider{Schema: apiv1.SchemaDNSProvider, ID: pid, Name: "cf", Kind: apiv1.DNSCloudflare,
		Zones: []string{"example.test"}})
	if e := check(sv); e != nil {
		t.Fatalf("apex and www covered: %+v", e)
	}
	sv.Domains = append(sv.Domains, "app.example.org")
	if e := check(sv); e == nil || e.Field != "delivery.dns.provider_id" || !strings.Contains(e.Message, "app.example.org") {
		t.Fatalf("uncovered domain %+v", e)
	}
}

// TestSiteDomainShared: a share of a site's domain on a longer prefix that
// is not delivered to every edge serving the site is named in previews.
func TestSiteDomainShared(t *testing.T) {
	f := newRolloutFixture(t, 2)
	site := svcOf(siteRequest("app", []string{"app.example.test"}, f.nodes, nil), 1)
	f.put(apiv1.ResourceService, site.ID, site)
	static := proxyRequest("static", []string{"app.example.test"}, f.nodes[:1])
	static.PathPrefix = "/static/"
	next := svcOf(static, 2)
	var probs []apiv1.ValidationProblem
	if err := f.st.View(f.ctx, func(r *store.ReadTx) (err error) {
		nodes, err := readNodes(r)
		if err != nil {
			return err
		}
		probs, err = f.pub.siteProblems(r, nil, next, nodes, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(probs) != 1 || probs[0].Details["reason"] != "site_domain_shared" || probs[0].Details["service_id"] != site.ID ||
		probs[0].Details["servers"] != "nn" || probs[0].Severity != apiv1.SeverityWarning {
		t.Fatalf("shared %+v", probs)
	}
	// Delivered everywhere the site is: nothing to warn about.
	next.Targets.NodeIDs = f.nodes
	if err := f.st.View(f.ctx, func(r *store.ReadTx) (err error) {
		nodes, _ := readNodes(r)
		probs, err = f.pub.siteProblems(r, nil, next, nodes, nil)
		return err
	}); err != nil || len(probs) != 0 {
		t.Fatalf("everywhere: %v %+v", err, probs)
	}
}

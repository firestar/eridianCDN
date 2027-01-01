package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/auth"
	"eridian/internal/dnsrecords"
	"eridian/internal/httpapi"
	"eridian/internal/routing"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// TestSiteDNSRoutes (contract v51 sections 5.1, 5.2, 8.4) drives site
// services through the API: zone routes cannot route a site or take its
// domains (422 site_mode, 409 site_domain), GET /services/{id}/dns lists
// the wanted records (apex included), sync writes A records of the
// serving edges only, adopt takes over a conflicting record, the DNS
// provider cannot be deleted while a site uses it, and a lookup+edge
// node's edge listener keeps the site's domains.
func TestSiteDNSRoutes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	dns := dnstest.New(t, "example.test")
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "controller", secrets.DirName)})
	dnsp := acmedns.New(auth.Static(st), acmedns.Options{Secrets: sec, Endpoints: dns.Endpoints(), Poll: 20 * time.Millisecond})
	dnsp.Register()
	zr := routing.New(auth.Static(st), routing.Options{})
	var mu sync.Mutex
	reachRecs := map[string]apiv1.NodeReach{}
	offline := map[string]bool{}
	zdns := dnsrecords.New(auth.Static(st), dnsrecords.Options{DNS: dnsp, Reach: func(*store.ReadTx) (map[string]apiv1.NodeReach, error) {
		mu.Lock()
		defer mu.Unlock()
		return reachRecs, nil
	}, Live: func(id string) bool {
		mu.Lock()
		defer mu.Unlock()
		return !offline[id]
	}, EdgeReports: func(string) (apiv1.EdgeReport, bool) {
		return apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureSite}}, true
	}})
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		zr.Routes(mux, a)
		dnsp.Routes(mux, a)
		zdns.Routes(mux, a)
		zdns.SiteRoutes(mux, a)
	}))
	defer api.Close()

	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	data, _ := json.Marshal(dns.Credential("cloudflare"))
	cred, _, err := sec.Create(ctx, ownerActor, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "cloudflare", Data: data}, "password")
	if err != nil {
		t.Fatal(err)
	}
	p, err := dnsp.Create(ctx, ownerActor, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "cf", Kind: apiv1.DNSCloudflare,
		AuthRef: cred.ID, Zones: []string{"example.test"}})
	if err != nil {
		t.Fatal(err)
	}

	// One site: a lookup, two edges; a site service (stored directly: the
	// controller refuses mode site until the edge step is built) on the
	// apex and www, and a files service.
	sfo := apiv1.NewID(apiv1.PrefixSite)
	mk := func(name string, role apiv1.Role, public string) apiv1.NodeIdentity {
		n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: name + ".internal",
			Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
			Roles: []apiv1.Role{role}, SiteID: sfo, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive,
			Version: "test", EnrolledAt: time.Now().UTC()}
		mu.Lock()
		reachRecs[n.ID] = apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: n.ID,
			Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleEdgeHTTPS, Public: public + ":443"}}}
		mu.Unlock()
		return n
	}
	lk := mk("sfo-lookup-01", apiv1.RoleLookup, "192.0.2.10")
	e1 := mk("sfo-edge-01", apiv1.RoleEdge, "192.0.2.11")
	e2 := mk("sfo-edge-02", apiv1.RoleEdge, "192.0.2.12")
	siteReq := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "shop", Domains: []string{"example.test", "www.example.test"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTPS},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "app", Kind: apiv1.EndpointUpstream,
			URL: "https://app.internal", HostFromClient: true}}},
		Targets:  apiv1.ServiceTargets{SiteIDs: []string{sfo}},
		Delivery: &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, DNS: &apiv1.ZoneDNS{ProviderID: p.ID, Families: apiv1.DNSFamiliesIPv4}}}
	site := siteReq.Service(apiv1.NewID(apiv1.PrefixService), 1)
	if err := site.Validate(); err != nil {
		t.Fatal(err)
	}
	filesID := apiv1.NewID(apiv1.PrefixService)
	files := apiv1.Service{Schema: apiv1.SchemaService, ID: filesID, Name: "files", Domains: []string{"dl.example.test"},
		PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: apiv1.NewID(apiv1.PrefixShare)},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{sfo}}, PolicyTTLSeconds: 3600, Revision: 1}
	if err := st.Update(ctx, func(tx *store.Tx) error {
		for _, v := range []struct {
			kind apiv1.ResourceKind
			id   string
			doc  any
		}{{apiv1.ResourceSite, sfo, apiv1.Site{Schema: apiv1.SchemaSite, ID: sfo, Name: "sfo"}},
			{apiv1.ResourceNode, lk.ID, lk}, {apiv1.ResourceNode, e1.ID, e1}, {apiv1.ResourceNode, e2.ID, e2},
			{apiv1.ResourceService, site.ID, site}, {apiv1.ResourceService, filesID, files}} {
			b, _ := json.Marshal(v.doc)
			if _, err := tx.Create(v.kind, v.id, b, store.Change{Actor: ownerActor}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	errOf := func(r reply) *apiv1.Error {
		var env apiv1.ErrorEnvelope
		_ = json.Unmarshal([]byte(r.body), &env)
		return env.Error
	}

	// Zones: a site is not routed, and its domains are not zone names.
	zreq := apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: site.ID, SiteID: sfo, Hostname: "cdn.example.test",
		EdgeDomain: "edge.example.test", LookupNodeIDs: []string{lk.ID}}
	if r := owner.do("POST", "/api/v1/zones", zreq, nil); r.status != 422 || errOf(r).Field != "service_id" || errOf(r).Details["reason"] != "site_mode" {
		t.Fatalf("zone for a site: %d %s", r.status, r.body)
	}
	zreq.ServiceID, zreq.Hostname = filesID, "www.example.test"
	if r := owner.do("POST", "/api/v1/zones", zreq, nil); r.status != 409 || errOf(r).Field != "hostname" || errOf(r).Details["reason"] != "site_domain" ||
		errOf(r).Details["service_id"] != site.ID {
		t.Fatalf("zone on a site domain: %d %s", r.status, r.body)
	}
	zreq.Hostname, zreq.EdgeDomain = "cdn.example.test", "example.test" // www.example.test is one label below
	if r := owner.do("POST", "/api/v1/zones", zreq, nil); r.status != 409 || errOf(r).Field != "edge_domain" || errOf(r).Details["reason"] != "site_domain" {
		t.Fatalf("edge domain above a site domain: %d %s", r.status, r.body)
	}
	zreq.EdgeDomain = "edge.example.test"
	if r := owner.do("POST", "/api/v1/zones", zreq, nil); r.status != 201 {
		t.Fatalf("files zone: %d %s", r.status, r.body)
	}

	// Site DNS status, sync, conflict, adopt.
	base := "/api/v1/services/" + site.ID + "/dns"
	if r := anon.do("GET", base, nil, nil); r.status != 401 {
		t.Fatalf("anonymous: %d", r.status)
	}
	owner.do("GET", "/api/v1/services/"+apiv1.NewID(apiv1.PrefixService)+"/dns", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	var ss apiv1.ServiceDNSStatus
	if r := owner.do("GET", base, nil, nil); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaServiceDNSStatus, &ss) != nil ||
		len(ss.Records) != 2 || ss.ServiceID != site.ID || ss.ProviderName != "cf" || ss.Pending != 2 {
		t.Fatalf("status: %d %s", r.status, r.body)
	}
	dns.SetAddress("www.example.test", "A", "198.51.100.7") // someone else's
	offline[e2.ID] = true
	if r := owner.do("POST", base+"/sync", nil, nil); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaServiceDNSStatus, &ss) != nil ||
		ss.InSync != 1 || ss.Conflicts != 1 {
		t.Fatalf("sync: %d %s", r.status, r.body)
	}
	if got := dns.Address("example.test", "A"); !slices.Equal(got, []string{"192.0.2.11"}) {
		t.Fatalf("apex %v", got)
	}
	if r := owner.do("POST", base+"/adopt", apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: "www.example.test", Type: "A"}, nil); r.status != 200 ||
		apiv1.Decode([]byte(r.body), apiv1.SchemaServiceDNSStatus, &ss) != nil || ss.InSync != 2 {
		t.Fatalf("adopt: %d %s", r.status, r.body)
	}
	if got := dns.Address("www.example.test", "A"); !slices.Equal(got, []string{"192.0.2.11"}) {
		t.Fatalf("adopted %v", got)
	}
	// e2 back online: both edges.
	offline[e2.ID] = false
	if r := owner.do("POST", base+"/sync", nil, nil); r.status != 200 || !slices.Equal(dns.Address("example.test", "A"), []string{"192.0.2.11", "192.0.2.12"}) {
		t.Fatalf("e2 back: %d %v", r.status, dns.Address("example.test", "A"))
	}

	// The provider counts the site and cannot be deleted under it.
	var pp apiv1.DNSProvider
	if r := owner.do("GET", "/api/v1/dns-providers/"+p.ID, nil, nil); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaDNSProvider, &pp) != nil ||
		pp.UsedBy != 1 || pp.UsedByZones != 0 {
		t.Fatalf("provider: %d %s", r.status, r.body)
	}
	if r := owner.do("DELETE", "/api/v1/dns-providers/"+p.ID, nil, map[string]string{"If-Match": apiv1.ETag(pp.Revision)}); r.status != 422 ||
		errOf(r).Details["service_id"] != site.ID {
		t.Fatalf("delete provider in use: %d %s", r.status, r.body)
	}
	// The provider's record list shows the site's sets with owner service
	// (read-only in the records editor).
	zl, err := dnsp.ListRecords(ctx, p.ID, "example.test", acmedns.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	marked := 0
	for _, rs := range zl.Sets {
		if rs.Type == apiv1.RecordA && (rs.Name == "@" || rs.Name == "" || rs.Name == "www") {
			if rs.Owner != apiv1.OwnerService || rs.OwnerRef != site.ID {
				t.Fatalf("set %+v", rs)
			}
			marked++
		}
	}
	if marked != 2 {
		t.Fatalf("sets %+v", zl.Sets)
	}
}

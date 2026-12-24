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

// TestZoneDNSRoutes (v41) drives managed zone DNS through the API: zone
// writes check the DNS provider, GET /zones/{id}/dns lists the wanted
// records, sync writes them, adopt takes over a conflicting record, the
// provider counts and protects its zones, and deleting the zone removes
// Eridian's records.
func TestZoneDNSRoutes(t *testing.T) {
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
	zdns := dnsrecords.New(auth.Static(st), dnsrecords.Options{DNS: dnsp, Reach: func(*store.ReadTx) (map[string]apiv1.NodeReach, error) {
		mu.Lock()
		defer mu.Unlock()
		return reachRecs, nil
	}})
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		zr.Routes(mux, a)
		dnsp.Routes(mux, a)
		zdns.Routes(mux, a)
	}))
	defer api.Close()
	rctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = zdns.Run(rctx); close(done) }()
	defer func() { stop(); <-done }()

	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	// Cluster: one site with a lookup and an edge, one published service.
	sfo, svcID := apiv1.NewID(apiv1.PrefixSite), apiv1.NewID(apiv1.PrefixService)
	mk := func(name string, role apiv1.Role, public string) apiv1.NodeIdentity {
		n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: name + ".internal",
			Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
			Roles: []apiv1.Role{role}, SiteID: sfo, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryHeld,
			Version: "test", EnrolledAt: time.Now().UTC()}
		mu.Lock()
		reachRecs[n.ID] = apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: n.ID,
			Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleEdgeHTTP, Public: public + ":80"}}}
		mu.Unlock()
		return n
	}
	lk := mk("sfo-lookup-01", apiv1.RoleLookup, "192.0.2.10")
	edge := mk("sfo-edge-01", apiv1.RoleEdge, "192.0.2.11")
	if err := st.Update(ctx, func(tx *store.Tx) error {
		for _, v := range []struct {
			kind apiv1.ResourceKind
			id   string
			doc  any
		}{{apiv1.ResourceSite, sfo, apiv1.Site{Schema: apiv1.SchemaSite, ID: sfo, Name: "sfo"}},
			{apiv1.ResourceNode, lk.ID, lk}, {apiv1.ResourceNode, edge.ID, edge},
			{apiv1.ResourceService, svcID, apiv1.Service{Schema: apiv1.SchemaService, ID: svcID, Name: "site", Domains: []string{"sfo.cdn.example.test"},
				PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: apiv1.NewID(apiv1.PrefixShare)},
				Targets: apiv1.ServiceTargets{SiteIDs: []string{sfo}}, PolicyTTLSeconds: 3600, Revision: 1}}} {
			b, _ := json.Marshal(v.doc)
			if _, err := tx.Create(v.kind, v.id, b, store.Change{Actor: ownerActor}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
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

	// Zone writes check the provider.
	zreq := apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: svcID, SiteID: sfo, Hostname: "sfo.cdn.example.test",
		EdgeDomain: "cdn.example.test", LookupNodeIDs: []string{lk.ID}, DNS: &apiv1.ZoneDNS{ProviderID: apiv1.NewID(apiv1.PrefixDNSProvider)}}
	fieldOf := func(r reply) string {
		var env apiv1.ErrorEnvelope
		_ = json.Unmarshal([]byte(r.body), &env)
		if env.Error == nil {
			return ""
		}
		return env.Error.Field
	}
	if r := owner.do("POST", "/api/v1/zones", zreq, nil); r.status != 400 || fieldOf(r) != "dns.provider_id" {
		t.Fatalf("missing provider: %d %s", r.status, r.body)
	}
	zreq.DNS.ProviderID = p.ID
	zreq.EdgeDomain = "cdn.example.org"
	if r := owner.do("POST", "/api/v1/zones", zreq, nil); r.status != 400 || fieldOf(r) != "dns.provider_id" || !strings.Contains(r.body, "cdn.example.org") {
		t.Fatalf("uncovered edge domain: %d %s", r.status, r.body)
	}
	zreq.EdgeDomain = "cdn.example.test"
	dns.SetAddress("sfo-edge-01.cdn.example.test", "A", "198.51.100.7") // someone else's record
	var z apiv1.ZoneRoute
	if r = owner.do("POST", "/api/v1/zones", zreq, nil); r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaZoneRoute, &z) != nil ||
		z.DNS == nil || z.DNS.ProviderID != p.ID {
		t.Fatalf("zone: %d %s", r.status, r.body)
	}

	// Status before and after a sync.
	if r := anon.do("GET", "/api/v1/zones/"+z.ID+"/dns", nil, nil); r.status != 401 {
		t.Fatalf("anonymous status: %d", r.status)
	}
	var zs apiv1.ZoneDNSStatus
	if r = owner.do("GET", "/api/v1/zones/"+z.ID+"/dns", nil, nil); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaZoneDNSStatus, &zs) != nil ||
		len(zs.Records) != 2 || zs.ProviderName != "cf" {
		t.Fatalf("status: %d %s", r.status, r.body)
	}
	if r = owner.do("POST", "/api/v1/zones/"+z.ID+"/dns/sync", nil, nil); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaZoneDNSStatus, &zs) != nil {
		t.Fatalf("sync: %d %s", r.status, r.body)
	}
	if zs.InSync != 1 || zs.Conflicts != 1 || !slices.Equal(dns.Address("sfo.cdn.example.test", "A"), []string{"192.0.2.10"}) {
		t.Fatalf("after sync %+v", zs)
	}
	owner.do("POST", "/api/v1/zones/"+z.ID+"/dns/adopt", apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: "sfo-edge-01.cdn.example.test", Type: "TXT"},
		nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	// Card D8 F3 residual: a provider of another kind than eridian keeps
	// adopt on cluster.edit alone (an API credential without dns.edit).
	cr := owner.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest, Name: "cluster agent",
		Permissions: []string{"cluster.read", "cluster.edit"}, Password: "correct horse battery"}, nil)
	var cs apiv1.APICredentialSecret
	if err := apiv1.Decode([]byte(cr.body), apiv1.SchemaAPICredentialSecret, &cs); err != nil {
		t.Fatalf("credential: %d %s", cr.status, cr.body)
	}
	if r = anon.do("POST", "/api/v1/zones/"+z.ID+"/dns/adopt", apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: "sfo-edge-01.cdn.example.test", Type: "A"},
		map[string]string{"Authorization": "Bearer " + cs.Token}); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaZoneDNSStatus, &zs) != nil || zs.InSync != 2 || zs.Conflicts != 0 {
		t.Fatalf("adopt: %d %s", r.status, r.body)
	}
	if got := dns.Address("sfo-edge-01.cdn.example.test", "A"); !slices.Equal(got, []string{"192.0.2.11"}) {
		t.Fatalf("adopted record %v", got)
	}

	// The provider counts the zone and cannot be deleted while it is used.
	var pp apiv1.DNSProvider
	if r = owner.do("GET", "/api/v1/dns-providers/"+p.ID, nil, nil); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaDNSProvider, &pp) != nil ||
		pp.UsedBy != 1 || pp.UsedByZones != 1 {
		t.Fatalf("provider: %d %s", r.status, r.body)
	}
	owner.do("DELETE", "/api/v1/dns-providers/"+p.ID, nil, map[string]string{"If-Match": apiv1.ETag(pp.Revision)}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)

	// Deleting the zone removes Eridian's records (Kick stands in for the
	// control stream's rebuild hook).
	if r = owner.do("DELETE", "/api/v1/zones/"+z.ID, nil, map[string]string{"If-Match": apiv1.ETag(z.Revision)}); r.status != 204 {
		t.Fatalf("delete zone: %d %s", r.status, r.body)
	}
	owner.do("GET", "/api/v1/zones/"+z.ID+"/dns", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	deadline := time.Now().Add(10 * time.Second)
	for len(dns.AddressNames()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("records left %v", dns.AddressNames())
		}
		zdns.Kick()
		time.Sleep(20 * time.Millisecond)
	}
	if r := owner.do("DELETE", "/api/v1/dns-providers/"+p.ID, nil, map[string]string{"If-Match": apiv1.ETag(pp.Revision)}); r.status != 204 {
		t.Fatalf("delete provider: %d %s", r.status, r.body)
	}
}

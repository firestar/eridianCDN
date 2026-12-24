package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/hostedtest"
	"eridian/internal/auth"
	"eridian/internal/dnshost"
	"eridian/internal/dnsrecords"
	"eridian/internal/httpapi"
	"eridian/internal/routing"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// TestEridianProviderNeedsDNSEdit (card D8 security review): a DNS
// provider of kind eridian writes zone records and DNS-01 challenges into
// hosted domains, so creating or changing one needs dns.edit besides the
// provider routes' cluster.edit; an API credential with cluster.edit only
// cannot reach hosted DNS that way.
func TestEridianProviderNeedsDNSEdit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "controller", secrets.DirName)})
	dnsp := acmedns.New(auth.Static(st), acmedns.Options{Secrets: sec})
	dnsp.Register()
	dnsh := dnshost.New(auth.Static(st), dnshost.Options{})
	dnsp.UseHosted(dnsh)
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		dnsp.Routes(mux, a)
		dnsh.Routes(mux, a)
	}))
	defer api.Close()
	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const pw = "correct horse battery"
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: pw}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	if r := owner.do("POST", "/api/v1/dns/domains", apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: "example.com",
		Backend: apiv1.DNSBackendEridian}, nil); r.status != 201 {
		t.Fatalf("hosted domain: %d %s", r.status, r.body)
	}
	bearer := func(perms ...string) map[string]string {
		t.Helper()
		cr := owner.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest, Name: "agent " + perms[len(perms)-1],
			Permissions: perms, Password: pw}, nil)
		var s apiv1.APICredentialSecret
		if err := apiv1.Decode([]byte(cr.body), apiv1.SchemaAPICredentialSecret, &s); err != nil {
			t.Fatalf("credential: %d %s", cr.status, cr.body)
		}
		return map[string]string{"Authorization": "Bearer " + s.Token}
	}
	req := apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "eridian-nameservers", Kind: apiv1.DNSEridian, Zones: []string{"example.com"}}
	clusterOnly := bearer("cluster.read", "cluster.edit")
	anon.do("POST", "/api/v1/dns-providers", req, clusterOnly).expectErr(t, 403, apiv1.CodePermissionDenied)
	both := bearer("cluster.read", "cluster.edit", "dns.read", "dns.edit")
	created := anon.do("POST", "/api/v1/dns-providers", req, both)
	var p apiv1.DNSProvider
	if created.status != 201 || apiv1.Decode([]byte(created.body), apiv1.SchemaDNSProvider, &p) != nil {
		t.Fatalf("with dns.edit: %d %s", created.status, created.body)
	}
	hdr := map[string]string{"Authorization": clusterOnly["Authorization"], "If-Match": apiv1.ETag(p.Revision)}
	anon.do("PUT", "/api/v1/dns-providers/"+p.ID, req, hdr).expectErr(t, 403, apiv1.CodePermissionDenied)
	// Other kinds keep needing cluster.edit only (unchanged).
	other := apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "rfc", Kind: apiv1.DNSRFC2136, Zones: []string{"example.net"}}
	if r := anon.do("POST", "/api/v1/dns-providers", other, clusterOnly); r.status == 403 {
		t.Errorf("non-eridian provider refused for cluster.edit: %s", r.body)
	}
}

// TestZoneAdoptHostedNeedsDNSEdit (card D8 F3 residual): once a dns.edit
// user made a DNS provider of kind eridian, a cluster.edit-only principal
// can point a zone at it (records go only where no user set is) but cannot
// take over a user set in the hosted domain: POST /zones/{id}/dns/adopt and
// zone writes with dns.adopt (or that move an adopting zone's names) need
// dns.edit as well. Non-eridian providers: TestZoneDNSRoutes (cluster.edit
// only adopts there).
func TestZoneAdoptHostedNeedsDNSEdit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	env := hostedtest.New(t, st, "example.com", 1)
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "controller", secrets.DirName)})
	dnsp := acmedns.New(auth.Static(st), acmedns.Options{Secrets: sec, Dial: env.Dial})
	dnsp.Register()
	dnsp.UseHosted(env.Hosted)
	zr := routing.New(auth.Static(st), routing.Options{})
	reachRecs := map[string]apiv1.NodeReach{}
	zdns := dnsrecords.New(auth.Static(st), dnsrecords.Options{DNS: dnsp, Reach: func(*store.ReadTx) (map[string]apiv1.NodeReach, error) {
		return reachRecs, nil
	}})
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		zr.Routes(mux, a)
		dnsp.Routes(mux, a)
		zdns.Routes(mux, a)
	}))
	defer api.Close()
	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const pw = "correct horse battery"
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: pw}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}
	bearer := func(perms ...string) map[string]string {
		t.Helper()
		cr := owner.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
			Name: "agent " + perms[len(perms)-1], Permissions: perms, Password: pw}, nil)
		var s apiv1.APICredentialSecret
		if err := apiv1.Decode([]byte(cr.body), apiv1.SchemaAPICredentialSecret, &s); err != nil {
			t.Fatalf("credential: %d %s", cr.status, cr.body)
		}
		return map[string]string{"Authorization": "Bearer " + s.Token}
	}
	clusterOnly := bearer("cluster.read", "cluster.edit")
	both := bearer("cluster.read", "cluster.edit", "dns.read", "dns.edit")
	with := func(h map[string]string, rev uint64) map[string]string {
		return map[string]string{"Authorization": h["Authorization"], "If-Match": apiv1.ETag(rev)}
	}

	// Cluster: one site with two lookups and an edge, one service; a user
	// set (made under dns.edit) at the edge's name in the hosted domain.
	sfo, svcID := apiv1.NewID(apiv1.PrefixSite), apiv1.NewID(apiv1.PrefixService)
	mk := func(name string, role apiv1.Role, public string) apiv1.NodeIdentity {
		n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: name + ".internal",
			Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
			Roles: []apiv1.Role{role}, SiteID: sfo, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryHeld,
			Version: "test", EnrolledAt: time.Now().UTC()}
		reachRecs[n.ID] = apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: n.ID,
			Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleEdgeHTTP, Public: public + ":80"}}}
		return n
	}
	lk, lk2 := mk("sfo-lookup-01", apiv1.RoleLookup, "203.0.113.10"), mk("sfo-lookup-02", apiv1.RoleLookup, "203.0.113.20")
	edge := mk("sfo-edge-01", apiv1.RoleEdge, "203.0.113.11")
	if err := st.Update(ctx, func(tx *store.Tx) error {
		for _, v := range []struct {
			kind apiv1.ResourceKind
			id   string
			doc  any
		}{{apiv1.ResourceSite, sfo, apiv1.Site{Schema: apiv1.SchemaSite, ID: sfo, Name: "sfo"}},
			{apiv1.ResourceNode, lk.ID, lk}, {apiv1.ResourceNode, lk2.ID, lk2}, {apiv1.ResourceNode, edge.ID, edge},
			{apiv1.ResourceService, svcID, apiv1.Service{Schema: apiv1.SchemaService, ID: svcID, Name: "site", Domains: []string{"sfo.cdn.example.com"},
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
	if err := env.UserSet("sfo-edge-01.cdn", apiv1.RecordA, "198.51.100.7"); err != nil {
		t.Fatal(err)
	}
	userSet := func(what string) {
		t.Helper()
		if rs := env.Set("sfo-edge-01.cdn", apiv1.RecordA); rs == nil || rs.Owner != apiv1.OwnerUser || !slices.Equal(rs.Values, []string{"198.51.100.7"}) {
			t.Fatalf("%s: user set changed: %+v", what, rs)
		}
	}
	var p apiv1.DNSProvider
	if r := anon.do("POST", "/api/v1/dns-providers", apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "eridian-nameservers",
		Kind: apiv1.DNSEridian, Zones: []string{"example.com"}}, both); r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaDNSProvider, &p) != nil {
		t.Fatalf("eridian provider: %d %s", r.status, r.body)
	}

	// cluster.edit only: a zone on the eridian provider without adopt is
	// fine; with adopt it is refused.
	zreq := apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: svcID, SiteID: sfo, Hostname: "sfo.cdn.example.com",
		EdgeDomain: "cdn.example.com", LookupNodeIDs: []string{lk.ID}, DNS: &apiv1.ZoneDNS{ProviderID: p.ID, Adopt: true}}
	anon.do("POST", "/api/v1/zones", zreq, clusterOnly).expectErr(t, 403, apiv1.CodePermissionDenied)
	zreq.DNS.Adopt = false
	var z apiv1.ZoneRoute
	if r := anon.do("POST", "/api/v1/zones", zreq, clusterOnly); r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaZoneRoute, &z) != nil {
		t.Fatalf("zone without adopt: %d %s", r.status, r.body)
	}
	var zs apiv1.ZoneDNSStatus
	if r := anon.do("POST", "/api/v1/zones/"+z.ID+"/dns/sync", nil, clusterOnly); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaZoneDNSStatus, &zs) != nil ||
		zs.Conflicts != 1 {
		t.Fatalf("sync: %d %s", r.status, r.body)
	}
	userSet("sync")

	// Adopting the user set: 403 for cluster.edit only, applied with dns.edit.
	adopt := apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: "sfo-edge-01.cdn.example.com", Type: "A"}
	anon.do("POST", "/api/v1/zones/"+z.ID+"/dns/adopt", adopt, clusterOnly).expectErr(t, 403, apiv1.CodePermissionDenied)
	userSet("cluster.edit adopt")
	zreq.DNS.Adopt = true
	anon.do("PUT", "/api/v1/zones/"+z.ID, zreq, with(clusterOnly, z.Revision)).expectErr(t, 403, apiv1.CodePermissionDenied)
	userSet("cluster.edit dns.adopt")
	if r := anon.do("POST", "/api/v1/zones/"+z.ID+"/dns/adopt", adopt, both); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaZoneDNSStatus, &zs) != nil ||
		zs.Conflicts != 0 {
		t.Fatalf("adopt with dns.edit: %d %s", r.status, r.body)
	}
	if rs := env.Set("sfo-edge-01.cdn", apiv1.RecordA); rs == nil || rs.Owner != apiv1.OwnerZone || !slices.Equal(rs.Values, []string{"203.0.113.11"}) {
		t.Fatalf("adopted set %+v", rs)
	}

	// dns.edit turns dns.adopt on; cluster.edit only may then change what
	// does not move the zone's names (lookups), but not its edge domain.
	if r := anon.do("PUT", "/api/v1/zones/"+z.ID, zreq, with(both, z.Revision)); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaZoneRoute, &z) != nil {
		t.Fatalf("dns.adopt with dns.edit: %d %s", r.status, r.body)
	}
	zreq.LookupNodeIDs = []string{lk.ID, lk2.ID}
	if r := anon.do("PUT", "/api/v1/zones/"+z.ID, zreq, with(clusterOnly, z.Revision)); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaZoneRoute, &z) != nil {
		t.Fatalf("lookup change on an adopting zone: %d %s", r.status, r.body)
	}
	zreq.EdgeDomain = "edge.example.com" // moves every edge name
	anon.do("PUT", "/api/v1/zones/"+z.ID, zreq, with(clusterOnly, z.Revision)).expectErr(t, 403, apiv1.CodePermissionDenied)
	// Turning adopt off needs cluster.edit only.
	zreq.EdgeDomain, zreq.DNS.Adopt = "cdn.example.com", false
	if r := anon.do("PUT", "/api/v1/zones/"+z.ID, zreq, with(clusterOnly, z.Revision)); r.status != 200 {
		t.Fatalf("adopt off: %d %s", r.status, r.body)
	}
}

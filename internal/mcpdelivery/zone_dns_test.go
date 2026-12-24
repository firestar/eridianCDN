package mcpdelivery_test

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
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/acmedns/hostedtest"
	"eridian/internal/auth"
	"eridian/internal/dnsrecords"
	"eridian/internal/httpapi"
	"eridian/internal/mcpdelivery"
	"eridian/internal/mcpserver"
	"eridian/internal/roles/controller"
	"eridian/internal/routing"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// TestZoneDNSTools (v41): eridian_zone_save sets, keeps and clears a
// zone's managed DNS; eridian_zone_dns shows the records;
// eridian_zone_dns_change syncs at once and adopts a conflicting record
// only after confirmation.
func TestZoneDNSTools(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, store.FileName), store.Options{})
	must(t, err)
	t.Cleanup(func() { st.Close() })
	a := auth.New(auth.Static(st), auth.Options{Hasher: auth.Hasher{Iterations: 1000}})
	dns := dnstest.New(t, "example.test")
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "secrets")})
	dnsp := acmedns.New(auth.Static(st), acmedns.Options{Secrets: sec, Endpoints: dns.Endpoints()})
	dnsp.Register()
	zr := routing.New(auth.Static(st), routing.Options{})
	f := &fixture{t: t, clk: newClock(), site: apiv1.NewID(apiv1.PrefixSite), lk: apiv1.NewID(apiv1.PrefixNode), edge: apiv1.NewID(apiv1.PrefixNode), st: st}
	reach := map[string]apiv1.NodeReach{
		f.lk:   {Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: f.lk, Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleLookupHTTP, Public: "192.0.2.10:80"}}},
		f.edge: {Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: f.edge, Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleEdgeHTTP, Public: "192.0.2.11:80"}}},
	}
	zdns := dnsrecords.New(auth.Static(st), dnsrecords.Options{DNS: dnsp,
		Reach: func(*store.ReadTx) (map[string]apiv1.NodeReach, error) { return reach, nil }})
	health := httpapi.NewHealth(apiv1.RoleController)
	health.Set(apiv1.HealthOK)
	f.srv = httptest.NewServer(controller.Handler(health, a, func(mux *http.ServeMux) {
		zr.Routes(mux, a)
		dnsp.Routes(mux, a)
		zdns.Routes(mux, a)
	}))
	t.Cleanup(f.srv.Close)
	svc := apiv1.NewID(apiv1.PrefixService)
	system := apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}
	node := func(id, name string, role apiv1.Role) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: id, Name: name, Hostname: name, Fingerprint: "sha256:" + strings.Repeat("ab", 32),
			Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{role}, SiteID: f.site, Membership: apiv1.MembershipApproved,
			Delivery: apiv1.DeliveryHeld, Version: "test", EnrolledAt: time.Now().UTC()}
	}
	must(t, st.Update(ctx, func(tx *store.Tx) error {
		for _, p := range []struct {
			k  apiv1.ResourceKind
			id string
			v  any
		}{
			{apiv1.ResourceSite, f.site, apiv1.Site{Schema: apiv1.SchemaSite, ID: f.site, Name: "sfo"}},
			{apiv1.ResourceNode, f.lk, node(f.lk, "sfo-lookup-01", apiv1.RoleLookup)},
			{apiv1.ResourceNode, f.edge, node(f.edge, "sfo-edge-01", apiv1.RoleEdge)},
			{apiv1.ResourceService, svc, apiv1.Service{Schema: apiv1.SchemaService, ID: svc, Name: "web", Domains: []string{"sfo.cdn.example.test"},
				PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: apiv1.NewID(apiv1.PrefixShare)},
				Targets: apiv1.ServiceTargets{SiteIDs: []string{f.site}}, PolicyTTLSeconds: 3600, Revision: 1}},
		} {
			b, _ := json.Marshal(p.v)
			if _, err := tx.Create(p.k, p.id, b, store.Change{Actor: system}); err != nil {
				return err
			}
		}
		return nil
	}))
	anon := &client{t: t, base: f.srv.URL}
	tok, err := a.EnsureBootstrapToken(ctx)
	must(t, err)
	code, body, hdr := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: tok,
		Email: "owner@example.com", DisplayName: "Owner", Password: ownerPassword}, nil)
	if code != 201 {
		t.Fatalf("owner setup: %d %s", code, body)
	}
	f.owner = session(t, f.srv.URL, body, hdr)
	f.reg = mcpserver.NewRegistry(mcpdelivery.Module(mcpdelivery.Options{Now: f.clk.Now, ConfirmTTL: 5 * time.Minute}))
	data, _ := json.Marshal(dns.Credential("cloudflare"))
	user := apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	cred, _, err := sec.Create(ctx, user, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "cf", Data: data}, "password")
	must(t, err)
	p, err := dnsp.Create(ctx, user, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "cf", Kind: apiv1.DNSCloudflare,
		AuthRef: cred.ID, Zones: []string{"example.test"}})
	must(t, err)
	dns.SetAddress("sfo-edge-01.cdn.example.test", "A", "198.51.100.7")

	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	reader := f.connect(f.issue(f.owner, ownerPassword))
	if names := reader.tools(); lacks(names, "eridian_zone_dns") || has(names, "eridian_zone_dns_change") {
		t.Fatalf("reader tools %v", names)
	}

	// Create with managed DNS (applies at once).
	var created change
	ed.call("eridian_zone_save", map[string]any{"service_id": svc, "site_id": f.site, "hostname": "sfo.cdn.example.test",
		"edge_domain": "cdn.example.test", "lookup_node_ids": ids(f.lk), "dns": map[string]any{"provider_id": p.ID, "ttl": 60}}, &created)
	var z apiv1.ZoneRoute
	must(t, json.Unmarshal(created.Result, &z))
	if !created.Applied || z.DNS == nil || z.DNS.ProviderID != p.ID || z.DNS.TTL != 60 || !strings.Contains(strings.Join(created.Impact.Summary, " "), "Eridian writes") {
		t.Fatalf("create %+v", created)
	}
	var zs apiv1.ZoneDNSStatus
	reader.call("eridian_zone_dns", map[string]any{"zone_id": z.ID}, &zs)
	if len(zs.Records) != 2 || zs.Pending != 2 {
		t.Fatalf("status %+v", zs)
	}

	// Sync applies at once; the edge record is a conflict.
	var synced change
	ed.call("eridian_zone_dns_change", map[string]any{"zone_id": z.ID, "action": "sync"}, &synced)
	must(t, json.Unmarshal(synced.Result, &zs))
	if !synced.Applied || zs.InSync != 1 || zs.Conflicts != 1 {
		t.Fatalf("sync %+v", zs)
	}
	reason(t, ed.fail("eridian_zone_dns_change", map[string]any{"zone_id": z.ID, "action": "adopt", "name": "www.cdn.example.test", "type": "A"}),
		apiv1.CodeNotFound, "")
	reason(t, ed.fail("eridian_zone_dns_change", map[string]any{"zone_id": z.ID, "action": "sync", "name": "x.example.test"}), apiv1.CodeInvalidArgument, "")

	// Adopt needs confirmation and names both value sets.
	args := map[string]any{"zone_id": z.ID, "action": "adopt", "name": "SFO-Edge-01.cdn.example.test", "type": "A"}
	pv := ed.preview("eridian_zone_dns_change", args)
	if s := strings.Join(pv.Impact.Summary, " "); !strings.Contains(s, "198.51.100.7") || !strings.Contains(s, "192.0.2.11") || !pv.Impact.Disruptive {
		t.Fatalf("adopt impact %+v", pv.Impact)
	}
	if got := dns.Address("sfo-edge-01.cdn.example.test", "A"); !slices.Equal(got, []string{"198.51.100.7"}) {
		t.Fatalf("adopt preview changed the record: %v", got)
	}
	ed.confirm("eridian_zone_dns_change", args, pv, &zs)
	if zs.InSync != 2 || zs.Conflicts != 0 || !slices.Equal(dns.Address("sfo-edge-01.cdn.example.test", "A"), []string{"192.0.2.11"}) {
		t.Fatalf("adopted %+v", zs)
	}

	// Editing another field keeps dns; clear_dns warns and removes it.
	ua := map[string]any{"zone_id": z.ID, "strategy": "consistent_hash"}
	ed.confirm("eridian_zone_save", ua, ed.preview("eridian_zone_save", ua), &z)
	if z.DNS == nil || z.DNS.ProviderID != p.ID || z.DNS.TTL != 60 {
		t.Fatalf("dns lost on edit: %+v", z)
	}
	reason(t, ed.fail("eridian_zone_save", map[string]any{"zone_id": z.ID, "clear_dns": true, "dns": map[string]any{"ttl": 300}}), apiv1.CodeInvalidArgument, "")
	ca := map[string]any{"zone_id": z.ID, "clear_dns": true}
	pv = ed.preview("eridian_zone_save", ca)
	if !strings.Contains(strings.Join(pv.Impact.Warnings, " "), "deletes the address records") {
		t.Fatalf("clear_dns impact %+v", pv.Impact)
	}
	z = apiv1.ZoneRoute{}
	ed.confirm("eridian_zone_save", ca, pv, &z)
	if z.ID == "" || z.DNS != nil {
		t.Fatalf("dns kept %+v", z.DNS)
	}
	if _, err := zdns.Sync(ctx, z.ID); err != nil {
		t.Fatal(err)
	}
	if got := dns.AddressNames(); len(got) != 0 {
		t.Fatalf("records left after clear_dns: %v", got)
	}
	// Creating with adopt (replaces foreign records) needs confirmation.
	pv = ed.preview("eridian_zone_save", map[string]any{"service_id": svc, "site_id": f.site, "hostname": "lax.cdn.example.test",
		"edge_domain": "cdn.example.test", "lookup_node_ids": ids(f.lk), "dns": map[string]any{"provider_id": p.ID, "adopt": true}})
	if !pv.Impact.Disruptive || len(pv.Impact.Warnings) == 0 {
		t.Fatalf("create with adopt %+v", pv.Impact)
	}

	// Global zone (contract v44): scope global, no site, managed DNS
	// publishes the lookups for the hostname and every edge of its sites.
	if z.Scope != apiv1.ZoneScopeSite {
		t.Fatalf("site zone scope %q", z.Scope)
	}
	reason(t, ed.fail("eridian_zone_save", map[string]any{"service_id": svc, "scope": "global", "site_id": f.site, "hostname": "www.example.test",
		"edge_domain": "cdn.example.test", "lookup_node_ids": ids(f.lk)}), apiv1.CodeInvalidArgument, "")
	var gz change
	ed.call("eridian_zone_save", map[string]any{"service_id": svc, "scope": "global", "hostname": "www.example.test",
		"edge_domain": "cdn.example.test", "lookup_node_ids": ids(f.lk), "site_ids": ids(f.site), "dns": map[string]any{"provider_id": p.ID}}, &gz)
	var g apiv1.ZoneRoute
	must(t, json.Unmarshal(gz.Result, &g))
	if !gz.Applied || !g.Global() || g.SiteID != "" || !slices.Equal(g.SiteIDs, ids(f.site)) ||
		!strings.Contains(strings.Join(gz.Impact.Summary, " "), "nearest") {
		t.Fatalf("global create %+v", gz)
	}
	reader.call("eridian_zone_dns", map[string]any{"zone_id": g.ID}, &zs)
	names := map[string]bool{}
	for _, r := range zs.Records {
		names[r.Name+" "+string(r.Role)] = true
	}
	if !names["www.example.test "+string(apiv1.ZoneDNSRoleZone)] || !names["sfo-edge-01.cdn.example.test "+string(apiv1.ZoneDNSRoleEdge)] {
		t.Fatalf("global zone records %v", names)
	}
	// A second global zone for the service is refused.
	reason(t, ed.fail("eridian_zone_save", map[string]any{"service_id": svc, "scope": "global", "hostname": "www2.example.test",
		"edge_domain": "cdn.example.test", "lookup_node_ids": ids(f.lk)}), apiv1.CodeAlreadyExists, "")
	// Route tests accept a stand-in client for global zones (this
	// controller has no trace signer: the request reaches it and is
	// refused there, not by the schema).
	reason(t, reader.fail("eridian_zone_test", map[string]any{"zone_id": g.ID, "path": "/a.jpg", "client_latitude": 50.11,
		"client_longitude": 8.68}), apiv1.CodeUnavailable, "")
	reason(t, reader.fail("eridian_zone_test", map[string]any{"zone_id": g.ID, "path": "/a.jpg", "client_latitude": 50.11}), apiv1.CodeInvalidArgument, "")

	// Card D4 gaps: the global zone moves from Cloudflare to a hosted
	// domain (provider kind eridian, no credential). The Cloudflare records
	// stay until remove_previous, which the controller refuses while a
	// replacement record is not in sync (here: a user set with other
	// values in the hosted domain), then removes them.
	env := hostedtest.New(t, st, "example.test", 1)
	dnsp.UseHosted(env.Hosted)
	must(t, env.UserSet("www", apiv1.RecordA, "198.51.100.99"))
	if _, err := zdns.Sync(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	if got := dns.Address("www.example.test", "A"); !slices.Equal(got, []string{"192.0.2.10"}) {
		t.Fatalf("cloudflare record before the move: %v", got)
	}
	hp, err := dnsp.Create(ctx, user, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "hosted", Kind: apiv1.DNSEridian,
		Zones: []string{"example.test"}})
	must(t, err)
	mv := map[string]any{"zone_id": g.ID, "dns": map[string]any{"provider_id": hp.ID}}
	var moved change
	ed.call("eridian_zone_save", mv, &moved)
	if !moved.Applied {
		ed.confirm("eridian_zone_save", mv, moved, nil)
	}
	if _, err := zdns.Sync(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	reader.call("eridian_zone_dns", map[string]any{"zone_id": g.ID}, &zs)
	kept := 0
	for _, r := range zs.Records {
		if r.Role == apiv1.ZoneDNSRoleStale && strings.Contains(r.Reason, "previous DNS provider cf") {
			kept++
		}
	}
	if kept != 2 || zs.ProviderKind != apiv1.DNSEridian {
		t.Fatalf("kept records after the move: %+v", zs)
	}
	rp := map[string]any{"zone_id": g.ID, "action": "remove_previous"}
	pv = ed.preview("eridian_zone_dns_change", rp)
	if s, w := strings.Join(pv.Impact.Summary, " "), strings.Join(pv.Impact.Warnings, " "); !pv.Impact.Disruptive ||
		!strings.Contains(s, "www.example.test A") || !strings.Contains(s, "sfo-edge-01.cdn.example.test A") || !strings.Contains(w, "www.example.test A (conflict)") {
		t.Fatalf("remove_previous impact %+v", pv.Impact)
	}
	reason(t, ed.fail("eridian_zone_dns_change", map[string]any{"zone_id": g.ID, "action": "remove_previous", "name": "www.example.test"}), apiv1.CodeInvalidArgument, "")
	// Confirmed while not in sync: refused with the records, nothing removed.
	refused := ed.fail("eridian_zone_dns_change", with(rp, "confirm", pv.Confirmation.Code))
	reason(t, refused, apiv1.CodeFailedPrecondition, "not_in_sync")
	if !strings.Contains(refused.Details["records"], "www.example.test A (conflict)") {
		t.Fatalf("refusal details %+v", refused)
	}
	if got := dns.Address("www.example.test", "A"); !slices.Equal(got, []string{"192.0.2.10"}) {
		t.Fatalf("refused removal touched cloudflare: %v", got)
	}
	// Take over the hosted set; the same approval then goes through. Card
	// D8 F3 residual: adopting into a hosted domain needs dns.edit, a
	// grant with cluster.edit alone is refused (permission_denied) and the
	// user set stays.
	ad := map[string]any{"zone_id": g.ID, "action": "adopt", "name": "www.example.test", "type": "A"}
	reason(t, ed.fail("eridian_zone_dns_change", with(ad, "confirm", ed.preview("eridian_zone_dns_change", ad).Confirmation.Code)),
		apiv1.CodePermissionDenied, "")
	if rs := env.Set("www", apiv1.RecordA); rs == nil || rs.Owner != apiv1.OwnerUser {
		t.Fatalf("hosted user set taken over without dns.edit: %+v", rs)
	}
	dnsEd := f.connect(f.issue(f.owner, ownerPassword, "cluster.read", "cluster.edit", "dns.read", "dns.edit"))
	dnsEd.confirm("eridian_zone_dns_change", ad, dnsEd.preview("eridian_zone_dns_change", ad), &zs)
	ed.confirm("eridian_zone_dns_change", rp, pv, &zs)
	for _, r := range zs.Records {
		if r.Role == apiv1.ZoneDNSRoleStale {
			t.Fatalf("kept record still listed: %+v", r)
		}
	}
	for _, n := range []string{"www.example.test", "sfo-edge-01.cdn.example.test"} {
		if got := dns.Address(n, "A"); len(got) != 0 {
			t.Fatalf("%s kept at cloudflare after remove_previous: %v", n, got)
		}
	}
	if rs := env.Set("www", apiv1.RecordA); rs == nil || rs.Owner != apiv1.OwnerZone || !slices.Equal(rs.Values, []string{"192.0.2.10"}) {
		t.Fatalf("hosted record %+v", rs)
	}
	// Nothing left to remove.
	reason(t, ed.fail("eridian_zone_dns_change", rp), apiv1.CodeFailedPrecondition, "")
}

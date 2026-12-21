package mcpdelivery_test

import (
	"encoding/json"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpdelivery"
)

// TestProxyDrafts (card W4): a new proxy service through
// eridian_delivery_draft_save; partial cache/health/TLS edits keep the
// rest; switching between share and proxy needs origin_kind.
func TestProxyDrafts(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))

	var dv mcpdelivery.DraftView
	ed.call("eridian_delivery_draft_save", map[string]any{"name": "api", "domains": ids("api.example.test"), "path_prefix": "/",
		"listeners": ids("http"), "origin_kind": "proxy", "site_ids": ids(f.site),
		"endpoints": []any{map[string]any{"name": "primary", "kind": "upstream", "url": "https://origin.example.test/"},
			map[string]any{"name": "bucket", "kind": "object", "url": "https://s3.example.test", "bucket": "assets", "auth_ref": "reader"}},
		"health_check": map[string]any{"path": "healthz"}, "cache": map[string]any{"default_ttl_seconds": 60, "query": "ignore"}}, &dv)
	sp := dv.Draft.Spec
	if !sp.Origin.IsProxy() || len(sp.Origin.Endpoints) != 2 || sp.Origin.Endpoints[1].CredentialRef != "reader" ||
		sp.Origin.HealthCheck == nil || sp.Origin.HealthCheck.Path != "healthz" || sp.Cache == nil || sp.Cache.DefaultTTLSeconds != 60 ||
		sp.Cache.Query != apiv1.CacheQueryIgnore {
		t.Fatalf("new proxy draft %s", jsonOf(sp))
	}
	// Partial edits keep every other setting.
	ed.call("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "cache": map[string]any{"default_ttl_seconds": 120},
		"health_check": map[string]any{"interval_seconds": 20}, "tls": map[string]any{"http2": true}}, &dv)
	sp = dv.Draft.Spec
	if sp.Cache.DefaultTTLSeconds != 120 || sp.Cache.Query != apiv1.CacheQueryIgnore || sp.Origin.HealthCheck.Path != "healthz" ||
		sp.Origin.HealthCheck.IntervalSeconds != 20 || len(sp.Origin.Endpoints) != 2 || sp.TLS == nil || !sp.TLS.HTTP2 {
		t.Fatalf("partial edit %s", jsonOf(sp))
	}
	// Share fields on a proxy draft are refused; an explicit switch works.
	// Cache sync (v42): partial like the rest of the cache policy.
	ed.call("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "cache": map[string]any{"sync": map[string]any{"mode": "push"}}}, &dv)
	ed.call("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "cache": map[string]any{"sync": map[string]any{"min_ttl_seconds": 300}}}, &dv)
	if sp = dv.Draft.Spec; sp.Cache.Sync == nil || sp.Cache.Sync.Mode != apiv1.CacheSyncPush || sp.Cache.Sync.MinTTLSeconds != 300 ||
		sp.Cache.DefaultTTLSeconds != 120 {
		t.Fatalf("cache sync edit %s", jsonOf(sp))
	}
	if e := ed.fail("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "cache": map[string]any{"sync": map[string]any{"mode": "pull"}}}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("bad sync mode %+v", e)
	}
	// Cache to share (v43): partial too; clear cache.share drops only it.
	shareID := apiv1.NewID(apiv1.PrefixShare)
	ed.call("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "cache": map[string]any{"share": map[string]any{"share_id": shareID}}}, &dv)
	ed.call("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "cache": map[string]any{"share": map[string]any{"max_total_bytes": 1 << 30}}}, &dv)
	if sp = dv.Draft.Spec; sp.Cache.Share == nil || sp.Cache.Share.ShareID != shareID || sp.Cache.Share.MaxTotalBytes != 1<<30 || sp.Cache.Sync == nil {
		t.Fatalf("cache share edit %s", jsonOf(sp))
	}
	did := dv.Draft.ID
	dv = mcpdelivery.DraftView{}
	ed.call("eridian_delivery_draft_save", map[string]any{"draft_id": did, "clear": ids("cache.share")}, &dv)
	if sp = dv.Draft.Spec; sp.Cache == nil || sp.Cache.Share != nil || sp.Cache.Sync == nil || sp.Cache.DefaultTTLSeconds != 120 {
		t.Fatalf("clear cache.share %s", jsonOf(sp))
	}
	reason(t, ed.fail("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "share_id": "share_x"}), apiv1.CodeInvalidArgument, "")
	dv = mcpdelivery.DraftView{} // decode fresh: omitted fields must not linger
	ed.call("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "origin_kind": "share", "share_id": "share_media"}, &dv)
	if sp = dv.Draft.Spec; sp.Origin.IsProxy() || sp.Origin.ShareID != "share_media" || len(sp.Origin.Endpoints) != 0 || sp.Cache != nil {
		t.Fatalf("switch to share %s", jsonOf(sp))
	}
	// Proxy fields on a share base need origin_kind.
	e := ed.fail("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "cache": map[string]any{"default_ttl_seconds": 5}})
	if e.Code != apiv1.CodeInvalidArgument || e.Field != "origin_kind" {
		t.Fatalf("cache on a share draft %+v", e)
	}

	// From a published proxy service: only the TTL changes.
	var px apiv1.Service
	f.owner.ok("POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "media",
		Domains: []string{"media.example.test"}, PathPrefix: "/v/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		Cache:  &apiv1.CachePolicy{DefaultTTLSeconds: 60, StaleIfErrorSeconds: 30},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "origin", Kind: apiv1.EndpointUpstream, URL: "https://origin.example.test"}}},
	}, nil, &px)
	dv = mcpdelivery.DraftView{}
	ed.call("eridian_delivery_draft_save", map[string]any{"service_id": px.ID, "cache": map[string]any{"default_ttl_seconds": 90}}, &dv)
	if sp = dv.Draft.Spec; sp.Cache.DefaultTTLSeconds != 90 || sp.Cache.StaleIfErrorSeconds != 30 || sp.Origin.Endpoints[0].Name != "origin" {
		t.Fatalf("service edit %s", jsonOf(sp))
	}
	dv = mcpdelivery.DraftView{}
	ed.call("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "clear": ids("cache")}, &dv)
	if dv.Draft.Spec.Cache != nil {
		t.Fatalf("clear cache %s", jsonOf(dv.Draft.Spec))
	}

	// Purge history in the service detail.
	var sd mcpdelivery.ServiceDetail
	ed.call("eridian_delivery_service", map[string]any{"service_id": px.ID, "purges": true}, &sd)
	if sd.Cache == nil || sd.Cache.ServiceID != px.ID || sd.Cache.Seq != 0 {
		t.Fatalf("purges %s", jsonOf(sd.Cache))
	}
}

// TestDriftReconcileAndZoneFiles (card W4): drift reconcile previews the
// drift and applies with the confirmation; zone files asks the lookup.
func TestDriftReconcileAndZoneFiles(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	rd := f.connect(f.issue(f.owner, ownerPassword)) // default read-only grants
	zone := f.newZone(ed)
	var z apiv1.ZoneRoute
	ed.call("eridian_zone", map[string]any{"zone_id": zone}, &z)

	pv := ed.preview("eridian_delivery_drift_reconcile", map[string]any{"service_id": z.ServiceID})
	var d apiv1.ServiceDrift
	must(t, json.Unmarshal(pv.Preview, &d))
	if d.ServiceID != z.ServiceID || pv.Impact.Disruptive {
		t.Fatalf("drift preview %+v %+v", d, pv.Impact)
	}
	var res apiv1.ServiceDrift
	ed.confirm("eridian_delivery_drift_reconcile", map[string]any{"service_id": z.ServiceID}, pv, &res)
	if res.ServiceID != z.ServiceID {
		t.Fatalf("reconcile %+v", res)
	}
	if n := rd.tools(); has(n, "eridian_delivery_drift_reconcile") || lacks(n, "eridian_zone_files") {
		t.Fatalf("reader tools %v", n)
	}

	// No lookup has reported a listener yet; a bad dir is refused.
	reason(t, rd.fail("eridian_zone_files", map[string]any{"zone_id": zone}), apiv1.CodeUnavailable, "")
	lk := f.startLookup()
	if e := rd.fail("eridian_zone_files", map[string]any{"zone_id": zone, "dir": "img"}); e.Code != apiv1.CodeInvalidArgument || e.Field != "dir" {
		t.Fatalf("bad dir %+v", e)
	}
	lk.mu.Lock()
	lk.files = &apiv1.RouteFiles{Schema: apiv1.SchemaRouteFiles, ZoneID: zone, LookupNodeID: f.lk,
		Entries: []apiv1.RouteFile{{Path: "/img/", Dir: true, Edges: 1}, {Path: "/index.html", Edges: 1}}}
	lk.mu.Unlock()
	var files apiv1.RouteFiles
	rd.call("eridian_zone_files", map[string]any{"zone_id": zone, "dir": "/"}, &files)
	if files.ZoneID != zone || len(files.Entries) != 2 || !files.Entries[0].Dir {
		t.Fatalf("zone files %s", jsonOf(files))
	}
}

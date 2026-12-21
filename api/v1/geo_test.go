package v1

import (
	"testing"
	"time"
)

func sampleGlobalZone() *ZoneRoute {
	return &ZoneRoute{Schema: SchemaZoneRoute, ID: fixedID(PrefixZone, 9), ServiceID: fixedID(PrefixService, 8), Scope: ZoneScopeGlobal,
		SiteIDs: []string{fixedID(PrefixSite, 2), fixedID(PrefixSite, 12)}, Hostname: "cdn.mysite.com", EdgeDomain: "edge.mysite.com",
		LookupNodeIDs: []string{fixedID(PrefixNode, 10), fixedID(PrefixNode, 11)}, Strategy: StrategyLeastUtilization, Revision: 1}
}

func TestGlobalZoneGolden(t *testing.T) {
	checkGolden(t, "zone_route_global.json", SchemaZoneRoute, sampleGlobalZone(), func() any { return &ZoneRoute{} })
	built := t0.Add(-20 * 24 * time.Hour)
	st := &GeoIPStatus{Schema: SchemaGeoIPStatus, State: GeoIPOK, Enabled: true, Needed: true, GeoIPRecord: GeoIPRecord{
		SHA256: "5d41402abc4b2a76b9719d911017c592ad1e6b5a5b1b2b0c8f8c2d9b6f1a3e7c", Size: 131_072_000, Version: "2026-12",
		SourceURL: "https://download.db-ip.com/free/dbip-city-lite-2026-12.mmdb.gz", BuiltAt: &built, DownloadedAt: &t0, CheckedAt: &t0},
		AgeDays: 20, NextCheck: &t0, Attribution: GeoIPAttribution}
	checkGolden(t, "geoip_status.json", SchemaGeoIPStatus, st, func() any { return &GeoIPStatus{} })
}

func TestGlobalZoneValidation(t *testing.T) {
	req := ZoneRouteRequest{Schema: SchemaZoneRouteRequest, ServiceID: fixedID(PrefixService, 8), Scope: ZoneScopeGlobal,
		Hostname: "CDN.mysite.com", EdgeDomain: "edge.mysite.com", LookupNodeIDs: []string{fixedID(PrefixNode, 10)}}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	if z := req.Route(fixedID(PrefixZone, 9), 1); !z.Global() || !z.InZone(fixedID(PrefixSite, 30)) || z.InZone("") {
		t.Fatalf("global zone %+v", z)
	}
	for name, c := range map[string]struct {
		mut   func(r *ZoneRouteRequest)
		field string
	}{
		"site":         {func(r *ZoneRouteRequest) { r.SiteID = fixedID(PrefixSite, 2) }, "site_id"},
		"fallback":     {func(r *ZoneRouteRequest) { r.FallbackSiteID = fixedID(PrefixSite, 2) }, "fallback_site_id"},
		"bad site_ids": {func(r *ZoneRouteRequest) { r.SiteIDs = []string{"site_x"} }, "site_ids[0]"},
		"scope":        {func(r *ZoneRouteRequest) { r.Scope = "planet" }, "scope"},
		"site_ids on site zone": {func(r *ZoneRouteRequest) {
			r.Scope, r.SiteID, r.SiteIDs = ZoneScopeSite, fixedID(PrefixSite, 2), []string{fixedID(PrefixSite, 3)}
		}, "site_ids"},
	} {
		r := req
		c.mut(&r)
		err := r.Validate()
		if err == nil || err.(*Error).Field != c.field {
			t.Errorf("%s: want error on %s, got %v", name, c.field, err)
		}
	}
	// Records before v44: empty scope is a site zone.
	old := sampleZoneRoute()
	if old.Global() || old.Validate() != nil {
		t.Fatal("old record")
	}
	old.Normalize()
	if old.Scope != ZoneScopeSite {
		t.Fatalf("normalize: %q", old.Scope)
	}
	sr := ZoneRouteRequest{Schema: SchemaZoneRouteRequest, ServiceID: fixedID(PrefixService, 8), SiteID: fixedID(PrefixSite, 2),
		Hostname: "sfo.mysite.com", EdgeDomain: "mysite.com", LookupNodeIDs: []string{fixedID(PrefixNode, 10)}}
	if z := sr.Route(fixedID(PrefixZone, 9), 1); z.Scope != ZoneScopeSite || z.InZone(fixedID(PrefixSite, 3)) || !z.InZone(sr.SiteID) {
		t.Fatalf("site zone %+v", z)
	}
}

func TestGlobalNodeRouteValidation(t *testing.T) {
	fra, sfo := fixedID(PrefixSite, 2), fixedID(PrefixSite, 12)
	lat, lon := 50.03, 8.57
	mk := func() NodeRoute {
		return NodeRoute{RouteID: fixedID(PrefixZone, 9), Revision: 1, Hostname: "cdn.mysite.com", Scope: ZoneScopeGlobal,
			Sites:    []RouteSite{{ID: fra, Name: "FRA", Latitude: &lat, Longitude: &lon}, {ID: sfo, Name: "SFO"}},
			Strategy: StrategyConsistentHash, ServiceID: fixedID(PrefixService, 8), ServiceRevision: 3, PathPrefix: "/",
			Listeners: []ListenerKind{ListenerHTTP}, Proxy: true, PolicyTTLSeconds: 3600,
			Edges: []RouteEdge{{NodeID: fixedID(PrefixNode, 1), SiteID: fra, Host: "fra-1.edge.mysite.com", State: TargetServing},
				{NodeID: fixedID(PrefixNode, 3), SiteID: sfo, Host: "sfo-1.edge.mysite.com", State: TargetServing}}}
	}
	ok := mk()
	if err := validateNodeRoutes([]NodeRoute{ok}); err != nil {
		t.Fatal(err)
	}
	bad := 120.0
	for name, mut := range map[string]func(r *NodeRoute){
		"site id":        func(r *NodeRoute) { r.SiteID = fra },
		"edge elsewhere": func(r *NodeRoute) { r.Edges[1].SiteID = fixedID(PrefixSite, 30) },
		"dup site":       func(r *NodeRoute) { r.Sites[1].ID = fra },
		"half location":  func(r *NodeRoute) { r.Sites[1].Latitude = &lat },
		"bad latitude":   func(r *NodeRoute) { r.Sites[0].Latitude = &bad },
		"sites on site route": func(r *NodeRoute) {
			r.Scope, r.SiteID = "", fra
		},
	} {
		r := mk()
		mut(&r)
		if err := validateNodeRoutes([]NodeRoute{r}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestRouteTestClientValidation(t *testing.T) {
	base := RouteTestRequest{Schema: SchemaRouteTestRequest, Path: "/a.jpg"}
	for name, c := range map[string]struct {
		mut   func(r *RouteTestRequest)
		field string
	}{
		"ip":       {func(r *RouteTestRequest) { r.ClientIP = "frankfurt" }, "client_ip"},
		"location": {func(r *RouteTestRequest) { r.ClientLocation = &ClientLocation{Latitude: 91} }, "client_location"},
		"both": {func(r *RouteTestRequest) {
			r.ClientIP, r.ClientLocation = "203.0.113.5", &ClientLocation{Latitude: 50, Longitude: 8}
		}, "client_location"},
	} {
		r := base
		c.mut(&r)
		err := r.Validate()
		if err == nil || err.(*Error).Field != c.field {
			t.Errorf("%s: want error on %s, got %v", name, c.field, err)
		}
	}
	ok := base
	ok.ClientIP = "2001:db8::1"
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := GeoIPURL(DefaultGeoIPURLTemplate, time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC)); got != "https://download.db-ip.com/free/dbip-city-lite-2026-03.mmdb.gz" {
		t.Fatalf("url %s", got)
	}
	g := NodeGeoIP{SHA256: "ABC", Size: 1}
	if g.Validate() == nil {
		t.Fatal("bad digest accepted")
	}
}

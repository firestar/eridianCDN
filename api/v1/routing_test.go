package v1

import (
	"testing"
)

func sampleZoneRoute() *ZoneRoute {
	return &ZoneRoute{Schema: SchemaZoneRoute, ID: fixedID(PrefixZone, 9), ServiceID: fixedID(PrefixService, 8),
		SiteID: fixedID(PrefixSite, 2), Hostname: "sfo.cdn.mysite.com", EdgeDomain: "cdn.mysite.com",
		LookupNodeIDs: []string{fixedID(PrefixNode, 10), fixedID(PrefixNode, 11)}, Strategy: StrategyWeightedRoundRobin,
		FallbackSiteID: fixedID(PrefixSite, 12), Revision: 2}
}

func TestRoutingGolden(t *testing.T) {
	checkGolden(t, "zone_route.json", SchemaZoneRoute, sampleZoneRoute(), func() any { return &ZoneRoute{} })
	st := &EdgeStatus{Schema: SchemaEdgeStatus, NodeID: fixedID(PrefixNode, 1), Time: t0, InFlight: 3, BytesPerSecond: 52_428_800,
		CapacityBytesPerSecond: 125_000_000, Services: []EdgeServiceStatus{{ServiceID: fixedID(PrefixService, 8), Serving: true},
			{ServiceID: fixedID(PrefixService, 13), Reason: "delivery is held on this node"}}}
	checkGolden(t, "edge_status.json", SchemaEdgeStatus, st, func() any { return &EdgeStatus{} })
}

func TestZoneRouteValidation(t *testing.T) {
	req := ZoneRouteRequest{Schema: SchemaZoneRouteRequest, ServiceID: fixedID(PrefixService, 8), SiteID: fixedID(PrefixSite, 2),
		Hostname: " SFO.CDN.mysite.com. ", EdgeDomain: "cdn.mysite.com", LookupNodeIDs: []string{fixedID(PrefixNode, 10)}}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	z := req.Route(fixedID(PrefixZone, 9), 1)
	if z.Hostname != "sfo.cdn.mysite.com" || z.Strategy != StrategyLeastUtilization {
		t.Fatalf("normalization: %+v", z)
	}
	for name, c := range map[string]struct {
		mut   func(r *ZoneRouteRequest)
		field string
	}{
		"bad host":       {func(r *ZoneRouteRequest) { r.Hostname = "*.cdn.mysite.com" }, "hostname"},
		"ip host":        {func(r *ZoneRouteRequest) { r.Hostname = "10.0.0.1" }, "hostname"},
		"no edge domain": {func(r *ZoneRouteRequest) { r.EdgeDomain = "" }, "edge_domain"},
		"strategy":       {func(r *ZoneRouteRequest) { r.Strategy = "random" }, "strategy"},
		"fallback self":  {func(r *ZoneRouteRequest) { r.FallbackSiteID = r.SiteID }, "fallback_site_id"},
		"dup lookup":     {func(r *ZoneRouteRequest) { r.LookupNodeIDs = append(r.LookupNodeIDs, r.LookupNodeIDs[0]) }, "lookup_node_ids[1]"},
		"too many": {func(r *ZoneRouteRequest) {
			r.LookupNodeIDs = nil
			for i := 0; i <= MaxZoneLookups; i++ {
				r.LookupNodeIDs = append(r.LookupNodeIDs, fixedID(PrefixNode, byte(20+i)))
			}
		}, "lookup_node_ids"},
	} {
		r := req
		r.LookupNodeIDs = append([]string(nil), req.LookupNodeIDs...)
		c.mut(&r)
		err := r.Validate()
		if err == nil || err.(*Error).Field != c.field {
			t.Errorf("%s: want error on %s, got %v", name, c.field, err)
		}
	}
}

func TestNodeRouteValidation(t *testing.T) {
	site, fb := fixedID(PrefixSite, 2), fixedID(PrefixSite, 12)
	mk := func() NodeRoute {
		return NodeRoute{RouteID: fixedID(PrefixZone, 9), Revision: 1, Hostname: "sfo.cdn.mysite.com", SiteID: site, FallbackSiteID: fb,
			Strategy: StrategyConsistentHash, ServiceID: fixedID(PrefixService, 8), ServiceRevision: 3, PathPrefix: "/share/test/",
			Listeners: []ListenerKind{ListenerHTTP}, ShareID: fixedID(PrefixShare, 4), PolicyTTLSeconds: 3600,
			Edges: []RouteEdge{{NodeID: fixedID(PrefixNode, 1), SiteID: site, Host: "sfo-edge-01.cdn.mysite.com", Address: "10.0.0.1:7401", State: TargetServing},
				{NodeID: fixedID(PrefixNode, 3), SiteID: fb, Host: "lax-edge-01.cdn.mysite.com", State: TargetHeld}}}
	}
	ok := mk()
	if err := validateNodeRoutes([]NodeRoute{ok}); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(r *NodeRoute){
		"edge in third site": func(r *NodeRoute) { r.Edges[1].SiteID = fixedID(PrefixSite, 30) },
		"loop host":          func(r *NodeRoute) { r.Edges[0].Host = r.Hostname },
		"no share":           func(r *NodeRoute) { r.ShareID = "" },
		"bad state":          func(r *NodeRoute) { r.Edges[0].State = TargetNoMember },
		"bad exclusions":     func(r *NodeRoute) { r.Exclusions = []string{"["} },
	} {
		r := mk()
		mut(&r)
		if err := validateNodeRoutes([]NodeRoute{r}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// Proxy routes (card PG4) carry no share, origin path or exclusions.
	px := mk()
	px.Proxy, px.ShareID = true, ""
	if err := validateNodeRoutes([]NodeRoute{px}); err != nil {
		t.Fatalf("proxy route: %v", err)
	}
	for name, mut := range map[string]func(r *NodeRoute){
		"proxy with share":      func(r *NodeRoute) { r.ShareID = fixedID(PrefixShare, 4) },
		"proxy with exclusions": func(r *NodeRoute) { r.Exclusions = []string{"*.tmp"} },
	} {
		r := px
		mut(&r)
		if err := validateNodeRoutes([]NodeRoute{r}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

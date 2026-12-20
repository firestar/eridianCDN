package v1

import "testing"

// TestRouteSimulationCombined (card PG2): combined failure sets are
// additive to route_test_request/v1 and validated strictly.
func TestRouteSimulationCombined(t *testing.T) {
	site, node := func(n byte) string { return fixedID(PrefixSite, n) }, func(n byte) string { return fixedID(PrefixNode, n) }
	combined := &RouteSimulation{Scenario: SimCombined, DownSiteIDs: []string{site(2), site(12)},
		OfflineEdgeIDs: []string{node(1)}, StaleEdgeIDs: []string{node(3)}, OfflineLookupIDs: []string{node(10)}}
	checkGolden(t, "route_test_combined.json", SchemaRouteTestRequest, &RouteTestRequest{Schema: SchemaRouteTestRequest,
		Path: "/share/test/logo.png", Simulate: combined, TraceOnly: true}, func() any { return &RouteTestRequest{} })
	tr := sampleRouteTrace()
	tr.Simulated, tr.SimVersion = true, RouteSimVersion
	checkGolden(t, "route_trace_combined.json", SchemaRouteTrace, tr, func() any { return &RouteTrace{} })

	ok := RouteTestRequest{Schema: SchemaRouteTestRequest, Path: "/a"}
	for name, sim := range map[string]*RouteSimulation{
		"one site":     {Scenario: SimCombined, DownSiteIDs: []string{site(2)}},
		"one lookup":   {Scenario: SimCombined, OfflineLookupIDs: []string{node(10)}},
		"edges only":   {Scenario: SimCombined, OfflineEdgeIDs: []string{node(1)}, StaleEdgeIDs: []string{node(1)}},
		"all together": combined,
	} {
		r := ok
		r.Simulate = sim
		if err := r.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]struct {
		sim   *RouteSimulation
		field string
	}{
		"empty":            {&RouteSimulation{Scenario: SimCombined}, "simulate"},
		"node_ids":         {&RouteSimulation{Scenario: SimCombined, DownSiteIDs: []string{site(2)}, NodeIDs: []string{node(1)}}, "simulate.node_ids"},
		"site prefix":      {&RouteSimulation{Scenario: SimCombined, DownSiteIDs: []string{node(2)}}, "simulate.down_site_ids[0]"},
		"duplicate site":   {&RouteSimulation{Scenario: SimCombined, DownSiteIDs: []string{site(2), site(2)}}, "simulate.down_site_ids[1]"},
		"edge prefix":      {&RouteSimulation{Scenario: SimCombined, OfflineEdgeIDs: []string{site(2)}}, "simulate.offline_edge_ids[0]"},
		"stale prefix":     {&RouteSimulation{Scenario: SimCombined, StaleEdgeIDs: []string{"x"}}, "simulate.stale_edge_ids[0]"},
		"lookup prefix":    {&RouteSimulation{Scenario: SimCombined, OfflineLookupIDs: []string{site(1)}}, "simulate.offline_lookup_ids[0]"},
		"too many sites":   {&RouteSimulation{Scenario: SimCombined, DownSiteIDs: make([]string, MaxSimSites+1)}, "simulate.down_site_ids"},
		"sets on v1 scen.": {&RouteSimulation{Scenario: SimEdgeOffline, DownSiteIDs: []string{site(2)}}, "simulate.scenario"},
	} {
		r := ok
		r.Simulate = c.sim
		err := r.Validate()
		if err == nil {
			t.Errorf("%s accepted", name)
			continue
		}
		if f := err.(*Error).Field; f != c.field {
			t.Errorf("%s: field %q, want %q (%v)", name, f, c.field, err)
		}
	}
}

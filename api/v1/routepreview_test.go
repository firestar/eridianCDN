package v1

import (
	"strings"
	"testing"
)

// Route preview contracts (card PG1).
func TestRoutePreviewContracts(t *testing.T) {
	checkGolden(t, "route_preview_request.json", SchemaRoutePreviewRequest, &RoutePreviewRequest{Schema: SchemaRoutePreviewRequest,
		Strategies: []RoutingStrategy{StrategyLeastConnections, StrategyConsistentHash}, Paths: []string{"/share/a.jpg", "/share/b.css?v=2"},
		DrainedNodeIDs: []string{fixedID(PrefixNode, 3)}}, func() any { return &RoutePreviewRequest{} })
	a, b := fixedID(PrefixNode, 1), fixedID(PrefixNode, 2)
	p := &RoutePreview{Schema: SchemaRoutePreview, ZoneID: fixedID(PrefixZone, 9), ServiceID: fixedID(PrefixService, 8), LookupNodeID: fixedID(PrefixNode, 10),
		LookupName: "sfo-lookup-01", RouteStrategy: StrategyLeastUtilization, GeneratedAt: t0, SnapshotRevision: 7,
		Runs: []RoutePreviewRun{{Strategy: StrategyConsistentHash, Unrouted: 0,
			Steps: []RoutePreviewStep{{Path: "/share/a.jpg", Key: "a.jpg", Status: 307, SelectedNodeID: a, Candidates: []RoutePreviewCandidate{
				{NodeID: a, SiteID: fixedID(PrefixSite, 4), Host: "sfo-edge-01.cdn.mysite.com", State: TargetServing, HoldsFile: true, Eligible: true, Selected: true,
					Metrics: &RoutePreviewMetrics{InFlight: 2, Utilization: 0.25, BytesPerSecond: 25 << 20, CapacityBytesPerSecond: 100 << 20, Weight: 100, WRRCurrent: 100, HashScore: "f00dfeedcafe0001"}},
				{NodeID: b, SiteID: fixedID(PrefixSite, 4), Host: "sfo-edge-02.cdn.mysite.com", State: TargetServing, HoldsFile: true, Drained: true,
					Reason: RejectDraining, Detail: "preview: drained for this preview only"},
			}}},
			Totals: []RoutePreviewTotal{{NodeID: a, SiteID: fixedID(PrefixSite, 4), Host: "sfo-edge-01.cdn.mysite.com", Requests: 1, Share: 1}}}}}
	checkGolden(t, "route_preview.json", SchemaRoutePreview, p, func() any { return &RoutePreview{} })
}

func TestRoutePreviewRequestValidate(t *testing.T) {
	ok := RoutePreviewRequest{Schema: SchemaRoutePreviewRequest, Paths: []string{"/a"}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := ok.RunStrategies(StrategyConsistentHash); len(got) != 1 || got[0] != StrategyConsistentHash {
		t.Fatalf("default strategies %v", got)
	}
	over := ok
	over.Strategy = StrategyWeightedRoundRobin
	if got := over.RunStrategies(StrategyConsistentHash); len(got) != 1 || got[0] != StrategyWeightedRoundRobin {
		t.Fatalf("override %v", got)
	}
	many := make([]string, MaxPreviewPaths+1)
	for i := range many {
		many[i] = "/x"
	}
	bad := []struct {
		field string
		r     RoutePreviewRequest
	}{
		{"paths", RoutePreviewRequest{Schema: SchemaRoutePreviewRequest}},
		{"paths", RoutePreviewRequest{Schema: SchemaRoutePreviewRequest, Paths: many}},
		{"paths[1]", RoutePreviewRequest{Schema: SchemaRoutePreviewRequest, Paths: []string{"/a", "b"}}},
		{"paths[0]", RoutePreviewRequest{Schema: SchemaRoutePreviewRequest, Paths: []string{"/a b"}}},
		{"paths[0]", RoutePreviewRequest{Schema: SchemaRoutePreviewRequest, Paths: []string{"/" + strings.Repeat("a", MaxRouteTestPath)}}},
		{"strategy", RoutePreviewRequest{Schema: SchemaRoutePreviewRequest, Paths: []string{"/a"}, Strategy: "random"}},
		{"strategies", RoutePreviewRequest{Schema: SchemaRoutePreviewRequest, Paths: []string{"/a"}, Strategy: StrategyConsistentHash,
			Strategies: []RoutingStrategy{StrategyConsistentHash}}},
		{"strategies[1]", RoutePreviewRequest{Schema: SchemaRoutePreviewRequest, Paths: []string{"/a"},
			Strategies: []RoutingStrategy{StrategyConsistentHash, StrategyConsistentHash}}},
		{"drained_node_ids[0]", RoutePreviewRequest{Schema: SchemaRoutePreviewRequest, Paths: []string{"/a"}, DrainedNodeIDs: []string{"x"}}},
		{"lookup_node_id", RoutePreviewRequest{Schema: SchemaRoutePreviewRequest, Paths: []string{"/a"}, LookupNodeID: "x"}},
	}
	for _, c := range bad {
		err := c.r.Validate()
		if err == nil || err.(*Error).Field != c.field {
			t.Errorf("%s: %v", c.field, err)
		}
	}
	// A selected candidate must be eligible and named by the step.
	p := RoutePreview{Schema: SchemaRoutePreview, LookupNodeID: fixedID(PrefixNode, 1), Runs: []RoutePreviewRun{{Strategy: StrategyConsistentHash,
		Steps: []RoutePreviewStep{{Path: "/a", Status: 307, SelectedNodeID: fixedID(PrefixNode, 2),
			Candidates: []RoutePreviewCandidate{{NodeID: fixedID(PrefixNode, 3), Selected: true, Eligible: true}}}}}}}
	if err := p.Validate(); err == nil {
		t.Fatal("mismatched selection accepted")
	}
}

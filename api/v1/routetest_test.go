package v1

import "testing"

func sampleRouteTrace() *RouteTrace {
	return &RouteTrace{Schema: SchemaRouteTrace, LookupNodeID: fixedID(PrefixNode, 10), Time: t0, Host: "sfo.cdn.mysite.com",
		Path: "/share/test/logo.png", SnapshotRevision: 41, RouteID: fixedID(PrefixZone, 9), RouteRevision: 2,
		ServiceID: fixedID(PrefixService, 8), ShareID: fixedID(PrefixShare, 4), Strategy: StrategyLeastUtilization,
		Key: "test/logo.png", Status: 307, Location: "http://sfo-edge-01.cdn.mysite.com/share/test/logo.png",
		SelectedNodeID: fixedID(PrefixNode, 1),
		Candidates: []RouteCandidate{
			{NodeID: fixedID(PrefixNode, 1), SiteID: fixedID(PrefixSite, 2), Host: "sfo-edge-01.cdn.mysite.com", State: TargetServing,
				HoldsFile: true, IndexAgeMS: 1200, HealthAgeMS: 800, Eligible: true, Selected: true, InFlight: 2,
				BytesPerSecond: 1_048_576, CapacityBytesPerSecond: 125_000_000},
			{NodeID: fixedID(PrefixNode, 3), SiteID: fixedID(PrefixSite, 2), Host: "sfo-edge-02.cdn.mysite.com", State: TargetHeld,
				HoldsFile: true, IndexAgeMS: 900, HealthAgeMS: 700, Reason: RejectHeld},
			{NodeID: fixedID(PrefixNode, 5), SiteID: fixedID(PrefixSite, 12), Host: "lax-edge-01.cdn.mysite.com", Fallback: true,
				State: TargetServing, IndexAgeMS: -1, HealthAgeMS: -1, Reason: RejectFallbackNotNeeded},
		}}
}

func TestRouteTestGolden(t *testing.T) {
	checkGolden(t, "route_trace.json", SchemaRouteTrace, sampleRouteTrace(), func() any { return &RouteTrace{} })
	checkGolden(t, "route_test_request.json", SchemaRouteTestRequest, &RouteTestRequest{Schema: SchemaRouteTestRequest,
		Path: "/share/test/logo.png?v=2", Method: "HEAD", LookupNodeID: fixedID(PrefixNode, 10)}, func() any { return &RouteTestRequest{} })
	rt := &RouteTest{Schema: SchemaRouteTest, ZoneID: fixedID(PrefixZone, 9), ServiceID: fixedID(PrefixService, 8), Method: "GET",
		URL: "http://sfo.cdn.mysite.com/share/test/logo.png", TestedAt: t0, Outcome: RouteTestServed,
		Lookup: RouteTestHop{NodeID: fixedID(PrefixNode, 10), Name: "sfo-lookup-01", Address: "10.0.0.10:8080",
			URL: "http://sfo.cdn.mysite.com/share/test/logo.png", Status: 307, ElapsedMS: 3,
			Headers: map[string]string{"Location": "http://sfo-edge-01.cdn.mysite.com/share/test/logo.png"}},
		Trace: sampleRouteTrace(),
		Edge: &RouteTestHop{NodeID: fixedID(PrefixNode, 1), Name: "sfo-edge-01", Address: "10.0.0.1:8081",
			URL: "http://sfo-edge-01.cdn.mysite.com/share/test/logo.png", Status: 200, ElapsedMS: 5,
			Headers: map[string]string{"Content-Type": "image/png", "Content-Length": "5120"}, BodyBytes: 5120,
			SHA256: "sha256:" + "ab" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"}}
	checkGolden(t, "route_test.json", SchemaRouteTest, rt, func() any { return &RouteTest{} })
}

// TestRouteSimulationContract (card 29): simulations and listings.
func TestRouteSimulationContract(t *testing.T) {
	checkGolden(t, "route_test_simulate.json", SchemaRouteTestRequest, &RouteTestRequest{Schema: SchemaRouteTestRequest,
		Path: "/share/test/logo.png", Simulate: &RouteSimulation{Scenario: SimEdgeOffline, NodeIDs: []string{fixedID(PrefixNode, 1)}}, TraceOnly: true},
		func() any { return &RouteTestRequest{} })
	checkGolden(t, "route_files.json", SchemaRouteFiles, &RouteFiles{Schema: SchemaRouteFiles, ZoneID: fixedID(PrefixZone, 9),
		LookupNodeID: fixedID(PrefixNode, 10), Dir: "/share/test/", Entries: []RouteFile{
			{Path: "/share/test/img/", Dir: true, Edges: 2}, {Path: "/share/test/logo.png", Edges: 3}}}, func() any { return &RouteFiles{} })
	ok := RouteTestRequest{Schema: SchemaRouteTestRequest, Path: "/a"}
	for name, sim := range map[string]*RouteSimulation{
		"scenario":  {Scenario: "meteor"},
		"node id":   {Scenario: SimEdgeStale, NodeIDs: []string{"x"}},
		"site ids":  {Scenario: SimSiteUnavailable, NodeIDs: []string{fixedID(PrefixNode, 1)}},
		"too many":  {Scenario: SimEdgeOffline, NodeIDs: make([]string, MaxSimNodes+1)},
		"empty str": {Scenario: ""},
	} {
		r := ok
		r.Simulate = sim
		if r.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for _, s := range []SimScenario{SimEdgeOffline, SimEdgeStale, SimSiteUnavailable, SimLookupOffline} {
		r := ok
		r.Simulate = &RouteSimulation{Scenario: s}
		if err := r.Validate(); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	bad := RouteFiles{Schema: SchemaRouteFiles, ZoneID: fixedID(PrefixZone, 9), Entries: []RouteFile{{Path: "rel"}}}
	if bad.Validate() == nil {
		t.Error("relative entry accepted")
	}
}

func TestRouteTestValidation(t *testing.T) {
	ok := RouteTestRequest{Schema: SchemaRouteTestRequest, Path: "/a/b.txt?x=1"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(r *RouteTestRequest){
		"relative": func(r *RouteTestRequest) { r.Path = "a/b" },
		"space":    func(r *RouteTestRequest) { r.Path = "/a b" },
		"fragment": func(r *RouteTestRequest) { r.Path = "/a#b" },
		"control":  func(r *RouteTestRequest) { r.Path = "/a\nb" },
		"method":   func(r *RouteTestRequest) { r.Method = "POST" },
		"lookup":   func(r *RouteTestRequest) { r.LookupNodeID = "node_x" },
	} {
		r := ok
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	tr := sampleRouteTrace()
	tr.Candidates[1].Selected = true
	if tr.Validate() == nil {
		t.Error("ineligible selected candidate accepted")
	}
	hb := []NodeListener{{Kind: NodeListenerLookupHTTP, Address: ":8080"}, {Kind: NodeListenerEdgeHTTP, Address: "10.0.0.1:8081"}}
	if err := validateListeners(hb, "listeners", true); err != nil {
		t.Fatal(err)
	}
	if validateListeners(hb, "listeners", false) == nil {
		t.Error("bare port accepted on a node")
	}
	if validateListeners(append(hb, NodeListener{Kind: NodeListenerEdgeHTTP, Address: "10.0.0.2:1"}), "listeners", true) == nil {
		t.Error("duplicate kind accepted")
	}
	if ListenerAddress(hb, NodeListenerEdgeHTTP) != "10.0.0.1:8081" || ListenerAddress(hb, NodeListenerEdgeHTTPS) != "" {
		t.Error("ListenerAddress")
	}
}

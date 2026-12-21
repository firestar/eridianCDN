package mcpdelivery_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpdelivery"
	"eridian/internal/store"
)

// Playground coverage (card MCP-PG-D): route preview (PG1), combined
// failure simulations (PG2) and rollout stage previews (PG5) through the
// MCP tools against the real controller handler.

// newZone creates a share service and a zone route on the fixture's site
// and lookup and returns the zone ID.
func (f *fixture) newZone(m *mcpc) string {
	f.t.Helper()
	var created change
	m.call("eridian_zone_save", map[string]any{"service_id": f.newService(m), "site_id": f.site, "hostname": "sfo.cdn.example.test",
		"edge_domain": "cdn.example.test", "lookup_node_ids": ids(f.lk)}, &created)
	var z apiv1.ZoneRoute
	must(f.t, json.Unmarshal(created.Result, &z))
	return z.ID
}

// fakeLookup answers route previews the way a lookup does (one step per
// path and strategy, the fixture's edge selected) and records what the
// controller forwarded. It runs in the test process only.
type fakeLookup struct {
	mu   sync.Mutex
	reqs []apiv1.RoutePreviewRequest
	host string
	// files answers signed GET listings (card W4 zone files) when set.
	files *apiv1.RouteFiles
}

func (l *fakeLookup) last(t *testing.T) apiv1.RoutePreviewRequest {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.reqs) == 0 {
		t.Fatal("the lookup got no preview")
	}
	return l.reqs[len(l.reqs)-1]
}

func (f *fixture) startLookup() *fakeLookup {
	f.t.Helper()
	l := &fakeLookup{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		l.mu.Lock()
		files := l.files
		l.mu.Unlock()
		if r.Method == http.MethodGet && files != nil && r.Header.Get(apiv1.TraceHeader) != "" {
			out := *files
			out.Dir = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(out)
			return
		}
		var req apiv1.RoutePreviewRequest
		if r.Method != http.MethodPost || r.Header.Get(apiv1.TraceHeader) == "" || apiv1.Decode(body, apiv1.SchemaRoutePreviewRequest, &req) != nil {
			http.Error(w, "not a signed preview", http.StatusBadRequest)
			return
		}
		l.mu.Lock()
		l.reqs = append(l.reqs, req)
		l.host = r.Host
		l.mu.Unlock()
		out := apiv1.RoutePreview{Schema: apiv1.SchemaRoutePreview, LookupNodeID: f.lk, GeneratedAt: time.Now().UTC(),
			SnapshotRevision: 1, DrainedNodeIDs: req.DrainedNodeIDs, Runs: []apiv1.RoutePreviewRun{}}
		for _, s := range req.Strategies {
			run := apiv1.RoutePreviewRun{Strategy: s, Totals: []apiv1.RoutePreviewTotal{}}
			for _, p := range req.Paths {
				run.Steps = append(run.Steps, apiv1.RoutePreviewStep{Path: p, Key: strings.TrimPrefix(p, "/"), Status: 307, SelectedNodeID: f.edge,
					Candidates: []apiv1.RoutePreviewCandidate{{NodeID: f.edge, SiteID: f.site, Host: "sfo-edge-01.cdn.example.test",
						State: apiv1.TargetServing, HoldsFile: true, Eligible: true, Selected: true,
						Metrics: &apiv1.RoutePreviewMetrics{Weight: 1, HashScore: "00000000000000ff"}}}})
			}
			run.Totals = append(run.Totals, apiv1.RoutePreviewTotal{NodeID: f.edge, SiteID: f.site, Host: "sfo-edge-01.cdn.example.test",
				Requests: len(req.Paths), Share: 1})
			out.Runs = append(out.Runs, run)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	}))
	f.t.Cleanup(srv.Close)
	// The lookup reports its listener, as an enrolled lookup does.
	must(f.t, f.st.Update(context.Background(), func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceNode, f.lk)
		if err != nil {
			return err
		}
		var n apiv1.NodeIdentity
		if err := json.Unmarshal(res.Data, &n); err != nil {
			return err
		}
		n.Listeners = []apiv1.NodeListener{{Kind: apiv1.NodeListenerLookupHTTP, Address: strings.TrimPrefix(srv.URL, "http://")}}
		b, _ := json.Marshal(n)
		_, err = tx.Update(apiv1.ResourceNode, f.lk, res.Revision, b, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
		return err
	}))
	return l
}

// TestZoneRoutePreview: eridian_zone_route_preview forwards the burst
// (paths repeated to count), the strategy choice and drained edges to the
// zone's lookup and trims candidate rows unless asked.
func TestZoneRoutePreview(t *testing.T) {
	f := newFixture(t)
	rd := f.connect(f.issue(f.owner, ownerPassword)) // default read-only grants
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	zone := f.newZone(ed)

	args := map[string]any{"zone_id": zone, "paths": ids("/share/web/a.jpg", "/share/web/b.jpg")}
	// No lookup has reported a listener yet.
	reason(t, rd.fail("eridian_zone_route_preview", args), apiv1.CodeUnavailable, "")
	lk := f.startLookup()

	var p apiv1.RoutePreview
	rd.call("eridian_zone_route_preview", with(with(with(args, "count", 5), "compare_all", true), "drained_node_ids", ids(f.edge)), &p)
	req := lk.last(t)
	wantPaths := ids("/share/web/a.jpg", "/share/web/b.jpg", "/share/web/a.jpg", "/share/web/b.jpg", "/share/web/a.jpg")
	if !slices.Equal(req.Paths, wantPaths) || !slices.Equal(req.Strategies, apiv1.RoutingStrategies) || !slices.Equal(req.DrainedNodeIDs, ids(f.edge)) ||
		lk.host != "sfo.cdn.example.test" {
		t.Fatalf("forwarded = %s (host %s)", jsonOf(req), lk.host)
	}
	if p.ZoneID != zone || p.LookupName != "sfo-lookup-01" || p.RouteStrategy != apiv1.StrategyLeastUtilization || len(p.Runs) != 4 ||
		len(p.Runs[0].Steps) != 5 || p.Runs[0].Steps[0].SelectedNodeID != f.edge || len(p.Runs[0].Steps[0].Candidates) != 0 ||
		p.Runs[0].Totals[0].Requests != 5 {
		t.Fatalf("preview = %s", jsonOf(p))
	}
	// One other strategy, with candidates kept.
	rd.call("eridian_zone_route_preview", with(with(args, "strategy", "consistent_hash"), "include_candidates", true), &p)
	if req = lk.last(t); !slices.Equal(req.Strategies, []apiv1.RoutingStrategy{apiv1.StrategyConsistentHash}) || len(req.Paths) != 2 {
		t.Fatalf("forwarded = %s", jsonOf(req))
	}
	if len(p.Runs) != 1 || len(p.Runs[0].Steps[1].Candidates) != 1 || p.Runs[0].Steps[1].Candidates[0].Metrics == nil {
		t.Fatalf("preview with candidates = %s", jsonOf(p))
	}
	// Two named strategies; default: the zone's own.
	rd.call("eridian_zone_route_preview", with(args, "strategies", ids("least_connections", "weighted_round_robin")), &p)
	if req = lk.last(t); len(req.Strategies) != 2 || len(p.Runs) != 2 {
		t.Fatalf("compare two = %s", jsonOf(req))
	}
	rd.call("eridian_zone_route_preview", args, &p)
	if req = lk.last(t); !slices.Equal(req.Strategies, []apiv1.RoutingStrategy{apiv1.StrategyLeastUtilization}) {
		t.Fatalf("zone strategy = %s", jsonOf(req))
	}
	calls := len(lk.reqs)

	for name, bad := range map[string]map[string]any{
		"strategy and compare_all": with(with(args, "strategy", "least_connections"), "compare_all", true),
		"strategy and strategies":  with(with(args, "strategy", "least_connections"), "strategies", ids("consistent_hash")),
		"unknown strategy":         with(args, "strategy", "random"),
		"unknown in strategies":    with(args, "strategies", ids("random")),
		"count too large":          with(args, "count", apiv1.MaxPreviewPaths+1),
		"no paths":                 {"zone_id": zone, "paths": []string{}},
		"bad path":                 with(args, "paths", ids("no-slash")),
		"drained not a node":       with(args, "drained_node_ids", ids(f.site)),
		"drained lookup":           with(args, "drained_node_ids", ids(f.lk)), // refused by the controller: not an edge
		"lookup not of the zone":   with(args, "lookup_node_id", f.edge),
		"bad zone":                 with(args, "zone_id", "nope"),
	} {
		if e := rd.fail("eridian_zone_route_preview", bad); e.Code != apiv1.CodeInvalidArgument {
			t.Errorf("%s: %+v", name, e)
		}
	}
	if len(lk.reqs) != calls {
		t.Fatalf("refused previews reached the lookup: %d -> %d", calls, len(lk.reqs))
	}
}

// TestZoneTestCombined: eridian_zone_test accepts combined failure sets
// (simulate=combined, implied by the sets) and the API's rules for them.
func TestZoneTestCombined(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	zone := f.newZone(ed)
	base := map[string]any{"zone_id": zone, "path": "/index.html", "trace_only": true}

	// Every lookup of the zone offline: lookup_unreachable without asking.
	for _, args := range []map[string]any{with(base, "offline_lookup_ids", ids(f.lk)),
		with(with(base, "offline_lookup_ids", ids(f.lk)), "simulate", "combined")} {
		var rt apiv1.RouteTest
		ed.call("eridian_zone_test", args, &rt)
		if rt.Outcome != apiv1.RouteTestLookupUnreachable || rt.Simulation == nil || rt.Simulation.Scenario != apiv1.SimCombined ||
			!slices.Equal(rt.Simulation.OfflineLookupIDs, ids(f.lk)) {
			t.Fatalf("combined lookups down = %s", jsonOf(rt))
		}
	}
	for name, bad := range map[string]map[string]any{
		"empty combined":       with(base, "simulate", "combined"),
		"sets on edge_offline": with(with(base, "simulate", "edge_offline"), "down_site_ids", ids(f.site)),
		"node_ids on combined": with(with(base, "down_site_ids", ids(f.site)), "simulate_node_ids", ids(f.edge)),
		"site list of nodes":   with(base, "down_site_ids", ids(f.edge)),
		"duplicate edge":       with(base, "offline_edge_ids", ids(f.edge, f.edge)),
		"stale not a node":     with(base, "stale_edge_ids", ids("x")),
		"unknown scenario":     with(base, "simulate", "meteor"),
		"foreign lookup":       with(base, "offline_lookup_ids", ids(f.edge)), // controller: not a lookup of the zone
	} {
		if e := ed.fail("eridian_zone_test", bad); e.Code != apiv1.CodeInvalidArgument {
			t.Errorf("%s: %+v", name, e)
		}
	}
}

// TestRolloutPreview: eridian_delivery_rollout_preview returns the
// controller's stage plan for a draft and strategy without storing
// anything; eridian_delivery_publish shows the same stage cuts.
func TestRolloutPreview(t *testing.T) {
	f := newFixture(t)
	rd := f.connect(f.issue(f.owner, ownerPassword)) // default read-only grants
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	var dv mcpdelivery.DraftView
	ed.call("eridian_delivery_draft_save", map[string]any{"name": "web", "domains": ids("cdn.example.test"), "listeners": ids("http"),
		"share_id": f.share, "site_ids": ids(f.site)}, &dv)

	args := map[string]any{"draft_id": dv.Draft.ID, "stages": []map[string]any{{"percent": 50}, {"percent": 100}},
		"bake_seconds": 120, "max_failed_nodes": 1, "disconnected": "wait"}
	var plan apiv1.RolloutPlan
	rd.call("eridian_delivery_rollout_preview", args, &plan)
	last := plan.Stages[len(plan.Stages)-1]
	if plan.Schema != apiv1.SchemaRolloutPlan || plan.DraftID != dv.Draft.ID || !plan.Valid || len(plan.Stages) != 2 ||
		plan.Stages[0].Percent != 50 || last.Percent != 100 || last.Cumulative != len(plan.Nodes) ||
		plan.Strategy.BakeSeconds != 120 || plan.Strategy.Disconnected != apiv1.DisconnectedWait ||
		plan.Strategy.StageTimeoutSeconds != apiv1.DefaultStageTimeout {
		t.Fatalf("plan = %s", jsonOf(plan))
	}
	// Defaults: one stage of 100%.
	rd.call("eridian_delivery_rollout_preview", map[string]any{"draft_id": dv.Draft.ID}, &plan)
	if len(plan.Stages) != 1 || plan.Stages[0].Percent != 100 || plan.Strategy.Disconnected != apiv1.DisconnectedSkip {
		t.Fatalf("default plan = %s", jsonOf(plan))
	}
	for name, bad := range map[string]map[string]any{
		"last stage not 100":   with(args, "stages", []map[string]any{{"percent": 50}}),
		"decreasing stages":    with(args, "stages", []map[string]any{{"percent": 60}, {"percent": 40}, {"percent": 100}}),
		"canary in two stages": with(args, "stages", []map[string]any{{"percent": 10, "node_ids": ids(f.edge)}, {"percent": 100, "node_ids": ids(f.edge)}}),
		"bad disconnected":     with(args, "disconnected", "ignore"),
		"bad draft id":         with(args, "draft_id", "svc_nope"),
	} {
		if e := rd.fail("eridian_delivery_rollout_preview", bad); e.Code != apiv1.CodeInvalidArgument {
			t.Errorf("%s: %+v", name, e)
		}
	}
	reason(t, rd.fail("eridian_delivery_rollout_preview", with(args, "draft_id", apiv1.NewID(apiv1.PrefixDraft))), apiv1.CodeNotFound, "")

	// Nothing was stored: no service, the draft is still there.
	var d apiv1.ServiceDraft
	f.owner.ok("GET", "/api/v1/drafts/"+dv.Draft.ID, nil, nil, &d)
	if st, _, _ := f.owner.do("GET", "/api/v1/services/"+dv.Draft.ServiceID, nil, nil); st != 404 || d.Revision != dv.Draft.Revision {
		t.Fatalf("preview stored something: service GET %d, draft rev %d -> %d", st, dv.Draft.Revision, d.Revision)
	}

	// Publish shows the same stage cuts and binds them.
	pub := map[string]any{"draft_id": dv.Draft.ID, "stages": []map[string]any{{"percent": 50}, {"percent": 100}}, "bake_seconds": 120}
	pv := ed.preview("eridian_delivery_publish", pub)
	var pp mcpdelivery.PublishPreview
	must(t, json.Unmarshal(pv.Preview, &pp))
	if pp.Plan.DraftID != dv.Draft.ID || len(pp.Plan.Stages) != 2 || !strings.Contains(strings.Join(pv.Impact.Summary, "\n"), "stages: 50% releases ") {
		t.Fatalf("publish preview = %+v plan %s", pv.Impact, jsonOf(pp.Plan))
	}
	var ro apiv1.ServiceRollout
	ed.confirm("eridian_delivery_publish", pub, pv, &ro)
	if len(ro.Strategy.Stages) != 2 || ro.Strategy.BakeSeconds != 120 {
		t.Fatalf("rollout = %s", jsonOf(ro))
	}
}

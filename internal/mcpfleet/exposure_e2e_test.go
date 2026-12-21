package mcpfleet_test

import (
	"encoding/json"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
)

// TestSiteExposureTool (card PD3): eridian_site_exposure previews and
// applies a site's exposure without touching the rest of the site, and
// eridian_reach_change sets a server's exposure, which eridian_reach
// reports with where it comes from.
func TestSiteExposureTool(t *testing.T) {
	f := newFixture(t)
	editor := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	reader := f.connect(f.issue("reader", "cluster.read").Token)
	res, body := f.do("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "Office LAN", Description: "HQ"}, "")
	var site apiv1.Site
	if res.StatusCode != 201 || json.Unmarshal(body, &site) != nil {
		t.Fatalf("create site: %d %s", res.StatusCode, body)
	}
	type siteChange = change[mcpfleet.SiteExposureImpact, apiv1.Site]
	args := map[string]any{"site_id": site.ID, "exposure": "internal"}
	pv := call[siteChange](t, editor, "eridian_site_exposure", args)
	if pv.Applied || pv.Confirmation == "" || pv.Impact.Current.ID != site.ID || pv.Impact.Exposure != apiv1.ExposureInternal {
		t.Fatalf("preview: %+v", pv)
	}
	ap := call[siteChange](t, editor, "eridian_site_exposure", withArg(withArg(args, "mode", "apply"), "confirmation", pv.Confirmation))
	if !ap.Applied || ap.Result == nil || ap.Result.Exposure != apiv1.ExposureInternal || ap.Result.Description != "HQ" || ap.Result.Name != "Office LAN" {
		t.Fatalf("apply: %+v", ap.Result)
	}
	if e := callErr(t, editor, "eridian_site_exposure", map[string]any{"site_id": site.ID, "exposure": "dmz"}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("bad exposure: %+v", e)
	}

	// A server's own record sets its exposure (site inheritance: control
	// TestInternalExposure); eridian_reach reports it with its source.
	n := f.enroll("edge-x1")
	got := call[mcpfleet.ReachGetResult](t, reader, "eridian_reach", map[string]any{"node_id": n.ID})
	if got.Server == nil || got.Server.Exposure != apiv1.ExposurePublic || got.Server.ExposureFrom != "default" {
		t.Fatalf("default exposure: %+v", got.Server)
	}
	set := map[string]any{"scope": "node", "id": n.ID, "exposure": "internal"}
	pr := call[change[mcpfleet.ReachImpact, apiv1.NodeReach]](t, editor, "eridian_reach_change", set)
	call[change[mcpfleet.ReachImpact, apiv1.NodeReach]](t, editor, "eridian_reach_change", withArg(withArg(set, "mode", "apply"), "confirmation", pr.Confirmation))
	got = call[mcpfleet.ReachGetResult](t, reader, "eridian_reach", map[string]any{"node_id": n.ID})
	if got.Server.Exposure != apiv1.ExposureInternal || got.Server.ExposureFrom != "node" || !got.Server.OnLAN {
		t.Fatalf("node exposure: %+v", got.Server)
	}
}

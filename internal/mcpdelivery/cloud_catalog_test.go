package mcpdelivery_test

import (
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpdelivery"
)

// TestCloudCatalogAndSettingsTools: catalog v2 browsing, cloud settings
// and account allow-lists through MCP, and the high-cost confirmation of
// eridian_cloud_provision (card CS6).
func TestCloudCatalogAndSettingsTools(t *testing.T) {
	f := newFixture(t)
	var acc apiv1.CloudAccount
	f.owner.ok("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: apiv1.CloudFake,
		Name: "Sandbox", CredentialRef: "fake-main"}, nil, &acc)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))

	var rl mcpdelivery.CloudCatalogOut
	ed.call("eridian_cloud_catalog", map[string]any{"account_id": acc.ID}, &rl)
	if rl.Regions == nil || len(rl.Regions.Regions) != 2 || !rl.Regions.Regions[0].Available {
		t.Fatalf("regions = %s", jsonOf(rl))
	}
	var rc mcpdelivery.CloudCatalogOut
	ed.call("eridian_cloud_catalog", map[string]any{"account_id": acc.ID, "region": "us-west-1", "list": "sizes", "arch": "arm64"}, &rc)
	if rc.Catalog == nil || rc.Catalog.Sizes == nil || rc.Catalog.Sizes.Total != 1 || rc.Catalog.Sizes.Items[0].ID != "arm" || rc.Catalog.Images != nil {
		t.Fatalf("region catalog = %s", jsonOf(rc))
	}
	var im mcpdelivery.CloudCatalogOut
	ed.call("eridian_cloud_catalog", map[string]any{"account_id": acc.ID, "region": "us-west-1", "image_ref": "ubuntu-24.04"}, &im)
	if im.Image == nil || im.Image.Image.ID != "ubuntu-24.04" {
		t.Fatalf("image = %s", jsonOf(im))
	}
	reason(t, ed.fail("eridian_cloud_catalog", map[string]any{"account_id": acc.ID, "region": "us-west-1", "image_ref": "ami-nope"}),
		apiv1.CodeInvalidArgument, "")
	reason(t, ed.fail("eridian_cloud_catalog", map[string]any{"account_id": acc.ID, "list": "sizes"}), apiv1.CodeInvalidArgument, "")
	var ad mcpdelivery.CloudAccountDetail
	ed.call("eridian_cloud_account", map[string]any{"account_id": acc.ID, "regions": true}, &ad)
	if ad.Regions == nil || len(ad.Regions.Regions) != 2 || ad.Catalog != nil {
		t.Fatalf("account regions = %s", jsonOf(ad))
	}

	// Settings: show without fields, change behind a confirmation.
	var show change
	ed.call("eridian_cloud_settings", nil, &show)
	var sp mcpdelivery.CloudSettingsPreview
	must(t, json.Unmarshal(show.Preview, &sp))
	if show.Applied || show.Confirmation != nil || sp.Current.HighCostThresholdUSDMicros != apiv1.DefaultHighCostThresholdUSDMicros {
		t.Fatalf("show settings = %+v %s", show, show.Preview)
	}
	sa := map[string]any{"high_cost_threshold_usd": 50}
	var saved apiv1.CloudSettings
	ed.confirm("eridian_cloud_settings", sa, ed.preview("eridian_cloud_settings", sa), &saved)
	if saved.HighCostThresholdUSDMicros != 50_000_000 || saved.Revision != 1 {
		t.Fatalf("saved = %s", jsonOf(saved))
	}
	reason(t, ed.fail("eridian_cloud_settings", map[string]any{"price_ttl_seconds": 5}), apiv1.CodeInvalidArgument, "")
	// v49: USD rates are merged; another change keeps them; "" removes one.
	ra := map[string]any{"currency_rates": map[string]any{"EUR": "1.08", "GBP": "1.27"}}
	rp := ed.preview("eridian_cloud_settings", ra)
	if !strings.Contains(strings.Join(rp.Impact.Summary, " "), "USD rates none → EUR 1.08, GBP 1.27") {
		t.Fatalf("rates preview = %+v", rp.Impact)
	}
	ed.confirm("eridian_cloud_settings", ra, rp, &saved)
	sb := map[string]any{"catalog_ttl_seconds": 900}
	ed.confirm("eridian_cloud_settings", sb, ed.preview("eridian_cloud_settings", sb), &saved)
	rd := map[string]any{"currency_rates": map[string]any{"GBP": ""}}
	rdp := ed.preview("eridian_cloud_settings", rd)
	if !strings.Contains(strings.Join(rdp.Impact.Summary, " "), "→ EUR 1.08") {
		t.Fatalf("remove preview = %+v %s", rdp.Impact, rdp.Preview)
	}
	saved = apiv1.CloudSettings{} // json.Unmarshal merges into a non-nil map
	ed.confirm("eridian_cloud_settings", rd, rdp, &saved)
	if len(saved.CurrencyRates) != 1 || saved.CurrencyRates["EUR"] != "1.08" || saved.CatalogTTLSeconds != 900 {
		t.Fatalf("rates = %s", jsonOf(saved))
	}
	reason(t, ed.fail("eridian_cloud_settings", map[string]any{"currency_rates": map[string]any{"USD": "1"}}), apiv1.CodeInvalidArgument, "")

	// A provision above the $50 threshold needs confirm_high_cost too.
	pa := map[string]any{"account_id": acc.ID, "region": "us-west-1", "image": "ubuntu-24.04", "size": "small", "network": "edge-net",
		"disk_gib": 64, "quantity": 2, "roles": ids("agent")}
	pv := ed.preview("eridian_cloud_provision", pa)
	if !strings.Contains(strings.Join(pv.Impact.Warnings, " "), "HIGH COST") {
		t.Fatalf("high-cost warning missing: %+v", pv.Impact)
	}
	reason(t, ed.fail("eridian_cloud_provision", with(pa, "confirm", pv.Confirmation.Code)), apiv1.CodeFailedPrecondition, "high_cost_unconfirmed")
	hc := with(pa, "confirm_high_cost", true)
	var p apiv1.CloudProvision
	ed.confirm("eridian_cloud_provision", hc, ed.preview("eridian_cloud_provision", hc), &p)
	if p.ID == "" || p.Estimate.MonthlyUSDMicros <= 50_000_000 {
		t.Fatalf("high-cost provision = %s", jsonOf(p))
	}

	// Allow-lists per account.
	aa := map[string]any{"account_id": acc.ID, "allowed_regions": ids("eu-*"), "allowed_sizes": ids("large")}
	var res apiv1.CloudAccount
	ed.confirm("eridian_cloud_account_settings", aa, ed.preview("eridian_cloud_account_settings", aa), &res)
	if res.Settings == nil || len(res.Settings.AllowedRegions) != 1 || res.Settings.AllowedSizes[0] != "large" {
		t.Fatalf("account settings = %s", jsonOf(res))
	}
	ed.call("eridian_cloud_catalog", map[string]any{"account_id": acc.ID}, &rl)
	for _, r := range rl.Regions.Regions {
		if r.ID == "us-west-1" && (r.Available || r.Reason != apiv1.RegionNotAllowed) {
			t.Fatalf("us-west-1 not limited: %s", jsonOf(rl))
		}
	}
	reason(t, ed.fail("eridian_cloud_account_settings", map[string]any{"account_id": acc.ID, "allowed_sizes": ids("bad size")}),
		apiv1.CodeInvalidArgument, "")
}

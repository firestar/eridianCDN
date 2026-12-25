package mcpdelivery_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpdelivery"
	"eridian/internal/mcpserver"
)

// TestBudgetProvidersOverMCP (card B7, contract v49): the five budget
// providers are in the connect tool's provider enum; a budget account's
// provision preview shows the provider's own currency and the USD rate,
// the included disk and traffic, and without a rate a confirmed call is
// refused with currency_rate_missing; the catalog carries the v49 fields.
func TestBudgetProvidersOverMCP(t *testing.T) {
	f := newFixture(t, withBudget)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))

	// Provider enum and descriptions.
	var enum []string
	var connectDesc, catalogDesc, settingsDesc string
	for _, tool := range f.reg.Tools() {
		switch tool.Name {
		case "eridian_cloud_account_connect":
			connectDesc = tool.Description
			var s struct {
				Properties map[string]struct {
					Enum []string `json:"enum"`
				} `json:"properties"`
			}
			b, _ := json.Marshal(tool.InputSchema)
			must(t, json.Unmarshal(b, &s))
			enum = s.Properties["provider"].Enum
		case "eridian_cloud_catalog":
			catalogDesc = tool.Description
		case "eridian_cloud_settings":
			settingsDesc = tool.Description
		}
	}
	for _, p := range []apiv1.CloudProvider{apiv1.CloudAWS, apiv1.CloudAzure, apiv1.CloudGCP, apiv1.CloudHetzner, apiv1.CloudDigitalOcean,
		apiv1.CloudVultr, apiv1.CloudLinode, apiv1.CloudOVH} {
		if !slices.Contains(enum, string(p)) {
			t.Errorf("provider enum %v lacks %s", enum, p)
		}
	}
	for _, want := range []string{"cloud.hetzner", "cloud.ovh", "api_token", "auth_url"} {
		if !strings.Contains(connectDesc, want) {
			t.Errorf("connect description lacks %q", want)
		}
	}
	for _, want := range []string{"included_disk_gib", "included_traffic_bytes", "native_currency", "currency_rate_missing"} {
		if !strings.Contains(catalogDesc, want) {
			t.Errorf("catalog description lacks %q", want)
		}
	}
	if !strings.Contains(settingsDesc, "currency_rates") {
		t.Error("settings description lacks currency_rates")
	}

	var acc apiv1.CloudAccount
	f.owner.ok("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: apiv1.CloudHetzner,
		Name: "Hetzner", CredentialRef: "hz-main"}, nil, &acc)
	var cat mcpdelivery.CloudCatalogOut
	ed.call("eridian_cloud_catalog", map[string]any{"account_id": acc.ID, "region": "fsn1", "list": "sizes"}, &cat)
	if cat.Catalog == nil || cat.Catalog.Sizes == nil || len(cat.Catalog.Sizes.Items) == 0 {
		t.Fatalf("catalog = %s", jsonOf(cat))
	}
	sz := cat.Catalog.Sizes.Items[0]
	if sz.IncludedDiskGiB == 0 || sz.NativeCurrency != "EUR" || sz.MonthlyNativeMicros == 0 || !sz.CurrencyRateMissing {
		t.Fatalf("size without a rate = %s", jsonOf(sz))
	}

	pa := map[string]any{"account_id": acc.ID, "region": "fsn1", "image": "ubuntu-24.04", "size": "cx22", "network": "public",
		"disk_gib": 10, "quantity": 1, "roles": ids("edge")}
	pv := ed.preview("eridian_cloud_provision", pa)
	sum := strings.Join(pv.Impact.Summary, "\n")
	for _, want := range []string{"EUR per month in total (no USD rate set", "the size includes its 40 GiB disk", "TiB of traffic per server per month"} {
		if !strings.Contains(sum, want) {
			t.Fatalf("preview without a rate lacks %q:\n%s", want, sum)
		}
	}
	reason(t, ed.fail("eridian_cloud_provision", with(pa, "confirm", pv.Confirmation.Code)), apiv1.CodeFailedPrecondition, "currency_rate_missing")

	ra := map[string]any{"currency_rates": map[string]any{"EUR": "1.10"}}
	var saved apiv1.CloudSettings
	ed.confirm("eridian_cloud_settings", ra, ed.preview("eridian_cloud_settings", ra), &saved)
	pv = ed.preview("eridian_cloud_provision", pa)
	sum = strings.Join(pv.Impact.Summary, "\n")
	if !strings.Contains(sum, "converted at 1.10 USD per EUR") || !strings.Contains(sum, "estimated $5.05 per month") {
		t.Fatalf("preview with a rate:\n%s", sum)
	}
	var p apiv1.CloudProvision
	ed.confirm("eridian_cloud_provision", pa, pv, &p)
	if p.ID == "" || p.Estimate.NativeCurrency != "EUR" || p.Estimate.CurrencyRate != "1.10" || !p.Estimate.DiskIncluded {
		t.Fatalf("provision = %s", jsonOf(p))
	}
	_ = mcpserver.GroupDelivery
}

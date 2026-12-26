package mcpdelivery

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// ratesText lists rates as "EUR 1.08, GBP 1.27" ("none" when empty).
func ratesText(r map[string]string) string {
	if len(r) == 0 {
		return "none"
	}
	var parts []string
	for _, c := range slices.Sorted(maps.Keys(r)) {
		parts = append(parts, c+" "+r[c])
	}
	return strings.Join(parts, ", ")
}

// Catalog v2 and cloud settings tools (card CS6).

// CloudCatalogIn browses an account's per-region catalog.
type CloudCatalogIn struct {
	AccountID    string  `json:"account_id" jsonschema:"cloud account ID (cacct_...)"`
	Region       string  `json:"region,omitempty" jsonschema:"region ID; omit to list every region (with opt-in regions marked unavailable)"`
	List         string  `json:"list,omitempty" jsonschema:"sizes, images or networks; omit for the first page of each"`
	Query        string  `json:"q,omitempty" jsonschema:"words that must all occur in the ID or name (e.g. \"g5\", \"ubuntu 24.04\")"`
	Arch         string  `json:"arch,omitempty" jsonschema:"amd64 or arm64"`
	OS           string  `json:"os,omitempty" jsonschema:"linux or windows"`
	Family       string  `json:"family,omitempty" jsonschema:"size family/series (e.g. t3, Dsv5, n2) or image family (e.g. debian-12, windows-2025-core)"`
	Source       string  `json:"source,omitempty" jsonschema:"images only: official, account, shared or specific"`
	GPU          *bool   `json:"gpu,omitempty" jsonschema:"sizes only: true for GPU/accelerated sizes, false to exclude them"`
	VCPUMin      int     `json:"vcpu_min,omitempty"`
	VCPUMax      int     `json:"vcpu_max,omitempty"`
	MemoryMinGiB float64 `json:"memory_min_gib,omitempty"`
	MemoryMaxGiB float64 `json:"memory_max_gib,omitempty"`
	PriceMaxUSD  float64 `json:"price_max_usd,omitempty" jsonschema:"monthly list price cap in USD (sizes whose price is still loading are kept)"`
	ImageRef     string  `json:"image_ref,omitempty" jsonschema:"validate a specific image (AMI ID, Azure URN or resource ID, GCP self-link) in region instead of listing"`
	Cursor       string  `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page (same filters, list set)"`
	Limit        int     `json:"limit,omitempty" jsonschema:"page size 1-500 (default 100)"`
}

// CloudCatalogOut is a region list, a region catalog page or a resolved image.
type CloudCatalogOut struct {
	Regions *apiv1.CloudRegionList    `json:"regions,omitempty"`
	Catalog *apiv1.CloudRegionCatalog `json:"catalog,omitempty"`
	Image   *apiv1.CloudImageResult   `json:"image,omitempty"`
	Note    string                    `json:"note,omitempty"`
}

// CloudSettingsIn changes the controller-wide cloud settings; omitted
// fields keep their value.
type CloudSettingsIn struct {
	HighCostThresholdUSD *float64 `json:"high_cost_threshold_usd,omitempty" jsonschema:"monthly estimate (USD) above which provisioning needs an extra explicit confirmation; 0 = always"`
	CatalogTTLSeconds    int      `json:"catalog_ttl_seconds,omitempty" jsonschema:"how long region lists and region catalogs are cached (60-86400)"`
	PriceTTLSeconds      int      `json:"price_ttl_seconds,omitempty" jsonschema:"how long region prices are cached (600-604800)"`
	ExpectedRevision     uint64   `json:"expected_revision,omitempty" jsonschema:"fail unless the settings are still at this revision"`
	// CurrencyRates (v49) sets the USD value of one unit of a provider's
	// billing currency; merged into the stored rates, "" removes one.
	CurrencyRates map[string]string `json:"currency_rates,omitempty" jsonschema:"USD per unit of each non-USD billing currency, for example {\"EUR\": \"1.08\"} (decimal, up to 6 digits after the point); merged into the stored rates; an empty string removes a currency. Providers billing in a currency without a rate cannot provision."`
	Confirm       string            `json:"confirm,omitempty"`
}

// CloudSettingsPreview is the change.
type CloudSettingsPreview struct {
	Current apiv1.CloudSettings `json:"current"`
	Next    apiv1.CloudSettings `json:"next"`
}

// CloudAccountSettingsIn replaces an account's allow-lists.
type CloudAccountSettingsIn struct {
	AccountID        string   `json:"account_id" jsonschema:"cloud account ID (cacct_...)"`
	AllowedRegions   []string `json:"allowed_regions" jsonschema:"regions the account may use: names or patterns with * (eu-*); empty = every region"`
	AllowedSizes     []string `json:"allowed_sizes" jsonschema:"instance types the account may use: names or patterns with * (t3.*, Standard_D*_v5); empty = every size"`
	ExpectedRevision uint64   `json:"expected_revision,omitempty" jsonschema:"fail unless the account is still at this revision"`
	Confirm          string   `json:"confirm,omitempty"`
}

// CloudAccountSettingsPreview is the change.
type CloudAccountSettingsPreview struct {
	Account apiv1.CloudAccount         `json:"account"`
	Next    apiv1.CloudAccountSettings `json:"next"`
}

func (in CloudCatalogIn) query() (apiv1.CloudCatalogQuery, error) {
	v := url.Values{}
	set := func(k, s string) {
		if s != "" {
			v.Set(k, s)
		}
	}
	num := func(k string, x float64) {
		if x != 0 {
			v.Set(k, strconv.FormatFloat(x, 'f', -1, 64))
		}
	}
	set("list", in.List)
	set("q", in.Query)
	set("arch", in.Arch)
	set("os", in.OS)
	set("family", in.Family)
	set("source", in.Source)
	if in.GPU != nil {
		v.Set("gpu", strconv.FormatBool(*in.GPU))
	}
	num("vcpu_min", float64(in.VCPUMin))
	num("vcpu_max", float64(in.VCPUMax))
	num("memory_min_gib", in.MemoryMinGiB)
	num("memory_max_gib", in.MemoryMaxGiB)
	num("price_max_usd", in.PriceMaxUSD)
	num("limit", float64(in.Limit))
	set("cursor", in.Cursor)
	return apiv1.ParseCloudCatalogQuery(v)
}

func (m *module) cloudCatalog(r *mcpserver.Registry) {
	g := mcpserver.GroupDelivery
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_catalog", Title: "Browse a cloud account's catalog", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "Catalog v2: without region, list every region the account sees (opt-in regions it has not enabled and regions outside " +
			"its allow-list are listed unavailable with the reason). With region, one page of that region's sizes (every type, GPU and large " +
			"ones included, sorted by monthly list price; price_state loading until prices are known), images (curated official families, " +
			"the account's own and shared images; disabled ones carry the reason, e.g. no_package) and networks, filtered server-side. " +
			"With image_ref, validate a specific image ID in the region. Budget providers (v49: Hetzner Cloud, DigitalOcean, Vultr, Akamai " +
			"Linode, OVHcloud) offer Linux images only; their sizes carry included_disk_gib (the boot disk comes with the size: disk_gib " +
			"follows it, no disk cost), included_traffic_bytes when the provider lists it (absent = unknown, never zero) and, when the " +
			"provider bills in another currency (Hetzner Cloud and OVHcloud: EUR), native_currency and monthly_native_micros next to USD at " +
			"the cloud settings rate (currency_rate_missing when no rate is set)."},
		func(ctx context.Context, c *mcpserver.Call, in CloudCatalogIn) (CloudCatalogOut, error) {
			var out CloudCatalogOut
			if err := validID(in.AccountID, apiv1.PrefixCloudAccount, "account_id"); err != nil {
				return out, err
			}
			base := "/api/v1/cloud-accounts/" + esc(in.AccountID) + "/catalog/regions"
			if in.Region == "" {
				if in.ImageRef != "" || in.List != "" || in.Cursor != "" {
					return out, apiv1.NewError(apiv1.CodeInvalidArgument, "region is required with list, cursor or image_ref").WithField("region")
				}
				out.Regions = &apiv1.CloudRegionList{}
				if err := get(ctx, c, base, nil, out.Regions); err != nil {
					return CloudCatalogOut{}, err
				}
				out.Note = "Pick an available region, then call again with region to see its sizes, images and networks."
				return out, nil
			}
			if in.ImageRef != "" {
				out.Image = &apiv1.CloudImageResult{}
				if err := get(ctx, c, base+"/"+esc(in.Region)+"/image", url.Values{"ref": {in.ImageRef}}, out.Image); err != nil {
					return CloudCatalogOut{}, err
				}
				return out, nil
			}
			q, err := in.query()
			if err != nil {
				return out, err
			}
			out.Catalog = &apiv1.CloudRegionCatalog{}
			if err := get(ctx, c, base+"/"+esc(in.Region), q.Values(), out.Catalog); err != nil {
				return CloudCatalogOut{}, err
			}
			if out.Catalog.Prices == apiv1.PriceLoading {
				out.Note = "Prices are still loading: sizes show price_state loading; estimates need a known price, so retry in a few seconds."
			}
			return out, nil
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_settings", Title: "Cloud settings", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "Show or change the controller-wide cloud settings: the high-cost threshold (provisions estimated above it need an extra " +
			"explicit confirmation, default $1,000/month), the catalog and price cache TTLs, and currency_rates: the USD value of one unit of " +
			"each non-USD billing currency (EUR for Hetzner Cloud and OVHcloud; no outside rate service is used; without a rate such a " +
			"provider shows its own prices and cannot provision; a changed rate needs reviewed estimates confirmed again). With no fields, " +
			"returns the current settings without changing anything (eridian_cloud_accounts shows them too, with cluster.read only); with " +
			"fields, returns the change and a confirmation code first; call again with confirm=<code>.",
		Schema: schemas(confirmSchema)}, m.cloudSettings)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_account_settings", Title: "Cloud account allow-lists", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "Replace a cloud account's optional allow-lists: allowed_regions and allowed_sizes (names or patterns with *; empty lists " +
			"remove the limit; by default an account offers every region its provider has). Regions outside the list show as unavailable " +
			"and sizes outside it are not offered or provisioned. These are the only allow-lists and need no keys: lists once kept in " +
			"credentials (AWS instance_types/regions, Azure vm_sizes/locations, GCP machine_types/zones) are never read; size lists were " +
			"moved here once and region lists copied by older controllers were cleared once (the account's legacy_allow_lists records it). Returns the " +
			"change and a confirmation code first; call again with confirm=<code>.",
		Schema: schemas(confirmSchema)}, m.cloudAccountSettings)
}

func usdMicros(x float64) (int64, error) {
	if x < 0 || x > 1e9 || math.IsNaN(x) {
		return 0, apiv1.NewError(apiv1.CodeInvalidArgument, "high_cost_threshold_usd must be 0 to 1,000,000,000").WithField("high_cost_threshold_usd")
	}
	return int64(math.Round(x * 1e6)), nil
}

func (m *module) cloudSettings(ctx context.Context, c *mcpserver.Call, in CloudSettingsIn) (Change[CloudSettingsPreview, apiv1.CloudSettings], error) {
	type out = Change[CloudSettingsPreview, apiv1.CloudSettings]
	var cur apiv1.CloudSettings
	if err := get(ctx, c, "/api/v1/cloud-settings", nil, &cur); err != nil {
		return out{}, err
	}
	if in.ExpectedRevision != 0 {
		if err := expect(apiv1.ResourceCloudSettings, apiv1.CloudSettingsID, in.ExpectedRevision, cur.Revision); err != nil {
			return out{}, err
		}
	}
	next := cur
	if in.HighCostThresholdUSD != nil {
		v, err := usdMicros(*in.HighCostThresholdUSD)
		if err != nil {
			return out{}, err
		}
		next.HighCostThresholdUSDMicros = v
	}
	if in.CatalogTTLSeconds != 0 {
		next.CatalogTTLSeconds = in.CatalogTTLSeconds
	}
	if in.PriceTTLSeconds != 0 {
		next.PriceTTLSeconds = in.PriceTTLSeconds
	}
	// v49: currency rates are merged; "" removes a currency's rate.
	if len(in.CurrencyRates) > 0 {
		rates := maps.Clone(cur.CurrencyRates)
		if rates == nil {
			rates = map[string]string{}
		}
		for c, v := range in.CurrencyRates {
			if v = strings.TrimSpace(v); v == "" {
				delete(rates, c)
			} else {
				rates[c] = v
			}
		}
		next.CurrencyRates = rates
	}
	next.Schema, next.UpdatedAt, next.UpdatedBy = apiv1.SchemaCloudSettings, nil, ""
	if err := next.Validate(); err != nil {
		return out{}, err
	}
	pv := CloudSettingsPreview{Current: cur, Next: next}
	unchanged := next.HighCostThresholdUSDMicros == cur.HighCostThresholdUSDMicros && next.CatalogTTLSeconds == cur.CatalogTTLSeconds &&
		next.PriceTTLSeconds == cur.PriceTTLSeconds && maps.Equal(next.CurrencyRates, cur.CurrencyRates)
	if unchanged {
		return out{Applied: false, Preview: pv, Impact: Impact{Action: "show cloud settings",
			Summary: []string{fmt.Sprintf("high-cost threshold %s/month; catalog cache %ds; price cache %ds; USD rates %s (revision %d)",
				usd(cur.HighCostThresholdUSDMicros), cur.CatalogTTLSeconds, cur.PriceTTLSeconds, ratesText(cur.CurrencyRates), cur.Revision)}}}, nil
	}
	imp := Impact{Action: "change cloud settings", Summary: []string{
		fmt.Sprintf("high-cost threshold %s → %s per month", usd(cur.HighCostThresholdUSDMicros), usd(next.HighCostThresholdUSDMicros)),
		fmt.Sprintf("catalog cache %ds → %ds; price cache %ds → %ds", cur.CatalogTTLSeconds, next.CatalogTTLSeconds, cur.PriceTTLSeconds, next.PriceTTLSeconds)}}
	if !maps.Equal(next.CurrencyRates, cur.CurrencyRates) {
		imp.Summary = append(imp.Summary, fmt.Sprintf("USD rates %s → %s", ratesText(cur.CurrencyRates), ratesText(next.CurrencyRates)))
		imp.Warnings = append(imp.Warnings, "changed rates apply to estimates at once; reviewed estimates in those currencies must be confirmed again")
	}
	if next.HighCostThresholdUSDMicros > cur.HighCostThresholdUSDMicros {
		imp.Warnings = append(imp.Warnings, "raising the threshold lets larger provisions through with a single cost confirmation")
	}
	return run(ctx, m, c, in.Confirm, plan[CloudSettingsPreview, apiv1.CloudSettings]{impact: imp, preview: pv,
		bind: []any{cur.Revision, next.HighCostThresholdUSDMicros, next.CatalogTTLSeconds, next.PriceTTLSeconds, ratesText(next.CurrencyRates)},
		apply: func(ctx context.Context, _ string) (apiv1.CloudSettings, error) {
			var res apiv1.CloudSettings
			err := send(ctx, c, http.MethodPut, "/api/v1/cloud-settings", cur.Revision, next, &res)
			return res, err
		}})
}

func (m *module) cloudAccountSettings(ctx context.Context, c *mcpserver.Call, in CloudAccountSettingsIn) (Change[CloudAccountSettingsPreview, apiv1.CloudAccount], error) {
	type out = Change[CloudAccountSettingsPreview, apiv1.CloudAccount]
	if err := validID(in.AccountID, apiv1.PrefixCloudAccount, "account_id"); err != nil {
		return out{}, err
	}
	p := "/api/v1/cloud-accounts/" + esc(in.AccountID)
	var pv CloudAccountSettingsPreview
	if err := get(ctx, c, p, nil, &pv.Account); err != nil {
		return out{}, err
	}
	a := pv.Account
	if err := expect(apiv1.ResourceCloudAccount, a.ID, in.ExpectedRevision, a.Revision); err != nil {
		return out{}, err
	}
	pv.Next = apiv1.CloudAccountSettings{Schema: apiv1.SchemaCloudAccountSettings, AllowedRegions: in.AllowedRegions, AllowedSizes: in.AllowedSizes}
	if err := pv.Next.Validate(); err != nil {
		return out{}, err
	}
	list := func(l []string) string {
		if len(l) == 0 {
			return "all"
		}
		return strings.Join(l, ", ")
	}
	var cur apiv1.CloudAccountSettings
	if a.Settings != nil {
		cur = *a.Settings
	}
	imp := Impact{Action: "set allow-lists of cloud account " + a.ID + " (" + a.Name + ")", Summary: []string{
		"regions: " + list(cur.AllowedRegions) + " → " + list(in.AllowedRegions),
		"sizes: " + list(cur.AllowedSizes) + " → " + list(in.AllowedSizes)}}
	if l := a.LegacyAllowLists; l != nil {
		none := func(x []string) string { return cmp.Or(strings.Join(x, ", "), "none") }
		imp.Summary = append(imp.Summary, fmt.Sprintf("found in the credential on %s (no longer read): regions %s; sizes %s",
			l.MigratedAt.Format("2006-01-02"), none(l.Regions), none(l.Sizes)))
	}
	if len(in.AllowedRegions)+len(in.AllowedSizes) > 0 {
		imp.Warnings = append(imp.Warnings, "provisions and estimates outside the lists are refused; existing servers are not affected")
	}
	return run(ctx, m, c, in.Confirm, plan[CloudAccountSettingsPreview, apiv1.CloudAccount]{impact: imp, preview: pv,
		bind: []any{a.ID, a.Revision, in.AllowedRegions, in.AllowedSizes},
		apply: func(ctx context.Context, _ string) (apiv1.CloudAccount, error) {
			var res apiv1.CloudAccount
			err := send(ctx, c, http.MethodPut, p+"/settings", a.Revision, pv.Next, &res)
			return res, err
		}})
}

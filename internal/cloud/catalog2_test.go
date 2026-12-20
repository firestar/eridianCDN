package cloud_test

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
)

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// startRegional runs the engine with the v2 fake (sizes per region).
func (f *fixture) startRegional(sizes int) (*fake.Regional, *clock) {
	f.t.Helper()
	r := fake.NewRegional(fakeSecret, sizes)
	f.t.Cleanup(r.Close)
	r.Boot = f.boot
	f.fp = r.Provider
	clk := &clock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	o := f.opts
	o.Now, o.EstimatePriceWait = clk.now, 50*time.Millisecond
	f.svc = cloud.New(auth.Static(f.st), f.en, f.cfg, withProvider(o, r))
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { _ = f.svc.Run(ctx); close(done) }()
	var once sync.Once
	f.stop = func() { once.Do(func() { cancel(); <-done }) }
	f.t.Cleanup(f.stop)
	return r, clk
}

func query(t *testing.T, kv ...string) apiv1.CloudCatalogQuery {
	t.Helper()
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	q, err := apiv1.ParseCloudCatalogQuery(v)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// waitPrices polls until the region's prices are known.
func (f *fixture) waitPrices(id, region string) apiv1.CloudRegionCatalog {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c, err := f.svc.RegionCatalog(f.ctx, id, region, apiv1.CloudCatalogQuery{List: apiv1.CatalogSizes})
		if err != nil {
			f.t.Fatal(err)
		}
		if c.Prices == apiv1.PriceKnown {
			return c
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.t.Fatal("prices never loaded")
	return apiv1.CloudRegionCatalog{}
}

func TestRegionalCatalogPagingFiltersAndPrices(t *testing.T) {
	f := newFixture(t)
	r, _ := f.startRegional(1200)
	gate := make(chan struct{})
	r.SetRegional(func(r *fake.Regional) { r.PriceGate = gate })
	a := f.account("Regional", "fake-main")

	rl, err := f.svc.RegionList(f.ctx, a.ID)
	if err != nil || len(rl.Regions) != 3 || rl.Schema != apiv1.SchemaCloudRegionList {
		t.Fatalf("regions: %+v %v", rl, err)
	}
	last := rl.Regions[2]
	if last.ID != "ap-south-2" || last.Available || last.Reason != apiv1.RegionOptInRequired || last.Detail == "" {
		t.Fatalf("opt-in region listed as %+v", last)
	}

	// First page while prices load: every size listed, price loading.
	c, err := f.svc.RegionCatalog(f.ctx, a.ID, "us-west-1", apiv1.CloudCatalogQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if c.Prices != apiv1.PriceLoading || c.Sizes.Total != 1200 || len(c.Sizes.Items) != apiv1.DefaultCatalogLimit || c.Sizes.NextCursor == "" ||
		c.Sizes.Items[0].PriceState != apiv1.PriceLoading || c.Images == nil || c.Networks == nil || len(c.Networks.Items) != 3 {
		t.Fatalf("first page: prices=%s sizes=%+v", c.Prices, c.Sizes.Total)
	}
	if !c.Facets.GPU || c.Facets.MaxVCPU != 192 || len(c.Facets.SizeFamilies) < 5 || c.Facets.Sizes != 1200 {
		t.Fatalf("facets %+v", c.Facets)
	}
	// Estimates refuse sizes without a known price.
	req := request(a.ID, 1)
	req.Image, req.Size, req.Network = "img-eridian-golden-us-west-1", "gp1.2x", "edge-net-us-west-1"
	if _, err := f.svc.Estimate(f.ctx, req); apiv1.CodeOf(err) != apiv1.CodeUnavailable || !strings.Contains(err.Error(), "loading") {
		t.Fatalf("estimate while loading: %v", err)
	}
	close(gate)
	c = f.waitPrices(a.ID, "us-west-1")

	// Paging through list=sizes with a cursor yields every size once,
	// sorted by price with unknown prices last.
	seen := map[string]bool{}
	q := query(t, "list", "sizes", "limit", "500")
	var prev int64
	unknownTail := false
	for pages := 0; ; pages++ {
		c, err := f.svc.RegionCatalog(f.ctx, a.ID, "us-west-1", q)
		if err != nil {
			t.Fatal(err)
		}
		if c.Images != nil || c.Networks != nil {
			t.Fatal("list=sizes returned other lists")
		}
		for _, z := range c.Sizes.Items {
			if seen[z.ID] {
				t.Fatalf("size %s twice", z.ID)
			}
			seen[z.ID] = true
			if z.PriceState == apiv1.PriceKnown {
				if unknownTail || z.MonthlyUSDMicros < prev {
					t.Fatalf("not sorted by price at %s", z.ID)
				}
				prev = z.MonthlyUSDMicros
			} else {
				if z.PriceState != apiv1.PriceUnavailable {
					t.Fatalf("%s price state %s", z.ID, z.PriceState)
				}
				unknownTail = true
			}
		}
		if c.Sizes.NextCursor == "" {
			if pages != 2 {
				t.Fatalf("pages %d", pages+1)
			}
			break
		}
		q.Cursor = c.Sizes.NextCursor
	}
	if len(seen) != 1200 || !unknownTail {
		t.Fatalf("paged %d sizes, unknown tail %v", len(seen), unknownTail)
	}
	// A cursor issued for other filters is refused.
	bad := query(t, "list", "sizes", "arch", "arm64")
	bad.Cursor = c.Sizes.NextCursor
	if _, err := f.svc.RegionCatalog(f.ctx, a.ID, "us-west-1", bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("foreign cursor: %v", err)
	}

	// Server-side filters.
	for name, tc := range map[string]struct {
		q  apiv1.CloudCatalogQuery
		ok func(apiv1.CloudSize) bool
	}{
		"gpu":    {query(t, "list", "sizes", "gpu", "true", "limit", "500"), func(z apiv1.CloudSize) bool { return z.GPUs > 0 && z.Accelerated }},
		"arch":   {query(t, "list", "sizes", "arch", "arm64", "limit", "500"), func(z apiv1.CloudSize) bool { return z.Arch == "arm64" }},
		"vcpu":   {query(t, "list", "sizes", "vcpu_min", "64", "vcpu_max", "96", "limit", "500"), func(z apiv1.CloudSize) bool { return z.VCPU >= 64 && z.VCPU <= 96 }},
		"memory": {query(t, "list", "sizes", "memory_min_gib", "256", "limit", "500"), func(z apiv1.CloudSize) bool { return z.MemoryMiB >= 256*1024 }},
		"price":  {query(t, "list", "sizes", "price_max_usd", "50", "limit", "500"), func(z apiv1.CloudSize) bool { return z.MonthlyUSDMicros <= 50_000_000 }},
		"family": {query(t, "list", "sizes", "family", "mem2", "limit", "500"), func(z apiv1.CloudSize) bool { return z.Family == "mem2" }},
		"q":      {query(t, "list", "sizes", "q", "cpu3", "limit", "500"), func(z apiv1.CloudSize) bool { return strings.Contains(z.ID, "cpu3") }},
	} {
		c, err := f.svc.RegionCatalog(f.ctx, a.ID, "us-west-1", tc.q)
		if err != nil {
			t.Fatal(name, err)
		}
		if c.Sizes.Total == 0 || c.Sizes.Total == 1200 {
			t.Errorf("%s: %d matches", name, c.Sizes.Total)
		}
		for _, z := range c.Sizes.Items {
			if !tc.ok(z) {
				t.Errorf("%s let %s through", name, z.ID)
			}
		}
	}
	// Images: every curated family; without packages the official images
	// are disabled with the reason, the eridian-image is not.
	ic, err := f.svc.RegionCatalog(f.ctx, a.ID, "us-west-1", query(t, "list", "images", "limit", "500"))
	if err != nil {
		t.Fatal(err)
	}
	fams := map[string]bool{}
	for _, im := range ic.Images.Items {
		fams[im.Family] = true
		switch {
		case im.Eridian && im.Disabled:
			t.Errorf("eridian-image %s disabled", im.ID)
		case im.Source == apiv1.ImageOfficial && (!im.Disabled || im.Reason != apiv1.ReasonNoPackage || im.Detail == ""):
			t.Errorf("official %s without package not disabled: %+v", im.ID, im)
		}
	}
	for _, want := range []string{"ubuntu-24.04", "debian-13", "rhel-10", "rocky-9", "almalinux-9", "sles-15", "opensuse-leap-15", "windows-2016-core", "windows-2025"} {
		if !fams[want] {
			t.Errorf("family %s missing", want)
		}
	}
	if !ic.Images.Items[0].Eridian {
		t.Errorf("enabled images first, got %s", ic.Images.Items[0].ID)
	}
	wq := query(t, "list", "images", "os", "windows", "q", "core")
	wc, err := f.svc.RegionCatalog(f.ctx, a.ID, "us-west-1", wq)
	if err != nil || wc.Images.Total != 4 {
		t.Fatalf("windows core images: %v %v", wc.Images, err)
	}
}

func TestRegionalCatalogCache(t *testing.T) {
	f := newFixture(t)
	r, clk := f.startRegional(50)
	a := f.account("Cache", "fake-main")
	get := func() apiv1.CloudRegionCatalog {
		c, err := f.svc.RegionCatalog(f.ctx, a.ID, "eu-central-1", apiv1.CloudCatalogQuery{})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	get()
	f.waitPrices(a.ID, "eu-central-1")
	get()
	if r.CallCount("catalog") != 1 || r.CallCount("regions") != 1 || r.CallCount("prices") != 1 {
		t.Fatalf("calls catalog=%d regions=%d prices=%d", r.CallCount("catalog"), r.CallCount("regions"), r.CallCount("prices"))
	}
	// Past the 10-minute catalog TTL: the catalog reloads, prices do not.
	clk.add(11 * time.Minute)
	get()
	if r.CallCount("catalog") != 2 || r.CallCount("regions") != 2 || r.CallCount("prices") != 1 {
		t.Fatalf("after catalog ttl: catalog=%d regions=%d prices=%d", r.CallCount("catalog"), r.CallCount("regions"), r.CallCount("prices"))
	}
	// Past the 24-hour price TTL: stale prices stay shown while they reload.
	r.SetRegionPrice("eu-central-1", "gp1.1x", 1_234_000)
	clk.add(25 * time.Hour)
	if c := get(); c.Prices != apiv1.PriceKnown {
		t.Fatalf("stale prices hidden during reload: %s", c.Prices)
	}
	deadline := time.Now().Add(5 * time.Second)
	for r.CallCount("prices") < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	found := false
	for time.Now().Before(deadline) && !found {
		c, _ := f.svc.RegionCatalog(f.ctx, a.ID, "eu-central-1", query(t, "list", "sizes", "q", "gp1.1x"))
		found = len(c.Sizes.Items) == 1 && c.Sizes.Items[0].MonthlyUSDMicros == 1_234_000
		time.Sleep(5 * time.Millisecond)
	}
	if !found {
		t.Fatal("reloaded price not shown")
	}
	// TTLs are controller settings.
	set, err := f.svc.CloudSettings(f.ctx)
	if err != nil || set.Revision != 0 || set.CatalogTTLSeconds != 600 {
		t.Fatalf("default settings %+v %v", set, err)
	}
	set.CatalogTTLSeconds = 3600
	if _, err := f.svc.PutCloudSettings(f.ctx, f.owner, 0, set); err != nil {
		t.Fatal(err)
	}
	n := r.CallCount("catalog")
	clk.add(30 * time.Minute)
	get()
	if r.CallCount("catalog") != n { // 30 minutes old: still fresh under a 1-hour TTL
		t.Fatalf("1-hour catalog TTL not applied: calls %d", r.CallCount("catalog"))
	}
	clk.add(31 * time.Minute)
	get()
	if r.CallCount("catalog") != n+1 {
		t.Fatalf("catalog not reloaded after 1 hour: calls %d", r.CallCount("catalog"))
	}
	// Price failures are reported and the region stays usable.
	r.SetRegional(func(r *fake.Regional) { r.PricesErr = apiv1.NewError(apiv1.CodeUnavailable, "pricing API down") })
	f.svc.InvalidateCatalog(a.ID)
	deadline = time.Now().Add(5 * time.Second)
	var c apiv1.CloudRegionCatalog
	for time.Now().Before(deadline) {
		if c = get(); c.Prices == apiv1.PriceUnavailable {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if c.Prices != apiv1.PriceUnavailable || !strings.Contains(c.PricesError, "pricing API down") || c.Sizes.Items[0].PriceState != apiv1.PriceUnavailable {
		t.Fatalf("price failure: %s %q", c.Prices, c.PricesError)
	}
}

func TestRegionalOptInAllowListsAndTypedImages(t *testing.T) {
	f := newFixture(t)
	f.cfg.Packages = []config.CloudPackage{{OS: "linux", Arch: "amd64", URL: "https://pkg.example.test/eridian_amd64.deb", SHA256: strings.Repeat("a", 64)}}
	f.startRegional(100)
	a := f.account("Allow", "fake-main")

	if _, err := f.svc.RegionCatalog(f.ctx, a.ID, "ap-south-2", apiv1.CloudCatalogQuery{}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition ||
		err.(*apiv1.Error).Details["region_reason"] != apiv1.RegionOptInRequired {
		t.Fatalf("opt-in region catalog: %v", err)
	}
	req := request(a.ID, 1)
	req.Region, req.Image, req.Size, req.Network = "ap-south-2", "x", "gp1.2x", "edge-net"
	if _, err := f.svc.Estimate(f.ctx, req); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || err.(*apiv1.Error).Field != "region" {
		t.Fatalf("opt-in region estimate: %v", err)
	}
	if _, err := f.svc.RegionCatalog(f.ctx, a.ID, "mars-1", apiv1.CloudCatalogQuery{}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("unknown region: %v", err)
	}

	// With a deb amd64 package, deb amd64 images are enabled; rpm and arm64 stay disabled.
	ic, err := f.svc.RegionCatalog(f.ctx, a.ID, "eu-central-1", query(t, "list", "images", "limit", "500"))
	if err != nil {
		t.Fatal(err)
	}
	for _, im := range ic.Images.Items {
		want := im.Eridian || (im.OS == "linux" && im.Arch == "amd64" && im.PackageFormat == "deb")
		if im.Disabled == want {
			t.Errorf("%s disabled=%v (%s %s %s)", im.ID, im.Disabled, im.OS, im.Arch, im.PackageFormat)
		}
	}

	// Allow-lists need If-Match, then limit regions and sizes.
	set := apiv1.CloudAccountSettings{Schema: apiv1.SchemaCloudAccountSettings, AllowedRegions: []string{"eu-*"}, AllowedSizes: []string{"gp1.*", "gp1.*", " mem1.8x "}}
	if _, err := f.svc.PutAccountSettings(f.ctx, f.owner, a.ID, 0, set); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("settings without If-Match: %v", err)
	}
	a, err = f.svc.PutAccountSettings(f.ctx, f.owner, a.ID, a.Revision, set)
	if err != nil || a.Settings == nil || len(a.Settings.AllowedSizes) != 2 {
		t.Fatalf("settings: %+v %v", a.Settings, err)
	}
	rl, _ := f.svc.RegionList(f.ctx, a.ID)
	for _, r := range rl.Regions {
		if r.ID == "us-west-1" && (r.Available || r.Reason != apiv1.RegionNotAllowed) {
			t.Fatalf("us-west-1 not limited: %+v", r)
		}
	}
	c, err := f.svc.RegionCatalog(f.ctx, a.ID, "eu-central-1", query(t, "list", "sizes", "limit", "500"))
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range c.Sizes.Items {
		if !strings.HasPrefix(z.Type, "gp1.") && z.Type != "mem1.8x" {
			t.Fatalf("size %s outside allow-list", z.ID)
		}
	}
	if c.Sizes.Total == 0 {
		t.Fatal("allow-list hid everything")
	}
	f.waitPrices(a.ID, "eu-central-1")
	req = request(a.ID, 1)
	req.Region, req.Image, req.Size, req.Network = "eu-central-1", "img-eridian-golden-eu-central-1", "cpu1.2x", "edge-net-eu-central-1"
	if _, err := f.svc.Estimate(f.ctx, req); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || err.(*apiv1.Error).Field != "size" {
		t.Fatalf("size outside allow-list: %v", err)
	}
	req.Region = "us-west-1"
	if _, err := f.svc.Estimate(f.ctx, req); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || err.(*apiv1.Error).Field != "region" {
		t.Fatalf("region outside allow-list: %v", err)
	}

	// Typed images resolve through the provider; unknown ones are refused on the image field.
	req.Region, req.Size = "eu-central-1", "gp1.2x"
	req.Image = "projects/acme/global/images/edge-golden"
	if res, err := f.svc.ResolveImage(f.ctx, a.ID, "eu-central-1", req.Image); err != nil || res.Image.Source != apiv1.ImageSpecific || res.Image.Disabled {
		t.Fatalf("resolve: %+v %v", res, err)
	}
	if _, err := f.svc.Estimate(f.ctx, req); err != nil {
		t.Fatalf("estimate typed image: %v", err)
	}
	if _, err := f.svc.ResolveImage(f.ctx, a.ID, "eu-central-1", "nope-123"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || err.(*apiv1.Error).Field != "image" {
		t.Fatalf("unknown typed image: %v", err)
	}
	// Removing the limits restores everything.
	if a, err = f.svc.PutAccountSettings(f.ctx, f.owner, a.ID, a.Revision, apiv1.CloudAccountSettings{}); err != nil || a.Settings != nil {
		t.Fatalf("clear settings: %+v %v", a.Settings, err)
	}
	f.assertNoSecrets()
}

func TestHighCostConfirmation(t *testing.T) {
	f := newFixture(t)
	f.startRegional(200)
	a := f.account("Cost", "fake-main")
	f.waitPrices(a.ID, "us-west-1")
	big := request(a.ID, 20)
	big.Image, big.Size, big.Network = "img-eridian-golden-us-west-1", "gpu1.192x", "edge-net-us-west-1"
	est, err := f.svc.Estimate(f.ctx, big)
	if err != nil {
		t.Fatal(err)
	}
	if !est.HighCost || est.HighCostThresholdUSDMicros != apiv1.DefaultHighCostThresholdUSDMicros || est.MonthlyUSDMicros <= est.HighCostThresholdUSDMicros {
		t.Fatalf("estimate %+v", est)
	}
	big.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	if _, _, err := f.svc.CreateProvision(f.ctx, f.owner, big); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition ||
		err.(*apiv1.Error).Details["reason"] != "high_cost_unconfirmed" || err.(*apiv1.Error).Field != "confirm_high_cost" {
		t.Fatalf("unconfirmed high cost: %v", err)
	}
	if f.fp.Live() != 0 {
		t.Fatal("instances created without confirmation")
	}
	big.ConfirmHighCost, big.IdempotencyKey = true, "cost-1"
	p, created, err := f.svc.CreateProvision(f.ctx, f.owner, big)
	if err != nil || !created || p.Estimate.MonthlyUSDMicros != est.MonthlyUSDMicros {
		t.Fatalf("confirmed: %v", err)
	}
	// Replaying with the same key returns it (confirm_high_cost is not part of the request hash).
	big.ConfirmHighCost = false
	if again, created, err := f.svc.CreateProvision(f.ctx, f.owner, big); err != nil || created || again.ID != p.ID {
		t.Fatalf("replay: %v", err)
	}
	f.cancel(p.ID)

	// The threshold is a controller setting: 0 makes every request high-cost.
	set, _ := f.svc.CloudSettings(f.ctx)
	set.HighCostThresholdUSDMicros = 0
	saved, err := f.svc.PutCloudSettings(f.ctx, f.owner, 0, set)
	if err != nil || saved.Revision != 1 || saved.UpdatedBy != f.owner.ID {
		t.Fatalf("save threshold: %+v %v", saved, err)
	}
	if _, err := f.svc.PutCloudSettings(f.ctx, f.owner, 0, set); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("second save without If-Match: %v", err)
	}
	bad := saved
	bad.PriceTTLSeconds = 1
	if _, err := f.svc.PutCloudSettings(f.ctx, f.owner, saved.Revision, bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("invalid ttl: %v", err)
	}
	small := request(a.ID, 1)
	small.Image, small.Size, small.Network = "img-eridian-golden-us-west-1", "gp1.1x", "edge-net-us-west-1"
	if est, err := f.svc.Estimate(f.ctx, small); err != nil || !est.HighCost || est.HighCostThresholdUSDMicros != 0 {
		t.Fatalf("zero threshold: %+v %v", est, err)
	}
	if len(f.events("")) == 0 {
		t.Fatal("no audit events")
	}
}

// TestRegionalV1Compatibility: the v1 catalog keeps working for an adapter
// with catalog v2, and v1-only adapters are served through the fallback.
func TestRegionalV1Compatibility(t *testing.T) {
	f := newFixture(t)
	f.startRegional(30)
	a := f.account("V1", "fake-main")
	c, err := f.svc.Catalog(f.ctx, a.ID)
	if err != nil || c.Schema != apiv1.SchemaCloudCatalog || len(c.Regions) != 2 || len(c.Sizes) == 0 || len(c.Images) == 0 {
		t.Fatalf("v1 catalog from a v2 adapter: regions=%d sizes=%d %v", len(c.Regions), len(c.Sizes), err)
	}

	g := newFixture(t)
	g.start() // fake.New: v1 only
	b := g.account("Fallback", "fake-main")
	rl, err := g.svc.RegionList(g.ctx, b.ID)
	if err != nil || len(rl.Regions) != 2 || !rl.Regions[0].Available {
		t.Fatalf("fallback regions %+v %v", rl, err)
	}
	rc, err := g.svc.RegionCatalog(g.ctx, b.ID, "eu-central-1", apiv1.CloudCatalogQuery{})
	if err != nil || rc.Prices != apiv1.PriceKnown || rc.Sizes.Total != 2 || rc.Images.Total != 1 || rc.Networks.Total != 1 {
		t.Fatalf("fallback region catalog: %+v %v", rc, err)
	}
	for _, z := range rc.Sizes.Items {
		if z.PriceState != apiv1.PriceKnown || z.MonthlyUSDMicros == 0 {
			t.Fatalf("fallback size %+v", z)
		}
	}
	// The fallback is not cached: price changes reach the estimate at once.
	est, err := g.svc.Estimate(g.ctx, request(b.ID, 1))
	if err != nil {
		t.Fatal(err)
	}
	g.fp.SetPrice("small", 40_000_000)
	est2, err := g.svc.Estimate(g.ctx, request(b.ID, 1))
	if err != nil || est2.MonthlyUSDMicros == est.MonthlyUSDMicros {
		t.Fatalf("fallback price change not seen: %v", err)
	}
}

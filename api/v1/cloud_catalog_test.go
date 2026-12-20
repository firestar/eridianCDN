package v1

import (
	"net/url"
	"testing"
	"time"
)

func sampleRegionCatalog() *CloudRegionCatalog {
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	return &CloudRegionCatalog{Schema: SchemaCloudRegionCatalog, AccountID: "cacct_0123456789abcdefghjkmnpqr0", Provider: CloudAWS,
		Region: "eu-central-1", Currency: "USD", Prices: PriceLoading,
		Disk: CloudDisk{Type: "gp3", MinGiB: 8, MaxGiB: 16384},
		Sizes: &CloudSizePage{Total: 2, NextCursor: "MS4xMjM0", Items: []CloudSize{
			{ID: "t3.small@eu-central-1/linux", Name: "t3.small · 2 vCPU · 2 GiB", Type: "t3.small", Family: "t3", VCPU: 2, MemoryMiB: 2048,
				Arch: "amd64", OS: "linux", MonthlyUSDMicros: 17_520_000, PriceState: PriceKnown, Regions: []string{"eu-central-1"}},
			{ID: "g5.xlarge@eu-central-1/linux", Name: "g5.xlarge · 4 vCPU · 16 GiB", Type: "g5.xlarge", Family: "g5", VCPU: 4, MemoryMiB: 16384,
				Arch: "amd64", OS: "linux", GPUs: 1, GPUModel: "NVIDIA A10G", Accelerated: true, PriceState: PriceLoading},
		}},
		Images: &CloudOptionPage{Total: 2, Items: []CloudOption{
			{ID: "ami-0123", Name: "Ubuntu 24.04 LTS", OS: "linux", Arch: "arm64", Family: "ubuntu-24.04", Source: ImageOfficial,
				PackageFormat: "deb", Publisher: "Canonical", Version: "20261201"},
			{ID: "ami-0456", Name: "Windows Server 2025 Core", OS: "windows", Arch: "amd64", Family: "windows-2025-core", Source: ImageOfficial,
				PackageFormat: "msi", Disabled: true, Reason: ReasonNoPackage, Detail: "no windows amd64 msi first-boot package is configured"},
		}},
		Networks: &CloudOptionPage{Total: 1, Items: []CloudOption{{ID: "subnet-1", Name: "edge-a (10.0.1.0/24)"}}},
		Facets: CloudCatalogFacets{SizeFamilies: []string{"g5", "t3"}, ImageFamilies: []string{"ubuntu-24.04", "windows-2025-core"},
			Archs: []string{"amd64", "arm64"}, OS: []string{"linux", "windows"}, MaxVCPU: 4, MaxMemoryMiB: 16384, GPU: true, Sizes: 2, Images: 2, Networks: 1},
		FetchedAt: at}
}

func TestCloudCatalogGoldens(t *testing.T) {
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	checkGolden(t, "cloud_region_list.json", SchemaCloudRegionList, &CloudRegionList{Schema: SchemaCloudRegionList,
		AccountID: "cacct_0123456789abcdefghjkmnpqr0", Provider: CloudAWS, FetchedAt: at, Regions: []CloudRegionInfo{
			{ID: "eu-central-1", Name: "Europe (Frankfurt)", Geography: "Europe", Available: true},
			{ID: "af-south-1", Name: "Africa (Cape Town)", Geography: "Africa", Reason: RegionOptInRequired, Detail: "enable the region in the AWS account first"},
		}}, func() any { return &CloudRegionList{} })
	checkGolden(t, "cloud_region_catalog.json", SchemaCloudRegionCatalog, sampleRegionCatalog(), func() any { return &CloudRegionCatalog{} })
	set := DefaultCloudSettings()
	set.Revision, set.UpdatedAt, set.UpdatedBy = 2, &at, "usr_0123456789abcdefghjkmnpqr0"
	checkGolden(t, "cloud_settings.json", SchemaCloudSettings, &set, func() any { return &CloudSettings{} })
	checkGolden(t, "cloud_account_settings.json", SchemaCloudAccountSettings, &CloudAccountSettings{Schema: SchemaCloudAccountSettings,
		AllowedRegions: []string{"eu-*"}, AllowedSizes: []string{"g5.*", "t3.*"}}, func() any { return &CloudAccountSettings{} })
}

func TestCloudCatalogQuery(t *testing.T) {
	v := url.Values{"list": {"sizes"}, "q": {"T3 small"}, "arch": {"AMD64"}, "gpu": {"false"}, "vcpu_min": {"2"}, "vcpu_max": {"8"},
		"memory_min_gib": {"0.5"}, "memory_max_gib": {"32"}, "price_max_usd": {"100"}, "limit": {"50"}}
	q, err := ParseCloudCatalogQuery(v)
	if err != nil {
		t.Fatal(err)
	}
	if q.Arch != "amd64" || q.MemoryMinMiB != 512 || q.MemoryMaxMiB != 32768 || q.PriceMaxUSDMicros != 100_000_000 || q.GPU == nil || *q.GPU || q.PageLimit() != 50 {
		t.Fatalf("parsed %+v", q)
	}
	again, err := ParseCloudCatalogQuery(q.Values())
	if err != nil || again.Values().Encode() != q.Values().Encode() {
		t.Fatalf("round trip: %v %v", again, err)
	}
	ok := CloudSize{ID: "t3.small@x/linux", Type: "t3.small", VCPU: 2, MemoryMiB: 2048, Arch: "amd64", MonthlyUSDMicros: 17_000_000}
	if !q.MatchSize(ok) {
		t.Fatal("t3.small should match")
	}
	for name, z := range map[string]CloudSize{
		"arch":   {ID: "t3.small-arm", Type: "t3.small", VCPU: 2, MemoryMiB: 2048, Arch: "arm64"},
		"gpu":    {ID: "t3.small-g", Type: "t3.small", VCPU: 2, MemoryMiB: 2048, Arch: "amd64", GPUs: 1},
		"vcpu":   {ID: "t3.small-16", Type: "t3.small", VCPU: 16, MemoryMiB: 2048, Arch: "amd64"},
		"memory": {ID: "t3.small-m", Type: "t3.small", VCPU: 2, MemoryMiB: 256, Arch: "amd64"},
		"price":  {ID: "t3.small-p", Type: "t3.small", VCPU: 2, MemoryMiB: 2048, Arch: "amd64", MonthlyUSDMicros: 200_000_000},
		"q":      {ID: "m5.large", Type: "m5.large", VCPU: 2, MemoryMiB: 2048, Arch: "amd64"},
	} {
		if q.MatchSize(z) {
			t.Errorf("%s filter let %s through", name, z.ID)
		}
	}
	// An unknown price never hides a size behind price_max.
	if !q.MatchSize(CloudSize{ID: "t3.small-l", Type: "t3.small", VCPU: 2, MemoryMiB: 2048, Arch: "amd64", PriceState: PriceLoading}) {
		t.Error("loading price filtered out")
	}
	// Cursors are bound to their filters.
	q.Cursor = q.CursorAt(50)
	if off, err := q.Offset(); err != nil || off != 50 {
		t.Fatalf("offset %d %v", off, err)
	}
	other := q
	other.Arch = "arm64"
	if _, err := other.Offset(); CodeOf(err) != CodeInvalidArgument {
		t.Fatalf("cursor for other filters accepted: %v", err)
	}
	bad := q
	bad.Cursor = "!!"
	if _, err := bad.Offset(); CodeOf(err) != CodeInvalidArgument {
		t.Fatal("garbage cursor accepted")
	}
	for field, vals := range map[string]url.Values{
		"list":           {"list": {"disks"}},
		"limit":          {"limit": {"501"}},
		"gpu":            {"gpu": {"maybe"}},
		"vcpu_min":       {"vcpu_min": {"9"}, "vcpu_max": {"8"}},
		"memory_min_gib": {"memory_min_gib": {"x"}},
		"price_max_usd":  {"price_max_usd": {"-1"}},
		"cursor":         {"cursor": {"abc"}},
		"family":         {"family": {"has space"}},
	} {
		if _, err := ParseCloudCatalogQuery(vals); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}
	im := CloudOption{ID: "ami-1", Name: "Debian 12", OS: "linux", Arch: "arm64", Family: "debian-12", Source: ImageOfficial}
	iq := CloudCatalogQuery{Q: "debian", OS: "linux", Family: "debian-12", Source: ImageOfficial}
	if !iq.MatchImage(im) {
		t.Fatal("image filter")
	}
	iq.Arch = "amd64"
	if iq.MatchImage(im) {
		t.Fatal("image arch filter")
	}
}

func TestCloudSettingsValidation(t *testing.T) {
	d := DefaultCloudSettings()
	if err := d.Validate(); err != nil || d.HighCostThresholdUSDMicros != 1_000_000_000 || d.CatalogTTLSeconds != 600 || d.PriceTTLSeconds != 86400 {
		t.Fatalf("defaults: %+v %v", d, err)
	}
	for field, mut := range map[string]func(s *CloudSettings){
		"high_cost_threshold_usd_micros": func(s *CloudSettings) { s.HighCostThresholdUSDMicros = -1 },
		"catalog_ttl_seconds":            func(s *CloudSettings) { s.CatalogTTLSeconds = 10 },
		"price_ttl_seconds":              func(s *CloudSettings) { s.PriceTTLSeconds = 8 * 86400 },
	} {
		s := DefaultCloudSettings()
		mut(&s)
		if err := s.Validate(); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}
	as := CloudAccountSettings{AllowedRegions: []string{"eu-*", "us-east-1"}, AllowedSizes: []string{"t3.*", "Standard_D*_v5"}}
	if err := as.Validate(); err != nil {
		t.Fatal(err)
	}
	if !as.AllowsRegion("eu-west-3") || !as.AllowsRegion("us-east-1") || as.AllowsRegion("us-west-2") {
		t.Error("regions")
	}
	if !as.AllowsSize(CloudSize{ID: "x", Type: "t3.micro"}) || !as.AllowsSize(CloudSize{ID: "standard_d4s_v5"}) || as.AllowsSize(CloudSize{ID: "x", Type: "m5.large"}) {
		t.Error("sizes")
	}
	var none *CloudAccountSettings
	if !none.AllowsRegion("x") || !none.AllowsSize(CloudSize{ID: "x"}) || !none.Empty() {
		t.Error("nil settings allow everything")
	}
	for _, bad := range [][]string{{"has space"}, {"a/b"}, {"x?"}} {
		s := CloudAccountSettings{AllowedSizes: bad}
		if err := s.Validate(); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != "allowed_sizes" {
			t.Errorf("%v: %v", bad, err)
		}
	}
	if !ValidImageRef("projects/debian-cloud/global/images/family/debian-12") || !ValidImageRef("Canonical:ubuntu-24_04-lts:server:latest") ||
		ValidImageRef("") || ValidImageRef("has space") {
		t.Error("ValidImageRef")
	}
	if f, ok := ImageFamily("windows-2025-core"); !ok || f.PackageFormat != "msi" || f.OS != "windows" {
		t.Error("ImageFamily")
	}
}

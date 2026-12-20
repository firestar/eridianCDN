package aws

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

func TestRegions(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	// eu-central-1 refuses the credentials (a service control policy).
	m.set(func(m *mockAWS) { m.RegionOff["eu-central-1"] = true })
	list, err := m.provider().Regions(ctx, testCred(""))
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]apiv1.CloudRegionInfo{}
	for _, r := range list {
		by[r.ID] = r
	}
	if len(list) != 5 {
		t.Fatalf("regions (AllRegions): %+v", list)
	}
	if r := by["us-east-1"]; !r.Available || r.Name != "US East (N. Virginia)" || r.Geography != "North America" {
		t.Fatalf("us-east-1: %+v", r)
	}
	// Name from the map when SSM has none, the ID when neither has it.
	if r := by["us-west-2"]; !r.Available || r.Name != "US West (Oregon)" {
		t.Fatalf("us-west-2: %+v", r)
	}
	if r := by["af-south-1"]; r.Available || r.Reason != apiv1.RegionOptInRequired || !strings.Contains(r.Detail, "AWS account settings") || r.Name != "Africa (Cape Town)" {
		t.Fatalf("opt-in region: %+v", r)
	}
	if r := by["ap-southeast-9"]; r.Available || r.Name != "ap-southeast-9" {
		t.Fatalf("unknown name: %+v", r)
	}
	if r := by["eu-central-1"]; r.Available || r.Reason != apiv1.RegionRestricted || !strings.Contains(r.Detail, "eu-central-1") || !strings.Contains(r.Detail, "UnauthorizedOperation") {
		t.Fatalf("restricted region not reported: %+v", r)
	}
	// The credential's regions limit the list; an unknown one is shown
	// unavailable.
	list, err = m.provider().Regions(ctx, testCred(`,"regions":["us-east-1","af-south-1","sa-east-9"]`))
	if err != nil || len(list) != 3 {
		t.Fatalf("limited: %+v %v", list, err)
	}
	for _, r := range list {
		if (r.ID == "us-east-1") != r.Available {
			t.Fatalf("limited: %+v", r)
		}
	}
	// DescribeRegions denied names the action.
	m.set(func(m *mockAWS) { m.Denied["DescribeRegions"] = true })
	if _, err := m.provider().Regions(ctx, testCred("")); apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !strings.Contains(err.Error(), "ec2:DescribeRegions") {
		t.Fatalf("denied: %v", err)
	}
}

func TestRegionCatalogFull(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.set(func(m *mockAWS) { m.BulkTypes = 850 })
	p := m.provider()
	o, err := p.RegionCatalog(ctx, testCred(""), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	// Every offered type (mac2.metal excluded): Linux for all, Windows for
	// x86 types; DescribeInstanceTypes paginated (100 per page).
	types := map[string]bool{}
	sizes := map[string]apiv1.CloudSize{}
	for _, z := range o.Sizes {
		types[z.Type] = true
		sizes[z.ID] = z
	}
	if len(types) != 850+6 || types["mac2.metal"] || m.count("DescribeInstanceTypes") < 9 {
		t.Fatalf("types: %d (DescribeInstanceTypes calls %d)", len(types), m.count("DescribeInstanceTypes"))
	}
	if g := sizes["g5.xlarge@us-east-1"]; g.GPUs != 1 || g.GPUModel != "NVIDIA A10G" || !g.Accelerated || g.Family != "g5" || !strings.Contains(g.Name, "1× NVIDIA A10G") {
		t.Fatalf("gpu size: %+v", g)
	}
	if i := sizes["inf2.xlarge@us-east-1"]; !i.Accelerated || i.GPUs != 0 {
		t.Fatalf("accelerator size: %+v", i)
	}
	if a := sizes["t4g.medium@us-east-1"]; a.Arch != "arm64" || a.OS != "linux" || a.VCPU != 2 || a.MemoryMiB != 4096 {
		t.Fatalf("arm size: %+v", a)
	}
	if _, ok := sizes["t4g.medium@us-east-1.windows"]; ok {
		t.Fatal("windows size for an arm type")
	}
	if w := sizes["t3.medium@us-east-1.windows"]; w.OS != "windows" || !strings.HasSuffix(w.Name, "Windows") {
		t.Fatalf("windows size: %+v", w)
	}
	if o.PricesIncluded || o.Disk.Type != "gp3" || o.Disk.MinGiB != 16 {
		t.Fatalf("offer: %+v", o.Disk)
	}

	// Images: the latest of every official family, every arch, with the
	// package format; own (eridian-image tagged = preinstalled) and
	// shared AMIs.
	imgs := map[string]apiv1.CloudOption{}
	fam := map[string]int{}
	for _, im := range o.Images {
		imgs[im.ID] = im
		if im.Source == apiv1.ImageOfficial {
			fam[im.Family+"/"+im.Arch]++
		}
	}
	for _, want := range []string{"ubuntu-24.04/amd64", "ubuntu-24.04/arm64", "ubuntu-22.04/amd64", "debian-12/amd64", "debian-12/arm64",
		"amazon-linux-2023/amd64", "amazon-linux-2023/arm64", "rhel-9/amd64", "rocky-9/amd64", "almalinux-9/amd64", "sles-15/amd64",
		"windows-2016/amd64", "windows-2016-core/amd64", "windows-2019/amd64", "windows-2019-core/amd64",
		"windows-2022/amd64", "windows-2022-core/amd64", "windows-2025/amd64", "windows-2025-core/amd64"} {
		if fam[want] != 1 {
			t.Fatalf("family %s: %d images (%v)", want, fam[want], fam)
		}
	}
	formats := map[string]string{amiUbuntu: "deb", amiDebian: "deb", amiAL2023: "rpm", amiRHEL: "rpm", amiRocky: "rpm", amiAlma: "rpm", amiSLES: "rpm",
		amiWindows: "msi", winAMI("2025", "Core"): "msi"}
	for id, f := range formats {
		if imgs[id].PackageFormat != f {
			t.Fatalf("%s: package format %q, want %s (%+v)", id, imgs[id].PackageFormat, f, imgs[id])
		}
	}
	for _, gone := range []string{amiOld, amiSLESBYOS, "ami-0de0000000000d123", "ami-0e1900000000000e2", amiI386, amiMarket} {
		if _, ok := imgs[gone]; ok {
			t.Fatalf("image %s should not be listed", gone)
		}
	}
	if u := imgs[amiUbuntu]; u.OS != "linux" || u.Arch != "amd64" || u.Publisher != "Canonical" || !strings.HasPrefix(u.Name, "Ubuntu 24.04 LTS · amd64") || !slices.Equal(u.Regions, []string{"us-east-1"}) {
		t.Fatalf("ubuntu: %+v", u)
	}
	if w := imgs[winAMI("2019", "Core")]; w.OS != "windows" || w.Family != "windows-2019-core" {
		t.Fatalf("windows core: %+v", w)
	}
	if s := imgs[amiSelf]; s.Source != apiv1.ImageAccount || !s.Eridian {
		t.Fatalf("own eridian image: %+v", s)
	}
	if s := imgs[amiSelfRaw]; s.Source != apiv1.ImageAccount || s.Eridian {
		t.Fatalf("own image: %+v", s)
	}
	if s := imgs[amiShared]; s.Source != apiv1.ImageShared || s.Eridian || s.Arch != "arm64" || s.PackageFormat != "deb" || s.Publisher != mockOther {
		t.Fatalf("shared image: %+v", s)
	}
	// Subnets: public / private (NAT) / private without NAT (warned).
	nets := map[string]apiv1.CloudOption{}
	for _, n := range o.Networks {
		nets[n.ID] = n
	}
	if n := nets[subnetUSE]; !strings.Contains(n.Name, "edge-a ("+subnetUSE+") · public") || !strings.Contains(n.Detail, "mapPublicIpOnLaunch off") || n.Reason != "" {
		t.Fatalf("public subnet: %+v", n)
	}
	if n := nets[subnetNAT]; !strings.Contains(n.Name, "· private ·") || !strings.Contains(n.Detail, "NAT") || n.Reason != "" {
		t.Fatalf("NAT subnet: %+v", n)
	}
	if n := nets[subnetIso]; !strings.Contains(n.Name, "· private ·") || n.Reason != apiv1.NetworkNoEgress || n.Disabled {
		t.Fatalf("isolated subnet: %+v", n)
	}
	// No subnets (no default VPC either): an empty list, not an error.
	if o, err := p.RegionCatalog(ctx, testCred(""), "us-west-2"); err != nil || len(o.Networks) != 0 || len(o.Sizes) != 4 {
		t.Fatalf("us-west-2: %+v %v", o.Networks, err)
	}
	// instance_types stays an optional allow-list.
	o, err = p.RegionCatalog(ctx, testCred(`,"instance_types":["t3.medium","g5.xlarge"]`), "us-east-1")
	if err != nil || len(o.Sizes) != 4 {
		t.Fatalf("allow-list: %d %v", len(o.Sizes), err)
	}
	// Route tables unreadable: subnets labelled by mapPublicIpOnLaunch.
	m.set(func(m *mockAWS) { m.Denied["DescribeRouteTables"] = true })
	o, err = p.RegionCatalog(ctx, testCred(""), "eu-central-1")
	if err != nil || len(o.Networks) != 1 || !strings.Contains(o.Networks[0].Name, "· public ·") || !strings.Contains(o.Networks[0].Detail, "route tables not readable") {
		t.Fatalf("no route tables: %+v %v", o.Networks, err)
	}
	// SSM denied: images still found through DescribeImages.
	m.set(func(m *mockAWS) { m.Denied["GetParameters"] = true })
	o, err = p.RegionCatalog(ctx, testCred(""), "us-east-1")
	if err != nil || !slices.ContainsFunc(o.Images, func(im apiv1.CloudOption) bool { return im.ID == amiUbuntu && im.Family == "ubuntu-24.04" }) {
		t.Fatalf("ssm denied: %v", err)
	}
	// A region refusing the credentials fails with its name and the action.
	m.set(func(m *mockAWS) { m.RegionOff["us-west-2"] = true })
	if _, err := p.RegionCatalog(ctx, testCred(""), "us-west-2"); apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !strings.Contains(err.Error(), "us-west-2") {
		t.Fatalf("region off: %v", err)
	}
	if m.SigErrors != 0 {
		t.Fatalf("%d requests failed signature checks", m.SigErrors)
	}
}

func TestRegionPrices(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	pr, err := p.RegionPrices(ctx, testCred(""), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{
		"t3.medium@us-east-1": 30_368_000, "t3.medium@us-east-1.windows": 43_800_000, "t4g.medium@us-east-1": 24_528_000,
		"m7i.large@us-east-1": 73_584_000, "m7i.large@us-east-1.windows": 140_744_000, "g5.xlarge@us-east-1": 734_380_000,
	}
	for id, v := range want {
		if pr.Sizes[id] != v {
			t.Fatalf("%s: %d, want %d", id, pr.Sizes[id], v)
		}
	}
	// Paginated: 2 products per mock page.
	if pr.DiskPerGiB != 80_000 || m.count("GetProducts") < 6 {
		t.Fatalf("disk %d, GetProducts calls %d", pr.DiskPerGiB, m.count("GetProducts"))
	}
	// Many pages: 850 extra types at 100 per page.
	m.set(func(m *mockAWS) { m.BulkTypes = 850 })
	before := m.count("GetProducts")
	if pr, err = p.RegionPrices(ctx, testCred(""), "us-east-1"); err != nil || len(pr.Sizes) < 850 || m.count("GetProducts")-before < 10 {
		t.Fatalf("bulk prices: %d sizes, %d calls, %v", len(pr.Sizes), m.count("GetProducts")-before, err)
	}
	// Timeouts and denials name the region (and the action).
	m.set(func(m *mockAWS) { m.PriceDelay = 2 * time.Second })
	tctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	_, err = p.RegionPrices(tctx, testCred(""), "eu-central-1")
	cancel()
	if apiv1.CodeOf(err) != apiv1.CodeDeadlineExceeded || !strings.Contains(err.Error(), "eu-central-1") {
		t.Fatalf("timeout: %v", err)
	}
	m.set(func(m *mockAWS) { m.PriceDelay, m.Denied["GetProducts"] = 0, true })
	_, err = p.RegionPrices(ctx, testCred(""), "eu-central-1")
	if !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !strings.Contains(err.Error(), "pricing:GetProducts") || !strings.Contains(err.Error(), "eu-central-1") {
		t.Fatalf("denied: %v", err)
	}
}

func TestResolveImage(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	im, err := p.ResolveImage(ctx, testCred(""), "us-east-1", amiRocky)
	if err != nil || im.ID != amiRocky || im.Family != "rocky-9" || im.PackageFormat != "rpm" || im.Source != apiv1.ImageSpecific {
		t.Fatalf("typed rocky: %+v %v", im, err)
	}
	im, err = p.ResolveImage(ctx, testCred(""), "us-east-1", amiMarket)
	if err != nil || !strings.Contains(im.Detail, "AWS Marketplace") || !strings.Contains(im.Detail, "subscribe") || im.Eridian {
		t.Fatalf("marketplace: %+v %v", im, err)
	}
	for _, ref := range []string{"ami-0fff00000000000f1", "not-an-ami", amiI386} {
		if _, err := p.ResolveImage(ctx, testCred(""), "us-east-1", ref); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
			t.Fatalf("%s: %v", ref, err)
		}
	}
}

func TestCatalogV1(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	ctx := context.Background()
	cred := testCred(`,"regions":["us-east-1","eu-central-1"],"instance_types":["t3.medium","t4g.medium","m7i.large","z9.nope"]`)
	c, err := p.Catalog(ctx, cred)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Regions) != 2 || c.Regions[0].ID != "eu-central-1" || c.Regions[1].Name != "US East (N. Virginia)" {
		t.Fatalf("regions: %+v", c.Regions)
	}
	sizes := map[string]int64{}
	for _, s := range c.Sizes {
		sizes[s.ID] = s.MonthlyUSDMicros
	}
	want := map[string]int64{
		"t3.medium@us-east-1": 30_368_000, "t3.medium@us-east-1.windows": 43_800_000, "t4g.medium@us-east-1": 24_528_000,
		"m7i.large@us-east-1": 73_584_000, "m7i.large@us-east-1.windows": 140_744_000, "t3.medium@eu-central-1": 35_040_000,
		"t3.medium@eu-central-1.windows": 48_472_000, "m7i.large@eu-central-1": 84_607_000,
	}
	if len(sizes) != len(want) {
		t.Fatalf("sizes: %+v", c.Sizes)
	}
	for id, v := range want {
		if sizes[id] != v {
			t.Fatalf("%s: %d want %d", id, sizes[id], v)
		}
	}
	if c.Disk.MonthlyUSDMicrosPerGiB != 95_200 || len(c.Networks) != 4 {
		t.Fatalf("disk %+v networks %d", c.Disk, len(c.Networks))
	}
	// Cached: a second read makes no calls.
	before := m.count("DescribeImages") + m.count("GetProducts")
	if _, err := p.Catalog(ctx, cred); err != nil || m.count("DescribeImages")+m.count("GetProducts") != before {
		t.Fatalf("catalog not cached: %v", err)
	}
	// Every enabled region by default (DefaultInstanceTypes); a region
	// refusing the credentials is skipped; a listed region the account
	// has not enabled is refused.
	m.set(func(m *mockAWS) { m.RegionOff["us-west-2"] = true })
	c, err = m.provider().Catalog(ctx, testCred(""))
	if err != nil || len(c.Regions) != 2 {
		t.Fatalf("all regions: %+v %v", c.Regions, err)
	}
	_, err = m.provider().Catalog(ctx, testCred(`,"regions":["af-south-1"]`))
	if !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("disabled region: %v", err)
	}
	m.set(func(m *mockAWS) { m.Denied["GetProducts"] = true })
	_, err = m.provider().Catalog(ctx, cred)
	if !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("pricing denied: %v", err)
	}
}

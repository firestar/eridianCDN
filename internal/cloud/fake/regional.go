package fake

import (
	"context"
	"fmt"
	"strings"
	"sync"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Regional is the fake adapter with the catalog v2 interface (card CS6):
// several regions including an opt-in region that is not enabled, large
// generated catalogs (every curated image family, GPU sizes) and prices
// that load separately, optionally held by PriceGate. It never contacts a
// provider.
type Regional struct {
	*Provider

	rmu sync.Mutex
	// RegionInfo is the region list (Regions).
	RegionInfo []apiv1.CloudRegionInfo
	// Offers are each region's options without prices.
	Offers map[string]cloud.RegionOffer
	// PriceTable is each region's prices.
	PriceTable map[string]cloud.RegionPrices
	// PriceGate, when set, holds RegionPrices until it is closed.
	PriceGate chan struct{}
	// PricesErr fails RegionPrices.
	PricesErr error
	calls     map[string]int
}

var (
	_ cloud.Provider         = (*Regional)(nil)
	_ cloud.RegionalProvider = (*Regional)(nil)
)

type sizeFamily struct {
	name      string
	arch      string
	memPerCPU int   // GiB
	perCPU    int64 // micro-USD per vCPU-month
	gpu       bool
}

var families = []sizeFamily{
	{"gp", "amd64", 4, 15_000_000, false},
	{"cpu", "amd64", 2, 13_000_000, false},
	{"mem", "amd64", 8, 22_000_000, false},
	{"arm", "arm64", 4, 11_000_000, false},
	{"gpu", "amd64", 8, 95_000_000, true},
}

var vcpuSteps = []int{1, 2, 4, 8, 16, 32, 48, 64, 96, 128, 192}

// NewRegional returns a v2 fake accepting secret with sizesPerRegion
// generated sizes in each enabled region (1000+ for browser tests).
func NewRegional(secret string, sizesPerRegion int) *Regional {
	r := &Regional{Provider: New(secret), Offers: map[string]cloud.RegionOffer{}, PriceTable: map[string]cloud.RegionPrices{}, calls: map[string]int{}}
	r.RegionInfo = []apiv1.CloudRegionInfo{
		{ID: "us-west-1", Name: "US West (SFO)", Geography: "North America", Available: true},
		{ID: "eu-central-1", Name: "EU Central (FRA)", Geography: "Europe", Available: true},
		{ID: "ap-south-2", Name: "Asia Pacific (Hyderabad)", Geography: "Asia Pacific", Reason: apiv1.RegionOptInRequired,
			Detail: "opt-in region: enable it in the provider account before provisioning there"},
	}
	for _, reg := range r.RegionInfo {
		if !reg.Available {
			continue
		}
		o, p := generate(reg.ID, sizesPerRegion)
		r.Offers[reg.ID], r.PriceTable[reg.ID] = o, p
	}
	return r
}

func generate(region string, n int) (cloud.RegionOffer, cloud.RegionPrices) {
	o := cloud.RegionOffer{Currency: "USD", Disk: apiv1.CloudDisk{Type: "ssd", MinGiB: 16, MaxGiB: 4096}}
	p := cloud.RegionPrices{Sizes: map[string]int64{}, DiskPerGiB: 80_000}
	for i := range n {
		f := families[i%len(families)]
		k := i / len(families)
		vcpu := vcpuSteps[k%len(vcpuSteps)]
		gen := k/len(vcpuSteps) + 1
		typ := fmt.Sprintf("%s%d.%dx", f.name, gen, vcpu)
		z := apiv1.CloudSize{ID: typ, Type: typ, Family: fmt.Sprintf("%s%d", f.name, gen), VCPU: vcpu, MemoryMiB: vcpu * f.memPerCPU * 1024,
			Arch: f.arch, Regions: []string{region}}
		z.Name = fmt.Sprintf("%s · %d vCPU · %d GiB", typ, vcpu, vcpu*f.memPerCPU)
		if f.gpu {
			z.GPUs, z.GPUModel, z.Accelerated = max(1, vcpu/8), "Fake T4", true
			z.Name += fmt.Sprintf(" · %d× %s", z.GPUs, z.GPUModel)
		}
		o.Sizes = append(o.Sizes, z)
		// Every 97th size has no list price (shows "price unavailable").
		if i%97 != 96 {
			p.Sizes[typ] = int64(vcpu)*f.perCPU + int64(gen)*1_000_000
		}
	}
	for _, fam := range apiv1.CloudImageFamilies {
		if len(fam.Providers) > 0 {
			continue // provider-specific families (Amazon Linux)
		}
		archs := []string{"amd64", "arm64"}
		if fam.OS == "windows" {
			archs = archs[:1]
		}
		for _, arch := range archs {
			id := fmt.Sprintf("img-%s-%s-%s", fam.ID, arch, region)
			o.Images = append(o.Images, apiv1.CloudOption{ID: id, Name: fam.Name + archLabel(arch), OS: fam.OS, Arch: arch,
				Family: fam.ID, Source: apiv1.ImageOfficial, PackageFormat: fam.PackageFormat, Publisher: "Fake Publisher", Version: "2026.12",
				Regions: []string{region}})
		}
	}
	o.Images = append(o.Images,
		apiv1.CloudOption{ID: "img-eridian-golden-" + region, Name: "eridian-edge-golden (account image)", OS: "linux", Arch: "amd64",
			Source: apiv1.ImageAccount, PackageFormat: "deb", Eridian: true, Regions: []string{region}},
		apiv1.CloudOption{ID: "img-shared-tools-" + region, Name: "Partner tools image (shared)", OS: "linux", Arch: "amd64",
			Source: apiv1.ImageShared, PackageFormat: "rpm", Regions: []string{region}},
	)
	for _, n := range []string{"edge-net", "default", "private-a"} {
		o.Networks = append(o.Networks, apiv1.CloudOption{ID: n + "-" + region, Name: n, Regions: []string{region}})
	}
	return o, p
}

func archLabel(a string) string {
	if a == "arm64" {
		return " (arm64)"
	}
	return ""
}

func (r *Regional) count(op string) {
	r.rmu.Lock()
	r.calls[op]++
	r.rmu.Unlock()
}

// CallCount returns how often a v2 method ran ("regions", "catalog",
// "prices", "resolve").
func (r *Regional) CallCount(op string) int {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	return r.calls[op]
}

// SetRegional runs fn with the v2 state locked.
func (r *Regional) SetRegional(fn func(r *Regional)) {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	fn(r)
}

func (r *Regional) Regions(ctx context.Context, cred cloud.Credential) ([]apiv1.CloudRegionInfo, error) {
	if _, err := r.auth(cred); err != nil {
		return nil, err
	}
	r.count("regions")
	r.rmu.Lock()
	defer r.rmu.Unlock()
	return append([]apiv1.CloudRegionInfo(nil), r.RegionInfo...), nil
}

func (r *Regional) RegionCatalog(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionOffer, error) {
	if _, err := r.auth(cred); err != nil {
		return cloud.RegionOffer{}, err
	}
	r.count("catalog")
	r.mu.Lock()
	cerr := r.CatalogErr
	r.mu.Unlock()
	if cerr != nil {
		return cloud.RegionOffer{}, cerr
	}
	r.rmu.Lock()
	defer r.rmu.Unlock()
	o, ok := r.Offers[region]
	if !ok {
		return cloud.RegionOffer{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "fake provider: no region %q", region))
	}
	o.Sizes, o.Images, o.Networks = append([]apiv1.CloudSize(nil), o.Sizes...), append([]apiv1.CloudOption(nil), o.Images...), append([]apiv1.CloudOption(nil), o.Networks...)
	return o, nil
}

func (r *Regional) RegionPrices(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionPrices, error) {
	if _, err := r.auth(cred); err != nil {
		return cloud.RegionPrices{}, err
	}
	r.count("prices")
	r.rmu.Lock()
	gate, perr := r.PriceGate, r.PricesErr
	r.rmu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return cloud.RegionPrices{}, ctx.Err()
		}
	}
	if perr != nil {
		return cloud.RegionPrices{}, perr
	}
	r.rmu.Lock()
	defer r.rmu.Unlock()
	p := r.PriceTable[region]
	cp := cloud.RegionPrices{Sizes: map[string]int64{}, DiskPerGiB: p.DiskPerGiB, DiskTiers: p.DiskTiers}
	for k, v := range p.Sizes {
		cp.Sizes[k] = v
	}
	return cp, nil
}

// SetRegionPrice changes one size's price in region (tests cost review).
func (r *Regional) SetRegionPrice(region, size string, micros int64) {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	r.PriceTable[region].Sizes[size] = micros
}

// ResolveImage accepts typed references starting with "img-custom-" or
// "projects/" (a GCP-style self-link) as linux amd64 deb images.
func (r *Regional) ResolveImage(ctx context.Context, cred cloud.Credential, region, ref string) (apiv1.CloudOption, error) {
	if _, err := r.auth(cred); err != nil {
		return apiv1.CloudOption{}, err
	}
	r.count("resolve")
	if strings.HasPrefix(ref, "img-custom-") || strings.HasPrefix(ref, "projects/") {
		return apiv1.CloudOption{ID: ref, Name: "Custom image " + ref, OS: "linux", Arch: "amd64", PackageFormat: "deb",
			Source: apiv1.ImageSpecific, Regions: []string{region}}, nil
	}
	return apiv1.CloudOption{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "fake provider: no image %q in %s", ref, region))
}

// Catalog serves the v1 catalog from the v2 data: enabled regions, priced
// sizes only (v1 clients).
func (r *Regional) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	if _, err := r.auth(cred); err != nil {
		return apiv1.CloudCatalog{}, err
	}
	r.rmu.Lock()
	defer r.rmu.Unlock()
	c := apiv1.CloudCatalog{Currency: "USD", Regions: []apiv1.CloudRegion{}, Images: []apiv1.CloudOption{}, Sizes: []apiv1.CloudSize{},
		Networks: []apiv1.CloudOption{}, Disk: apiv1.CloudDisk{Type: "ssd", MinGiB: 16, MaxGiB: 4096}}
	seen := map[string]int{} // size ID -> index: the same type in several regions is one v1 size
	for _, reg := range r.RegionInfo {
		if !reg.Available {
			continue
		}
		c.Regions = append(c.Regions, apiv1.CloudRegion{ID: reg.ID, Name: reg.Name})
		o, p := r.Offers[reg.ID], r.PriceTable[reg.ID]
		c.Images = append(c.Images, o.Images...)
		c.Networks = append(c.Networks, o.Networks...)
		c.Disk.MonthlyUSDMicrosPerGiB = max(c.Disk.MonthlyUSDMicrosPerGiB, p.DiskPerGiB)
		for _, z := range o.Sizes {
			m, ok := p.Sizes[z.ID]
			if !ok {
				continue
			}
			if i, dup := seen[z.ID]; dup {
				c.Sizes[i].Regions = append(c.Sizes[i].Regions, reg.ID)
				c.Sizes[i].MonthlyUSDMicros = max(c.Sizes[i].MonthlyUSDMicros, m)
				continue
			}
			z.MonthlyUSDMicros, z.Regions = m, []string{reg.ID}
			seen[z.ID] = len(c.Sizes)
			c.Sizes = append(c.Sizes, z)
		}
	}
	return c, nil
}

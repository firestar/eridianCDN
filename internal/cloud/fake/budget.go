package fake

import (
	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Budget cloud shapes (contract v49). The fake stands in for a budget
// provider (Hetzner Cloud style): plan-sized disks, prices in EUR with the
// offer's prices included, included traffic per size (one size leaves it
// unknown), Linux images only, and the controller-made SSH host key
// (HostKeyMode generated) because such providers have no readable
// console.

// HostKeyMode implements cloud.HostKeyModer: HostKeyModeValue overrides
// the registry's mode for the provider name ("" keeps it).
func (p *Provider) HostKeyMode() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.HostKeyModeValue
}

var _ cloud.HostKeyModer = (*Provider)(nil)

// TiB is 2^40 bytes.
const TiB = int64(1) << 40

func traffic(b int64) *int64 { return &b }

// BudgetOffer is one region's budget-style offer: three sizes with their
// disk included and EUR list prices (micro-EUR per month), every size but
// cx-unknown with included traffic.
func BudgetOffer(region string) cloud.RegionOffer {
	sizes := []apiv1.CloudSize{
		{ID: "cx22", Type: "cx22", Name: "CX22 · 2 vCPU · 4 GiB · 40 GiB", Family: "cx", VCPU: 2, MemoryMiB: 4096, Arch: "amd64",
			IncludedDiskGiB: 40, IncludedTrafficBytes: traffic(20 * TiB), MonthlyNativeMicros: 4_590_000, PriceState: apiv1.PriceKnown},
		{ID: "cax21", Type: "cax21", Name: "CAX21 · 4 vCPU · 8 GiB · 80 GiB (arm64)", Family: "cax", VCPU: 4, MemoryMiB: 8192, Arch: "arm64",
			IncludedDiskGiB: 80, IncludedTrafficBytes: traffic(20 * TiB), MonthlyNativeMicros: 7_990_000, PriceState: apiv1.PriceKnown},
		{ID: "cx-unknown", Type: "cx-unknown", Name: "CX (traffic not listed) · 2 vCPU · 2 GiB · 20 GiB", Family: "cx", VCPU: 2, MemoryMiB: 2048,
			Arch: "amd64", IncludedDiskGiB: 20, MonthlyNativeMicros: 3_290_000, PriceState: apiv1.PriceKnown},
	}
	for i := range sizes {
		sizes[i].Regions = []string{region}
	}
	return cloud.RegionOffer{Currency: "EUR", PricesIncluded: true, Sizes: sizes,
		// Volumes are not used for boot disks: the disk type only bounds
		// sizes without an included disk (none here).
		Disk: apiv1.CloudDisk{Type: "local-nvme", MinGiB: 20, MaxGiB: 80},
		Images: []apiv1.CloudOption{
			{ID: "ubuntu-24.04", Name: "Ubuntu 24.04", OS: "linux", Arch: "amd64", Family: "ubuntu-24.04", Source: apiv1.ImageOfficial,
				PackageFormat: "deb", Eridian: true, Regions: []string{region}},
			{ID: "ubuntu-24.04-arm", Name: "Ubuntu 24.04 (arm64)", OS: "linux", Arch: "arm64", Family: "ubuntu-24.04", Source: apiv1.ImageOfficial,
				PackageFormat: "deb", Eridian: true, Regions: []string{region}},
			{ID: "windows-2022", Name: "Windows Server 2022 (not offered by budget clouds)", OS: "windows", Arch: "amd64", Family: "windows-2022",
				Source: apiv1.ImageAccount, PackageFormat: "msi", Eridian: true, Regions: []string{region}},
		},
		Networks: []apiv1.CloudOption{{ID: "public", Name: "public", Regions: []string{region}}},
	}
}

// NewBudget returns a v2 fake registered as name (a budget provider ID
// such as apiv1.CloudHetzner) with BudgetOffer in fsn1 and nbg1.
func NewBudget(secret string, name apiv1.CloudProvider) *Regional {
	r := &Regional{Provider: New(secret), Offers: map[string]cloud.RegionOffer{}, PriceTable: map[string]cloud.RegionPrices{}, calls: map[string]int{}}
	r.ProviderName = name
	r.RegionInfo = []apiv1.CloudRegionInfo{
		{ID: "fsn1", Name: "Falkenstein", Geography: "Europe", Available: true},
		{ID: "nbg1", Name: "Nuremberg", Geography: "Europe", Available: true},
	}
	for _, reg := range r.RegionInfo {
		r.Offers[reg.ID] = BudgetOffer(reg.ID)
	}
	return r
}

// SetNativePrice changes one size's EUR price in region.
func (r *Regional) SetNativePrice(region, size string, micros int64) {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	o := r.Offers[region]
	for i := range o.Sizes {
		if o.Sizes[i].ID == size {
			o.Sizes[i].MonthlyNativeMicros = micros
		}
	}
	r.Offers[region] = o
}

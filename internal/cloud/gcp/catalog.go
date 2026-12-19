package gcp

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/cloud"
)

// Boot disks and price conversion.
const (
	diskType   = "pd-balanced"
	diskMinGiB = 10
	diskMaxGiB = 65536
	// hoursPerMonth converts hourly list prices (Google bills 730 h/month).
	hoursPerMonth = 730
	// ImageLabel marks a project's own images to offer (for example images
	// with Meridian preinstalled).
	ImageLabel = "meridian-image"
	maxPages   = 200
)

// imageFamilies are the public images offered (latest of each family).
var imageFamilies = []struct {
	project, family, label string
}{
	{"ubuntu-os-cloud", "ubuntu-2404-lts-amd64", "Ubuntu 24.04 LTS"},
	{"ubuntu-os-cloud", "ubuntu-2404-lts-arm64", "Ubuntu 24.04 LTS"},
	{"windows-cloud", "windows-2022", "Windows Server 2022 Datacenter"},
}

// regionNames are display names; unknown regions show their ID.
var regionNames = map[string]string{
	"us-central1": "Iowa", "us-east1": "South Carolina", "us-east4": "Northern Virginia", "us-east5": "Columbus",
	"us-south1": "Dallas", "us-west1": "Oregon", "us-west2": "Los Angeles", "us-west3": "Salt Lake City",
	"us-west4": "Las Vegas", "northamerica-northeast1": "Montréal", "northamerica-northeast2": "Toronto",
	"northamerica-south1": "Querétaro", "southamerica-east1": "São Paulo", "southamerica-west1": "Santiago",
	"europe-west1": "Belgium", "europe-west2": "London", "europe-west3": "Frankfurt", "europe-west4": "Netherlands",
	"europe-west6": "Zurich", "europe-west8": "Milan", "europe-west9": "Paris", "europe-west10": "Berlin",
	"europe-west12": "Turin", "europe-north1": "Finland", "europe-north2": "Stockholm", "europe-central2": "Warsaw",
	"europe-southwest1": "Madrid", "me-west1": "Tel Aviv", "me-central1": "Doha", "me-central2": "Dammam",
	"africa-south1": "Johannesburg", "asia-east1": "Taiwan", "asia-east2": "Hong Kong", "asia-northeast1": "Tokyo",
	"asia-northeast2": "Osaka", "asia-northeast3": "Seoul", "asia-south1": "Mumbai", "asia-south2": "Delhi",
	"asia-southeast1": "Singapore", "asia-southeast2": "Jakarta", "australia-southeast1": "Sydney",
	"australia-southeast2": "Melbourne",
}

// armFamilies are machine families with Arm CPUs (used when the API omits
// the architecture).
var armFamilies = set("t2a", "c4a", "n4a", "a4x")

// sharedCores is the billed vCPU fraction of shared-core machine types.
var sharedCores = map[string]*big.Rat{
	"e2-micro": big.NewRat(1, 4), "e2-small": big.NewRat(1, 2), "e2-medium": big.NewRat(1, 1),
}

type cachedCatalog struct {
	c       apiv1.CloudCatalog
	expires time.Time
}

type cachedPrices struct {
	p       *priceBook
	expires time.Time
}

type gceImage struct {
	Name              string            `json:"name"`
	Description       string            `json:"description"`
	Status            string            `json:"status"`
	Architecture      string            `json:"architecture"`
	Family            string            `json:"family"`
	CreationTimestamp string            `json:"creationTimestamp"`
	DiskSizeGb        flexInt           `json:"diskSizeGb"`
	Licenses          []string          `json:"licenses"`
	Labels            map[string]string `json:"labels"`
	GuestOsFeatures   []struct {
		Type string `json:"type"`
	} `json:"guestOsFeatures"`
	Deprecated *struct {
		State string `json:"state"`
	} `json:"deprecated"`

	project, label string
}

func (im gceImage) usable() bool {
	if im.Status != "READY" {
		return false
	}
	return im.Deprecated == nil || im.Deprecated.State == "" || im.Deprecated.State == "ACTIVE" || im.Deprecated.State == "DEPRECATED"
}

func (im gceImage) os() string {
	for _, l := range im.Licenses {
		if strings.Contains(l, "/projects/windows-cloud/") {
			return "windows"
		}
	}
	for _, f := range im.GuestOsFeatures {
		if f.Type == "WINDOWS" {
			return "windows"
		}
	}
	return "linux"
}

func (im gceImage) arch() string {
	switch im.Architecture {
	case "ARM64":
		return "arm64"
	case "X86_64":
		return "amd64"
	}
	if strings.Contains(im.Name, "arm64") {
		return "arm64"
	}
	return "amd64"
}

// minDisk is the smallest boot disk the image allows.
func (im gceImage) minDisk() int {
	return max(diskMinGiB, int(im.DiskSizeGb))
}

func (im gceImage) option() apiv1.CloudOption {
	label := im.label
	if label == "" {
		label = im.Description
		if label == "" {
			label = im.Name
		}
	}
	return apiv1.CloudOption{ID: imageID(im.project, im.Name), Name: fmt.Sprintf("%s · %s (%s)", trim(label), im.arch(), im.Name),
		OS: im.os(), Arch: im.arch()}
}

type typeInfo struct {
	name         string
	vcpu, memMiB int
	shared       bool
	arch         string
}

func family(machineType string) string {
	f, _, _ := strings.Cut(machineType, "-")
	return f
}

// Catalog lists zones (as regions), images, machine types with on-demand
// list prices, subnetworks and the pd-balanced disk. It is cached per
// credential for CatalogTTL.
func (p *Provider) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	p.mu.Lock()
	if e, ok := p.catalog[a.ck]; ok && p.opts.Now().Before(e.expires) {
		p.mu.Unlock()
		return e.c, nil
	}
	p.mu.Unlock()
	zones, err := p.zones(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	types, err := p.machineTypes(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	subnets, err := p.subnetworks(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	images, err := p.catalogImages(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	pb, err := p.priceBook(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	out := apiv1.CloudCatalog{Currency: "USD", Regions: []apiv1.CloudRegion{}, Images: []apiv1.CloudOption{},
		Sizes: []apiv1.CloudSize{}, Networks: []apiv1.CloudOption{},
		Disk: apiv1.CloudDisk{Type: diskType, MinGiB: diskMinGiB, MaxGiB: diskMaxGiB}}
	regionZones := map[string][]string{}
	for _, z := range zones {
		r := zoneRegion(z)
		name := z
		if n := regionNames[r]; n != "" {
			name = z + " · " + n
		}
		out.Regions = append(out.Regions, apiv1.CloudRegion{ID: z, Name: name})
		regionZones[r] = append(regionZones[r], z)
		disk, ok := pb.disk[r]
		if !ok {
			// Without the region's disk price an estimate could
			// understate; offer no sizes there.
			continue
		}
		dm, _ := ratMicros(disk, 1)
		// One disk price for the catalog: the highest regional price, so an
		// estimate never understates the disk cost.
		out.Disk.MonthlyUSDMicrosPerGiB = max(out.Disk.MonthlyUSDMicrosPerGiB, dm)
		for _, t := range a.MachineTypes {
			info, ok := types[z][t]
			if !ok {
				continue
			}
			cpu := fmt.Sprintf("%d vCPU", info.vcpu)
			if info.shared {
				cpu += " (shared)"
			}
			label := fmt.Sprintf("%s · %s · %s", t, cpu, memLabel(info.memMiB))
			if m, ok := pb.monthly(info, r, "linux"); ok {
				out.Sizes = append(out.Sizes, apiv1.CloudSize{ID: sizeRef{t, z, "linux"}.id(), Name: label, VCPU: info.vcpu,
					MemoryMiB: info.memMiB, Arch: info.arch, OS: "linux", MonthlyUSDMicros: m, Regions: []string{z}})
			}
			if info.arch != "amd64" {
				continue
			}
			if m, ok := pb.monthly(info, r, "windows"); ok {
				out.Sizes = append(out.Sizes, apiv1.CloudSize{ID: sizeRef{t, z, "windows"}.id(), Name: label + " · Windows", VCPU: info.vcpu,
					MemoryMiB: info.memMiB, Arch: info.arch, OS: "windows", MonthlyUSDMicros: m, Regions: []string{z}})
			}
		}
	}
	for _, r := range sortedKeys(regionZones) {
		for _, s := range subnets[r] {
			s.Regions = regionZones[r]
			out.Networks = append(out.Networks, s)
		}
	}
	for _, im := range images {
		out.Images = append(out.Images, im.option())
	}
	if out.Disk.MonthlyUSDMicrosPerGiB == 0 {
		return apiv1.CloudCatalog{}, apiv1.NewError(apiv1.CodeUnavailable, "gcp billing: no pd-balanced list price found; cannot review cost")
	}
	p.mu.Lock()
	p.catalog[a.ck] = cachedCatalog{c: out, expires: p.opts.Now().Add(p.opts.CatalogTTL)}
	p.mu.Unlock()
	return out, nil
}

func memLabel(mib int) string {
	if mib%1024 == 0 {
		return fmt.Sprintf("%d GiB", mib/1024)
	}
	return fmt.Sprintf("%.1f GiB", float64(mib)/1024)
}

// zones returns the zones offered: the listed ones (must be UP) or every
// zone that is UP.
func (p *Provider) zones(ctx context.Context, a *account) ([]string, error) {
	up := map[string]bool{}
	next := ""
	for range maxPages {
		q := url.Values{"maxResults": {"500"}}
		if next != "" {
			q.Set("pageToken", next)
		}
		var page struct {
			Items []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/zones", q, nil, &page); err != nil {
			return nil, err
		}
		for _, z := range page.Items {
			if z.Status == "UP" && zoneRe.MatchString(z.Name) {
				up[z.Name] = true
			}
		}
		if next = page.NextPageToken; next == "" {
			break
		}
	}
	var out []string
	if len(a.Zones) > 0 {
		seen := map[string]bool{}
		for _, z := range a.Zones {
			if !up[z] {
				return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "gcp: zone %s is not available to project %s", z, a.project))
			}
			if !seen[z] {
				seen[z] = true
				out = append(out, z)
			}
		}
	} else {
		out = sortedKeys(up)
	}
	sort.Strings(out)
	return out, nil
}

// machineTypes returns the wanted machine types by zone (one aggregated
// list filtered by name).
func (p *Provider) machineTypes(ctx context.Context, a *account) (map[string]map[string]typeInfo, error) {
	wanted := set(a.MachineTypes...)
	terms := make([]string, 0, len(a.MachineTypes))
	for _, t := range a.MachineTypes {
		terms = append(terms, fmt.Sprintf("(name = %q)", t))
	}
	out := map[string]map[string]typeInfo{}
	next := ""
	for range maxPages {
		q := url.Values{"filter": {strings.Join(terms, " OR ")}, "maxResults": {"500"}, "returnPartialSuccess": {"true"}}
		if next != "" {
			q.Set("pageToken", next)
		}
		var page struct {
			Items map[string]struct {
				MachineTypes []struct {
					Name         string `json:"name"`
					GuestCpus    int    `json:"guestCpus"`
					MemoryMb     int    `json:"memoryMb"`
					IsSharedCpu  bool   `json:"isSharedCpu"`
					Architecture string `json:"architecture"`
					Deprecated   *struct {
						State string `json:"state"`
					} `json:"deprecated"`
				} `json:"machineTypes"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/aggregated/machineTypes", q, nil, &page); err != nil {
			return nil, err
		}
		for scope, list := range page.Items {
			zone, ok := strings.CutPrefix(scope, "zones/")
			if !ok {
				continue
			}
			for _, mt := range list.MachineTypes {
				if !wanted[mt.Name] || mt.GuestCpus <= 0 || mt.MemoryMb <= 0 ||
					(mt.Deprecated != nil && mt.Deprecated.State != "" && mt.Deprecated.State != "ACTIVE") {
					continue
				}
				info := typeInfo{name: mt.Name, vcpu: mt.GuestCpus, memMiB: mt.MemoryMb, shared: mt.IsSharedCpu, arch: "amd64"}
				switch {
				case mt.Architecture == "ARM64":
					info.arch = "arm64"
				case mt.Architecture == "" && armFamilies[family(mt.Name)]:
					info.arch = "arm64"
				}
				if out[zone] == nil {
					out[zone] = map[string]typeInfo{}
				}
				out[zone][mt.Name] = info
			}
		}
		if next = page.NextPageToken; next == "" {
			break
		}
	}
	return out, nil
}

// subnetworks returns the project's subnetworks by region (proxy-only and
// other special-purpose subnetworks excluded).
func (p *Provider) subnetworks(ctx context.Context, a *account) (map[string][]apiv1.CloudOption, error) {
	out := map[string][]apiv1.CloudOption{}
	next := ""
	for range maxPages {
		q := url.Values{"maxResults": {"500"}, "returnPartialSuccess": {"true"}}
		if next != "" {
			q.Set("pageToken", next)
		}
		var page struct {
			Items map[string]struct {
				Subnetworks []struct {
					Name        string `json:"name"`
					Network     string `json:"network"`
					IPCidrRange string `json:"ipCidrRange"`
					Region      string `json:"region"`
					Purpose     string `json:"purpose"`
				} `json:"subnetworks"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/aggregated/subnetworks", q, nil, &page); err != nil {
			return nil, err
		}
		for scope, list := range page.Items {
			for _, s := range list.Subnetworks {
				region := lastSegment(s.Region)
				if region == "" {
					region = strings.TrimPrefix(scope, "regions/")
				}
				if !regionRe.MatchString(region) || !nameRe.MatchString(s.Name) || (s.Purpose != "" && s.Purpose != "PRIVATE") {
					continue
				}
				out[region] = append(out[region], apiv1.CloudOption{ID: networkID(region, s.Name),
					Name: fmt.Sprintf("%s · %s · %s · %s", s.Name, lastSegment(s.Network), region, s.IPCidrRange)})
			}
		}
		if next = page.NextPageToken; next == "" {
			break
		}
	}
	for r := range out {
		sort.Slice(out[r], func(i, j int) bool { return out[r][i].Name < out[r][j].Name })
	}
	return out, nil
}

// catalogImages returns the latest image of each public family and up to
// 50 of the project's own images labelled meridian-image (newest first).
// Images are global.
func (p *Provider) catalogImages(ctx context.Context, a *account) ([]gceImage, error) {
	var out []gceImage
	for _, f := range imageFamilies {
		var im gceImage
		err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+f.project+"/global/images/family/"+f.family, nil, nil, &im)
		if statusOf(err) == 404 {
			p.log.Debug("gcp image family not found", "project", f.project, "family", f.family)
			continue
		}
		if err != nil {
			return nil, err
		}
		if im.usable() && nameRe.MatchString(im.Name) {
			im.project, im.label = f.project, f.label
			out = append(out, im)
		}
	}
	var own []gceImage
	next := ""
	for range 10 {
		q := url.Values{"maxResults": {"500"}}
		if next != "" {
			q.Set("pageToken", next)
		}
		var page struct {
			Items         []gceImage `json:"items"`
			NextPageToken string     `json:"nextPageToken"`
		}
		if err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/global/images", q, nil, &page); err != nil {
			return nil, err
		}
		for _, im := range page.Items {
			if _, ok := im.Labels[ImageLabel]; ok && im.usable() && nameRe.MatchString(im.Name) {
				im.project = a.project
				own = append(own, im)
			}
		}
		if next = page.NextPageToken; next == "" {
			break
		}
	}
	sort.Slice(own, func(i, j int) bool { return own[i].CreationTimestamp > own[j].CreationTimestamp })
	return append(out, own[:min(len(own), 50)]...), nil
}

// ---- Cloud Billing Catalog API ----

type skuPage struct {
	Skus          []sku  `json:"skus"`
	NextPageToken string `json:"nextPageToken"`
}

type sku struct {
	Description string `json:"description"`
	Category    struct {
		ResourceFamily string `json:"resourceFamily"`
		ResourceGroup  string `json:"resourceGroup"`
		UsageType      string `json:"usageType"`
	} `json:"category"`
	ServiceRegions []string `json:"serviceRegions"`
	PricingInfo    []struct {
		PricingExpression struct {
			UsageUnit   string `json:"usageUnit"`
			TieredRates []struct {
				UnitPrice struct {
					CurrencyCode string  `json:"currencyCode"`
					Units        flexInt `json:"units"`
					Nanos        int64   `json:"nanos"`
				} `json:"unitPrice"`
			} `json:"tieredRates"`
		} `json:"pricingExpression"`
	} `json:"pricingInfo"`
}

// price is the highest USD tier price of the SKU in unit.
func (s sku) price(unit string) (*big.Rat, bool) {
	var best *big.Rat
	for _, pi := range s.PricingInfo {
		if pi.PricingExpression.UsageUnit != unit {
			continue
		}
		for _, t := range pi.PricingExpression.TieredRates {
			u := t.UnitPrice
			if u.CurrencyCode != "USD" || u.Units < 0 || u.Nanos < 0 {
				continue
			}
			v := new(big.Rat).Add(new(big.Rat).SetInt64(int64(u.Units)), big.NewRat(u.Nanos, 1_000_000_000))
			if best == nil || v.Cmp(best) > 0 {
				best = v
			}
		}
	}
	return best, best != nil && best.Sign() > 0
}

// skuExcluded are description words of SKUs that are not on-demand list
// prices of predefined machine types.
var skuExcluded = []string{"spot", "preemptible", "custom", "sole tenancy", "commit", "reserved", "extended",
	"premium", "dws", "flex", "calendar", "confidential"}

// classifySKU tells which price a SKU carries: "core" and "ram" of a
// machine family (descriptions "<FAMILY> [vendor] Instance Core|Ram
// running in <area>"), "disk" (zonal pd-balanced capacity) or "windows"
// (per-vCPU Windows Server license).
func classifySKU(s sku) (kind, fam string) {
	if s.Category.UsageType != "OnDemand" {
		return "", ""
	}
	d := strings.ToLower(s.Description)
	for _, w := range skuExcluded {
		if strings.Contains(d, w) {
			return "", ""
		}
	}
	switch s.Category.ResourceFamily {
	case "License":
		if strings.Contains(d, "windows server") && strings.Contains(d, "(cpu cost)") {
			return "windows", ""
		}
	case "Storage":
		if strings.HasPrefix(d, "balanced pd capacity") {
			return "disk", ""
		}
	case "Compute":
		d = strings.TrimPrefix(d, "tau ")
		f, rest, _ := strings.Cut(d, " ")
		switch {
		case strings.Contains(rest, "instance core"):
			return "core", f
		case strings.Contains(rest, "instance ram"):
			return "ram", f
		}
	}
	return "", ""
}

// priceBook holds USD list prices: per vCPU-hour and GiB-hour by machine
// family and region, pd-balanced per GiB-month by region, and the Windows
// license per vCPU-hour.
type priceBook struct {
	core, ram map[string]map[string]*big.Rat
	disk      map[string]*big.Rat
	windows   *big.Rat
}

func maxRat(cur, v *big.Rat) *big.Rat {
	if cur == nil || v.Cmp(cur) > 0 {
		return v
	}
	return cur
}

func (pb *priceBook) add(s sku) {
	kind, fam := classifySKU(s)
	put := func(m map[string]map[string]*big.Rat, unit string) {
		v, ok := s.price(unit)
		if !ok {
			return
		}
		if m[fam] == nil {
			m[fam] = map[string]*big.Rat{}
		}
		for _, r := range s.ServiceRegions {
			m[fam][r] = maxRat(m[fam][r], v)
		}
	}
	switch kind {
	case "core":
		put(pb.core, "h")
	case "ram":
		put(pb.ram, "GiBy.h")
	case "disk":
		if v, ok := s.price("GiBy.mo"); ok {
			for _, r := range s.ServiceRegions {
				pb.disk[r] = maxRat(pb.disk[r], v)
			}
		}
	case "windows":
		if v, ok := s.price("h"); ok {
			pb.windows = maxRat(pb.windows, v)
		}
	}
}

// ratMicros converts USD r times mult to micro-USD, rounding up
// (estimates never understate).
func ratMicros(r *big.Rat, mult int64) (int64, bool) {
	v := new(big.Rat).Mul(r, new(big.Rat).SetInt64(mult*1_000_000))
	q, m := new(big.Int).QuoRem(v.Num(), v.Denom(), new(big.Int))
	if m.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() || q.Sign() <= 0 {
		return 0, false
	}
	return q.Int64(), true
}

// monthly is the on-demand monthly list price of a machine type in region:
// (billed vCPUs × core price + GiB × RAM price) × 730 h, plus the Windows
// license per vCPU for os "windows" (not offered on shared-core types).
func (pb *priceBook) monthly(t typeInfo, region, os string) (int64, bool) {
	fam := family(t.name)
	core, ok1 := pb.core[fam][region]
	ram, ok2 := pb.ram[fam][region]
	if !ok1 || !ok2 {
		return 0, false
	}
	cores := new(big.Rat).SetInt64(int64(t.vcpu))
	if t.shared {
		f, ok := sharedCores[t.name]
		if !ok {
			return 0, false
		}
		cores = f
	}
	hourly := new(big.Rat).Mul(cores, core)
	hourly.Add(hourly, new(big.Rat).Mul(big.NewRat(int64(t.memMiB), 1024), ram))
	if os == "windows" {
		if t.shared || pb.windows == nil {
			return 0, false
		}
		hourly.Add(hourly, new(big.Rat).Mul(new(big.Rat).SetInt64(int64(t.vcpu)), pb.windows))
	}
	return ratMicros(hourly, hoursPerMonth)
}

// priceBook reads Compute Engine's public SKUs (cached for PriceTTL).
func (p *Provider) priceBook(ctx context.Context, a *account) (*priceBook, error) {
	p.mu.Lock()
	if e, ok := p.prices[a.ck]; ok && p.opts.Now().Before(e.expires) {
		p.mu.Unlock()
		return e.p, nil
	}
	p.mu.Unlock()
	pb := &priceBook{core: map[string]map[string]*big.Rat{}, ram: map[string]map[string]*big.Rat{}, disk: map[string]*big.Rat{}}
	next := ""
	for range maxPages {
		q := url.Values{"currencyCode": {"USD"}, "pageSize": {"5000"}}
		if next != "" {
			q.Set("pageToken", next)
		}
		var page skuPage
		if err := p.c.do(ctx, a, "billing", http.MethodGet, "services/"+computeServiceID+"/skus", q, nil, &page); err != nil {
			return nil, err
		}
		for _, s := range page.Skus {
			pb.add(s)
		}
		if next = page.NextPageToken; next == "" {
			break
		}
	}
	p.mu.Lock()
	p.prices[a.ck] = cachedPrices{p: pb, expires: p.opts.Now().Add(p.opts.PriceTTL)}
	p.mu.Unlock()
	return pb, nil
}

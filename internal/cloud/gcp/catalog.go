package gcp

import (
	"cmp"
	"context"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Boot disks and price conversion.
const (
	diskType   = "pd-balanced"
	diskMinGiB = 10
	diskMaxGiB = 65536
	// hoursPerMonth converts hourly list prices (Google bills 730 h/month).
	hoursPerMonth = 730
	// ImageLabel marks a project's own images to offer (for example images
	// with Eridian preinstalled).
	ImageLabel = "eridian-image"
	maxPages   = 200
)

// imageFamilies are the public images the v1 catalog offers (latest of
// each family). Catalog v2 offers every family of publicImageProjects.
var imageFamilies = []struct {
	project, family, label string
}{
	{"ubuntu-os-cloud", "ubuntu-2404-lts-amd64", "Ubuntu 24.04 LTS"},
	{"ubuntu-os-cloud", "ubuntu-2404-lts-arm64", "Ubuntu 24.04 LTS"},
	{"windows-cloud", "windows-2022", "Windows Server 2022 Datacenter"},
}

// regionNames are display names (the Compute API has none); unknown
// regions show their ID.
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
	"asia-southeast1": "Singapore", "asia-southeast2": "Jakarta", "asia-southeast3": "Bangkok",
	"australia-southeast1": "Sydney", "australia-southeast2": "Melbourne", "us-central2": "Oklahoma",
}

// regionGeography groups a region by its name prefix.
func regionGeography(region string) string {
	switch p, _, _ := strings.Cut(region, "-"); p {
	case "us", "northamerica":
		return "North America"
	case "southamerica":
		return "South America"
	case "europe":
		return "Europe"
	case "me":
		return "Middle East"
	case "africa":
		return "Africa"
	case "asia", "australia":
		return "Asia Pacific"
	}
	return ""
}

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

// current reports whether the image is READY and not deprecated (catalog
// listings; typed references may still name deprecated images).
func (im gceImage) current() bool {
	return im.Status == "READY" && (im.Deprecated == nil || im.Deprecated.State == "" || im.Deprecated.State == "ACTIVE")
}

func (im gceImage) deprecation() string {
	if im.Deprecated == nil || im.Deprecated.State == "ACTIVE" {
		return ""
	}
	return im.Deprecated.State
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

// arch is the image architecture as the API reports it; images that
// predate the field are x86.
func (im gceImage) arch() string {
	if im.Architecture == "ARM64" {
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
	o := apiv1.CloudOption{ID: imageID(im.project, im.Name), Name: fmt.Sprintf("%s · %s (%s)", trim(label), im.arch(), im.Name),
		OS: im.os(), Arch: im.arch(), Eridian: im.eridian(), Family: im.curatedFamily(), PackageFormat: im.packageFormat(),
		Publisher: im.publisher(), Version: im.version(), Source: apiv1.ImageAccount}
	if publicProject(im.project) {
		o.Source = apiv1.ImageOfficial
	}
	return o
}

// eridian reports whether the image is one of the project's own images
// labelled eridian-image (Eridian preinstalled).
func (im gceImage) eridian() bool {
	_, ok := im.Labels[ImageLabel]
	return ok && !publicProject(im.project)
}

// typeInfo is a machine type as the catalog uses it.
type typeInfo struct {
	name         string
	vcpu, memMiB int
	shared       bool
	arch         string
	gpus         int
	gpuType      string // accelerator type, e.g. nvidia-l4
}

func family(machineType string) string {
	f, _, _ := strings.Cut(machineType, "-")
	return f
}

// gceMachineType is a Compute Engine machine type.
type gceMachineType struct {
	Name         string `json:"name"`
	GuestCpus    int    `json:"guestCpus"`
	MemoryMb     int    `json:"memoryMb"`
	IsSharedCpu  bool   `json:"isSharedCpu"`
	Architecture string `json:"architecture"`
	Accelerators []struct {
		GuestAcceleratorType  string `json:"guestAcceleratorType"`
		GuestAcceleratorCount int    `json:"guestAcceleratorCount"`
	} `json:"accelerators"`
	Deprecated *struct {
		State string `json:"state"`
	} `json:"deprecated"`
}

// info converts mt; ok is false for deprecated or malformed types. The
// architecture comes from the API (ARM64 for every Arm type; types that
// predate the field are x86).
func (mt gceMachineType) info() (typeInfo, bool) {
	if mt.GuestCpus <= 0 || mt.MemoryMb <= 0 || !machineTypeRe.MatchString(mt.Name) ||
		(mt.Deprecated != nil && mt.Deprecated.State != "" && mt.Deprecated.State != "ACTIVE") {
		return typeInfo{}, false
	}
	info := typeInfo{name: mt.Name, vcpu: mt.GuestCpus, memMiB: mt.MemoryMb, shared: mt.IsSharedCpu, arch: "amd64"}
	if mt.Architecture == "ARM64" {
		info.arch = "arm64"
	}
	for _, a := range mt.Accelerators {
		if a.GuestAcceleratorCount > 0 {
			info.gpus += a.GuestAcceleratorCount
			info.gpuType = a.GuestAcceleratorType
		}
	}
	return info, true
}

// familyLabels describe machine families for readable size names.
var familyLabels = map[string]string{
	"e2": "E2 general purpose", "n1": "N1 general purpose", "n2": "N2 general purpose", "n2d": "N2D general purpose (AMD)",
	"n4": "N4 general purpose", "n4d": "N4D general purpose (AMD)", "n4a": "N4A general purpose (Arm)",
	"c3": "C3 general purpose", "c3d": "C3D general purpose (AMD)", "c4": "C4 general purpose",
	"c4a": "C4A general purpose (Arm)", "c4d": "C4D general purpose (AMD)", "t2d": "Tau T2D (AMD)", "t2a": "Tau T2A (Arm)",
	"f1": "F1 shared-core", "g1": "G1 shared-core", "c2": "C2 compute-optimized", "c2d": "C2D compute-optimized (AMD)",
	"h3": "H3 compute-optimized", "h4d": "H4D compute-optimized (AMD)", "m1": "M1 memory-optimized", "m2": "M2 memory-optimized",
	"m3": "M3 memory-optimized", "m4": "M4 memory-optimized", "x4": "X4 memory-optimized", "z3": "Z3 storage-optimized",
	"a2": "A2 accelerator-optimized", "a3": "A3 accelerator-optimized", "a4": "A4 accelerator-optimized",
	"a4x": "A4X accelerator-optimized (Arm)", "g2": "G2 accelerator-optimized", "g4": "G4 accelerator-optimized",
}

// familyLabel is the readable family of a machine type.
func familyLabel(machineType string) string {
	f := family(machineType)
	if l := familyLabels[f]; l != "" {
		return l
	}
	return strings.ToUpper(f)
}

// gpuModel is a readable accelerator name ("nvidia-tesla-a100" -> "NVIDIA A100").
func gpuModel(acc string) string {
	var out []string
	for _, w := range strings.Split(acc, "-") {
		switch w {
		case "", "tesla":
		case "nvidia":
			out = append(out, "NVIDIA")
		default:
			out = append(out, strings.ToUpper(w))
		}
	}
	return strings.Join(out, " ")
}

// gpuKey normalizes an accelerator type or a GPU SKU description so both
// match ("nvidia-h100-80gb" and "Nvidia H100 80GB GPU" -> "80gb h100").
func gpuKey(s string) string {
	var words []string
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}) {
		if w != "nvidia" && w != "tesla" && w != "gpu" {
			words = append(words, w)
		}
	}
	sort.Strings(words)
	return strings.Join(words, " ")
}

// sizeName is a readable size label: "n2-standard-4 · N2 general purpose ·
// 4 vCPU · 16 GiB", with GPUs and shared cores noted.
func sizeName(info typeInfo) string {
	cpu := fmt.Sprintf("%d vCPU", info.vcpu)
	if info.shared {
		cpu += " (shared)"
	}
	name := fmt.Sprintf("%s · %s · %s · %s", info.name, familyLabel(info.name), cpu, memLabel(info.memMiB))
	if info.gpus > 0 {
		name += fmt.Sprintf(" · %d× %s", info.gpus, gpuModel(info.gpuType))
	}
	return name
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
			if !ok || hyperdiskOnly(t) {
				continue
			}
			for _, os := range []string{"linux", "windows"} {
				if os == "windows" && info.arch != "amd64" {
					continue
				}
				if m, ok := pb.monthly(info, r, os); ok {
					sz := sizeOf(info, z, os)
					sz.MonthlyUSDMicros = m
					out.Sizes = append(out.Sizes, sz)
				}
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

// zoneInfo is a zone as zones.list reports it.
type zoneInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Status      string `json:"status"`
	Region      string `json:"region"`
	Deprecated  *struct {
		State string `json:"state"`
	} `json:"deprecated"`
}

func (z zoneInfo) up() bool {
	return z.Status == "UP" && (z.Deprecated == nil || z.Deprecated.State == "" || z.Deprecated.State == "ACTIVE")
}

// state says why a zone is not up.
func (z zoneInfo) state() string {
	if z.Status != "UP" {
		return cmp.Or(strings.ToLower(z.Status), "not up")
	}
	return strings.ToLower(z.Deprecated.State)
}

// listZones returns every zone of the project (zones.list, paginated).
func (p *Provider) listZones(ctx context.Context, a *account) (map[string]zoneInfo, error) {
	out := map[string]zoneInfo{}
	next := ""
	for range maxPages {
		q := url.Values{"maxResults": {"500"}}
		if next != "" {
			q.Set("pageToken", next)
		}
		var page struct {
			Items         []zoneInfo `json:"items"`
			NextPageToken string     `json:"nextPageToken"`
		}
		if err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/zones", q, nil, &page); err != nil {
			return nil, err
		}
		for _, z := range page.Items {
			if zoneRe.MatchString(z.Name) {
				out[z.Name] = z
			}
		}
		if next = page.NextPageToken; next == "" {
			break
		}
	}
	return out, nil
}

// zones returns the zones the v1 catalog offers: the listed ones (must be
// UP) or every zone that is UP.
func (p *Provider) zones(ctx context.Context, a *account) ([]string, error) {
	all, err := p.listZones(ctx, a)
	if err != nil {
		return nil, err
	}
	var out []string
	if len(a.Zones) > 0 {
		seen := map[string]bool{}
		for _, z := range a.Zones {
			if !all[z].up() {
				return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "gcp: zone %s is not available to project %s", z, a.project).WithField("data.zones"))
			}
			if !seen[z] {
				seen[z] = true
				out = append(out, z)
			}
		}
	} else {
		for z, info := range all {
			if info.up() {
				out = append(out, z)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// machineTypes returns the v1 catalog's machine types by zone (one
// aggregated list filtered by name, paginated).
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
				MachineTypes []gceMachineType `json:"machineTypes"`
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
				info, ok := mt.info()
				if !ok || !wanted[mt.Name] {
					continue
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
// 50 of the project's own images labelled eridian-image (newest first).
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
	"premium", "dws", "flex", "calendar", "confidential", "workstation"}

// skuFamilyAliases name the families whose SKU descriptions do not start
// with the family ("Compute optimized Core running in Americas" is C2).
var skuFamilyAliases = []struct{ prefix, family string }{
	{"compute optimized ", "c2"},
	{"memory-optimized ", "m1"},
	{"memory optimized ", "m1"},
}

// classifySKU tells which price a SKU carries: "core" and "ram" of a
// machine family (descriptions "<FAMILY> [vendor] Instance Core|Ram
// running in <area>", plus the C2/M1 aliases), "gpu" (per GPU-hour; fam is
// the gpuKey of the model), "disk" (zonal pd-balanced capacity) or
// "windows" (per-vCPU Windows Server license).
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
		if s.Category.ResourceGroup == "GPU" {
			model, _, ok := strings.Cut(d, " running in ")
			if ok && strings.HasSuffix(model, " gpu") {
				return "gpu", gpuKey(model)
			}
			return "", ""
		}
		d = strings.TrimPrefix(d, "tau ")
		var f, rest string
		for _, al := range skuFamilyAliases {
			if r, ok := strings.CutPrefix(d, al.prefix); ok {
				f, rest = al.family, "instance "+strings.TrimPrefix(r, "instance ")
				break
			}
		}
		if f == "" {
			f, rest, _ = strings.Cut(d, " ")
		}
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
// family and region, per GPU-hour by GPU model and region, pd-balanced per
// GiB-month by region, and the Windows license per vCPU-hour.
type priceBook struct {
	core, ram, gpu map[string]map[string]*big.Rat
	disk           map[string]*big.Rat
	windows        *big.Rat
}

func newPriceBook() *priceBook {
	return &priceBook{core: map[string]map[string]*big.Rat{}, ram: map[string]map[string]*big.Rat{},
		gpu: map[string]map[string]*big.Rat{}, disk: map[string]*big.Rat{}}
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
	case "gpu":
		put(pb.gpu, "h")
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
// (billed vCPUs × core price + GiB × RAM price + GPUs × GPU price) × 730 h,
// plus the Windows license per vCPU for os "windows" (not offered on
// shared-core types). A component without a list price leaves the type
// unpriced, so an estimate never understates.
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
	if t.gpus > 0 {
		g, ok := pb.gpu[gpuKey(t.gpuType)][region]
		if !ok {
			return 0, false
		}
		hourly.Add(hourly, new(big.Rat).Mul(new(big.Rat).SetInt64(int64(t.gpus)), g))
	}
	if os == "windows" {
		if t.shared || pb.windows == nil {
			return 0, false
		}
		hourly.Add(hourly, new(big.Rat).Mul(new(big.Rat).SetInt64(int64(t.vcpu)), pb.windows))
	}
	return ratMicros(hourly, hoursPerMonth)
}

// priceBook reads Compute Engine's public SKUs (every family, GPUs, disks,
// licenses), cached for PriceTTL (default 24h). The SKU list is global, so
// one download serves every region's prices; concurrent loads for the same
// credential wait for the first instead of downloading again.
func (p *Provider) priceBook(ctx context.Context, a *account) (*priceBook, error) {
	cached := func() *priceBook {
		p.mu.Lock()
		defer p.mu.Unlock()
		if e, ok := p.prices[a.ck]; ok && p.opts.Now().Before(e.expires) {
			return e.p
		}
		return nil
	}
	if pb := cached(); pb != nil {
		return pb, nil
	}
	p.mu.Lock()
	load := p.priceLoads[a.ck]
	if load == nil {
		load = &sync.Mutex{}
		p.priceLoads[a.ck] = load
	}
	p.mu.Unlock()
	load.Lock()
	defer load.Unlock()
	if pb := cached(); pb != nil {
		return pb, nil
	}
	pb := newPriceBook()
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

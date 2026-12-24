package vultr

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Catalog (contract v49 §4). Units as Vultr documents them on GET /plans:
// ram in MB (Vultr's MB are MiB: 1gb plans carry 1024), disk in GB and
// bandwidth (monthly traffic) in GB. Vultr's plan names count 1024 GB per
// TB (bandwidth 1024 is sold as "1 TB"), so both are read as binary units:
// disk GB = GiB, bandwidth GB = 2^30 bytes. That reading is not stated in
// Vultr's API reference (evidence: unverified unit).

// PublicNetwork is the only network: the instance's public IPv4 and IPv6.
const PublicNetwork = "public"

// plan is one GET /plans entry.
type plan struct {
	ID             string                  `json:"id"`
	VCPU           int                     `json:"vcpu_count"`
	RAM            int                     `json:"ram"`
	Disk           int                     `json:"disk"`
	DiskCount      int                     `json:"disk_count"`
	Bandwidth      int64                   `json:"bandwidth"`
	MonthlyCost    float64                 `json:"monthly_cost"`
	Type           string                  `json:"type"`
	Locations      []string                `json:"locations"`
	CPUVendor      string                  `json:"cpu_vendor"`
	StorageType    string                  `json:"storage_type"`
	GPUBrand       string                  `json:"gpu_brand"`
	DeployOnDemand *bool                   `json:"deploy_ondemand"`
	LocationCost   map[string]locationCost `json:"location_cost"`
	InvoiceType    string                  `json:"invoice_type"`
}

type locationCost struct {
	MonthlyCost float64 `json:"monthly_cost"`
}

type meta struct {
	Total int `json:"total"`
	Links struct {
		Next string `json:"next"`
	} `json:"links"`
}

// offered reports whether a plan is offered and, if not, why (for tests
// and logs). Not offered: the free plan, IPv6-only plans (-v6), GPU
// plans, plans whose boot disk is block storage (vx1: needs block
// devices), plans not deployable on demand (preemptible-only) and plans
// without a monthly price.
func (pl plan) offered() (bool, string) {
	switch {
	case strings.HasSuffix(pl.ID, "-free") || pl.MonthlyCost <= 0:
		return false, "free plan"
	case strings.HasSuffix(pl.ID, "-v6"):
		return false, "IPv6-only plan (no public IPv4 for the controller to reach)"
	case pl.GPUBrand != "" && pl.GPUBrand != "none":
		return false, "GPU plan"
	case pl.StorageType != "" && pl.StorageType != "local_storage":
		return false, "boot disk on block storage"
	case pl.DeployOnDemand != nil && !*pl.DeployOnDemand:
		return false, "not deployable on demand"
	case pl.Disk <= 0 || pl.VCPU <= 0 || pl.RAM <= 0:
		return false, "incomplete plan"
	}
	return true, ""
}

// monthlyMicros is the plan's monthly USD price in region: location_cost
// wins where Vultr lists one.
func (pl plan) monthlyMicros(region string) int64 {
	c := pl.MonthlyCost
	if lc, ok := pl.LocationCost[region]; ok && lc.MonthlyCost > 0 {
		c = lc.MonthlyCost
	}
	return int64(math.Round(c * 1e6))
}

// GiB is 2^30 bytes.
const GiB = int64(1) << 30

func (pl plan) size(region string) apiv1.CloudSize {
	z := apiv1.CloudSize{ID: pl.ID, Type: pl.ID, Family: pl.Type, VCPU: pl.VCPU, MemoryMiB: pl.RAM, Arch: "amd64",
		IncludedDiskGiB: pl.Disk, MonthlyUSDMicros: pl.monthlyMicros(region), PriceState: apiv1.PriceKnown, Regions: []string{region}}
	traffic := ""
	if pl.Bandwidth > 0 {
		b := pl.Bandwidth * GiB
		z.IncludedTrafficBytes = &b
		traffic = " · " + humanGB(pl.Bandwidth) + " traffic"
	}
	z.Name = fmt.Sprintf("%s · %d vCPU · %s RAM · %d GB disk%s", pl.ID, pl.VCPU, humanMB(pl.RAM), pl.Disk, traffic)
	return z
}

func humanMB(mb int) string {
	if mb%1024 == 0 {
		return strconv.Itoa(mb/1024) + " GB"
	}
	if mb > 1024 {
		return strconv.FormatFloat(float64(mb)/1024, 'f', 1, 64) + " GB"
	}
	return strconv.Itoa(mb) + " MB"
}

func humanGB(gb int64) string {
	if gb >= 1024 && gb%1024 == 0 {
		return strconv.FormatInt(gb/1024, 10) + " TB"
	}
	if gb >= 1024 {
		return strconv.FormatFloat(float64(gb)/1024, 'f', 1, 64) + " TB"
	}
	return strconv.FormatInt(gb, 10) + " GB"
}

type cachedPlans struct {
	plans []plan
	until time.Time
}

// listPlans returns every plan (cursor paged), cached for CatalogTTL.
func (p *Provider) listPlans(ctx context.Context, a *account) ([]plan, error) {
	p.mu.Lock()
	c, ok := p.plans[a.ck]
	p.mu.Unlock()
	if ok && p.opts.Now().Before(c.until) {
		return c.plans, nil
	}
	var out []plan
	err := restapi.Cursor(ctx, 50, func(ctx context.Context, cursor string) (string, error) {
		var page struct {
			Plans []plan `json:"plans"`
			Meta  meta   `json:"meta"`
		}
		q := url.Values{"per_page": {"500"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if err := a.c.Do(ctx, http.MethodGet, "/plans", q, nil, &page); err != nil {
			return "", err
		}
		out = append(out, page.Plans...)
		return page.Meta.Links.Next, nil
	})
	if err != nil {
		return nil, classify(err)
	}
	p.mu.Lock()
	p.plans[a.ck] = cachedPlans{plans: out, until: p.opts.Now().Add(p.opts.CatalogTTL)}
	p.mu.Unlock()
	return out, nil
}

// availability lists the plans in stock in region (never cached: it is
// what decides "sold out").
func (p *Provider) availability(ctx context.Context, a *account, region string) (map[string]bool, error) {
	var av struct {
		Plans []string `json:"available_plans"`
	}
	if err := a.c.Do(ctx, http.MethodGet, "/regions/"+url.PathEscape(region)+"/availability", nil, nil, &av); err != nil {
		if restapi.Status(err) == http.StatusNotFound {
			return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "vultr: region %q does not exist", region).WithField("region"))
		}
		return nil, classify(err)
	}
	out := map[string]bool{}
	for _, id := range av.Plans {
		out[id] = true
	}
	return out, nil
}

// region is one GET /regions entry.
type region struct {
	ID        string   `json:"id"`
	City      string   `json:"city"`
	Country   string   `json:"country"`
	Continent string   `json:"continent"`
	Options   []string `json:"options"`
}

var regionRe = regexp.MustCompile(`^[a-z]{2,8}$`)

func (p *Provider) listRegions(ctx context.Context, a *account) ([]region, error) {
	var out []region
	err := restapi.Cursor(ctx, 20, func(ctx context.Context, cursor string) (string, error) {
		var page struct {
			Regions []region `json:"regions"`
			Meta    meta     `json:"meta"`
		}
		q := url.Values{"per_page": {"500"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if err := a.c.Do(ctx, http.MethodGet, "/regions", q, nil, &page); err != nil {
			return "", err
		}
		out = append(out, page.Regions...)
		return page.Meta.Links.Next, nil
	})
	if err != nil {
		return nil, classify(err)
	}
	return out, nil
}

// Regions implements cloud.RegionalProvider. Every Vultr region is open
// to every account (no opt-in regions).
func (p *Provider) Regions(ctx context.Context, cred cloud.Credential) ([]apiv1.CloudRegionInfo, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	rs, err := p.listRegions(ctx, a)
	if err != nil {
		return nil, err
	}
	out := make([]apiv1.CloudRegionInfo, 0, len(rs))
	for _, r := range rs {
		out = append(out, apiv1.CloudRegionInfo{ID: r.ID, Name: regionName(r), Geography: r.Continent, Available: true})
	}
	return out, nil
}

func regionName(r region) string {
	if r.Country == "" {
		return r.City
	}
	return r.City + " (" + r.Country + ")"
}

// ---- images ----

// osEntry is one GET /os entry.
type osEntry struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Arch   string `json:"arch"`
	Family string `json:"family"`
}

type cachedImages struct {
	list  []osEntry
	until time.Time
}

func (p *Provider) listOS(ctx context.Context, a *account) ([]osEntry, error) {
	p.mu.Lock()
	c, ok := p.images[a.ck]
	p.mu.Unlock()
	if ok && p.opts.Now().Before(c.until) {
		return c.list, nil
	}
	var out []osEntry
	err := restapi.Cursor(ctx, 20, func(ctx context.Context, cursor string) (string, error) {
		var page struct {
			OS   []osEntry `json:"os"`
			Meta meta      `json:"meta"`
		}
		q := url.Values{"per_page": {"500"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if err := a.c.Do(ctx, http.MethodGet, "/os", q, nil, &page); err != nil {
			return "", err
		}
		out = append(out, page.OS...)
		return page.Meta.Links.Next, nil
	})
	if err != nil {
		return nil, classify(err)
	}
	p.mu.Lock()
	p.images[a.ck] = cachedImages{list: out, until: p.opts.Now().Add(p.opts.CatalogTTL)}
	p.mu.Unlock()
	return out, nil
}

// distro maps a Vultr OS family to the package format Eridian installs
// and the curated family prefix ("" when none). Families not listed are
// not Linux servers Eridian creates (Windows, BSD, ISO, snapshots, apps).
var distros = map[string]struct {
	format, family string
	disabled       string // apiv1 reason: listed but cannot be picked
}{
	"ubuntu":        {"deb", "ubuntu", ""},
	"debian":        {"deb", "debian", ""},
	"almalinux":     {"rpm", "almalinux", ""},
	"rockylinux":    {"rpm", "rocky", ""},
	"centos":        {"rpm", "", ""},
	"fedora":        {"rpm", "", ""},
	"opensuse":      {"rpm", "opensuse-leap", ""},
	"archlinux":     {"", "", apiv1.ReasonNoPackage},
	"alpinelinux":   {"", "", apiv1.ReasonNoPackage},
	"flatcar":       {"", "", apiv1.ReasonNoPackage},
	"fedora-coreos": {"", "", apiv1.ReasonNoPackage},
}

var versionRe = regexp.MustCompile(`\b(\d+(?:\.\d+)?)\b`)

// image describes a Vultr OS as a catalog image; ok is false for OSes
// that are not Linux server images.
func image(o osEntry, region string) (apiv1.CloudOption, bool) {
	d, ok := distros[o.Family]
	if !ok || o.ID <= 0 {
		return apiv1.CloudOption{}, false
	}
	arch := "amd64"
	if o.Arch == "arm64" || o.Arch == "aarch64" {
		arch = "arm64"
	}
	im := apiv1.CloudOption{ID: strconv.Itoa(o.ID), Name: o.Name, OS: "linux", Arch: arch, Source: apiv1.ImageOfficial,
		PackageFormat: d.format, Publisher: "Vultr"}
	if region != "" {
		im.Regions = []string{region}
	}
	if v := versionRe.FindString(o.Name); v != "" {
		im.Version = v
		if d.family != "" {
			want := d.family + "-" + v
			if d.family != "ubuntu" {
				want = d.family + "-" + strings.SplitN(v, ".", 2)[0]
			}
			for _, f := range apiv1.CloudImageFamilies {
				if f.ID == want {
					im.Family = want
				}
			}
		}
	}
	if d.disabled != "" {
		im.Disabled, im.Reason = true, d.disabled
		im.Detail = "Eridian has no package for " + o.Name + " (deb or rpm needed)"
	}
	return im, true
}

// images lists the Linux images of region (Vultr OS images are offered in
// every region).
func (p *Provider) imageList(ctx context.Context, a *account, region string) ([]apiv1.CloudOption, error) {
	list, err := p.listOS(ctx, a)
	if err != nil {
		return nil, err
	}
	var out []apiv1.CloudOption
	for _, o := range list {
		if im, ok := image(o, region); ok {
			out = append(out, im)
		}
	}
	return out, nil
}

// ResolveImage implements cloud.RegionalProvider: ref is a Vultr OS ID.
func (p *Provider) ResolveImage(ctx context.Context, cred cloud.Credential, region, ref string) (apiv1.CloudOption, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	return p.resolve(ctx, a, region, ref)
}

func (p *Provider) resolve(ctx context.Context, a *account, region, ref string) (apiv1.CloudOption, error) {
	id, err := strconv.Atoi(strings.TrimSpace(ref))
	if err != nil || id <= 0 {
		return apiv1.CloudOption{}, invalid("image", "%q is not a Vultr OS ID (a number from GET /os)", ref)
	}
	list, err := p.listOS(ctx, a)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	for _, o := range list {
		if o.ID != id {
			continue
		}
		im, ok := image(o, region)
		if !ok {
			return apiv1.CloudOption{}, invalid("image", "%s (%s) is not a Linux server image Eridian can use: Vultr servers are Linux only", ref, o.Name)
		}
		return im, nil
	}
	return apiv1.CloudOption{}, invalid("image", "OS %s is not offered by Vultr", ref)
}

// diskBounds is the boot disk type: always included in the plan.
func diskBounds(sizes []apiv1.CloudSize) apiv1.CloudDisk {
	d := apiv1.CloudDisk{Type: "local-ssd (included in the plan)", MinGiB: 1, MaxGiB: 1}
	for _, z := range sizes {
		d.MaxGiB = max(d.MaxGiB, z.IncludedDiskGiB)
	}
	return d
}

// RegionCatalog implements cloud.RegionalProvider: every offered plan of
// region (sold-out ones listed disabled), Linux images and the public
// network. Prices are included (USD).
func (p *Provider) RegionCatalog(ctx context.Context, cred cloud.Credential, reg string) (cloud.RegionOffer, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	if !regionRe.MatchString(reg) {
		return cloud.RegionOffer{}, invalid("region", "%q is not a Vultr region ID", reg)
	}
	plans, err := p.listPlans(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	stock, err := p.availability(ctx, a, reg)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	o := cloud.RegionOffer{Currency: "USD", PricesIncluded: true,
		Networks: []apiv1.CloudOption{{ID: PublicNetwork, Name: "Public internet (IPv4 and IPv6)", Regions: []string{reg}}}}
	for _, pl := range plans {
		if ok, _ := pl.offered(); !ok || !slices.Contains(pl.Locations, reg) {
			continue
		}
		z := pl.size(reg)
		if !stock[pl.ID] {
			z.Disabled, z.Reason = true, apiv1.ReasonUnavailable
			z.Detail = "sold out in " + reg + " (Vultr availability)"
		}
		o.Sizes = append(o.Sizes, z)
	}
	o.Disk = diskBounds(o.Sizes)
	if o.Images, err = p.imageList(ctx, a, reg); err != nil {
		return cloud.RegionOffer{}, err
	}
	return o, nil
}

// RegionPrices implements cloud.RegionalProvider (prices are included in
// RegionCatalog; this serves the same numbers).
func (p *Provider) RegionPrices(ctx context.Context, cred cloud.Credential, reg string) (cloud.RegionPrices, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.RegionPrices{}, err
	}
	plans, err := p.listPlans(ctx, a)
	if err != nil {
		return cloud.RegionPrices{}, err
	}
	out := cloud.RegionPrices{Sizes: map[string]int64{}}
	for _, pl := range plans {
		if ok, _ := pl.offered(); ok && slices.Contains(pl.Locations, reg) {
			out.Sizes[pl.ID] = pl.monthlyMicros(reg)
		}
	}
	return out, nil
}

// Catalog implements the v1 catalog over every region.
func (p *Provider) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	rs, err := p.listRegions(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	plans, err := p.listPlans(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	c := apiv1.CloudCatalog{Provider: apiv1.CloudVultr, Currency: "USD"}
	var ids []string
	for _, r := range rs {
		c.Regions = append(c.Regions, apiv1.CloudRegion{ID: r.ID, Name: regionName(r)})
		ids = append(ids, r.ID)
		c.Networks = append(c.Networks, apiv1.CloudOption{ID: PublicNetwork, Name: "Public internet (IPv4 and IPv6)", Regions: []string{r.ID}})
	}
	for _, pl := range plans {
		if ok, _ := pl.offered(); !ok {
			continue
		}
		// v1 sizes carry one price: list the plan once per distinct
		// price, with the regions it applies to.
		byPrice := map[int64][]string{}
		var order []int64
		for _, r := range pl.Locations {
			if !slices.Contains(ids, r) {
				continue
			}
			m := pl.monthlyMicros(r)
			if _, seen := byPrice[m]; !seen {
				order = append(order, m)
			}
			byPrice[m] = append(byPrice[m], r)
		}
		for _, m := range order {
			z := pl.size(byPrice[m][0])
			z.Regions = byPrice[m]
			if len(order) > 1 {
				z.ID = pl.ID + "@" + byPrice[m][0]
			}
			c.Sizes = append(c.Sizes, z)
		}
	}
	list, err := p.listOS(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	for _, o := range list {
		if im, ok := image(o, ""); ok && !im.Disabled {
			c.Images = append(c.Images, im)
		}
	}
	c.Disk = diskBounds(c.Sizes)
	return c, nil
}

// planOf finds an offered plan by ID (a v1 "<plan>@<region>" ID too).
func (p *Provider) planOf(ctx context.Context, a *account, id, reg string) (plan, error) {
	id, _, _ = strings.Cut(id, "@")
	plans, err := p.listPlans(ctx, a)
	if err != nil {
		return plan{}, err
	}
	for _, pl := range plans {
		if pl.ID != id {
			continue
		}
		if ok, why := pl.offered(); !ok {
			return plan{}, invalid("size", "plan %s is not offered (%s)", id, why)
		}
		if !slices.Contains(pl.Locations, reg) {
			return plan{}, invalid("size", "plan %s is not offered in %s", id, reg)
		}
		return pl, nil
	}
	return plan{}, invalid("size", "plan %q does not exist", id)
}

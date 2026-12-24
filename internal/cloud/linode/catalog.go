package linode

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Catalog (catalog v2). Units as documented for GET /linode/types:
// memory and disk in MB (Linode's MB are MiB: the 25600 MB Nanode disk is
// sold as 25 GB), transfer in GB per month (decimal: 1000 GB is sold as
// 1 TB, and it adds to the account's pooled transfer), prices in USD with
// region_prices overriding price per region. Every type includes its
// disk. Linode runs x86-64 only, so every size and image is amd64.

// Region capabilities a region needs to be offered.
const (
	CapLinodes  = "Linodes"
	CapMetadata = "Metadata"
	CapFirewall = "Cloud Firewall"
	CapGPU      = "GPU Linodes"
	CapPremium  = "Premium Plans"
)

// RequiredRegionCapabilities must all be listed by an offered region.
func RequiredRegionCapabilities() []string { return []string{CapLinodes, CapMetadata, CapFirewall} }

// NetworkPublic is the only network: the public interface (IPv4 + IPv6).
const NetworkPublic = "public"

// ImageTag marks the account's images with Eridian preinstalled.
const ImageTag = "eridian-image"

// CloudInitCapability is the image capability needed for user data.
const CloudInitCapability = "cloud-init"

type lRegion struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Country      string   `json:"country"`
	Capabilities []string `json:"capabilities"`
	Status       string   `json:"status"`
	SiteType     string   `json:"site_type"`
}

type lPrice struct {
	Hourly  *float64 `json:"hourly"`
	Monthly *float64 `json:"monthly"`
}

type lRegionPrice struct {
	ID      string   `json:"id"`
	Monthly *float64 `json:"monthly"`
}

type lType struct {
	ID                 string         `json:"id"`
	Label              string         `json:"label"`
	Class              string         `json:"class"`
	Price              lPrice         `json:"price"`
	RegionPrices       []lRegionPrice `json:"region_prices"`
	Memory             int            `json:"memory"`
	Disk               int            `json:"disk"`
	Transfer           int            `json:"transfer"`
	VCPUs              int            `json:"vcpus"`
	GPUs               int            `json:"gpus"`
	AcceleratedDevices int            `json:"accelerated_devices"`
	Successor          *string        `json:"successor"`
}

type lImage struct {
	ID           string          `json:"id"`
	Label        string          `json:"label"`
	Vendor       *string         `json:"vendor"`
	Status       string          `json:"status"`
	Deprecated   bool            `json:"deprecated"`
	IsPublic     bool            `json:"is_public"`
	IsShared     bool            `json:"is_shared"`
	Capabilities []string        `json:"capabilities"`
	Tags         []string        `json:"tags"`
	Regions      json.RawMessage `json:"regions"`
}

type lAvailability struct {
	Region    string `json:"region"`
	Plan      string `json:"plan"`
	Available bool   `json:"available"`
}

// regionUsable says why a region cannot be offered ("" when it can).
func regionUsable(r lRegion) string {
	if r.SiteType != "" && r.SiteType != "core" {
		return "a distributed site (site_type " + r.SiteType + ")"
	}
	var miss []string
	for _, c := range RequiredRegionCapabilities() {
		if !slices.Contains(r.Capabilities, c) {
			miss = append(miss, c)
		}
	}
	if len(miss) > 0 {
		return "lacks " + strings.Join(miss, ", ") + " (needed for first-boot data and the server's firewall)"
	}
	if r.Status != "" && r.Status != "ok" {
		return "status " + r.Status
	}
	return ""
}

var geography = map[string]string{
	"us": "North America", "ca": "North America", "mx": "North America",
	"br": "South America", "cl": "South America", "co": "South America",
	"gb": "Europe", "de": "Europe", "fr": "Europe", "nl": "Europe", "se": "Europe", "it": "Europe", "es": "Europe", "pl": "Europe",
	"jp": "Asia Pacific", "sg": "Asia Pacific", "in": "Asia Pacific", "id": "Asia Pacific", "au": "Asia Pacific", "kr": "Asia Pacific", "my": "Asia Pacific",
	"za": "Africa", "ae": "Middle East",
}

// Regions implements cloud.RegionalProvider: core regions; those without
// Linodes, Metadata or Cloud Firewall (or not ok) are listed unavailable
// (reason restricted). Distributed sites are left out.
func (p *Provider) Regions(ctx context.Context, cred cloud.Credential) ([]apiv1.CloudRegionInfo, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	c, err := p.client(a)
	if err != nil {
		return nil, err
	}
	regions, err := list[lRegion](ctx, c, "/regions")
	if err != nil {
		return nil, classify(err)
	}
	var out []apiv1.CloudRegionInfo
	for _, r := range regions {
		if r.SiteType != "" && r.SiteType != "core" {
			continue
		}
		info := apiv1.CloudRegionInfo{ID: r.ID, Name: cmpOr(r.Label, r.ID), Geography: geography[strings.ToLower(r.Country)], Available: true}
		if why := regionUsable(r); why != "" {
			info.Available, info.Reason, info.Detail = false, apiv1.RegionRestricted, "Linode region "+r.ID+" "+why
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

var regionRe = regexp.MustCompile(`^[a-z]{2}-[a-z0-9-]{2,30}$`)

// region reads one region and checks it can be offered.
func (p *Provider) region(ctx context.Context, c *restapi.Client, id string) (lRegion, error) {
	if !regionRe.MatchString(id) {
		return lRegion{}, invalid("region", "%q is not a Linode region ID", id)
	}
	var r lRegion
	if err := c.Do(ctx, http.MethodGet, "/regions/"+id, nil, nil, &r); err != nil {
		if restapi.Status(err) == http.StatusNotFound {
			return lRegion{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "linode: region %q does not exist", id).WithField("region"))
		}
		return lRegion{}, classify(err)
	}
	if why := regionUsable(r); why != "" {
		return lRegion{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "linode: region %s is not offered: it %s", id, why).WithField("region"))
	}
	return r, nil
}

// monthlyMicros is the type's monthly USD price in region (micro-USD).
func (t lType) monthlyMicros(region string) (int64, bool) {
	for _, rp := range t.RegionPrices {
		if rp.ID == region && rp.Monthly != nil {
			return int64(math.Round(*rp.Monthly * 1e6)), true
		}
	}
	if t.Price.Monthly == nil {
		return 0, false
	}
	return int64(math.Round(*t.Price.Monthly * 1e6)), true
}

// GB is the decimal gigabyte Linode transfer is counted in.
const GB = int64(1_000_000_000)

// size converts a type for region.
func (t lType) size(r lRegion, sold map[string]bool) (apiv1.CloudSize, bool) {
	switch {
	case t.Class == "gpu" && !slices.Contains(r.Capabilities, CapGPU):
		return apiv1.CloudSize{}, false
	case t.Class == "premium" && !slices.Contains(r.Capabilities, CapPremium):
		return apiv1.CloudSize{}, false
	}
	gib := t.Disk / 1024
	z := apiv1.CloudSize{ID: t.ID, Type: t.ID, Family: t.Class, VCPU: t.VCPUs, MemoryMiB: t.Memory, Arch: "amd64", OS: "",
		GPUs: t.GPUs, Accelerated: t.GPUs > 0 || t.AcceleratedDevices > 0, IncludedDiskGiB: gib, Regions: []string{r.ID},
		Name: fmt.Sprintf("%s · %d vCPU · %s · %d GiB disk", cmpOr(t.Label, t.ID), t.VCPUs, memName(t.Memory), gib)}
	if t.Transfer > 0 {
		b := int64(t.Transfer) * GB
		z.IncludedTrafficBytes = &b
	}
	if m, ok := t.monthlyMicros(r.ID); ok {
		z.MonthlyUSDMicros, z.PriceState = m, apiv1.PriceKnown
	} else {
		z.PriceState = apiv1.PriceUnavailable
	}
	if sold[t.ID] {
		z.Disabled, z.Reason, z.Detail = true, apiv1.ReasonUnavailable, "sold out in "+r.ID+" (Linode region availability)"
	}
	if t.Successor != nil && *t.Successor != "" {
		z.Detail = joinDetail(z.Detail, "deprecated; successor "+*t.Successor)
	}
	return z, true
}

func joinDetail(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

func memName(mib int) string {
	if mib%1024 == 0 {
		return fmt.Sprintf("%d GiB", mib/1024)
	}
	return fmt.Sprintf("%d MiB", mib)
}

// soldOut lists the plans the region reports unavailable. The documented
// per-region answer is an array of {region, plan, available}; an envelope
// with data is accepted too. Failures are not fatal: no plan is marked.
func (p *Provider) soldOut(ctx context.Context, c *restapi.Client, region string) map[string]bool {
	var raw json.RawMessage
	out := map[string]bool{}
	if err := c.Do(ctx, http.MethodGet, "/regions/"+region+"/availability", nil, nil, &raw); err != nil {
		p.log.Info("linode: region availability not read", "region", region, "err", classify(err))
		return out
	}
	var items []lAvailability
	if json.Unmarshal(raw, &items) != nil {
		var pg page[lAvailability]
		if json.Unmarshal(raw, &pg) != nil {
			return out
		}
		items = pg.Data
	}
	for _, it := range items {
		if !it.Available && (it.Region == "" || it.Region == region) {
			out[it.Plan] = true
		}
	}
	return out
}

// RegionCatalog implements cloud.RegionalProvider.
func (p *Provider) RegionCatalog(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionOffer, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	c, err := p.client(a)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	r, err := p.region(ctx, c, region)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	types, err := list[lType](ctx, c, "/linode/types")
	if err != nil {
		return cloud.RegionOffer{}, classify(err)
	}
	images, err := list[lImage](ctx, c, "/images")
	if err != nil {
		return cloud.RegionOffer{}, classify(err)
	}
	return offer(r, types, images, p.soldOut(ctx, c, region)), nil
}

// offer builds one region's offer.
func offer(r lRegion, types []lType, images []lImage, sold map[string]bool) cloud.RegionOffer {
	o := cloud.RegionOffer{Currency: "USD", PricesIncluded: true,
		Networks: []apiv1.CloudOption{{ID: NetworkPublic, Name: "Public internet (IPv4 and IPv6)", Regions: []string{r.ID}}}}
	minD, maxD := 0, 0
	for _, t := range types {
		z, ok := t.size(r, sold)
		if !ok {
			continue
		}
		o.Sizes = append(o.Sizes, z)
		if minD == 0 || z.IncludedDiskGiB < minD {
			minD = z.IncludedDiskGiB
		}
		maxD = max(maxD, z.IncludedDiskGiB)
	}
	o.Disk = apiv1.CloudDisk{Type: "local-ssd", MinGiB: max(minD, 1), MaxGiB: max(maxD, 1)}
	for _, im := range images {
		if opt, ok := imageOption(im, r.ID); ok {
			o.Images = append(o.Images, opt)
		}
	}
	return o
}

// RegionPrices implements cloud.RegionalProvider (prices come with the
// offer; this is only used by callers that ask anyway).
func (p *Provider) RegionPrices(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionPrices, error) {
	o, err := p.RegionCatalog(ctx, cred, region)
	if err != nil {
		return cloud.RegionPrices{}, err
	}
	out := cloud.RegionPrices{Sizes: map[string]int64{}}
	for _, z := range o.Sizes {
		if z.PriceState == apiv1.PriceKnown {
			out.Sizes[z.ID] = z.MonthlyUSDMicros
		}
	}
	return out, nil
}

var imageRefRe = regexp.MustCompile(`^(linode|private|shared)/[A-Za-z0-9._-]{1,64}$`)

// ResolveImage implements cloud.RegionalProvider: linode/<distribution>,
// private/<id> or shared/<id>.
func (p *Provider) ResolveImage(ctx context.Context, cred cloud.Credential, region, ref string) (apiv1.CloudOption, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	if !imageRefRe.MatchString(ref) {
		return apiv1.CloudOption{}, invalid("image", "%q is not a Linode image ID (linode/<distribution>, private/<id>)", ref)
	}
	c, err := p.client(a)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	im, err := getImage(ctx, c, ref)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	opt, ok := imageOption(im, region)
	if !ok {
		return apiv1.CloudOption{}, invalid("image", "image %s is not available in %s", ref, region)
	}
	if opt.Disabled {
		return apiv1.CloudOption{}, invalid("image", "image %s cannot be used: %s", ref, opt.Detail)
	}
	opt.Source = cmpOr(opt.Source, apiv1.ImageSpecific)
	return opt, nil
}

func getImage(ctx context.Context, c *restapi.Client, ref string) (lImage, error) {
	var im lImage
	if err := c.Do(ctx, http.MethodGet, "/images/"+ref, nil, nil, &im); err != nil {
		if restapi.Status(err) == http.StatusNotFound {
			return lImage{}, invalid("image", "image %s does not exist or is not shared with this account", ref)
		}
		return lImage{}, classify(err)
	}
	return im, nil
}

// imageRegions are the regions a private image is in (public images:
// nil = every region). Private images list [{region, status}].
func (im lImage) regions() []string {
	if len(im.Regions) == 0 || string(im.Regions) == "null" {
		return nil
	}
	var objs []struct {
		Region string `json:"region"`
		Status string `json:"status"`
	}
	if json.Unmarshal(im.Regions, &objs) == nil {
		var out []string
		for _, o := range objs {
			if o.Status == "" || o.Status == "available" {
				out = append(out, o.Region)
			}
		}
		return out
	}
	var ids []string
	_ = json.Unmarshal(im.Regions, &ids)
	return ids
}

var distroRe = regexp.MustCompile(`^([a-z-]+?)(\d+(?:\.\d+)?)?$`)

// distro maps an image to its curated family and package format. ok is
// false for distributions Eridian ships no package for.
func distro(im lImage) (family, format string, ok bool) {
	name := strings.ToLower(strings.TrimPrefix(im.ID, "linode/"))
	vendor := ""
	if im.Vendor != nil {
		vendor = strings.ToLower(*im.Vendor)
	}
	if !im.IsPublic { // private/shared: guess from the label
		name = strings.ToLower(im.Label)
	}
	m := distroRe.FindStringSubmatch(name)
	base, ver := name, ""
	if m != nil {
		base, ver = m[1], m[2]
	}
	major, _, _ := strings.Cut(ver, ".")
	pick := func(id string) string {
		if _, ok := apiv1.ImageFamily(id); ok {
			return id
		}
		return ""
	}
	has := func(s string) bool { return strings.Contains(name, s) || strings.Contains(vendor, s) }
	switch {
	case has("ubuntu"):
		return pick("ubuntu-" + ver), "deb", true
	case has("debian"):
		return pick("debian-" + major), "deb", true
	case has("kali"):
		return "", "deb", true
	case has("almalinux"):
		return pick("almalinux-" + major), "rpm", true
	case has("rocky"):
		return pick("rocky-" + major), "rpm", true
	case has("opensuse"):
		return pick("opensuse-leap-" + major), "rpm", true
	case has("centos"), has("fedora"), has("rhel"), has("red hat"):
		return "", "rpm", true
	case base == "" || !im.IsPublic:
		return "", "", true // unknown private image: the engine decides
	}
	return "", "", false
}

// imageOption converts an image usable in region (false: not offered
// there or not ready).
func imageOption(im lImage, region string) (apiv1.CloudOption, bool) {
	if im.Status != "" && im.Status != "available" {
		return apiv1.CloudOption{}, false
	}
	regs := im.regions()
	if regs != nil && !slices.Contains(regs, region) {
		return apiv1.CloudOption{}, false
	}
	opt := apiv1.CloudOption{ID: im.ID, Name: cmpOr(im.Label, im.ID), OS: "linux", Arch: "amd64", Regions: []string{region}}
	switch {
	case im.IsPublic:
		opt.Source = apiv1.ImageOfficial
		if im.Vendor != nil {
			opt.Publisher = *im.Vendor
		}
	case im.IsShared || strings.HasPrefix(im.ID, "shared/"):
		opt.Source = apiv1.ImageShared
	default:
		opt.Source = apiv1.ImageAccount
		opt.Eridian = slices.Contains(im.Tags, ImageTag)
	}
	family, format, ok := distro(im)
	opt.Family, opt.PackageFormat = family, format
	switch {
	case !slices.Contains(im.Capabilities, CloudInitCapability):
		opt.Disabled, opt.Reason, opt.Detail = true, apiv1.ReasonUnsupported, "the image does not support cloud-init, so the Metadata service cannot run the first-boot data"
	case !ok:
		opt.Disabled, opt.Reason, opt.Detail = true, apiv1.ReasonNoPackage, "Eridian ships deb and rpm packages only"
	case im.Deprecated:
		opt.Detail = "deprecated by Akamai"
	}
	return opt, true
}

// Catalog implements cloud.Provider (v1): every offered region with its
// sizes and images.
func (p *Provider) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	c, err := p.client(a)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	regions, err := list[lRegion](ctx, c, "/regions")
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	types, err := list[lType](ctx, c, "/linode/types")
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	images, err := list[lImage](ctx, c, "/images")
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	cat := apiv1.CloudCatalog{Provider: apiv1.CloudLinode, Currency: "USD"}
	minD, maxD := 0, 0
	for _, r := range regions {
		if regionUsable(r) != "" {
			continue
		}
		cat.Regions = append(cat.Regions, apiv1.CloudRegion{ID: r.ID, Name: cmpOr(r.Label, r.ID)})
		o := offer(r, types, images, nil)
		for _, z := range o.Sizes {
			if z.Disabled || z.PriceState != apiv1.PriceKnown {
				continue
			}
			cat.Sizes = append(cat.Sizes, z)
		}
		for _, im := range o.Images {
			if !im.Disabled {
				cat.Images = append(cat.Images, im)
			}
		}
		cat.Networks = append(cat.Networks, o.Networks...)
		if minD == 0 || o.Disk.MinGiB < minD {
			minD = o.Disk.MinGiB
		}
		maxD = max(maxD, o.Disk.MaxGiB)
	}
	cat.Disk = apiv1.CloudDisk{Type: "local-ssd", MinGiB: max(minD, 1), MaxGiB: max(maxD, 1)}
	return cat, nil
}

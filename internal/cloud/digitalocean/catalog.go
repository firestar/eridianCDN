package digitalocean

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Catalog (contract v49 section 4, CS6 catalog v2). Regions come from GET
// /v2/regions (a region lists the sizes it can create right now), sizes from
// GET /v2/sizes (slug, vcpus, memory MB, disk GB included with the plan,
// transfer TB included per month, price_monthly USD, regions offered),
// public distributions from GET /v2/images?type=distribution, the team's own
// images from GET /v2/images?private=true and VPCs from GET /v2/vpcs. Prices
// are part of the size list, so offers carry them (PricesIncluded).
//
// Units: memory is MB (MiB-sized: 1024, 2048 …) and used as MiB; disk is the
// plan's boot disk in GB, used as GiB; transfer is in TB where DigitalOcean's
// pricing counts 1 TB as 1,000 GiB (the 0.5 TB size includes "500 GiB"), so
// included_traffic_bytes = transfer × 1000 × 2^30. Every Droplet size is
// x86-64 (amd64).

type doRegion struct {
	Slug      string   `json:"slug"`
	Name      string   `json:"name"`
	Available bool     `json:"available"`
	Sizes     []string `json:"sizes"`
	Features  []string `json:"features"`
}

type doSize struct {
	Slug         string   `json:"slug"`
	Memory       int      `json:"memory"`
	VCPUs        int      `json:"vcpus"`
	Disk         int      `json:"disk"`
	Transfer     float64  `json:"transfer"`
	PriceMonthly float64  `json:"price_monthly"`
	Regions      []string `json:"regions"`
	Available    bool     `json:"available"`
	Description  string   `json:"description"`
	GPUInfo      *struct {
		Count int    `json:"count"`
		Model string `json:"model"`
	} `json:"gpu_info"`
}

type doImage struct {
	ID           int      `json:"id"`
	Slug         string   `json:"slug"`
	Distribution string   `json:"distribution"`
	Name         string   `json:"name"`
	Public       bool     `json:"public"`
	Type         string   `json:"type"`
	Status       string   `json:"status"`
	MinDiskSize  int      `json:"min_disk_size"`
	Regions      []string `json:"regions"`
	Tags         []string `json:"tags"`
}

type doVPC struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Region  string `json:"region"`
	IPRange string `json:"ip_range"`
	Default bool   `json:"default"`
}

// DefaultNetwork is the network option meaning the region's default VPC
// (the Droplet is created without vpc_uuid).
const DefaultNetwork = "default"

// GiB is 2^30 bytes.
const GiB = int64(1) << 30

func (p *Provider) regions(ctx context.Context, a *account) ([]doRegion, error) {
	var out []doRegion
	err := list(ctx, a, "/regions", nil, func(r *struct {
		Regions []doRegion `json:"regions"`
		Links   links      `json:"links"`
	}) *links {
		return &r.Links
	}, func(r *struct {
		Regions []doRegion `json:"regions"`
		Links   links      `json:"links"`
	}) {
		out = append(out, r.Regions...)
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out, err
}

func (p *Provider) sizes(ctx context.Context, a *account) ([]doSize, error) {
	type page struct {
		Sizes []doSize `json:"sizes"`
		Links links    `json:"links"`
	}
	var out []doSize
	err := list(ctx, a, "/sizes", nil, func(r *page) *links { return &r.Links }, func(r *page) { out = append(out, r.Sizes...) })
	return out, err
}

func (p *Provider) images(ctx context.Context, a *account, q url.Values) ([]doImage, error) {
	type page struct {
		Images []doImage `json:"images"`
		Links  links     `json:"links"`
	}
	var out []doImage
	err := list(ctx, a, "/images", q, func(r *page) *links { return &r.Links }, func(r *page) { out = append(out, r.Images...) })
	return out, err
}

func (p *Provider) vpcs(ctx context.Context, a *account) ([]doVPC, error) {
	type page struct {
		VPCs  []doVPC `json:"vpcs"`
		Links links   `json:"links"`
	}
	var out []doVPC
	err := list(ctx, a, "/vpcs", nil, func(r *page) *links { return &r.Links }, func(r *page) { out = append(out, r.VPCs...) })
	return out, err
}

// geography of a region by its city prefix.
func geography(slug string) string {
	switch strings.TrimRight(slug, "0123456789") {
	case "nyc", "sfo", "tor", "atl", "ric":
		return "North America"
	case "ams", "lon", "fra":
		return "Europe"
	case "sgp", "blr":
		return "Asia Pacific"
	case "syd":
		return "Oceania"
	}
	return ""
}

// Regions lists every region; regions not accepting new Droplets are
// listed unavailable (restricted).
func (p *Provider) Regions(ctx context.Context, cred cloud.Credential) ([]apiv1.CloudRegionInfo, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	rs, err := p.regions(ctx, a)
	if err != nil {
		return nil, classify(err)
	}
	out := make([]apiv1.CloudRegionInfo, 0, len(rs))
	for _, r := range rs {
		info := apiv1.CloudRegionInfo{ID: r.Slug, Name: r.Slug + " · " + r.Name, Geography: geography(r.Slug), Available: r.Available}
		if !r.Available {
			info.Reason, info.Detail = apiv1.RegionRestricted, "DigitalOcean does not accept new Droplets in "+r.Slug
		}
		out = append(out, info)
	}
	return out, nil
}

func usdMicros(v float64) int64 { return int64(math.Round(v * 1e6)) }

func traffic(tb float64) *int64 {
	if tb <= 0 {
		return nil // not listed: unknown, never "none included"
	}
	b := int64(math.Round(tb * 1000 * float64(GiB)))
	return &b
}

// family of a size: its plan line from the slug prefix.
func sizeFamily(z doSize) string {
	slug := z.Slug
	switch {
	case strings.HasPrefix(slug, "gpu-"):
		return "gpu"
	case strings.HasPrefix(slug, "so"):
		return "storage-optimized"
	case strings.HasPrefix(slug, "m"):
		return "memory-optimized"
	case strings.HasPrefix(slug, "c"):
		return "cpu-optimized"
	case strings.HasPrefix(slug, "g"):
		return "general-purpose"
	case strings.HasPrefix(slug, "s"):
		return "basic"
	}
	return strings.ToLower(z.Description)
}

func memName(mb int) string {
	if mb%1024 == 0 {
		return strconv.Itoa(mb/1024) + " GiB"
	}
	return strconv.Itoa(mb) + " MiB"
}

// cloudSize is size z offered in region r.
func cloudSize(z doSize, r doRegion) apiv1.CloudSize {
	s := apiv1.CloudSize{ID: z.Slug, Type: z.Slug, Family: sizeFamily(z), VCPU: z.VCPUs, MemoryMiB: z.Memory, Arch: "amd64", OS: "linux",
		MonthlyUSDMicros: usdMicros(z.PriceMonthly), PriceState: apiv1.PriceKnown, Regions: []string{r.Slug},
		IncludedDiskGiB: z.Disk, IncludedTrafficBytes: traffic(z.Transfer)}
	s.Name = fmt.Sprintf("%s · %d vCPU · %s · %d GB disk", z.Slug, z.VCPUs, memName(z.Memory), z.Disk)
	if z.Transfer > 0 {
		s.Name += " · " + strconv.FormatFloat(z.Transfer, 'f', -1, 64) + " TB transfer"
	}
	if z.GPUInfo != nil && z.GPUInfo.Count > 0 {
		s.GPUs, s.GPUModel, s.Accelerated = z.GPUInfo.Count, z.GPUInfo.Model, true
	}
	switch {
	case !r.Available:
		s.Disabled, s.Reason, s.Detail = true, apiv1.ReasonUnavailable, "DigitalOcean does not accept new Droplets in "+r.Slug
	case !z.Available || !slices.Contains(r.Sizes, z.Slug):
		s.Disabled, s.Reason, s.Detail = true, apiv1.ReasonUnavailable,
			"DigitalOcean lists "+z.Slug+" for "+r.Slug+" but cannot create it there right now (sold out or not offered to this team)"
	}
	return s
}

var (
	ubuntuRe = regexp.MustCompile(`^ubuntu-([0-9]{2})-([0-9]{2})-x64$`)
	debianRe = regexp.MustCompile(`^debian-([0-9]{1,2})-x64$`)
	rockyRe  = regexp.MustCompile(`^rockylinux-([0-9]{1,2})-x64$`)
	almaRe   = regexp.MustCompile(`^almalinux-([0-9]{1,2})-x64$`)
)

// imageFamily maps a public distribution slug to a curated family.
func imageFamily(slug string) string {
	if m := ubuntuRe.FindStringSubmatch(slug); m != nil {
		return "ubuntu-" + strings.TrimLeft(m[1], "0") + "." + m[2]
	}
	if m := debianRe.FindStringSubmatch(slug); m != nil {
		return "debian-" + m[1]
	}
	if m := rockyRe.FindStringSubmatch(slug); m != nil {
		return "rocky-" + m[1]
	}
	if m := almaRe.FindStringSubmatch(slug); m != nil {
		return "almalinux-" + m[1]
	}
	return ""
}

// packageFormat of a distribution name ("" when unknown).
func packageFormat(dist string) string {
	d := strings.ToLower(dist)
	switch {
	case strings.Contains(d, "ubuntu"), strings.Contains(d, "debian"):
		return "deb"
	case strings.Contains(d, "rocky"), strings.Contains(d, "alma"), strings.Contains(d, "centos"), strings.Contains(d, "fedora"),
		strings.Contains(d, "red hat"), strings.Contains(d, "rhel"):
		return "rpm"
	}
	return ""
}

// imageOption describes an image. Public images map to curated families;
// distributions without one (Fedora, CentOS Stream …) are listed disabled.
// The team's own images are usable when their distribution's package format
// is known.
func imageOption(im doImage, id string) apiv1.CloudOption {
	o := apiv1.CloudOption{ID: id, OS: "linux", Arch: "amd64", Regions: slices.Clone(im.Regions)}
	o.Name = strings.TrimSpace(im.Distribution + " " + im.Name)
	if im.Public {
		o.Source, o.Publisher = apiv1.ImageOfficial, "DigitalOcean"
		if fam := imageFamily(im.Slug); fam != "" {
			if f, ok := apiv1.ImageFamily(fam); ok {
				o.Family, o.PackageFormat, o.Version = f.ID, f.PackageFormat, strings.TrimPrefix(f.ID, strings.SplitN(f.ID, "-", 2)[0]+"-")
				return o
			}
		}
		o.PackageFormat = packageFormat(im.Distribution)
		o.Disabled, o.Reason, o.Detail = true, apiv1.ReasonUnsupported, im.Distribution+" is not one of the Linux families Eridian supports"
		return o
	}
	o.Source = apiv1.ImageAccount
	o.Name += " · " + im.Type
	o.Eridian = slices.Contains(im.Tags, ImageTag)
	o.PackageFormat = packageFormat(im.Distribution)
	if o.PackageFormat == "" {
		o.Disabled, o.Reason, o.Detail = true, apiv1.ReasonUnsupported,
			"the image's distribution ("+im.Distribution+") is not a Linux Eridian supports"
	}
	return o
}

func imageID(im doImage) string {
	if im.Public && im.Slug != "" {
		return im.Slug
	}
	return strconv.Itoa(im.ID)
}

// regionOffer builds one region's offer from the lists.
func regionOffer(r doRegion, sizes []doSize, imgs []doImage, vpcs []doVPC) cloud.RegionOffer {
	o := cloud.RegionOffer{Currency: "USD", PricesIncluded: true}
	minDisk, maxDisk := 0, 0
	for _, z := range sizes {
		if !slices.Contains(z.Regions, r.Slug) {
			continue
		}
		o.Sizes = append(o.Sizes, cloudSize(z, r))
		if minDisk == 0 || z.Disk < minDisk {
			minDisk = z.Disk
		}
		maxDisk = max(maxDisk, z.Disk)
	}
	o.Disk = apiv1.CloudDisk{Type: "plan-ssd", MinGiB: max(minDisk, 1), MaxGiB: max(maxDisk, 1)}
	for _, im := range imgs {
		if im.Status != "" && im.Status != "available" || !slices.Contains(im.Regions, r.Slug) {
			continue
		}
		opt := imageOption(im, imageID(im))
		opt.Regions = []string{r.Slug}
		o.Images = append(o.Images, opt)
	}
	o.Networks = append(o.Networks, apiv1.CloudOption{ID: DefaultNetwork, Name: "Default VPC of " + r.Slug, Regions: []string{r.Slug}})
	for _, v := range vpcs {
		if v.Region == r.Slug && !v.Default && uuidRe.MatchString(v.ID) {
			o.Networks = append(o.Networks, apiv1.CloudOption{ID: v.ID, Name: v.Name + " · " + v.IPRange, Regions: []string{r.Slug}})
		}
	}
	return o
}

// RegionCatalog lists one region's sizes (prices and included disk and
// transfer), images and VPCs.
func (p *Provider) RegionCatalog(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionOffer, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	r, err := p.region(ctx, a, region)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	sizes, err := p.sizes(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, classify(err)
	}
	imgs, err := p.allImages(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, classify(err)
	}
	vpcs, err := p.vpcs(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, classify(err)
	}
	return regionOffer(r, sizes, imgs, vpcs), nil
}

func (p *Provider) allImages(ctx context.Context, a *account) ([]doImage, error) {
	pub, err := p.images(ctx, a, url.Values{"type": {"distribution"}})
	if err != nil {
		return nil, err
	}
	own, err := p.images(ctx, a, url.Values{"private": {"true"}})
	if err != nil {
		return nil, err
	}
	return append(pub, own...), nil
}

func (p *Provider) region(ctx context.Context, a *account, region string) (doRegion, error) {
	if !regionRe.MatchString(region) {
		return doRegion{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "digitalocean: %q is not a region slug (for example nyc3)", region).WithField("region"))
	}
	rs, err := p.regions(ctx, a)
	if err != nil {
		return doRegion{}, classify(err)
	}
	for _, r := range rs {
		if r.Slug == region {
			return r, nil
		}
	}
	return doRegion{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "digitalocean: region %s does not exist", region).WithField("region"))
}

// RegionPrices returns the sizes' list prices (offers already carry them).
func (p *Provider) RegionPrices(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionPrices, error) {
	o, err := p.RegionCatalog(ctx, cred, region)
	if err != nil {
		return cloud.RegionPrices{}, err
	}
	out := cloud.RegionPrices{Sizes: map[string]int64{}}
	for _, z := range o.Sizes {
		out.Sizes[z.ID] = z.MonthlyUSDMicros
	}
	return out, nil
}

// getImage reads one image by slug or ID.
func (p *Provider) getImage(ctx context.Context, a *account, ref string) (doImage, error) {
	if !slugRe.MatchString(ref) && !idRe.MatchString(ref) {
		return doImage{}, invalid("image", "digitalocean: %q is not an image slug or ID", ref)
	}
	var out struct {
		Image doImage `json:"image"`
	}
	err := a.c.Do(ctx, http.MethodGet, "/images/"+url.PathEscape(ref), nil, nil, &out)
	if restapi.Status(err) == http.StatusNotFound {
		return doImage{}, invalid("image", "digitalocean: image %s does not exist (or is not shared with this team)", ref)
	}
	if err != nil {
		return doImage{}, classify(err)
	}
	return out.Image, nil
}

// ResolveImage validates a typed image slug or numeric ID in region.
func (p *Provider) ResolveImage(ctx context.Context, cred cloud.Credential, region, ref string) (apiv1.CloudOption, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	im, err := p.getImage(ctx, a, ref)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	if !slices.Contains(im.Regions, region) {
		return apiv1.CloudOption{}, invalid("image", "digitalocean: image %s is not available in %s", ref, region)
	}
	o := imageOption(im, ref)
	o.Regions, o.Source = []string{region}, apiv1.ImageSpecific
	return o, nil
}

// Catalog is the v1 catalog: every available region with its sizes,
// images and networks.
func (p *Provider) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	rs, err := p.regions(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	sizes, err := p.sizes(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	imgs, err := p.allImages(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	vpcs, err := p.vpcs(ctx, a)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	c := apiv1.CloudCatalog{Provider: apiv1.CloudDigitalOcean, Currency: "USD"}
	sizeIdx, imgIdx := map[string]int{}, map[string]int{}
	for _, r := range rs {
		if !r.Available {
			continue
		}
		c.Regions = append(c.Regions, apiv1.CloudRegion{ID: r.Slug, Name: r.Name})
		o := regionOffer(r, sizes, imgs, vpcs)
		for _, z := range o.Sizes {
			if z.Disabled {
				continue
			}
			if i, ok := sizeIdx[z.ID]; ok {
				c.Sizes[i].Regions = append(c.Sizes[i].Regions, r.Slug)
				continue
			}
			z.PriceState = ""
			sizeIdx[z.ID] = len(c.Sizes)
			c.Sizes = append(c.Sizes, z)
		}
		for _, im := range o.Images {
			if im.Disabled {
				continue
			}
			if i, ok := imgIdx[im.ID]; ok {
				c.Images[i].Regions = append(c.Images[i].Regions, r.Slug)
				continue
			}
			imgIdx[im.ID] = len(c.Images)
			c.Images = append(c.Images, im)
		}
		c.Networks = append(c.Networks, o.Networks[1:]...)
		if c.Disk.MaxGiB == 0 {
			c.Disk = o.Disk
		}
	}
	// "default" means each region's default VPC: one option for all.
	c.Networks = append([]apiv1.CloudOption{{ID: DefaultNetwork, Name: "Default VPC of the region"}}, c.Networks...)
	return c, nil
}

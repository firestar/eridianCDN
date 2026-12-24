package hetzner

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// ---- API shapes (the fields the adapter reads) ----

type pagination struct {
	Meta struct {
		Pagination struct {
			NextPage *int `json:"next_page"`
		} `json:"pagination"`
	} `json:"meta"`
}

func (pg pagination) more() bool {
	return pg.Meta.Pagination.NextPage != nil && *pg.Meta.Pagination.NextPage > 0
}

type hLocation struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Country     string `json:"country"`
	City        string `json:"city"`
	NetworkZone string `json:"network_zone"`
}

type hPrice struct {
	Net   string `json:"net"`
	Gross string `json:"gross"`
}

type hDeprecation struct {
	Announced        string `json:"announced"`
	UnavailableAfter string `json:"unavailable_after"`
}

type hServerType struct {
	ID           int64   `json:"id"`
	Name         string  `json:"name"`
	Description  string  `json:"description"`
	Cores        float64 `json:"cores"`
	Memory       float64 `json:"memory"` // GB as documented (Hetzner sells GiB-sized RAM)
	Disk         float64 `json:"disk"`   // GB as documented
	StorageType  string  `json:"storage_type"`
	CPUType      string  `json:"cpu_type"`
	Category     string  `json:"category"`
	Architecture string  `json:"architecture"` // x86, arm
	Prices       []struct {
		Location        string `json:"location"`
		PriceMonthly    hPrice `json:"price_monthly"`
		IncludedTraffic *int64 `json:"included_traffic"`
	} `json:"prices"`
	// Deprecation (deprecated in the spec in favour of
	// locations[].deprecation) is still read as a fallback.
	Deprecation *hDeprecation `json:"deprecation"`
	Locations   []struct {
		Name        string        `json:"name"`
		Deprecation *hDeprecation `json:"deprecation"`
		Available   *bool         `json:"available"`
	} `json:"locations"`
}

type hImage struct {
	ID           int64             `json:"id"`
	Type         string            `json:"type"` // system, app, snapshot, backup
	Status       string            `json:"status"`
	Name         *string           `json:"name"`
	Description  string            `json:"description"`
	OSFlavor     string            `json:"os_flavor"`
	OSVersion    *string           `json:"os_version"`
	Architecture string            `json:"architecture"`
	Deprecated   *string           `json:"deprecated"`
	DiskSize     float64           `json:"disk_size"`
	Labels       map[string]string `json:"labels"`
}

type hPricing struct {
	Pricing struct {
		Currency   string `json:"currency"`
		PrimaryIPs []struct {
			Type   string `json:"type"`
			Prices []struct {
				Location     string `json:"location"`
				PriceMonthly hPrice `json:"price_monthly"`
			} `json:"prices"`
		} `json:"primary_ips"`
	} `json:"pricing"`
}

// ---- reads ----

func (p *Provider) locations(ctx context.Context, a *account) ([]hLocation, error) {
	var out []hLocation
	err := restapi.Pages(ctx, 0, func(ctx context.Context, page int) (bool, error) {
		var r struct {
			pagination
			Locations []hLocation `json:"locations"`
		}
		if err := a.c.Do(ctx, http.MethodGet, "/locations", pageQuery(page), nil, &r); err != nil {
			return false, err
		}
		out = append(out, r.Locations...)
		return r.more(), nil
	})
	return out, classify(err)
}

func (p *Provider) serverTypes(ctx context.Context, a *account) ([]hServerType, error) {
	var out []hServerType
	err := restapi.Pages(ctx, 0, func(ctx context.Context, page int) (bool, error) {
		var r struct {
			pagination
			ServerTypes []hServerType `json:"server_types"`
		}
		if err := a.c.Do(ctx, http.MethodGet, "/server_types", pageQuery(page), nil, &r); err != nil {
			return false, err
		}
		out = append(out, r.ServerTypes...)
		return r.more(), nil
	})
	return out, classify(err)
}

// images lists available system images and the project's snapshots.
func (p *Provider) images(ctx context.Context, a *account) ([]hImage, error) {
	var out []hImage
	for _, typ := range []string{"system", "snapshot"} {
		err := restapi.Pages(ctx, 0, func(ctx context.Context, page int) (bool, error) {
			q := pageQuery(page)
			q.Set("type", typ)
			q.Set("status", "available")
			var r struct {
				pagination
				Images []hImage `json:"images"`
			}
			if err := a.c.Do(ctx, http.MethodGet, "/images", q, nil, &r); err != nil {
				return false, err
			}
			out = append(out, r.Images...)
			return r.more(), nil
		})
		if err != nil {
			return nil, classify(err)
		}
	}
	return out, nil
}

func (p *Provider) pricing(ctx context.Context, a *account) (hPricing, error) {
	var r hPricing
	err := a.c.Do(ctx, http.MethodGet, "/pricing", nil, nil, &r)
	return r, classify(err)
}

func pageQuery(page int) url.Values {
	return url.Values{"page": {strconv.Itoa(page)}, "per_page": {"50"}}
}

// ---- Validate ----

// Validate checks the token without creating anything billable: it reads
// pricing, locations, server types, images, servers, firewalls, primary
// IPs and SSH keys (each a read the adapter needs), then proves the token
// can write by making sure the project has the no-login SSH key (created
// once, free of charge, labelled eridian-managed; when it exists already
// its labels are written back unchanged). A read-only token fails with
// "Read & Write" missing. What only a server create can show (project
// limits, sold-out types) is reported as unverified, never as passed.
func (p *Provider) Validate(ctx context.Context, cred cloud.Credential) (cloud.Access, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Access{}, err
	}
	pr, err := p.pricing(ctx, a)
	if err != nil {
		return cloud.Access{}, err
	}
	acc := cloud.Access{ProviderAccount: "Hetzner Cloud project of token " + a.fp}
	if pr.Pricing.Currency != "" {
		acc.ProviderAccount += " (prices in " + pr.Pricing.Currency + ")"
	}
	for _, path := range []string{"/locations", "/server_types", "/images", "/servers", "/firewalls", "/primary_ips", "/ssh_keys"} {
		err := a.c.Do(ctx, http.MethodGet, path, url.Values{"per_page": {"1"}}, nil, nil)
		switch {
		case err == nil:
		case hcode(err) == "forbidden":
			acc.Missing = append(acc.Missing, "read "+strings.TrimPrefix(path, "/"))
		default:
			return cloud.Access{}, classify(err)
		}
	}
	if _, err := p.noLoginKey(ctx, a, true); err != nil {
		switch {
		case hcode(err) == "forbidden" || apiv1.CodeOf(err) == apiv1.CodePermissionDenied:
			acc.Missing = append(acc.Missing, PermissionReadWrite)
			acc.Help = append(acc.Help, apiv1.CloudAccessHelp{Item: PermissionReadWrite, URL: "https://console.hetzner.com/",
				Text: "The token is read-only. In the Hetzner Console open the project, Security > API tokens, generate a token with Read & Write permission and update the credential."})
		case apiv1.CodeOf(err) == apiv1.CodeFailedPrecondition:
			return cloud.Access{}, err
		default:
			acc.Unverified = append(acc.Unverified, PermissionReadWrite+" (the write check failed: "+cloud.ErrorMessage(err)+")")
		}
	}
	acc.Unverified = append(acc.Unverified,
		"project limits (Hetzner reports a reached server, core or primary IP limit only when a create exceeds it)",
		"server type stock (a size listed as available can still be sold out when the server is created)")
	return acc, nil
}

// ---- catalog v2 ----

var locRe = regexp.MustCompile(`^[a-z0-9]+(-?[a-z0-9]*)*$`)

func geography(zone string) string {
	switch {
	case strings.HasPrefix(zone, "eu-"):
		return "Europe"
	case strings.HasPrefix(zone, "us-"):
		return "North America"
	case strings.HasPrefix(zone, "ap-"):
		return "Asia Pacific"
	}
	return ""
}

// Regions lists the project's locations (all usable: Hetzner has no
// opt-in locations).
func (p *Provider) Regions(ctx context.Context, cred cloud.Credential) ([]apiv1.CloudRegionInfo, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	locs, err := p.locations(ctx, a)
	if err != nil {
		return nil, err
	}
	out := make([]apiv1.CloudRegionInfo, 0, len(locs))
	for _, l := range locs {
		name := l.City
		if name == "" {
			name = l.Description
		}
		if l.Country != "" {
			name += " (" + l.Country + ")"
		}
		out = append(out, apiv1.CloudRegionInfo{ID: l.Name, Name: name, Geography: geography(l.NetworkZone), Available: true})
	}
	return out, nil
}

// Network is the only network the adapter offers: the public interface
// (IPv4 and IPv6) every server gets.
const Network = "public"

// RegionCatalog lists a location's server types (with prices in the
// project's currency, the plan disk and included traffic), Linux images
// and the public network.
func (p *Provider) RegionCatalog(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionOffer, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	if !locRe.MatchString(region) {
		return cloud.RegionOffer{}, invalid("region", "hetzner: %q is not a location", region)
	}
	locs, err := p.locations(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	found := false
	for _, l := range locs {
		found = found || l.Name == region
	}
	if !found {
		return cloud.RegionOffer{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "location %q is not offered by this project", region).WithField("region"))
	}
	types, err := p.serverTypes(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	imgs, err := p.images(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	pr, err := p.pricing(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	o := cloud.RegionOffer{Currency: pr.Pricing.Currency, PricesIncluded: true,
		Networks: []apiv1.CloudOption{{ID: Network, Name: "Public network (IPv4 and IPv6)", Regions: []string{region}}}}
	if o.Currency == "" {
		return cloud.RegionOffer{}, apiv1.NewError(apiv1.CodeUnavailable, "hetzner: the pricing answer names no currency")
	}
	ipNative, ipKnown := primaryIPPrice(pr, region)
	now := p.opts.Now()
	for _, t := range types {
		if z, ok := offerSize(t, region, now, ipNative, ipKnown); ok {
			o.Sizes = append(o.Sizes, z)
		}
	}
	sort.SliceStable(o.Sizes, func(i, j int) bool { return o.Sizes[i].MonthlyNativeMicros < o.Sizes[j].MonthlyNativeMicros })
	minDisk, maxDisk := 0, 0
	for _, z := range o.Sizes {
		if minDisk == 0 || z.IncludedDiskGiB < minDisk {
			minDisk = z.IncludedDiskGiB
		}
		maxDisk = max(maxDisk, z.IncludedDiskGiB)
	}
	// The boot disk is the plan's local disk: there is no disk price and
	// no disk choice (Volumes are never used as boot disks).
	o.Disk = apiv1.CloudDisk{Type: "plan", MinGiB: max(minDisk, 1), MaxGiB: max(maxDisk, 1)}
	for _, im := range imgs {
		if opt, ok := imageOption(im); ok {
			opt.Regions = []string{region}
			o.Images = append(o.Images, opt)
		}
	}
	return o, nil
}

// primaryIPPrice is the monthly net price of one primary IPv4 plus one
// primary IPv6 in region (every server gets both), in micro-units of the
// project currency.
func primaryIPPrice(pr hPricing, region string) (int64, bool) {
	var total int64
	seen := 0
	for _, t := range pr.Pricing.PrimaryIPs {
		if t.Type != "ipv4" && t.Type != "ipv6" {
			continue
		}
		for _, lp := range t.Prices {
			if lp.Location != region {
				continue
			}
			m, ok := decimalMicros(lp.PriceMonthly.Net)
			if !ok {
				return 0, false
			}
			total += m
			seen++
		}
	}
	return total, seen == 2
}

// offerSize turns a server type into the size offered in region: false
// when it is not offered there or no longer orderable (deprecation past
// unavailable_after). Temporarily unavailable types (locations[].available
// false: sold out) are listed disabled.
func offerSize(t hServerType, region string, now time.Time, ipNative int64, ipKnown bool) (apiv1.CloudSize, bool) {
	var dep *hDeprecation
	available := true
	listed := len(t.Locations) == 0 // older answers without locations[]
	for _, l := range t.Locations {
		if l.Name == region {
			listed, dep = true, l.Deprecation
			if l.Available != nil {
				available = *l.Available
			}
		}
	}
	if dep == nil {
		dep = t.Deprecation
	}
	if !listed {
		return apiv1.CloudSize{}, false
	}
	if dep != nil && dep.UnavailableAfter != "" {
		if at, err := time.Parse(time.RFC3339, dep.UnavailableAfter); err == nil && !now.Before(at) {
			return apiv1.CloudSize{}, false
		}
	}
	priced := false
	var native int64
	var traffic *int64
	for _, pr := range t.Prices {
		if pr.Location != region {
			continue
		}
		m, ok := decimalMicros(pr.PriceMonthly.Net)
		if ok {
			native, priced = m, true
		}
		if pr.IncludedTraffic != nil && *pr.IncludedTraffic > 0 {
			v := *pr.IncludedTraffic
			traffic = &v
		}
	}
	if !priced {
		return apiv1.CloudSize{}, false
	}
	arch := "amd64"
	if t.Architecture == "arm" {
		arch = "arm64"
	}
	z := apiv1.CloudSize{ID: t.Name, Type: t.Name, Family: family(t.Name), VCPU: int(t.Cores), MemoryMiB: int(t.Memory * 1024), Arch: arch,
		OS: "linux", Regions: []string{region}, IncludedDiskGiB: int(t.Disk), IncludedTrafficBytes: traffic, PriceState: apiv1.PriceKnown}
	z.Name = fmt.Sprintf("%s · %d vCPU %s · %s GB · %d GB %s disk", strings.ToUpper(t.Name), z.VCPU, cmpOr(t.CPUType, "shared"),
		strconv.FormatFloat(t.Memory, 'f', -1, 64), int(t.Disk), cmpOr(t.StorageType, "local"))
	if arch == "arm64" {
		z.Name += " (arm64)"
	}
	if ipKnown {
		// Every server gets a primary IPv4 and IPv6, billed on top of
		// the server type.
		z.MonthlyNativeMicros = native + ipNative
		z.Name += " · incl. primary IPv4+IPv6"
	} else {
		z.MonthlyNativeMicros = native
		z.Detail = "the primary IP price of this location is not listed; the server's IPv4 address may cost extra"
	}
	if !available {
		z.Disabled, z.Reason = true, apiv1.ReasonUnavailable
		z.Detail = "temporarily unavailable in this location (sold out)"
	} else if dep != nil {
		z.Detail = joinNote(z.Detail, "deprecated: orderable until "+dep.UnavailableAfter)
	}
	return z, true
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// family is the server type's series: its leading letters ("cpx22" -> "cpx").
func family(name string) string {
	i := strings.IndexFunc(name, func(r rune) bool { return r >= '0' && r <= '9' })
	if i <= 0 {
		return name
	}
	return name[:i]
}

// decimalMicros converts an API decimal string ("4.5900000000") to
// micro-units, rounding half away from zero.
func decimalMicros(s string) (int64, bool) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
	if !ok || r.Sign() < 0 {
		return 0, false
	}
	r.Mul(r, big.NewRat(1_000_000, 1))
	n := new(big.Int).Quo(r.Num(), r.Denom())
	rem := new(big.Int).Rem(r.Num(), r.Denom())
	if new(big.Int).Mul(rem, big.NewInt(2)).Cmp(r.Denom()) >= 0 {
		n.Add(n, big.NewInt(1))
	}
	if !n.IsInt64() {
		return 0, false
	}
	return n.Int64(), true
}

// imageFamily maps a Hetzner os_flavor/os_version to a curated family and
// package format.
func imageFamily(flavor, version string) (fam, format string) {
	major, _, _ := strings.Cut(version, ".")
	switch flavor {
	case "ubuntu":
		return "ubuntu-" + version, "deb"
	case "debian":
		return "debian-" + major, "deb"
	case "rocky":
		return "rocky-" + major, "rpm"
	case "alma":
		return "almalinux-" + major, "rpm"
	case "opensuse":
		return "opensuse-leap-" + major, "rpm"
	case "centos", "fedora":
		return "", "rpm"
	}
	return "", ""
}

// imageOption describes a Hetzner image. IDs are the numeric image IDs
// (names are shared by the x86 and arm builds of a system image).
func imageOption(im hImage) (apiv1.CloudOption, bool) {
	if im.Status != "" && im.Status != "available" {
		return apiv1.CloudOption{}, false
	}
	arch := "amd64"
	if im.Architecture == "arm" {
		arch = "arm64"
	}
	ver := ""
	if im.OSVersion != nil {
		ver = *im.OSVersion
	}
	fam, format := imageFamily(im.OSFlavor, ver)
	if _, ok := apiv1.ImageFamily(fam); !ok {
		fam = ""
	}
	name := im.Description
	if name == "" && im.Name != nil {
		name = *im.Name
	}
	o := apiv1.CloudOption{ID: strconv.FormatInt(im.ID, 10), Name: name + " (" + arch + ")", OS: "linux", Arch: arch, Family: fam,
		PackageFormat: format, Version: ver, Publisher: "Hetzner"}
	switch im.Type {
	case "system":
		o.Source = apiv1.ImageOfficial
	case "snapshot":
		o.Source, o.Publisher = apiv1.ImageAccount, ""
		o.Eridian = im.Labels[ImageLabel] != ""
	default:
		return apiv1.CloudOption{}, false
	}
	if im.Deprecated != nil && *im.Deprecated != "" {
		o.Detail = "deprecated by Hetzner since " + *im.Deprecated
	}
	if format == "" && !o.Eridian {
		o.Disabled, o.Reason = true, apiv1.ReasonUnsupported
		o.Detail = joinNote(o.Detail, "the image's operating system is unknown (os_flavor "+cmpOr(im.OSFlavor, "unknown")+")")
	}
	return o, true
}

// RegionPrices is never needed (PricesIncluded); it answers from the
// region catalog for completeness.
func (p *Provider) RegionPrices(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionPrices, error) {
	o, err := p.RegionCatalog(ctx, cred, region)
	if err != nil {
		return cloud.RegionPrices{}, err
	}
	out := cloud.RegionPrices{Sizes: map[string]int64{}}
	for _, z := range o.Sizes {
		out.Sizes[z.ID] = z.MonthlyNativeMicros
	}
	return out, nil
}

var imageIDRe = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

// ResolveImage accepts a numeric image ID, or a system image name
// ("ubuntu-24.04") followed by ":amd64"/":arm64" when the name has builds
// for both architectures.
func (p *Provider) ResolveImage(ctx context.Context, cred cloud.Credential, region, ref string) (apiv1.CloudOption, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	im, err := p.resolveImage(ctx, a, ref)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	o, ok := imageOption(*im)
	if !ok {
		return apiv1.CloudOption{}, invalid("image", "hetzner: image %s cannot be used to create servers (type %s, status %s)", ref, im.Type, im.Status)
	}
	o.Source, o.Regions = apiv1.ImageSpecific, []string{region}
	return o, nil
}

func (p *Provider) resolveImage(ctx context.Context, a *account, ref string) (*hImage, error) {
	ref = strings.TrimSpace(ref)
	if imageIDRe.MatchString(ref) {
		var r struct {
			Image hImage `json:"image"`
		}
		err := a.c.Do(ctx, http.MethodGet, "/images/"+ref, nil, nil, &r)
		if restapi.Status(err) == http.StatusNotFound {
			return nil, invalid("image", "hetzner: image %s does not exist in this project", ref)
		}
		if err != nil {
			return nil, classify(err)
		}
		return &r.Image, nil
	}
	name, arch, _ := strings.Cut(ref, ":")
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`).MatchString(name) || (arch != "" && arch != "amd64" && arch != "arm64") {
		return nil, invalid("image", "hetzner: %q is not an image ID or name (for example ubuntu-24.04:arm64)", ref)
	}
	q := url.Values{"name": {name}}
	if arch == "arm64" {
		q.Set("architecture", "arm")
	} else if arch == "amd64" {
		q.Set("architecture", "x86")
	}
	var r struct {
		Images []hImage `json:"images"`
	}
	if err := a.c.Do(ctx, http.MethodGet, "/images", q, nil, &r); err != nil {
		return nil, classify(err)
	}
	switch len(r.Images) {
	case 0:
		return nil, invalid("image", "hetzner: no image named %q", ref)
	case 1:
		return &r.Images[0], nil
	}
	return nil, invalid("image", "hetzner: image %q exists for several architectures; add :amd64 or :arm64", ref)
}

// ---- catalog v1 ----

// Catalog is the v1 catalog: every location with its sizes and images.
// Prices are native (project currency, NativeCurrency/MonthlyNativeMicros);
// the USD amounts are left to the v2 catalog, which converts them at the
// controller's rate (contract v49 section 5).
func (p *Provider) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	regions, err := p.Regions(ctx, cred)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	c := apiv1.CloudCatalog{Currency: "USD"}
	images := map[string]int{}
	for _, r := range regions {
		o, err := p.RegionCatalog(ctx, cred, r.ID)
		if err != nil {
			return apiv1.CloudCatalog{}, err
		}
		c.Regions = append(c.Regions, apiv1.CloudRegion{ID: r.ID, Name: r.Name})
		c.NativeCurrency, c.Disk = o.Currency, o.Disk
		for _, z := range o.Sizes {
			if z.Disabled {
				continue
			}
			z.NativeCurrency, z.MonthlyUSDMicros, z.PriceState, z.CurrencyRateMissing = o.Currency, 0, apiv1.PriceUnavailable, true
			z.ID = z.Type + "@" + r.ID
			c.Sizes = append(c.Sizes, z)
		}
		for _, im := range o.Images {
			if i, ok := images[im.ID]; ok {
				c.Images[i].Regions = append(c.Images[i].Regions, r.ID)
				continue
			}
			images[im.ID] = len(c.Images)
			c.Images = append(c.Images, im)
		}
	}
	c.Networks = []apiv1.CloudOption{{ID: Network, Name: "Public network (IPv4 and IPv6)"}}
	c.CurrencyRateMissing = c.NativeCurrency != "" && c.NativeCurrency != "USD"
	return c, nil
}

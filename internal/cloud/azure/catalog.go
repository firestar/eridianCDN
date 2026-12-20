package azure

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

const (
	// ImageTag marks a subscription's own managed images to offer; the
	// value "arm64" marks Arm64 images.
	ImageTag = "eridian-image"
	// OS disk bounds: Ubuntu images need 30 GiB, OS disks hold < 4 TiB.
	diskMinGiB = 30
	diskMaxGiB = 4095
	// hoursPerMonth converts hourly list prices (Azure bills 730 h/month).
	hoursPerMonth = 730
)

// Marketplace images offered (latest version, where available).
var imageFamilies = []struct {
	publisher, offer, sku, os, arch, label string
}{
	{"Canonical", "ubuntu-24_04-lts", "server", "linux", "amd64", "Ubuntu 24.04 LTS"},
	{"Canonical", "ubuntu-24_04-lts", "server-arm64", "linux", "arm64", "Ubuntu 24.04 LTS"},
	{"MicrosoftWindowsServer", "WindowsServer", "2022-datacenter-azure-edition", "windows", "amd64", "Windows Server 2022 Datacenter Azure Edition"},
}

// Managed disk billing tiers (P = Premium SSD, E = Standard SSD): a disk
// costs the smallest tier that holds it.
var diskTierSizes = []struct {
	n, gib int
}{{4, 32}, {6, 64}, {10, 128}, {15, 256}, {20, 512}, {30, 1024}, {40, 2048}, {50, 4096}}

// diskTiers lists the priced tiers holding at least diskMinGiB (a missing
// tier is covered by the next larger one: overstates, never understates)
// and the worst per-GiB rate.
func diskTiers(tierPrice map[int]int64, letter string) ([]apiv1.CloudDiskTier, int64) {
	var out []apiv1.CloudDiskTier
	per := int64(0)
	for _, t := range diskTierSizes {
		v, ok := tierPrice[t.n]
		if !ok || t.gib < diskMinGiB {
			continue
		}
		out = append(out, apiv1.CloudDiskTier{Name: fmt.Sprintf("%s%d", letter, t.n), MaxGiB: t.gib, MonthlyUSDMicros: v})
		per = max(per, (v+int64(t.gib)-1)/int64(t.gib))
	}
	return out, per
}

// diskProducts are the Retail Prices API product names and tier letters.
var diskProducts = map[string]struct{ product, letter, label string }{
	DiskPremium:     {"Premium SSD Managed Disks", "P", "Premium SSD"},
	DiskStandardSSD: {"Standard SSD Managed Disks", "E", "Standard SSD"},
	DiskStandardHDD: {"Standard HDD Managed Disks", "S", "Standard HDD"},
}

type cachedCatalog struct {
	c       apiv1.CloudCatalog
	expires time.Time
}

type cachedPrices struct {
	p       locationPrices
	expires time.Time
}

// locationPrices are monthly micro-USD list prices in one location.
type locationPrices struct {
	Linux    map[string]int64 // by VM size
	Windows  map[string]int64
	Tiers    map[int]int64 // by tier number
	PublicIP int64
}

type skuInfo struct {
	vcpu, memMiB int
	arch         string
	premiumIO    bool
	gen2         bool
}

type vnetInfo struct {
	group, name, location string
	subnets               []subnetInfo
}

type subnetInfo struct {
	name, prefix string
}

// Subnets Azure reserves for its own services.
var reservedSubnets = set("GatewaySubnet", "AzureFirewallSubnet", "AzureFirewallManagementSubnet", "AzureBastionSubnet", "RouteServerSubnet")

var groupInIDRe = regexp.MustCompile(`(?i)/resourceGroups/([^/]+)/`)

func groupOf(id string) string {
	if m := groupInIDRe.FindStringSubmatch(id); m != nil {
		g, err := url.PathUnescape(m[1])
		if err == nil {
			return g
		}
	}
	return ""
}

// Catalog lists locations, images, sizes with list prices, subnets and
// the OS disk type with its tiers. It is cached per credential for
// CatalogTTL; prices for PriceTTL.
func (p *Provider) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	s, err := p.session(ctx, cred)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	p.mu.Lock()
	if e, ok := p.catalog[s.ck]; ok && p.opts.Now().Before(e.expires) {
		p.mu.Unlock()
		return e.c, nil
	}
	p.mu.Unlock()
	locs, names, err := s.locations(ctx)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	vnets, err := s.vnets(ctx)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	own, err := s.managedImages(ctx)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	type result struct {
		skus   map[string]skuInfo
		images []apiv1.CloudOption
		prices locationPrices
		err    error
	}
	results := make([]result, len(locs))
	sem := make(chan struct{}, p.opts.Concurrency)
	var wg sync.WaitGroup
	for i, loc := range locs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := &results[i]
			if r.skus, r.err = s.skus(ctx, loc, s.cred.legacySizes()); r.err != nil {
				return
			}
			if r.images, r.err = s.marketplaceImages(ctx, loc); r.err != nil {
				return
			}
			r.prices, r.err = p.locationPrices(ctx, loc, s.cred)
		}()
	}
	wg.Wait()
	dp := diskProducts[s.cred.DiskSKU]
	out := apiv1.CloudCatalog{Currency: "USD", Regions: []apiv1.CloudRegion{}, Images: []apiv1.CloudOption{},
		Sizes: []apiv1.CloudSize{}, Networks: []apiv1.CloudOption{},
		Disk: apiv1.CloudDisk{Type: s.cred.DiskSKU, MinGiB: diskMinGiB, MaxGiB: diskMaxGiB}}
	tierPrice := map[int]int64{}
	for i, loc := range locs {
		r := results[i]
		if r.err != nil {
			return apiv1.CloudCatalog{}, classify(fmt.Errorf("%s: %w", loc, r.err))
		}
		out.Regions = append(out.Regions, apiv1.CloudRegion{ID: loc, Name: names[loc]})
		out.Images = append(out.Images, r.images...)
		for _, im := range own {
			if im.Regions[0] == loc {
				out.Images = append(out.Images, im)
			}
		}
		for _, sz := range s.cred.legacySizes() {
			info, ok := r.skus[sz]
			if !ok || !info.gen2 || (s.cred.DiskSKU == DiskPremium && !info.premiumIO) {
				continue
			}
			label := fmt.Sprintf("%s · %d vCPU · %s", sz, info.vcpu, memLabel(info.memMiB))
			extra := int64(0)
			if s.cred.publicIP() {
				extra = r.prices.PublicIP
				label += " · public IPv4"
			}
			if m, ok := r.prices.Linux[strings.ToLower(sz)]; ok {
				out.Sizes = append(out.Sizes, apiv1.CloudSize{ID: sizeRef{sz, loc, "linux"}.id(), Name: label, VCPU: info.vcpu,
					MemoryMiB: info.memMiB, Arch: info.arch, OS: "linux", MonthlyUSDMicros: m + extra, Regions: []string{loc}})
			}
			if m, ok := r.prices.Windows[strings.ToLower(sz)]; ok && info.arch == "amd64" {
				out.Sizes = append(out.Sizes, apiv1.CloudSize{ID: sizeRef{sz, loc, "windows"}.id(), Name: label + " · Windows", VCPU: info.vcpu,
					MemoryMiB: info.memMiB, Arch: info.arch, OS: "windows", MonthlyUSDMicros: m + extra, Regions: []string{loc}})
			}
		}
		// One disk price list for the catalog: each tier at its highest
		// location price, so an estimate never understates.
		for n, v := range r.prices.Tiers {
			tierPrice[n] = max(tierPrice[n], v)
		}
	}
	offered := set(locs...)
	for _, v := range vnets {
		if !offered[strings.ToLower(v.location)] {
			continue
		}
		for _, sn := range v.subnets {
			n := networkRef{Group: v.group, VNet: v.name, Subnet: sn.name}
			id := n.id()
			if len(id) > 128 {
				continue
			}
			out.Networks = append(out.Networks, apiv1.CloudOption{ID: id,
				Name: fmt.Sprintf("%s/%s · %s · %s", v.name, sn.name, sn.prefix, v.group), Regions: []string{strings.ToLower(v.location)}})
		}
	}
	sort.Slice(out.Networks, func(i, j int) bool { return out.Networks[i].Name < out.Networks[j].Name })
	out.Disk.Tiers, out.Disk.MonthlyUSDMicrosPerGiB = diskTiers(tierPrice, dp.letter)
	if len(out.Disk.Tiers) == 0 {
		return apiv1.CloudCatalog{}, apiv1.Errorf(apiv1.CodeUnavailable, "azure prices: no %s list price found; cannot review cost", dp.label)
	}
	if last := out.Disk.Tiers[len(out.Disk.Tiers)-1].MaxGiB; last < out.Disk.MaxGiB {
		out.Disk.MaxGiB = last
	}
	if s.cred.publicIP() && len(locs) > 0 {
		for i := range locs {
			if results[i].prices.PublicIP == 0 {
				return apiv1.CloudCatalog{}, apiv1.Errorf(apiv1.CodeUnavailable, "azure prices: no public IPv4 list price found in %s; cannot review cost", locs[i])
			}
		}
	}
	p.mu.Lock()
	p.catalog[s.ck] = cachedCatalog{c: out, expires: p.opts.Now().Add(p.opts.CatalogTTL)}
	p.mu.Unlock()
	return out, nil
}

func memLabel(mib int) string {
	if mib%1024 == 0 {
		return fmt.Sprintf("%d GiB", mib/1024)
	}
	return fmt.Sprintf("%.1f GiB", float64(mib)/1024)
}

// locations returns the catalog's locations (the listed ones, which must
// exist, or every physical location) and their display names.
func (s *session) locations(ctx context.Context) ([]string, map[string]string, error) {
	locs, err := s.allLocations(ctx)
	if err != nil {
		return nil, nil, err
	}
	names := map[string]string{}
	var physical []string
	for _, l := range locs {
		names[l.name] = l.display
		if l.physical {
			physical = append(physical, l.name)
		}
	}
	var out []string
	if len(s.cred.Locations) > 0 {
		for _, l := range s.cred.Locations {
			if _, ok := names[l]; !ok {
				return nil, nil, unknownLocation(l, s.sub)
			}
			out = append(out, l)
		}
	} else {
		out = physical
	}
	sort.Strings(out)
	return compact(out), names, nil
}

func compact(s []string) []string {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// skus reads the VM sizes offered to the subscription in location
// (resource SKUs without a location restriction).
func (s *session) skus(ctx context.Context, location string, names []string) (map[string]skuInfo, error) {
	want := map[string]bool{}
	for _, n := range names {
		want[strings.ToLower(n)] = true
	}
	out := map[string]skuInfo{}
	canon := map[string]string{}
	for _, n := range names {
		canon[strings.ToLower(n)] = n
	}
	err := s.list(ctx, "/subscriptions/"+s.sub+"/providers/Microsoft.Compute/skus",
		url.Values{"api-version": {skusVersion}, "$filter": {"location eq '" + location + "'"}}, func(raw json.RawMessage) error {
			var k struct {
				ResourceType string   `json:"resourceType"`
				Name         string   `json:"name"`
				Locations    []string `json:"locations"`
				Capabilities []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"capabilities"`
				Restrictions []struct {
					Type string `json:"type"`
				} `json:"restrictions"`
			}
			if json.Unmarshal(raw, &k) != nil || k.ResourceType != "virtualMachines" || !want[strings.ToLower(k.Name)] {
				return nil
			}
			here := false
			for _, l := range k.Locations {
				here = here || strings.EqualFold(l, location)
			}
			for _, r := range k.Restrictions {
				if strings.EqualFold(r.Type, "Location") {
					here = false
				}
			}
			if !here {
				return nil
			}
			info := skuInfo{arch: "amd64"}
			for _, c := range k.Capabilities {
				switch c.Name {
				case "vCPUs":
					info.vcpu, _ = strconv.Atoi(c.Value)
				case "MemoryGB":
					if f, err := strconv.ParseFloat(c.Value, 64); err == nil {
						info.memMiB = int(f * 1024)
					}
				case "CpuArchitectureType":
					info.arch = armArch(c.Value)
				case "PremiumIO":
					info.premiumIO = strings.EqualFold(c.Value, "True")
				case "HyperVGenerations":
					info.gen2 = strings.Contains(strings.ToUpper(c.Value), "V2")
				}
			}
			if info.vcpu > 0 {
				out[canon[strings.ToLower(k.Name)]] = info
			}
			return nil
		})
	return out, err
}

// marketplaceImages returns the image families offered in location.
func (s *session) marketplaceImages(ctx context.Context, location string) ([]apiv1.CloudOption, error) {
	var out []apiv1.CloudOption
	for _, f := range imageFamilies {
		base := "/subscriptions/" + s.sub + "/providers/Microsoft.Compute/locations/" + location + "/publishers/" + f.publisher +
			"/artifacttypes/vmimage/offers/" + f.offer + "/skus/" + f.sku + "/versions"
		v, err := s.latestVersion(ctx, base)
		if err != nil {
			return nil, err
		}
		if v == "" {
			continue
		}
		out = append(out, apiv1.CloudOption{ID: f.publisher + ":" + f.offer + ":" + f.sku + ":latest",
			Name: fmt.Sprintf("%s · %s (%s)", f.label, f.arch, v), OS: f.os, Arch: f.arch, Regions: []string{location}})
	}
	return out, nil
}

// managedImages returns the subscription's managed images tagged
// eridian-image (newest name first, at most 50).
func (s *session) managedImages(ctx context.Context) ([]apiv1.CloudOption, error) {
	var out []apiv1.CloudOption
	err := s.list(ctx, "/subscriptions/"+s.sub+"/providers/Microsoft.Compute/images", url.Values{"api-version": {computeVersion}}, func(raw json.RawMessage) error {
		var im struct {
			ID         string            `json:"id"`
			Name       string            `json:"name"`
			Location   string            `json:"location"`
			Tags       map[string]string `json:"tags"`
			Properties struct {
				ProvisioningState string `json:"provisioningState"`
				StorageProfile    struct {
					OSDisk struct {
						OSType string `json:"osType"`
					} `json:"osDisk"`
				} `json:"storageProfile"`
			} `json:"properties"`
		}
		if json.Unmarshal(raw, &im) != nil || !strings.EqualFold(im.Properties.ProvisioningState, "Succeeded") {
			return nil
		}
		tagged := false
		for k := range im.Tags {
			tagged = tagged || strings.EqualFold(k, ImageTag)
		}
		g := groupOf(im.ID)
		id := "image:" + g + ":" + im.Name
		if !tagged || !rgRe.MatchString(g) || !nameRe.MatchString(im.Name) || len(id) > 128 {
			return nil
		}
		os := strings.ToLower(im.Properties.StorageProfile.OSDisk.OSType)
		arch := managedArch(im.Tags)
		out = append(out, apiv1.CloudOption{ID: id, Name: fmt.Sprintf("%s · %s (%s)", trim(im.Name), arch, g),
			OS: os, Arch: arch, Regions: []string{strings.ToLower(im.Location)}, Eridian: true})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	if len(out) > 50 {
		out = out[:50]
	}
	return out, err
}

// vnets lists the subscription's virtual networks and their usable
// subnets (not reserved for Azure services, not delegated).
func (s *session) vnets(ctx context.Context) ([]vnetInfo, error) {
	var out []vnetInfo
	err := s.list(ctx, "/subscriptions/"+s.sub+"/providers/Microsoft.Network/virtualNetworks", url.Values{"api-version": {networkVersion}}, func(raw json.RawMessage) error {
		var v struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			Location   string `json:"location"`
			Properties struct {
				Subnets []struct {
					Name       string `json:"name"`
					Properties struct {
						AddressPrefix   string            `json:"addressPrefix"`
						AddressPrefixes []string          `json:"addressPrefixes"`
						Delegations     []json.RawMessage `json:"delegations"`
					} `json:"properties"`
				} `json:"subnets"`
			} `json:"properties"`
		}
		if json.Unmarshal(raw, &v) != nil || !nameRe.MatchString(v.Name) {
			return nil
		}
		g := groupOf(v.ID)
		if !rgRe.MatchString(g) {
			return nil
		}
		vi := vnetInfo{group: g, name: v.Name, location: v.Location}
		for _, sn := range v.Properties.Subnets {
			if in(reservedSubnets, sn.Name) || len(sn.Properties.Delegations) > 0 || !nameRe.MatchString(sn.Name) {
				continue
			}
			prefix := sn.Properties.AddressPrefix
			if prefix == "" && len(sn.Properties.AddressPrefixes) > 0 {
				prefix = strings.Join(sn.Properties.AddressPrefixes, ",")
			}
			vi.subnets = append(vi.subnets, subnetInfo{name: sn.Name, prefix: prefix})
		}
		out = append(out, vi)
		return nil
	})
	return out, err
}

// ---- Retail Prices API ----

// usdMicros converts a decimal USD amount times mult to micro-USD,
// rounding up (estimates never understate).
func usdMicros(dec string, mult int64) (int64, bool) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(dec))
	if !ok || r.Sign() < 0 {
		return 0, false
	}
	r.Mul(r, new(big.Rat).SetInt64(mult*1_000_000))
	q, m := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if m.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

func odata(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

var tierSkuRe = regexp.MustCompile(`^([PES])(\d+) LRS$`)

// locationPrices reads the v1 catalog's list prices in location (its
// legacy sizes), cached for PriceTTL.
func (p *Provider) locationPrices(ctx context.Context, location string, cr Credential) (locationPrices, error) {
	key := fmt.Sprintf("%s/%s/%v/%s", location, cr.DiskSKU, cr.publicIP(), strings.Join(cr.legacySizes(), ","))
	p.mu.Lock()
	if e, ok := p.prices[key]; ok && p.opts.Now().Before(e.expires) {
		p.mu.Unlock()
		return e.p, nil
	}
	p.mu.Unlock()
	out, err := p.fetchPrices(ctx, location, cr, cr.legacySizes())
	if err != nil {
		return out, err
	}
	p.mu.Lock()
	p.prices[key] = cachedPrices{p: out, expires: p.opts.Now().Add(p.opts.PriceTTL)}
	p.mu.Unlock()
	return out, nil
}

// fetchPrices reads pay-as-you-go list prices in location: VM sizes
// (Linux, and Windows license included; sizes nil = every size, keyed by
// lower-case size name), the disk SKU's tiers and the Standard static
// public IPv4 address. Spot and low-priority meters are ignored. Every
// result page is read.
func (p *Provider) fetchPrices(ctx context.Context, location string, cr Credential, sizes []string) (locationPrices, error) {
	out := locationPrices{Linux: map[string]int64{}, Windows: map[string]int64{}, Tiers: map[int]int64{}}
	region := "armRegionName eq " + odata(location) + " and priceType eq 'Consumption'"
	var skus []string
	want := map[string]bool{}
	for _, sz := range sizes {
		skus = append(skus, "armSkuName eq "+odata(sz))
		want[strings.ToLower(sz)] = true
	}
	filter := "serviceName eq 'Virtual Machines' and " + region
	if len(skus) > 0 {
		filter += " and (" + strings.Join(skus, " or ") + ")"
	}
	err := p.c.retailPrices(ctx, filter, func(it retailItem) {
		lower := strings.ToLower(it.SkuName + " " + it.MeterName + " " + it.ProductName)
		if it.Currency != "USD" || !strings.EqualFold(it.Unit, "1 Hour") || strings.Contains(lower, "spot") || strings.Contains(lower, "low priority") ||
			!strings.EqualFold(it.ArmRegionName, location) || it.ArmSkuName == "" {
			return
		}
		sz := strings.ToLower(it.ArmSkuName)
		v, vok := usdMicros(it.RetailPrice.String(), hoursPerMonth)
		if (len(want) > 0 && !want[sz]) || !vok || v == 0 {
			return
		}
		into := out.Linux
		if strings.Contains(strings.ToLower(it.ProductName), "windows") {
			into = out.Windows
		}
		into[sz] = max(into[sz], v)
	})
	if err != nil {
		return out, err
	}
	dp := diskProducts[cr.DiskSKU]
	err = p.c.retailPrices(ctx, "serviceName eq 'Storage' and "+region+" and productName eq "+odata(dp.product), func(it retailItem) {
		m := tierSkuRe.FindStringSubmatch(it.SkuName)
		if it.Currency != "USD" || m == nil || m[1] != dp.letter || !strings.EqualFold(it.Unit, "1/Month") ||
			!strings.EqualFold(it.MeterName, it.SkuName+" Disk") {
			return
		}
		n, _ := strconv.Atoi(m[2])
		if v, ok := usdMicros(it.RetailPrice.String(), 1); ok && v > 0 {
			out.Tiers[n] = max(out.Tiers[n], v)
		}
	})
	if err != nil {
		return out, err
	}
	if cr.publicIP() {
		err = p.c.retailPrices(ctx, "serviceName eq 'Virtual Network' and "+region+" and productName eq 'IP Addresses'", func(it retailItem) {
			if it.Currency != "USD" || !strings.EqualFold(it.Unit, "1 Hour") || !strings.EqualFold(it.MeterName, "Standard IPv4 Static Public IP") {
				return
			}
			if v, ok := usdMicros(it.RetailPrice.String(), hoursPerMonth); ok {
				out.PublicIP = max(out.PublicIP, v)
			}
		})
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

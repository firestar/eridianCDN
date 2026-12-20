package gcp

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Catalog v2 (cards CS6, CS4): regions are zones (instances are zonal);
// each zone lists every machine type it offers (GPU and large families
// included; the credential's machine_types is an optional allow-list), the
// latest image of every public family plus the project's own images, and
// the region's subnetworks. Prices come separately from the Billing
// Catalog SKUs (RegionPrices).

var _ cloud.RegionalProvider = (*Provider)(nil)

// hyperdiskFamilies boot only from Hyperdisk; the adapter's pd-balanced
// boot disk cannot be attached, so their sizes are listed disabled.
var hyperdiskFamilies = set("c4", "c4a", "c4d", "n4", "n4a", "n4d", "x4", "m4", "a4", "a4x", "h4d")

func hyperdiskOnly(machineType string) bool {
	return hyperdiskFamilies[family(machineType)] || strings.HasSuffix(machineType, "-metal")
}

// sizeOf is the catalog size of a machine type in zone for os (prices
// not set).
func sizeOf(info typeInfo, zone, os string) apiv1.CloudSize {
	z := apiv1.CloudSize{ID: sizeRef{info.name, zone, os}.id(), Name: sizeName(info), VCPU: info.vcpu, MemoryMiB: info.memMiB,
		Arch: info.arch, OS: os, Regions: []string{zone}, Type: info.name, Family: family(info.name), GPUs: info.gpus}
	if info.gpus > 0 {
		z.GPUModel, z.Accelerated = gpuModel(info.gpuType), true
	}
	if info.gpuType != "" || strings.HasPrefix(info.name, "ct") {
		z.Accelerated = true // GPUs or TPUs
	}
	if os == "windows" {
		z.Name += " · Windows"
	}
	if hyperdiskOnly(info.name) {
		z.Disabled, z.Reason = true, apiv1.ReasonUnavailable
		z.Detail = "this machine family boots only from Hyperdisk; Eridian creates pd-balanced boot disks"
	}
	return z
}

// zoneName is a zone's display name: the zone and its region's city.
func zoneName(z zoneInfo) string {
	city := regionNames[zoneRegion(z.Name)]
	if city == "" && z.Description != "" && z.Description != z.Name {
		city = z.Description
	}
	if city == "" {
		return z.Name
	}
	return z.Name + " · " + city
}

// Regions lists every zone of the project (only the credential's zones
// when it lists some; each must exist). Zones that are not UP or are
// deprecated are listed unavailable (restricted).
func (p *Provider) Regions(ctx context.Context, cred cloud.Credential) ([]apiv1.CloudRegionInfo, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	all, err := p.listZones(ctx, a)
	if err != nil {
		return nil, classify(err)
	}
	names := sortedKeys(all)
	if len(a.Zones) > 0 {
		seen := map[string]bool{}
		names = names[:0]
		for _, z := range a.Zones {
			if _, ok := all[z]; !ok {
				return nil, cloud.CredentialError(apiv1.CloudGCP, a.ref, "zones", "zones: "+z+" is not a zone of project "+a.project)
			}
			if !seen[z] {
				seen[z] = true
				names = append(names, z)
			}
		}
		sort.Strings(names)
	}
	out := make([]apiv1.CloudRegionInfo, 0, len(names))
	for _, n := range names {
		z := all[n]
		r := apiv1.CloudRegionInfo{ID: n, Name: zoneName(z), Geography: regionGeography(zoneRegion(n)), Available: z.up()}
		if !r.Available {
			r.Reason, r.Detail = apiv1.RegionRestricted, "zone is "+z.state()+" for project "+a.project
		}
		out = append(out, r)
	}
	return out, nil
}

// zoneTypes lists every machine type of zone (paginated); 404 means the
// zone does not exist.
func (p *Provider) zoneTypes(ctx context.Context, a *account, zone string) ([]typeInfo, error) {
	if !zoneRe.MatchString(zone) {
		return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "gcp: %q is not a zone (for example us-central1-a)", zone).WithField("region"))
	}
	var out []typeInfo
	next := ""
	for range maxPages {
		q := url.Values{"maxResults": {"500"}}
		if next != "" {
			q.Set("pageToken", next)
		}
		var page struct {
			Items         []gceMachineType `json:"items"`
			NextPageToken string           `json:"nextPageToken"`
		}
		err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/zones/"+zone+"/machineTypes", q, nil, &page)
		if statusOf(err) == 404 {
			return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "gcp: zone %s does not exist for project %s", zone, a.project).WithField("region"))
		}
		if err != nil {
			return nil, classify(err)
		}
		for _, mt := range page.Items {
			if info, ok := mt.info(); ok && (a.allowTypes == nil || a.allowTypes[info.name]) {
				out = append(out, info)
			}
		}
		if next = page.NextPageToken; next == "" {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// zoneSizes are the sizes of zone: Linux for every type, Windows for x86
// types with dedicated cores.
func zoneSizes(types []typeInfo, zone string) []apiv1.CloudSize {
	out := make([]apiv1.CloudSize, 0, 2*len(types))
	for _, t := range types {
		out = append(out, sizeOf(t, zone, "linux"))
		if t.arch == "amd64" && !t.shared {
			out = append(out, sizeOf(t, zone, "windows"))
		}
	}
	return out
}

// regionSubnets lists region's subnetworks (proxy-only and other
// special-purpose subnetworks excluded), available in zone.
func (p *Provider) regionSubnets(ctx context.Context, a *account, region, zone string) ([]apiv1.CloudOption, error) {
	var out []apiv1.CloudOption
	next := ""
	for range maxPages {
		q := url.Values{"maxResults": {"500"}}
		if next != "" {
			q.Set("pageToken", next)
		}
		var page struct {
			Items []struct {
				Name        string `json:"name"`
				Network     string `json:"network"`
				IPCidrRange string `json:"ipCidrRange"`
				Purpose     string `json:"purpose"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/regions/"+region+"/subnetworks", q, nil, &page); err != nil {
			return nil, classify(err)
		}
		for _, s := range page.Items {
			if !nameRe.MatchString(s.Name) || (s.Purpose != "" && s.Purpose != "PRIVATE") {
				continue
			}
			out = append(out, apiv1.CloudOption{ID: networkID(region, s.Name), Regions: []string{zone},
				Name: s.Name + " · network " + lastSegment(s.Network) + " · " + region + " · " + s.IPCidrRange})
		}
		if next = page.NextPageToken; next == "" {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// RegionCatalog lists one zone's machine types, images and subnetworks.
// Prices load separately (RegionPrices).
func (p *Provider) RegionCatalog(ctx context.Context, cred cloud.Credential, zone string) (cloud.RegionOffer, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	types, err := p.zoneTypes(ctx, a, zone)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	public, err := p.publicImages(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, classify(err)
	}
	own, err := p.ownImages(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, classify(err)
	}
	nets, err := p.regionSubnets(ctx, a, zoneRegion(zone), zone)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	o := cloud.RegionOffer{Currency: "USD", Sizes: zoneSizes(types, zone), Networks: nets,
		Disk: apiv1.CloudDisk{Type: diskType, MinGiB: diskMinGiB, MaxGiB: diskMaxGiB}}
	for _, im := range public {
		o.Images = append(o.Images, im.v2Option(true))
	}
	for _, im := range own {
		o.Images = append(o.Images, im.v2Option(false))
	}
	return o, nil
}

// RegionPrices prices every size of zone from the Billing Catalog SKUs
// (downloaded once per credential and cached for PriceTTL). Sizes whose
// family, GPU or license has no list price are left out (unavailable).
func (p *Provider) RegionPrices(ctx context.Context, cred cloud.Credential, zone string) (cloud.RegionPrices, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.RegionPrices{}, err
	}
	types, err := p.zoneTypes(ctx, a, zone)
	if err != nil {
		return cloud.RegionPrices{}, err
	}
	pb, err := p.priceBook(ctx, a)
	if err != nil {
		return cloud.RegionPrices{}, classify(err)
	}
	region := zoneRegion(zone)
	out := cloud.RegionPrices{Sizes: map[string]int64{}}
	if d, ok := pb.disk[region]; ok {
		out.DiskPerGiB, _ = ratMicros(d, 1)
	}
	for _, z := range zoneSizes(types, zone) {
		info := typeInfo{}
		for _, t := range types {
			if t.name == z.Type {
				info = t
				break
			}
		}
		if m, ok := pb.monthly(info, region, z.OS); ok {
			out.Sizes[z.ID] = m
		}
	}
	return out, nil
}

// ResolveImage validates a typed image reference (catalog ID
// "<project>:<image>", an image or family self-link or path) with
// images.get / images.getFromFamily. Images are global; the zone is not
// used.
func (p *Provider) ResolveImage(ctx context.Context, cred cloud.Credential, zone, ref string) (apiv1.CloudOption, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	r, ok := parseImageRef(ref, a.project)
	if !ok {
		return apiv1.CloudOption{}, invalid("image", "gcp: %q is not an image reference (<project>:<image>, projects/<project>/global/images/<image> or .../images/family/<family>, or a self-link)", ref)
	}
	im, err := p.resolve(ctx, a, r)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	o := im.v2Option(false)
	o.ID, o.Source = ref, apiv1.ImageSpecific
	if r.family != "" {
		o.Name += " · latest of family " + r.family
	}
	return o, nil
}

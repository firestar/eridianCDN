package azure

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Catalog v2 (cards CS6, CS3): every physical location of the
// subscription, then one location's full offer on demand — every VM size
// (restricted ones disabled with the reason), the latest image of every
// SKU of the supported publishers plus the subscription's managed and
// gallery images, its subnets — with list prices fetched separately in
// the background. Nothing here is cached: the engine caches regions,
// offers (catalog TTL) and prices (price TTL, 24 h by default).

var _ cloud.RegionalProvider = (*Provider)(nil)

// locInfo is one subscription location.
type locInfo struct {
	name, display, geography string
	physical                 bool
}

// allLocations lists the subscription's locations with their display
// names and geography (from the API).
func (s *session) allLocations(ctx context.Context) ([]locInfo, error) {
	var out []locInfo
	err := s.list(ctx, "/subscriptions/"+s.sub+"/locations", url.Values{"api-version": {subscriptionsVersion}}, func(raw json.RawMessage) error {
		var l struct {
			Name        string `json:"name"`
			DisplayName string `json:"displayName"`
			Metadata    struct {
				RegionType     string `json:"regionType"`
				GeographyGroup string `json:"geographyGroup"`
				Geography      string `json:"geography"`
			} `json:"metadata"`
		}
		if json.Unmarshal(raw, &l) != nil || !locationRe.MatchString(l.Name) {
			return nil
		}
		out = append(out, locInfo{name: l.Name, display: cmpOr(l.DisplayName, l.Name), geography: cmpOr(l.Metadata.GeographyGroup, l.Metadata.Geography),
			physical: strings.EqualFold(l.Metadata.RegionType, "Physical")})
		return nil
	})
	return out, err
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// unknownLocation is the field-bound error for a listed location the
// subscription does not have.
func unknownLocation(location, sub string) error {
	return cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
		"azure: location %s is not available to subscription %s; fix or remove it in locations", location, sub).WithField("data.locations"))
}

// usableSubnets counts usable subnets per location ("" map when virtual
// networks cannot be read).
func (s *session) usableSubnets(ctx context.Context) (map[string]int, bool, error) {
	vnets, err := s.vnets(ctx)
	if statusOf(err) == 403 || in(authCodes, codeOf(err)) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	out := map[string]int{}
	for _, v := range vnets {
		out[strings.ToLower(v.location)] += len(v.subnets)
	}
	return out, true, nil
}

// Regions lists every physical location of the subscription. Locations
// outside the credential's locations are listed unavailable
// (not_allowed); available locations without a usable subnet carry reason
// no_network and the how-to-create-a-virtual-network hint, so the
// console preselects one that has a subnet.
func (p *Provider) Regions(ctx context.Context, cred cloud.Credential) ([]apiv1.CloudRegionInfo, error) {
	s, err := p.session(ctx, cred)
	if err != nil {
		return nil, err
	}
	locs, err := s.allLocations(ctx)
	if err != nil {
		return nil, classify(err)
	}
	known := map[string]bool{}
	for _, l := range locs {
		known[l.name] = true
	}
	for _, l := range s.cred.Locations {
		if !known[l] {
			return nil, unknownLocation(l, s.sub)
		}
	}
	subnets, readable, err := s.usableSubnets(ctx)
	if err != nil {
		return nil, classify(err)
	}
	out := []apiv1.CloudRegionInfo{}
	for _, l := range locs {
		if !l.physical {
			continue
		}
		r := apiv1.CloudRegionInfo{ID: l.name, Name: l.display, Geography: l.geography, Available: true}
		switch {
		case !s.cred.allowsLocation(l.name):
			r.Available, r.Reason, r.Detail = false, apiv1.RegionNotAllowed, "not in this credential's locations"
		case readable && subnets[l.name] == 0:
			r.Reason, r.Detail = apiv1.RegionNoNetwork, "no usable subnet here yet. "+VNetHowTo
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// skuDetail is one VM size as Microsoft.Compute/skus describes it.
type skuDetail struct {
	name, family, arch    string
	vcpu, memMiB, gpus    int
	premiumIO, gen1, gen2 bool
	accelNet              bool
	restricted            string // why the subscription cannot use it ("" = usable)
}

// allSKUs reads every VM size offered in location (all pages).
func (s *session) allSKUs(ctx context.Context, location string) ([]skuDetail, error) {
	seen := map[string]bool{}
	var out []skuDetail
	err := s.list(ctx, "/subscriptions/"+s.sub+"/providers/Microsoft.Compute/skus",
		url.Values{"api-version": {skusVersion}, "$filter": {"location eq '" + location + "'"}}, func(raw json.RawMessage) error {
			var k struct {
				ResourceType string   `json:"resourceType"`
				Name         string   `json:"name"`
				Family       string   `json:"family"`
				Locations    []string `json:"locations"`
				Capabilities []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"capabilities"`
				Restrictions []struct {
					Type            string `json:"type"`
					ReasonCode      string `json:"reasonCode"`
					RestrictionInfo struct {
						Zones []string `json:"zones"`
					} `json:"restrictionInfo"`
				} `json:"restrictions"`
			}
			if json.Unmarshal(raw, &k) != nil || k.ResourceType != "virtualMachines" || !vmSizeRe.MatchString(k.Name) || seen[strings.ToLower(k.Name)] {
				return nil
			}
			here := false
			for _, l := range k.Locations {
				here = here || strings.EqualFold(l, location)
			}
			if !here {
				return nil
			}
			d := skuDetail{name: k.Name, family: k.Family, arch: "amd64"}
			for _, c := range k.Capabilities {
				switch c.Name {
				case "vCPUs":
					d.vcpu, _ = strconv.Atoi(c.Value)
				case "MemoryGB":
					if f, err := strconv.ParseFloat(c.Value, 64); err == nil {
						d.memMiB = int(f * 1024)
					}
				case "CpuArchitectureType":
					d.arch = armArch(c.Value)
				case "PremiumIO":
					d.premiumIO = strings.EqualFold(c.Value, "True")
				case "HyperVGenerations":
					v := strings.ToUpper(c.Value)
					d.gen1, d.gen2 = strings.Contains(v, "V1"), strings.Contains(v, "V2")
				case "GPUs":
					d.gpus, _ = strconv.Atoi(c.Value)
				case "AcceleratedNetworkingEnabled":
					d.accelNet = strings.EqualFold(c.Value, "True")
				}
			}
			if d.vcpu <= 0 {
				return nil
			}
			if !d.gen1 && !d.gen2 {
				d.gen1 = true // no capability: Generation 1 only (older sizes)
			}
			for _, r := range k.Restrictions {
				reason := cmpOr(r.ReasonCode, "restricted")
				switch {
				case strings.EqualFold(r.Type, "Location"):
					d.restricted = fmt.Sprintf("not available to this subscription in %s (%s); request access from Azure support or pick another size", location, reason)
				case strings.EqualFold(r.Type, "Zone") && d.restricted == "":
					zones := append([]string{}, r.RestrictionInfo.Zones...)
					sort.Strings(zones)
					d.restricted = fmt.Sprintf("restricted in availability zone(s) %s of %s for this subscription (%s)", strings.Join(zones, ", "), location, reason)
				}
			}
			seen[strings.ToLower(k.Name)] = true
			out = append(out, d)
			return nil
		})
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, err
}

func genText(d skuDetail) string {
	switch {
	case d.gen1 && d.gen2:
		return "Gen1+Gen2"
	case d.gen2:
		return "Gen2 only"
	}
	return "Gen1 only"
}

// PremiumHint points to the console control that changes the OS disk type
// (stored credential field disk_sku).
const PremiumHint = "to use it, choose OS disk type Standard SSD or Standard HDD under Cloud > Accounts > Server options > Edit options"

// sizeOptions turns a location's SKUs into catalog sizes: a Linux and
// (x64) a Windows license-included entry per SKU, restricted sizes and
// sizes without Premium SSD support (when disk_sku is Premium) disabled
// with the reason. The vm_sizes allow-list, when set, limits them.
func sizeOptions(cr Credential, region string, skus []skuDetail) []apiv1.CloudSize {
	var out []apiv1.CloudSize
	for _, k := range skus {
		if !cr.allowsSize(k.name) {
			continue
		}
		label := fmt.Sprintf("%s · %d vCPU · %s", k.name, k.vcpu, memLabel(k.memMiB))
		if k.gpus > 0 {
			label += fmt.Sprintf(" · %d GPU", k.gpus)
		}
		if k.accelNet {
			label += " · accelerated networking"
		}
		label += " · " + genText(k)
		if cr.publicIP() {
			label += " · public IPv4"
		}
		base := apiv1.CloudSize{Name: label, VCPU: k.vcpu, MemoryMiB: k.memMiB, Arch: k.arch, Type: k.name, Family: k.family,
			GPUs: k.gpus, Accelerated: k.gpus > 0, Regions: []string{region}}
		switch {
		case k.restricted != "":
			base.Disabled, base.Reason, base.Detail = true, apiv1.ReasonUnavailable, k.restricted
		case cr.DiskSKU == DiskPremium && !k.premiumIO:
			base.Disabled, base.Reason, base.Detail = true, apiv1.ReasonUnavailable,
				k.name+" does not support Premium SSD disks; "+PremiumHint
		}
		lin := base
		lin.ID, lin.OS = sizeRef{k.name, region, "linux"}.id(), "linux"
		out = append(out, lin)
		if k.arch == "amd64" {
			win := base
			win.ID, win.OS, win.Name = sizeRef{k.name, region, "windows"}.id(), "windows", base.Name+" · Windows"
			out = append(out, win)
		}
	}
	return out
}

// networkOptions lists the usable subnets of virtual networks in region.
func networkOptions(vnets []vnetInfo, region string) []apiv1.CloudOption {
	out := []apiv1.CloudOption{}
	for _, v := range vnets {
		if !strings.EqualFold(v.location, region) {
			continue
		}
		for _, sn := range v.subnets {
			n := networkRef{Group: v.group, VNet: v.name, Subnet: sn.name}
			if id := n.id(); len(id) <= 128 {
				out = append(out, apiv1.CloudOption{ID: id, Name: fmt.Sprintf("%s/%s · %s · %s", v.name, sn.name, sn.prefix, v.group), Regions: []string{region}})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// regionArg checks a location argument against the credential.
func (s *session) regionArg(region string) error {
	if !locationRe.MatchString(region) {
		return cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "azure: %q is not a location", region).WithField("region"))
	}
	if !s.cred.allowsLocation(region) {
		return cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "azure: location %s is not in this credential's locations", region).WithField("region"))
	}
	return nil
}

// RegionCatalog lists one location's sizes, images and subnets. Prices
// come from RegionPrices.
func (p *Provider) RegionCatalog(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionOffer, error) {
	s, err := p.session(ctx, cred)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	if err := s.regionArg(region); err != nil {
		return cloud.RegionOffer{}, err
	}
	var (
		wg                     sync.WaitGroup
		skus                   []skuDetail
		official, own, gallery []apiv1.CloudOption
		vnets                  []vnetInfo
		errSKU, errOff, errOwn error
		errGal, errNet         error
	)
	run := func(f func()) {
		wg.Add(1)
		go func() { defer wg.Done(); f() }()
	}
	run(func() { skus, errSKU = s.allSKUs(ctx, region) })
	run(func() { official, errOff = s.officialImages(ctx, region, p.opts.ImageConcurrency) })
	run(func() { own, errOwn = s.accountImages(ctx, region) })
	run(func() { gallery, errGal = s.galleryImages(ctx, region, p.opts.ImageConcurrency) })
	run(func() { vnets, errNet = s.vnets(ctx) })
	wg.Wait()
	if errGal != nil && (statusOf(errGal) == 403 || in(authCodes, codeOf(errGal))) {
		// Galleries are optional: a role without galleries read (granted
		// before card CS3) still lists everything else; the check reports it.
		p.log.Info("azure: compute galleries not readable; gallery images not listed", "err", errorText(classify(errGal)))
		gallery, errGal = nil, nil
	}
	for _, e := range []error{errSKU, errOff, errOwn, errGal, errNet} {
		if e != nil {
			return cloud.RegionOffer{}, classify(e)
		}
	}
	images := append(append(append([]apiv1.CloudOption{}, own...), gallery...), official...)
	return cloud.RegionOffer{Sizes: sizeOptions(s.cred, region, skus), Images: images, Networks: networkOptions(vnets, region),
		Disk: apiv1.CloudDisk{Type: s.cred.DiskSKU, MinGiB: diskMinGiB, MaxGiB: diskMaxGiB}, Currency: "USD"}, nil
}

// RegionPrices reads the location's pay-as-you-go list prices for every
// VM size (Linux, and Windows license included), the disk SKU's tiers and
// the Standard static public IPv4 (folded into size prices when
// public_ip). Spot and low-priority meters are ignored.
func (p *Provider) RegionPrices(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionPrices, error) {
	s, err := p.session(ctx, cred)
	if err != nil {
		return cloud.RegionPrices{}, err
	}
	if err := s.regionArg(region); err != nil {
		return cloud.RegionPrices{}, err
	}
	skus, err := s.allSKUs(ctx, region)
	if err != nil {
		return cloud.RegionPrices{}, classify(err)
	}
	lp, err := p.fetchPrices(ctx, region, s.cred, nil)
	if err != nil {
		return cloud.RegionPrices{}, classify(err)
	}
	extra := int64(0)
	if s.cred.publicIP() {
		if lp.PublicIP == 0 {
			return cloud.RegionPrices{}, apiv1.Errorf(apiv1.CodeUnavailable, "azure prices: no public IPv4 list price found in %s", region)
		}
		extra = lp.PublicIP
	}
	out := cloud.RegionPrices{Sizes: map[string]int64{}}
	for _, k := range skus {
		key := strings.ToLower(k.name)
		if m, ok := lp.Linux[key]; ok {
			out.Sizes[sizeRef{k.name, region, "linux"}.id()] = m + extra
		}
		if m, ok := lp.Windows[key]; ok && k.arch == "amd64" {
			out.Sizes[sizeRef{k.name, region, "windows"}.id()] = m + extra
		}
	}
	out.DiskTiers, out.DiskPerGiB = diskTiers(lp.Tiers, diskProducts[s.cred.DiskSKU].letter)
	if len(out.DiskTiers) == 0 {
		return cloud.RegionPrices{}, apiv1.Errorf(apiv1.CodeUnavailable, "azure prices: no %s list price found in %s", diskProducts[s.cred.DiskSKU].label, region)
	}
	return out, nil
}

// ResolveImage validates a typed image reference (URN, image:<rg>:<name>,
// managed or gallery image resource ID) in region with the API.
func (p *Provider) ResolveImage(ctx context.Context, cred cloud.Credential, region, ref string) (apiv1.CloudOption, error) {
	s, err := p.session(ctx, cred)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	if err := s.regionArg(region); err != nil {
		return apiv1.CloudOption{}, err
	}
	r, ok := parseImage(ref)
	if !ok {
		return apiv1.CloudOption{}, invalid("image", "azure: %q is not an image reference (Publisher:Offer:Sku:Version URN, image:<group>:<name>, or a managed or Compute Gallery image resource ID)", ref)
	}
	im, err := s.image(ctx, region, r)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	return s.imageOption(ctx, ref, region, r, im), nil
}

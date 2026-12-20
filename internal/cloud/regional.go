package cloud

import (
	"context"
	"slices"

	apiv1 "eridian/api/v1"
)

// Catalog v2 (card CS6): adapters list regions first, then one region's
// options on demand, with prices loaded separately so a region's sizes can
// be shown before every price is known. Adapters that only implement
// Provider.Catalog keep working through Regional's fallback.

// RegionOffer is one region's options as an adapter returns them: every
// size, image and network offered there (not limited to defaults). Images
// carry Family/Source/PackageFormat; sizes Type/Family/GPUs.
type RegionOffer struct {
	Sizes    []apiv1.CloudSize
	Images   []apiv1.CloudOption
	Networks []apiv1.CloudOption
	// Disk is the boot disk type and bounds; its prices may be zero until
	// RegionPrices fills them in.
	Disk apiv1.CloudDisk
	// Currency defaults to USD.
	Currency string
	// PricesIncluded: Sizes and Disk already carry list prices and
	// RegionPrices is not called.
	PricesIncluded bool
}

// RegionPrices are one region's list prices (micro-USD per month).
type RegionPrices struct {
	// Sizes by CloudSize.ID; a size missing here has no list price
	// (price_state unavailable).
	Sizes      map[string]int64
	DiskPerGiB int64
	DiskTiers  []apiv1.CloudDiskTier
}

// RegionalProvider is the catalog v2 adapter interface. Adapters cache
// nothing for it: the engine caches regions and offers (catalog TTL) and
// prices (price TTL) per account and region.
type RegionalProvider interface {
	// Regions lists every region the credentials can see, including
	// opt-in regions not enabled (Available false, Reason
	// opt_in_required).
	Regions(ctx context.Context, cred Credential) ([]apiv1.CloudRegionInfo, error)
	// RegionCatalog lists one region's sizes, images and networks.
	RegionCatalog(ctx context.Context, cred Credential, region string) (RegionOffer, error)
	// RegionPrices fetches one region's list prices (may be slow).
	RegionPrices(ctx context.Context, cred Credential, region string) (RegionPrices, error)
	// ResolveImage validates a typed image reference (ID, URN, self-link)
	// in region and describes it; unknown references fail with
	// invalid_argument (field image) or not_found.
	ResolveImage(ctx context.Context, cred Credential, region, ref string) (apiv1.CloudOption, error)
}

// Regional returns p's catalog v2 implementation, or a fallback over
// p.Catalog for adapters that have none.
func Regional(p Provider) RegionalProvider {
	if r, ok := p.(RegionalProvider); ok {
		return r
	}
	return fallback{p}
}

// fallback serves catalog v2 from a v1 catalog. It is not cached by the
// engine: v1 adapters cache their catalog themselves, and estimates keep
// seeing price changes exactly as before.
type fallback struct{ p Provider }

func isFallback(r RegionalProvider) bool {
	_, ok := r.(fallback)
	return ok
}

func (f fallback) Regions(ctx context.Context, cred Credential) ([]apiv1.CloudRegionInfo, error) {
	c, err := f.p.Catalog(ctx, cred)
	if err != nil {
		return nil, err
	}
	out := make([]apiv1.CloudRegionInfo, 0, len(c.Regions))
	for _, r := range c.Regions {
		out = append(out, apiv1.CloudRegionInfo{ID: r.ID, Name: r.Name, Available: true})
	}
	return out, nil
}

func (f fallback) RegionCatalog(ctx context.Context, cred Credential, region string) (RegionOffer, error) {
	c, err := f.p.Catalog(ctx, cred)
	if err != nil {
		return RegionOffer{}, err
	}
	if !slices.ContainsFunc(c.Regions, func(r apiv1.CloudRegion) bool { return r.ID == region }) {
		return RegionOffer{}, Permanent(apiv1.Errorf(apiv1.CodeNotFound, "region %q is not offered by this account", region).WithField("region"))
	}
	o := RegionOffer{Disk: c.Disk, Currency: c.Currency, PricesIncluded: true}
	for _, z := range c.Sizes {
		if z.AvailableIn(region) {
			z.PriceState = apiv1.PriceKnown
			o.Sizes = append(o.Sizes, z)
		}
	}
	for _, im := range c.Images {
		if im.AvailableIn(region) {
			o.Images = append(o.Images, im)
		}
	}
	for _, n := range c.Networks {
		if n.AvailableIn(region) {
			o.Networks = append(o.Networks, n)
		}
	}
	return o, nil
}

func (f fallback) RegionPrices(ctx context.Context, cred Credential, region string) (RegionPrices, error) {
	o, err := f.RegionCatalog(ctx, cred, region)
	if err != nil {
		return RegionPrices{}, err
	}
	p := RegionPrices{Sizes: map[string]int64{}, DiskPerGiB: o.Disk.MonthlyUSDMicrosPerGiB, DiskTiers: o.Disk.Tiers}
	for _, z := range o.Sizes {
		p.Sizes[z.ID] = z.MonthlyUSDMicros
	}
	return p, nil
}

func (f fallback) ResolveImage(ctx context.Context, cred Credential, region, ref string) (apiv1.CloudOption, error) {
	o, err := f.RegionCatalog(ctx, cred, region)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	for _, im := range o.Images {
		if im.ID == ref {
			return im, nil
		}
	}
	return apiv1.CloudOption{}, Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, "image %q is not available in %s", ref, region).WithField("image"))
}

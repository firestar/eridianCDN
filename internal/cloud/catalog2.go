package cloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Catalog v2 engine (card CS6): per-account region lists and per-region
// offers cached for the catalog TTL, prices cached for the price TTL and
// loaded in the background, allow-lists applied on read, server-side
// filters and cursor pagination.

const (
	// priceRetry is how long a failed price fetch is reported before it
	// is tried again.
	priceRetry = time.Minute
	// DefaultPriceTimeout bounds one background price fetch.
	DefaultPriceTimeout = 5 * time.Minute
	// estimatePriceWait is how long an estimate waits for prices that are
	// loading before it reports price_loading.
	estimatePriceWait = 20 * time.Second
)

type catalogCache struct {
	mu      sync.Mutex
	regions map[string]cachedRegions
	offers  map[string]*cachedOffer
	prices  map[string]*priceEntry
}

type cachedRegions struct {
	list []apiv1.CloudRegionInfo
	at   time.Time
}

type cachedOffer struct {
	offer    RegionOffer
	at       time.Time
	resolved map[string]apiv1.CloudOption // typed images resolved in this region
}

type priceEntry struct {
	prices   *RegionPrices // last good prices (may be stale while reloading)
	at       time.Time
	loading  bool
	done     chan struct{} // closed when the running load ends
	err      string
	failedAt time.Time
}

func newCatalogCache() *catalogCache {
	return &catalogCache{regions: map[string]cachedRegions{}, offers: map[string]*cachedOffer{}, prices: map[string]*priceEntry{}}
}

func (s *Service) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

// accountKey identifies an account's cache entries; a different
// credential reference (rotation to another ref) starts fresh.
func accountKey(a apiv1.CloudAccount) string { return a.ID + "|" + a.CredentialRef }

// InvalidateCatalog drops every cached region list, offer and price of the
// account (a running price load finishes into a detached entry).
func (s *Service) InvalidateCatalog(accountID string) {
	s.cat.mu.Lock()
	defer s.cat.mu.Unlock()
	pre := accountID + "|"
	for k := range s.cat.regions {
		if strings.HasPrefix(k, pre) {
			delete(s.cat.regions, k)
		}
	}
	for k := range s.cat.offers {
		if strings.HasPrefix(k, pre) {
			delete(s.cat.offers, k)
		}
	}
	for k := range s.cat.prices {
		if strings.HasPrefix(k, pre) {
			delete(s.cat.prices, k)
		}
	}
}

// session is one account's provider and credential for a request.
type session struct {
	a    apiv1.CloudAccount
	p    Provider // the adapter itself (optional interfaces such as FirewallPlanner)
	pr   RegionalProvider
	cred Credential
	set  apiv1.CloudSettings
}

func (s *Service) open(ctx context.Context, a apiv1.CloudAccount) (*session, error) {
	p, err := s.provider(a.Provider)
	if err != nil {
		return nil, err
	}
	cred, err := s.readCredential(a)
	if err != nil {
		return nil, err
	}
	set, err := s.CloudSettings(ctx)
	if err != nil {
		return nil, err
	}
	return &session{a: a, p: p, pr: Regional(p), cred: cred, set: set}, nil
}

func (ss *session) catalogTTL() time.Duration {
	return time.Duration(cmp.Or(ss.set.CatalogTTLSeconds, apiv1.DefaultCatalogTTLSeconds)) * time.Second
}

func (ss *session) priceTTL() time.Duration {
	return time.Duration(cmp.Or(ss.set.PriceTTLSeconds, apiv1.DefaultPriceTTLSeconds)) * time.Second
}

// providerError keeps API errors and wraps anything else as unavailable.
func providerError(what string, err error) error {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e
	}
	return apiv1.Errorf(apiv1.CodeUnavailable, "provider %s: %s", what, errorMessage(err))
}

// regions returns the account's regions with allow-list reasons applied.
func (s *Service) regions(ctx context.Context, ss *session) ([]apiv1.CloudRegionInfo, time.Time, error) {
	key := accountKey(ss.a)
	cache := !isFallback(ss.pr)
	now := s.now()
	if cache {
		s.cat.mu.Lock()
		e, ok := s.cat.regions[key]
		s.cat.mu.Unlock()
		if ok && now.Sub(e.at) < ss.catalogTTL() {
			return allowRegions(ss.a.Settings, e.list), e.at, nil
		}
	}
	cctx, cancel := s.call(ctx)
	defer cancel()
	list, err := ss.pr.Regions(cctx, ss.cred)
	if err != nil {
		return nil, time.Time{}, providerError("regions", err)
	}
	list = slices.Clone(list)
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Available != list[j].Available {
			return list[i].Available
		}
		return list[i].ID < list[j].ID
	})
	if cache {
		s.cat.mu.Lock()
		s.cat.regions[key] = cachedRegions{list: list, at: now}
		s.cat.mu.Unlock()
	}
	return allowRegions(ss.a.Settings, list), now, nil
}

func allowRegions(set *apiv1.CloudAccountSettings, list []apiv1.CloudRegionInfo) []apiv1.CloudRegionInfo {
	out := make([]apiv1.CloudRegionInfo, len(list))
	for i, r := range list {
		if r.Available && !set.AllowsRegion(r.ID) {
			r.Available, r.Reason, r.Detail = false, apiv1.RegionNotAllowed, "not in this account's allowed regions (Cloud account settings)"
		}
		out[i] = r
	}
	return out
}

// offer returns a region's raw offer (cached unless fallback).
func (s *Service) offer(ctx context.Context, ss *session, region string) (*cachedOffer, error) {
	key := accountKey(ss.a) + "|" + region
	cache := !isFallback(ss.pr)
	now := s.now()
	if cache {
		s.cat.mu.Lock()
		e, ok := s.cat.offers[key]
		s.cat.mu.Unlock()
		if ok && now.Sub(e.at) < ss.catalogTTL() {
			return e, nil
		}
	}
	cctx, cancel := s.call(ctx)
	defer cancel()
	o, err := ss.pr.RegionCatalog(cctx, ss.cred, region)
	if err != nil {
		return nil, providerError("catalog", err)
	}
	e := &cachedOffer{offer: o, at: now, resolved: map[string]apiv1.CloudOption{}}
	if cache {
		s.cat.mu.Lock()
		s.cat.offers[key] = e
		s.cat.mu.Unlock()
	}
	return e, nil
}

// prices returns the region's prices (possibly stale while a reload runs),
// starting a background load when none are fresh. state is known, loading
// or unavailable.
func (s *Service) prices(ss *session, region string) (p *RegionPrices, state, msg string, done <-chan struct{}) {
	key := accountKey(ss.a) + "|" + region
	now := s.now()
	s.cat.mu.Lock()
	defer s.cat.mu.Unlock()
	e := s.cat.prices[key]
	if e == nil {
		e = &priceEntry{}
		s.cat.prices[key] = e
	}
	fresh := e.prices != nil && now.Sub(e.at) < ss.priceTTL()
	retryWait := e.err != "" && now.Sub(e.failedAt) < priceRetry
	if !fresh && !e.loading && !retryWait {
		e.loading, e.done = true, make(chan struct{})
		go s.loadPrices(ss, region, e)
	}
	switch {
	case e.prices != nil:
		return e.prices, apiv1.PriceKnown, "", nil
	case e.loading:
		return nil, apiv1.PriceLoading, "", e.done
	default:
		return nil, apiv1.PriceUnavailable, e.err, nil
	}
}

// loadPrices fetches a region's prices into e. An entry dropped by
// InvalidateCatalog meanwhile is updated but no longer reachable.
func (s *Service) loadPrices(ss *session, region string, e *priceEntry) {
	timeout := cmp.Or(s.opts.PriceTimeout, DefaultPriceTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	p, err := ss.pr.RegionPrices(ctx, ss.cred, region)
	s.cat.mu.Lock()
	defer s.cat.mu.Unlock()
	if err != nil {
		e.err, e.failedAt = errorMessage(err), s.now()
		s.log.Warn("cloud price fetch failed", "account", ss.a.ID, "region", region, "err", e.err)
	} else {
		e.prices, e.at, e.err = &p, s.now(), ""
	}
	e.loading = false
	close(e.done)
}

// regionView is a region's offer after allow-lists, with prices merged and
// images marked (disabled with a reason when no first-boot package fits).
type regionView struct {
	region      string
	currency    string // native (offer) currency
	disk        apiv1.CloudDisk
	sizes       []apiv1.CloudSize   // allowed sizes
	excluded    map[string]bool     // size IDs outside allowed_sizes
	images      []apiv1.CloudOption // marked
	networks    []apiv1.CloudOption
	prices      string
	pricesError string
	diskPriced  bool
	fetchedAt   time.Time
	entry       *cachedOffer
	// v49: USD rate of a non-USD currency (cloud settings currency_rates)
	// and whether it is missing.
	rate        string
	rateMissing bool
}

func (s *Service) view(ctx context.Context, ss *session, region string, wait time.Duration) (*regionView, error) {
	e, err := s.offer(ctx, ss, region)
	if err != nil {
		return nil, err
	}
	o := e.offer
	v := &regionView{region: region, currency: cmp.Or(o.Currency, "USD"), disk: o.Disk, excluded: map[string]bool{},
		networks: slices.Clone(o.Networks), fetchedAt: e.at, entry: e, prices: apiv1.PriceKnown, diskPriced: true}
	var p *RegionPrices
	if !o.PricesIncluded {
		var done <-chan struct{}
		p, v.prices, v.pricesError, done = s.prices(ss, region)
		if done != nil && wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-done:
			case <-t.C:
			case <-ctx.Done():
			}
			t.Stop()
			p, v.prices, v.pricesError, _ = s.prices(ss, region)
		}
		if p != nil {
			v.disk.MonthlyUSDMicrosPerGiB, v.disk.Tiers = p.DiskPerGiB, p.DiskTiers
		}
		v.diskPriced = p != nil && (p.DiskPerGiB > 0 || len(p.DiskTiers) > 0)
	}
	for _, z := range o.Sizes {
		if !ss.a.Settings.AllowsSize(z) {
			v.excluded[z.ID] = true
			continue
		}
		if !o.PricesIncluded {
			z.MonthlyUSDMicros, z.PriceState = 0, v.prices
			if p != nil {
				if m, ok := p.Sizes[z.ID]; ok {
					z.MonthlyUSDMicros, z.PriceState = m, apiv1.PriceKnown
				} else {
					z.PriceState = apiv1.PriceUnavailable
				}
			}
		} else if z.PriceState == "" {
			z.PriceState = apiv1.PriceKnown
		}
		v.sizes = append(v.sizes, z)
	}
	for _, im := range o.Images {
		v.images = append(v.images, s.markImage(im))
	}
	applyCurrency(v, o.PricesIncluded, ss.set)
	return v, nil
}

// applyCurrency converts a non-USD offer (v49). Prices merged from
// RegionPrices are in the offer's currency, as are the native fields of
// an offer with PricesIncluded; they move to the native fields, and the
// USD fields get the equivalent at the controller's rate. Without a rate
// the USD fields are 0, sizes are unavailable with currency_rate_missing
// (the native price still shows) and nothing can be provisioned. Rates
// are read per request: a changed rate applies at once.
func applyCurrency(v *regionView, included bool, set apiv1.CloudSettings) {
	if v.currency == "USD" {
		return
	}
	rate, ppm, ok := set.RateFor(v.currency)
	v.rate, v.rateMissing = rate, !ok
	conv := func(native int64) int64 {
		if !ok {
			return 0
		}
		usd, fine := apiv1.ConvertToUSDMicros(native, ppm)
		if !fine {
			return 0
		}
		return usd
	}
	// The tiers may be the cached offer's (or price entry's) slice: copy
	// before writing so concurrent views never share or mutate the cache.
	v.disk.Tiers = slices.Clone(v.disk.Tiers)
	if !included {
		v.disk.MonthlyNativeMicrosPerGiB = v.disk.MonthlyUSDMicrosPerGiB
		for i := range v.disk.Tiers {
			v.disk.Tiers[i].MonthlyNativeMicros = v.disk.Tiers[i].MonthlyUSDMicros
		}
	}
	v.disk.MonthlyUSDMicrosPerGiB = conv(v.disk.MonthlyNativeMicrosPerGiB)
	for i := range v.disk.Tiers {
		v.disk.Tiers[i].MonthlyUSDMicros = conv(v.disk.Tiers[i].MonthlyNativeMicros)
	}
	for i := range v.sizes {
		z := &v.sizes[i]
		z.NativeCurrency = v.currency
		if !included {
			z.MonthlyNativeMicros = z.MonthlyUSDMicros
		}
		z.MonthlyUSDMicros = conv(z.MonthlyNativeMicros)
		if !ok && z.PriceIsKnown() {
			z.PriceState, z.CurrencyRateMissing = apiv1.PriceUnavailable, true
		}
	}
}

// markImage disables images Eridian cannot run on or install onto.
func (s *Service) markImage(im apiv1.CloudOption) apiv1.CloudOption {
	if im.Disabled {
		return im
	}
	if im.OS != "" && im.OS != "linux" && im.OS != "windows" {
		im.Disabled, im.Reason, im.Detail = true, apiv1.ReasonUnsupported, fmt.Sprintf("Eridian nodes run on linux or windows, not %s", im.OS)
		return im
	}
	if im.Eridian {
		return im
	}
	if platOS, arch, ok := s.packageFor(im, apiv1.CloudSize{}); !ok {
		im.Disabled, im.Reason = true, apiv1.ReasonNoPackage
		im.Detail = fmt.Sprintf("no %s/%s%s Eridian package for this version; add one under Settings > Cloud provisioning > Custom packages, or use an eridian-image",
			platOS, cmp.Or(arch, "any-arch"), formatSuffix(im.PackageFormat))
		if st := s.feedStatus(); st != "" {
			im.Detail += ". " + st
		}
	}
	return im
}

func formatSuffix(f string) string {
	if f == "" {
		return ""
	}
	return " " + f
}

// sortSizes orders by known monthly price, unknown prices last, then ID.
// v49: sizes priced only in their own currency (no USD rate set) sort by
// that native price; one region's sizes share one currency.
func sortSizes(list []apiv1.CloudSize) {
	priced := func(z apiv1.CloudSize) (int64, bool) {
		if z.PriceIsKnown() {
			return z.MonthlyUSDMicros, true
		}
		if z.CurrencyRateMissing && z.MonthlyNativeMicros > 0 {
			return z.MonthlyNativeMicros, true
		}
		return 0, false
	}
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		pa, ka := priced(a)
		pb, kb := priced(b)
		if ka != kb {
			return ka
		}
		if ka && pa != pb {
			return pa < pb
		}
		return a.ID < b.ID
	})
}

var sourceOrder = map[string]int{apiv1.ImageAccount: 0, apiv1.ImageOfficial: 1, apiv1.ImageShared: 2, apiv1.ImageSpecific: 3}

// sortImages: enabled first, the account's own images, then official
// families, then shared; by name.
func sortImages(list []apiv1.CloudOption) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.Disabled != b.Disabled {
			return !a.Disabled
		}
		if oa, ob := sourceOrder[a.Source], sourceOrder[b.Source]; oa != ob {
			return oa < ob
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ID < b.ID
	})
}

func page[T any](q apiv1.CloudCatalogQuery, all []T) ([]T, int, string, error) {
	off, err := q.Offset()
	if err != nil {
		return nil, 0, "", err
	}
	lim := q.PageLimit()
	if off > len(all) {
		off = len(all)
	}
	end := min(off+lim, len(all))
	next := ""
	if end < len(all) {
		next = q.CursorAt(end)
	}
	items := all[off:end]
	if items == nil {
		items = []T{}
	}
	return items, len(all), next, nil
}

func facets(v *regionView) apiv1.CloudCatalogFacets {
	f := apiv1.CloudCatalogFacets{SizeFamilies: []string{}, ImageFamilies: []string{}, Archs: []string{}, OS: []string{},
		Sizes: len(v.sizes), Images: len(v.images), Networks: len(v.networks)}
	add := func(list *[]string, s string) {
		if s != "" && !slices.Contains(*list, s) {
			*list = append(*list, s)
		}
	}
	for _, z := range v.sizes {
		add(&f.SizeFamilies, z.Family)
		add(&f.Archs, z.Arch)
		f.MaxVCPU, f.MaxMemoryMiB = max(f.MaxVCPU, z.VCPU), max(f.MaxMemoryMiB, z.MemoryMiB)
		f.GPU = f.GPU || z.GPUs > 0 || z.Accelerated
	}
	for _, im := range v.images {
		add(&f.ImageFamilies, im.Family)
		add(&f.Archs, im.Arch)
		add(&f.OS, im.OS)
	}
	for _, l := range [][]string{f.SizeFamilies, f.ImageFamilies, f.Archs, f.OS} {
		sort.Strings(l)
	}
	return f
}

// openAccount reads the account and opens a session for it.
func (s *Service) openAccount(ctx context.Context, id string) (*session, error) {
	a, err := s.GetAccount(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.open(ctx, a)
}

// RegionList returns every region of the account (catalog v2).
func (s *Service) RegionList(ctx context.Context, id string) (apiv1.CloudRegionList, error) {
	ss, err := s.openAccount(ctx, id)
	if err != nil {
		return apiv1.CloudRegionList{}, err
	}
	list, at, err := s.regions(ctx, ss)
	if err != nil {
		return apiv1.CloudRegionList{}, err
	}
	return apiv1.CloudRegionList{Schema: apiv1.SchemaCloudRegionList, AccountID: ss.a.ID, Provider: ss.a.Provider,
		Regions: list, FetchedAt: at.UTC()}, nil
}

// region checks that the account may use region.
func (s *Service) region(ctx context.Context, ss *session, region string) (apiv1.CloudRegionInfo, error) {
	list, _, err := s.regions(ctx, ss)
	if err != nil {
		return apiv1.CloudRegionInfo{}, err
	}
	for _, r := range list {
		if r.ID != region {
			continue
		}
		if !r.Available {
			return r, precondition("region_unavailable", "region %s cannot be used: %s", region, cmp.Or(r.Detail, r.Reason)).
				WithField("region").WithDetail("region_reason", r.Reason)
		}
		return r, nil
	}
	return apiv1.CloudRegionInfo{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "region %q is not offered by this account", region).WithField("region")
}

// RegionCatalog returns one region's options, filtered and paginated.
func (s *Service) RegionCatalog(ctx context.Context, id, region string, q apiv1.CloudCatalogQuery) (apiv1.CloudRegionCatalog, error) {
	ss, err := s.openAccount(ctx, id)
	if err != nil {
		return apiv1.CloudRegionCatalog{}, err
	}
	if _, err := s.region(ctx, ss, region); err != nil {
		return apiv1.CloudRegionCatalog{}, err
	}
	v, err := s.view(ctx, ss, region, 0)
	if err != nil {
		return apiv1.CloudRegionCatalog{}, err
	}
	out := apiv1.CloudRegionCatalog{Schema: apiv1.SchemaCloudRegionCatalog, AccountID: ss.a.ID, Provider: ss.a.Provider,
		Region: region, Currency: "USD", Disk: v.disk, Prices: v.prices, PricesError: v.pricesError,
		Facets: facets(v), FetchedAt: v.fetchedAt.UTC()}
	if v.currency != "USD" {
		out.NativeCurrency, out.CurrencyRate, out.CurrencyRateMissing = v.currency, v.rate, v.rateMissing
	}
	if !v.diskPriced && out.Prices == apiv1.PriceKnown && v.needsDiskPrice() {
		out.Prices = apiv1.PriceUnavailable
		out.PricesError = cmp.Or(out.PricesError, "no disk list price")
	}
	if q.List == "" || q.List == apiv1.CatalogSizes {
		var hits []apiv1.CloudSize
		for _, z := range v.sizes {
			if q.MatchSize(z) {
				hits = append(hits, z)
			}
		}
		sortSizes(hits)
		items, total, next, err := page(q, hits)
		if err != nil {
			return out, err
		}
		out.Sizes = &apiv1.CloudSizePage{Items: items, Total: total, NextCursor: next}
	}
	if q.List == "" || q.List == apiv1.CatalogImages {
		var hits []apiv1.CloudOption
		for _, im := range v.images {
			if q.MatchImage(im) {
				hits = append(hits, im)
			}
		}
		sortImages(hits)
		items, total, next, err := page(q, hits)
		if err != nil {
			return out, err
		}
		out.Images = &apiv1.CloudOptionPage{Items: items, Total: total, NextCursor: next}
	}
	if q.List == "" || q.List == apiv1.CatalogNetworks {
		var hits []apiv1.CloudOption
		for _, n := range v.networks {
			if q.MatchNetwork(n) {
				hits = append(hits, n)
			}
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].Name < hits[j].Name })
		items, total, next, err := page(q, hits)
		if err != nil {
			return out, err
		}
		out.Networks = &apiv1.CloudOptionPage{Items: items, Total: total, NextCursor: next}
	}
	return out, nil
}

// resolveImage finds ref among the region's images or asks the provider
// (typed image IDs, URNs, self-links); results are cached with the offer.
func (s *Service) resolveImage(ctx context.Context, ss *session, v *regionView, ref string) (apiv1.CloudOption, error) {
	for _, im := range v.images {
		if im.ID == ref {
			return im, nil
		}
	}
	s.cat.mu.Lock()
	im, ok := v.entry.resolved[ref]
	s.cat.mu.Unlock()
	if !ok {
		cctx, cancel := s.call(ctx)
		defer cancel()
		var err error
		if im, err = ss.pr.ResolveImage(cctx, ss.cred, v.region, ref); err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeNotFound || apiv1.CodeOf(err) == apiv1.CodeInvalidArgument {
				return apiv1.CloudOption{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "image %q is not available in %s: %s", ref, v.region, errorMessage(err)).WithField("image")
			}
			return apiv1.CloudOption{}, providerError("image lookup", err)
		}
		if im.ID == "" {
			im.ID = ref
		}
		im.Source = cmp.Or(im.Source, apiv1.ImageSpecific)
		if !isFallback(ss.pr) {
			s.cat.mu.Lock()
			v.entry.resolved[ref] = im
			s.cat.mu.Unlock()
		}
	}
	return s.markImage(im), nil
}

// ResolveImage validates a typed image reference in region.
func (s *Service) ResolveImage(ctx context.Context, id, region, ref string) (apiv1.CloudImageResult, error) {
	if !apiv1.ValidImageRef(ref) {
		return apiv1.CloudImageResult{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "ref: an image ID or reference up to %d characters without spaces", apiv1.MaxCloudImageRef).WithField("ref")
	}
	ss, err := s.openAccount(ctx, id)
	if err != nil {
		return apiv1.CloudImageResult{}, err
	}
	if _, err := s.region(ctx, ss, region); err != nil {
		return apiv1.CloudImageResult{}, err
	}
	v, err := s.view(ctx, ss, region, 0)
	if err != nil {
		return apiv1.CloudImageResult{}, err
	}
	im, err := s.resolveImage(ctx, ss, v, ref)
	if err != nil {
		return apiv1.CloudImageResult{}, err
	}
	return apiv1.CloudImageResult{Schema: apiv1.SchemaCloudImage, Region: region, Image: im}, nil
}

// selection prices a request from the v2 catalog: a single-region
// catalog holding exactly the chosen image and size, the region's
// networks and the priced disk, for estimate and checkPackage.
func (s *Service) selection(ctx context.Context, ss *session, req apiv1.CloudProvisionRequest) (apiv1.CloudCatalog, error) {
	r, err := s.region(ctx, ss, req.Region)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	v, err := s.view(ctx, ss, req.Region, cmp.Or(s.opts.EstimatePriceWait, estimatePriceWait))
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	img, err := s.resolveImage(ctx, ss, v, req.Image)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	img.ID = req.Image // the reference the request (and Create) uses
	if v.excluded[req.Size] {
		return apiv1.CloudCatalog{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "size %q is not in this account's allowed sizes", req.Size).
			WithField("size").WithDetail("reason", apiv1.ReasonNotAllowed)
	}
	c := apiv1.CloudCatalog{Currency: "USD", Regions: []apiv1.CloudRegion{{ID: r.ID, Name: r.Name}},
		Images: []apiv1.CloudOption{img}, Networks: v.networks, Disk: v.disk}
	if v.currency != "USD" {
		c.NativeCurrency, c.CurrencyRate, c.CurrencyRateMissing = v.currency, v.rate, v.rateMissing
	}
	for _, z := range v.sizes {
		if z.ID != req.Size {
			continue
		}
		if z.Disabled {
			return c, apiv1.Errorf(apiv1.CodeInvalidArgument, "size %q cannot be used in %s: %s", z.ID, req.Region, cmp.Or(z.Detail, z.Reason)).WithField("size")
		}
		// v49: a size priced only in its own currency (no USD rate yet)
		// is still estimated natively; creation is refused.
		if !z.PriceIsKnown() && !(z.CurrencyRateMissing && z.MonthlyNativeMicros > 0) {
			return c, priceError(z.PriceState, v.pricesError, "size %q", z.ID)
		}
		c.Sizes = []apiv1.CloudSize{z}
	}
	// Sizes with an included disk (v49) need no disk price.
	if len(c.Sizes) > 0 && c.Sizes[0].IncludedDiskGiB == 0 && !v.diskPriced {
		return c, priceError(v.prices, v.pricesError, "the %s disk", v.disk.Type)
	}
	return c, nil
}

// needsDiskPrice reports whether some size is priced without its disk.
func (v *regionView) needsDiskPrice() bool {
	for _, z := range v.sizes {
		if z.IncludedDiskGiB == 0 {
			return true
		}
	}
	return len(v.sizes) == 0
}

// priceError refuses cost review without a known price (unavailable,
// retryable; reason price_loading or price_unavailable).
func priceError(state, why, format string, a ...any) error {
	what := fmt.Sprintf(format, a...)
	if state == apiv1.PriceLoading {
		return apiv1.Errorf(apiv1.CodeUnavailable, "the list price of %s is still loading; try again shortly", what).
			WithField("size").WithDetail("reason", "price_loading")
	}
	return apiv1.Errorf(apiv1.CodeUnavailable, "%s has no known list price%s; cost cannot be reviewed", what, colonWhy(why)).
		WithField("size").WithDetail("reason", "price_unavailable")
}

func colonWhy(why string) string {
	if why == "" {
		return ""
	}
	return ": " + why
}

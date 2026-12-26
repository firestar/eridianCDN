package v1

import (
	"encoding/base64"
	"fmt"
	"hash/fnv"
	"math"
	"math/big"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Cloud catalog v2 (card CS6, v29). The v1 catalog
// (GET /api/v1/cloud-accounts/{id}/catalog) lists every region with every
// image and size in one response; showing every option a cloud offers makes
// that too slow. v2 splits it:
//
//	GET /api/v1/cloud-accounts/{id}/catalog/regions           eridian.cloud_region_list/v1
//	GET /api/v1/cloud-accounts/{id}/catalog/regions/{region}  eridian.cloud_region_catalog/v1
//	    ?list=sizes|images|networks (default: first page of each)
//	    &q= &arch= &os= &family= &source= &gpu=true|false
//	    &vcpu_min= &vcpu_max= &memory_min_gib= &memory_max_gib= &price_max_usd=
//	    &cursor= &limit=1-500 (default 100)
//	GET /api/v1/cloud-accounts/{id}/catalog/regions/{region}/image?ref=
//	                                                          eridian.cloud_image/v1 (validate a typed image ID)
//	GET|PUT /api/v1/cloud-settings                            eridian.cloud_settings/v1
//	PUT /api/v1/cloud-accounts/{id}/settings                  eridian.cloud_account_settings/v1 (If-Match)
//
// The controller caches each region's catalog (cloud settings
// catalog_ttl_seconds, default 10 minutes) and its prices (price_ttl_seconds,
// default 24 hours). Prices load in the background: a size whose price is
// not known yet has price_state "loading" and cannot be estimated or
// provisioned until it is.

// Cloud catalog v2 schemas.
const (
	SchemaCloudRegionList      = "eridian.cloud_region_list/v1"
	SchemaCloudRegionCatalog   = "eridian.cloud_region_catalog/v1"
	SchemaCloudImage           = "eridian.cloud_image/v1"
	SchemaCloudSettings        = "eridian.cloud_settings/v1"
	SchemaCloudAccountSettings = "eridian.cloud_account_settings/v1"
)

// ResourceCloudSettings holds the controller-wide cloud settings (one
// record, ID CloudSettingsID).
const (
	ResourceCloudSettings ResourceKind = "cloud_settings"
	CloudSettingsID                    = "main"
)

// Region availability reasons (CloudRegionInfo.Reason).
const (
	RegionOptInRequired = "opt_in_required" // the provider account has not enabled this opt-in region
	RegionNotAllowed    = "not_allowed"     // outside the account's allowed_regions
	RegionRestricted    = "restricted"      // the provider refuses new instances here for this account
	// RegionNoNetwork (v30, card CS3) is set on an available region that
	// has no network servers can join yet; Detail says how to create one.
	// Consoles preselect a region without it.
	RegionNoNetwork = "no_network"
)

// Price states (CloudSize.PriceState, CloudRegionCatalog.Prices).
const (
	PriceKnown       = "known"
	PriceLoading     = "loading"
	PriceUnavailable = "unavailable"
)

// Image sources (CloudOption.Source).
const (
	ImageOfficial = "official" // a curated publisher family (CloudImageFamilies)
	ImageAccount  = "account"  // the account's own images
	ImageShared   = "shared"   // images shared with the account
	ImageSpecific = "specific" // typed by the operator and resolved by the provider
)

// Option disabled reasons (CloudOption.Reason, CloudSize.Reason).
const (
	ReasonNoPackage   = "no_package"  // no Eridian first-boot package for the image's OS/arch/format
	ReasonUnsupported = "unsupported" // an OS Eridian nodes do not run on
	ReasonNotAllowed  = "not_allowed" // outside the account's allow-list
	ReasonUnavailable = "unavailable" // the provider has no capacity / the size is restricted
	// ReasonTermsRequired (v30, card CS3): a marketplace image whose terms
	// the provider account has not accepted; Detail names the command.
	ReasonTermsRequired = "terms_required"
)

// NetworkNoEgress (CloudOption.Reason on an enabled network, v30): the
// network has no route to the internet (a private subnet without NAT).
// It can still be picked; estimates carry a network_no_egress warning.
const NetworkNoEgress = "no_egress"

// CloudImageFamily is one curated official image family. Adapters fetch
// the latest image of each family they offer (every architecture) and tag
// it with the family ID.
type CloudImageFamily struct {
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	OS            string          `json:"os"`             // linux, windows
	PackageFormat string          `json:"package_format"` // deb, rpm, msi
	Providers     []CloudProvider `json:"providers,omitempty"`
}

// CloudImageFamilies lists the curated official families (card CS6 §2).
// Windows Server is listed in Full (desktop experience) and Core variants.
var CloudImageFamilies = []CloudImageFamily{
	{ID: "ubuntu-20.04", Name: "Ubuntu 20.04 LTS", OS: "linux", PackageFormat: "deb"},
	{ID: "ubuntu-22.04", Name: "Ubuntu 22.04 LTS", OS: "linux", PackageFormat: "deb"},
	{ID: "ubuntu-24.04", Name: "Ubuntu 24.04 LTS", OS: "linux", PackageFormat: "deb"},
	{ID: "debian-11", Name: "Debian 11", OS: "linux", PackageFormat: "deb"},
	{ID: "debian-12", Name: "Debian 12", OS: "linux", PackageFormat: "deb"},
	{ID: "debian-13", Name: "Debian 13", OS: "linux", PackageFormat: "deb"},
	{ID: "rhel-8", Name: "Red Hat Enterprise Linux 8", OS: "linux", PackageFormat: "rpm"},
	{ID: "rhel-9", Name: "Red Hat Enterprise Linux 9", OS: "linux", PackageFormat: "rpm"},
	{ID: "rhel-10", Name: "Red Hat Enterprise Linux 10", OS: "linux", PackageFormat: "rpm"},
	{ID: "rocky-8", Name: "Rocky Linux 8", OS: "linux", PackageFormat: "rpm"},
	{ID: "rocky-9", Name: "Rocky Linux 9", OS: "linux", PackageFormat: "rpm"},
	{ID: "almalinux-8", Name: "AlmaLinux 8", OS: "linux", PackageFormat: "rpm"},
	{ID: "almalinux-9", Name: "AlmaLinux 9", OS: "linux", PackageFormat: "rpm"},
	{ID: "sles-15", Name: "SUSE Linux Enterprise Server 15", OS: "linux", PackageFormat: "rpm"},
	{ID: "opensuse-leap-15", Name: "openSUSE Leap 15", OS: "linux", PackageFormat: "rpm"},
	{ID: "amazon-linux-2023", Name: "Amazon Linux 2023", OS: "linux", PackageFormat: "rpm", Providers: []CloudProvider{CloudAWS}},
	{ID: "windows-2016", Name: "Windows Server 2016", OS: "windows", PackageFormat: "msi"},
	{ID: "windows-2016-core", Name: "Windows Server 2016 Core", OS: "windows", PackageFormat: "msi"},
	{ID: "windows-2019", Name: "Windows Server 2019", OS: "windows", PackageFormat: "msi"},
	{ID: "windows-2019-core", Name: "Windows Server 2019 Core", OS: "windows", PackageFormat: "msi"},
	{ID: "windows-2022", Name: "Windows Server 2022", OS: "windows", PackageFormat: "msi"},
	{ID: "windows-2022-core", Name: "Windows Server 2022 Core", OS: "windows", PackageFormat: "msi"},
	{ID: "windows-2025", Name: "Windows Server 2025", OS: "windows", PackageFormat: "msi"},
	{ID: "windows-2025-core", Name: "Windows Server 2025 Core", OS: "windows", PackageFormat: "msi"},
}

// ImageFamily returns the curated family with id.
func ImageFamily(id string) (CloudImageFamily, bool) {
	for _, f := range CloudImageFamilies {
		if f.ID == id {
			return f, true
		}
	}
	return CloudImageFamily{}, false
}

// CloudRegionInfo is one region in the v2 region list. Regions the
// account cannot use (an opt-in region it has not enabled, one outside its
// allowed_regions) are listed with Available false and a Reason.
type CloudRegionInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Geography string `json:"geography,omitempty"` // "Europe", "North America" ...
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"` // opt_in_required, not_allowed, restricted
	Detail    string `json:"detail,omitempty"` // human-readable explanation of Reason
}

// CloudRegionList is GET …/catalog/regions (eridian.cloud_region_list/v1).
type CloudRegionList struct {
	Schema    string            `json:"schema"`
	AccountID string            `json:"account_id"`
	Provider  CloudProvider     `json:"provider"`
	Regions   []CloudRegionInfo `json:"regions"`
	FetchedAt time.Time         `json:"fetched_at"`
}

// CloudSizePage is one page of a region's sizes, sorted by monthly price
// (unknown prices last), then ID.
type CloudSizePage struct {
	Items      []CloudSize `json:"items"`
	Total      int         `json:"total"` // matches after filters
	NextCursor string      `json:"next_cursor,omitempty"`
}

// CloudOptionPage is one page of images or networks, sorted by name.
type CloudOptionPage struct {
	Items      []CloudOption `json:"items"`
	Total      int           `json:"total"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

// CloudCatalogFacets summarize a region's options before filters, for
// filter chips.
type CloudCatalogFacets struct {
	SizeFamilies  []string `json:"size_families"`
	ImageFamilies []string `json:"image_families"`
	Archs         []string `json:"archs"`
	OS            []string `json:"os"`
	MaxVCPU       int      `json:"max_vcpu"`
	MaxMemoryMiB  int      `json:"max_memory_mib"`
	GPU           bool     `json:"gpu"` // some size has GPUs
	Sizes         int      `json:"sizes"`
	Images        int      `json:"images"`
	Networks      int      `json:"networks"`
}

// CloudRegionCatalog is GET …/catalog/regions/{region}
// (eridian.cloud_region_catalog/v1): one region's sizes, images and
// networks after the account's allow-lists, filtered and paginated. With
// list= set only that list is returned.
type CloudRegionCatalog struct {
	Schema    string        `json:"schema"`
	AccountID string        `json:"account_id"`
	Provider  CloudProvider `json:"provider"`
	Region    string        `json:"region"`
	// Currency is the unit of every *_usd_micros amount: always USD.
	Currency string    `json:"currency"`
	Disk     CloudDisk `json:"disk"`
	// v49: NativeCurrency is the provider's billing currency when it is not
	// USD (sizes then carry monthly_native_micros), CurrencyRate the
	// controller's USD rate for it (cloud settings currency_rates) and
	// CurrencyRateMissing set when there is none: prices show natively,
	// USD amounts are unknown and nothing can be provisioned.
	NativeCurrency      string `json:"native_currency,omitempty"`
	CurrencyRate        string `json:"currency_rate,omitempty"`
	CurrencyRateMissing bool   `json:"currency_rate_missing,omitempty"`
	// Prices is "known" when every size's price is known, "loading" while
	// the controller fetches them, "unavailable" when the last fetch
	// failed (PricesError says why; retried automatically).
	Prices      string             `json:"prices"`
	PricesError string             `json:"prices_error,omitempty"`
	Sizes       *CloudSizePage     `json:"sizes,omitempty"`
	Images      *CloudOptionPage   `json:"images,omitempty"`
	Networks    *CloudOptionPage   `json:"networks,omitempty"`
	Facets      CloudCatalogFacets `json:"facets"`
	FetchedAt   time.Time          `json:"fetched_at"`
}

// CloudImageResult is a typed image reference resolved by the provider
// (eridian.cloud_image/v1).
type CloudImageResult struct {
	Schema string      `json:"schema"`
	Region string      `json:"region"`
	Image  CloudOption `json:"image"`
}

// Catalog query limits.
const (
	DefaultCatalogLimit = 100
	MaxCatalogLimit     = 500
	maxCatalogQuery     = 128
)

// Catalog lists (CloudCatalogQuery.List).
const (
	CatalogSizes    = "sizes"
	CatalogImages   = "images"
	CatalogNetworks = "networks"
)

// CloudCatalogQuery filters and pages a region catalog. Zero values do not
// filter. Memory bounds are MiB, the price bound micro-USD per month.
type CloudCatalogQuery struct {
	List              string `json:"list,omitempty"`
	Q                 string `json:"q,omitempty"`
	Arch              string `json:"arch,omitempty"`
	OS                string `json:"os,omitempty"`
	Family            string `json:"family,omitempty"`
	Source            string `json:"source,omitempty"`
	GPU               *bool  `json:"gpu,omitempty"`
	VCPUMin           int    `json:"vcpu_min,omitempty"`
	VCPUMax           int    `json:"vcpu_max,omitempty"`
	MemoryMinMiB      int    `json:"memory_min_mib,omitempty"`
	MemoryMaxMiB      int    `json:"memory_max_mib,omitempty"`
	PriceMaxUSDMicros int64  `json:"price_max_usd_micros,omitempty"`
	Cursor            string `json:"cursor,omitempty"`
	Limit             int    `json:"limit,omitempty"`
}

var catalogWordRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func badQuery(field, format string, a ...any) error {
	return Errorf(CodeInvalidArgument, format, a...).WithField(field)
}

// ParseCloudCatalogQuery reads the query string of a region catalog request.
func ParseCloudCatalogQuery(v url.Values) (CloudCatalogQuery, error) {
	var q CloudCatalogQuery
	q.List = v.Get("list")
	switch q.List {
	case "", CatalogSizes, CatalogImages, CatalogNetworks:
	default:
		return q, badQuery("list", "list must be sizes, images or networks")
	}
	q.Q = strings.TrimSpace(v.Get("q"))
	if utf8.RuneCountInString(q.Q) > maxCatalogQuery || strings.ContainsAny(q.Q, "\r\n\x00") {
		return q, badQuery("q", "q: at most %d characters on one line", maxCatalogQuery)
	}
	for _, f := range []struct {
		name string
		dst  *string
	}{{"arch", &q.Arch}, {"os", &q.OS}, {"family", &q.Family}, {"source", &q.Source}} {
		s := strings.ToLower(v.Get(f.name))
		if s != "" && !catalogWordRe.MatchString(s) {
			return q, badQuery(f.name, "%s: 1-64 lowercase letters, digits, '.', '_' or '-'", f.name)
		}
		*f.dst = s
	}
	if s := v.Get("gpu"); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			return q, badQuery("gpu", "gpu must be true or false")
		}
		q.GPU = &b
	}
	ints := []struct {
		name string
		dst  *int
		max  int
	}{{"vcpu_min", &q.VCPUMin, 1 << 16}, {"vcpu_max", &q.VCPUMax, 1 << 16}, {"limit", &q.Limit, MaxCatalogLimit}}
	for _, f := range ints {
		if s := v.Get(f.name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 0 || n > f.max || (f.name == "limit" && n < 1) {
				return q, badQuery(f.name, "%s must be a whole number up to %d", f.name, f.max)
			}
			*f.dst = n
		}
	}
	gib := []struct {
		name string
		dst  *int
	}{{"memory_min_gib", &q.MemoryMinMiB}, {"memory_max_gib", &q.MemoryMaxMiB}}
	for _, f := range gib {
		if s := v.Get(f.name); s != "" {
			x, err := strconv.ParseFloat(s, 64)
			if err != nil || x < 0 || x > 1<<20 || math.IsNaN(x) {
				return q, badQuery(f.name, "%s must be a number of GiB", f.name)
			}
			*f.dst = int(math.Round(x * 1024))
		}
	}
	if s := v.Get("price_max_usd"); s != "" {
		x, err := strconv.ParseFloat(s, 64)
		if err != nil || x < 0 || x > 1e9 || math.IsNaN(x) {
			return q, badQuery("price_max_usd", "price_max_usd must be a monthly amount in USD")
		}
		q.PriceMaxUSDMicros = int64(math.Round(x * 1e6))
	}
	if q.VCPUMax > 0 && q.VCPUMin > q.VCPUMax {
		return q, badQuery("vcpu_min", "vcpu_min is above vcpu_max")
	}
	if q.MemoryMaxMiB > 0 && q.MemoryMinMiB > q.MemoryMaxMiB {
		return q, badQuery("memory_min_gib", "memory_min_gib is above memory_max_gib")
	}
	q.Cursor = v.Get("cursor")
	if q.Cursor != "" && q.List == "" {
		return q, badQuery("cursor", "cursor needs list=sizes, images or networks")
	}
	return q, nil
}

// Values encodes q as a query string (the inverse of ParseCloudCatalogQuery).
func (q CloudCatalogQuery) Values() url.Values {
	v := url.Values{}
	set := func(k, s string) {
		if s != "" {
			v.Set(k, s)
		}
	}
	set("list", q.List)
	set("q", q.Q)
	set("arch", q.Arch)
	set("os", q.OS)
	set("family", q.Family)
	set("source", q.Source)
	if q.GPU != nil {
		v.Set("gpu", strconv.FormatBool(*q.GPU))
	}
	for k, n := range map[string]int{"vcpu_min": q.VCPUMin, "vcpu_max": q.VCPUMax, "limit": q.Limit} {
		if n > 0 {
			v.Set(k, strconv.Itoa(n))
		}
	}
	for k, n := range map[string]int{"memory_min_gib": q.MemoryMinMiB, "memory_max_gib": q.MemoryMaxMiB} {
		if n > 0 {
			v.Set(k, strconv.FormatFloat(float64(n)/1024, 'f', -1, 64))
		}
	}
	if q.PriceMaxUSDMicros > 0 {
		v.Set("price_max_usd", strconv.FormatFloat(float64(q.PriceMaxUSDMicros)/1e6, 'f', -1, 64))
	}
	set("cursor", q.Cursor)
	return v
}

// PageLimit returns Limit with the default applied.
func (q CloudCatalogQuery) PageLimit() int {
	if q.Limit <= 0 {
		return DefaultCatalogLimit
	}
	return q.Limit
}

// filterHash binds a cursor to the filters it was issued for.
func (q CloudCatalogQuery) filterHash() uint32 {
	h := fnv.New32a()
	c := q
	c.Cursor, c.Limit = "", 0
	fmt.Fprintf(h, "%s", c.Values().Encode())
	return h.Sum32()
}

// Cursor returns the cursor for the page starting at offset.
func (q CloudCatalogQuery) CursorAt(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d.%x", offset, q.filterHash())))
}

// Offset decodes Cursor (0 when empty). A cursor issued for other filters
// is refused.
func (q CloudCatalogQuery) Offset() (int, error) {
	if q.Cursor == "" {
		return 0, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(q.Cursor)
	var off int
	var h uint32
	if err == nil {
		_, err = fmt.Sscanf(string(b), "%d.%x", &off, &h)
	}
	if err != nil || off < 0 {
		return 0, badQuery("cursor", "cursor is not valid")
	}
	if h != q.filterHash() {
		return 0, badQuery("cursor", "cursor belongs to other filters; start again without it")
	}
	return off, nil
}

// MatchSize reports whether s passes the filters.
func (q CloudCatalogQuery) MatchSize(s CloudSize) bool {
	if q.Q != "" && !containsFold(q.Q, s.ID, s.Name, s.Type, s.Family, s.GPUModel) {
		return false
	}
	switch {
	case q.Arch != "" && s.Arch != q.Arch,
		q.OS != "" && s.OS != "" && s.OS != q.OS,
		q.Family != "" && !strings.EqualFold(s.Family, q.Family),
		q.GPU != nil && (s.GPUs > 0 || s.Accelerated) != *q.GPU,
		q.VCPUMin > 0 && s.VCPU < q.VCPUMin,
		q.VCPUMax > 0 && s.VCPU > q.VCPUMax,
		q.MemoryMinMiB > 0 && s.MemoryMiB < q.MemoryMinMiB,
		q.MemoryMaxMiB > 0 && s.MemoryMiB > q.MemoryMaxMiB:
		return false
	}
	if q.PriceMaxUSDMicros > 0 && (s.PriceState == PriceKnown || s.PriceState == "") && s.MonthlyUSDMicros > q.PriceMaxUSDMicros {
		return false
	}
	return true
}

// MatchImage reports whether an image passes the filters.
func (q CloudCatalogQuery) MatchImage(o CloudOption) bool {
	if q.Q != "" && !containsFold(q.Q, o.ID, o.Name, o.Family, o.Publisher, o.Version) {
		return false
	}
	return (q.Arch == "" || o.Arch == "" || o.Arch == q.Arch) &&
		(q.OS == "" || o.OS == q.OS) &&
		(q.Family == "" || o.Family == q.Family) &&
		(q.Source == "" || o.Source == q.Source)
}

// MatchNetwork reports whether a network passes the q filter.
func (q CloudCatalogQuery) MatchNetwork(o CloudOption) bool {
	return q.Q == "" || containsFold(q.Q, o.ID, o.Name)
}

// containsFold reports whether every whitespace-separated word of q occurs
// in one of fields (case-insensitive).
func containsFold(q string, fields ...string) bool {
	hay := strings.ToLower(strings.Join(fields, " "))
	for _, w := range strings.Fields(strings.ToLower(q)) {
		if !strings.Contains(hay, w) {
			return false
		}
	}
	return true
}

// ---- settings ----

// Cloud settings defaults and bounds.
const (
	DefaultHighCostThresholdUSDMicros = 1_000_000_000 // $1,000 per month
	DefaultCatalogTTLSeconds          = 600
	DefaultPriceTTLSeconds            = 86400
	MinCatalogTTLSeconds              = 60
	MaxCatalogTTLSeconds              = 86400
	MinPriceTTLSeconds                = 600
	MaxPriceTTLSeconds                = 7 * 86400
	MaxHighCostThresholdUSDMicros     = 1_000_000_000_000_000 // $1 billion
	MaxCloudAllowList                 = 256
)

// CloudSettings are the controller-wide cloud settings
// (eridian.cloud_settings/v1, GET/PUT /api/v1/cloud-settings, If-Match).
// Revision 0 means never saved: the defaults apply.
type CloudSettings struct {
	Schema   string `json:"schema"`
	Revision uint64 `json:"revision"`
	// HighCostThresholdUSDMicros: a provision whose monthly estimate is
	// above it needs confirm_high_cost=true in the create request (0: every
	// provision does).
	HighCostThresholdUSDMicros int64 `json:"high_cost_threshold_usd_micros"`
	// CatalogTTLSeconds is how long a region's catalog (sizes, images,
	// networks) and the region list are cached.
	CatalogTTLSeconds int `json:"catalog_ttl_seconds"`
	// PriceTTLSeconds is how long a region's prices are cached.
	PriceTTLSeconds int `json:"price_ttl_seconds"`
	// CurrencyRates (v49) are the USD value of one unit of each currency a
	// provider bills in other than USD ("EUR": "1.08"; decimal, at most
	// 6 fractional digits). Estimates and limits use USD; a provider whose
	// currency has no rate shows its own prices and cannot provision until
	// one is set. No outside rate service is used. On PUT an absent
	// currency_rates keeps the stored rates (older clients); {} clears them.
	CurrencyRates map[string]string `json:"currency_rates,omitempty"`
	UpdatedAt     *time.Time        `json:"updated_at,omitempty"`
	UpdatedBy     string            `json:"updated_by,omitempty"`
}

// DefaultCloudSettings returns the built-in settings (revision 0).
func DefaultCloudSettings() CloudSettings {
	return CloudSettings{Schema: SchemaCloudSettings, HighCostThresholdUSDMicros: DefaultHighCostThresholdUSDMicros,
		CatalogTTLSeconds: DefaultCatalogTTLSeconds, PriceTTLSeconds: DefaultPriceTTLSeconds}
}

// Validate checks CloudSettings bounds.
func (s *CloudSettings) Validate() error {
	if err := CheckSchema(s.Schema, SchemaCloudSettings); err != nil {
		return err
	}
	switch {
	case s.HighCostThresholdUSDMicros < 0 || s.HighCostThresholdUSDMicros > MaxHighCostThresholdUSDMicros:
		return NewError(CodeInvalidArgument, "high_cost_threshold_usd_micros must be 0 to 1e15 (USD 1 billion)").WithField("high_cost_threshold_usd_micros")
	case s.CatalogTTLSeconds < MinCatalogTTLSeconds || s.CatalogTTLSeconds > MaxCatalogTTLSeconds:
		return Errorf(CodeInvalidArgument, "catalog_ttl_seconds must be %d-%d", MinCatalogTTLSeconds, MaxCatalogTTLSeconds).WithField("catalog_ttl_seconds")
	case s.PriceTTLSeconds < MinPriceTTLSeconds || s.PriceTTLSeconds > MaxPriceTTLSeconds:
		return Errorf(CodeInvalidArgument, "price_ttl_seconds must be %d-%d", MinPriceTTLSeconds, MaxPriceTTLSeconds).WithField("price_ttl_seconds")
	}
	if len(s.CurrencyRates) > MaxCurrencyRates {
		return Errorf(CodeInvalidArgument, "currency_rates: at most %d currencies", MaxCurrencyRates).WithField("currency_rates")
	}
	for cur, v := range s.CurrencyRates {
		if !currencyRe.MatchString(cur) || cur == "USD" {
			return Errorf(CodeInvalidArgument, "currency_rates: %q is not a three-letter currency code other than USD", cur).WithField("currency_rates")
		}
		if _, err := ParseCurrencyRate(v); err != nil {
			return Errorf(CodeInvalidArgument, "currency_rates.%s: %s", cur, err.Error()).WithField("currency_rates." + cur)
		}
	}
	return nil
}

// CurrencyRateSetting names the setting operators edit (console Settings >
// Cloud provisioning > Currency rates; MCP eridian_cloud_settings).
const CurrencyRateSetting = "cloud settings currency_rates"

// MaxCurrencyRates bounds CloudSettings.CurrencyRates.
const MaxCurrencyRates = 32

var (
	currencyRe     = regexp.MustCompile(`^[A-Z]{3}$`)
	currencyRateRe = regexp.MustCompile(`^[0-9]{1,7}(\.[0-9]{1,6})?$`)
)

// ValidCurrency reports whether c is an ISO 4217-shaped code.
func ValidCurrency(c string) bool { return currencyRe.MatchString(c) }

// ParseCurrencyRate parses a rate (USD per unit) into millionths: "1.08"
// is 1_080_000. It must be above 0 and at most 1,000,000.
func ParseCurrencyRate(s string) (int64, error) {
	if !currencyRateRe.MatchString(s) {
		return 0, fmt.Errorf("must be a decimal number such as 1.08 (at most 6 digits after the point)")
	}
	whole, frac, _ := strings.Cut(s, ".")
	w, _ := strconv.ParseInt(whole, 10, 64)
	frac += strings.Repeat("0", 6-len(frac))
	f, _ := strconv.ParseInt(frac, 10, 64)
	ppm := w*1_000_000 + f
	if ppm <= 0 || ppm > 1_000_000*1_000_000 {
		return 0, fmt.Errorf("must be above 0 and at most 1000000")
	}
	return ppm, nil
}

// ConvertToUSDMicros converts native micro-units at ppm (ParseCurrencyRate),
// rounding half away from zero; ok is false on overflow.
func ConvertToUSDMicros(native, ppm int64) (int64, bool) {
	p := new(big.Int).Mul(big.NewInt(native), big.NewInt(ppm))
	half := big.NewInt(500_000)
	if p.Sign() < 0 {
		half.Neg(half)
	}
	p.Add(p, half).Quo(p, big.NewInt(1_000_000))
	if !p.IsInt64() {
		return 0, false
	}
	return p.Int64(), true
}

// RateFor returns the rate of currency ("" for USD, which needs none)
// and whether it is set.
func (s *CloudSettings) RateFor(currency string) (string, int64, bool) {
	v, ok := s.CurrencyRates[currency]
	if !ok {
		return "", 0, false
	}
	ppm, err := ParseCurrencyRate(v)
	return v, ppm, err == nil
}

// CloudAccountSettings limit what one account offers
// (eridian.cloud_account_settings/v1, PUT /api/v1/cloud-accounts/{id}/settings
// with the account's If-Match). Empty lists allow everything. Entries are
// exact names or patterns with '*' (for example "t3.*", "Standard_D*_v5",
// "eu-*"); sizes match the provider instance type (CloudSize.Type, else
// its ID).
type CloudAccountSettings struct {
	Schema         string   `json:"schema,omitempty"`
	AllowedRegions []string `json:"allowed_regions,omitempty"`
	AllowedSizes   []string `json:"allowed_sizes,omitempty"`
}

var allowEntryRe = regexp.MustCompile(`^[A-Za-z0-9._*:-]{1,64}$`)

// Validate checks the allow-lists.
func (s *CloudAccountSettings) Validate() error {
	if s.Schema != "" {
		if err := CheckSchema(s.Schema, SchemaCloudAccountSettings); err != nil {
			return err
		}
	}
	for _, l := range []struct {
		field string
		list  []string
	}{{"allowed_regions", s.AllowedRegions}, {"allowed_sizes", s.AllowedSizes}} {
		if len(l.list) > MaxCloudAllowList {
			return Errorf(CodeInvalidArgument, "%s: at most %d entries", l.field, MaxCloudAllowList).WithField(l.field)
		}
		for i, e := range l.list {
			if !allowEntryRe.MatchString(e) {
				return Errorf(CodeInvalidArgument, "%s[%d]: 1-64 letters, digits, '.', '_', ':', '-' or '*'", l.field, i).WithField(l.field)
			}
		}
	}
	return nil
}

// Empty reports whether nothing is limited.
func (s *CloudAccountSettings) Empty() bool {
	return s == nil || (len(s.AllowedRegions) == 0 && len(s.AllowedSizes) == 0)
}

// AllowsRegion reports whether region passes allowed_regions.
func (s *CloudAccountSettings) AllowsRegion(region string) bool {
	return s == nil || matchAny(s.AllowedRegions, region)
}

// AllowsSize reports whether size passes allowed_sizes.
func (s *CloudAccountSettings) AllowsSize(z CloudSize) bool {
	if s == nil || len(s.AllowedSizes) == 0 {
		return true
	}
	name := z.Type
	if name == "" {
		name = z.ID
	}
	return matchAny(s.AllowedSizes, name)
}

func matchAny(patterns []string, s string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		// path.Match treats only '*', '?', '[' specially; entries cannot
		// contain '?', '[' or '/' (allowEntryRe).
		if ok, _ := path.Match(strings.ToLower(p), strings.ToLower(s)); ok {
			return true
		}
	}
	return false
}

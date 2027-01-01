package v1

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Edge features (contract v47, docs/edge-features-contract.md): optional
// settings of a service that edges apply to its requests. Absent means the
// behaviour of contract v46. EdgeFeatures is embedded in ServiceRequest,
// Service and NodeService, so its fields are top-level JSON fields there and
// every copy between the three carries all of them.

// EdgeFeature names one edge feature, as edges report the ones they have
// (EdgeReport) and services name the ones they need (NodeService.Requires).
type EdgeFeature string

const (
	FeatureCompression   EdgeFeature = "compression"
	FeatureHeaders       EdgeFeature = "headers"
	FeatureCORS          EdgeFeature = "cors"
	FeatureNegativeCache EdgeFeature = "negative_cache"
	FeaturePathRules     EdgeFeature = "path_rules"
	FeatureRateLimit     EdgeFeature = "rate_limit"
	FeatureAccessLog     EdgeFeature = "access_log"
	// The protecting features: an edge without one of them must not serve a
	// service that needs it.
	FeatureSignedURLs      EdgeFeature = "signed_urls"
	FeatureAccessRules     EdgeFeature = "access_rules"
	FeatureCountryRules    EdgeFeature = "country_rules"
	FeatureGuardedPrefixes EdgeFeature = "guarded_prefixes"
)

// EdgeFeatureList is every edge feature of this contract, protecting ones
// first, site delivery (contract v51) last.
var EdgeFeatureList = []EdgeFeature{FeatureSignedURLs, FeatureAccessRules, FeatureCountryRules, FeatureGuardedPrefixes,
	FeatureCompression, FeatureHeaders, FeatureCORS, FeatureNegativeCache, FeaturePathRules, FeatureRateLimit, FeatureAccessLog,
	FeatureSite}

// Protecting reports whether an edge without f must not serve a service
// that uses it.
func (f EdgeFeature) Protecting() bool {
	switch f {
	case FeatureSignedURLs, FeatureAccessRules, FeatureCountryRules, FeatureGuardedPrefixes:
		return true
	}
	return false
}

// Text is f in words, for messages.
func (f EdgeFeature) Text() string {
	switch f {
	case FeatureSignedURLs:
		return "signed URLs"
	case FeatureAccessRules:
		return "IP rules"
	case FeatureCountryRules:
		return "country rules"
	case FeatureGuardedPrefixes:
		return "protected paths of other services"
	case FeatureCompression:
		return "compression"
	case FeatureHeaders:
		return "response header settings"
	case FeatureCORS:
		return "CORS settings"
	case FeatureNegativeCache:
		return "keeping \"not found\" answers"
	case FeaturePathRules:
		return "path rules"
	case FeatureRateLimit:
		return "rate limits"
	case FeatureAccessLog:
		return "access logs"
	case FeatureSite:
		return "site delivery"
	}
	return string(f)
}

// Edge feature limits.
const (
	// MaxEdgeFeaturesBytes bounds the edge features of one service as JSON.
	MaxEdgeFeaturesBytes = 64 << 10
	MaxHeaderEdits       = 32 // set and remove, each
	MaxHeaderValueLen    = 2048
	MaxHSTSMaxAge        = 63072000 // two years
	MaxCORSOrigins       = 32
	MaxCORSHeaders       = 32
	DefaultCORSMaxAge    = 600
	MaxCORSMaxAge        = 86400
	MaxURLKeys           = 2
	MinSignedLifetime    = 60
	MaxSignedLifetime    = 31536000
	// DefaultSignedLifetime is a week.
	DefaultSignedLifetime = 604800
	MaxAccessEntries      = 256 // IPs and countries, each list
	MaxRateLimitRequests  = 1000000
	MaxPathRules          = 50
	MaxPathRuleNameLen    = 64
	MaxPathRulePathLen    = 1024
	maxRedirectToLen      = 2048
	DefaultRedirectStatus = http.StatusPermanentRedirect
	MaxLogRetentionDays   = 90
	// DefaultLogRetentionDays and DefaultLogTotalBytes apply when access_log
	// is given without them.
	DefaultLogRetentionDays = 7
	DefaultLogTotalBytes    = 256 << 20
	MinLogTotalBytes        = 16 << 20
	MaxLogTotalBytes        = 4 << 30
	MaxNegativeTTL          = 3600
	MaxNegativeRedirectTTL  = 86400
)

// EdgeFeatures are the edge feature settings of a service (section 5.1);
// CachePolicy.Negative is the one setting that lives elsewhere.
type EdgeFeatures struct {
	Compression *Compression `json:"compression,omitempty"`
	Headers     *HeaderRules `json:"headers,omitempty"`
	CORS        *CORS        `json:"cors,omitempty"`
	SignedURLs  *SignedURLs  `json:"signed_urls,omitempty"`
	Access      *AccessRules `json:"access,omitempty"`
	RateLimit   *RateLimit   `json:"rate_limit,omitempty"`
	// Rules are tried in order; the first match wins.
	Rules     []PathRule `json:"rules,omitempty"`
	AccessLog *AccessLog `json:"access_log,omitempty"`
}

// CompressionMode selects the encodings an edge offers.
type CompressionMode string

const (
	CompressionOff    CompressionMode = "off"
	CompressionGzip   CompressionMode = "gzip"
	CompressionGzipBr CompressionMode = "gzip_br"
)

// Compression sends compressed variants of text-like objects.
type Compression struct {
	Mode CompressionMode `json:"mode"` // empty on requests means off
}

// OriginSecurityMode says what happens to an origin's security headers.
type OriginSecurityMode string

const (
	OriginSecurityDrop OriginSecurityMode = "drop"
	OriginSecurityPass OriginSecurityMode = "pass"
)

// HeaderRules change response headers.
type HeaderRules struct {
	// OriginSecurity relays the origin's security headers (pass, proxy
	// origins only) or not (drop, the default).
	OriginSecurity OriginSecurityMode `json:"origin_security,omitempty"`
	HSTS           *HSTS              `json:"hsts,omitempty"`
	HeaderEdits
}

// HeaderEdits set and remove response headers; Set replaces.
type HeaderEdits struct {
	Set    []HeaderValue `json:"set,omitempty"`
	Remove []string      `json:"remove,omitempty"`
}

// HeaderValue is one header to set.
type HeaderValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// HSTS is the Strict-Transport-Security header of HTTPS answers.
type HSTS struct {
	// MaxAgeSeconds is required; 0 tells browsers to forget the policy.
	MaxAgeSeconds     *int `json:"max_age_seconds"`
	IncludeSubdomains bool `json:"include_subdomains,omitempty"`
}

// CORS lets scripts of other sites read the service's answers.
type CORS struct {
	// Origins is "*" alone, or origins as browsers send them.
	Origins       []string `json:"origins"`
	AllowHeaders  []string `json:"allow_headers,omitempty"`
	ExposeHeaders []string `json:"expose_headers,omitempty"`
	// MaxAgeSeconds: how long browsers keep a preflight answer (absent on
	// requests means DefaultCORSMaxAge).
	MaxAgeSeconds *int `json:"max_age_seconds,omitempty"`
}

// SignedURLs serve only requests with a valid signature.
type SignedURLs struct {
	// KeyIDs are stored credentials of kind CredentialKindURLSigning; the
	// first signs, every one verifies.
	KeyIDs             []string `json:"key_ids"`
	MaxLifetimeSeconds int      `json:"max_lifetime_seconds,omitempty"` // 0 on requests means DefaultSignedLifetime
}

// CredentialKindURLSigning is the stored credential kind of signing keys.
const CredentialKindURLSigning = "edge.url_signing"

// UnknownCountryMode says what happens to addresses without a country.
type UnknownCountryMode string

const (
	UnknownCountryDeny  UnknownCountryMode = "deny"
	UnknownCountryAllow UnknownCountryMode = "allow"
)

// AccessRules allow and refuse client addresses and countries.
type AccessRules struct {
	DenyIPs        []string `json:"deny_ips,omitempty"`
	AllowIPs       []string `json:"allow_ips,omitempty"`
	AllowCountries []string `json:"allow_countries,omitempty"`
	DenyCountries  []string `json:"deny_countries,omitempty"`
	// UnknownCountry applies with a country list; empty on requests means
	// deny with an allow list and allow with a deny list.
	UnknownCountry UnknownCountryMode `json:"unknown_country,omitempty"`
}

// Countries reports whether a needs the country database.
func (a *AccessRules) Countries() bool {
	return a != nil && len(a.AllowCountries)+len(a.DenyCountries) > 0
}

// IPs reports whether a has address lists.
func (a *AccessRules) IPs() bool { return a != nil && len(a.AllowIPs)+len(a.DenyIPs) > 0 }

// RateLimit limits requests per client address, on each edge separately.
type RateLimit struct {
	Requests      int `json:"requests"`
	WindowSeconds int `json:"window_seconds"` // 1, 10 or 60
}

// PathMatchKind says how a path rule compares paths.
type PathMatchKind string

const (
	PathMatchPrefix PathMatchKind = "prefix"
	PathMatchSuffix PathMatchKind = "suffix"
	PathMatchExact  PathMatchKind = "exact"
)

// PathRule changes how matching requests are answered.
type PathRule struct {
	Name     string        `json:"name"`
	Match    PathMatch     `json:"match"`
	Redirect *PathRedirect `json:"redirect,omitempty"`
	Cache    *PathCache    `json:"cache,omitempty"`
	Headers  *HeaderEdits  `json:"headers,omitempty"`
}

// PathMatch compares the decoded request path, with letter case. An
// encoded slash counts as a slash, so it does not avoid a rule.
type PathMatch struct {
	Kind PathMatchKind `json:"kind"`
	Path string        `json:"path"`
}

// PathRedirect answers with a redirect.
type PathRedirect struct {
	// To is an absolute path or an http(s) URL, percent-encoded.
	To     string `json:"to"`
	Status int    `json:"status,omitempty"` // 0 on requests means DefaultRedirectStatus
	// KeepRest appends the path after the matched prefix; KeepQuery the
	// query.
	KeepRest  bool `json:"keep_rest,omitempty"`
	KeepQuery bool `json:"keep_query,omitempty"`
}

// PathCacheMode says how a rule changes caching.
type PathCacheMode string

const (
	PathCacheBypass PathCacheMode = "bypass"
	PathCacheTTL    PathCacheMode = "ttl"
)

// PathCache bypasses the edge cache or sets the freshness.
type PathCache struct {
	Mode       PathCacheMode `json:"mode"`
	TTLSeconds int           `json:"ttl_seconds,omitempty"`
}

// LogClientIP says how access logs hold client addresses.
type LogClientIP string

const (
	LogClientIPFull      LogClientIP = "full"
	LogClientIPTruncated LogClientIP = "truncated"
	LogClientIPNone      LogClientIP = "none"
)

// AccessLog writes one line per request on the edge.
type AccessLog struct {
	Enabled       bool        `json:"enabled"`
	ClientIP      LogClientIP `json:"client_ip,omitempty"`       // empty on requests means truncated
	RetentionDays int         `json:"retention_days,omitempty"`  // 0 on requests means DefaultLogRetentionDays
	MaxTotalBytes int64       `json:"max_total_bytes,omitempty"` // 0 on requests means DefaultLogTotalBytes
}

// NegativeCache keeps "not found" answers and redirects of the origin for a
// short time, in memory.
type NegativeCache struct {
	NotFoundTTLSeconds int `json:"not_found_ttl_seconds,omitempty"`
	RedirectTTLSeconds int `json:"redirect_ttl_seconds,omitempty"`
}

// ---- use ----

// UsedEdgeFeatures lists the features the settings f and cache policy c use,
// in EdgeFeatureList order. FeatureGuardedPrefixes is not among them: it
// comes from other services, not from settings.
func UsedEdgeFeatures(f *EdgeFeatures, c *CachePolicy) []EdgeFeature {
	var out []EdgeFeature
	add := func(on bool, x EdgeFeature) {
		if on {
			out = append(out, x)
		}
	}
	add(f.SignedURLs != nil, FeatureSignedURLs)
	add(f.Access.IPs(), FeatureAccessRules)
	add(f.Access.Countries(), FeatureCountryRules)
	add(f.Compression != nil && f.Compression.Mode != CompressionOff, FeatureCompression)
	add(f.Headers != nil, FeatureHeaders)
	add(f.CORS != nil, FeatureCORS)
	add(c != nil && c.Negative != nil, FeatureNegativeCache)
	add(len(f.Rules) > 0, FeaturePathRules)
	add(f.RateLimit != nil, FeatureRateLimit)
	add(f.AccessLog != nil && f.AccessLog.Enabled, FeatureAccessLog)
	return out
}

// Protections lists the protecting features among f's settings.
func (f *EdgeFeatures) Protections() []EdgeFeature {
	if f.SignedURLs == nil && f.Access == nil {
		return nil
	}
	return slices.DeleteFunc(UsedEdgeFeatures(f, nil), func(x EdgeFeature) bool { return !x.Protecting() })
}

// EdgeFeatureField is the JSON path of the setting that uses x in f, for
// error fields.
func (f *EdgeFeatures) EdgeFeatureField(x EdgeFeature) string {
	switch x {
	case FeatureNegativeCache:
		return "cache.negative"
	case FeaturePathRules:
		return "rules"
	case FeatureGuardedPrefixes:
		return "path_prefix"
	case FeatureSite:
		return "delivery.mode"
	case FeatureAccessRules:
		if f.Access != nil && len(f.Access.DenyIPs) == 0 {
			return "access.allow_ips"
		}
		return "access.deny_ips"
	case FeatureCountryRules:
		if f.Access != nil && len(f.Access.AllowCountries) == 0 {
			return "access.deny_countries"
		}
		return "access.allow_countries"
	}
	return string(x)
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (h HeaderEdits) clone() HeaderEdits {
	return HeaderEdits{Set: slices.Clone(h.Set), Remove: slices.Clone(h.Remove)}
}

// CloneFeatures returns a copy of f that shares no memory with it.
func (f EdgeFeatures) CloneFeatures() EdgeFeatures {
	out := EdgeFeatures{Compression: clonePtr(f.Compression), Headers: clonePtr(f.Headers), CORS: f.CORS.Clone(),
		SignedURLs: clonePtr(f.SignedURLs), Access: clonePtr(f.Access), RateLimit: clonePtr(f.RateLimit),
		Rules: slices.Clone(f.Rules), AccessLog: clonePtr(f.AccessLog)}
	if h := out.Headers; h != nil {
		h.HeaderEdits = h.HeaderEdits.clone()
		if h.HSTS = clonePtr(h.HSTS); h.HSTS != nil {
			h.HSTS.MaxAgeSeconds = clonePtr(h.HSTS.MaxAgeSeconds)
		}
	}
	if s := out.SignedURLs; s != nil {
		s.KeyIDs = slices.Clone(s.KeyIDs)
	}
	if a := out.Access; a != nil {
		a.DenyIPs, a.AllowIPs = slices.Clone(a.DenyIPs), slices.Clone(a.AllowIPs)
		a.AllowCountries, a.DenyCountries = slices.Clone(a.AllowCountries), slices.Clone(a.DenyCountries)
	}
	for i := range out.Rules {
		r := &out.Rules[i]
		r.Redirect, r.Cache = clonePtr(r.Redirect), clonePtr(r.Cache)
		if r.Headers != nil {
			h := r.Headers.clone()
			r.Headers = &h
		}
	}
	return out
}

// Clone returns a copy of c that shares no memory with it (nil: nil).
func (c *CORS) Clone() *CORS {
	out := clonePtr(c)
	if out != nil {
		out.Origins, out.AllowHeaders, out.ExposeHeaders = slices.Clone(c.Origins), slices.Clone(c.AllowHeaders), slices.Clone(c.ExposeHeaders)
		out.MaxAgeSeconds = clonePtr(c.MaxAgeSeconds)
	}
	return out
}

// ---- normalization ----

// emptyToNil drops an empty list, which is stored as absent.
func emptyToNil[T any](l []T) []T {
	if len(l) == 0 {
		return nil
	}
	return l
}

func (h HeaderEdits) empty() bool { return len(h.Set)+len(h.Remove) == 0 }

func (h *HeaderEdits) normalize() {
	h.Set, h.Remove = emptyToNil(h.Set), emptyToNil(h.Remove)
	for i := range h.Set {
		h.Set[i].Name = http.CanonicalHeaderKey(strings.TrimSpace(h.Set[i].Name))
	}
	canonicalHeaders(h.Remove)
}

func canonicalHeaders(l []string) {
	for i := range l {
		l[i] = http.CanonicalHeaderKey(strings.TrimSpace(l[i]))
	}
}

// normalized is a copy of f with defaults filled and values in their one
// spelling. An object without any setting is dropped, unless it has a
// required field: then it stays and Validate reports the field, so that
// "signed_urls": {} is an error and not an unprotected service.
func (f EdgeFeatures) normalized() EdgeFeatures {
	n := f.CloneFeatures()
	if c := n.Compression; c != nil && c.Mode == "" {
		n.Compression = nil
	}
	if h := n.Headers; h != nil {
		h.normalize()
		if h.OriginSecurity == "" && h.HSTS == nil && h.empty() {
			n.Headers = nil
		} else if h.OriginSecurity == "" {
			h.OriginSecurity = OriginSecurityDrop
		}
	}
	if c := n.CORS; c != nil {
		c.AllowHeaders, c.ExposeHeaders = emptyToNil(c.AllowHeaders), emptyToNil(c.ExposeHeaders)
		canonicalHeaders(c.AllowHeaders)
		canonicalHeaders(c.ExposeHeaders)
		if c.MaxAgeSeconds == nil {
			d := DefaultCORSMaxAge
			c.MaxAgeSeconds = &d
		}
	}
	if s := n.SignedURLs; s != nil && s.MaxLifetimeSeconds == 0 {
		s.MaxLifetimeSeconds = DefaultSignedLifetime
	}
	if a := n.Access; a != nil {
		// An empty allow list stays, for Validate to refuse it.
		a.DenyIPs, a.DenyCountries = emptyToNil(a.DenyIPs), emptyToNil(a.DenyCountries)
		for _, l := range [][]string{a.DenyIPs, a.AllowIPs} {
			for i := range l {
				if p, err := ParseAccessIP(l[i]); err == nil {
					l[i] = accessIPText(p)
				}
			}
		}
		for _, l := range [][]string{a.AllowCountries, a.DenyCountries} {
			for i := range l {
				l[i] = strings.ToUpper(strings.TrimSpace(l[i]))
			}
		}
		switch {
		case !a.IPs() && !a.Countries() && a.UnknownCountry == "" && a.emptyAllow() == nil:
			n.Access = nil
		case a.UnknownCountry == "" && len(a.AllowCountries) > 0:
			a.UnknownCountry = UnknownCountryDeny
		case a.UnknownCountry == "" && len(a.DenyCountries) > 0:
			a.UnknownCountry = UnknownCountryAllow
		}
	}
	n.Rules = emptyToNil(n.Rules)
	for i := range n.Rules {
		r := &n.Rules[i]
		if r.Redirect != nil && r.Redirect.Status == 0 {
			r.Redirect.Status = DefaultRedirectStatus
		}
		if r.Headers != nil {
			if r.Headers.normalize(); r.Headers.empty() {
				r.Headers = nil
			}
		}
	}
	if l := n.AccessLog; l != nil {
		if *l == (AccessLog{}) {
			n.AccessLog = nil
		} else {
			if l.ClientIP == "" {
				l.ClientIP = LogClientIPTruncated
			}
			if l.RetentionDays == 0 {
				l.RetentionDays = DefaultLogRetentionDays
			}
			if l.MaxTotalBytes == 0 {
				l.MaxTotalBytes = DefaultLogTotalBytes
			}
		}
	}
	return n
}

func normalizeNegative(n *NegativeCache) *NegativeCache {
	if n == nil || *n == (NegativeCache{}) {
		return nil
	}
	return clonePtr(n)
}

// ParseAccessIP reads an entry of access.allow_ips or deny_ips: an address
// or CIDR block, masked, IPv4 also when written as IPv4-in-IPv6.
func ParseAccessIP(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	bad := func() (netip.Prefix, error) {
		return netip.Prefix{}, Errorf(CodeInvalidArgument, "%q is not an IP address or CIDR block such as 203.0.113.0/24", s)
	}
	if !strings.Contains(s, "/") {
		a, err := netip.ParseAddr(s)
		if err != nil || a.Zone() != "" {
			return bad()
		}
		a = a.Unmap()
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return bad()
	}
	if p.Addr().Is4In6() {
		if p.Bits() < 96 {
			return bad()
		}
		p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
	}
	if p.Bits() == 0 {
		return netip.Prefix{}, Errorf(CodeInvalidArgument, "%q covers every address", s)
	}
	return p.Masked(), nil
}

func accessIPText(p netip.Prefix) string {
	if p.IsSingleIP() {
		return p.Addr().String()
	}
	return p.String()
}

// ---- validation ----

func featureErr(field, format string, a ...any) error {
	return Errorf(CodeInvalidArgument, format, a...).WithField(field)
}

// ValidateFeatures checks the normalized settings of a service with these
// other fields.
func (f *EdgeFeatures) ValidateFeatures(prefix string, listeners []ListenerKind, proxy bool, cache *CachePolicy) error {
	if f.empty() {
		return nil
	}
	if b, err := json.Marshal(f); err != nil || len(b) > MaxEdgeFeaturesBytes {
		return featureErr("rules", "the edge settings of one service may have at most %d bytes as JSON", MaxEdgeFeaturesBytes)
	}
	for _, check := range []func() error{
		f.Compression.Validate,
		func() error { return f.Headers.Validate(listeners, proxy) },
		f.CORS.Validate, f.SignedURLs.Validate, f.Access.Validate, f.RateLimit.Validate,
		func() error { return ValidatePathRules(f.Rules, prefix, cache) },
		f.AccessLog.Validate,
	} {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

func (f *EdgeFeatures) empty() bool {
	return f.Compression == nil && f.Headers == nil && f.CORS == nil && f.SignedURLs == nil && f.Access == nil &&
		f.RateLimit == nil && len(f.Rules) == 0 && f.AccessLog == nil
}

// Validate checks Compression (nil: valid).
func (c *Compression) Validate() error {
	if c == nil || c.Mode == CompressionOff || c.Mode == CompressionGzip || c.Mode == CompressionGzipBr {
		return nil
	}
	return featureErr("compression.mode", "mode must be off, gzip or gzip_br, got %q", c.Mode)
}

// forbiddenHeaders may be neither set nor removed: the edge computes them,
// or another setting owns them.
var forbiddenHeaders = map[string]string{
	"Connection": "", "Keep-Alive": "", "Proxy-Authenticate": "", "Proxy-Authorization": "", "Proxy-Connection": "", "Te": "",
	"Trailer": "", "Transfer-Encoding": "", "Upgrade": "",
	"Content-Length": "", "Content-Type": "", "Content-Encoding": "", "Content-Range": "", "Accept-Ranges": "", "Etag": "",
	"Last-Modified": "", "Vary": "", "Date": "", "Age": "", "Location": "", "Set-Cookie": "", "Alt-Svc": "", "Www-Authenticate": "",
	"Retry-After": "", "Strict-Transport-Security": "; use headers.hsts",
}

func validateEditName(name, field string) error {
	if !headerTokenRe.MatchString(name) || name != http.CanonicalHeaderKey(name) {
		return featureErr(field, "invalid header name %q", name)
	}
	hint, bad := forbiddenHeaders[name]
	switch {
	case strings.HasPrefix(name, "Access-Control-"):
		hint, bad = "; use cors", true
	case strings.HasPrefix(name, "X-Cache"), strings.HasPrefix(name, "X-Eridian-"):
		bad = true
	}
	if bad {
		return featureErr(field, "header %q cannot be changed here%s", name, hint)
	}
	return nil
}

func (h *HeaderEdits) validate(field string) error {
	if len(h.Set) > MaxHeaderEdits {
		return featureErr(field+".set", "at most %d headers", MaxHeaderEdits)
	}
	if len(h.Remove) > MaxHeaderEdits {
		return featureErr(field+".remove", "at most %d headers", MaxHeaderEdits)
	}
	seen := map[string]bool{}
	for i, x := range h.Set {
		f := indexed(field+".set", i)
		if err := validateEditName(x.Name, f+".name"); err != nil {
			return err
		}
		if seen[x.Name] {
			return featureErr(f+".name", "duplicate header %q", x.Name)
		}
		seen[x.Name] = true
		if x.Value == "" || len(x.Value) > MaxHeaderValueLen || !printableASCII(x.Value) || strings.TrimSpace(x.Value) != x.Value {
			return featureErr(f+".value", "the value must be 1-%d printable ASCII characters without spaces around it", MaxHeaderValueLen)
		}
	}
	clear(seen)
	for i, name := range h.Remove {
		f := indexed(field+".remove", i)
		if err := validateEditName(name, f); err != nil {
			return err
		}
		if name == "X-Content-Type-Options" {
			return featureErr(f, "header %q cannot be removed", name)
		}
		if seen[name] {
			return featureErr(f, "duplicate header %q", name)
		}
		seen[name] = true
	}
	return nil
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// Validate checks HeaderRules (nil: valid) for a service with listeners and
// origin kind.
func (h *HeaderRules) Validate(listeners []ListenerKind, proxy bool) error {
	if h == nil {
		return nil
	}
	switch h.OriginSecurity {
	case "", OriginSecurityDrop:
	case OriginSecurityPass:
		if !proxy {
			return featureErr("headers.origin_security", "origin_security pass needs a proxy origin")
		}
	default:
		return featureErr("headers.origin_security", "origin_security must be drop or pass, got %q", h.OriginSecurity)
	}
	if s := h.HSTS; s != nil {
		switch {
		case s.MaxAgeSeconds == nil:
			return featureErr("headers.hsts.max_age_seconds", "max_age_seconds is required")
		case *s.MaxAgeSeconds < 0 || *s.MaxAgeSeconds > MaxHSTSMaxAge:
			return featureErr("headers.hsts.max_age_seconds", "max_age_seconds must be 0-%d", MaxHSTSMaxAge)
		case !slices.Contains(listeners, ListenerHTTPS):
			return featureErr("headers.hsts", "hsts needs the https listener")
		}
	}
	return h.HeaderEdits.validate("headers")
}

var originSchemeRe = regexp.MustCompile(`^[a-z][a-z0-9+.-]*$`)

func validateCORSOrigin(o string) error {
	if o == "null" {
		return Errorf(CodeInvalidArgument, "origin null cannot be listed: any page can send it")
	}
	bad := Errorf(CodeInvalidArgument, "origin %q must look like https://app.example.com, in lowercase and without a path", o)
	scheme, host, ok := strings.Cut(o, "://")
	if !ok || !originSchemeRe.MatchString(scheme) || host == "" || len(o) > 512 || !printableASCII(o) || o != strings.ToLower(o) ||
		strings.ContainsAny(host, "/?#@*\\ ") {
		return bad
	}
	u, err := url.Parse(o)
	if err != nil || u.Host != host || u.Hostname() == "" || strings.HasSuffix(host, ":") {
		return bad
	}
	if scheme == "https" && u.Port() == "443" || scheme == "http" && u.Port() == "80" {
		return Errorf(CodeInvalidArgument, "origin %q: leave out the default port, browsers do not send it", o)
	}
	return nil
}

func validateHeaderNames(l []string, field string, max int) error {
	if len(l) > max {
		return featureErr(field, "at most %d headers", max)
	}
	seen := map[string]bool{}
	for i, h := range l {
		if h == "*" || !headerTokenRe.MatchString(h) || seen[h] {
			return featureErr(indexed(field, i), "invalid or duplicate header name %q", h)
		}
		seen[h] = true
	}
	return nil
}

// Validate checks CORS (nil: valid).
func (c *CORS) Validate() error {
	if c == nil {
		return nil
	}
	if len(c.Origins) == 0 || len(c.Origins) > MaxCORSOrigins {
		return featureErr("cors.origins", "1-%d origins required", MaxCORSOrigins)
	}
	seen := map[string]bool{}
	for i, o := range c.Origins {
		f := indexed("cors.origins", i)
		if o == "*" {
			if len(c.Origins) > 1 {
				return featureErr(f, "* must be the only origin")
			}
			continue
		}
		if err := validateCORSOrigin(o); err != nil {
			return err.(*Error).WithField(f)
		}
		if seen[o] {
			return featureErr(f, "duplicate origin %q", o)
		}
		seen[o] = true
	}
	if err := validateHeaderNames(c.AllowHeaders, "cors.allow_headers", MaxCORSHeaders); err != nil {
		return err
	}
	if err := validateHeaderNames(c.ExposeHeaders, "cors.expose_headers", MaxCORSHeaders); err != nil {
		return err
	}
	if m := c.MaxAgeSeconds; m != nil && (*m < 0 || *m > MaxCORSMaxAge) {
		return featureErr("cors.max_age_seconds", "max_age_seconds must be 0-%d", MaxCORSMaxAge)
	}
	return nil
}

// Validate checks SignedURLs (nil: valid).
func (s *SignedURLs) Validate() error {
	if s == nil {
		return nil
	}
	if len(s.KeyIDs) == 0 || len(s.KeyIDs) > MaxURLKeys {
		return featureErr("signed_urls.key_ids", "1-%d signing keys required", MaxURLKeys)
	}
	if err := validateIDList(s.KeyIDs, PrefixStoredCredential, "signed_urls.key_ids", MaxURLKeys); err != nil {
		return err
	}
	if s.MaxLifetimeSeconds < MinSignedLifetime || s.MaxLifetimeSeconds > MaxSignedLifetime {
		return featureErr("signed_urls.max_lifetime_seconds", "max_lifetime_seconds must be %d-%d", MinSignedLifetime, MaxSignedLifetime)
	}
	return nil
}

// emptyAllow refuses an allow list that is given but empty. It can only
// mean "nobody", and stored as absent it would let everybody in.
func (a *AccessRules) emptyAllow() error {
	const msg = "an empty allow list is not stored, so it would not protect anything; list who may use the service, or leave the field out"
	switch {
	case a == nil:
	case a.AllowIPs != nil && len(a.AllowIPs) == 0:
		return featureErr("access.allow_ips", msg)
	case a.AllowCountries != nil && len(a.AllowCountries) == 0:
		return featureErr("access.allow_countries", msg)
	}
	return nil
}

// Validate checks AccessRules (nil: valid).
func (a *AccessRules) Validate() error {
	if a == nil {
		return nil
	}
	if err := a.emptyAllow(); err != nil {
		return err
	}
	for _, l := range []struct {
		field string
		ips   []string
	}{{"access.deny_ips", a.DenyIPs}, {"access.allow_ips", a.AllowIPs}} {
		if len(l.ips) > MaxAccessEntries {
			return featureErr(l.field, "at most %d entries", MaxAccessEntries)
		}
		seen := map[netip.Prefix]bool{}
		for i, s := range l.ips {
			p, err := ParseAccessIP(s)
			if err != nil {
				return err.(*Error).WithField(indexed(l.field, i))
			}
			if seen[p] {
				return featureErr(indexed(l.field, i), "duplicate entry %q", s)
			}
			seen[p] = true
		}
	}
	for _, l := range []struct {
		field string
		codes []string
	}{{"access.allow_countries", a.AllowCountries}, {"access.deny_countries", a.DenyCountries}} {
		if len(l.codes) > MaxAccessEntries {
			return featureErr(l.field, "at most %d entries", MaxAccessEntries)
		}
		seen := map[string]bool{}
		for i, c := range l.codes {
			if !ValidCountry(c) {
				return featureErr(indexed(l.field, i), "%q is not an ISO 3166-1 alpha-2 country code such as DE", c)
			}
			if seen[c] {
				return featureErr(indexed(l.field, i), "duplicate country %q", c)
			}
			seen[c] = true
		}
	}
	if len(a.AllowCountries) > 0 && len(a.DenyCountries) > 0 {
		return featureErr("access.deny_countries", "use allow_countries or deny_countries, not both")
	}
	switch a.UnknownCountry {
	case "":
		if a.Countries() {
			return featureErr("access.unknown_country", "unknown_country must be deny or allow")
		}
	case UnknownCountryDeny, UnknownCountryAllow:
		if !a.Countries() {
			return featureErr("access.unknown_country", "unknown_country needs allow_countries or deny_countries")
		}
	default:
		return featureErr("access.unknown_country", "unknown_country must be deny or allow, got %q", a.UnknownCountry)
	}
	return nil
}

// Validate checks RateLimit (nil: valid).
func (l *RateLimit) Validate() error {
	switch {
	case l == nil:
	case l.Requests < 1 || l.Requests > MaxRateLimitRequests:
		return featureErr("rate_limit.requests", "requests must be 1-%d", MaxRateLimitRequests)
	case l.WindowSeconds != 1 && l.WindowSeconds != 10 && l.WindowSeconds != 60:
		return featureErr("rate_limit.window_seconds", "window_seconds must be 1, 10 or 60")
	}
	return nil
}

// ValidatePathRules checks the rules of a service with this path prefix and
// cache policy (nil: none).
func ValidatePathRules(rules []PathRule, prefix string, cache *CachePolicy) error {
	if len(rules) > MaxPathRules {
		return featureErr("rules", "at most %d rules", MaxPathRules)
	}
	names := map[string]bool{}
	for i := range rules {
		r, f := &rules[i], indexed("rules", i)
		if strings.TrimSpace(r.Name) == "" || !validText(r.Name, MaxPathRuleNameLen) {
			return featureErr(f+".name", "name must be 1-%d printable characters", MaxPathRuleNameLen)
		}
		if names[r.Name] {
			return featureErr(f+".name", "duplicate rule name %q", r.Name)
		}
		names[r.Name] = true
		m := r.Match
		switch m.Kind {
		case PathMatchPrefix, PathMatchExact:
			if !strings.HasPrefix(m.Path, prefix) {
				return featureErr(f+".match.path", "path %q must start with the service's path_prefix %q", m.Path, prefix)
			}
		case PathMatchSuffix:
		default:
			return featureErr(f+".match.kind", "kind must be prefix, suffix or exact, got %q", m.Kind)
		}
		if m.Path == "" || !validText(m.Path, MaxPathRulePathLen) {
			return featureErr(f+".match.path", "path must be 1-%d bytes without control characters", MaxPathRulePathLen)
		}
		if r.Redirect == nil && r.Cache == nil && r.Headers == nil {
			return featureErr(f, "a rule needs redirect, cache or headers")
		}
		if d := r.Redirect; d != nil {
			if r.Cache != nil || r.Headers != nil {
				return featureErr(f+".redirect", "a redirect cannot be combined with cache or headers")
			}
			if err := d.validate(m, f+".redirect"); err != nil {
				return err
			}
		}
		if c := r.Cache; c != nil {
			switch {
			case cache == nil:
				return featureErr(f+".cache", "a cache rule needs a proxy origin with a cache policy")
			case c.Mode != PathCacheBypass && c.Mode != PathCacheTTL:
				return featureErr(f+".cache.mode", "mode must be bypass or ttl, got %q", c.Mode)
			case c.Mode == PathCacheBypass && c.TTLSeconds != 0:
				return featureErr(f+".cache.ttl_seconds", "ttl_seconds needs mode ttl")
			case c.Mode == PathCacheTTL && (c.TTLSeconds < 1 || c.TTLSeconds > cache.MaxTTLSeconds):
				return featureErr(f+".cache.ttl_seconds", "ttl_seconds must be 1-%d (cache.max_ttl_seconds)", cache.MaxTTLSeconds)
			}
		}
		if r.Headers != nil {
			if err := r.Headers.validate(f + ".headers"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *PathRedirect) validate(m PathMatch, f string) error {
	switch d.Status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return featureErr(f+".status", "status must be 301, 302, 307 or 308")
	}
	if d.KeepRest && m.Kind != PathMatchPrefix {
		return featureErr(f+".keep_rest", "keep_rest needs a prefix match")
	}
	to, bad := d.To, featureErr(f+".to", "to must be an absolute path or an http(s) URL, percent-encoded, without user name or fragment")
	if to == "" || len(to) > maxRedirectToLen || !printableASCII(to) || strings.ContainsAny(to, " \\#\"<>") {
		return bad
	}
	u, err := url.Parse(to)
	if err != nil || u.User != nil {
		return bad
	}
	if strings.HasPrefix(to, "/") {
		if strings.HasPrefix(to, "//") {
			return bad
		}
	} else if (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.Opaque != "" {
		return bad
	}
	if d.KeepRest {
		if strings.Contains(to, "?") {
			return featureErr(f+".to", "to cannot have a query with keep_rest")
		}
		if u.Host == "" && strings.HasPrefix(u.Path, m.Path) {
			return featureErr(f+".to", "the target %q is below the matched prefix, so the redirect would never end", to)
		}
	}
	return nil
}

// Validate checks AccessLog (nil: valid).
func (l *AccessLog) Validate() error {
	switch {
	case l == nil:
	case l.ClientIP != LogClientIPFull && l.ClientIP != LogClientIPTruncated && l.ClientIP != LogClientIPNone:
		return featureErr("access_log.client_ip", "client_ip must be full, truncated or none, got %q", l.ClientIP)
	case l.RetentionDays < 1 || l.RetentionDays > MaxLogRetentionDays:
		return featureErr("access_log.retention_days", "retention_days must be 1-%d", MaxLogRetentionDays)
	case l.MaxTotalBytes < MinLogTotalBytes || l.MaxTotalBytes > MaxLogTotalBytes:
		return featureErr("access_log.max_total_bytes", "max_total_bytes must be %d-%d", MinLogTotalBytes, int64(MaxLogTotalBytes))
	}
	return nil
}

func (n *NegativeCache) validate() error {
	switch {
	case n == nil:
	case n.NotFoundTTLSeconds < 0 || n.NotFoundTTLSeconds > MaxNegativeTTL:
		return featureErr("cache.negative.not_found_ttl_seconds", "not_found_ttl_seconds must be 0-%d", MaxNegativeTTL)
	case n.RedirectTTLSeconds < 0 || n.RedirectTTLSeconds > MaxNegativeRedirectTTL:
		return featureErr("cache.negative.redirect_ttl_seconds", "redirect_ttl_seconds must be 0-%d", MaxNegativeRedirectTTL)
	}
	return nil
}

// countryCodes are the ISO 3166-1 alpha-2 codes, and XK, which geolocation
// databases use for Kosovo.
const countryCodes = " AD AE AF AG AI AL AM AO AQ AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO BQ BR BS BT BV BW BY BZ" +
	" CA CC CD CF CG CH CI CK CL CM CN CO CR CU CV CW CX CY CZ DE DJ DK DM DO DZ EC EE EG EH ER ES ET FI FJ FK FM FO FR" +
	" GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GS GT GU GW GY HK HM HN HR HT HU ID IE IL IM IN IO IQ IR IS IT JE JM JO JP" +
	" KE KG KH KI KM KN KP KR KW KY KZ LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ MR MS MT MU MV MW MX MY MZ" +
	" NA NC NE NF NG NI NL NO NP NR NU NZ OM PA PE PF PG PH PK PL PM PN PR PS PT PW PY QA RE RO RS RU RW" +
	" SA SB SC SD SE SG SH SI SJ SK SL SM SN SO SR SS ST SV SX SY SZ TC TD TF TG TH TJ TK TL TM TN TO TR TT TV TW TZ" +
	" UA UG UM US UY UZ VA VC VE VG VI VN VU WF WS XK YE YT ZA ZM ZW "

// ValidCountry reports whether c is a known country code in uppercase.
func ValidCountry(c string) bool {
	return len(c) == 2 && !strings.Contains(c, " ") && strings.Contains(countryCodes, " "+c+" ")
}

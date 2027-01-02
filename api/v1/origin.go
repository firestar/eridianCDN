package v1

import (
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Proxy and object-storage origins, cache policy and purge (card 26).
//
// A service's origin is either a share folder (kind "share", the default,
// card 11) or a list of proxy endpoints (kind "proxy"): HTTP(S) upstream
// servers or S3-compatible object-storage buckets, tried in order. Later
// endpoints are fallbacks: an edge uses the first healthy endpoint and moves
// on when one fails (connection error, timeout or 5xx). Proxy services need
// no share membership: every selected approved edge serves them, under the
// same delivery gates (held, draining, maintenance, policy TTL) as shares.
//
// Edges cache proxied GET responses on local disk only when the service has
// a cache policy. The cache key always starts with the service ID and a
// digest of its endpoints and key policy, so services (and customers) never
// share entries, and changing a service's origin starts a fresh cache.
// Edges never forward client credentials (Authorization, Cookie) to origins
// and never return Set-Cookie, so a cached response can never carry one
// client's session to another. Delivery mode site (contract v51,
// site_delivery.go) forwards and relays them, and then never reads from or
// writes to the cache for such a request or answer.
//
// Origin restrictions: edges connect only to public addresses unless the
// address is inside an allowlisted network of the edge's config
// (edge.allow_origin_networks); the check runs on the resolved address at
// connect time, so DNS cannot point an origin at loopback, private or
// link-local (cloud metadata) addresses. The controller rejects literal
// non-public IPs unless controller.allow_origin_networks lists them.
// Object-storage credentials never reach the controller: an endpoint names a
// credential_ref that each edge resolves from its own config file.
//
// Purges (eridian.cache_purge_request/v1) are numbered per service. Each
// edge's snapshot carries the service's current purge sequence, the last
// MaxRetainedPurges purges and a floor: an entry stored when the sequence was
// m is invalid if m < floor or a retained purge numbered above m matches its
// path. Purges therefore never depend on edge or controller clocks.

// OriginKind selects where a service's content comes from.
type OriginKind string

const (
	// OriginShare serves a share folder (empty kind means share).
	OriginShare OriginKind = "share"
	// OriginProxy fetches from Endpoints (upstream or object storage).
	OriginProxy OriginKind = "proxy"
)

// EndpointKind is a proxy endpoint type.
type EndpointKind string

const (
	EndpointUpstream EndpointKind = "upstream" // HTTP or HTTPS server
	EndpointObject   EndpointKind = "object"   // S3-compatible bucket (path-style, SigV4)
)

// Valid reports whether k is a known endpoint kind.
func (k EndpointKind) Valid() bool { return k == EndpointUpstream || k == EndpointObject }

// Origin and cache limits and defaults.
const (
	MaxOriginEndpoints         = 8
	DefaultEndpointTimeout     = 30 // seconds until response headers
	MaxEndpointTimeout         = 300
	DefaultHealthInterval      = 10 // seconds
	MinHealthInterval          = 2
	MaxHealthInterval          = 3600
	DefaultHealthTimeout       = 5
	MaxHealthTimeout           = 60
	DefaultUnhealthyThreshold  = 3
	DefaultHealthyThreshold    = 2
	MaxHealthThreshold         = 10
	MaxCacheTTL                = 30 * 24 * 3600 // seconds
	MaxStaleSeconds            = 7 * 24 * 3600
	MaxCacheQueryParams        = 32
	MaxCacheKeyHeaders         = 8
	DefaultMaxObjectBytes      = 1 << 30
	MaxObjectBytesLimit        = 64 << 30
	MaxPurgeTargets            = 256
	MaxPurgePathLen            = 2048
	MaxRetainedPurges          = 64
	DefaultObjectRegion        = "us-east-1"
	maxOriginURLLen            = 2048
	maxObjectKeyPrefix         = 1024
	maxHealthPath              = 1024
	maxCredentialRef           = 64
	maxEndpointName            = 32
	maxHostHeader              = 253 + 6
	maxBucketLen, minBucketLen = 63, 3
)

// OriginEndpoint is one upstream server or object-storage bucket.
type OriginEndpoint struct {
	// Name identifies the endpoint in health reports (lowercase letters,
	// digits, '-'; unique in the service).
	Name string       `json:"name"`
	Kind EndpointKind `json:"kind"`
	// URL is the upstream base URL ("https://origin.example.com/assets";
	// the request path below the service prefix is appended) or, for object
	// storage, the service endpoint without path
	// ("https://s3.eu-west-1.amazonaws.com", "http://minio.internal:9000").
	URL string `json:"url"`
	// HostHeader overrides the Host sent to an upstream (default: URL host).
	HostHeader string `json:"host_header,omitempty"`
	// HostFromClient sends the client's Host to the upstream instead
	// (contract v51; delivery mode site and upstream endpoints only; not
	// with HostHeader). A flag, not a value of HostHeader: edges before v51
	// check host_header as a host name and would refuse the whole snapshot.
	HostFromClient bool `json:"host_from_client,omitempty"`
	// Bucket, Region and KeyPrefix address object storage (path-style).
	// KeyPrefix is a canonical relative path; objects are
	// <key_prefix>/<request path below the service prefix>.
	Bucket    string `json:"bucket,omitempty"`
	Region    string `json:"region,omitempty"`
	KeyPrefix string `json:"key_prefix,omitempty"`
	// CredentialRef names an access key in each edge's local config
	// (edge.origin_credentials); empty: anonymous (public bucket). The
	// secret itself is never stored by the controller.
	CredentialRef string `json:"credential_ref,omitempty"`
	// TimeoutSeconds bounds connect + time to response headers.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// OriginHealthCheck configures active endpoint probes. Without a path only
// passive checks run: request failures count toward unhealthy_threshold.
type OriginHealthCheck struct {
	// Path is probed below each endpoint's base URL or key prefix
	// (canonical relative path, e.g. "healthz"); a 2xx or 3xx answer is
	// healthy. Empty: passive checks only.
	Path               string `json:"path,omitempty"`
	IntervalSeconds    int    `json:"interval_seconds,omitempty"`
	TimeoutSeconds     int    `json:"timeout_seconds,omitempty"`
	UnhealthyThreshold int    `json:"unhealthy_threshold,omitempty"`
	HealthyThreshold   int    `json:"healthy_threshold,omitempty"`
}

// CacheQuery selects which query parameters are part of the cache key (and
// forwarded to the origin).
type CacheQuery string

const (
	CacheQueryAll       CacheQuery = "all"       // every parameter, sorted
	CacheQueryIgnore    CacheQuery = "ignore"    // none (query dropped)
	CacheQueryAllowlist CacheQuery = "allowlist" // only query_params
)

// Valid reports whether q is a known query mode.
func (q CacheQuery) Valid() bool {
	return q == CacheQueryAll || q == CacheQueryIgnore || q == CacheQueryAllowlist
}

// CachePolicy controls edge caching of a proxy service. Only 200 answers to
// GET are stored; responses marked no-store or private, setting cookies, or
// varying on headers outside key_headers are never stored.
type CachePolicy struct {
	// DefaultTTLSeconds is the freshness of responses without
	// Cache-Control max-age/s-maxage or Expires (0: such responses are not
	// cached), and of every response when OverrideOrigin is set.
	DefaultTTLSeconds int `json:"default_ttl_seconds"`
	// MaxTTLSeconds caps freshness (0 on requests means MaxCacheTTL).
	MaxTTLSeconds int `json:"max_ttl_seconds"`
	// OverrideOrigin ignores the origin's max-age/s-maxage/Expires.
	// no-store and private are always honoured.
	OverrideOrigin bool `json:"override_origin,omitempty"`
	// StaleWhileRevalidateSeconds: after expiry an entry is served at once
	// for this long while one background request revalidates it.
	StaleWhileRevalidateSeconds int `json:"stale_while_revalidate_seconds,omitempty"`
	// StaleIfErrorSeconds: after expiry an entry is served for this long
	// when every endpoint fails (connection error, timeout, 5xx).
	StaleIfErrorSeconds int `json:"stale_if_error_seconds,omitempty"`
	// Query selects the query parameters in the key (empty on requests
	// means "all").
	Query       CacheQuery `json:"query"`
	QueryParams []string   `json:"query_params,omitempty"`
	// KeyHeaders are request headers added to the key and forwarded to the
	// origin (canonical names; credentials and hop-by-hop headers refused).
	KeyHeaders []string `json:"key_headers,omitempty"`
	// MaxObjectBytes: larger responses are streamed, not stored (0 on
	// requests means DefaultMaxObjectBytes).
	MaxObjectBytes int64 `json:"max_object_bytes"`
	// Sync shares fresh origin fills with the service's other edges
	// (v42, cachesync.go; nil: off).
	Sync *CacheSync `json:"sync,omitempty"`
	// Share writes fresh origin fills into a share and serves misses from
	// the edge's local copy (v43, cacheshare.go; nil: off).
	Share *CacheShare `json:"share,omitempty"`
	// Negative keeps "not found" answers and redirects (contract v47; nil:
	// off).
	Negative *NegativeCache `json:"negative,omitempty"`
}

// IsProxy reports whether o is a proxy origin.
func (o *ServiceOrigin) IsProxy() bool { return o.Kind == OriginProxy }

// normalizeOrigin fills endpoint and health check defaults.
func normalizeOrigin(o ServiceOrigin) ServiceOrigin {
	if len(o.Endpoints) > 0 {
		eps := make([]OriginEndpoint, len(o.Endpoints))
		for i, e := range o.Endpoints {
			if e.TimeoutSeconds == 0 {
				e.TimeoutSeconds = DefaultEndpointTimeout
			}
			if e.Kind == EndpointObject && e.Region == "" {
				e.Region = DefaultObjectRegion
			}
			e.URL = strings.TrimSuffix(e.URL, "/")
			eps[i] = e
		}
		o.Endpoints = eps
	}
	if o.HealthCheck != nil {
		h := *o.HealthCheck
		if h.IntervalSeconds == 0 {
			h.IntervalSeconds = DefaultHealthInterval
		}
		if h.TimeoutSeconds == 0 {
			h.TimeoutSeconds = DefaultHealthTimeout
		}
		if h.UnhealthyThreshold == 0 {
			h.UnhealthyThreshold = DefaultUnhealthyThreshold
		}
		if h.HealthyThreshold == 0 {
			h.HealthyThreshold = DefaultHealthyThreshold
		}
		o.HealthCheck = &h
	}
	return o
}

// normalizeCache fills cache policy defaults and canonicalizes header names.
func normalizeCache(c *CachePolicy) *CachePolicy {
	if c == nil {
		return nil
	}
	n := *c
	if n.MaxTTLSeconds == 0 {
		n.MaxTTLSeconds = MaxCacheTTL
	}
	if n.Query == "" {
		n.Query = CacheQueryAll
	}
	if n.MaxObjectBytes == 0 {
		n.MaxObjectBytes = DefaultMaxObjectBytes
	}
	n.QueryParams = append([]string(nil), c.QueryParams...)
	n.KeyHeaders = nil
	for _, h := range c.KeyHeaders {
		n.KeyHeaders = append(n.KeyHeaders, http.CanonicalHeaderKey(strings.TrimSpace(h)))
	}
	n.Sync = normalizeSync(c.Sync, n.MaxObjectBytes)
	n.Share = normalizeShare(c.Share, n.MaxObjectBytes)
	n.Negative = normalizeNegative(c.Negative)
	return &n
}

var (
	endpointNameRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	credentialRefRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9_.-]{0,62}[a-z0-9])?$`)
	bucketRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionRe        = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	queryParamRe    = regexp.MustCompile(`^[A-Za-z0-9_.~\-\[\]]{1,64}$`)
	headerTokenRe   = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,64}$")
)

// forbiddenKeyHeaders carry credentials, are hop-by-hop, or are controlled
// by the edge itself.
var forbiddenKeyHeaders = map[string]bool{
	"Authorization": true, "Proxy-Authorization": true, "Cookie": true, "Set-Cookie": true,
	"Host": true, "Connection": true, "Keep-Alive": true, "Te": true, "Trailer": true,
	"Transfer-Encoding": true, "Upgrade": true, "Proxy-Connection": true, "Content-Length": true,
	"Range": true, "If-Range": true, "If-None-Match": true, "If-Match": true,
	"If-Modified-Since": true, "If-Unmodified-Since": true, "Accept-Encoding": true,
	"X-Forwarded-For": true, "X-Forwarded-Host": true, "X-Forwarded-Proto": true, "Forwarded": true,
}

// OriginAddrAllowed reports whether an edge may connect to a: public
// addresses always, others only inside allow. Loopback, private (RFC 1918,
// ULA), link-local (incl. 169.254.169.254 metadata), CGNAT, unspecified,
// multicast, broadcast and reserved ranges are not public.
func OriginAddrAllowed(a netip.Addr, allow []netip.Prefix) bool {
	a = a.Unmap()
	for _, p := range allow {
		if p.Contains(a) {
			return true
		}
	}
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// ParseOriginNetworks parses an allowlist of CIDR prefixes.
func ParseOriginNetworks(nets []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for i, s := range nets {
		p, err := netip.ParsePrefix(strings.TrimSpace(s))
		if err != nil {
			return nil, Errorf(CodeInvalidArgument, "network %q: want CIDR such as 10.0.0.0/8", s).WithField(fmt.Sprintf("[%d]", i))
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// EndpointHost returns the host part of an endpoint URL (no port).
func EndpointHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func validateEndpoint(e OriginEndpoint, f string) error {
	if !endpointNameRe.MatchString(e.Name) || len(e.Name) > maxEndpointName {
		return Errorf(CodeInvalidArgument, "endpoint name %q: lowercase letters, digits and '-'", e.Name).WithField(f + ".name")
	}
	if !e.Kind.Valid() {
		return Errorf(CodeInvalidArgument, "endpoint kind must be upstream or object, got %q", e.Kind).WithField(f + ".kind")
	}
	if len(e.URL) > maxOriginURLLen {
		return NewError(CodeInvalidArgument, "url too long").WithField(f + ".url")
	}
	u, err := url.Parse(e.URL)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "":
		return Errorf(CodeInvalidArgument, "url %q must be an absolute http or https URL", e.URL).WithField(f + ".url")
	case u.User != nil:
		return NewError(CodeInvalidArgument, "url must not carry credentials; use credential_ref").WithField(f + ".url")
	case u.RawQuery != "" || u.Fragment != "" || strings.Contains(e.URL, "?") || strings.Contains(e.URL, "#"):
		return NewError(CodeInvalidArgument, "url must not have a query or fragment").WithField(f + ".url")
	case u.Opaque != "":
		return NewError(CodeInvalidArgument, "url must be hierarchical").WithField(f + ".url")
	}
	if p := u.Port(); p != "" {
		var n int
		if _, err := fmt.Sscanf(p, "%d", &n); err != nil || n < 1 || n > 65535 {
			return Errorf(CodeInvalidArgument, "url port %q invalid", p).WithField(f + ".url")
		}
	}
	host := u.Hostname()
	if _, err := netip.ParseAddr(host); err != nil && (len(host) > 253 || !hostnameRe.MatchString(host)) {
		return Errorf(CodeInvalidArgument, "url host %q is not a host name or IP address", host).WithField(f + ".url")
	}
	if pth := strings.Trim(u.Path, "/"); pth != "" {
		if e.Kind == EndpointObject {
			return NewError(CodeInvalidArgument, "object storage url must not have a path; use bucket and key_prefix").WithField(f + ".url")
		}
		if err := validateURLPath(pth); err != nil {
			return err.(*Error).WithField(f + ".url")
		}
	}
	if e.TimeoutSeconds < 1 || e.TimeoutSeconds > MaxEndpointTimeout {
		return Errorf(CodeInvalidArgument, "timeout_seconds must be 1-%d", MaxEndpointTimeout).WithField(f + ".timeout_seconds")
	}
	switch e.Kind {
	case EndpointUpstream:
		if e.Bucket != "" || e.KeyPrefix != "" || e.CredentialRef != "" || e.Region != "" {
			return NewError(CodeInvalidArgument, "bucket, region, key_prefix and credential_ref apply to object endpoints only").WithField(f)
		}
		if e.HostFromClient && e.HostHeader != "" {
			return NewError(CodeInvalidArgument, "host_from_client and host_header cannot both be set").WithField(f + ".host_from_client")
		}
		if e.HostHeader != "" {
			h := e.HostHeader
			if hh, port, ok := strings.Cut(h, ":"); ok {
				var n int
				if _, err := fmt.Sscanf(port, "%d", &n); err != nil || n < 1 || n > 65535 {
					return Errorf(CodeInvalidArgument, "host_header %q invalid", e.HostHeader).WithField(f + ".host_header")
				}
				h = hh
			}
			if len(e.HostHeader) > maxHostHeader || !hostnameRe.MatchString(h) {
				return Errorf(CodeInvalidArgument, "host_header %q is not a host name", e.HostHeader).WithField(f + ".host_header")
			}
		}
	case EndpointObject:
		if e.HostHeader != "" {
			return NewError(CodeInvalidArgument, "host_header applies to upstream endpoints only").WithField(f + ".host_header")
		}
		if e.HostFromClient {
			return NewError(CodeInvalidArgument, "host_from_client applies to upstream endpoints only").WithField(f + ".host_from_client")
		}
		if len(e.Bucket) < minBucketLen || len(e.Bucket) > maxBucketLen || !bucketRe.MatchString(e.Bucket) || strings.Contains(e.Bucket, "..") {
			return Errorf(CodeInvalidArgument, "bucket %q: 3-63 lowercase letters, digits, '.' and '-'", e.Bucket).WithField(f + ".bucket")
		}
		if !regionRe.MatchString(e.Region) {
			return Errorf(CodeInvalidArgument, "region %q invalid", e.Region).WithField(f + ".region")
		}
		if e.KeyPrefix != "" {
			if len(e.KeyPrefix) > maxObjectKeyPrefix {
				return NewError(CodeInvalidArgument, "key_prefix too long").WithField(f + ".key_prefix")
			}
			if err := validateURLPath(e.KeyPrefix); err != nil {
				return err.(*Error).WithField(f + ".key_prefix")
			}
		}
		if e.CredentialRef != "" && (len(e.CredentialRef) > maxCredentialRef || !credentialRefRe.MatchString(e.CredentialRef)) {
			return Errorf(CodeInvalidArgument, "credential_ref %q: lowercase letters, digits, '.', '_' and '-'", e.CredentialRef).WithField(f + ".credential_ref")
		}
	}
	return nil
}

// validateURLPath checks a relative URL path: no empty, "." or ".."
// segments, no backslash, control characters, '?' or '#'.
func validateURLPath(p string) error {
	if p == "" || len(p) > MaxPurgePathLen || !utf8.ValidString(p) {
		return Errorf(CodeInvalidArgument, "path %q empty, too long or not UTF-8", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return Errorf(CodeInvalidArgument, "path %q is not clean and relative", p)
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f || r == '\\' || r == '?' || r == '#' {
				return Errorf(CodeInvalidArgument, "path %q contains forbidden character %q", p, r)
			}
		}
	}
	return nil
}

// ValidateProxyPath checks a request path below a proxy service prefix
// (relative, may be empty for the prefix itself).
func ValidateProxyPath(p string) error {
	if p == "" {
		return nil
	}
	return validateURLPath(p)
}

// validateOrigin checks the origin as a whole (kind-specific rules).
func validateOrigin(o *ServiceOrigin) error {
	switch o.Kind {
	case "", OriginShare:
		if len(o.Endpoints) > 0 || o.HealthCheck != nil {
			return NewError(CodeInvalidArgument, "endpoints and health_check apply to proxy origins only").WithField("origin.endpoints")
		}
		return nil
	case OriginProxy:
	default:
		return Errorf(CodeInvalidArgument, "origin kind must be share or proxy, got %q", o.Kind).WithField("origin.kind")
	}
	if o.ShareID != "" || o.Path != "" {
		return NewError(CodeInvalidArgument, "proxy origins take no share_id or path").WithField("origin.share_id")
	}
	if len(o.Endpoints) == 0 || len(o.Endpoints) > MaxOriginEndpoints {
		return Errorf(CodeInvalidArgument, "1-%d endpoints required", MaxOriginEndpoints).WithField("origin.endpoints")
	}
	seen := map[string]bool{}
	for i, e := range o.Endpoints {
		f := fmt.Sprintf("origin.endpoints[%d]", i)
		if err := validateEndpoint(e, f); err != nil {
			return err
		}
		if seen[e.Name] {
			return Errorf(CodeInvalidArgument, "duplicate endpoint name %q", e.Name).WithField(f + ".name")
		}
		seen[e.Name] = true
	}
	if h := o.HealthCheck; h != nil {
		if h.Path != "" {
			if len(h.Path) > maxHealthPath {
				return NewError(CodeInvalidArgument, "health_check.path too long").WithField("origin.health_check.path")
			}
			if err := validateURLPath(h.Path); err != nil {
				return err.(*Error).WithField("origin.health_check.path")
			}
		}
		switch {
		case h.IntervalSeconds < MinHealthInterval || h.IntervalSeconds > MaxHealthInterval:
			return Errorf(CodeInvalidArgument, "interval_seconds must be %d-%d", MinHealthInterval, MaxHealthInterval).WithField("origin.health_check.interval_seconds")
		case h.TimeoutSeconds < 1 || h.TimeoutSeconds > MaxHealthTimeout || h.TimeoutSeconds > h.IntervalSeconds:
			return Errorf(CodeInvalidArgument, "timeout_seconds must be 1-%d and at most interval_seconds", MaxHealthTimeout).WithField("origin.health_check.timeout_seconds")
		case h.UnhealthyThreshold < 1 || h.UnhealthyThreshold > MaxHealthThreshold:
			return Errorf(CodeInvalidArgument, "unhealthy_threshold must be 1-%d", MaxHealthThreshold).WithField("origin.health_check.unhealthy_threshold")
		case h.HealthyThreshold < 1 || h.HealthyThreshold > MaxHealthThreshold:
			return Errorf(CodeInvalidArgument, "healthy_threshold must be 1-%d", MaxHealthThreshold).WithField("origin.health_check.healthy_threshold")
		}
	}
	return nil
}

// Validate checks CachePolicy invariants (after normalization).
func (c *CachePolicy) Validate() error {
	switch {
	case c.DefaultTTLSeconds < 0 || c.DefaultTTLSeconds > MaxCacheTTL:
		return Errorf(CodeInvalidArgument, "default_ttl_seconds must be 0-%d", MaxCacheTTL).WithField("cache.default_ttl_seconds")
	case c.MaxTTLSeconds < 1 || c.MaxTTLSeconds > MaxCacheTTL:
		return Errorf(CodeInvalidArgument, "max_ttl_seconds must be 1-%d", MaxCacheTTL).WithField("cache.max_ttl_seconds")
	case c.DefaultTTLSeconds > c.MaxTTLSeconds:
		return NewError(CodeInvalidArgument, "default_ttl_seconds exceeds max_ttl_seconds").WithField("cache.default_ttl_seconds")
	case c.OverrideOrigin && c.DefaultTTLSeconds == 0:
		return NewError(CodeInvalidArgument, "override_origin needs a default_ttl_seconds").WithField("cache.default_ttl_seconds")
	case c.StaleWhileRevalidateSeconds < 0 || c.StaleWhileRevalidateSeconds > MaxStaleSeconds:
		return Errorf(CodeInvalidArgument, "stale_while_revalidate_seconds must be 0-%d", MaxStaleSeconds).WithField("cache.stale_while_revalidate_seconds")
	case c.StaleIfErrorSeconds < 0 || c.StaleIfErrorSeconds > MaxStaleSeconds:
		return Errorf(CodeInvalidArgument, "stale_if_error_seconds must be 0-%d", MaxStaleSeconds).WithField("cache.stale_if_error_seconds")
	case !c.Query.Valid():
		return Errorf(CodeInvalidArgument, "query must be all, ignore or allowlist, got %q", c.Query).WithField("cache.query")
	case c.Query != CacheQueryAllowlist && len(c.QueryParams) > 0:
		return NewError(CodeInvalidArgument, "query_params need query allowlist").WithField("cache.query_params")
	case c.Query == CacheQueryAllowlist && (len(c.QueryParams) == 0 || len(c.QueryParams) > MaxCacheQueryParams):
		return Errorf(CodeInvalidArgument, "allowlist needs 1-%d query_params", MaxCacheQueryParams).WithField("cache.query_params")
	case len(c.KeyHeaders) > MaxCacheKeyHeaders:
		return Errorf(CodeInvalidArgument, "at most %d key_headers", MaxCacheKeyHeaders).WithField("cache.key_headers")
	case c.MaxObjectBytes < 1 || c.MaxObjectBytes > MaxObjectBytesLimit:
		return Errorf(CodeInvalidArgument, "max_object_bytes must be 1-%d", int64(MaxObjectBytesLimit)).WithField("cache.max_object_bytes")
	}
	seen := map[string]bool{}
	for i, q := range c.QueryParams {
		if !queryParamRe.MatchString(q) || seen[q] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate query parameter %q", q).WithField(fmt.Sprintf("cache.query_params[%d]", i))
		}
		seen[q] = true
	}
	for i, h := range c.KeyHeaders {
		f := fmt.Sprintf("cache.key_headers[%d]", i)
		if !headerTokenRe.MatchString(h) || h != http.CanonicalHeaderKey(h) || seen["h:"+h] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate header %q", h).WithField(f)
		}
		if forbiddenKeyHeaders[h] {
			return Errorf(CodeInvalidArgument, "header %q cannot be part of the cache key", h).WithField(f)
		}
		seen["h:"+h] = true
	}
	if err := c.Negative.validate(); err != nil {
		return err
	}
	if c.Sync != nil {
		if err := c.Sync.validate(c.MaxObjectBytes); err != nil {
			return err
		}
	}
	if c.Share != nil {
		return c.Share.validate(c.MaxObjectBytes)
	}
	return nil
}

// ---- purge ----

// Purge document schemas and the resource holding a service's purges.
const (
	SchemaCachePurgeRequest = "eridian.cache_purge_request/v1"
	SchemaCachePurge        = "eridian.cache_purge/v1"
	SchemaServiceCache      = "eridian.service_cache/v1"
	// SchemaCachePurgePreview is a purge dry run (card PG4).
	SchemaCachePurgePreview = "eridian.cache_purge_preview/v1"
	// ResourceServiceCache is one per service (ID = service ID): its purge
	// sequence and retained purges.
	ResourceServiceCache ResourceKind = "service_cache"
)

// CachePurgeRequest purges cached entries of one service
// (POST /api/v1/services/{id}/purges). Paths match request paths exactly
// (every query variant); prefixes match path prefixes; all purges
// everything. Paths and prefixes include the service path prefix.
type CachePurgeRequest struct {
	Schema   string   `json:"schema"`
	Paths    []string `json:"paths,omitempty"`
	Prefixes []string `json:"prefixes,omitempty"`
	All      bool     `json:"all,omitempty"`
}

// Validate checks CachePurgeRequest invariants.
func (r *CachePurgeRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaCachePurgeRequest); err != nil {
		return err
	}
	n := len(r.Paths) + len(r.Prefixes)
	switch {
	case r.All && n > 0:
		return NewError(CodeInvalidArgument, "all excludes paths and prefixes").WithField("all")
	case !r.All && n == 0:
		return NewError(CodeInvalidArgument, "give paths, prefixes or all").WithField("paths")
	case n > MaxPurgeTargets:
		return Errorf(CodeInvalidArgument, "at most %d paths and prefixes", MaxPurgeTargets).WithField("paths")
	}
	for _, l := range []struct {
		field string
		ps    []string
	}{{"paths", r.Paths}, {"prefixes", r.Prefixes}} {
		for i, p := range l.ps {
			if len(p) == 0 || len(p) > MaxPurgePathLen || p[0] != '/' || strings.ContainsAny(p, "?#") || !utf8.ValidString(p) {
				return Errorf(CodeInvalidArgument, "%q must be an absolute request path without query", p).WithField(fmt.Sprintf("%s[%d]", l.field, i))
			}
			for _, c := range p {
				if c < 0x20 || c == 0x7f {
					return Errorf(CodeInvalidArgument, "%q contains a control character", p).WithField(fmt.Sprintf("%s[%d]", l.field, i))
				}
			}
		}
	}
	return nil
}

// CachePurge is one accepted purge (eridian.cache_purge/v1). Seq numbers a
// service's purges from 1.
type CachePurge struct {
	Schema    string    `json:"schema"`
	ServiceID string    `json:"service_id"`
	Seq       uint64    `json:"seq"`
	Paths     []string  `json:"paths,omitempty"`
	Prefixes  []string  `json:"prefixes,omitempty"`
	All       bool      `json:"all,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Actor     Actor     `json:"actor"`
}

// Purge preview scopes.
const (
	PurgeScopeAll      = "all"
	PurgeScopePaths    = "paths"
	PurgeScopePrefixes = "prefixes"
	PurgeScopeMixed    = "mixed" // paths and prefixes
)

// CachePurgePreview is what a purge would do, recording nothing
// (eridian.cache_purge_preview/v1, answer of
// POST /api/v1/services/{id}/purges?dry_run=1). Sending the same request
// without dry_run applies it when Applies.
type CachePurgePreview struct {
	Schema      string   `json:"schema"`
	ServiceID   string   `json:"service_id"`
	ServiceName string   `json:"service_name"`
	Domains     []string `json:"domains"`
	// Applies is false when the service has no edge cache (share folder,
	// or proxy origin without a cache policy): applying fails with
	// failed_precondition and Warnings say why.
	Applies bool `json:"applies"`
	// Scope is all, paths, prefixes or mixed; Paths and Prefixes sorted.
	Scope    string   `json:"scope"`
	Paths    []string `json:"paths,omitempty"`
	Prefixes []string `json:"prefixes,omitempty"`
	All      bool     `json:"all,omitempty"`
	// CurrentSeq is the service's latest purge sequence; NextSeq the one
	// this purge would get (0 when it does not apply).
	CurrentSeq uint64 `json:"current_seq"`
	NextSeq    uint64 `json:"next_seq"`
	// Folded is how many retained purges this one folds into the floor
	// (all supersedes every earlier one; otherwise the oldest past
	// MaxRetainedPurges).
	Folded   int      `json:"folded"`
	Summary  []string `json:"summary"`
	Warnings []string `json:"warnings,omitempty"`
}

// Validate checks CachePurgePreview invariants.
func (p *CachePurgePreview) Validate() error {
	if err := CheckSchema(p.Schema, SchemaCachePurgePreview); err != nil {
		return err
	}
	if err := ValidateID(p.ServiceID, PrefixService); err != nil {
		return err
	}
	switch p.Scope {
	case PurgeScopeAll, PurgeScopePaths, PurgeScopePrefixes, PurgeScopeMixed:
	default:
		return Errorf(CodeInvalidArgument, "unknown purge scope %q", p.Scope).WithField("scope")
	}
	if (p.Scope == PurgeScopeAll) != p.All {
		return NewError(CodeInvalidArgument, "scope all and all disagree").WithField("scope")
	}
	if p.Applies != (p.NextSeq == p.CurrentSeq+1) || (!p.Applies && p.NextSeq != 0) {
		return NewError(CodeInvalidArgument, "next_seq must be current_seq+1 when the purge applies, else 0").WithField("next_seq")
	}
	return nil
}

// Matches reports whether p purges request path path.
func (p *NodePurge) Matches(path string) bool {
	if p.All {
		return true
	}
	for _, x := range p.Paths {
		if x == path {
			return true
		}
	}
	for _, x := range p.Prefixes {
		if strings.HasPrefix(path, x) {
			return true
		}
	}
	return false
}

// ServiceCache is a service's purge state (eridian.service_cache/v1,
// resource service_cache, ID = service ID). Purges holds the latest
// MaxRetainedPurges; Floor is the highest dropped sequence.
type ServiceCache struct {
	Schema    string       `json:"schema"`
	ServiceID string       `json:"service_id"`
	Seq       uint64       `json:"seq"`
	Floor     uint64       `json:"floor"`
	Purges    []CachePurge `json:"purges"`
	Revision  uint64       `json:"revision"`
}

// NodePurge is a purge as delivered to edges.
type NodePurge struct {
	Seq      uint64   `json:"seq"`
	Paths    []string `json:"paths,omitempty"`
	Prefixes []string `json:"prefixes,omitempty"`
	All      bool     `json:"all,omitempty"`
}

// NodePurges converts c for edge snapshots.
func (c *ServiceCache) NodePurges() []NodePurge {
	out := make([]NodePurge, 0, len(c.Purges))
	for _, p := range c.Purges {
		out = append(out, NodePurge{Seq: p.Seq, Paths: append([]string(nil), p.Paths...),
			Prefixes: append([]string(nil), p.Prefixes...), All: p.All})
	}
	return out
}

// validateNodeProxy checks the proxy part of a NodeService.
func validateNodeProxy(s *NodeService) error {
	o := ServiceOrigin{Kind: s.OriginKind, ShareID: s.ShareID, Path: s.OriginPath, Endpoints: s.Endpoints, HealthCheck: s.HealthCheck}
	if err := validateOrigin(&o); err != nil {
		return err
	}
	if s.Cache != nil {
		if !o.IsProxy() {
			return NewError(CodeInvalidArgument, "cache applies to proxy origins only").WithField("cache")
		}
		if err := s.Cache.Validate(); err != nil {
			return err
		}
	}
	if len(s.Purges) > MaxRetainedPurges {
		return NewError(CodeInvalidArgument, "too many purges").WithField("purges")
	}
	for i, p := range s.Purges {
		if p.Seq <= s.PurgeFloor || p.Seq > s.PurgeSeq {
			return NewError(CodeInvalidArgument, "purge sequence outside (purge_floor, purge_seq]").WithField(fmt.Sprintf("purges[%d].seq", i))
		}
	}
	if s.PurgeFloor > s.PurgeSeq {
		return NewError(CodeInvalidArgument, "purge_floor exceeds purge_seq").WithField("purge_floor")
	}
	return nil
}

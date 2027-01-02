package mcpdelivery

import (
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
)

// Proxy origins, cache and TLS in drafts (card W4). Edits are partial:
// unset fields keep the base's value, so editing one cache setting never
// resets the others. Origin credentials are referenced by name (auth_ref
// here, credential_ref in the service spec: a stored origin credential);
// secrets never pass here.

// EndpointIn is one proxy origin endpoint (apiv1.OriginEndpoint; the
// credential reference is auth_ref so no input is named like a secret).
type EndpointIn struct {
	Name           string `json:"name" jsonschema:"identifies the endpoint in health reports (lowercase letters, digits, -)"`
	Kind           string `json:"kind" jsonschema:"upstream (HTTP(S) server) or object (S3-compatible bucket)"`
	URL            string `json:"url" jsonschema:"upstream base URL, or the object storage service endpoint without path"`
	HostHeader     string `json:"host_header,omitempty" jsonschema:"upstream: Host sent (default: the URL host)"`
	HostFromClient bool   `json:"host_from_client,omitempty" jsonschema:"site mode, upstream only: send the visitor's host name as Host (not with host_header)"`
	Bucket         string `json:"bucket,omitempty" jsonschema:"object: bucket name"`
	Region         string `json:"region,omitempty" jsonschema:"object: region (default us-east-1)"`
	KeyPrefix      string `json:"key_prefix,omitempty" jsonschema:"object: key prefix (relative path)"`
	AuthRef        string `json:"auth_ref,omitempty" jsonschema:"object: name of the stored origin credential the edges sign with (eridian_origin_credentials); empty: anonymous"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"connect + time to response headers (default 30)"`
}

func endpoints(in []EndpointIn) []apiv1.OriginEndpoint {
	out := make([]apiv1.OriginEndpoint, len(in))
	for i, e := range in {
		out[i] = apiv1.OriginEndpoint{Name: e.Name, Kind: apiv1.EndpointKind(e.Kind), URL: e.URL, HostHeader: e.HostHeader, HostFromClient: e.HostFromClient,
			Bucket: e.Bucket, Region: e.Region, KeyPrefix: e.KeyPrefix, CredentialRef: e.AuthRef, TimeoutSeconds: e.TimeoutSeconds}
	}
	return out
}

// HealthCheckEdit changes a proxy origin's active probes.
type HealthCheckEdit struct {
	Path               *string `json:"path,omitempty" jsonschema:"probed below each endpoint (relative, e.g. healthz); empty: passive checks only"`
	IntervalSeconds    *int    `json:"interval_seconds,omitempty"`
	TimeoutSeconds     *int    `json:"timeout_seconds,omitempty"`
	UnhealthyThreshold *int    `json:"unhealthy_threshold,omitempty"`
	HealthyThreshold   *int    `json:"healthy_threshold,omitempty"`
}

// CacheEdit changes a proxy service's edge cache policy.
type CacheEdit struct {
	DefaultTTLSeconds           *int     `json:"default_ttl_seconds,omitempty" jsonschema:"freshness of responses without max-age/Expires (0: they are not cached)"`
	MaxTTLSeconds               *int     `json:"max_ttl_seconds,omitempty" jsonschema:"freshness cap (0: 30 days)"`
	OverrideOrigin              *bool    `json:"override_origin,omitempty" jsonschema:"ignore the origin's max-age/Expires (no-store and private are always honoured)"`
	StaleWhileRevalidateSeconds *int     `json:"stale_while_revalidate_seconds,omitempty"`
	StaleIfErrorSeconds         *int     `json:"stale_if_error_seconds,omitempty"`
	Query                       *string  `json:"query,omitempty" jsonschema:"query parameters in the cache key: all, ignore or allowlist (query_params)"`
	QueryParams                 []string `json:"query_params,omitempty" jsonschema:"allowlist: the parameters kept (replaces the list)"`
	KeyHeaders                  []string `json:"key_headers,omitempty" jsonschema:"request headers added to the key (replaces the list)"`
	MaxObjectBytes              *int64   `json:"max_object_bytes,omitempty" jsonschema:"larger responses are streamed, not stored (0: 1 GiB)"`
	// Sync is cache sync between the service's edges (v42).
	Sync *CacheSyncEdit `json:"sync,omitempty" jsonschema:"cache sync: edges push fresh origin fills to the service's other edges (v42)"`
	// Share is cache to share (v43).
	Share *CacheShareEdit `json:"share,omitempty" jsonschema:"cache to share: edges write fresh origin fills into a share and serve misses from their member folder (v43; clear with clear cache.share)"`
	// Negative keeps "not found" and redirects for a while (v47).
	Negative *NegativeCacheEdit `json:"negative,omitempty" jsonschema:"keep the origin's not found answers and permanent redirects for a short time (clear with clear cache.negative)"`
}

// CacheSyncEdit changes cache sync of a proxy service (v42).
type CacheSyncEdit struct {
	Mode           *string `json:"mode,omitempty" jsonschema:"off (default) or push: an edge that fills an object from the origin pushes it to the other edges (other sites first)"`
	MaxObjectBytes *int64  `json:"max_object_bytes,omitempty" jsonschema:"larger entries are not synced (0: 64 MiB, at most the policy's max_object_bytes)"`
	MinTTLSeconds  *int    `json:"min_ttl_seconds,omitempty" jsonschema:"only entries with at least this much freshness left are synced (0: 60)"`
}

// CacheShareEdit changes cache to share of a proxy service (v43).
type CacheShareEdit struct {
	ShareID        *string `json:"share_id,omitempty" jsonschema:"the share (share_...) edges write to; only delivering edges that are members take part"`
	MaxObjectBytes *int64  `json:"max_object_bytes,omitempty" jsonschema:"larger entries are not written (0: 64 MiB, at most the policy's max_object_bytes)"`
	MaxTotalBytes  *int64  `json:"max_total_bytes,omitempty" jsonschema:"bytes each edge keeps written for the service; beyond it its least recently used files go (0: 4 GiB)"`
}

// TLSEdit changes a service's HTTPS options.
type TLSEdit struct {
	CertificateID *string `json:"certificate_id,omitempty" jsonschema:"certificate covering every domain (crt_...); empty: the edges' local certificates"`
	RedirectHTTP  *bool   `json:"redirect_http,omitempty" jsonschema:"http answers 308 to https (needs both listeners)"`
	HTTP2         *bool   `json:"http2,omitempty"`
	HTTP3         *bool   `json:"http3,omitempty"`
}

func setp[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

func (e *HealthCheckEdit) apply(h *apiv1.OriginHealthCheck) *apiv1.OriginHealthCheck {
	out := apiv1.OriginHealthCheck{}
	if h != nil {
		out = *h
	}
	setp(&out.Path, e.Path)
	setp(&out.IntervalSeconds, e.IntervalSeconds)
	setp(&out.TimeoutSeconds, e.TimeoutSeconds)
	setp(&out.UnhealthyThreshold, e.UnhealthyThreshold)
	setp(&out.HealthyThreshold, e.HealthyThreshold)
	return &out
}

func (e *CacheEdit) apply(c *apiv1.CachePolicy) *apiv1.CachePolicy {
	out := apiv1.CachePolicy{}
	if c != nil {
		out = *c
	}
	setp(&out.DefaultTTLSeconds, e.DefaultTTLSeconds)
	setp(&out.MaxTTLSeconds, e.MaxTTLSeconds)
	setp(&out.OverrideOrigin, e.OverrideOrigin)
	setp(&out.StaleWhileRevalidateSeconds, e.StaleWhileRevalidateSeconds)
	setp(&out.StaleIfErrorSeconds, e.StaleIfErrorSeconds)
	if e.Query != nil {
		out.Query = apiv1.CacheQuery(*e.Query)
	}
	if e.QueryParams != nil {
		out.QueryParams = e.QueryParams
	}
	if e.KeyHeaders != nil {
		out.KeyHeaders = e.KeyHeaders
	}
	setp(&out.MaxObjectBytes, e.MaxObjectBytes)
	if e.Sync != nil {
		s := apiv1.CacheSync{}
		if out.Sync != nil {
			s = *out.Sync
		}
		if e.Sync.Mode != nil {
			s.Mode = apiv1.CacheSyncMode(*e.Sync.Mode)
		}
		setp(&s.MaxObjectBytes, e.Sync.MaxObjectBytes)
		setp(&s.MinTTLSeconds, e.Sync.MinTTLSeconds)
		out.Sync = &s
	}
	if e.Share != nil {
		s := apiv1.CacheShare{}
		if out.Share != nil {
			s = *out.Share
		}
		setp(&s.ShareID, e.Share.ShareID)
		setp(&s.MaxObjectBytes, e.Share.MaxObjectBytes)
		setp(&s.MaxTotalBytes, e.Share.MaxTotalBytes)
		out.Share = &s
	}
	if e.Negative != nil {
		n := apiv1.NegativeCache{}
		if out.Negative != nil {
			n = *out.Negative
		}
		setp(&n.NotFoundTTLSeconds, e.Negative.NotFoundTTLSeconds)
		setp(&n.RedirectTTLSeconds, e.Negative.RedirectTTLSeconds)
		out.Negative = &n
	}
	return &out
}

func (e *TLSEdit) apply(t *apiv1.ServiceTLS) *apiv1.ServiceTLS {
	out := apiv1.ServiceTLS{}
	if t != nil {
		out = *t
	}
	setp(&out.CertificateID, e.CertificateID)
	setp(&out.RedirectHTTP, e.RedirectHTTP)
	setp(&out.HTTP2, e.HTTP2)
	setp(&out.HTTP3, e.HTTP3)
	return &out
}

// patchOrigin applies the origin, cache and TLS fields. The origin kind
// only changes when origin_kind says so; fields of the other kind are
// refused rather than silently switching it.
func (in *DraftSaveIn) patchOrigin(spec *apiv1.ServiceRequest) error {
	base := spec.Origin.Kind
	if base == "" {
		base = apiv1.OriginShare
	}
	target := base
	switch in.OriginKind {
	case "":
	case string(apiv1.OriginShare), string(apiv1.OriginProxy):
		target = apiv1.OriginKind(in.OriginKind)
	default:
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "origin_kind must be share or proxy, got %q", in.OriginKind).WithField("origin_kind")
	}
	shareFields := in.ShareID != "" || in.OriginPath != ""
	proxyFields := in.Endpoints != nil || in.HealthCheck != nil || in.Cache != nil
	if target == apiv1.OriginProxy {
		if shareFields {
			field := "share_id"
			if in.ShareID == "" {
				field = "origin_path"
			}
			return apiv1.NewError(apiv1.CodeInvalidArgument, "share_id and origin_path apply to share origins; this draft's origin is proxy "+
				"(set origin_kind share to switch)").WithField(field)
		}
		if base != apiv1.OriginProxy {
			spec.Origin = apiv1.ServiceOrigin{Kind: apiv1.OriginProxy}
		}
		if in.Endpoints != nil {
			spec.Origin.Endpoints = endpoints(in.Endpoints)
		}
		if in.HealthCheck != nil {
			spec.Origin.HealthCheck = in.HealthCheck.apply(spec.Origin.HealthCheck)
		}
		if in.Cache != nil {
			spec.Cache = in.Cache.apply(spec.Cache)
		}
	} else {
		if proxyFields {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "endpoints, health_check and cache apply to proxy origins; this draft's origin "+
				"is a share (set origin_kind proxy to switch)").WithField("origin_kind")
		}
		if base != apiv1.OriginShare {
			spec.Origin, spec.Cache = apiv1.ServiceOrigin{Kind: apiv1.OriginShare}, nil
		}
		if in.ShareID != "" {
			spec.Origin.ShareID = in.ShareID
		}
		if in.OriginPath != "" {
			spec.Origin.Path = strings.Trim(in.OriginPath, "/")
		}
	}
	if in.TLS != nil {
		spec.TLS = in.TLS.apply(spec.TLS)
	}
	return nil
}

// draftOriginSchema bounds the origin fields of eridian_delivery_draft_save.
func draftOriginSchema(in *jsonschema.Schema) {
	enum(in, "origin_kind", string(apiv1.OriginShare), string(apiv1.OriginProxy))
	ep := in.Properties["endpoints"]
	n := apiv1.MaxOriginEndpoints
	ep.MaxItems = &n
	if ep.Items != nil && ep.Items.Properties["kind"] != nil {
		ep.Items.Properties["kind"].Enum = []any{string(apiv1.EndpointUpstream), string(apiv1.EndpointObject)}
		if c := in.Properties["cache"]; c != nil && c.Properties["query"] != nil {
			c.Properties["query"].Enum = []any{string(apiv1.CacheQueryAll), string(apiv1.CacheQueryIgnore), string(apiv1.CacheQueryAllowlist)}
			if s := c.Properties["sync"]; s != nil && s.Properties["mode"] != nil {
				s.Properties["mode"].Enum = []any{string(apiv1.CacheSyncOff), string(apiv1.CacheSyncPush)}
			}
		}
	}
}

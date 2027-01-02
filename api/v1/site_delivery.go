package v1

import (
	"fmt"
	"time"
)

// Site delivery (contract v51, docs/site-mode-contract.md): a service whose
// delivery mode is "site" fronts a whole web application through a proxy
// origin. Edges pass every method of section 3 to the origin with the
// request body, cookies and credentials; they cache only what is the same
// for everybody (section 4); they answer the service's domains themselves,
// without a lookup redirect (section 5). Absent delivery, or mode "files",
// is the behaviour of contract v50.
//
// An edge that does not have FeatureSite must never serve a site service,
// and never in files mode: the controller names it in NodeService.Requires
// and the edge derives it from Delivery (NodeService.Needs), so the service
// travels in guarded_services and edges of every older version refuse it.

// DeliveryMode says how edges answer a service's requests.
type DeliveryMode string

const (
	// DeliveryFiles is the file CDN of contract v50 (default, also when
	// delivery is absent): GET and HEAD only, no cookies or credentials.
	DeliveryFiles DeliveryMode = "files"
	// DeliverySite fronts a web application (section 3).
	DeliverySite DeliveryMode = "site"
)

// Valid reports whether m is a known mode ("" is files).
func (m DeliveryMode) Valid() bool { return m == "" || m == DeliveryFiles || m == DeliverySite }

// FeatureSite is the edge feature behind delivery mode site. It is not a
// protection (no allow_unprotect, no guarded prefixes, no edge_decides),
// but an edge without it must not serve the service, so it is required
// like one.
const FeatureSite EdgeFeature = "site_delivery"

// Site delivery limits and defaults.
const (
	// DefaultSiteMaxBody is max_body_bytes when site mode is set without it
	// (32 MiB).
	DefaultSiteMaxBody int64 = 32 << 20
	MinSiteMaxBody     int64 = 1 << 10
	MaxSiteMaxBody     int64 = 1 << 30
	// DefaultSiteDNSTTL is delivery.dns.ttl when it is not given: short, so
	// that clients leave an edge that was taken out soon.
	DefaultSiteDNSTTL = 60
	// SiteBodyIdleTimeout: a request body that sends nothing for this long
	// is cut off (408).
	SiteBodyIdleTimeout = 60 * time.Second
)

// SiteMethods are the methods site mode passes to the origin; others are
// answered 405.
var SiteMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}

// ServiceDelivery is the delivery setting of a service (Service.Delivery,
// ServiceRequest.Delivery, NodeService.Delivery; nil: files).
type ServiceDelivery struct {
	Mode DeliveryMode `json:"mode"`
	// MaxBodyBytes bounds a request body (site only; 0 on requests means
	// DefaultSiteMaxBody). Larger bodies are answered 413.
	MaxBodyBytes int64 `json:"max_body_bytes,omitempty"`
	// DNS: the controller keeps an address record per service domain that
	// lists the edges serving the site (site only; nil: the operator
	// manages DNS). Same provider mechanism as zone DNS (zone_dns.go); ttl
	// 0 on requests means DefaultSiteDNSTTL.
	DNS *ZoneDNS `json:"dns,omitempty"`
}

// Site reports whether d is delivery mode site (nil: no).
func (d *ServiceDelivery) Site() bool { return d != nil && d.Mode == DeliverySite }

// Clone returns a copy of d that shares no memory with it (nil: nil).
func (d *ServiceDelivery) Clone() *ServiceDelivery {
	out := clonePtr(d)
	if out != nil {
		out.DNS = clonePtr(d.DNS)
	}
	return out
}

// need is the feature an edge needs for d: FeatureSite for a site,
// FeatureUnreadable for a mode this build does not know, "" otherwise.
func (d *ServiceDelivery) need() EdgeFeature {
	switch {
	case d == nil || d.Mode == "" || d.Mode == DeliveryFiles:
		return ""
	case d.Mode == DeliverySite:
		return FeatureSite
	}
	return FeatureUnreadable
}

// normalizeDelivery fills the defaults of d. Files mode without other
// settings is stored as absent, so such a service stays byte for byte a
// contract v50 service.
func normalizeDelivery(d *ServiceDelivery) *ServiceDelivery {
	n := d.Clone()
	if n == nil {
		return nil
	}
	if n.Mode == "" {
		n.Mode = DeliveryFiles
	}
	switch n.Mode {
	case DeliveryFiles:
		if n.MaxBodyBytes == 0 && n.DNS == nil {
			return nil
		}
	case DeliverySite:
		if n.MaxBodyBytes == 0 {
			n.MaxBodyBytes = DefaultSiteMaxBody
		}
		if n.DNS != nil && n.DNS.TTL == 0 {
			n.DNS.TTL = DefaultSiteDNSTTL
		}
	}
	return n
}

// validateDelivery checks the delivery setting of s with its other fields
// (after normalization).
func (s *Service) validateDelivery() error {
	d := s.Delivery
	if !d.Site() {
		for i, e := range s.Origin.Endpoints {
			if e.HostFromClient {
				return NewError(CodeInvalidArgument, "host_from_client needs delivery mode site").
					WithField(fmt.Sprintf("origin.endpoints[%d].host_from_client", i))
			}
		}
	}
	if d == nil {
		return nil
	}
	if !d.Mode.Valid() {
		return Errorf(CodeInvalidArgument, "delivery.mode must be %q or %q, got %q", DeliveryFiles, DeliverySite, d.Mode).WithField("delivery.mode")
	}
	if d.Mode != DeliverySite {
		switch {
		case d.MaxBodyBytes != 0:
			return NewError(CodeInvalidArgument, "max_body_bytes applies to delivery mode site only").WithField("delivery.max_body_bytes")
		case d.DNS != nil:
			return NewError(CodeInvalidArgument, "dns applies to delivery mode site only; zones have their own DNS setting").WithField("delivery.dns")
		}
		return nil
	}
	if !s.Origin.IsProxy() {
		return NewError(CodeInvalidArgument, "delivery mode site needs a proxy origin (origin.kind proxy)").WithField("origin.kind")
	}
	for i, e := range s.Origin.Endpoints {
		if e.Kind != EndpointUpstream {
			return NewError(CodeInvalidArgument, "delivery mode site needs upstream endpoints, not object storage").
				WithField(fmt.Sprintf("origin.endpoints[%d].kind", i))
		}
	}
	if d.MaxBodyBytes < MinSiteMaxBody || d.MaxBodyBytes > MaxSiteMaxBody {
		return Errorf(CodeInvalidArgument, "max_body_bytes must be %d-%d", MinSiteMaxBody, MaxSiteMaxBody).WithField("delivery.max_body_bytes")
	}
	if s.Cache != nil && s.Cache.DefaultTTLSeconds != 0 {
		return NewError(CodeInvalidArgument, "in delivery mode site only answers with cache headers or a path rule with cache are kept; default_ttl_seconds must be 0").
			WithField("cache.default_ttl_seconds")
	}
	if s.Cache != nil && s.Cache.Share != nil {
		return NewError(CodeInvalidArgument, "cache.share is not available in delivery mode site: a share holds one file per path, a site's answers also depend on host and scheme").
			WithField("cache.share")
	}
	if err := d.DNS.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("delivery." + e.Field)
	}
	return nil
}

// ---- managed DNS of site domains (section 5.2) ----

// Site DNS schemas. POST /api/v1/services/{id}/dns/adopt takes
// eridian.zone_dns_adopt/v1 (ZoneDNSAdopt).
const SchemaServiceDNSStatus = "eridian.service_dns_status/v1"

const (
	// ZoneDNSRoleSite: a domain of a site service -> the edges serving it.
	ZoneDNSRoleSite ZoneDNSRole = "site"
	// ZoneDNSKept: no edge may serve the site now; the record keeps its
	// last values rather than sending clients nowhere.
	ZoneDNSKept ZoneDNSState = "kept"
)

// ServiceDNSStatus is GET /api/v1/services/{id}/dns
// (eridian.service_dns_status/v1), shaped like ZoneDNSStatus.
type ServiceDNSStatus struct {
	Schema    string `json:"schema"`
	ServiceID string `json:"service_id"`
	// DNS is the service's delivery.dns (nil: not managed; Records then
	// lists only stale records still being removed).
	DNS          *ZoneDNS        `json:"dns,omitempty"`
	ProviderName string          `json:"provider_name,omitempty"`
	ProviderKind DNSProviderKind `json:"provider_kind,omitempty"`
	Records      []ZoneDNSRecord `json:"records"`
	InSync       int             `json:"in_sync"`
	Conflicts    int             `json:"conflicts"`
	Errors       int             `json:"errors"`
	Pending      int             `json:"pending"` // pending, creating, updating, removing, no_address, kept
	LastSync     *time.Time      `json:"last_sync,omitempty"`
	NextSync     *time.Time      `json:"next_sync,omitempty"`
	LastError    string          `json:"last_error,omitempty"`
}

// Count fills the state counters from Records.
func (s *ServiceDNSStatus) Count() {
	z := ZoneDNSStatus{Records: s.Records}
	z.Count()
	s.InSync, s.Conflicts, s.Errors, s.Pending = z.InSync, z.Conflicts, z.Errors, z.Pending
}

// Alert kinds of the site DNS reconciler: source AlertSourceServiceDNS,
// subject the service, key "<kind>:<service ID>".
const (
	AlertServiceDNSConflict = "service_dns_conflict"
	AlertServiceDNSError    = "service_dns_error"
	// AlertServiceDNSNoEdge: no edge may serve the site (records kept).
	AlertServiceDNSNoEdge = "service_dns_no_edge"
)

// AlertSourceServiceDNS is the Alert.Source of site DNS alerts.
const AlertSourceServiceDNS = "service_dns"

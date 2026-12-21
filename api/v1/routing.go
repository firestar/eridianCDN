package v1

import (
	"fmt"
	"strings"
	"time"
)

// Zone routing (card 13). A zone route (eridian.zone_route/v1, resource
// "zone") makes the lookup nodes of one site answer a zone hostname for one
// published service: each request is redirected (HTTP 307, path and query
// preserved) to an edge of that site that holds the file, chosen by the
// route's strategy. Edges of the explicit fallback site are used only
// when no local edge can serve; fallback never chains to a third site.
// Lookups never proxy content.
//
// Edges are addressed by their own host name <label>.<edge_domain>
// (EdgeHost). An edge accepts such a host only when its snapshot lists it
// (NodeService.EdgeHosts), so a lookup can only send clients to edges the
// controller authorized for the service.
//
// Lookups learn which edge holds which file from the edges themselves
// (replica index: the edge's share inventory over the peer listener,
// GET /peer/v1/routing/shares/{share}/inventory) and their load and
// serving state from GET /peer/v1/routing/status (eridian.edge_status/v1).
// Both expire, so a lookup that cannot reach an edge stops routing to it,
// and a lookup without controller contact stops answering after the
// service's policy_ttl_seconds, like edges.

// Zone routing limits.
const (
	MaxZoneLookups = 16   // lookup nodes per zone route
	MaxRouteEdges  = 1000 // edges per delivered route (local + fallback)
	MaxNodeRoutes  = 1000 // routes per lookup snapshot
	MaxEdgeHosts   = 64   // edge host names per delivered service
)

// RoutingStrategy picks one edge among those holding a file.
type RoutingStrategy string

const (
	// StrategyLeastUtilization: lowest outbound bytes/s relative to the
	// edge's capacity (default).
	StrategyLeastUtilization RoutingStrategy = "least_utilization"
	// StrategyLeastConnections: fewest requests in flight.
	StrategyLeastConnections RoutingStrategy = "least_connections"
	// StrategyWeightedRoundRobin: smooth weighted round robin, weight
	// proportional to the edge's capacity.
	StrategyWeightedRoundRobin RoutingStrategy = "weighted_round_robin"
	// StrategyConsistentHash: rendezvous hash of the path, so one file
	// keeps going to the same edge while it is available.
	StrategyConsistentHash RoutingStrategy = "consistent_hash"
)

// RoutingStrategies lists the strategies in display order.
var RoutingStrategies = []RoutingStrategy{StrategyLeastUtilization, StrategyLeastConnections,
	StrategyWeightedRoundRobin, StrategyConsistentHash}

// Valid reports whether s is a known strategy.
func (s RoutingStrategy) Valid() bool {
	for _, k := range RoutingStrategies {
		if s == k {
			return true
		}
	}
	return false
}

// ZoneRoute routes one service's requests in one site
// (eridian.zone_route/v1, resource "zone").
type ZoneRoute struct {
	Schema    string `json:"schema"`
	ID        string `json:"id"` // zone_...
	ServiceID string `json:"service_id"`
	SiteID    string `json:"site_id"`
	// Hostname is the zone host name the lookups answer (DNS points it at
	// them), e.g. sfo.cdn.mysite.com.
	Hostname string `json:"hostname"`
	// EdgeDomain is the parent domain of the edge host names clients are
	// redirected to: <edge label>.<edge_domain>, e.g. cdn.mysite.com.
	EdgeDomain string `json:"edge_domain"`
	// LookupNodeIDs answer Hostname (lookup role, same site); two or more
	// avoid a single point of failure.
	LookupNodeIDs []string        `json:"lookup_node_ids"`
	Strategy      RoutingStrategy `json:"strategy"`
	// FallbackSiteID is the one other site used when no local edge can
	// serve a request; empty: local only.
	FallbackSiteID string `json:"fallback_site_id,omitempty"`
	// DNS: the controller keeps the zone's address records through a DNS
	// provider (v41, zone_dns.go); nil: the operator manages DNS.
	DNS      *ZoneDNS `json:"dns,omitempty"`
	Revision uint64   `json:"revision"`
}

// ZoneRouteRequest creates or replaces a zone route
// (eridian.zone_route_request/v1). Host names are normalized to lowercase;
// an empty strategy means least_utilization.
type ZoneRouteRequest struct {
	Schema         string          `json:"schema"`
	ServiceID      string          `json:"service_id"`
	SiteID         string          `json:"site_id"`
	Hostname       string          `json:"hostname"`
	EdgeDomain     string          `json:"edge_domain"`
	LookupNodeIDs  []string        `json:"lookup_node_ids"`
	Strategy       RoutingStrategy `json:"strategy,omitempty"`
	FallbackSiteID string          `json:"fallback_site_id,omitempty"`
	// DNS turns on managed DNS records (v41, zone_dns.go); nil: off.
	DNS *ZoneDNS `json:"dns,omitempty"`
}

// Route builds the normalized route for id at revision rev.
func (r *ZoneRouteRequest) Route(id string, rev uint64) ZoneRoute {
	z := ZoneRoute{Schema: SchemaZoneRoute, ID: id, ServiceID: r.ServiceID, SiteID: r.SiteID,
		Hostname: NormalizeDomain(r.Hostname), EdgeDomain: NormalizeDomain(r.EdgeDomain),
		LookupNodeIDs: append([]string{}, r.LookupNodeIDs...), Strategy: r.Strategy,
		FallbackSiteID: r.FallbackSiteID, Revision: rev}
	if r.DNS != nil {
		d := *r.DNS
		z.DNS = &d
	}
	if z.Strategy == "" {
		z.Strategy = StrategyLeastUtilization
	}
	return z
}

// Validate checks ZoneRoute invariants.
func (z *ZoneRoute) Validate() error {
	if err := CheckSchema(z.Schema, SchemaZoneRoute); err != nil {
		return err
	}
	if err := ValidateID(z.ID, PrefixZone); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(z.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	if err := ValidateID(z.SiteID, PrefixSite); err != nil {
		return err.(*Error).WithField("site_id")
	}
	if err := ValidateDomain(z.Hostname); err != nil {
		return err.(*Error).WithField("hostname")
	}
	if err := ValidateDomain(z.EdgeDomain); err != nil {
		return err.(*Error).WithField("edge_domain")
	}
	if err := validateIDList(z.LookupNodeIDs, PrefixNode, "lookup_node_ids", MaxZoneLookups); err != nil {
		return err
	}
	if !z.Strategy.Valid() {
		return Errorf(CodeInvalidArgument, "unknown strategy %q", z.Strategy).WithField("strategy")
	}
	if err := z.DNS.Validate(); err != nil {
		return err
	}
	if z.FallbackSiteID != "" {
		if err := ValidateID(z.FallbackSiteID, PrefixSite); err != nil {
			return err.(*Error).WithField("fallback_site_id")
		}
		if z.FallbackSiteID == z.SiteID {
			return NewError(CodeInvalidArgument, "fallback site must differ from the route's site").WithField("fallback_site_id")
		}
	}
	if z.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	return nil
}

// Validate checks a ZoneRouteRequest after normalization.
func (r *ZoneRouteRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaZoneRouteRequest); err != nil {
		return err
	}
	z := r.Route(PrefixZone+"_"+strings.Repeat("0", 26), 1)
	if err := z.Validate(); err != nil {
		e := err.(*Error)
		if e.Field == "id" || e.Field == "revision" || e.Field == "schema" {
			return Errorf(CodeInternal, "zone route request normalization: %s", e.Message)
		}
		return e
	}
	return nil
}

// EdgeLabel is the DNS label an edge node is addressed by under a route's
// edge domain: the node name when it is a valid DNS label, else the first
// label of its host name, lowercased. "" when neither qualifies.
func EdgeLabel(n NodeIdentity) string {
	if l := strings.ToLower(n.Name); validLabel(l) {
		return l
	}
	first, _, _ := strings.Cut(n.Hostname, ".")
	if l := strings.ToLower(first); validLabel(l) {
		return l
	}
	return ""
}

// EdgeHost is the host name of edge n under domain ("" when n has no
// usable label).
func EdgeHost(n NodeIdentity, domain string) string {
	l := EdgeLabel(n)
	if l == "" {
		return ""
	}
	return l + "." + domain
}

func validLabel(l string) bool {
	return l != "" && len(l) <= 63 && !strings.Contains(l, ".") && hostnameRe.MatchString(l) && strings.Trim(l, "0123456789") != ""
}

// RouteEdge is one edge a lookup may redirect to.
type RouteEdge struct {
	NodeID string `json:"node_id"`
	SiteID string `json:"site_id"`
	// Host is the edge's host name clients are sent to.
	Host string `json:"host"`
	// Address is the edge's peer listener (replica index, status).
	Address string `json:"address,omitempty"`
	// State is the controller's view: serving, held, draining or
	// maintenance. Only serving edges are selected.
	State TargetState `json:"state"`
	// Internal: the edge serves only clients on private networks (card
	// PD3, exposure internal); lookups never send public clients to it.
	Internal bool `json:"internal,omitempty"`
}

// NodeRoute is a zone route as delivered to one of its lookup nodes in
// ClusterSnapshot.routes, with the service binding and the candidate
// edges of the route's site and fallback site.
type NodeRoute struct {
	RouteID         string          `json:"route_id"`
	Revision        uint64          `json:"revision"`
	Hostname        string          `json:"hostname"`
	SiteID          string          `json:"site_id"`
	FallbackSiteID  string          `json:"fallback_site_id,omitempty"`
	Strategy        RoutingStrategy `json:"strategy"`
	ServiceID       string          `json:"service_id"`
	ServiceRevision uint64          `json:"service_revision"`
	PathPrefix      string          `json:"path_prefix"`
	Listeners       []ListenerKind  `json:"listeners"`
	ShareID         string          `json:"share_id"`
	// Proxy: the service has a proxy origin (card PG4). There is no replica
	// index to consult: every serving, healthy edge of the route can answer
	// any path (it fetches from the origin or its cache). ShareID is empty.
	Proxy         bool   `json:"proxy,omitempty"`
	OriginPath    string `json:"origin_path,omitempty"`
	IndexDocument string `json:"index_document,omitempty"`
	// Exclusions are the origin share's exclusion patterns; lookups answer
	// 404 for excluded paths like edges do.
	Exclusions       []string         `json:"exclusions,omitempty"`
	PolicyTTLSeconds int              `json:"policy_ttl_seconds"`
	Suspended        SuspensionReason `json:"suspended,omitempty"`
	Edges            []RouteEdge      `json:"edges"`
	// CertificateID is the route service's tls.certificate_id when the
	// service binds https (card 13b): the lookup's HTTPS listener presents
	// it for the zone hostname when it covers that name; the certificate
	// itself arrives in ClusterSnapshot.certificates. Empty: the lookup's
	// local lookup.certificates files only.
	CertificateID string `json:"certificate_id,omitempty"`
}

func (r *NodeRoute) validate() error {
	if err := ValidateID(r.RouteID, PrefixZone); err != nil {
		return err.(*Error).WithField("route_id")
	}
	if r.Revision == 0 || r.ServiceRevision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	if err := ValidateDomain(r.Hostname); err != nil {
		return err.(*Error).WithField("hostname")
	}
	if err := ValidateID(r.SiteID, PrefixSite); err != nil {
		return err.(*Error).WithField("site_id")
	}
	if r.FallbackSiteID != "" {
		if err := ValidateID(r.FallbackSiteID, PrefixSite); err != nil || r.FallbackSiteID == r.SiteID {
			return NewError(CodeInvalidArgument, "invalid fallback site").WithField("fallback_site_id")
		}
	}
	if !r.Strategy.Valid() {
		return Errorf(CodeInvalidArgument, "unknown strategy %q", r.Strategy).WithField("strategy")
	}
	if err := ValidateID(r.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	if r.Suspended != "" && !r.Suspended.Valid() {
		return Errorf(CodeInvalidArgument, "unknown suspension %q", r.Suspended).WithField("suspended")
	}
	// The binding shares the service's rules; the name is not delivered.
	// Share routes point at share replicas; proxy routes (card PG4) carry
	// no share and route by edge state and health only.
	if r.Proxy && (r.ShareID != "" || r.OriginPath != "" || len(r.Exclusions) > 0) {
		return NewError(CodeInvalidArgument, "a proxy route has no share, origin path or exclusions").WithField("share_id")
	}
	if err := validateBinding("route", []string{r.Hostname}, r.PathPrefix, r.Listeners, r.ShareID, r.OriginPath, r.IndexDocument, r.PolicyTTLSeconds, r.Proxy); err != nil {
		return err
	}
	if _, err := CompileExclusions(r.Exclusions); err != nil {
		return Errorf(CodeInvalidArgument, "invalid exclusions: %v", err).WithField("exclusions")
	}
	if r.CertificateID != "" {
		if err := ValidateID(r.CertificateID, PrefixCertificate); err != nil {
			return err.(*Error).WithField("certificate_id")
		}
	}
	if len(r.Edges) > MaxRouteEdges {
		return Errorf(CodeInvalidArgument, "at most %d edges", MaxRouteEdges).WithField("edges")
	}
	seen := map[string]bool{}
	for i, e := range r.Edges {
		f := fmt.Sprintf("edges[%d]", i)
		if err := ValidateID(e.NodeID, PrefixNode); err != nil || seen[e.NodeID] {
			return NewError(CodeInvalidArgument, "invalid or duplicate node").WithField(f + ".node_id")
		}
		seen[e.NodeID] = true
		if e.SiteID != r.SiteID && (r.FallbackSiteID == "" || e.SiteID != r.FallbackSiteID) {
			return NewError(CodeInvalidArgument, "edge is outside the route's site and fallback site").WithField(f + ".site_id")
		}
		if err := ValidateDomain(e.Host); err != nil || e.Host == r.Hostname {
			return NewError(CodeInvalidArgument, "invalid edge host").WithField(f + ".host")
		}
		if e.Address != "" {
			if err := ValidatePeerAddress(e.Address, false); err != nil {
				return err.(*Error).WithField(f + ".address")
			}
		}
		switch e.State {
		case TargetServing, TargetHeld, TargetDraining, TargetMaintenance:
		default:
			return Errorf(CodeInvalidArgument, "unknown edge state %q", e.State).WithField(f + ".state")
		}
	}
	return nil
}

func validateNodeRoutes(routes []NodeRoute) error {
	if len(routes) > MaxNodeRoutes {
		return Errorf(CodeInvalidArgument, "at most %d routes", MaxNodeRoutes).WithField("routes")
	}
	seen := map[string]bool{}
	for i := range routes {
		f := fmt.Sprintf("routes[%d]", i)
		if err := routes[i].validate(); err != nil {
			e := err.(*Error)
			return e.WithField(f + "." + e.Field)
		}
		if seen[routes[i].RouteID] {
			return NewError(CodeInvalidArgument, "duplicate route").WithField(f + ".route_id")
		}
		seen[routes[i].RouteID] = true
	}
	return nil
}

// EdgeStatus is an edge's live state for its lookups
// (eridian.edge_status/v1, GET /peer/v1/routing/status on the edge's peer
// listener). Services lists only the services the calling lookup routes.
type EdgeStatus struct {
	Schema string    `json:"schema"`
	NodeID string    `json:"node_id"`
	Time   time.Time `json:"time"`
	// InFlight counts published-content requests being served.
	InFlight int64 `json:"in_flight"`
	// BytesPerSecond is the recent outbound content rate.
	BytesPerSecond int64 `json:"bytes_per_second"`
	// CapacityBytesPerSecond is the configured outbound capacity
	// (edge.capacity_bytes_per_second).
	CapacityBytesPerSecond int64               `json:"capacity_bytes_per_second"`
	Services               []EdgeServiceStatus `json:"services"`
}

// EdgeServiceStatus says whether the edge serves one service right now.
type EdgeServiceStatus struct {
	ServiceID string `json:"service_id"`
	Serving   bool   `json:"serving"`
	// Reason explains a service that is not served.
	Reason string `json:"reason,omitempty"`
}

// Validate checks EdgeStatus invariants.
func (s *EdgeStatus) Validate() error {
	if err := CheckSchema(s.Schema, SchemaEdgeStatus); err != nil {
		return err
	}
	if err := ValidateID(s.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if s.InFlight < 0 || s.BytesPerSecond < 0 || s.CapacityBytesPerSecond < 1 {
		return NewError(CodeInvalidArgument, "in_flight and bytes_per_second must not be negative, capacity must be positive").WithField("capacity_bytes_per_second")
	}
	if len(s.Services) > MaxNodeRoutes {
		return Errorf(CodeInvalidArgument, "at most %d services", MaxNodeRoutes).WithField("services")
	}
	for i, sv := range s.Services {
		if err := ValidateID(sv.ServiceID, PrefixService); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("services[%d].service_id", i))
		}
		if !validText(sv.Reason, maxMessageLen) {
			return NewError(CodeInvalidArgument, "reason too long or not printable").WithField(fmt.Sprintf("services[%d].reason", i))
		}
	}
	return nil
}

func validateEdgeHosts(svc *NodeService) error {
	if len(svc.EdgeHosts) > MaxEdgeHosts {
		return Errorf(CodeInvalidArgument, "at most %d edge hosts", MaxEdgeHosts).WithField("edge_hosts")
	}
	for i, h := range svc.EdgeHosts {
		if err := ValidateDomain(h); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("edge_hosts[%d]", i))
		}
	}
	return validateIDList(svc.LookupNodeIDs, PrefixNode, "lookup_node_ids", MaxZoneLookups*MaxEdgeHosts)
}

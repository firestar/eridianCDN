package v1

import (
	"fmt"
	"net"
	"strings"
)

// Published services (card 11). A service (eridian.service/v1, resource
// "service") is the only way content leaves Eridian: it binds domains, a
// path prefix and listeners to one share folder (optionally a subfolder)
// and places that binding on target nodes — the union of sites, groups and
// node IDs minus excluded nodes. Only nodes with the edge role and a
// membership of the share serve it; nodes whose delivery is held or
// draining, or in maintenance, do not serve. Shares and memberships alone
// never publish anything.
//
// The binding reaches each target node in its ClusterSnapshot
// (NodeService). Edges serve it only while their last controller contact
// is younger than policy_ttl_seconds, so an unpublished or changed service
// stops being served within that bound even on a partitioned edge.

// Service limits.
const (
	MaxServiceDomains   = 32
	MaxServiceSelectors = 64   // sites, groups
	MaxServiceNodes     = 1000 // node IDs, excluded node IDs
	MaxPathPrefixLen    = 1024
	// MinPolicyTTL, MaxPolicyTTL and DefaultPolicyTTL bound how long an edge
	// keeps serving without controller contact (seconds).
	MinPolicyTTL     = 60
	MaxPolicyTTL     = 7 * 24 * 3600
	DefaultPolicyTTL = 3600
)

// ListenerKind is an edge listener a service is served on.
type ListenerKind string

const (
	ListenerHTTP  ListenerKind = "http"  // edge.listen
	ListenerHTTPS ListenerKind = "https" // edge.tls_listen
)

// Valid reports whether k is a known listener kind.
func (k ListenerKind) Valid() bool { return k == ListenerHTTP || k == ListenerHTTPS }

// ServiceOrigin is where a service's content comes from: a share folder
// (kind share, the default) or proxy endpoints (kind proxy, card 26; see
// origin.go).
type ServiceOrigin struct {
	// Kind is share (or empty) or proxy.
	Kind    OriginKind `json:"kind,omitempty"`
	ShareID string     `json:"share_id,omitempty"`
	// Path is a share-relative subfolder (canonical, see ValidatePath);
	// empty serves the whole share. Nothing outside it is reachable.
	Path string `json:"path,omitempty"`
	// Endpoints are the proxy origins in preference order; later ones are
	// fallbacks.
	Endpoints []OriginEndpoint `json:"endpoints,omitempty"`
	// HealthCheck configures endpoint probes (nil: passive checks with
	// default thresholds).
	HealthCheck *OriginHealthCheck `json:"health_check,omitempty"`
}

// ServiceTargets selects the nodes a service is placed on: every node in
// any listed site or group, plus listed nodes, minus excluded nodes.
type ServiceTargets struct {
	SiteIDs        []string `json:"site_ids,omitempty"`
	GroupIDs       []string `json:"group_ids,omitempty"`
	NodeIDs        []string `json:"node_ids,omitempty"`
	ExcludeNodeIDs []string `json:"exclude_node_ids,omitempty"`
}

// Service is a published binding (eridian.service/v1, resource "service").
type Service struct {
	Schema      string `json:"schema"`
	ID          string `json:"id"` // svc_...
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Domains are lowercase host names matched against the request Host
	// (no port, no wildcards).
	Domains []string `json:"domains"`
	// PathPrefix starts and ends with '/'; the rest of the request path is
	// resolved inside the origin folder.
	PathPrefix string         `json:"path_prefix"`
	Listeners  []ListenerKind `json:"listeners"`
	Origin     ServiceOrigin  `json:"origin"`
	Targets    ServiceTargets `json:"targets"`
	// IndexDocument is served for directory requests (e.g. "index.html");
	// empty: directories are 404. Listings are never generated.
	IndexDocument    string `json:"index_document,omitempty"`
	PolicyTTLSeconds int    `json:"policy_ttl_seconds"`
	// CustomerID is the owning customer (card 19); empty: unowned. The
	// service's domains follow its ownership.
	CustomerID string `json:"customer_id,omitempty"`
	// Cache is the edge cache policy of a proxy service (nil: not cached).
	Cache *CachePolicy `json:"cache,omitempty"`
	// TLS are the HTTPS options (card 27; nil: edge-local certificates,
	// HTTP/1.1 only, no redirect).
	TLS      *ServiceTLS `json:"tls,omitempty"`
	Revision uint64      `json:"revision"`
	// Delivery is the delivery mode (contract v51, site_delivery.go; nil:
	// files, the behaviour of v50).
	Delivery *ServiceDelivery `json:"delivery,omitempty"`
	// EdgeFeatures are the edge feature settings (contract v47).
	EdgeFeatures
}

// ServiceRequest creates or replaces a service (eridian.service_request/v1).
// Domains are normalized to lowercase without a trailing dot; an empty
// path_prefix means "/"; policy_ttl_seconds 0 means DefaultPolicyTTL.
type ServiceRequest struct {
	Schema           string         `json:"schema"`
	Name             string         `json:"name"`
	Description      string         `json:"description,omitempty"`
	Domains          []string       `json:"domains"`
	PathPrefix       string         `json:"path_prefix,omitempty"`
	Listeners        []ListenerKind `json:"listeners"`
	Origin           ServiceOrigin  `json:"origin"`
	Targets          ServiceTargets `json:"targets"`
	IndexDocument    string         `json:"index_document,omitempty"`
	PolicyTTLSeconds int            `json:"policy_ttl_seconds,omitempty"`
	CustomerID       string         `json:"customer_id,omitempty"`
	Cache            *CachePolicy   `json:"cache,omitempty"`
	TLS              *ServiceTLS    `json:"tls,omitempty"`
	// Delivery: files (nil) or site (contract v51).
	Delivery *ServiceDelivery `json:"delivery,omitempty"`
	EdgeFeatures
}

// Service builds the normalized service for id at revision rev.
func (r *ServiceRequest) Service(id string, rev uint64) Service {
	s := Service{Schema: SchemaService, ID: id, Name: r.Name, Description: r.Description,
		PathPrefix: r.PathPrefix, Listeners: append([]ListenerKind(nil), r.Listeners...), Origin: r.Origin,
		Targets: r.Targets, IndexDocument: r.IndexDocument, PolicyTTLSeconds: r.PolicyTTLSeconds, CustomerID: r.CustomerID, Revision: rev}
	s.Origin, s.Cache, s.EdgeFeatures = normalizeOrigin(r.Origin), normalizeCache(r.Cache), r.EdgeFeatures.normalized()
	s.Delivery = normalizeDelivery(r.Delivery)
	if r.TLS != nil && *r.TLS != (ServiceTLS{}) {
		t := *r.TLS
		s.TLS = &t
	}
	for _, d := range r.Domains {
		s.Domains = append(s.Domains, NormalizeDomain(d))
	}
	if s.PathPrefix == "" {
		s.PathPrefix = "/"
	}
	if s.PolicyTTLSeconds == 0 {
		s.PolicyTTLSeconds = DefaultPolicyTTL
	}
	return s
}

// Target states explain why a node in or near a service's selection does
// or does not serve it.
type TargetState string

const (
	TargetServing     TargetState = "serving"      // edge with an accepted share folder, delivery active
	TargetExcluded    TargetState = "excluded"     // selected, then excluded
	TargetNotEdge     TargetState = "not_edge"     // node has no edge role
	TargetNotApproved TargetState = "not_approved" // pending, revoked or decommissioned
	TargetNoMember    TargetState = "no_member"    // node holds no membership of the origin share
	TargetHeld        TargetState = "held"         // delivery held
	TargetDraining    TargetState = "draining"     // delivery draining
	TargetMaintenance TargetState = "maintenance"  // in maintenance
	// TargetFolderUnavailable: the node rejected or lost the share folder
	// (or has not reported on it yet).
	TargetFolderUnavailable TargetState = "folder_unavailable"
	// TargetUnsupported: the server runs a version without a protecting
	// feature the service needs (contract v47), so it does not get it.
	TargetUnsupported TargetState = "unsupported"
)

// ServiceTarget is one selected or excluded node of a service.
type ServiceTarget struct {
	NodeID string      `json:"node_id"`
	Name   string      `json:"name"`
	State  TargetState `json:"state"`
	// Delivered: the binding is in the node's snapshot (approved edge
	// member, not excluded), whether or not it serves right now.
	Delivered bool `json:"delivered"`
	// Path is the node-local share folder (members only).
	Path string `json:"path,omitempty"`
	// Missing are the features an unsupported server lacks and Message says
	// what to do about it (contract v47).
	Missing []EdgeFeature `json:"missing,omitempty"`
	Message string        `json:"message,omitempty"`
}

// ServiceResolution lists where a service is placed
// (eridian.service_resolution/v1), in node ID order.
type ServiceResolution struct {
	Schema    string          `json:"schema"`
	ServiceID string          `json:"service_id"`
	Revision  uint64          `json:"revision"`
	Targets   []ServiceTarget `json:"targets"`
	Serving   int             `json:"serving"`
	// Suspended: the owning customer is suspended; delivered targets
	// refuse requests (serving counts nodes that would serve otherwise).
	Suspended SuspensionReason `json:"suspended,omitempty"`
	// Rate is the service's live request rate and egress (v25 console);
	// nil when no edge reported usage in the window.
	Rate *ServiceRate `json:"rate,omitempty"`
}

// NodeService is a service as delivered to one target edge in its
// of ShareID (snapshot shares).
type NodeService struct {
	ServiceID        string         `json:"service_id"`
	Name             string         `json:"name"`
	Revision         uint64         `json:"revision"`
	Domains          []string       `json:"domains"`
	PathPrefix       string         `json:"path_prefix"`
	Listeners        []ListenerKind `json:"listeners"`
	ShareID          string         `json:"share_id"`
	OriginPath       string         `json:"origin_path,omitempty"`
	IndexDocument    string         `json:"index_document,omitempty"`
	PolicyTTLSeconds int            `json:"policy_ttl_seconds"`
	// CustomerID is the owning customer (card 19).
	CustomerID string `json:"customer_id,omitempty"`
	// Suspended is set while the owning customer is suspended: edges and
	// lookups refuse the service's requests (403) but keep the binding, so
	// resuming needs no new placement.
	Suspended SuspensionReason `json:"suspended,omitempty"`
	// EdgeHosts are this edge's own host names under the edge domains of
	// the zone routes that may send clients here (card 13): the edge
	// accepts them like Domains. Lookups redirect only to listed hosts.
	EdgeHosts []string `json:"edge_hosts,omitempty"`
	// LookupNodeIDs are the lookups routing to this edge for the service;
	// only they may read its replica index and status (card 13).
	LookupNodeIDs []string `json:"lookup_node_ids,omitempty"`
	// Proxy origins (card 26): OriginKind proxy has no ShareID; the edge
	// fetches from Endpoints (in order, healthy first) and caches by Cache.
	OriginKind  OriginKind         `json:"origin_kind,omitempty"`
	Endpoints   []OriginEndpoint   `json:"endpoints,omitempty"`
	HealthCheck *OriginHealthCheck `json:"health_check,omitempty"`
	Cache       *CachePolicy       `json:"cache,omitempty"`
	// PurgeSeq is the service's latest purge; Purges the retained ones
	// (above PurgeFloor). Entries stored at a sequence below PurgeFloor
	// are invalid.
	PurgeSeq   uint64      `json:"purge_seq,omitempty"`
	PurgeFloor uint64      `json:"purge_floor,omitempty"`
	Purges     []NodePurge `json:"purges,omitempty"`
	// TLS are the service's HTTPS options (card 27); the certificate, when
	// set and issued, is in the snapshot's certificates.
	TLS *ServiceTLS `json:"tls,omitempty"`
	// CacheSyncPeers are the service's other delivering edges with a peer
	// listener this edge announces its fills to and accepts announcements
	// from (v42 cache sync; only with cache.sync.mode push): one per other
	// site first, then the rest.
	CacheSyncPeers []CacheSyncPeer `json:"cache_sync_peers,omitempty"`
	// CacheShare is this edge's membership of the share cache.share names
	// (v43 cache to share); absent when the edge is not a member.
	CacheShare *NodeCacheShare `json:"cache_share,omitempty"`
	// Requires lists the protecting features the service needs (contract
	// v47). An edge that does not know one of them refuses the service.
	Requires []EdgeFeature `json:"requires,omitempty"`
	// GuardedPrefixes are paths below PathPrefix that belong to protected
	// services on one of the domains: the edge refuses them here, also when
	// it does not serve the protected service itself.
	GuardedPrefixes []string `json:"guarded_prefixes,omitempty"`
	// Delivery is the service's delivery mode (contract v51). Edges do not
	// check it with the snapshot: one they cannot serve refuses only this
	// service (Needs).
	Delivery *ServiceDelivery `json:"delivery,omitempty"`
	EdgeFeatures
}

// ---- validation ----

// NormalizeDomain lowercases d and drops one trailing dot.
func NormalizeDomain(d string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
}

// ValidateDomain checks a normalized service domain: a lowercase DNS host
// name (not an IP address, no wildcard, no port).
func ValidateDomain(d string) error {
	if d == "" || len(d) > 253 || d != NormalizeDomain(d) || !hostnameRe.MatchString(d) || net.ParseIP(d) != nil {
		return Errorf(CodeInvalidArgument, "invalid domain %q: want a lowercase host name such as cdn.example.com", d)
	}
	if strings.Trim(d, "0123456789.") == "" {
		return Errorf(CodeInvalidArgument, "invalid domain %q: numeric host names are not allowed", d)
	}
	return nil
}

// ValidatePathPrefix checks a path prefix: "/" or "/<canonical path>/".
func ValidatePathPrefix(p string) error {
	if p == "/" {
		return nil
	}
	if len(p) > MaxPathPrefixLen || len(p) < 3 || p[0] != '/' || p[len(p)-1] != '/' {
		return Errorf(CodeInvalidArgument, "path_prefix %q must be \"/\" or start and end with \"/\"", p)
	}
	if err := ValidatePath(p[1 : len(p)-1]); err != nil {
		return Errorf(CodeInvalidArgument, "path_prefix %q: %s", p, err.(*Error).Message)
	}
	return nil
}

func validateIDList(ids []string, prefix, field string, max int) error {
	if len(ids) > max {
		return Errorf(CodeInvalidArgument, "at most %d entries", max).WithField(field)
	}
	seen := map[string]bool{}
	for i, id := range ids {
		f := fmt.Sprintf("%s[%d]", field, i)
		if err := ValidateID(id, prefix); err != nil {
			return err.(*Error).WithField(f)
		}
		if seen[id] {
			return Errorf(CodeInvalidArgument, "duplicate %s", id).WithField(f)
		}
		seen[id] = true
	}
	return nil
}

// Validate checks ServiceTargets invariants.
func (t *ServiceTargets) Validate() error {
	if err := validateIDList(t.SiteIDs, PrefixSite, "targets.site_ids", MaxServiceSelectors); err != nil {
		return err
	}
	if err := validateIDList(t.GroupIDs, PrefixGroup, "targets.group_ids", MaxServiceSelectors); err != nil {
		return err
	}
	if err := validateIDList(t.NodeIDs, PrefixNode, "targets.node_ids", MaxServiceNodes); err != nil {
		return err
	}
	return validateIDList(t.ExcludeNodeIDs, PrefixNode, "targets.exclude_node_ids", MaxServiceNodes)
}

// validateBinding checks the fields shared by Service and NodeService.
func validateBinding(name string, domains []string, prefix string, listeners []ListenerKind, shareID, origin, index string, ttl int, proxy bool) error {
	if err := validateShareName(name); err != nil {
		return err
	}
	if len(domains) == 0 || len(domains) > MaxServiceDomains {
		return Errorf(CodeInvalidArgument, "1-%d domains required", MaxServiceDomains).WithField("domains")
	}
	seen := map[string]bool{}
	for i, d := range domains {
		f := fmt.Sprintf("domains[%d]", i)
		if err := ValidateDomain(d); err != nil {
			return err.(*Error).WithField(f)
		}
		if seen[d] {
			return Errorf(CodeInvalidArgument, "duplicate domain %q", d).WithField(f)
		}
		seen[d] = true
	}
	if err := ValidatePathPrefix(prefix); err != nil {
		return err.(*Error).WithField("path_prefix")
	}
	if len(listeners) == 0 || len(listeners) > 2 {
		return NewError(CodeInvalidArgument, "listeners must list http and/or https").WithField("listeners")
	}
	seenL := map[ListenerKind]bool{}
	for i, l := range listeners {
		if !l.Valid() || seenL[l] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate listener %q", l).WithField(fmt.Sprintf("listeners[%d]", i))
		}
		seenL[l] = true
	}
	if !proxy {
		if err := ValidateID(shareID, PrefixShare); err != nil {
			return err.(*Error).WithField("origin.share_id")
		}
	}
	if origin != "" {
		if err := ValidatePath(origin); err != nil {
			return err.(*Error).WithField("origin.path")
		}
	}
	if index != "" {
		if err := ValidatePath(index); err != nil || strings.Contains(index, "/") {
			return Errorf(CodeInvalidArgument, "index_document %q must be a single file name", index).WithField("index_document")
		}
	}
	if ttl < MinPolicyTTL || ttl > MaxPolicyTTL {
		return Errorf(CodeInvalidArgument, "policy_ttl_seconds must be %d-%d", MinPolicyTTL, MaxPolicyTTL).WithField("policy_ttl_seconds")
	}
	return nil
}

// Validate checks Service invariants.
func (s *Service) Validate() error {
	if err := CheckSchema(s.Schema, SchemaService); err != nil {
		return err
	}
	if err := ValidateID(s.ID, PrefixService); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := validateOrigin(&s.Origin); err != nil {
		return err
	}
	if err := validateBinding(s.Name, s.Domains, s.PathPrefix, s.Listeners, s.Origin.ShareID, s.Origin.Path, s.IndexDocument, s.PolicyTTLSeconds, s.Origin.IsProxy()); err != nil {
		return err
	}
	if s.Cache != nil {
		if !s.Origin.IsProxy() {
			return NewError(CodeInvalidArgument, "cache applies to proxy origins only").WithField("cache")
		}
		if err := s.Cache.Validate(); err != nil {
			return err
		}
	}
	if err := s.TLS.validate(s.Listeners); err != nil {
		return err
	}
	if err := s.validateDelivery(); err != nil {
		return err
	}
	if err := s.ValidateFeatures(s.PathPrefix, s.Listeners, s.Origin.IsProxy(), s.Cache); err != nil {
		return err
	}
	if err := validateShareText(s.Description, ""); err != nil {
		return err
	}
	if err := s.Targets.Validate(); err != nil {
		return err
	}
	if s.CustomerID != "" {
		if err := ValidateID(s.CustomerID, PrefixCustomer); err != nil {
			return err.(*Error).WithField("customer_id")
		}
	}
	if s.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	return nil
}

// Validate checks a ServiceRequest after normalization.
func (r *ServiceRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaServiceRequest); err != nil {
		return err
	}
	s := r.Service(fixedValidServiceID, 1)
	if err := s.Validate(); err != nil {
		e := err.(*Error)
		if e.Field == "id" || e.Field == "revision" || e.Field == "schema" {
			return Errorf(CodeInternal, "service request normalization: %s", e.Message)
		}
		return e
	}
	return nil
}

// fixedValidServiceID stands in for the not-yet-assigned ID while a
// request is validated.
var fixedValidServiceID = PrefixService + "_" + strings.Repeat("0", 26)

// Binds reports whether s is served for listener l.
func (s *NodeService) Binds(l ListenerKind) bool {
	for _, x := range s.Listeners {
		if x == l {
			return true
		}
	}
	return false
}

func (s *NodeService) validate() error {
	if s.CustomerID != "" {
		if err := ValidateID(s.CustomerID, PrefixCustomer); err != nil {
			return err.(*Error).WithField("customer_id")
		}
	}
	if s.Suspended != "" && !s.Suspended.Valid() {
		return Errorf(CodeInvalidArgument, "unknown suspension %q", s.Suspended).WithField("suspended")
	}
	if s.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	if err := ValidateID(s.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	if err := validateBinding(s.Name, s.Domains, s.PathPrefix, s.Listeners, s.ShareID, s.OriginPath, s.IndexDocument, s.PolicyTTLSeconds, s.OriginKind == OriginProxy); err != nil {
		return err
	}
	if err := validateNodeProxy(s); err != nil {
		return err
	}
	if err := validateCacheSyncPeers(s); err != nil {
		return err
	}
	if err := validateNodeCacheShare(s); err != nil {
		return err
	}
	if err := s.TLS.validate(s.Listeners); err != nil {
		return err
	}
	if err := validateEdgeDelivery(s); err != nil {
		return err
	}
	return validateEdgeHosts(s)
}

func validateNodeServices(svcs []NodeService, shares []NodeShare) error {
	have := map[string]bool{}
	for _, sh := range shares {
		have[sh.ShareID] = true
	}
	seen := map[string]bool{}
	for i := range svcs {
		f := fmt.Sprintf("services[%d]", i)
		if err := svcs[i].validate(); err != nil {
			e := err.(*Error)
			return e.WithField(f + "." + e.Field)
		}
		if seen[svcs[i].ServiceID] {
			return NewError(CodeInvalidArgument, "duplicate service").WithField(f + ".service_id")
		}
		seen[svcs[i].ServiceID] = true
		if svcs[i].OriginKind != OriginProxy && !have[svcs[i].ShareID] {
			return NewError(CodeInvalidArgument, "service origin share is not a membership of this node").WithField(f + ".share_id")
		}
	}
	return nil
}

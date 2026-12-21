package v1

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Route tests (card 17). An operator tests a zone URL from the console:
// the controller sends one GET or HEAD to a lookup node's zone listener
// with a short-lived trace token (TraceHeader), the lookup answers as it
// would for any client and adds its decision (eridian.route_trace/v1:
// matched route, every candidate edge with the reason it was rejected,
// the selected node), and the controller follows the redirect to the
// selected edge's own listener. The result (eridian.route_test/v1) shows
// both hops. Only these diagnostic requests pass the controller, and edge
// bodies are read at most MaxRouteTestBody bytes; client content traffic
// never does.
//
// Nodes report the addresses of their client-facing listeners in
// heartbeats (Heartbeat.Listeners -> NodeIdentity.Listeners), so the
// controller can reach them without DNS for zone or edge host names.

// TraceHeader carries a route trace token on a request to a lookup. The
// token is signed by the cluster CA (lookups verify it against their
// pinned CA), names the request's host and path and expires after
// MaxTraceTokenTTL; requests without a valid token are answered normally
// and get no trace.
const TraceHeader = "Eridian-Trace"

// Route test limits.
const (
	MaxRouteTestPath = 2048
	MaxRouteTestBody = 1 << 20 // edge body bytes read and hashed
	MaxRouteTestPrev = 1024    // preview bytes of a textual body
	MaxTraceTokenTTL = 2 * time.Minute
	MaxNodeListeners = 8
)

// NodeListenerKind names a client-facing listener of a node.
type NodeListenerKind string

const (
	NodeListenerLookupHTTP NodeListenerKind = "lookup_http" // lookup.listen
	NodeListenerEdgeHTTP   NodeListenerKind = "edge_http"   // edge.listen
	NodeListenerEdgeHTTPS  NodeListenerKind = "edge_https"  // edge.tls_listen
)

// Valid reports whether k is a known listener kind.
func (k NodeListenerKind) Valid() bool {
	return k == NodeListenerLookupHTTP || k == NodeListenerEdgeHTTP || k == NodeListenerEdgeHTTPS
}

// NodeListener is the address ("host:port") of one listener. In
// heartbeats a bare ":port" asks the controller to use the address the
// node connected from.
type NodeListener struct {
	Kind    NodeListenerKind `json:"kind"`
	Address string           `json:"address"`
}

// ListenerAddress returns the address of listener kind in ls ("" when
// absent).
func ListenerAddress(ls []NodeListener, kind NodeListenerKind) string {
	for _, l := range ls {
		if l.Kind == kind {
			return l.Address
		}
	}
	return ""
}

func validateListeners(ls []NodeListener, field string, allowEmptyHost bool) error {
	if len(ls) > MaxNodeListeners {
		return Errorf(CodeInvalidArgument, "at most %d listeners", MaxNodeListeners).WithField(field)
	}
	seen := map[NodeListenerKind]bool{}
	for i, l := range ls {
		f := fmt.Sprintf("%s[%d]", field, i)
		if !l.Kind.Valid() || seen[l.Kind] {
			return Errorf(CodeInvalidArgument, "unknown or duplicate listener kind %q", l.Kind).WithField(f + ".kind")
		}
		seen[l.Kind] = true
		if err := ValidatePeerAddress(l.Address, allowEmptyHost); err != nil {
			return err.(*Error).WithField(f + ".address")
		}
	}
	return nil
}

// RejectReason explains why a lookup did not select a candidate edge.
type RejectReason string

const (
	RejectHeld        RejectReason = "held"        // delivery held (controller view)
	RejectDraining    RejectReason = "draining"    // delivery draining
	RejectMaintenance RejectReason = "maintenance" // in maintenance
	// RejectIndexUnknown: the lookup has no replica index of the edge's
	// share yet; RejectIndexExpired: its index is older than the index TTL.
	RejectIndexUnknown RejectReason = "index_unknown"
	RejectIndexExpired RejectReason = "index_expired"
	// RejectFileNotHeld: the edge's fresh index does not list the file.
	RejectFileNotHeld RejectReason = "file_not_held"
	// RejectHealthUnknown / RejectHealthExpired: no recent edge status.
	RejectHealthUnknown RejectReason = "health_unknown"
	RejectHealthExpired RejectReason = "health_expired"
	// RejectProbeFailed: the edge's latest status probe failed while its
	// last good status is still within the health TTL. Such an edge is
	// passed over while another edge is eligible; with no alternative it is
	// still used until its health expires.
	RejectProbeFailed RejectReason = "probe_failed"
	// RejectNotServing: the edge reports it does not serve the service.
	RejectNotServing RejectReason = "not_serving"
	// RejectLoop: the edge's host is a zone hostname (would loop).
	RejectLoop RejectReason = "loop"
	// RejectFallbackNotNeeded: a local edge was selected, so the fallback
	// site was not consulted.
	RejectFallbackNotNeeded RejectReason = "fallback_not_needed"
	// RejectNoPath: the lookup cannot reach the edge in either direction
	// (card PD3); it neither probes it nor counts it as failed.
	RejectNoPath RejectReason = "no_path"
	// RejectInternalOnly: the edge is internal and the client is on a
	// public network (card PD3).
	RejectInternalOnly RejectReason = "internal_only"
)

// RouteCandidate is one edge a lookup considered.
type RouteCandidate struct {
	NodeID string `json:"node_id"`
	SiteID string `json:"site_id"`
	Host   string `json:"host"`
	// Fallback: the edge is in the route's fallback site.
	Fallback bool        `json:"fallback,omitempty"`
	State    TargetState `json:"state"`
	// HoldsFile: the lookup's replica index (fresh or not) lists the file.
	HoldsFile bool `json:"holds_file"`
	// IndexAgeMS / HealthAgeMS: age of the lookup's replica index of this
	// edge and of its last status probe (-1: never).
	IndexAgeMS  int64 `json:"index_age_ms"`
	HealthAgeMS int64 `json:"health_age_ms"`
	// Eligible: the edge passed every check and took part in the
	// strategy's choice.
	Eligible bool `json:"eligible"`
	Selected bool `json:"selected,omitempty"`
	// Reason explains an ineligible edge; Detail adds the edge's own words
	// (not_serving).
	Reason RejectReason `json:"reason,omitempty"`
	Detail string       `json:"detail,omitempty"`
	// Load as last probed (eligible or probed edges).
	InFlight               int64 `json:"in_flight,omitempty"`
	BytesPerSecond         int64 `json:"bytes_per_second,omitempty"`
	CapacityBytesPerSecond int64 `json:"capacity_bytes_per_second,omitempty"`
	// Simulated: the reason comes from the request's failure simulation,
	// not from the edge's real state.
	Simulated bool `json:"simulated,omitempty"`
}

// RouteTrace is a lookup's account of one request
// (eridian.route_trace/v1), returned as the response body instead of the
// normal one when the request carries a valid trace token. Status,
// Message and Location are what any client gets.
type RouteTrace struct {
	Schema           string    `json:"schema"`
	LookupNodeID     string    `json:"lookup_node_id"`
	Time             time.Time `json:"time"`
	Host             string    `json:"host"`
	Path             string    `json:"path"`
	SnapshotRevision uint64    `json:"snapshot_revision"`
	// Route fields are empty when no route matched.
	RouteID       string          `json:"route_id,omitempty"`
	RouteRevision uint64          `json:"route_revision,omitempty"`
	ServiceID     string          `json:"service_id,omitempty"`
	ShareID       string          `json:"share_id,omitempty"`
	Strategy      RoutingStrategy `json:"strategy,omitempty"`
	// Key is the share-relative file the request resolved to.
	Key      string `json:"key,omitempty"`
	Status   int    `json:"status"`
	Message  string `json:"message,omitempty"`
	Location string `json:"location,omitempty"`
	// SelectedNodeID is the edge the client is redirected to.
	SelectedNodeID string           `json:"selected_node_id,omitempty"`
	Fallback       bool             `json:"fallback,omitempty"`
	Candidates     []RouteCandidate `json:"candidates"`
	// Simulated: the lookup applied the request's failure simulation (a
	// lookup that does not know simulations leaves it false).
	Simulated bool `json:"simulated,omitempty"`
	// SimVersion is the simulation claim version the lookup applied
	// (RouteSimVersion; 0: a card-29 lookup that knows single scenarios
	// only). Combined simulations need RouteSimVersion.
	SimVersion int `json:"sim_version,omitempty"`
	// ClientNetwork is the network the lookup classified the client as
	// (public or internal; card PD3 gap, contract v41). A lookup that
	// predates client_network claims leaves it empty.
	ClientNetwork ClientNetwork `json:"client_network,omitempty"`
	// Geo is a global zone's site decision (contract v44): the client's
	// location, the candidate sites by distance and why.
	Geo *GeoTrace `json:"geo,omitempty"`
}

// Route file listings (card 29): the console offers the files a zone can
// serve, read from a lookup's replica index (the controller holds no file
// lists). GET /api/v1/zones/{id}/files?dir=/prefix/sub/ asks one lookup
// with a signed listing token; the lookup answers eridian.route_files/v1.
const (
	SchemaRouteFiles = "eridian.route_files/v1"
	// MaxRouteFiles bounds one listing.
	MaxRouteFiles = 500
)

// RouteFile is one entry of a route listing.
type RouteFile struct {
	// Path is the request path a client uses (directories end in /).
	Path string `json:"path"`
	Dir  bool   `json:"dir,omitempty"`
	// Edges counts the edges whose index lists the entry.
	Edges int `json:"edges"`
}

// RouteFiles lists the entries directly below Dir (eridian.route_files/v1).
type RouteFiles struct {
	Schema       string      `json:"schema"`
	ZoneID       string      `json:"zone_id"`
	LookupNodeID string      `json:"lookup_node_id"`
	Dir          string      `json:"dir"`
	Entries      []RouteFile `json:"entries"`
	// Truncated: more entries exist than MaxRouteFiles.
	Truncated bool `json:"truncated,omitempty"`
}

// Validate checks RouteFiles invariants.
func (f *RouteFiles) Validate() error {
	if err := CheckSchema(f.Schema, SchemaRouteFiles); err != nil {
		return err
	}
	if err := ValidateID(f.ZoneID, PrefixZone); err != nil {
		return err.(*Error).WithField("zone_id")
	}
	if len(f.Entries) > MaxRouteFiles {
		return Errorf(CodeInvalidArgument, "at most %d entries", MaxRouteFiles).WithField("entries")
	}
	for i, e := range f.Entries {
		if !strings.HasPrefix(e.Path, "/") || !validText(e.Path, MaxRouteTestPath) {
			return NewError(CodeInvalidArgument, "entry path must be an absolute printable path").WithField(fmt.Sprintf("entries[%d].path", i))
		}
	}
	return nil
}

// Validate checks RouteTrace invariants.
func (t *RouteTrace) Validate() error {
	if err := CheckSchema(t.Schema, SchemaRouteTrace); err != nil {
		return err
	}
	if err := ValidateID(t.LookupNodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("lookup_node_id")
	}
	if t.Status < 100 || t.Status > 599 {
		return NewError(CodeInvalidArgument, "status must be an HTTP status").WithField("status")
	}
	if !validText(t.Message, maxMessageLen) || !validText(t.Path, MaxRouteTestPath) || !validText(t.Location, MaxRouteTestPath+512) {
		return NewError(CodeInvalidArgument, "message, path or location too long or not printable").WithField("message")
	}
	if t.RouteID != "" {
		if err := ValidateID(t.RouteID, PrefixZone); err != nil {
			return err.(*Error).WithField("route_id")
		}
	}
	if len(t.Candidates) > MaxRouteEdges {
		return Errorf(CodeInvalidArgument, "at most %d candidates", MaxRouteEdges).WithField("candidates")
	}
	selected := 0
	for i, c := range t.Candidates {
		f := fmt.Sprintf("candidates[%d]", i)
		if err := ValidateID(c.NodeID, PrefixNode); err != nil {
			return err.(*Error).WithField(f + ".node_id")
		}
		if c.Selected {
			selected++
			if c.NodeID != t.SelectedNodeID || !c.Eligible {
				return NewError(CodeInvalidArgument, "selected candidate must be eligible and match selected_node_id").WithField(f + ".selected")
			}
		}
		if !validText(c.Detail, maxMessageLen) {
			return NewError(CodeInvalidArgument, "detail too long or not printable").WithField(f + ".detail")
		}
	}
	if selected > 1 {
		return NewError(CodeInvalidArgument, "at most one selected candidate").WithField("candidates")
	}
	return nil
}

// ClientNetwork is the network a route test or preview client is on
// (card PD3 gap, contract v41). Lookups classify real clients by address
// (InternalClient); a route test or preview may name it instead, so an
// operator on the private network can check what public clients get.
type ClientNetwork string

const (
	ClientNetworkPublic   ClientNetwork = "public"
	ClientNetworkInternal ClientNetwork = "internal"
)

// ClientNetworks lists the networks in display order.
var ClientNetworks = []ClientNetwork{ClientNetworkInternal, ClientNetworkPublic}

// Valid reports whether c is empty (by address) or a known network.
func (c ClientNetwork) Valid() bool {
	return c == "" || c == ClientNetworkPublic || c == ClientNetworkInternal
}

// ClientNetworkOf is the network a lookup treats a client as: want when
// set, else by the client's address.
func ClientNetworkOf(want ClientNetwork, remoteAddr string) ClientNetwork {
	if want == ClientNetworkPublic || want == ClientNetworkInternal {
		return want
	}
	if InternalClient(remoteAddr) {
		return ClientNetworkInternal
	}
	return ClientNetworkPublic
}

// RouteTestRequest asks the controller to test one zone URL
// (eridian.route_test_request/v1, POST /api/v1/zones/{id}/test).
type RouteTestRequest struct {
	Schema string `json:"schema"`
	// Path is the request path with an optional query, e.g.
	// "/share/test/file.jpg?v=2".
	Path string `json:"path"`
	// Method is GET (default) or HEAD.
	Method string `json:"method,omitempty"`
	// LookupNodeID picks one of the zone's lookups (default: the first
	// that reported its listener).
	LookupNodeID string `json:"lookup_node_id,omitempty"`
	// Simulate answers the request as if some edges or lookups had failed
	// (card 29). Only this traced request is affected: production traffic,
	// edge state and the lookup's balancing counters never change.
	Simulate *RouteSimulation `json:"simulate,omitempty"`
	// TraceOnly asks the lookup only and does not follow the redirect to
	// the edge (live candidate refresh).
	TraceOnly bool `json:"trace_only,omitempty"`
	// ClientNetwork tests the URL as a client on a public or an internal
	// (private) network would get it (card PD3 gap, contract v41): a
	// public client is never sent to internal-only edges. Empty: as the
	// controller itself, which usually connects from the private network.
	ClientNetwork ClientNetwork `json:"client_network,omitempty"`
	// ClientIP tests a global zone as a client at this address would get
	// it (contract v44): the lookup locates it in its geolocation
	// database. A public address also makes the client public unless
	// client_network says otherwise.
	ClientIP string `json:"client_ip,omitempty"`
	// ClientLocation tests a global zone from these coordinates instead
	// (e.g. Frankfurt 50.11, 8.68). At most one of client_ip and
	// client_location.
	ClientLocation *ClientLocation `json:"client_location,omitempty"`
}

// SimScenario is a failure a route test simulates.
type SimScenario string

const (
	// SimEdgeOffline: edges (default: the lookup's normal choice) answer no
	// status probes, as if stopped.
	SimEdgeOffline SimScenario = "edge_offline"
	// SimEdgeStale: the lookup's replica index of the edges (default: the
	// normal choice) has expired.
	SimEdgeStale SimScenario = "edge_stale"
	// SimSiteUnavailable: every edge of the zone's own site is offline
	// (the fallback site, if any, is consulted).
	SimSiteUnavailable SimScenario = "site_unavailable"
	// SimLookupOffline: lookups (default: the one that would be asked) do
	// not answer; another lookup of the zone is asked, as a client
	// resolving the zone hostname to several lookups would.
	SimLookupOffline SimScenario = "lookup_offline"
	// SimCombined (card PG2): several failures at once, named explicitly
	// in RouteSimulation's down_site_ids, offline_edge_ids,
	// stale_edge_ids and offline_lookup_ids (no defaults, node_ids
	// unused). Needs a lookup that applies RouteSimVersion claims.
	SimCombined SimScenario = "combined"
)

// RouteSimVersion is the simulation claim version a current lookup
// applies (echoed in RouteTrace.sim_version): 2 adds down sites (any
// site, not only the route's own) and combined failure sets.
const RouteSimVersion = 2

// Valid reports whether s is a known scenario.
func (s SimScenario) Valid() bool {
	return s == SimEdgeOffline || s == SimEdgeStale || s == SimSiteUnavailable || s == SimLookupOffline || s == SimCombined
}

// RouteSimulation describes a simulated failure. On results NodeIDs are
// the nodes actually failed (resolved defaults).
type RouteSimulation struct {
	Scenario SimScenario `json:"scenario"`
	NodeIDs  []string    `json:"node_ids,omitempty"`
	// Combined failure sets (scenario combined only). DownSiteIDs: every
	// edge of these sites is offline (a site the route does not consult
	// changes nothing: a lookup tries its own site and one fallback site
	// only). OfflineEdgeIDs answer no status probes; StaleEdgeIDs' replica
	// indexes expired; OfflineLookupIDs do not answer, so another lookup
	// of the zone is asked.
	DownSiteIDs      []string `json:"down_site_ids,omitempty"`
	OfflineEdgeIDs   []string `json:"offline_edge_ids,omitempty"`
	StaleEdgeIDs     []string `json:"stale_edge_ids,omitempty"`
	OfflineLookupIDs []string `json:"offline_lookup_ids,omitempty"`
}

// MaxSimNodes bounds RouteSimulation.NodeIDs (and each combined list).
const MaxSimNodes = 64

// MaxSimSites bounds RouteSimulation.DownSiteIDs.
const MaxSimSites = 64

// Combined reports whether s names combined failure sets.
func (s *RouteSimulation) Combined() bool { return s != nil && s.Scenario == SimCombined }

func (s *RouteSimulation) validate() error {
	if s == nil {
		return nil
	}
	if !s.Scenario.Valid() {
		return Errorf(CodeInvalidArgument, "unknown scenario %q", s.Scenario).WithField("simulate.scenario")
	}
	sets := len(s.DownSiteIDs) + len(s.OfflineEdgeIDs) + len(s.StaleEdgeIDs) + len(s.OfflineLookupIDs)
	if s.Scenario != SimCombined {
		if sets > 0 {
			return NewError(CodeInvalidArgument, "down_site_ids, offline_edge_ids, stale_edge_ids and offline_lookup_ids need scenario combined").WithField("simulate.scenario")
		}
		if s.Scenario == SimSiteUnavailable && len(s.NodeIDs) > 0 {
			return NewError(CodeInvalidArgument, "site_unavailable fails every edge of the zone's site; omit node_ids").WithField("simulate.node_ids")
		}
		return validateIDList(s.NodeIDs, PrefixNode, "simulate.node_ids", MaxSimNodes)
	}
	if len(s.NodeIDs) > 0 {
		return NewError(CodeInvalidArgument, "combined names its failures in down_site_ids, offline_edge_ids, stale_edge_ids and offline_lookup_ids; omit node_ids").WithField("simulate.node_ids")
	}
	if sets == 0 {
		return NewError(CodeInvalidArgument, "combined needs at least one down site, offline or stale edge, or offline lookup").WithField("simulate")
	}
	if err := validateIDList(s.DownSiteIDs, PrefixSite, "simulate.down_site_ids", MaxSimSites); err != nil {
		return err
	}
	if err := validateIDList(s.OfflineEdgeIDs, PrefixNode, "simulate.offline_edge_ids", MaxSimNodes); err != nil {
		return err
	}
	if err := validateIDList(s.StaleEdgeIDs, PrefixNode, "simulate.stale_edge_ids", MaxSimNodes); err != nil {
		return err
	}
	return validateIDList(s.OfflineLookupIDs, PrefixNode, "simulate.offline_lookup_ids", MaxSimNodes)
}

// Validate checks a RouteTestRequest.
func (r *RouteTestRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaRouteTestRequest); err != nil {
		return err
	}
	if !strings.HasPrefix(r.Path, "/") || len(r.Path) > MaxRouteTestPath || !validText(r.Path, MaxRouteTestPath) ||
		strings.ContainsAny(r.Path, " #\\") {
		return Errorf(CodeInvalidArgument, "path must start with / and be at most %d printable bytes without spaces, # or \\", MaxRouteTestPath).WithField("path")
	}
	switch r.Method {
	case "", http.MethodGet, http.MethodHead:
	default:
		return NewError(CodeInvalidArgument, "method must be GET or HEAD").WithField("method")
	}
	if r.LookupNodeID != "" {
		if err := ValidateID(r.LookupNodeID, PrefixNode); err != nil {
			return err.(*Error).WithField("lookup_node_id")
		}
	}
	if !r.ClientNetwork.Valid() {
		return Errorf(CodeInvalidArgument, "client_network must be public or internal, got %q", r.ClientNetwork).WithField("client_network")
	}
	if err := validateClientIP(r.ClientIP); err != nil {
		return err
	}
	if err := r.ClientLocation.validate(); err != nil {
		return err
	}
	if r.ClientIP != "" && r.ClientLocation != nil {
		return NewError(CodeInvalidArgument, "give client_ip or client_location, not both").WithField("client_location")
	}
	return r.Simulate.validate()
}

// RouteTestOutcome summarizes a route test.
type RouteTestOutcome string

const (
	// RouteTestServed: the lookup redirected and the edge answered 2xx,
	// 304 or a redirect of its own (directory slash).
	RouteTestServed RouteTestOutcome = "served"
	// RouteTestRejected: the lookup answered without a redirect (404, 503,
	// 403 suspended, ...).
	RouteTestRejected RouteTestOutcome = "rejected"
	// RouteTestEdgeFailed: the edge was unreachable or answered an error.
	RouteTestEdgeFailed RouteTestOutcome = "edge_failed"
	// RouteTestLookupUnreachable: no lookup could be asked.
	RouteTestLookupUnreachable RouteTestOutcome = "lookup_unreachable"
)

// RouteTestHop is one request of a route test.
type RouteTestHop struct {
	NodeID  string `json:"node_id,omitempty"`
	Name    string `json:"name,omitempty"`
	Address string `json:"address,omitempty"` // host:port connected to
	// URL is the request URL as a client would send it (host names, not
	// addresses).
	URL       string `json:"url"`
	Status    int    `json:"status,omitempty"`
	Error     string `json:"error,omitempty"`
	ElapsedMS int64  `json:"elapsed_ms"`
	// Headers are selected response headers (Location, Content-Type,
	// Content-Length, ETag, Last-Modified, Cache-Control, and X-Cache/Age
	// from proxy edges: HIT, MISS, STALE, REVALIDATED or BYPASS, ...).
	Headers map[string]string `json:"headers,omitempty"`
	// BodyBytes were read (at most MaxRouteTestBody); Truncated: more
	// followed. SHA256 is "sha256:<hex>" of the bytes read; Preview is the
	// start of a textual body.
	BodyBytes int64  `json:"body_bytes"`
	Truncated bool   `json:"truncated,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Preview   string `json:"preview,omitempty"`
}

// RouteTest is the result of a route test (eridian.route_test/v1).
type RouteTest struct {
	Schema    string           `json:"schema"`
	ZoneID    string           `json:"zone_id"`
	ServiceID string           `json:"service_id"`
	Method    string           `json:"method"`
	URL       string           `json:"url"`
	TestedAt  time.Time        `json:"tested_at"`
	Outcome   RouteTestOutcome `json:"outcome"`
	Lookup    RouteTestHop     `json:"lookup"`
	// Trace is the lookup's decision (absent when the lookup could not be
	// reached or sent none).
	Trace *RouteTrace `json:"trace,omitempty"`
	// Edge is the redirected request (absent without a redirect).
	Edge *RouteTestHop `json:"edge,omitempty"`
	// Simulation is the failure simulated, with the nodes it failed.
	Simulation *RouteSimulation `json:"simulation,omitempty"`
	// BaselineNodeID is the edge (lookup_offline: the lookup) the request
	// would use without the simulation.
	BaselineNodeID string `json:"baseline_node_id,omitempty"`
	// SkippedLookups are the lookups a lookup_offline simulation passed
	// over.
	SkippedLookups []string `json:"skipped_lookups,omitempty"`
	// ClientNetwork is the network the lookup treated the client as
	// (card PD3 gap, contract v41): the request's client_network, or the
	// controller's own address when it set none.
	ClientNetwork ClientNetwork `json:"client_network,omitempty"`
}

// Validate checks RouteTest invariants.
func (t *RouteTest) Validate() error {
	if err := CheckSchema(t.Schema, SchemaRouteTest); err != nil {
		return err
	}
	if err := ValidateID(t.ZoneID, PrefixZone); err != nil {
		return err.(*Error).WithField("zone_id")
	}
	switch t.Outcome {
	case RouteTestServed, RouteTestRejected, RouteTestEdgeFailed, RouteTestLookupUnreachable:
	default:
		return Errorf(CodeInvalidArgument, "unknown outcome %q", t.Outcome).WithField("outcome")
	}
	if t.Trace != nil {
		if err := t.Trace.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("trace." + e.Field)
		}
	}
	return nil
}

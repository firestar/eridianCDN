package v1

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Control stream (card 08). Agents connect outbound to the controller's
// mutual-TLS node listener and long-poll POST /node/v1/control with a
// Heartbeat. The controller records it (liveness, health, acknowledged
// snapshot revision) and answers with a ControlResponse as soon as the
// node's desired ClusterSnapshot revision differs from the one the agent
// applied, or after wait_seconds with no snapshot. The next request is both
// the next heartbeat and the acknowledgment of the snapshot just applied.

// Control stream limits.
const (
	// MaxControlWait bounds wait_seconds in a heartbeat.
	MaxControlWait = 60
	// MaxHeartbeatBytes bounds an encoded heartbeat; agents drop telemetry
	// links rather than exceed it.
	MaxHeartbeatBytes = 4 << 20
	maxChecks         = 32
	maxReasonLen      = 256
	maxMessageLen     = 512
)

// NodeStatus is a node's self-reported condition.
type NodeStatus string

const (
	StatusOK       NodeStatus = "ok"       // all checks pass
	StatusDegraded NodeStatus = "degraded" // working with reduced capacity or a warning
	StatusFailing  NodeStatus = "failing"  // cannot do its job; lookups must not select it
)

// Valid reports whether s is a known status.
func (s NodeStatus) Valid() bool {
	return s == StatusOK || s == StatusDegraded || s == StatusFailing
}

// Connectivity is the controller's view of a node's control stream.
type Connectivity string

const (
	ConnUnknown Connectivity = "unknown" // never sent a heartbeat
	ConnOnline  Connectivity = "online"  // heartbeat within stale_after
	ConnStale   Connectivity = "stale"   // heartbeats overdue; may be partitioned
	ConnOffline Connectivity = "offline" // no heartbeat for offline_after
)

// HealthCheck is one named probe result reported by a node.
type HealthCheck struct {
	Name    string     `json:"name"` // e.g. "inventory", "identity", "disk"
	Status  NodeStatus `json:"status"`
	Message string     `json:"message,omitempty"`
}

var (
	checkNameRe = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	bootIDRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
)

func validText(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validateChecks(checks []HealthCheck, field string) error {
	if len(checks) > maxChecks {
		return Errorf(CodeInvalidArgument, "at most %d checks", maxChecks).WithField(field)
	}
	seen := map[string]bool{}
	for i, c := range checks {
		f := fmt.Sprintf("%s[%d]", field, i)
		if !checkNameRe.MatchString(c.Name) || seen[c.Name] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate check name %q", c.Name).WithField(f + ".name")
		}
		seen[c.Name] = true
		if !c.Status.Valid() {
			return Errorf(CodeInvalidArgument, "unknown status %q", c.Status).WithField(f + ".status")
		}
		if !validText(c.Message, maxMessageLen) {
			return Errorf(CodeInvalidArgument, "message must be at most %d printable bytes", maxMessageLen).WithField(f + ".message")
		}
	}
	return nil
}

// Heartbeat is sent by an agent on every control request
// (eridian.heartbeat/v1). It carries liveness, health and the
// acknowledgment of the snapshot revision the node has applied.
type Heartbeat struct {
	Schema string `json:"schema"`
	NodeID string `json:"node_id"` // must match the client certificate
	// BootID is random per agent process start; a new value tells the
	// controller the agent restarted.
	BootID    string    `json:"boot_id"`
	Seq       uint64    `json:"seq"` // increases with every heartbeat of one boot, from 1
	StartedAt time.Time `json:"started_at"`
	SentAt    time.Time `json:"sent_at"`
	Version   string    `json:"version"`
	Roles     []Role    `json:"roles"`
	// AppliedRevision acknowledges the ClusterSnapshot revision the node
	// has applied and persisted (0: none yet).
	AppliedRevision uint64 `json:"applied_revision"`
	// ApplyError is set when the last snapshot received was rejected.
	ApplyError string `json:"apply_error,omitempty"`
	// ControllerBoot echoes the last controller boot ID the agent saw.
	ControllerBoot string        `json:"controller_boot,omitempty"`
	Status         NodeStatus    `json:"status"`
	Checks         []HealthCheck `json:"checks,omitempty"`
	// InFlight counts content requests still being served; a draining node
	// is drained once it reports 0.
	InFlight int64 `json:"in_flight"`
	// WaitSeconds asks the controller to hold the response up to this long
	// while nothing changes (0 = answer at once, max MaxControlWait).
	WaitSeconds int `json:"wait_seconds,omitempty"`
	// Shares reports the node's state for each membership in its applied
	// snapshot (card 09).
	Shares []ShareReport `json:"shares,omitempty"`
	// PeerAddress is the node's peer-transfer listener (card 10), host:port;
	// a bare ":port" asks the controller to use the address the node
	// connected from. Empty: no peer listener.
	PeerAddress string `json:"peer_address,omitempty"`
	// Usage reports the edge's cumulative request and byte counters per
	// service since BootID started (card 19). Counters only grow within one
	// boot, so the controller can add differences idempotently.
	Usage []ServiceUsage `json:"usage,omitempty"`
	// Listeners are the node's client-facing listeners (lookup, edge) the
	// controller tests routes against (card 17); a bare ":port" asks the
	// controller to use the address the node connected from.
	Listeners []NodeListener `json:"listeners,omitempty"`
	// Telemetry carries cumulative counters since BootID started and
	// directional link observations (card 35). Omitted by older agents.
	Telemetry *TelemetryReport `json:"telemetry,omitempty"`
	// Capabilities are optional protocol features the agent supports
	// (CapabilityPeerSets). Older agents omit them.
	Capabilities []string `json:"capabilities,omitempty"`
	// PeerSets acknowledge the share peer sets the agent holds (card 40
	// follow-up); sent with CapabilityPeerSets.
	PeerSets []PeerSetAck `json:"peer_sets,omitempty"`
	// ActionResults report the outcomes of the node actions (card 37b) in
	// the applied snapshot; sent with CapabilityNodeActions until each
	// action leaves the snapshot.
	ActionResults []NodeActionResult `json:"action_results,omitempty"`
	// Config reports the node's configuration-file settings (card ST3):
	// seeds the controller imports once, legacy roots, local certificate
	// files in use and origin credential names held in files.
	Config *NodeConfigReport `json:"config,omitempty"`
	// ListenTrials report node listener changes (card ST5): trials in
	// progress and recent outcomes.
	ListenTrials []NodeListenTrialReport `json:"listen_trials,omitempty"`
	// ControlListen is the node control listener (card PD1) the
	// controller dials for controller-dials nodes, as configured
	// (control_listener.listen; ":port" for an unspecified host). Empty:
	// none.
	ControlListen string `json:"control_listen,omitempty"`
	// ListenProbeResults answer ControlResponse.listen_probes (ST5
	// follow-up); sent with CapabilityListenProbe.
	ListenProbeResults []ListenProbeResult `json:"listen_probe_results,omitempty"`
	// Edge says which edge features the node has (contract v47); only with
	// the edge role. It is an object of its own, not more Capabilities,
	// because older controllers refuse more than 16 of those.
	Edge *EdgeReport `json:"edge,omitempty"`
	// Lookup says the same of the lookup role (contract v47); only with it.
	Lookup *LookupReport `json:"lookup,omitempty"`
	// Nameserver says what the node's nameserver has and does (contract
	// v48, dns.go); sent by every build with the nameserver, with any role,
	// also while it is off. Builds before v48 send none.
	Nameserver *NameserverReport `json:"nameserver,omitempty"`
}

// Validate checks Heartbeat invariants.
func (h *Heartbeat) Validate() error {
	if err := CheckSchema(h.Schema, SchemaHeartbeat); err != nil {
		return err
	}
	if err := ValidateID(h.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if !bootIDRe.MatchString(h.BootID) {
		return NewError(CodeInvalidArgument, "boot_id must be 8-64 characters [A-Za-z0-9_-]").WithField("boot_id")
	}
	if h.Seq == 0 {
		return NewError(CodeInvalidArgument, "seq starts at 1").WithField("seq")
	}
	if h.StartedAt.IsZero() || h.SentAt.IsZero() {
		return NewError(CodeInvalidArgument, "started_at and sent_at required").WithField("sent_at")
	}
	if h.Version == "" || !validText(h.Version, 64) {
		return NewError(CodeInvalidArgument, "version must be 1-64 printable bytes").WithField("version")
	}
	if len(h.Roles) == 0 {
		return NewError(CodeInvalidArgument, "at least one role required").WithField("roles")
	}
	seen := map[Role]bool{}
	for i, r := range h.Roles {
		if !r.Valid() || r == RoleController || seen[r] {
			return Errorf(CodeInvalidArgument, "invalid, duplicate or non-node role %q", r).WithField(fmt.Sprintf("roles[%d]", i))
		}
		seen[r] = true
	}
	if !validText(h.ApplyError, maxMessageLen) {
		return Errorf(CodeInvalidArgument, "apply_error must be at most %d printable bytes", maxMessageLen).WithField("apply_error")
	}
	if h.ControllerBoot != "" && !bootIDRe.MatchString(h.ControllerBoot) {
		return NewError(CodeInvalidArgument, "malformed controller_boot").WithField("controller_boot")
	}
	if !h.Status.Valid() {
		return Errorf(CodeInvalidArgument, "unknown status %q", h.Status).WithField("status")
	}
	if err := validateChecks(h.Checks, "checks"); err != nil {
		return err
	}
	if h.InFlight < 0 {
		return NewError(CodeInvalidArgument, "in_flight must not be negative").WithField("in_flight")
	}
	if h.WaitSeconds < 0 || h.WaitSeconds > MaxControlWait {
		return Errorf(CodeInvalidArgument, "wait_seconds must be 0-%d", MaxControlWait).WithField("wait_seconds")
	}
	if err := validateShareReports(h.Shares); err != nil {
		return err
	}
	if err := validateUsageReports(h.Usage); err != nil {
		return err
	}
	if h.PeerAddress != "" {
		if err := ValidatePeerAddress(h.PeerAddress, true); err != nil {
			return err.(*Error).WithField("peer_address")
		}
	}
	if err := validateListeners(h.Listeners, "listeners", true); err != nil {
		return err
	}
	if h.Telemetry != nil {
		if err := h.Telemetry.Validate(); err != nil {
			return err
		}
	}
	if err := validateCapabilities(h.Capabilities); err != nil {
		return err
	}
	if err := validateNodeActionResults(h.ActionResults); err != nil {
		return err
	}
	if err := validatePeerSetAcks(h.PeerSets); err != nil {
		return err
	}
	if h.Config != nil {
		if err := h.Config.Validate(); err != nil {
			return err
		}
	}
	if err := validateListenProbeResults(h.ListenProbeResults); err != nil {
		return err
	}
	if h.Edge != nil {
		if err := h.Edge.validate(); err != nil {
			return err
		}
	}
	if h.Nameserver != nil {
		if err := h.Nameserver.validate(); err != nil {
			return err
		}
	}
	if h.Lookup != nil {
		if err := validateFeatureNames(h.Lookup.Features, "lookup.features"); err != nil {
			return err
		}
	}
	if h.ControlListen != "" {
		if err := ValidatePeerAddress(h.ControlListen, true); err != nil {
			return err.(*Error).WithField("control_listen")
		}
	}
	return validateListenTrials(h.ListenTrials)
}

// ControlResponse answers a Heartbeat (eridian.control/v1).
type ControlResponse struct {
	Schema         string    `json:"schema"`
	NodeID         string    `json:"node_id"`
	ControllerBoot string    `json:"controller_boot"` // random per controller process start
	Time           time.Time `json:"time"`            // controller clock, for skew reporting
	// Revision is the node's desired snapshot revision.
	Revision uint64 `json:"revision"`
	// Snapshot is present when Revision differs from the heartbeat's
	// applied_revision. Agents apply it even when its revision is lower
	// (controller restored from backup): the controller is authoritative.
	Snapshot *ClusterSnapshot `json:"snapshot,omitempty"`
	// HeartbeatSeconds is the wait_seconds agents should send; heartbeats
	// arrive at least this often.
	HeartbeatSeconds int `json:"heartbeat_seconds"`
	// StaleAfterSeconds: without a heartbeat for this long the controller
	// marks the node stale; agents treat their snapshot as stale after the
	// same time without a response.
	StaleAfterSeconds int `json:"stale_after_seconds"`
	// PeerSets bring the agent's share peer sets up to date (card 40
	// follow-up): for the shares of the desired snapshot delivered with
	// NodeShare.PeerSet whose acknowledged revision is not current. The
	// agent applies them after Snapshot, if any.
	PeerSets []PeerSetUpdate `json:"peer_sets,omitempty"`
	// ListenProbes ask the node to dial other servers' new listener
	// addresses (ST5 follow-up); only to agents advertising
	// CapabilityListenProbe.
	ListenProbes []ListenProbeRequest `json:"listen_probes,omitempty"`
	// ShareFileOps are share file uploads and deletes (contract v45) this
	// member executes; only to agents advertising CapabilityShareFiles.
	// Each stays until the agent claims it (content fetch or result).
	ShareFileOps []ShareFileOp `json:"share_file_ops,omitempty"`
	// EdgeLogOps read this edge's access logs (contract v47); only to edges
	// reporting FeatureAccessLog. Each stays until the edge answers it.
	EdgeLogOps []EdgeLogOp `json:"edge_log_ops,omitempty"`
}

// Validate checks ControlResponse invariants.
func (c *ControlResponse) Validate() error {
	if err := CheckSchema(c.Schema, SchemaControl); err != nil {
		return err
	}
	if err := ValidateID(c.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if !bootIDRe.MatchString(c.ControllerBoot) {
		return NewError(CodeInvalidArgument, "malformed controller_boot").WithField("controller_boot")
	}
	if c.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	if c.HeartbeatSeconds < 1 || c.HeartbeatSeconds > MaxControlWait || c.StaleAfterSeconds <= c.HeartbeatSeconds {
		return NewError(CodeInvalidArgument, "heartbeat_seconds must be 1-60 and below stale_after_seconds").WithField("heartbeat_seconds")
	}
	if s := c.Snapshot; s != nil {
		if s.Revision != c.Revision || s.NodeID != c.NodeID {
			return NewError(CodeInvalidArgument, "snapshot does not match the response revision or node").WithField("snapshot")
		}
		if err := s.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("snapshot." + e.Field)
		}
		if err := validatePeerSetUpdates(c.PeerSets); err != nil {
			return err
		}
		if err := validateListenProbes(c.ListenProbes); err != nil {
			return err
		}
	}
	if err := validateShareFileOps(c.ShareFileOps); err != nil {
		return err
	}
	if err := validateEdgeLogOps(c.EdgeLogOps); err != nil {
		return err
	}
	return nil
}

// ClusterSnapshot is the versioned cluster state one node needs
// (eridian.cluster_snapshot/v1): its own identity with membership,
// delivery and maintenance, its site and groups. Revision increases every
// time the content changes for this node. Later cards add fields
// (shares, services) additively.
type ClusterSnapshot struct {
	Schema      string       `json:"schema"`
	NodeID      string       `json:"node_id"`
	Revision    uint64       `json:"revision"`
	GeneratedAt time.Time    `json:"generated_at"`
	Node        NodeIdentity `json:"node"`
	Site        *Site        `json:"site,omitempty"`
	Groups      []Group      `json:"groups"`
	// Shares are this node's share memberships (card 09). Delivering a
	// membership never publishes it.
	Shares []NodeShare `json:"shares,omitempty"`
	// Services are the published services this node serves (card 11):
	// delivered only to approved edge nodes holding a membership of the
	// origin share.
	Services []NodeService `json:"services,omitempty"`
	// GuardedServices is the wire form of the services that need a
	// protecting feature (contract v47, see MarshalJSON). In memory it is
	// always empty: Services is the complete list.
	GuardedServices []NodeService `json:"guarded_services,omitempty"`
	// Routes are the zone routes this lookup node answers (card 13):
	Routes []NodeRoute `json:"routes,omitempty"`
	// Certificates are the active versions of the certificates this edge's
	// services use (card 27), key included.
	Certificates []NodeCertificate `json:"certificates,omitempty"`
	// Challenges are pending ACME HTTP-01 challenges for domains this edge
	// serves (card 27).
	Challenges []NodeChallenge `json:"challenges,omitempty"`
	// Transport are the cluster's peer transport settings (card 36);
	// absent while they were never changed from the built-in defaults.
	Transport *TransportSettings `json:"transport,omitempty"`
	// Actions are pending node actions (card 37b) for agents advertising
	// CapabilityNodeActions; each stays until the node reports it.
	Actions []NodeAction `json:"actions,omitempty"`
	// Agent are this node's resolved agent settings (card 42b): group
	// defaults and its own overrides; absent while nothing is set.
	Agent *AgentEffective `json:"agent,omitempty"`
	// LinkPolicies are the link policies (card 42c) joining this node to a
	// peer, seen from this node; delivered to approved nodes only.
	LinkPolicies []NodeLinkPolicy `json:"link_policies,omitempty"`
	// Settings are the cluster settings document's revision and node
	// values (card ST1); absent until the document exists.
	Settings *NodeClusterSettings `json:"settings,omitempty"`
	// NodeSettings are this node's resolved node settings (card ST3)
	// other than Agent's knobs; absent while no record sets one.
	NodeSettings *NodeSettingsDelivery `json:"node_settings,omitempty"`
	// OriginCredentials name the stored origin credentials (card ST3,
	// kind origin.s3) this edge's services use, without secrets: the edge
	// fetches the material over the control connection and keeps it in
	// memory only. CredentialUploads ask the edge to upload file-based
	// edge.origin_credentials by name (console "import from edge").
	OriginCredentials []NodeOriginCredential `json:"origin_credentials,omitempty"`
	CredentialUploads []string               `json:"credential_uploads,omitempty"`
	// Controller tells the node how to reach the controller's node
	// listener (card ST5); absent while the listen settings were never
	// changed from the file's.
	Controller *ControllerEndpoint `json:"controller,omitempty"`
	// Reach tells the node how its control stream is opened (card PD1);
	// absent while it is node_dials by default.
	Reach *NodeReachDelivery `json:"reach,omitempty"`
	// PeerLinks are this node's peer links that are not the default
	// direct pull at the delivered address (card PD3): reversed or
	// impossible directions and per-viewer addresses.
	PeerLinks []PeerLink `json:"peer_links,omitempty"`
	// GeoIP names the IP geolocation database (contract v44) a lookup of
	// a global zone, or an edge with country rules (v47), fetches from the
	// controller; absent for other nodes and while the controller has none.
	GeoIP *NodeGeoIP `json:"geoip,omitempty"`
	// URLKeys name the signing keys this edge's services use (contract
	// v47), without the keys.
	URLKeys []NodeURLKey `json:"url_keys,omitempty"`
	// Nameserver is this server's nameserver (contract v48, dns.go):
	// listener, public name and the IDs and digests of the domains it
	// answers for; the content is fetched over the control connection.
	// Present only while nameserver.enabled is on and the server reports
	// FeatureNameserver; builds before v48 ignore it.
	Nameserver *NodeNameserver `json:"nameserver,omitempty"`
}

// Validate checks ClusterSnapshot invariants.
func (s *ClusterSnapshot) Validate() error {
	if err := CheckSchema(s.Schema, SchemaClusterSnapshot); err != nil {
		return err
	}
	if s.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	if s.Node.ID != s.NodeID {
		return NewError(CodeInvalidArgument, "node does not match node_id").WithField("node.id")
	}
	if err := s.Node.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("node." + e.Field)
	}
	if s.Site != nil {
		if s.Site.ID != s.Node.SiteID {
			return NewError(CodeInvalidArgument, "site does not match node.site_id").WithField("site.id")
		}
		if err := s.Site.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("site." + e.Field)
		}
	}
	for i := range s.Groups {
		if err := s.Groups[i].Validate(); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("groups[%d].%s", i, e.Field))
		}
	}
	if err := validateNodeShares(s.Shares, s.Node.Platform.OS, s.NodeID); err != nil {
		return err
	}
	if len(s.GuardedServices) > 0 {
		return NewError(CodeInvalidArgument, "guarded_services is a wire form; services is the complete list").WithField("guarded_services")
	}
	if err := validateNodeServices(s.Services, s.Shares); err != nil {
		return err
	}
	if err := validateNodeURLKeys(s.URLKeys); err != nil {
		return err
	}
	if err := validateNodeTLS(s.Certificates, s.Challenges); err != nil {
		return err
	}
	if s.Transport != nil {
		if err := s.Transport.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("transport." + e.Field)
		}
	}
	if s.Agent != nil {
		if err := s.Agent.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("agent." + e.Field)
		}
	}
	if s.NodeSettings != nil {
		if err := s.NodeSettings.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("node_settings." + e.Field)
		}
	}
	if s.Controller != nil {
		if err := s.Controller.Validate(); err != nil {
			return err
		}
	}
	if s.Reach != nil {
		if err := s.Reach.Validate(); err != nil {
			return err
		}
	}
	if err := validateNodeOriginCredentials(s.OriginCredentials, s.CredentialUploads); err != nil {
		return err
	}
	if err := validateNodeLinkPolicies(s.LinkPolicies, s.NodeID); err != nil {
		return err
	}
	if err := validateNodeActions(s.Actions); err != nil {
		return err
	}
	if err := validatePeerLinks(s.PeerLinks, s.NodeID); err != nil {
		return err
	}
	if s.GeoIP != nil {
		if err := s.GeoIP.Validate(); err != nil {
			return err
		}
	}
	if s.Nameserver != nil {
		if err := s.Nameserver.Validate(); err != nil {
			return err
		}
	}
	return validateNodeRoutes(s.Routes)
}

// Site is a location nodes belong to (eridian.site/v1, resource "site").
// A node is in at most one site.
type Site struct {
	Schema      string `json:"schema"`
	ID          string `json:"id"` // site_...
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// City, Latitude and Longitude (v25 console map) are the operator's
	// override when stored; responses fill them from the built-in table
	// (LookupSiteLocation) otherwise. LocationSource says which.
	City           string   `json:"city,omitempty"`
	Latitude       *float64 `json:"latitude,omitempty"`
	Longitude      *float64 `json:"longitude,omitempty"`
	LocationSource string   `json:"location_source,omitempty"` // "override" | "builtin"; responses only
	// Exposure of the site's edges (card PD3): internal edges only get
	// clients on private networks. Empty: public. Node and group reach
	// records override it.
	Exposure Exposure `json:"exposure,omitempty"`
	// SharesAffected (responses only) counts distinct shares with a
	// membership on a stale or offline node of the site.
	SharesAffected int    `json:"shares_affected,omitempty"`
	Revision       uint64 `json:"revision"`
}

// WithLocation returns s with its location resolved for a response: the
// stored override, else the built-in table for its name.
func (s Site) WithLocation() Site {
	switch {
	case s.Latitude != nil && s.Longitude != nil, s.City != "":
		s.LocationSource = "override"
		if s.Latitude == nil || s.Longitude == nil {
			if loc, ok := LookupSiteLocation(s.Name); ok {
				s.Latitude, s.Longitude = &loc.Latitude, &loc.Longitude
			}
		}
	default:
		if loc, ok := LookupSiteLocation(s.Name); ok {
			s.City, s.Latitude, s.Longitude, s.LocationSource = loc.City, &loc.Latitude, &loc.Longitude, "builtin"
		}
	}
	return s
}

func validateLocation(city string, lat, lon *float64) error {
	if !validText(city, 128) {
		return NewError(CodeInvalidArgument, "city must be at most 128 printable characters").WithField("city")
	}
	if (lat == nil) != (lon == nil) {
		return NewError(CodeInvalidArgument, "set both latitude and longitude, or neither").WithField("latitude")
	}
	if lat != nil && !(*lat >= -90 && *lat <= 90) {
		return NewError(CodeInvalidArgument, "latitude must be between -90 and 90").WithField("latitude")
	}
	if lon != nil && !(*lon >= -180 && *lon <= 180) {
		return NewError(CodeInvalidArgument, "longitude must be between -180 and 180").WithField("longitude")
	}
	return nil
}

// Group is an operator-defined set of nodes (eridian.group/v1, resource
// "group"). A node may be in any number of groups.
type Group struct {
	Schema      string `json:"schema"`
	ID          string `json:"id"` // grp_...
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Revision    uint64 `json:"revision"`
}

func validateNamed(name, desc string) error {
	if strings.TrimSpace(name) == "" || !validText(name, 128) {
		return NewError(CodeInvalidArgument, "name must be 1-128 printable characters").WithField("name")
	}
	if !validText(desc, 1024) {
		return NewError(CodeInvalidArgument, "description must be at most 1024 printable characters").WithField("description")
	}
	return nil
}

// Validate checks Site invariants.
func (s *Site) Validate() error {
	if err := CheckSchema(s.Schema, SchemaSite); err != nil {
		return err
	}
	if err := ValidateID(s.ID, PrefixSite); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := validateLocation(s.City, s.Latitude, s.Longitude); err != nil {
		return err
	}
	if err := validateExposure(s.Exposure, "exposure"); err != nil {
		return err
	}
	return validateNamed(s.Name, s.Description)
}

// Validate checks Group invariants.
func (g *Group) Validate() error {
	if err := CheckSchema(g.Schema, SchemaGroup); err != nil {
		return err
	}
	if err := ValidateID(g.ID, PrefixGroup); err != nil {
		return err.(*Error).WithField("id")
	}
	return validateNamed(g.Name, g.Description)
}

// SiteRequest creates or replaces a site (eridian.site_request/v1).
// City, Latitude and Longitude optionally override the built-in location.
type SiteRequest struct {
	Schema      string   `json:"schema"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	City        string   `json:"city,omitempty"`
	Latitude    *float64 `json:"latitude,omitempty"`
	Longitude   *float64 `json:"longitude,omitempty"`
	// Exposure (card PD3): public (default) or internal.
	Exposure Exposure `json:"exposure,omitempty"`
}

// Validate checks SiteRequest invariants.
func (r *SiteRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaSiteRequest); err != nil {
		return err
	}
	if err := validateLocation(r.City, r.Latitude, r.Longitude); err != nil {
		return err
	}
	if err := validateExposure(r.Exposure, "exposure"); err != nil {
		return err
	}
	return validateNamed(r.Name, r.Description)
}

// GroupRequest creates or replaces a group (eridian.group_request/v1).
type GroupRequest struct {
	Schema      string `json:"schema"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Validate checks GroupRequest invariants.
func (r *GroupRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaGroupRequest); err != nil {
		return err
	}
	return validateNamed(r.Name, r.Description)
}

// NodeAssignment sets a node's site and groups (eridian.node_assignment/v1).
// Empty site_id removes the node from its site.
type NodeAssignment struct {
	Schema   string   `json:"schema"`
	SiteID   string   `json:"site_id,omitempty"`
	GroupIDs []string `json:"group_ids"`
}

// MaxNodeGroups bounds group memberships per node.
const MaxNodeGroups = 64

// Validate checks NodeAssignment invariants.
func (a *NodeAssignment) Validate() error {
	if err := CheckSchema(a.Schema, SchemaNodeAssignment); err != nil {
		return err
	}
	if a.SiteID != "" {
		if err := ValidateID(a.SiteID, PrefixSite); err != nil {
			return err.(*Error).WithField("site_id")
		}
	}
	if len(a.GroupIDs) > MaxNodeGroups {
		return Errorf(CodeInvalidArgument, "at most %d groups per node", MaxNodeGroups).WithField("group_ids")
	}
	seen := map[string]bool{}
	for i, g := range a.GroupIDs {
		if err := ValidateID(g, PrefixGroup); err != nil || seen[g] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate group id %q", g).WithField(fmt.Sprintf("group_ids[%d]", i))
		}
		seen[g] = true
	}
	return nil
}

// NodeMaintenance switches maintenance mode (eridian.node_maintenance/v1).
// A node in maintenance keeps replicating but is never selected by lookups.
type NodeMaintenance struct {
	Schema      string `json:"schema"`
	Maintenance bool   `json:"maintenance"`
	Reason      string `json:"reason,omitempty"`
}

// Validate checks NodeMaintenance invariants.
func (m *NodeMaintenance) Validate() error {
	if err := CheckSchema(m.Schema, SchemaNodeMaintenance); err != nil {
		return err
	}
	if !validText(m.Reason, maxReasonLen) {
		return Errorf(CodeInvalidArgument, "reason must be at most %d printable bytes", maxReasonLen).WithField("reason")
	}
	return nil
}

// NodeDelivery changes a node's delivery state (eridian.node_delivery/v1):
// "active" releases an approved node to serve, "draining" stops new
// selections while in-flight requests finish, "held" stops serving.
type NodeDelivery struct {
	Schema   string        `json:"schema"`
	Delivery DeliveryState `json:"delivery"`
	Reason   string        `json:"reason,omitempty"`
}

// Validate checks NodeDelivery invariants.
func (d *NodeDelivery) Validate() error {
	if err := CheckSchema(d.Schema, SchemaNodeDelivery); err != nil {
		return err
	}
	switch d.Delivery {
	case DeliveryHeld, DeliveryActive, DeliveryDraining:
	default:
		return Errorf(CodeInvalidArgument, "unknown delivery %q", d.Delivery).WithField("delivery")
	}
	if !validText(d.Reason, maxReasonLen) {
		return Errorf(CodeInvalidArgument, "reason must be at most %d printable bytes", maxReasonLen).WithField("reason")
	}
	return nil
}

// NodeRename changes a node's operator-facing name (eridian.node_rename/v1,
// PUT /api/v1/nodes/{id}/name with If-Match). The name follows the rules
// of `eridian enroll --name`: 1-128 characters on one line. It must not
// match another live node's name (case-insensitively) or edge label.
// The edge host label (EdgeLabel) derives from the name when the name is a
// valid DNS label, so renaming an edge changes <name>.<edge domain>.
type NodeRename struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
}

// Validate checks NodeRename invariants.
func (r *NodeRename) Validate() error {
	if err := CheckSchema(r.Schema, SchemaNodeRename); err != nil {
		return err
	}
	if strings.TrimSpace(r.Name) == "" {
		return NewError(CodeInvalidArgument, "name must be 1-128 characters on one line").WithField("name")
	}
	return validateNodeName(r.Name)
}

// NodeHealth is the controller's live view of one node
// (eridian.node_health/v1, GET /api/v1/nodes/{id}/health).
type NodeHealth struct {
	Schema       string          `json:"schema"`
	NodeID       string          `json:"node_id"`
	Name         string          `json:"name"`
	Membership   MembershipState `json:"membership"`
	Delivery     DeliveryState   `json:"delivery"`
	Maintenance  bool            `json:"maintenance"`
	SiteID       string          `json:"site_id,omitempty"`
	GroupIDs     []string        `json:"group_ids,omitempty"`
	Connectivity Connectivity    `json:"connectivity"`
	// Status and Checks are the last self-report; empty before the first
	// heartbeat.
	Status          NodeStatus    `json:"status,omitempty"`
	Checks          []HealthCheck `json:"checks,omitempty"`
	LastHeartbeatAt *time.Time    `json:"last_heartbeat_at,omitempty"`
	BootID          string        `json:"boot_id,omitempty"`
	AgentStartedAt  *time.Time    `json:"agent_started_at,omitempty"`
	Version         string        `json:"version,omitempty"`
	DesiredRevision uint64        `json:"desired_revision"`
	AppliedRevision uint64        `json:"applied_revision"`
	// InSync: the node acknowledged the current snapshot.
	InSync     bool   `json:"in_sync"`
	ApplyError string `json:"apply_error,omitempty"`
	InFlight   int64  `json:"in_flight"`
	// Drained: delivery is draining and the node reported no in-flight
	// requests since; safe to hold or take down.
	Drained bool `json:"drained"`
	// Eligible: lookups may select this node now (approved, active, not in
	// maintenance, online, not failing).
	Eligible bool `json:"eligible"`
	// CPURatio and MemRatio are the host gauges (0-1) of the last
	// heartbeat that carried them (v25 console); nil: never reported.
	CPURatio *float64 `json:"cpu_ratio,omitempty"`
	MemRatio *float64 `json:"mem_ratio,omitempty"`
	// ReachMode is the node's effective reachability mode (card PD1, v36;
	// empty before the controller's first rebuild). LastNodeDialedAt and
	// LastControllerDialedAt are the last heartbeats received over a
	// connection the node opened, or the controller opened; nil: none
	// since the controller started.
	ReachMode              ReachMode  `json:"reach_mode,omitempty"`
	LastNodeDialedAt       *time.Time `json:"last_node_dialed_at,omitempty"`
	LastControllerDialedAt *time.Time `json:"last_controller_dialed_at,omitempty"`
}

// Validate checks NodeHealth invariants.
func (h *NodeHealth) Validate() error {
	if err := CheckSchema(h.Schema, SchemaNodeHealth); err != nil {
		return err
	}
	if err := ValidateID(h.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	switch h.Connectivity {
	case ConnUnknown, ConnOnline, ConnStale, ConnOffline:
	default:
		return Errorf(CodeInvalidArgument, "unknown connectivity %q", h.Connectivity).WithField("connectivity")
	}
	if h.Status != "" && !h.Status.Valid() {
		return Errorf(CodeInvalidArgument, "unknown status %q", h.Status).WithField("status")
	}
	if h.ReachMode != "" && !h.ReachMode.Valid() {
		return Errorf(CodeInvalidArgument, "unknown reach mode %q", h.ReachMode).WithField("reach_mode")
	}
	return validateChecks(h.Checks, "checks")
}

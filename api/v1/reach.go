package v1

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Node reachability (card PD1, contract v36). The controller may sit on a
// private network that nothing can dial into: it can only dial out. Each
// node therefore says how its control stream is opened:
//
//   - node_dials (default, LAN nodes): the node connects to the
//     controller's node listener as before (controller_url).
//   - controller_dials: the controller connects to the node's control
//     listener (node config control_listener, mutual TLS, accepting only
//     the cluster controller's certificate) and keeps that connection
//     open; the node then runs the unchanged control protocol over it, as
//     the HTTP client. Heartbeats, snapshots, acknowledgments, settings,
//     rollouts, purges, node actions and ACME challenges all work.
//
// Explicit advertise addresses (LAN and public, per role port) replace
// the controller's guess of a node's host from the connection source
// address; guessed addresses are flagged. Controller URLs per node or
// group (split horizon) replace the one pushed node_url for those nodes.
//
// Records: resource "node_reach", ID = node or group ID. A node's own
// record wins over its groups' (first group in group_ids order with a
// value); addresses are per node only.
//
//	GET    /api/v1/reach                         Page[eridian.reach_status/v1] (after, limit, mode)
//	GET    /api/v1/nodes/{id}/reach              eridian.reach_status/v1
//	PUT    /api/v1/nodes/{id}/reach              If-Match + eridian.node_reach_request/v1 -> eridian.node_reach/v1
//	DELETE /api/v1/nodes/{id}/reach              If-Match -> 204 (inherit everything)
//	GET    /api/v1/groups/{id}/reach             eridian.node_reach/v1 (+ ETag; revision 0: none)
//	PUT    /api/v1/groups/{id}/reach             If-Match + eridian.node_reach_request/v1 -> eridian.node_reach/v1
//	DELETE /api/v1/groups/{id}/reach             If-Match -> 204
//	GET    /api/v1/reach/enrollments             Page[eridian.reach_enrollment/v1]
//	POST   /api/v1/reach/enrollments             eridian.reach_enroll/v1 -> 201 eridian.reach_enrollment/v1
//	GET    /api/v1/reach/enrollments/{id}        eridian.reach_enrollment/v1
//	DELETE /api/v1/reach/enrollments/{id}        cancel -> eridian.reach_enrollment/v1
//
// Node side, over a controller-opened connection only:
//
//	GET    /node/v1/reach/invitation             eridian.reach_invitation/v1 (enrollment targets)

// Reach schemas.
const (
	SchemaNodeReach        = "eridian.node_reach/v1"
	SchemaNodeReachRequest = "eridian.node_reach_request/v1"
	SchemaReachStatus      = "eridian.reach_status/v1"
	SchemaReachEnroll      = "eridian.reach_enroll/v1"
	SchemaReachEnrollment  = "eridian.reach_enrollment/v1"
	SchemaReachInvitation  = "eridian.reach_invitation/v1"
)

// ResourceNodeReach stores reach records by node or group ID;
// ResourceReachEnrollment the controller-dialed enrollments;
// ResourceReachDialed, by node ID, the control address the controller
// last dialed a node at (controller bookkeeping, internal/reach: it keeps
// dialing a node that left controller_dials until the node dials in, also
// across controller restarts).
const (
	ResourceNodeReach       ResourceKind = "node_reach"
	ResourceReachEnrollment ResourceKind = "reach_enrollment"
	ResourceReachDialed     ResourceKind = "reach_dialed"
)

// PrefixReachEnrollment identifies controller-dialed enrollments.
const PrefixReachEnrollment = "rch"

func init() { idPrefixes[PrefixReachEnrollment] = true }

// ReachALPN is the TLS application protocol of a controller-opened control
// connection; the node's control listener accepts nothing else. Bump the
// suffix for incompatible changes.
const ReachALPN = "eridian-reach/1"

// ReachMode says who opens a node's control stream.
type ReachMode string

const (
	ReachNodeDials       ReachMode = "node_dials"
	ReachControllerDials ReachMode = "controller_dials"
)

// Valid reports whether m is a known mode.
func (m ReachMode) Valid() bool { return m == ReachNodeDials || m == ReachControllerDials }

// ReachRole names a node port an address is advertised for.
type ReachRole string

const (
	ReachRoleControl    ReachRole = "control"     // node control listener (controller_dials)
	ReachRolePeer       ReachRole = "peer"        // agent peer-transfer listener
	ReachRoleLookupHTTP ReachRole = "lookup_http" // lookup.listen
	ReachRoleEdgeHTTP   ReachRole = "edge_http"   // edge.listen
	ReachRoleEdgeHTTPS  ReachRole = "edge_https"  // edge.tls_listen
	// ReachRoleDNS is the nameserver (contract v48, nameserver.listen):
	// its public host is the address glue and the delegation check use; a
	// public nameserver must be reached on port 53.
	ReachRoleDNS ReachRole = "dns"
)

// ReachRoles lists the roles in display order.
var ReachRoles = []ReachRole{ReachRoleControl, ReachRolePeer, ReachRoleLookupHTTP, ReachRoleEdgeHTTP, ReachRoleEdgeHTTPS, ReachRoleDNS}

// Valid reports whether r is a known role.
func (r ReachRole) Valid() bool { return slices.Contains(ReachRoles, r) }

// ReachAddress is where one node port is reached: from the LAN (other
// nodes and the controller on the same private network) and from the
// internet. At least one is set; each is host:port.
type ReachAddress struct {
	Role   ReachRole `json:"role"`
	LAN    string    `json:"lan,omitempty"`
	Public string    `json:"public,omitempty"`
}

// Preferred is the address the controller dials and gives peers: LAN
// first (the controller is private), else public.
func (a ReachAddress) Preferred() string {
	if a.LAN != "" {
		return a.LAN
	}
	return a.Public
}

// Reach limits.
const (
	MaxReachControllerURLs = 4
	MaxReachEnrollments    = 1000
)

// NodeReach is one node's or group's record (eridian.node_reach/v1).
// Unset fields inherit: a node from its groups, a group from the default
// (node_dials, the pushed controller endpoint).
type NodeReach struct {
	Schema string `json:"schema"`
	// Scope is "node" or "group"; ID the node or group ID.
	Scope string `json:"scope"`
	ID    string `json:"id"`
	// Mode: empty inherits.
	Mode ReachMode `json:"mode,omitempty"`
	// Addresses: node records only.
	Addresses []ReachAddress `json:"addresses,omitempty"`
	// ControllerURLs are the https URLs these nodes reach the
	// controller's node listener at (node_dials), preferred first; they
	// replace the pushed node_url for them (split horizon). Empty
	// inherits.
	ControllerURLs []string `json:"controller_urls,omitempty"`
	// Exposure marks these nodes' edges internal or public (card PD3);
	// empty inherits (group, then site, then public).
	Exposure  Exposure   `json:"exposure,omitempty"`
	Revision  uint64     `json:"revision"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"`
}

// Reach record scopes.
const (
	ReachScopeNode  = "node"
	ReachScopeGroup = "group"
)

// NodeReachRequest replaces a record (eridian.node_reach_request/v1).
type NodeReachRequest struct {
	Schema         string         `json:"schema"`
	Mode           ReachMode      `json:"mode,omitempty"`
	Addresses      []ReachAddress `json:"addresses,omitempty"`
	ControllerURLs []string       `json:"controller_urls,omitempty"`
	Exposure       Exposure       `json:"exposure,omitempty"`
}

// Validate checks a request for scope (ReachScopeNode or ReachScopeGroup).
func (q *NodeReachRequest) Validate(scope string) error {
	if err := CheckSchema(q.Schema, SchemaNodeReachRequest); err != nil {
		return err
	}
	if err := validateExposure(q.Exposure, "exposure"); err != nil {
		return err
	}
	return validateReach(scope, q.Mode, q.Addresses, q.ControllerURLs)
}

// Validate checks NodeReach invariants.
func (n *NodeReach) Validate() error {
	if err := CheckSchema(n.Schema, SchemaNodeReach); err != nil {
		return err
	}
	switch n.Scope {
	case ReachScopeNode:
		if err := ValidateID(n.ID, PrefixNode); err != nil {
			return err.(*Error).WithField("id")
		}
	case ReachScopeGroup:
		if err := ValidateID(n.ID, PrefixGroup); err != nil {
			return err.(*Error).WithField("id")
		}
	default:
		return Errorf(CodeInvalidArgument, "scope must be node or group, got %q", n.Scope).WithField("scope")
	}
	if err := validateExposure(n.Exposure, "exposure"); err != nil {
		return err
	}
	return validateReach(n.Scope, n.Mode, n.Addresses, n.ControllerURLs)
}

func validateReach(scope string, mode ReachMode, addrs []ReachAddress, urls []string) error {
	if mode != "" && !mode.Valid() {
		return Errorf(CodeInvalidArgument, "mode must be node_dials or controller_dials, got %q", mode).WithField("mode")
	}
	if scope == ReachScopeGroup && len(addrs) > 0 {
		return NewError(CodeInvalidArgument, "addresses are set per server, not per group").WithField("addresses")
	}
	if len(addrs) > len(ReachRoles) {
		return Errorf(CodeInvalidArgument, "at most %d addresses", len(ReachRoles)).WithField("addresses")
	}
	seen := map[ReachRole]bool{}
	for i, a := range addrs {
		f := fmt.Sprintf("addresses[%d]", i)
		if !a.Role.Valid() || seen[a.Role] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate role %q", a.Role).WithField(f + ".role")
		}
		seen[a.Role] = true
		if a.LAN == "" && a.Public == "" {
			return NewError(CodeInvalidArgument, "set a LAN or a public address").WithField(f + ".lan")
		}
		for _, x := range []struct{ v, f string }{{a.LAN, ".lan"}, {a.Public, ".public"}} {
			if x.v == "" {
				continue
			}
			if err := ValidatePeerAddress(x.v, false); err != nil {
				return err.(*Error).WithField(f + x.f)
			}
		}
	}
	if mode == ReachControllerDials && scope == ReachScopeNode && !seen[ReachRoleControl] {
		return NewError(CodeInvalidArgument, "controller_dials needs the address of the server's control listener (role control)").WithField("addresses")
	}
	if err := ValidateReachURLs(urls, "controller_urls"); err != nil {
		return err
	}
	return nil
}

// ValidateReachURLs checks controller URL lists.
func ValidateReachURLs(urls []string, field string) error {
	if len(urls) > MaxReachControllerURLs {
		return Errorf(CodeInvalidArgument, "at most %d controller URLs", MaxReachControllerURLs).WithField(field)
	}
	for i, s := range urls {
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "https" || u.Host == "" || len(s) > 512 || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
			return Errorf(CodeInvalidArgument, "controller URL %q must be https://host[:port]", s).WithField(fmt.Sprintf("%s[%d]", field, i))
		}
		if slices.Contains(urls[:i], s) {
			return Errorf(CodeInvalidArgument, "duplicate controller URL %q", s).WithField(fmt.Sprintf("%s[%d]", field, i))
		}
	}
	return nil
}

// AddressOf is the record's address for role (zero value: none).
func (n *NodeReach) AddressOf(r ReachRole) (ReachAddress, bool) {
	for _, a := range n.Addresses {
		if a.Role == r {
			return a, true
		}
	}
	return ReachAddress{}, false
}

// ReachDirection is the state of one direction of a node's control
// stream.
type ReachDirection struct {
	// LastOK: node_dials — last heartbeat received over a connection the
	// node opened; controller_dials — last connection the controller
	// opened (TLS handshake verified).
	LastOK *time.Time `json:"last_ok,omitempty"`
	// LastAttempt, LastError and Failures (consecutive) are the
	// controller's dial attempts (controller_dials only).
	LastAttempt *time.Time `json:"last_attempt,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	Failures    int        `json:"failures,omitempty"`
	// Connections open in this direction now.
	Connections int `json:"connections"`
	// Address the controller dials (controller_dials only).
	Address string `json:"address,omitempty"`
}

// ReachSeen is a node's effective mode and the last heartbeat the
// controller received per direction (node telemetry, v36 addition): over
// a connection the node opened, or one the controller opened. nil: none
// since the controller started.
type ReachSeen struct {
	Mode                   ReachMode  `json:"mode"`
	LastNodeDialedAt       *time.Time `json:"last_node_dialed_at,omitempty"`
	LastControllerDialedAt *time.Time `json:"last_controller_dialed_at,omitempty"`
}

// FleetReach counts tracked nodes per effective mode and carries the
// newest heartbeat per direction across them (fleet telemetry, v36
// addition).
type FleetReach struct {
	NodeDials              int        `json:"node_dials"`
	ControllerDials        int        `json:"controller_dials"`
	LastNodeDialedAt       *time.Time `json:"last_node_dialed_at,omitempty"`
	LastControllerDialedAt *time.Time `json:"last_controller_dialed_at,omitempty"`
}

// ReachStatus is a node's effective reachability and connection state
// (eridian.reach_status/v1).
type ReachStatus struct {
	Schema string `json:"schema"`
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	// Mode in effect and where it comes from: "node", "group:<id>" or
	// "default".
	Mode     ReachMode `json:"mode"`
	ModeFrom string    `json:"mode_from"`
	// Exposure of the node's edges and where it comes from ("node",
	// "group:<id>", "site" or "default"; card PD3).
	Exposure     Exposure `json:"exposure,omitempty"`
	ExposureFrom string   `json:"exposure_from,omitempty"`
	// OnLAN: the controller counts the node as on its private network
	// (card PD3). PeerLinks are its links that are not plain direct
	// pulls, as its snapshot carries them.
	OnLAN     bool       `json:"on_lan"`
	PeerLinks []PeerLink `json:"peer_links,omitempty"`
	// Addresses set explicitly for the node.
	Addresses []ReachAddress `json:"addresses"`
	// Reported are the addresses in use now (peer and listeners from the
	// last heartbeat, after explicit addresses replaced guesses), with
	// Guessed naming the roles whose host the controller took from the
	// connection source address.
	Reported []ReachReported `json:"reported"`
	Guessed  []ReachRole     `json:"guessed"`
	// ControlListen is the node's control listener as it reports it.
	ControlListen string `json:"control_listen,omitempty"`
	// ControllerURLs pushed to the node and where they come from ("node",
	// "group:<id>", "listen" for the cluster's node_url/node_listen, or
	// "" when none is pushed).
	ControllerURLs     []string `json:"controller_urls"`
	ControllerURLsFrom string   `json:"controller_urls_from,omitempty"`
	// NodeDials and ControllerDials are the two directions.
	NodeDials       ReachDirection `json:"node_dials"`
	ControllerDials ReachDirection `json:"controller_dials"`
	// Record is the node's own record (revision 0: none) for If-Match.
	Record NodeReach `json:"record"`
}

// ReachReported is one address in use.
type ReachReported struct {
	Role    ReachRole `json:"role"`
	Address string    `json:"address"`
	Guessed bool      `json:"guessed"`
}

// ReachEnrollState is the state of a controller-dialed enrollment.
type ReachEnrollState string

const (
	ReachEnrollDialing   ReachEnrollState = "dialing"   // the controller dials the address
	ReachEnrollEnrolled  ReachEnrollState = "enrolled"  // the node enrolled over the connection
	ReachEnrollCancelled ReachEnrollState = "cancelled" // the operator cancelled it
	ReachEnrollExpired   ReachEnrollState = "expired"   // the invitation expired first
)

// ReachEnroll asks the controller to dial a preinstalled node's control
// listener and enroll it over that connection (eridian.reach_enroll/v1):
// the controller delivers the invitation and CA and collects the node's
// key, without the node ever dialing the controller.
type ReachEnroll struct {
	Schema string `json:"schema"`
	// Address is the node's control listener, host:port.
	Address string `json:"address"`
	// HostKey optionally pins the node key ("sha256:<hex>", `eridian
	// identity` on the node); empty trusts the first key and the
	// operator confirms the fingerprint at approval as usual.
	HostKey string `json:"host_key,omitempty"`
	Name    string `json:"name,omitempty"`
	// GroupIDs: groups the node joins once enrolled.
	GroupIDs []string `json:"group_ids,omitempty"`
	// Public marks Address as the node's public address (else LAN).
	Public bool `json:"public,omitempty"`
}

// Validate checks ReachEnroll invariants.
func (q *ReachEnroll) Validate() error {
	if err := CheckSchema(q.Schema, SchemaReachEnroll); err != nil {
		return err
	}
	if err := ValidatePeerAddress(q.Address, false); err != nil {
		return err.(*Error).WithField("address")
	}
	if q.HostKey != "" && NormalizeFingerprint(q.HostKey) == "" {
		return NewError(CodeInvalidArgument, "host_key must be sha256:<64 hex>").WithField("host_key")
	}
	if len(q.Name) > 128 || !validText(q.Name, 128) {
		return NewError(CodeInvalidArgument, "name must be at most 128 printable characters").WithField("name")
	}
	if len(q.GroupIDs) > 16 {
		return NewError(CodeInvalidArgument, "at most 16 groups").WithField("group_ids")
	}
	for i, g := range q.GroupIDs {
		if err := ValidateID(g, PrefixGroup); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("group_ids[%d]", i))
		}
	}
	return nil
}

// ReachEnrollment is a controller-dialed enrollment
// (eridian.reach_enrollment/v1).
type ReachEnrollment struct {
	Schema       string           `json:"schema"`
	ID           string           `json:"id"`
	Address      string           `json:"address"`
	Public       bool             `json:"public,omitempty"`
	HostKey      string           `json:"host_key,omitempty"`
	Name         string           `json:"name,omitempty"`
	GroupIDs     []string         `json:"group_ids,omitempty"`
	InvitationID string           `json:"invitation_id,omitempty"`
	State        ReachEnrollState `json:"state"`
	NodeID       string           `json:"node_id,omitempty"`
	// Fingerprint of the key the node presented (seen on the first
	// connection).
	Fingerprint string         `json:"fingerprint,omitempty"`
	Dial        ReachDirection `json:"dial"`
	CreatedAt   time.Time      `json:"created_at"`
	CreatedBy   string         `json:"created_by,omitempty"`
	UpdatedAt   time.Time      `json:"updated_at"`
	ExpiresAt   time.Time      `json:"expires_at"`
	Revision    uint64         `json:"revision"`
}

// ReachEnrollmentList lists controller-dialed enrollments, newest first
// (eridian.reach_enrollment_list/v1), with the cluster CA pin a server's
// control_listener.controller_ca must name.
type ReachEnrollmentList struct {
	Schema string            `json:"schema"`
	Items  []ReachEnrollment `json:"items"`
	CAPin  string            `json:"ca_pin"`
}

// SchemaReachEnrollmentList is GET /api/v1/reach/enrollments.
const SchemaReachEnrollmentList = "eridian.reach_enrollment_list/v1"

// ReachInvitation hands a node the invitation over a controller-opened
// connection (eridian.reach_invitation/v1). The node checks the token's
// CA pin against the CA the connection was verified with.
type ReachInvitation struct {
	Schema string `json:"schema"`
	Token  string `json:"token"`
	Name   string `json:"name,omitempty"`
}

// NodeReachDelivery is the reach information a node gets in its snapshot.
type NodeReachDelivery struct {
	Mode ReachMode `json:"mode"`
}

// Validate checks NodeReachDelivery invariants.
func (d *NodeReachDelivery) Validate() error {
	if !d.Mode.Valid() {
		return Errorf(CodeInvalidArgument, "unknown reach mode %q", d.Mode).WithField("reach.mode")
	}
	return nil
}

// TrimReachURL normalizes a controller URL (no trailing slash).
func TrimReachURL(s string) string { return strings.TrimSuffix(strings.TrimSpace(s), "/") }

// ReachResolution is a node's effective reachability.
type ReachResolution struct {
	Mode     ReachMode
	ModeFrom string // "node", "group:<id>" or "default"
	// ControllerURLs from a node or group record (nil: none), URLsFrom as
	// ModeFrom ("" when none).
	ControllerURLs []string
	URLsFrom       string
	Addresses      []ReachAddress
	// Exposure from a node or group record ("": none; see
	// ResolveExposure), ExposureFrom as ModeFrom.
	Exposure     Exposure
	ExposureFrom string
}

// Address is the preferred address for role ("": none set).
func (r ReachResolution) Address(role ReachRole) string {
	for _, a := range r.Addresses {
		if a.Role == role {
			return a.Preferred()
		}
	}
	return ""
}

// ResolveReach resolves a node's reachability from the records by node
// or group ID: its own record first, then its groups in order.
func ResolveReach(recs map[string]NodeReach, nodeID string, groupIDs []string) ReachResolution {
	res := ReachResolution{Mode: ReachNodeDials, ModeFrom: "default"}
	modeSet := false
	level := func(rec NodeReach, from string) {
		if !modeSet && rec.Mode != "" {
			res.Mode, res.ModeFrom, modeSet = rec.Mode, from, true
		}
		if res.ControllerURLs == nil && len(rec.ControllerURLs) > 0 {
			res.ControllerURLs, res.URLsFrom = slices.Clone(rec.ControllerURLs), from
		}
		if res.Exposure == "" && rec.Exposure != "" {
			res.Exposure, res.ExposureFrom = rec.Exposure, from
		}
	}
	if rec, ok := recs[nodeID]; ok {
		res.Addresses = slices.Clone(rec.Addresses)
		level(rec, ReachScopeNode)
	}
	for _, g := range groupIDs {
		if rec, ok := recs[g]; ok {
			level(rec, "group:"+g)
		}
	}
	return res
}

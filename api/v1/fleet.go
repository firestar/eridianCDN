package v1

import "fmt"

// Fleet management (card 23): a filtered, paginated server inventory and
// bulk node operations for operators managing hundreds of nodes.

// Fleet schema identifiers.
const (
	SchemaFleetNode            = "eridian.fleet_node/v1"
	SchemaFleetPage            = "eridian.fleet_page/v1"
	SchemaFleetAction          = "eridian.fleet_action/v1"
	SchemaFleetActionResult    = "eridian.fleet_action_result/v1"
	SchemaNodeServicePlacement = "eridian.node_service_placement/v1"
)

// Fleet limits.
const (
	// DefaultFleetPage and MaxFleetPage bound GET /api/v1/fleet limit.
	DefaultFleetPage = 50
	MaxFleetPage     = 1000
	// MaxFleetAction bounds the nodes of one bulk action.
	MaxFleetAction = 1000
	maxFleetQuery  = 128
)

// FleetSiteNone filters nodes without a site (site=none).
const FleetSiteNone = "none"

// FleetNode is one inventory row (eridian.fleet_node/v1): the node, its
// live health and how many share memberships it holds.
type FleetNode struct {
	Schema string       `json:"schema"`
	Node   NodeIdentity `json:"node"`
	Health NodeHealth   `json:"health"`
	Shares int          `json:"shares"`
}

// FleetCounts summarizes the fleet. Decommissioned nodes are counted only
// in Decommissioned; every other count excludes them.
type FleetCounts struct {
	Pending        int `json:"pending"`
	Approved       int `json:"approved"`
	Revoked        int `json:"revoked"`
	Decommissioned int `json:"decommissioned"`
	Held           int `json:"held"`
	Active         int `json:"active"`
	Draining       int `json:"draining"`
	Maintenance    int `json:"maintenance"`
	Online         int `json:"online"`
	Stale          int `json:"stale"`
	Offline        int `json:"offline"`
	Unknown        int `json:"unknown"`
	// NodeDials and ControllerDials count nodes by effective reach mode
	// (card PD1, v36 addition).
	NodeDials       int `json:"node_dials"`
	ControllerDials int `json:"controller_dials"`
}

// FleetPage is GET /api/v1/fleet (eridian.fleet_page/v1). Items are sorted
// by name then ID; NextCursor is opaque and empty on the last page.
type FleetPage struct {
	Schema     string      `json:"schema"`
	Items      []FleetNode `json:"items"`
	NextCursor string      `json:"next_cursor,omitempty"`
	// Matching counts nodes matching the filter across all pages.
	Matching int `json:"matching"`
	// Total counts every node except decommissioned ones.
	Total  int         `json:"total"`
	Counts FleetCounts `json:"counts"`
	// Versions lists the distinct reported build versions (for filters).
	Versions []string `json:"versions"`
}

// FleetQuery filters the inventory. Empty fields do not filter.
// Decommissioned nodes are listed only when Membership asks for them.
type FleetQuery struct {
	Q            string // case-insensitive substring of name, hostname, ID or fingerprint
	SiteID       string // site ID or FleetSiteNone
	GroupID      string
	ShareID      string // nodes holding a membership of this share
	Membership   MembershipState
	Delivery     DeliveryState
	Maintenance  *bool
	Connectivity Connectivity
	Role         Role
	Version      string
	OS           string
	// Reach filters by effective reach mode (card PD1, v36 addition).
	Reach ReachMode
}

// Validate checks FleetQuery values.
func (q *FleetQuery) Validate() error {
	if len(q.Q) > maxFleetQuery || !validText(q.Q, maxFleetQuery) {
		return Errorf(CodeInvalidArgument, "q must be at most %d printable bytes", maxFleetQuery).WithField("q")
	}
	if q.SiteID != "" && q.SiteID != FleetSiteNone {
		if err := ValidateID(q.SiteID, PrefixSite); err != nil {
			return err.(*Error).WithField("site")
		}
	}
	if q.GroupID != "" {
		if err := ValidateID(q.GroupID, PrefixGroup); err != nil {
			return err.(*Error).WithField("group")
		}
	}
	if q.ShareID != "" {
		if err := ValidateID(q.ShareID, PrefixShare); err != nil {
			return err.(*Error).WithField("share")
		}
	}
	switch q.Membership {
	case "", MembershipPending, MembershipApproved, MembershipRevoked, MembershipDecommissioned:
	default:
		return Errorf(CodeInvalidArgument, "unknown membership %q", q.Membership).WithField("membership")
	}
	switch q.Delivery {
	case "", DeliveryHeld, DeliveryActive, DeliveryDraining:
	default:
		return Errorf(CodeInvalidArgument, "unknown delivery %q", q.Delivery).WithField("delivery")
	}
	switch q.Connectivity {
	case "", ConnUnknown, ConnOnline, ConnStale, ConnOffline:
	default:
		return Errorf(CodeInvalidArgument, "unknown connectivity %q", q.Connectivity).WithField("connectivity")
	}
	if q.Role != "" && (!q.Role.Valid() || q.Role == RoleController) {
		return Errorf(CodeInvalidArgument, "unknown node role %q", q.Role).WithField("role")
	}
	if len(q.Version) > 64 || !validText(q.Version, 64) {
		return NewError(CodeInvalidArgument, "version must be at most 64 printable bytes").WithField("version")
	}
	switch q.OS {
	case "", "linux", "windows":
	default:
		return Errorf(CodeInvalidArgument, "unknown os %q", q.OS).WithField("os")
	}
	if q.Reach != "" && !q.Reach.Valid() {
		return Errorf(CodeInvalidArgument, "unknown reach mode %q", q.Reach).WithField("reach")
	}
	return nil
}

// FleetActionKind is a bulk node operation.
type FleetActionKind string

const (
	// FleetApprove admits pending nodes; every target must carry the
	// fingerprint the operator confirmed.
	FleetApprove FleetActionKind = "approve"
	// FleetRevoke rejects pending nodes or revokes approved ones.
	FleetRevoke         FleetActionKind = "revoke"
	FleetRelease        FleetActionKind = "release" // delivery active
	FleetHold           FleetActionKind = "hold"    // delivery held
	FleetDrain          FleetActionKind = "drain"   // delivery draining
	FleetMaintenanceOn  FleetActionKind = "maintenance_on"
	FleetMaintenanceOff FleetActionKind = "maintenance_off"
	// FleetDecommission permanently removes held nodes: certificates are
	// revoked, keys retired and share memberships deleted.
	FleetDecommission FleetActionKind = "decommission"
	FleetSetSite      FleetActionKind = "set_site" // site_id; "" removes the site
	FleetAddGroup     FleetActionKind = "add_group"
	FleetRemoveGroup  FleetActionKind = "remove_group"
)

// Valid reports whether k is a known action.
func (k FleetActionKind) Valid() bool {
	switch k {
	case FleetApprove, FleetRevoke, FleetRelease, FleetHold, FleetDrain, FleetMaintenanceOn,
		FleetMaintenanceOff, FleetDecommission, FleetSetSite, FleetAddGroup, FleetRemoveGroup:
		return true
	}
	return false
}

// FleetActionTarget names one node at the revision the operator reviewed.
type FleetActionTarget struct {
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
	// Fingerprint is required for approve: the key fingerprint confirmed
	// for this node.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// FleetAction applies one operation to many nodes
// (eridian.fleet_action/v1, POST /api/v1/fleet/actions). Each node is
// changed independently with its own revision check; one failure does not
// stop the others.
type FleetAction struct {
	Schema  string              `json:"schema"`
	Action  FleetActionKind     `json:"action"`
	Nodes   []FleetActionTarget `json:"nodes"`
	Reason  string              `json:"reason,omitempty"`
	SiteID  string              `json:"site_id,omitempty"`  // set_site
	GroupID string              `json:"group_id,omitempty"` // add_group, remove_group
}

// Validate checks FleetAction invariants.
func (a *FleetAction) Validate() error {
	if err := CheckSchema(a.Schema, SchemaFleetAction); err != nil {
		return err
	}
	if !a.Action.Valid() {
		return Errorf(CodeInvalidArgument, "unknown action %q", a.Action).WithField("action")
	}
	if len(a.Nodes) == 0 || len(a.Nodes) > MaxFleetAction {
		return Errorf(CodeInvalidArgument, "nodes must list 1-%d nodes", MaxFleetAction).WithField("nodes")
	}
	seen := make(map[string]bool, len(a.Nodes))
	for i, n := range a.Nodes {
		f := fmt.Sprintf("nodes[%d]", i)
		if err := ValidateID(n.ID, PrefixNode); err != nil {
			return err.(*Error).WithField(f + ".id")
		}
		if seen[n.ID] {
			return Errorf(CodeInvalidArgument, "node %s listed twice", n.ID).WithField(f + ".id")
		}
		seen[n.ID] = true
		if n.Revision == 0 {
			return NewError(CodeInvalidArgument, "revision required").WithField(f + ".revision")
		}
		if a.Action == FleetApprove && !fingerprintRe.MatchString(NormalizeFingerprint(n.Fingerprint)) {
			return NewError(CodeInvalidArgument, "approve needs the confirmed fingerprint of every node").WithField(f + ".fingerprint")
		}
	}
	if !validText(a.Reason, maxReasonLen) {
		return Errorf(CodeInvalidArgument, "reason must be at most %d printable bytes", maxReasonLen).WithField("reason")
	}
	switch a.Action {
	case FleetSetSite:
		if a.SiteID != "" {
			if err := ValidateID(a.SiteID, PrefixSite); err != nil {
				return err.(*Error).WithField("site_id")
			}
		}
	case FleetAddGroup, FleetRemoveGroup:
		if err := ValidateID(a.GroupID, PrefixGroup); err != nil {
			return err.(*Error).WithField("group_id")
		}
	}
	return nil
}

// FleetActionItem is the outcome for one node.
type FleetActionItem struct {
	ID string `json:"id"`
	OK bool   `json:"ok"`
	// Changed is false when the node already was in the requested state.
	Changed  bool   `json:"changed"`
	Revision uint64 `json:"revision,omitempty"` // node revision after the action
	// Detail is non-fatal context, e.g. share memberships removed.
	Detail string `json:"detail,omitempty"`
	Error  *Error `json:"error,omitempty"`
}

// FleetActionResult reports a bulk action (eridian.fleet_action_result/v1),
// items in request order.
type FleetActionResult struct {
	Schema    string            `json:"schema"`
	Action    FleetActionKind   `json:"action"`
	Succeeded int               `json:"succeeded"`
	Failed    int               `json:"failed"`
	Items     []FleetActionItem `json:"items"`
}

// NodeServicePlacement is how one published service selecting a node
// treats it (eridian.node_service_placement/v1,
// GET /api/v1/nodes/{id}/services).
type NodeServicePlacement struct {
	Schema      string      `json:"schema"`
	ServiceID   string      `json:"service_id"`
	ServiceName string      `json:"service_name"`
	Domains     []string    `json:"domains"`
	PathPrefix  string      `json:"path_prefix"`
	ShareID     string      `json:"share_id"`
	State       TargetState `json:"state"`
	Delivered   bool        `json:"delivered"`
	Path        string      `json:"path,omitempty"`
}

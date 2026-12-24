package mcpfleet

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// MaxActionNodes bounds the nodes of one fleet action through MCP (the
// preview reads each node's state, health and services). The API allows
// apiv1.MaxFleetAction.
const MaxActionNodes = 100

const splitNodes = "split larger sets into batches of at most 100 nodes, each previewed and confirmed on its own"

// ActionTarget names one node of a fleet action.
type ActionTarget struct {
	ID string `json:"id"`
	// Revision is required to apply a non-confirmed action; ignored with a
	// confirmation (the preview's revisions are used).
	Revision uint64 `json:"revision,omitempty"`
	// Fingerprint is required for approve: the key fingerprint the user
	// confirmed on the node itself.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// FleetActionInput is one bulk node operation.
type FleetActionInput struct {
	Action  string         `json:"action"`
	Nodes   []ActionTarget `json:"nodes"`
	SiteID  string         `json:"site_id,omitempty" jsonschema:"set_site: the site (empty removes the site)"`
	GroupID string         `json:"group_id,omitempty" jsonschema:"add_group, remove_group: the group"`
	Reason  string         `json:"reason,omitempty" jsonschema:"recorded in the audit log"`
	// ConfirmNameserver confirms taking a server that is an assigned
	// nameserver of a hosted DNS domain out of service (decommission,
	// revoke, drain); without it the controller refuses the request with
	// reason nameserver_assigned.
	ConfirmNameserver bool   `json:"confirm_nameserver,omitempty" jsonschema:"revoke, drain, decommission: also take servers that are assigned nameservers of hosted DNS domains out of service (they stop answering); only after the user explicitly agrees"`
	Mode              string `json:"mode,omitempty"`
	Confirmation      string `json:"confirmation,omitempty"`
}

// NodeImpact is what the action does to one node.
type NodeImpact struct {
	ID           string   `json:"id"`
	Name         string   `json:"name,omitempty"`
	Revision     uint64   `json:"revision,omitempty"`
	Membership   string   `json:"membership,omitempty"`
	Delivery     string   `json:"delivery,omitempty"`
	Maintenance  bool     `json:"maintenance"`
	SiteID       string   `json:"site_id,omitempty"`
	Connectivity string   `json:"connectivity,omitempty"`
	Serving      bool     `json:"serving" jsonschema:"lookups may route clients to it now"`
	Fingerprint  string   `json:"fingerprint,omitempty"`
	Change       string   `json:"change" jsonschema:"what changes, or none"`
	WillChange   bool     `json:"will_change"`
	StopsServing bool     `json:"stops_serving,omitempty"`
	Services     []string `json:"services,omitempty" jsonschema:"published services delivered through this node"`
	Shares       int      `json:"shares,omitempty" jsonschema:"share memberships on the node"`
	Problem      string   `json:"problem,omitempty" jsonschema:"why the controller will refuse this node"`
}

// FleetImpact summarizes a fleet action.
type FleetImpact struct {
	Action       string       `json:"action"`
	Nodes        []NodeImpact `json:"nodes"`
	WillChange   int          `json:"will_change"`
	Unchanged    int          `json:"unchanged"`
	Refused      int          `json:"refused"`
	StopsServing int          `json:"stops_serving" jsonschema:"nodes that currently serve clients and will stop"`
	Services     []string     `json:"services,omitempty" jsonschema:"distinct published services affected"`
}

var fleetActions = []string{string(apiv1.FleetApprove), string(apiv1.FleetRevoke), string(apiv1.FleetRelease), string(apiv1.FleetHold),
	string(apiv1.FleetDrain), string(apiv1.FleetMaintenanceOn), string(apiv1.FleetMaintenanceOff), string(apiv1.FleetDecommission),
	string(apiv1.FleetSetSite), string(apiv1.FleetAddGroup), string(apiv1.FleetRemoveGroup)}

// disruptiveActions need a confirmation. Every node action changes trust,
// routing or delivery except adding a group and leaving maintenance.
func disruptiveAction(a apiv1.FleetActionKind) (bool, string) {
	switch a {
	case apiv1.FleetApprove:
		return true, "approving admits nodes to the cluster (they start replicating; delivery stays held)"
	case apiv1.FleetRevoke:
		return true, "revoking cuts nodes off the cluster: they must re-enroll"
	case apiv1.FleetRelease:
		return true, "releasing lets lookups route client traffic to the nodes"
	case apiv1.FleetHold:
		return true, "holding stops client traffic to the nodes at once"
	case apiv1.FleetDrain:
		return true, "draining stops new client traffic to the nodes"
	case apiv1.FleetMaintenanceOn:
		return true, "maintenance stops lookups selecting the nodes"
	case apiv1.FleetDecommission:
		return true, "decommissioning permanently removes the nodes: certificates revoked, memberships deleted"
	case apiv1.FleetSetSite:
		return true, "changing the site moves nodes between routing and placement zones"
	case apiv1.FleetRemoveGroup:
		return true, "leaving a group can drop the nodes from services and placement selecting the group"
	}
	return false, ""
}

func (m *module) fleetAction(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_fleet_action", Title: "Change servers", Group: mcpserver.GroupFleet, Permissions: writePerms, Destructive: true,
		FieldHelp: map[string]string{"nodes": splitNodes},
		Description: "Apply one operation to up to 100 nodes per call (" + splitNodes + "): approve (with the fingerprint the user confirmed), revoke, release (serve traffic), " +
			"hold, drain, maintenance_on/off, decommission (permanent; held nodes only), set_site, add_group, remove_group. " +
			"Preview first (default): per node the current state, the change, whether it stops serving, the published services and memberships " +
			"affected, and refusals; then apply with the confirmation. Each node is changed at the previewed revision; one failure does not stop the others.",
		Schema: func(in *jsonschema.Schema) {
			modeSchema(in)
			enum(in, "action", fleetActions...)
			lo, hi := 1, MaxActionNodes
			in.Properties["nodes"].MinItems, in.Properties["nodes"].MaxItems = &lo, &hi
			maxLen(in.Properties["nodes"].Items, 64, "id")
			maxLen(in.Properties["nodes"].Items, 80, "fingerprint")
			maxLen(in, 64, "site_id", "group_id")
			maxLen(in, 256, "reason")
		},
	}, m.fleetActionTool)
}

// fleetKey is what a fleet confirmation binds.
type fleetKey struct {
	Action            string
	Nodes             []string // id|fingerprint
	SiteID            string
	GroupID           string
	Reason            string
	ConfirmNameserver bool
}

// nameserverRemoval: the action takes servers out of service, which the
// controller refuses for assigned nameservers without confirm_nameserver.
func nameserverRemoval(a apiv1.FleetActionKind) bool {
	return a == apiv1.FleetDecommission || a == apiv1.FleetRevoke || a == apiv1.FleetDrain
}

func predict(a apiv1.FleetActionKind, n apiv1.NodeIdentity, in FleetActionInput, fp string) (change string, will bool, problem string) {
	same := func(what string) (string, bool, string) { return "none: already " + what, false, "" }
	switch a {
	case apiv1.FleetApprove:
		switch {
		case n.Membership == apiv1.MembershipApproved:
			return same("approved")
		case n.Membership != apiv1.MembershipPending:
			return "", false, "only pending nodes can be approved (node is " + string(n.Membership) + ")"
		case fp == "":
			return "", false, "approve needs the fingerprint the user confirmed on the node"
		case apiv1.NormalizeFingerprint(fp) != n.Fingerprint:
			return "", false, "the given fingerprint does not match the node's key: do not approve"
		}
		return "membership pending -> approved (delivery stays held)", true, ""
	case apiv1.FleetRevoke:
		if n.Membership == apiv1.MembershipRevoked {
			return same("revoked")
		}
		if n.Membership == apiv1.MembershipDecommissioned {
			return "", false, "the node is decommissioned"
		}
		return "membership " + string(n.Membership) + " -> revoked", true, ""
	case apiv1.FleetRelease, apiv1.FleetHold, apiv1.FleetDrain:
		want := map[apiv1.FleetActionKind]apiv1.DeliveryState{apiv1.FleetRelease: apiv1.DeliveryActive,
			apiv1.FleetHold: apiv1.DeliveryHeld, apiv1.FleetDrain: apiv1.DeliveryDraining}[a]
		if n.Delivery == want {
			return same(string(want))
		}
		if n.Membership != apiv1.MembershipApproved && want != apiv1.DeliveryHeld {
			return "", false, "only approved nodes can leave delivery hold (node is " + string(n.Membership) + ")"
		}
		if a == apiv1.FleetDrain && n.Delivery != apiv1.DeliveryActive {
			return "", false, "only active nodes can drain"
		}
		return "delivery " + string(n.Delivery) + " -> " + string(want), true, ""
	case apiv1.FleetMaintenanceOn, apiv1.FleetMaintenanceOff:
		on := a == apiv1.FleetMaintenanceOn
		if n.Maintenance == on {
			return same(map[bool]string{true: "in maintenance", false: "out of maintenance"}[on])
		}
		return fmt.Sprintf("maintenance %t -> %t", n.Maintenance, on), true, ""
	case apiv1.FleetDecommission:
		if n.Membership == apiv1.MembershipDecommissioned {
			return same("decommissioned")
		}
		if n.Delivery != apiv1.DeliveryHeld {
			return "", false, "hold the node before decommissioning it (delivery is " + string(n.Delivery) + ")"
		}
		return "decommission: certificate revoked, key retired, share memberships deleted (permanent)", true, ""
	case apiv1.FleetSetSite:
		if n.SiteID == in.SiteID {
			return same("in that site")
		}
		from, to := n.SiteID, in.SiteID
		if from == "" {
			from = "(none)"
		}
		if to == "" {
			to = "(none)"
		}
		return "site " + from + " -> " + to, true, ""
	case apiv1.FleetAddGroup:
		if slices.Contains(n.GroupIDs, in.GroupID) {
			return same("in the group")
		}
		return "join group " + in.GroupID, true, ""
	case apiv1.FleetRemoveGroup:
		if !slices.Contains(n.GroupIDs, in.GroupID) {
			return same("outside the group")
		}
		return "leave group " + in.GroupID, true, ""
	}
	return "", false, "unknown action"
}

// stopsServing: the change ends lookup selection of a serving node.
func stopsServing(a apiv1.FleetActionKind) bool {
	switch a {
	case apiv1.FleetRevoke, apiv1.FleetHold, apiv1.FleetDrain, apiv1.FleetMaintenanceOn, apiv1.FleetDecommission:
		return true
	}
	return false
}

func (m *module) fleetActionTool(ctx context.Context, c *mcpserver.Call, in FleetActionInput) (ChangeResult[FleetImpact, apiv1.FleetActionResult], error) {
	type R = ChangeResult[FleetImpact, apiv1.FleetActionResult]
	const tool = "eridian_fleet_action"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	a := apiv1.FleetActionKind(in.Action)
	if !a.Valid() {
		return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown action %q", in.Action).WithField("action")
	}
	if len(in.Nodes) == 0 || len(in.Nodes) > MaxActionNodes {
		return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "nodes must list 1-%d nodes; %s", MaxActionNodes, splitNodes).WithField("nodes")
	}
	switch a {
	case apiv1.FleetSetSite:
		if err := optID(in.SiteID, apiv1.PrefixSite, "site_id"); err != nil {
			return R{}, err
		}
	case apiv1.FleetAddGroup, apiv1.FleetRemoveGroup:
		if err := checkID(in.GroupID, apiv1.PrefixGroup, "group_id"); err != nil {
			return R{}, err
		}
	}
	if in.SiteID != "" && a != apiv1.FleetSetSite {
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "site_id applies only to set_site").WithField("site_id")
	}
	if in.GroupID != "" && a != apiv1.FleetAddGroup && a != apiv1.FleetRemoveGroup {
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "group_id applies only to add_group and remove_group").WithField("group_id")
	}
	if in.ConfirmNameserver && !nameserverRemoval(a) {
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "confirm_nameserver applies only to revoke, drain and decommission").WithField("confirm_nameserver")
	}
	key := fleetKey{Action: in.Action, SiteID: in.SiteID, GroupID: in.GroupID, Reason: in.Reason, ConfirmNameserver: in.ConfirmNameserver}
	seen := map[string]bool{}
	for i, t := range in.Nodes {
		f := fmt.Sprintf("nodes[%d]", i)
		if err := checkID(t.ID, apiv1.PrefixNode, f+".id"); err != nil {
			return R{}, err
		}
		if seen[t.ID] {
			return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "node %s listed twice", t.ID).WithField(f + ".id")
		}
		seen[t.ID] = true
		if a != apiv1.FleetApprove && t.Fingerprint != "" {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "fingerprint applies only to approve").WithField(f + ".fingerprint")
		}
		key.Nodes = append(key.Nodes, t.ID+"|"+apiv1.NormalizeFingerprint(t.Fingerprint))
	}
	disruptive, why := disruptiveAction(a)
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	if mode == ModeApply {
		if disruptive && g == nil {
			return R{}, errNeedConfirmation([]string{why})
		}
		return m.applyFleet(ctx, c, in, a, g, disruptive, why)
	}

	imp := FleetImpact{Action: in.Action, Nodes: make([]NodeImpact, 0, len(in.Nodes))}
	revs := map[string]uint64{}
	services := map[string]bool{}
	for _, t := range in.Nodes {
		ni := NodeImpact{ID: t.ID}
		base := "/api/v1/nodes/" + esc(t.ID)
		var n apiv1.NodeIdentity
		if err := get(ctx, c, base, nil, &n); err != nil {
			if mcpserver.IsCode(err, apiv1.CodePermissionDenied) || mcpserver.IsCode(err, apiv1.CodeUnauthenticated) {
				return R{}, err
			}
			ni.Problem, ni.Change = "cannot read the node: "+codeOf(err), "none"
			imp.Refused++
			imp.Nodes = append(imp.Nodes, ni)
			continue
		}
		revs[n.ID] = n.Revision
		ni.Name, ni.Revision, ni.Membership, ni.Delivery, ni.Maintenance, ni.SiteID, ni.Fingerprint =
			n.Name, n.Revision, string(n.Membership), string(n.Delivery), n.Maintenance, n.SiteID, n.Fingerprint
		var h apiv1.NodeHealth
		if err := get(ctx, c, base+"/health", nil, &h); err == nil {
			ni.Connectivity, ni.Serving = string(h.Connectivity), h.Eligible
		} else {
			ni.Serving = n.Serving()
		}
		ni.Change, ni.WillChange, ni.Problem = predict(a, n, in, t.Fingerprint)
		switch {
		case ni.Problem != "":
			ni.Change = "none"
			imp.Refused++
		case ni.WillChange:
			imp.WillChange++
		default:
			imp.Unchanged++
		}
		if ni.WillChange && (stopsServing(a) || a == apiv1.FleetSetSite || a == apiv1.FleetRemoveGroup || a == apiv1.FleetRelease) {
			var sv apiv1.Page[apiv1.NodeServicePlacement]
			if err := get(ctx, c, base+"/services", nil, &sv); err == nil {
				for _, s := range sv.Items {
					if s.Delivered || a == apiv1.FleetRelease {
						ni.Services = append(ni.Services, s.ServiceName)
						services[s.ServiceName] = true
					}
				}
			}
			var ms apiv1.Page[apiv1.ShareMember]
			if err := get(ctx, c, base+"/shares", nil, &ms); err == nil {
				ni.Shares = len(ms.Items)
			}
		}
		if ni.WillChange && ni.Serving && stopsServing(a) {
			ni.StopsServing = true
			imp.StopsServing++
		}
		imp.Nodes = append(imp.Nodes, ni)
	}
	for s := range services {
		imp.Services = append(imp.Services, s)
	}
	slices.Sort(imp.Services)
	out := R{Mode: ModePreview, Disruptive: disruptive, RequiresConfirmation: disruptive, Impact: imp}
	if disruptive {
		out.DisruptiveReasons = []string{why}
	}
	if imp.StopsServing > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("%d node(s) serving clients now will stop; services affected: %s",
			imp.StopsServing, strings.Join(imp.Services, ", ")))
	}
	if imp.Refused > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("%d node(s) will be refused (see problem)", imp.Refused))
	}
	if nameserverRemoval(a) && !in.ConfirmNameserver {
		out.Warnings = append(out.Warnings, "servers that are assigned nameservers of hosted DNS domains are refused (reason nameserver_assigned) "+
			"unless confirm_nameserver is true; take them out of the domains' nameservers first, or preview again with confirm_nameserver after the user agrees")
	}
	if a == apiv1.FleetApprove {
		out.Warnings = append(out.Warnings, "approve only nodes whose fingerprint the user compared with `eridian node status` on the host")
	}
	if imp.WillChange == 0 {
		out.Next = "Nothing would change."
		return out, nil
	}
	tok, exp := m.conf.issue(c, tool, key, revs, "")
	out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(disruptive)
	return out, nil
}

func (m *module) applyFleet(ctx context.Context, c *mcpserver.Call, in FleetActionInput, a apiv1.FleetActionKind, g *grant, disruptive bool, why string) (ChangeResult[FleetImpact, apiv1.FleetActionResult], error) {
	type R = ChangeResult[FleetImpact, apiv1.FleetActionResult]
	req := apiv1.FleetAction{Schema: apiv1.SchemaFleetAction, Action: a, Reason: in.Reason, SiteID: in.SiteID, GroupID: in.GroupID}
	for i, t := range in.Nodes {
		rev := t.Revision
		if g != nil {
			r, ok := g.revs[t.ID]
			if !ok {
				return R{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s could not be read in the preview; preview again", t.ID).
					WithField(fmt.Sprintf("nodes[%d].id", i))
			}
			rev = r
		}
		if rev == 0 {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "revision (or a confirmation) is required to apply").
				WithField(fmt.Sprintf("nodes[%d].revision", i))
		}
		req.Nodes = append(req.Nodes, apiv1.FleetActionTarget{ID: t.ID, Revision: rev, Fingerprint: apiv1.NormalizeFingerprint(t.Fingerprint)})
	}
	if err := req.Validate(); err != nil {
		return R{}, err
	}
	var res apiv1.FleetActionResult
	if err := sendQ(ctx, c, http.MethodPost, "/api/v1/fleet/actions", nameserverQuery(in.ConfirmNameserver), 0, req, &res); err != nil {
		return R{}, err
	}
	imp := FleetImpact{Action: in.Action, Nodes: []NodeImpact{}}
	for _, it := range res.Items {
		switch {
		case !it.OK:
			imp.Refused++
		case it.Changed:
			imp.WillChange++
		default:
			imp.Unchanged++
		}
	}
	out := R{Mode: ModeApply, Applied: res.Succeeded > 0, Disruptive: disruptive, RequiresConfirmation: disruptive, Impact: imp, Result: &res}
	if disruptive {
		out.DisruptiveReasons = []string{why}
	}
	if res.Failed > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("%d node(s) failed; see result.items[].error (revision_mismatch: the node changed since the preview)", res.Failed))
	}
	return out, nil
}

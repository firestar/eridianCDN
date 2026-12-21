package mcpfleet

import (
	"context"
	"net/http"
	"net/url"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Node reachability tools (card PD1) over /api/v1/reach,
// /api/v1/{nodes,groups}/{id}/reach and /api/v1/reach/enrollments: who
// opens each server's control connection (node_dials, or controller_dials
// for servers the private controller must dial), explicit LAN/public
// addresses per port, per-server/group controller URLs, and enrollments
// the controller performs over a connection it opens.

// ReachGetInput selects reach state.
type ReachGetInput struct {
	NodeID  string `json:"node_id,omitempty" jsonschema:"one server (node_...): its effective reach, addresses in use (guessed ones flagged) and both directions' last successful connection"`
	GroupID string `json:"group_id,omitempty" jsonschema:"one group's record (grp_...)"`
	Mode    string `json:"reach_mode,omitempty" jsonschema:"list only servers in this mode"`
	Cursor  string `json:"cursor,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

// ReachGetResult is one server, one group or a page of servers.
type ReachGetResult struct {
	Server  *apiv1.ReachStatus             `json:"server,omitempty"`
	Group   *apiv1.NodeReach               `json:"group,omitempty"`
	Servers *apiv1.Page[apiv1.ReachStatus] `json:"servers,omitempty"`
}

// ReachChangeInput replaces or clears a server's or group's reach record.
type ReachChangeInput struct {
	Scope          string               `json:"scope" jsonschema:"node or group"`
	ID             string               `json:"id" jsonschema:"node_... or grp_..."`
	Clear          bool                 `json:"clear,omitempty" jsonschema:"remove the record: inherit everything (group, then node_dials)"`
	ReachMode      string               `json:"reach_mode,omitempty" jsonschema:"node_dials or controller_dials; empty inherits"`
	Addresses      []apiv1.ReachAddress `json:"addresses,omitempty" jsonschema:"servers only: LAN and/or public host:port per role (control, peer, lookup_http, edge_http, edge_https); controller_dials needs role control"`
	ControllerURLs []string             `json:"controller_urls,omitempty" jsonschema:"https URLs of the controller's node listener these servers use (split horizon), preferred first; empty inherits"`
	Exposure       string               `json:"exposure,omitempty" jsonschema:"public or internal: internal edges only get clients on private networks (lookups never send public clients to them); empty inherits (group, then site, then public)"`
	Mode           string               `json:"mode,omitempty"`
	Confirmation   string               `json:"confirmation,omitempty"`
}

// ReachImpact is what a reach change would do.
type ReachImpact struct {
	Current  apiv1.NodeReach         `json:"current" jsonschema:"the record now (revision 0: none)"`
	Proposed *apiv1.NodeReachRequest `json:"proposed,omitempty"`
	Status   *apiv1.ReachStatus      `json:"status,omitempty" jsonschema:"servers: effective reach now"`
}

// ReachEnrollmentsInput selects controller-dialed enrollments.
type ReachEnrollmentsInput struct {
	ID string `json:"id,omitempty" jsonschema:"one enrollment (rch_...)"`
}

// ReachEnrollmentsResult lists enrollments.
type ReachEnrollmentsResult struct {
	Items []apiv1.ReachEnrollment `json:"items"`
	CAPin string                  `json:"ca_pin,omitempty" jsonschema:"cluster CA pin for the server's control_listener.controller_ca"`
}

// ReachEnrollmentChangeInput starts or cancels a controller-dialed
// enrollment.
type ReachEnrollmentChangeInput struct {
	Action       string   `json:"action" jsonschema:"start (the controller dials the address and enrolls the server there) or cancel"`
	ID           string   `json:"id,omitempty" jsonschema:"cancel: the enrollment (rch_...)"`
	Address      string   `json:"address,omitempty" jsonschema:"start: the server's control listener host:port"`
	Public       bool     `json:"public,omitempty" jsonschema:"start: the address is the server's public address (else LAN)"`
	HostKey      string   `json:"host_key,omitempty" jsonschema:"start: optional pin of the server key (sha256:<hex>, from eridian identity on the server)"`
	Name         string   `json:"name,omitempty"`
	GroupIDs     []string `json:"group_ids,omitempty"`
	Mode         string   `json:"mode,omitempty"`
	Confirmation string   `json:"confirmation,omitempty"`
}

// Reach enrollment actions.
const (
	ReachEnrollStart  = "start"
	ReachEnrollCancel = "cancel"
)

// ReachToolNames are the reach tools, in registration order (card PD3
// adds eridian_site_exposure, registered right after them).
var ReachToolNames = []string{"eridian_reach", "eridian_reach_change", "eridian_reach_enrollments", "eridian_reach_enrollment_change", "eridian_site_exposure"}

func (m *module) reach(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_reach", Title: "Show server reachability", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Who opens each server's control connection: node_dials (the server dials the controller) or controller_dials " +
			"(the controller, which may sit on a private network nothing can dial into, dials the server's control listener). " +
			"With node_id: the effective mode and where it comes from, explicit LAN/public addresses, the addresses in use with the " +
			"ones guessed from the connection source flagged, the controller URLs pushed to it, and the last successful connection " +
			"in each direction with the controller's dial errors. With group_id: the group's record. Else a page of servers.",
		Schema: func(in *jsonschema.Schema) {
			enum(in, "reach_mode", "", string(apiv1.ReachNodeDials), string(apiv1.ReachControllerDials))
			maxLen(in, 64, "node_id", "group_id")
		},
	}, func(ctx context.Context, c *mcpserver.Call, in ReachGetInput) (ReachGetResult, error) {
		var out ReachGetResult
		switch {
		case in.NodeID != "" && in.GroupID != "":
			return out, apiv1.NewError(apiv1.CodeInvalidArgument, "give node_id or group_id, not both").WithField("group_id")
		case in.NodeID != "":
			if err := checkID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
				return out, err
			}
			var st apiv1.ReachStatus
			err := get(ctx, c, "/api/v1/nodes/"+esc(in.NodeID)+"/reach", nil, &st)
			out.Server = &st
			return out, err
		case in.GroupID != "":
			if err := checkID(in.GroupID, apiv1.PrefixGroup, "group_id"); err != nil {
				return out, err
			}
			var g apiv1.NodeReach
			err := get(ctx, c, "/api/v1/groups/"+esc(in.GroupID)+"/reach", nil, &g)
			out.Group = &g
			return out, err
		}
		q := url.Values{}
		if err := pageQuery(q, "after", in.Cursor, in.Limit); err != nil {
			return out, err
		}
		setIf(q, "mode", in.Mode)
		var p apiv1.Page[apiv1.ReachStatus]
		err := get(ctx, c, "/api/v1/reach", q, &p)
		out.Servers = &p
		return out, err
	})
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_reach_change", Title: "Change server reachability", Group: mcpserver.GroupFleet, Permissions: writePerms, Destructive: true,
		Description: "Set or clear a server's or group's reach record: controller_dials makes the controller open and keep the " +
			"server's control connection (the server needs a control listener; give its address as role control), node_dials keeps the " +
			"server dialing the controller. Explicit addresses replace guesses from the connection source (LAN first for the controller " +
			"and peers, else public); controller_urls replace the one pushed node URL for these servers (split horizon). Changing the " +
			"mode or the control address moves the control connection (disruptive). Explicit LAN/public peer addresses also decide " +
			"which way replication and lookup reads connect between private and public servers (the side that can dial opens the " +
			"connection); exposure marks edges internal or public. Preview first (default).",
		Schema: func(in *jsonschema.Schema) {
			enum(in, "scope", apiv1.ReachScopeNode, apiv1.ReachScopeGroup)
			enum(in, "reach_mode", "", string(apiv1.ReachNodeDials), string(apiv1.ReachControllerDials))
			enum(in, "exposure", "", string(apiv1.ExposurePublic), string(apiv1.ExposureInternal))
			maxLen(in, 64, "id")
			modeSchema(in)
		},
	}, m.reachChange)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_reach_enrollments", Title: "Show controller-dialed enrollments", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Enrollments the controller performs by dialing a preinstalled server's control listener: state (dialing, " +
			"enrolled, cancelled, expired), the server key seen, the node it became and the last dial attempt and error.",
		Schema: func(in *jsonschema.Schema) { maxLen(in, 64, "id") },
	}, func(ctx context.Context, c *mcpserver.Call, in ReachEnrollmentsInput) (ReachEnrollmentsResult, error) {
		if in.ID != "" {
			if err := checkID(in.ID, apiv1.PrefixReachEnrollment, "id"); err != nil {
				return ReachEnrollmentsResult{}, err
			}
			var e apiv1.ReachEnrollment
			err := get(ctx, c, "/api/v1/reach/enrollments/"+esc(in.ID), nil, &e)
			return ReachEnrollmentsResult{Items: []apiv1.ReachEnrollment{e}}, err
		}
		var p apiv1.ReachEnrollmentList
		err := get(ctx, c, "/api/v1/reach/enrollments", nil, &p)
		return ReachEnrollmentsResult{Items: p.Items, CAPin: p.CAPin}, err
	})
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_reach_enrollment_change", Title: "Enroll a server by dialing it", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Description: "start: the controller dials the server's control listener (host:port), delivers an invitation and the cluster CA " +
			"over that connection and collects the server's key; the server never dials the controller. It joins pending and held like " +
			"any enrollment, with a controller_dials reach record; approve it as usual. cancel: stop dialing (the invitation is revoked). " +
			"Preview first (default).",
		Schema: func(in *jsonschema.Schema) {
			enum(in, "action", ReachEnrollStart, ReachEnrollCancel)
			maxLen(in, 255, "address")
			maxLen(in, 80, "host_key")
			maxLen(in, 128, "name")
			maxLen(in, 64, "id")
			modeSchema(in)
		},
	}, m.reachEnrollmentChange)
}

func (m *module) reachChange(ctx context.Context, c *mcpserver.Call, in ReachChangeInput) (ChangeResult[ReachImpact, apiv1.NodeReach], error) {
	type R = ChangeResult[ReachImpact, apiv1.NodeReach]
	const tool = "eridian_reach_change"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	base := ""
	switch in.Scope {
	case apiv1.ReachScopeNode:
		if err := checkID(in.ID, apiv1.PrefixNode, "id"); err != nil {
			return R{}, err
		}
		base = "/api/v1/nodes/" + esc(in.ID) + "/reach"
	case apiv1.ReachScopeGroup:
		if err := checkID(in.ID, apiv1.PrefixGroup, "id"); err != nil {
			return R{}, err
		}
		base = "/api/v1/groups/" + esc(in.ID) + "/reach"
	default:
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "scope must be node or group").WithField("scope")
	}
	req := apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest, Mode: apiv1.ReachMode(in.ReachMode),
		Addresses: in.Addresses, ControllerURLs: in.ControllerURLs, Exposure: apiv1.Exposure(in.Exposure)}
	if in.Clear && (req.Mode != "" || len(req.Addresses) > 0 || len(req.ControllerURLs) > 0 || req.Exposure != "") {
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "clear takes no values").WithField("clear")
	}
	if !in.Clear {
		if err := req.Validate(in.Scope); err != nil {
			return R{}, err
		}
	}
	key := in
	key.Mode, key.Confirmation = "", ""
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	imp := ReachImpact{}
	if in.Scope == apiv1.ReachScopeNode {
		var st apiv1.ReachStatus
		if err := get(ctx, c, base, nil, &st); err != nil {
			return R{}, err
		}
		imp.Current, imp.Status = st.Record, &st
	} else if err := get(ctx, c, base, nil, &imp.Current); err != nil {
		return R{}, err
	}
	if !in.Clear {
		imp.Proposed = &req
	}
	out := R{Mode: mode, RequiresConfirmation: true, Impact: imp}
	cur := imp.Current
	moves := in.Clear && cur.Mode != ""
	if !in.Clear {
		ca, _ := cur.AddressOf(apiv1.ReachRoleControl)
		var na apiv1.ReachAddress
		for _, a := range req.Addresses {
			if a.Role == apiv1.ReachRoleControl {
				na = a
			}
		}
		moves = req.Mode != cur.Mode || (in.Scope == apiv1.ReachScopeNode && ca != na) || !slices.Equal(req.ControllerURLs, cur.ControllerURLs)
	}
	if moves {
		out.Disruptive = true
		out.DisruptiveReasons = []string{"the affected servers' control connections move (who dials, where to); a wrong address or URL " +
			"cuts them off the controller until corrected"}
	}
	if in.Clear && cur.Revision == 0 {
		return R{}, apiv1.Errorf(apiv1.CodeNotFound, "%s has no reach record", in.ID).WithField("id")
	}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{"reach": cur.Revision}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(out.Disruptive)
		return out, nil
	}
	if g == nil && out.Disruptive {
		return R{}, errNeedConfirmation(out.DisruptiveReasons)
	}
	rev := cur.Revision
	if g != nil {
		rev = g.revs["reach"]
	}
	if in.Clear {
		if err := send(ctx, c, http.MethodDelete, base, rev, nil, nil); err != nil {
			return R{}, err
		}
		out.Applied = true
		return out, nil
	}
	var res apiv1.NodeReach
	if err := send(ctx, c, http.MethodPut, base, rev, req, &res); err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	return out, nil
}

func (m *module) reachEnrollmentChange(ctx context.Context, c *mcpserver.Call, in ReachEnrollmentChangeInput) (ChangeResult[apiv1.ReachEnrollment, apiv1.ReachEnrollment], error) {
	type R = ChangeResult[apiv1.ReachEnrollment, apiv1.ReachEnrollment]
	const tool = "eridian_reach_enrollment_change"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	out := R{Mode: mode, RequiresConfirmation: true}
	var req apiv1.ReachEnroll
	switch in.Action {
	case ReachEnrollStart:
		if in.ID != "" {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "start takes no id").WithField("id")
		}
		req = apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: in.Address, Public: in.Public, HostKey: in.HostKey,
			Name: in.Name, GroupIDs: in.GroupIDs}
		if err := req.Validate(); err != nil {
			return R{}, err
		}
		out.Impact = apiv1.ReachEnrollment{Schema: apiv1.SchemaReachEnrollment, Address: req.Address, Public: req.Public,
			HostKey: apiv1.NormalizeFingerprint(req.HostKey), Name: req.Name, GroupIDs: req.GroupIDs, State: apiv1.ReachEnrollDialing}
		if req.HostKey == "" {
			out.Warnings = append(out.Warnings, "no host_key: the first key that answers at the address is enrolled; confirm its fingerprint before approving")
		}
	case ReachEnrollCancel:
		if err := checkID(in.ID, apiv1.PrefixReachEnrollment, "id"); err != nil {
			return R{}, err
		}
		if err := get(ctx, c, "/api/v1/reach/enrollments/"+esc(in.ID), nil, &out.Impact); err != nil {
			return R{}, err
		}
	default:
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "action must be start or cancel").WithField("action")
	}
	key := in
	key.Mode, key.Confirmation = "", ""
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, nil, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(false)
		return out, nil
	}
	if in.Confirmation != "" {
		if _, err := m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	var res apiv1.ReachEnrollment
	if in.Action == ReachEnrollStart {
		err = send(ctx, c, http.MethodPost, "/api/v1/reach/enrollments", 0, req, &res)
	} else {
		err = send(ctx, c, http.MethodDelete, "/api/v1/reach/enrollments/"+esc(in.ID), 0, nil, &res)
	}
	if err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	if in.Action == ReachEnrollStart {
		out.Next = "The controller now dials " + res.Address + ". Check eridian_reach_enrollments for id " + res.ID +
			" until it is enrolled, then approve the new server after confirming its fingerprint with the user."
	}
	return out, nil
}

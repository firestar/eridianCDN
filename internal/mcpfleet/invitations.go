package mcpfleet

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Enrollment invitations (card W4): single-use tokens a new server passes
// to `eridian enroll --token`. The controller stores only a hash; the
// token is in the create result once and never again (nor in any log:
// mcpserver logs tool metadata only).

// InvitationListInput pages invitations.
type InvitationListInput struct {
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// InvitationChangeInput creates or revokes an invitation.
type InvitationChangeInput struct {
	Action       string `json:"action" jsonschema:"create (returns the token once) or revoke (an unused invitation)"`
	InvitationID string `json:"invitation_id,omitempty" jsonschema:"revoke: the invitation (inv_...)"`
	Label        string `json:"label,omitempty" jsonschema:"create: a note shown in the list, e.g. the server it is for"`
	ExpiresIn    int64  `json:"expires_in_seconds,omitempty" jsonschema:"create: lifetime in seconds (300-604800, default 3600)"`
	Mode         string `json:"mode,omitempty"`
	Confirmation string `json:"confirmation,omitempty"`
}

// InvitationImpact is what an invitation change does.
type InvitationImpact struct {
	Action           string            `json:"action"`
	Invitation       *apiv1.Invitation `json:"invitation,omitempty" jsonschema:"revoke: the invitation now"`
	Label            string            `json:"label,omitempty"`
	ExpiresInSeconds int64             `json:"expires_in_seconds,omitempty"`
	Change           string            `json:"change"`
}

// maxInvitationScan bounds the pages a revoke preview reads to find the
// invitation (the API has no single-invitation read).
const maxInvitationScan = 20

func (m *module) invitations(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_invitations", Title: "Enrollment invitations", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "List enrollment invitations: label, state (active, used, expired, revoked), creator, expiry and the node that used it. " +
			"Tokens are never shown here (only once, when created with eridian_invitation_change). Paginated.",
		Schema: mcpserver.PageSchema,
	}, func(ctx context.Context, c *mcpserver.Call, in InvitationListInput) (mcpserver.Page[apiv1.Invitation], error) {
		p, err := mcpserver.ListControllerPage[apiv1.Invitation](ctx, c.Controller, "/api/v1/invitations", nil, in.Cursor, in.Limit)
		for i := range p.Items {
			p.Items[i].Token = "" // never set on lists; kept out regardless
		}
		return p, err
	})
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_invitation_change", Title: "Create or revoke an invitation", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Description: "Create a single-use enrollment invitation or revoke an unused one. Preview first (default), then apply with the " +
			"confirmation. create returns the token exactly once: give it to the user for `eridian enroll --token <token>` on the new " +
			"server and do not repeat or store it; it cannot be read again. A server enrolled with it waits for approval " +
			"(eridian_fleet_action approve) and then stays held until released.",
		Schema: func(in *jsonschema.Schema) {
			enum(in, "action", ActionCreate, "revoke")
			maxLen(in, 64, "invitation_id")
			maxLen(in, 128, "label")
			lo, hi := 0.0, float64(apiv1.MaxInvitationTTL.Seconds())
			in.Properties["expires_in_seconds"].Minimum, in.Properties["expires_in_seconds"].Maximum = &lo, &hi
			modeSchema(in)
		},
	}, m.invitationChange)
}

// findInvitation pages the invitations for id.
func findInvitation(ctx context.Context, c *mcpserver.Call, id string) (apiv1.Invitation, error) {
	cursor := ""
	for i := 0; i < maxInvitationScan; i++ {
		q := url.Values{"limit": {strconv.Itoa(mcpserver.MaxPageLimit)}}
		setIf(q, "after", cursor)
		var p apiv1.Page[apiv1.Invitation]
		if err := get(ctx, c, "/api/v1/invitations", q, &p); err != nil {
			return apiv1.Invitation{}, err
		}
		for _, inv := range p.Items {
			if inv.ID == id {
				inv.Token = ""
				return inv, nil
			}
		}
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	return apiv1.Invitation{}, apiv1.Errorf(apiv1.CodeNotFound, "invitation %s not found", id).WithField("invitation_id")
}

func (m *module) invitationChange(ctx context.Context, c *mcpserver.Call, in InvitationChangeInput) (ChangeResult[InvitationImpact, apiv1.Invitation], error) {
	type R = ChangeResult[InvitationImpact, apiv1.Invitation]
	const tool = "eridian_invitation_change"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	imp := InvitationImpact{Action: in.Action}
	var req apiv1.InvitationRequest
	switch in.Action {
	case ActionCreate:
		if in.InvitationID != "" {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "create takes no invitation_id").WithField("invitation_id")
		}
		req = apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: in.Label, ExpiresIn: in.ExpiresIn}
		if err := req.Validate(); err != nil {
			if e, ok := err.(*apiv1.Error); ok && e.Field == "expires_in" {
				return R{}, e.WithField("expires_in_seconds")
			}
			return R{}, err
		}
		imp.Label, imp.ExpiresInSeconds = in.Label, int64(req.TTL().Seconds())
		imp.Change = "create a single-use enrollment invitation valid for " + req.TTL().String() + "; the token is shown once"
	case "revoke":
		if in.Label != "" || in.ExpiresIn != 0 {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "revoke takes only invitation_id").WithField("label")
		}
		if err := checkID(in.InvitationID, apiv1.PrefixInvite, "invitation_id"); err != nil {
			return R{}, err
		}
	default:
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "action must be create or revoke").WithField("action")
	}
	key := in
	key.Mode, key.Confirmation = "", ""
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	state := ""
	if in.Action == "revoke" {
		inv, err := findInvitation(ctx, c, in.InvitationID)
		if err != nil {
			return R{}, err
		}
		imp.Invitation, state = &inv, string(inv.State)
		switch inv.State {
		case apiv1.InvitationActive:
			imp.Change = "revoke the invitation: its token stops working at once"
		case apiv1.InvitationUsed:
			return R{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "invitation %s was already used by %s; revoke the node instead "+
				"(eridian_fleet_action revoke)", inv.ID, inv.NodeID).WithField("invitation_id")
		default:
			imp.Change = "none: the invitation is already " + string(inv.State)
		}
		if g != nil && g.state != state {
			return R{}, apiv1.Errorf(apiv1.CodeConflict, "invitation %s changed since the preview (now %s): preview again", inv.ID, inv.State).
				WithField("invitation_id")
		}
	}
	out := R{Mode: mode, RequiresConfirmation: true, Impact: imp}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, nil, state)
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(false)
		return out, nil
	}
	if g == nil {
		return R{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "apply needs the confirmation from a preview of exactly these arguments").
			WithField("confirmation")
	}
	var res apiv1.Invitation
	if in.Action == ActionCreate {
		err = send(ctx, c, http.MethodPost, "/api/v1/invitations", 0, req, &res)
	} else {
		err = send(ctx, c, http.MethodDelete, "/api/v1/invitations/"+esc(in.InvitationID), 0, nil, &res)
	}
	if err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	if in.Action == ActionCreate {
		out.Next = "Give the token to the user once for `eridian enroll --token <token>` on the new server; it is not shown again. " +
			"Then compare the server's fingerprint and approve it with eridian_fleet_action."
	}
	return out, nil
}

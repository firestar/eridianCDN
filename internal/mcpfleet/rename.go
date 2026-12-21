package mcpfleet

import (
	"context"
	"net/http"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Node rename (card W4): PUT /api/v1/nodes/{id}/name. The edge host label
// derives from the name (apiv1.EdgeLabel), so renaming an edge changes the
// host name clients are redirected to under each zone's edge domain.

// NodeRenameInput renames one node.
type NodeRenameInput struct {
	NodeID           string  `json:"node_id" jsonschema:"the server (node_...)"`
	Name             string  `json:"name" jsonschema:"new name: 1-128 characters on one line, unique among servers (case-insensitive)"`
	ExpectedRevision *uint64 `json:"expected_revision,omitempty" jsonschema:"the node's revision the rename is based on; default: the current one"`
	Mode             string  `json:"mode,omitempty"`
	Confirmation     string  `json:"confirmation,omitempty"`
}

// NodeRenameImpact is the rename and its effect on edge host names.
type NodeRenameImpact struct {
	NodeID        string `json:"node_id"`
	Revision      uint64 `json:"revision"`
	From          string `json:"from"`
	To            string `json:"to"`
	EdgeLabelFrom string `json:"edge_label_from,omitempty" jsonschema:"DNS label of the server's edge host names now"`
	EdgeLabelTo   string `json:"edge_label_to,omitempty" jsonschema:"DNS label after the rename"`
	Edge          bool   `json:"edge" jsonschema:"the server has the edge role"`
	Serving       bool   `json:"serving" jsonschema:"lookups may route clients to it now"`
	Change        string `json:"change"`
}

func (m *module) nodeRename(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_node_rename", Title: "Rename a server", Group: mcpserver.GroupFleet, Permissions: writePerms, Idempotent: true,
		Description: "Rename a server (its operator-facing name; ID, host name and certificate stay). Names follow `eridian enroll --name`: " +
			"1-128 characters on one line, not another server's name. An edge's host label derives from its name when the name is a " +
			"DNS label, so renaming an edge changes <name>.<edge domain> that lookups redirect clients to: renaming a serving edge is " +
			"disruptive (clients and certificates must cover the new host name). Preview first (default), then apply with the confirmation.",
		Schema: func(in *jsonschema.Schema) {
			maxLen(in, 64, "node_id")
			maxLen(in, 128, "name")
			modeSchema(in)
		},
	}, m.nodeRenameTool)
}

func (m *module) nodeRenameTool(ctx context.Context, c *mcpserver.Call, in NodeRenameInput) (ChangeResult[NodeRenameImpact, apiv1.NodeIdentity], error) {
	type R = ChangeResult[NodeRenameImpact, apiv1.NodeIdentity]
	const tool = "eridian_node_rename"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if err := checkID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return R{}, err
	}
	req := apiv1.NodeRename{Schema: apiv1.SchemaNodeRename, Name: in.Name}
	if err := req.Validate(); err != nil {
		return R{}, err
	}
	key := struct{ NodeID, Name string }{in.NodeID, in.Name}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	base := "/api/v1/nodes/" + esc(in.NodeID)
	var n apiv1.NodeIdentity
	if err := get(ctx, c, base, nil, &n); err != nil {
		return R{}, err
	}
	if in.ExpectedRevision != nil && *in.ExpectedRevision != n.Revision {
		return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the node is at revision %d, not %d: read it again", n.Revision,
			*in.ExpectedRevision).WithField("expected_revision")
	}
	if g != nil && g.revs[n.ID] != n.Revision {
		return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the node changed since the preview (now revision %d): preview again", n.Revision)
	}
	next := n
	next.Name = in.Name
	imp := NodeRenameImpact{NodeID: n.ID, Revision: n.Revision, From: n.Name, To: in.Name, EdgeLabelFrom: apiv1.EdgeLabel(n),
		EdgeLabelTo: apiv1.EdgeLabel(next), Edge: slices.Contains(n.Roles, apiv1.RoleEdge), Serving: n.Serving()}
	var h apiv1.NodeHealth
	if err := get(ctx, c, base+"/health", nil, &h); err == nil {
		imp.Serving = h.Eligible
	}
	out := R{Mode: mode, RequiresConfirmation: true, Impact: imp}
	switch {
	case n.Name == in.Name:
		imp.Change = "none: the server already has this name"
	case imp.Edge && imp.EdgeLabelFrom != imp.EdgeLabelTo:
		imp.Change = "rename; edge host names change from " + imp.EdgeLabelFrom + ".<edge domain> to " + imp.EdgeLabelTo + ".<edge domain>"
		if imp.EdgeLabelTo == "" {
			imp.Change = "rename; the server loses its edge host names (neither name nor host name is a DNS label)"
		}
		out.Warnings = append(out.Warnings, "lookups redirect clients to the new edge host name once the change is delivered; DNS "+
			"and certificates for <edge label>.<edge domain> must cover it")
		if imp.Serving {
			out.Disruptive, out.DisruptiveReasons = true, []string{"the serving edge's host name changes"}
		}
	default:
		imp.Change = "rename (edge host names unchanged)"
	}
	out.Impact = imp
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{n.ID: n.Revision}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(out.Disruptive)
		return out, nil
	}
	if g == nil {
		if out.Disruptive {
			return R{}, errNeedConfirmation(out.DisruptiveReasons)
		}
		return R{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "apply needs the confirmation from a preview of exactly these arguments").
			WithField("confirmation")
	}
	var res apiv1.NodeIdentity
	if err := send(ctx, c, http.MethodPut, base+"/name", n.Revision, req, &res); err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	return out, nil
}

package mcpfleet

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Share lifecycle and operator actions (card W4): create and delete
// shares, batch membership assignment (POST /api/v1/shares/{id}/assignments)
// and the conflict/version actions members execute (GET/POST
// /api/v1/shares/{id}/actions, GET .../actions/{action}).

// ShareChangeInput creates, deletes or (re)assigns a share.
type ShareChangeInput struct {
	Action           string                      `json:"action" jsonschema:"create, delete or assign"`
	ShareID          string                      `json:"share_id,omitempty" jsonschema:"delete, assign: the share (share_...)"`
	Name             string                      `json:"name,omitempty" jsonschema:"create: share name"`
	Description      string                      `json:"description,omitempty" jsonschema:"create: description"`
	Policy           *apiv1.SharePolicy          `json:"policy,omitempty" jsonschema:"create: sync policy (default: continuous, unlimited, 14 days / 10 versions retained); change later with eridian_share_update"`
	Assign           []apiv1.ShareAssignmentItem `json:"assign,omitempty" jsonschema:"assign: memberships to create or replace (node_id, role, node-local path, paused)"`
	Remove           []string                    `json:"remove,omitempty" jsonschema:"assign: nodes whose membership is removed (node_...); their files stay on the node"`
	ExpectedRevision *uint64                     `json:"expected_revision,omitempty" jsonschema:"delete: the share's revision the change is based on; default: the current one"`
	Mode             string                      `json:"mode,omitempty"`
	Confirmation     string                      `json:"confirmation,omitempty"`
}

// MembershipChange is what an assignment does to one node.
type MembershipChange struct {
	NodeID string `json:"node_id"`
	Change string `json:"change" jsonschema:"create, replace, unchanged, remove or not_member"`
	Detail string `json:"detail,omitempty"`
}

// ShareChangeImpact is a share change.
type ShareChangeImpact struct {
	Action   string             `json:"action"`
	Current  *apiv1.Share       `json:"current,omitempty"`
	Proposed any                `json:"proposed,omitempty" jsonschema:"the request that will be sent"`
	Members  int                `json:"members,omitempty" jsonschema:"delete: memberships the share has (deleting is refused while it has any)"`
	Changes  []MembershipChange `json:"changes,omitempty"`
	Change   string             `json:"change"`
}

// ShareChangeResult is the controller's answer.
type ShareChangeResult struct {
	Share      *apiv1.Share                 `json:"share,omitempty"`
	Deleted    bool                         `json:"deleted,omitempty"`
	Assignment *apiv1.ShareAssignmentResult `json:"assignment,omitempty"`
}

// ShareActionsInput reads a share's operator actions.
type ShareActionsInput struct {
	ShareID  string `json:"share_id"`
	ActionID string `json:"action_id,omitempty" jsonschema:"one action (sact_...); empty: every action of the share, newest first"`
}

// ShareActionsOutput is one action or the list.
type ShareActionsOutput struct {
	Action *apiv1.ShareActionRecord  `json:"action,omitempty"`
	Items  []apiv1.ShareActionRecord `json:"items,omitempty"`
}

// ShareActionInput asks a member to restore a retained version or resolve
// a conflict it reported.
type ShareActionInput struct {
	ShareID      string `json:"share_id"`
	NodeID       string `json:"node_id" jsonschema:"the receiving member that executes it (node_...)"`
	Kind         string `json:"kind" jsonschema:"restore (a retained version) or resolve (a conflict)"`
	Path         string `json:"path" jsonschema:"share-relative file path"`
	VersionID    string `json:"version_id,omitempty" jsonschema:"restore: the retained version (from eridian_share_conflicts include_versions)"`
	ConflictID   string `json:"conflict_id,omitempty" jsonschema:"resolve: the conflict (from eridian_share_conflicts)"`
	Resolution   string `json:"resolution,omitempty" jsonschema:"resolve: which copy wins"`
	Mode         string `json:"mode,omitempty"`
	Confirmation string `json:"confirmation,omitempty"`
}

func (m *module) shareLifecycle(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_change", Title: "Create, delete or assign a share", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Destructive: true,
		Description: "Create a share (a replicated folder: name, description, optional sync policy), delete one (refused while it has " +
			"memberships; files on nodes are kept), or assign it: create, replace and remove many memberships in one all-or-nothing " +
			"change (assign: [{node_id, role, path, paused}], remove: [node IDs]). Preview first (default): per node whether the " +
			"membership is created, replaced, unchanged or removed; deleting, removing and replacing memberships are disruptive. " +
			"Single memberships: eridian_share_member; policy edits: eridian_share_update.",
		Schema: func(in *jsonschema.Schema) {
			modeSchema(in)
			enum(in, "action", ActionCreate, ActionDelete, "assign")
			maxLen(in, 64, "share_id")
			maxLen(in, 128, "name")
			maxLen(in, 1024, "description")
			n := apiv1.MaxShareBatch
			in.Properties["assign"].MaxItems, in.Properties["remove"].MaxItems = &n, &n
		},
	}, m.shareChange)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_actions", Title: "Restore and resolve requests", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "List a share's restore and conflict-resolve requests newest first (member, kind, path, state pending/done/failed, " +
			"message, who asked), or show one by action_id.",
		Schema: func(in *jsonschema.Schema) { maxLen(in, 64, "share_id", "action_id") },
	}, shareActions)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_action", Title: "Restore a version or resolve a conflict", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Destructive: true,
		Description: "Ask a receiving member to restore a retained version of a file or resolve a conflict it reported. The member " +
			"executes it with its next snapshot and the result replicates to the other members as a normal edit, replacing their " +
			"current copy: disruptive. Preview first (default), confirm with the user, then apply. Find versions and conflicts with " +
			"eridian_share_conflicts; follow progress with eridian_share_actions.",
		Schema: func(in *jsonschema.Schema) {
			modeSchema(in)
			enum(in, "kind", string(apiv1.ActionRestore), string(apiv1.ActionResolve))
			enum(in, "resolution", string(apiv1.ResolveKeepBoth), string(apiv1.ResolveKeepCurrent), string(apiv1.ResolveKeepCopy))
			maxLen(in, 64, "share_id", "node_id", "version_id", "conflict_id")
			maxLen(in, 4096, "path")
		},
	}, m.shareAction)
}

// maxMemberScan bounds the membership pages an assignment preview reads.
const maxMemberScan = 20

// shareMembers reads every membership of share (bounded).
func allMembers(ctx context.Context, c *mcpserver.Call, shareID string) (map[string]apiv1.ShareMember, error) {
	out := map[string]apiv1.ShareMember{}
	cursor := ""
	for i := 0; i < maxMemberScan; i++ {
		q := url.Values{"limit": {strconv.Itoa(mcpserver.MaxPageLimit)}}
		setIf(q, "after", cursor)
		var p apiv1.Page[apiv1.ShareMember]
		if err := get(ctx, c, "/api/v1/shares/"+esc(shareID)+"/members", q, &p); err != nil {
			return nil, err
		}
		for _, mb := range p.Items {
			out[mb.NodeID] = mb
		}
		if p.NextCursor == "" {
			return out, nil
		}
		cursor = p.NextCursor
	}
	return nil, apiv1.Errorf(apiv1.CodeResourceExhausted, "share %s has more than %d memberships; assign through the console",
		shareID, maxMemberScan*mcpserver.MaxPageLimit).WithField("share_id")
}

func (m *module) shareChange(ctx context.Context, c *mcpserver.Call, in ShareChangeInput) (ChangeResult[ShareChangeImpact, ShareChangeResult], error) {
	type R = ChangeResult[ShareChangeImpact, ShareChangeResult]
	const tool = "eridian_share_change"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	create := in.Action == ActionCreate
	switch in.Action {
	case ActionCreate:
		if in.ShareID != "" {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "create takes no share_id").WithField("share_id")
		}
		if len(in.Assign)+len(in.Remove) > 0 {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "create takes no assign or remove: create, then assign").WithField("assign")
		}
	case ActionDelete, "assign":
		if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
			return R{}, err
		}
		if in.Name != "" || in.Description != "" || in.Policy != nil {
			return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "%s takes no name, description or policy (edit with eridian_share_update)", in.Action).
				WithField("name")
		}
		if in.Action == ActionDelete && len(in.Assign)+len(in.Remove) > 0 {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "delete takes no assign or remove").WithField("assign")
		}
	default:
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "action must be create, delete or assign").WithField("action")
	}
	key := in
	key.Mode, key.Confirmation, key.ExpectedRevision = "", "", nil
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	imp := ShareChangeImpact{Action: in.Action}
	revs := map[string]uint64{}
	var why []string
	var shareReq apiv1.ShareRequest
	var assign apiv1.ShareAssignment
	switch in.Action {
	case ActionCreate:
		shareReq = apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: in.Name, Description: in.Description, Policy: in.Policy}
		if err := shareReq.Validate(); err != nil {
			return R{}, err
		}
		imp.Proposed, imp.Change = shareReq, "create share "+in.Name+" (no members yet: assign nodes next)"
	default:
		var sh apiv1.Share
		if err := get(ctx, c, "/api/v1/shares/"+esc(in.ShareID), nil, &sh); err != nil {
			return R{}, err
		}
		imp.Current, revs["share"] = &sh, sh.Revision
		if in.ExpectedRevision != nil && *in.ExpectedRevision != sh.Revision {
			return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the share is at revision %d, not %d: read it again", sh.Revision,
				*in.ExpectedRevision).WithField("expected_revision")
		}
		members, err := allMembers(ctx, c, in.ShareID)
		if err != nil {
			return R{}, err
		}
		if in.Action == ActionDelete {
			imp.Members, imp.Change = len(members), "delete share "+sh.Name+" (files on nodes are kept)"
			why = append(why, "deletes the share")
			break
		}
		assign = apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment, Assign: in.Assign, Remove: in.Remove}
		if err := assign.Validate(); err != nil {
			return R{}, err
		}
		imp.Proposed = assign
		var created, replaced, removed int
		for _, it := range in.Assign {
			cur, ok := members[it.NodeID]
			revs[it.NodeID] = cur.Revision
			ch := MembershipChange{NodeID: it.NodeID, Change: "create", Detail: fmt.Sprintf("%s at %s", it.Role, it.Path)}
			switch {
			case !ok:
				created++
			case cur.Role == it.Role && cur.Path == it.Path && cur.Paused == it.Paused:
				ch.Change, ch.Detail = "unchanged", ""
			default:
				replaced++
				ch.Change, ch.Detail = "replace", fmt.Sprintf("%s at %s -> %s at %s", cur.Role, cur.Path, it.Role, it.Path)
				if cur.Paused != it.Paused {
					ch.Detail += fmt.Sprintf(" (paused %t -> %t)", cur.Paused, it.Paused)
				}
			}
			imp.Changes = append(imp.Changes, ch)
		}
		for _, id := range in.Remove {
			cur, ok := members[id]
			revs[id] = cur.Revision
			if !ok {
				imp.Changes = append(imp.Changes, MembershipChange{NodeID: id, Change: "not_member"})
				continue
			}
			removed++
			imp.Changes = append(imp.Changes, MembershipChange{NodeID: id, Change: "remove", Detail: "stops syncing " + cur.Path + "; files stay"})
		}
		imp.Change = fmt.Sprintf("%d membership(s) created, %d replaced, %d removed", created, replaced, removed)
		if replaced > 0 {
			why = append(why, "replacing memberships changes what nodes sync")
		}
		if removed > 0 {
			why = append(why, "removed members stop syncing the share")
		}
	}
	if g != nil {
		for k, v := range revs {
			if g.revs[k] != v {
				return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the share or a membership changed since the preview (%s): preview again", k)
			}
		}
	}
	out := R{Mode: mode, RequiresConfirmation: true, Impact: imp, Disruptive: len(why) > 0, DisruptiveReasons: why}
	if in.Action == ActionDelete && imp.Members > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("the share has %d membership(s): the controller refuses deleting it until they are removed "+
			"(action assign with remove)", imp.Members))
	}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, revs, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(out.Disruptive)
		return out, nil
	}
	if g == nil {
		if out.Disruptive {
			return R{}, errNeedConfirmation(why)
		}
		return R{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "apply needs the confirmation from a preview of exactly these arguments").
			WithField("confirmation")
	}
	var res ShareChangeResult
	switch {
	case create:
		var sh apiv1.Share
		err = send(ctx, c, http.MethodPost, "/api/v1/shares", 0, shareReq, &sh)
		res.Share = &sh
	case in.Action == ActionDelete:
		err = send(ctx, c, http.MethodDelete, "/api/v1/shares/"+esc(in.ShareID), revs["share"], nil, nil)
		res.Deleted = err == nil
	default:
		var ar apiv1.ShareAssignmentResult
		err = send(ctx, c, http.MethodPost, "/api/v1/shares/"+esc(in.ShareID)+"/assignments", 0, assign, &ar)
		res.Assignment = &ar
	}
	if err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	return out, nil
}

func shareActions(ctx context.Context, c *mcpserver.Call, in ShareActionsInput) (ShareActionsOutput, error) {
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return ShareActionsOutput{}, err
	}
	base := "/api/v1/shares/" + esc(in.ShareID) + "/actions"
	if in.ActionID != "" {
		if err := checkID(in.ActionID, apiv1.PrefixShareAction, "action_id"); err != nil {
			return ShareActionsOutput{}, err
		}
		var rec apiv1.ShareActionRecord
		if err := get(ctx, c, base+"/"+esc(in.ActionID), nil, &rec); err != nil {
			return ShareActionsOutput{}, err
		}
		return ShareActionsOutput{Action: &rec}, nil
	}
	var l apiv1.ShareActionList
	if err := get(ctx, c, base, nil, &l); err != nil {
		return ShareActionsOutput{}, err
	}
	return ShareActionsOutput{Items: nonNilSlice(l.Items)}, nil
}

// ShareActionImpact is the requested action.
type ShareActionImpact struct {
	Request apiv1.ShareActionRequest `json:"request"`
	Member  apiv1.ShareMember        `json:"member"`
	Change  string                   `json:"change"`
}

func (m *module) shareAction(ctx context.Context, c *mcpserver.Call, in ShareActionInput) (ChangeResult[ShareActionImpact, apiv1.ShareActionRecord], error) {
	type R = ChangeResult[ShareActionImpact, apiv1.ShareActionRecord]
	const tool = "eridian_share_action"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return R{}, err
	}
	req := apiv1.ShareActionRequest{Schema: apiv1.SchemaShareActionRequest, NodeID: in.NodeID, Kind: apiv1.ShareActionKind(in.Kind),
		Path: in.Path, VersionID: in.VersionID, ConflictID: in.ConflictID, Resolution: apiv1.ConflictResolution(in.Resolution)}
	if err := req.Validate(); err != nil {
		return R{}, err
	}
	key := in
	key.Mode, key.Confirmation = "", ""
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	var mb apiv1.ShareMember
	if err := get(ctx, c, "/api/v1/shares/"+esc(in.ShareID)+"/members/"+esc(in.NodeID), nil, &mb); err != nil {
		if notFound(err) {
			return R{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s is not a member of share %s", in.NodeID, in.ShareID).WithField("node_id")
		}
		return R{}, err
	}
	if !mb.Role.Receives() {
		return R{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "member %s is %s: only receiving members keep versions and conflicts", in.NodeID, mb.Role).
			WithField("node_id")
	}
	if g != nil && g.revs[in.NodeID] != mb.Revision {
		return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the membership changed since the preview (now revision %d): preview again", mb.Revision)
	}
	imp := ShareActionImpact{Request: req, Member: mb}
	if req.Kind == apiv1.ActionRestore {
		imp.Change = "restore version " + in.VersionID + " of " + in.Path + " on " + in.NodeID + "; it replicates to every member as the current copy"
	} else {
		imp.Change = "resolve conflict " + in.ConflictID + " of " + in.Path + " on " + in.NodeID + " (" + in.Resolution + "); the result replicates to every member"
	}
	why := []string{"replaces the current copy of " + in.Path + " on every member"}
	out := R{Mode: mode, RequiresConfirmation: true, Disruptive: true, DisruptiveReasons: why, Impact: imp}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{in.NodeID: mb.Revision}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(true)
		return out, nil
	}
	if g == nil {
		return R{}, errNeedConfirmation(why)
	}
	var rec apiv1.ShareActionRecord
	if err := send(ctx, c, http.MethodPost, "/api/v1/shares/"+esc(in.ShareID)+"/actions", 0, req, &rec); err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &rec
	out.Next = "The member executes it with its next snapshot; follow it with eridian_share_actions action_id=" + rec.Action.ID + "."
	return out, nil
}

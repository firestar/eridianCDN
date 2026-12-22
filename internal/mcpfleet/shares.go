package mcpfleet

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// ---- reads ----

// ShareListInput pages shares.
type ShareListInput struct {
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// ShareGetInput names a share.
type ShareGetInput struct {
	ShareID       string `json:"share_id"`
	MembersCursor string `json:"members_cursor,omitempty" jsonschema:"members_next_cursor from a previous call"`
	MembersLimit  int    `json:"members_limit,omitempty" jsonschema:"members per page (1-200, default 50)"`
}

// ShareGetOutput is a share with a page of its memberships.
type ShareGetOutput struct {
	Share             apiv1.Share         `json:"share"`
	Members           []apiv1.ShareMember `json:"members"`
	MembersNextCursor string              `json:"members_next_cursor,omitempty"`
	MemberStates      map[string]int      `json:"member_states" jsonschema:"members on this page by reported state"`
}

// PlacementInput asks for a share's placement, optionally under a
// proposed policy (a dry run).
type PlacementInput struct {
	ShareID  string         `json:"share_id"`
	Proposed *PlacementEdit `json:"proposed,omitempty" jsonschema:"plan this placement instead of the current one (changes nothing)"`
	// FullReplication plans copies on every receiving member.
	FullReplication bool `json:"full_replication,omitempty" jsonschema:"plan full replication (no placement policy); changes nothing"`
}

// PlacementEdit is a replica placement policy.
type PlacementEdit struct {
	Copies   int      `json:"copies" jsonschema:"copies per zone (site); 0 = every eligible receiving member keeps every file"`
	SiteIDs  []string `json:"site_ids,omitempty" jsonschema:"only members in these sites are eligible (empty = all)"`
	GroupIDs []string `json:"group_ids,omitempty" jsonschema:"only members in one of these groups are eligible (empty = all)"`
}

func (p *PlacementEdit) policy() *apiv1.SharePlacement {
	if p == nil {
		return nil
	}
	return &apiv1.SharePlacement{Copies: p.Copies, SiteIDs: p.SiteIDs, GroupIDs: p.GroupIDs}
}

// ShareListOutput is a page of shares with their live figures.
type ShareListOutput struct {
	Items      []apiv1.Share `json:"items"`
	NextCursor string        `json:"next_cursor,omitempty"`
	HasMore    bool          `json:"has_more"`
	// Stats are the listed shares' figures by share ID.
	Stats map[string]apiv1.ShareStat `json:"stats" jsonschema:"by share ID: transfer_bps (bytes/s received by members, last five minutes; absent: unknown), open conflicts, stalled_members (pending work but nothing received for five minutes)"`
	// Fleet-wide totals over every share, not only this page.
	Conflicts           *int `json:"conflicts,omitempty" jsonschema:"open conflicts over every share"`
	SharesWithConflicts *int `json:"shares_with_conflicts,omitempty" jsonschema:"shares with an open conflict, of every share"`
	StalledTransfers    *int `json:"stalled_transfers,omitempty" jsonschema:"stalled members over every share"`
}

func shareList(ctx context.Context, c *mcpserver.Call, in ShareListInput) (ShareListOutput, error) {
	q := url.Values{}
	if err := pageQuery(q, "after", in.Cursor, in.Limit); err != nil {
		return ShareListOutput{}, err
	}
	var p apiv1.SharePage
	if err := get(ctx, c, "/api/v1/shares", q, &p); err != nil {
		return ShareListOutput{}, err
	}
	if p.Stats == nil {
		p.Stats = map[string]apiv1.ShareStat{}
	}
	return ShareListOutput{Items: nonNilSlice(p.Items), NextCursor: p.NextCursor, HasMore: p.NextCursor != "", Stats: p.Stats,
		Conflicts: p.Conflicts, SharesWithConflicts: p.SharesWithConflicts, StalledTransfers: p.StalledTransfers}, nil
}

func (m *module) shares(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_list", Title: "List shares", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "List replicated folders (shares) with their sync policy (schedule, bandwidth, retention, exclusions, placement), " +
			"pause state and revision, each share's live transfer rate, open conflicts and stalled members (stats), and fleet totals of " +
			"conflicts and stalled transfers. Shares only replicate; publishing is separate. Paginated.",
		Schema: mcpserver.PageSchema,
	}, shareList)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_get", Title: "Show a share", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show one share and a page of its memberships: node, role, node-local folder, pause, revision and the state the node reported " +
			"(pending, active, paused, rejected, unavailable) with its message.",
		Schema: func(in *jsonschema.Schema) {
			lo, hi := 1.0, float64(mcpserver.MaxPageLimit)
			in.Properties["members_limit"].Minimum, in.Properties["members_limit"].Maximum = &lo, &hi
			maxLen(in, 512, "members_cursor")
			maxLen(in, 64, "share_id")
		},
	}, shareGet)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_placement", Title: "Replica placement", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show where a share's copies live: per zone (site) the members, eligible and lost ones, target and effective copies, planned bytes " +
			"against reported bytes and free space, pending replication and surplus copies. Pass proposed (or full_replication) for a dry run of another policy.",
		Schema: func(in *jsonschema.Schema) {
			placementSchema(in.Properties["proposed"])
			maxLen(in, 64, "share_id")
		},
	}, placementTool)

	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_update", Title: "Edit a share", Group: mcpserver.GroupFleet, Permissions: writePerms, Idempotent: true,
		Description: "Change selected parts of a share, leaving everything else as it is: name, description, schedule, bandwidth limits, " +
			"retention, exclusions (add/remove patterns) and replica placement. Preview first (default): shows the before/after of each changed field, " +
			"a placement dry run when placement changes, and whether it is disruptive (tighter schedule, lower bandwidth, shorter retention, new exclusions, placement).",
		Schema: func(in *jsonschema.Schema) {
			modeSchema(in)
			placementSchema(in.Properties["placement"])
			enum(in.Properties["schedule"], "mode", "continuous", "manual", "windows")
			maxLen(in, 64, "share_id")
			maxLen(in, 128, "name")
			maxLen(in, 1024, "description")
		},
	}, m.shareUpdate)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_pause", Title: "Pause or resume replication", Group: mcpserver.GroupFleet, Permissions: writePerms, Idempotent: true,
		Description: "Pause or resume a share's transfers on every member, or one membership's (node_id). Indexing continues and nothing is deleted. " +
			"Pausing is disruptive: preview, confirm with the user, then apply.",
		Schema: func(in *jsonschema.Schema) {
			modeSchema(in)
			maxLen(in, 64, "share_id", "node_id")
			maxLen(in, 256, "reason")
		},
	}, m.sharePause)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_member", Title: "Place or remove a share on a node", Group: mcpserver.GroupFleet, Permissions: writePerms, Destructive: true,
		Description: "Create or change one node's membership of a share (role and node-local folder), or remove it (action remove: the node stops " +
			"syncing that folder; its files stay on the node). Changing role or folder, pausing and removing are disruptive.",
		Schema: func(in *jsonschema.Schema) {
			modeSchema(in)
			enum(in, "action", "set", "remove")
			enum(in, "role", string(apiv1.ShareReadWrite), string(apiv1.ShareReceiveOnly), string(apiv1.ShareSendOnly))
			maxLen(in, 64, "share_id", "node_id")
			maxLen(in, apiv1.MaxLocalPathLen, "path")
		},
	}, m.shareMember)
}

func placementSchema(p *jsonschema.Schema) {
	if p == nil {
		return
	}
	lo, hi := 0.0, float64(apiv1.MaxPlacementCopies)
	p.Properties["copies"].Minimum, p.Properties["copies"].Maximum = &lo, &hi
	n := apiv1.MaxPlacementFilters
	p.Properties["site_ids"].MaxItems, p.Properties["group_ids"].MaxItems = &n, &n
}

func shareGet(ctx context.Context, c *mcpserver.Call, in ShareGetInput) (ShareGetOutput, error) {
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return ShareGetOutput{}, err
	}
	base := "/api/v1/shares/" + esc(in.ShareID)
	var out ShareGetOutput
	if err := get(ctx, c, base, nil, &out.Share); err != nil {
		return ShareGetOutput{}, err
	}
	q := url.Values{}
	if err := pageQuery(q, "after", in.MembersCursor, in.MembersLimit); err != nil {
		return ShareGetOutput{}, err
	}
	var p apiv1.Page[apiv1.ShareMember]
	if err := get(ctx, c, base+"/members", q, &p); err != nil {
		return ShareGetOutput{}, err
	}
	out.Members, out.MembersNextCursor = nonNilSlice(p.Items), p.NextCursor
	out.MemberStates = map[string]int{}
	for _, mb := range out.Members {
		st := string(apiv1.MemberPending)
		if mb.Status != nil {
			st = string(mb.Status.State)
		}
		out.MemberStates[st]++
	}
	return out, nil
}

func placementTool(ctx context.Context, c *mcpserver.Call, in PlacementInput) (apiv1.SharePlacementStatus, error) {
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return apiv1.SharePlacementStatus{}, err
	}
	if in.Proposed != nil && in.FullReplication {
		return apiv1.SharePlacementStatus{}, apiv1.NewError(apiv1.CodeInvalidArgument, "pass proposed or full_replication, not both").WithField("full_replication")
	}
	base := "/api/v1/shares/" + esc(in.ShareID) + "/placement"
	var out apiv1.SharePlacementStatus
	if in.Proposed == nil && !in.FullReplication {
		return out, get(ctx, c, base, nil, &out)
	}
	return planPlacement(ctx, c, in.ShareID, in.Proposed.policy())
}

func planPlacement(ctx context.Context, c *mcpserver.Call, shareID string, p *apiv1.SharePlacement) (apiv1.SharePlacementStatus, error) {
	req := apiv1.PlacementPlanRequest{Schema: apiv1.SchemaPlacementPlanRequest, Placement: p}
	if err := req.Validate(); err != nil {
		return apiv1.SharePlacementStatus{}, err
	}
	var out apiv1.SharePlacementStatus
	err := send(ctx, c, http.MethodPost, "/api/v1/shares/"+esc(shareID)+"/placement/plan", 0, req, &out)
	return out, err
}

// ---- share_update ----

// BandwidthEdit sets limits in bytes per second (0 = unlimited).
type BandwidthEdit struct {
	PerTransfer *uint64 `json:"per_transfer_bytes_per_second,omitempty"`
	PerNode     *uint64 `json:"per_node_bytes_per_second,omitempty"`
}

// RetentionEdit sets how many replaced versions members keep.
type RetentionEdit struct {
	Days     *int `json:"days,omitempty"`
	Versions *int `json:"versions,omitempty"`
}

// ShareUpdateInput is a scoped share edit: only fields given change.
type ShareUpdateInput struct {
	ShareID string `json:"share_id"`
	// Revision is required for apply without a confirmation.
	Revision         uint64               `json:"revision,omitempty" jsonschema:"share revision the edit is based on (from eridian_share_get)"`
	Name             *string              `json:"name,omitempty" jsonschema:"new display name, unique among shares; folders and published services are not affected"`
	Description      *string              `json:"description,omitempty"`
	Schedule         *apiv1.ShareSchedule `json:"schedule,omitempty" jsonschema:"replaces the schedule: continuous, manual, or windows (UTC HH:MM ranges)"`
	Bandwidth        *BandwidthEdit       `json:"bandwidth,omitempty"`
	Retention        *RetentionEdit       `json:"retention,omitempty"`
	AddExclusions    []string             `json:"add_exclusions,omitempty" jsonschema:"share-relative patterns to stop syncing"`
	RemoveExclusions []string             `json:"remove_exclusions,omitempty"`
	Placement        *PlacementEdit       `json:"placement,omitempty" jsonschema:"new replica placement policy"`
	FullReplication  bool                 `json:"full_replication,omitempty" jsonschema:"remove the placement policy: every receiving member keeps every file"`
	Mode             string               `json:"mode,omitempty"`
	Confirmation     string               `json:"confirmation,omitempty"`
}

// FieldChange is one changed field.
type FieldChange struct {
	Field  string `json:"field"`
	Before any    `json:"before"`
	After  any    `json:"after"`
}

// PlacementSummary is the headline of a placement status.
type PlacementSummary struct {
	Mode              string `json:"mode"`
	Copies            int    `json:"copies"`
	PlannedBytes      int64  `json:"planned_bytes"`
	FullBytes         int64  `json:"full_bytes"`
	UnderReplicated   bool   `json:"under_replicated"`
	InsufficientZones int    `json:"insufficient_zones"`
	OverCapacityNodes int    `json:"over_capacity_nodes"`
	Pending           int64  `json:"pending"`
	Zones             int    `json:"zones"`
}

func placementSummary(s apiv1.SharePlacementStatus) *PlacementSummary {
	return &PlacementSummary{Mode: string(s.Mode), Copies: s.Placement.Copies, PlannedBytes: s.PlannedBytes, FullBytes: s.FullBytes,
		UnderReplicated: s.UnderReplicated, InsufficientZones: s.InsufficientZones, OverCapacityNodes: s.OverCapacityNodes,
		Pending: s.Pending, Zones: len(s.Zones)}
}

// ShareImpact describes a share edit.
type ShareImpact struct {
	ShareID         string            `json:"share_id"`
	Name            string            `json:"name"`
	Revision        uint64            `json:"revision" jsonschema:"revision the change applies to"`
	Changes         []FieldChange     `json:"changes"`
	Members         int               `json:"members,omitempty" jsonschema:"memberships affected (first 200 counted)"`
	PlacementBefore *PlacementSummary `json:"placement_before,omitempty"`
	PlacementAfter  *PlacementSummary `json:"placement_after,omitempty"`
}

// shareUpdateKey is what a confirmation binds (everything but mode,
// confirmation and revision).
type shareUpdateKey struct {
	ShareID          string
	Name             *string
	Description      *string
	Schedule         *apiv1.ShareSchedule
	Bandwidth        *BandwidthEdit
	Retention        *RetentionEdit
	AddExclusions    []string
	RemoveExclusions []string
	Placement        *PlacementEdit
	FullReplication  bool
}

func lowerLimit(before, after uint64) bool {
	// 0 is unlimited.
	return after != 0 && (before == 0 || after < before)
}

// editShare applies in to sh's policy and reports changes and disruption.
func editShare(sh apiv1.Share, in ShareUpdateInput) (desc string, pol apiv1.SharePolicy, ch []FieldChange, why []string, err error) {
	desc, pol = sh.Description, sh.Policy
	pol.Exclusions = slices.Clone(sh.Policy.Exclusions)
	add := func(field string, before, after any) {
		ch = append(ch, FieldChange{Field: field, Before: before, After: after})
	}
	if in.Description != nil && *in.Description != desc {
		add("description", desc, *in.Description)
		desc = *in.Description
	}
	if in.Schedule != nil && digest(*in.Schedule) != digest(pol.Schedule) {
		add("policy.schedule", pol.Schedule, *in.Schedule)
		if in.Schedule.Mode != apiv1.ScheduleContinuous {
			why = append(why, fmt.Sprintf("schedule %s limits when transfers run", in.Schedule.Mode))
		}
		pol.Schedule = *in.Schedule
	}
	if b := in.Bandwidth; b != nil {
		if b.PerTransfer != nil && *b.PerTransfer != pol.Bandwidth.PerTransfer {
			add("policy.bandwidth.per_transfer_bytes_per_second", pol.Bandwidth.PerTransfer, *b.PerTransfer)
			if lowerLimit(pol.Bandwidth.PerTransfer, *b.PerTransfer) {
				why = append(why, "lower per-transfer bandwidth slows replication")
			}
			pol.Bandwidth.PerTransfer = *b.PerTransfer
		}
		if b.PerNode != nil && *b.PerNode != pol.Bandwidth.PerNode {
			add("policy.bandwidth.per_node_bytes_per_second", pol.Bandwidth.PerNode, *b.PerNode)
			if lowerLimit(pol.Bandwidth.PerNode, *b.PerNode) {
				why = append(why, "lower per-node bandwidth slows replication")
			}
			pol.Bandwidth.PerNode = *b.PerNode
		}
	}
	if rt := in.Retention; rt != nil {
		if rt.Days != nil && *rt.Days != pol.Retention.Days {
			add("policy.retention.days", pol.Retention.Days, *rt.Days)
			if *rt.Days < pol.Retention.Days {
				why = append(why, "shorter retention prunes retained versions")
			}
			pol.Retention.Days = *rt.Days
		}
		if rt.Versions != nil && *rt.Versions != pol.Retention.Versions {
			add("policy.retention.versions", pol.Retention.Versions, *rt.Versions)
			if *rt.Versions < pol.Retention.Versions {
				why = append(why, "fewer retained versions prunes older ones")
			}
			pol.Retention.Versions = *rt.Versions
		}
	}
	if len(in.AddExclusions) > 0 || len(in.RemoveExclusions) > 0 {
		before := slices.Clone(pol.Exclusions)
		for i, p := range in.RemoveExclusions {
			j := slices.Index(pol.Exclusions, p)
			if j < 0 {
				return "", pol, nil, nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "the share has no exclusion %q", p).WithField(fmt.Sprintf("remove_exclusions[%d]", i))
			}
			pol.Exclusions = slices.Delete(pol.Exclusions, j, j+1)
		}
		added := false
		for _, p := range in.AddExclusions {
			if !slices.Contains(pol.Exclusions, p) {
				pol.Exclusions = append(pol.Exclusions, p)
				added = true
			}
		}
		if !slices.Equal(before, pol.Exclusions) {
			add("policy.exclusions", nonNilSlice(before), nonNilSlice(slices.Clone(pol.Exclusions)))
		}
		if added {
			why = append(why, "new exclusions stop syncing matching paths")
		}
	}
	if in.Placement != nil && in.FullReplication {
		return "", pol, nil, nil, apiv1.NewError(apiv1.CodeInvalidArgument, "pass placement or full_replication, not both").WithField("full_replication")
	}
	var next *apiv1.SharePlacement
	switch {
	case in.Placement != nil:
		next = in.Placement.policy()
	case in.FullReplication:
	default:
		next = pol.Placement
	}
	if digest(next) != digest(pol.Placement) {
		add("policy.placement", pol.Placement, next)
		why = append(why, "placement change moves copies between members")
		pol.Placement = next
	}
	if len(pol.Exclusions) == 0 {
		pol.Exclusions = nil
	}
	if err := pol.Validate(); err != nil {
		e := err.(*apiv1.Error)
		return "", pol, nil, nil, e
	}
	return desc, pol, ch, why, nil
}

func (m *module) shareUpdate(ctx context.Context, c *mcpserver.Call, in ShareUpdateInput) (ChangeResult[ShareImpact, apiv1.Share], error) {
	type R = ChangeResult[ShareImpact, apiv1.Share]
	const tool = "eridian_share_update"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return R{}, err
	}
	key := shareUpdateKey{in.ShareID, in.Name, in.Description, in.Schedule, in.Bandwidth, in.Retention, in.AddExclusions, in.RemoveExclusions, in.Placement, in.FullReplication}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	base := "/api/v1/shares/" + esc(in.ShareID)
	var sh apiv1.Share
	if err := get(ctx, c, base, nil, &sh); err != nil {
		return R{}, err
	}
	rev, err := pickRevision(mode, g, "share", in.Revision, sh.Revision)
	if err != nil {
		return R{}, err
	}
	desc, pol, changes, why, err := editShare(sh, in)
	if err != nil {
		return R{}, err
	}
	name := sh.Name
	if in.Name != nil && *in.Name != name {
		changes = append([]FieldChange{{Field: "name", Before: name, After: *in.Name}}, changes...)
		name = *in.Name
	}
	req := apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: name, Description: desc, Policy: &pol}
	if err := req.Validate(); err != nil {
		return R{}, err
	}
	out := R{Mode: mode, Disruptive: len(why) > 0, DisruptiveReasons: why, RequiresConfirmation: len(why) > 0,
		Impact: ShareImpact{ShareID: sh.ID, Name: sh.Name, Revision: sh.Revision, Changes: changes}}
	if out.Impact.Changes == nil {
		out.Impact.Changes = []FieldChange{}
	}
	if len(changes) == 0 {
		out.Next = "Nothing to change: the share already has these settings."
		return out, nil
	}
	if mode == ModePreview {
		var mp apiv1.Page[apiv1.ShareMember]
		if err := get(ctx, c, base+"/members", url.Values{"limit": {"200"}}, &mp); err == nil {
			out.Impact.Members = len(mp.Items)
		}
		if digest(pol.Placement) != digest(sh.Policy.Placement) {
			if cur, err := get2(ctx, c, base+"/placement"); err == nil {
				out.Impact.PlacementBefore = placementSummary(cur)
			}
			plan, err := planPlacement(ctx, c, sh.ID, pol.Placement)
			if err != nil {
				return R{}, err
			}
			out.Impact.PlacementAfter = placementSummary(plan)
			if plan.InsufficientZones > 0 {
				out.Warnings = append(out.Warnings, fmt.Sprintf("%d zone(s) would have fewer available members than the copies asked for", plan.InsufficientZones))
			}
			if plan.OverCapacityNodes > 0 {
				out.Warnings = append(out.Warnings, fmt.Sprintf("%d member(s) would lack the free space for their planned bytes", plan.OverCapacityNodes))
			}
		}
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{"share": sh.Revision}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(out.Disruptive)
		return out, nil
	}
	if out.Disruptive && g == nil {
		return R{}, errNeedConfirmation(why)
	}
	var res apiv1.Share
	if err := send(ctx, c, http.MethodPut, base, rev, req, &res); err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	return out, nil
}

func get2(ctx context.Context, c *mcpserver.Call, path string) (apiv1.SharePlacementStatus, error) {
	var s apiv1.SharePlacementStatus
	err := get(ctx, c, path, nil, &s)
	return s, err
}

// ---- share_pause ----

// SharePauseInput pauses or resumes a share or one membership.
type SharePauseInput struct {
	ShareID      string `json:"share_id"`
	NodeID       string `json:"node_id,omitempty" jsonschema:"only this node's membership; omit for the whole share"`
	Paused       bool   `json:"paused" jsonschema:"true pauses transfers, false resumes them"`
	Reason       string `json:"reason,omitempty"`
	Revision     uint64 `json:"revision,omitempty" jsonschema:"share (or membership) revision; required to apply without a confirmation"`
	Mode         string `json:"mode,omitempty"`
	Confirmation string `json:"confirmation,omitempty"`
}

// PauseImpact describes a pause change.
type PauseImpact struct {
	ShareID   string `json:"share_id"`
	NodeID    string `json:"node_id,omitempty"`
	Revision  uint64 `json:"revision"`
	PausedNow bool   `json:"paused_now"`
	Paused    bool   `json:"paused"`
	Change    string `json:"change"`
	Members   int    `json:"members,omitempty" jsonschema:"memberships whose transfers stop or start (first 200 counted)"`
}

// PauseResult is the share or the membership after the change.
type PauseResult struct {
	Share  *apiv1.Share       `json:"share,omitempty"`
	Member *apiv1.ShareMember `json:"member,omitempty"`
}

func (m *module) sharePause(ctx context.Context, c *mcpserver.Call, in SharePauseInput) (ChangeResult[PauseImpact, PauseResult], error) {
	type R = ChangeResult[PauseImpact, PauseResult]
	const tool = "eridian_share_pause"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return R{}, err
	}
	if err := optID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return R{}, err
	}
	if !in.Paused && in.Reason != "" {
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "reason applies only when pausing").WithField("reason")
	}
	key := struct {
		ShareID, NodeID string
		Paused          bool
		Reason          string
	}{in.ShareID, in.NodeID, in.Paused, in.Reason}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	base := "/api/v1/shares/" + esc(in.ShareID)
	path := base + "/pause"
	imp := PauseImpact{ShareID: in.ShareID, NodeID: in.NodeID, Paused: in.Paused}
	if in.NodeID == "" {
		var sh apiv1.Share
		if err := get(ctx, c, base, nil, &sh); err != nil {
			return R{}, err
		}
		imp.Revision, imp.PausedNow = sh.Revision, sh.Paused
	} else {
		var mb apiv1.ShareMember
		mpath := base + "/members/" + esc(in.NodeID)
		if err := get(ctx, c, mpath, nil, &mb); err != nil {
			return R{}, err
		}
		imp.Revision, imp.PausedNow, path = mb.Revision, mb.Paused, mpath+"/pause"
	}
	rev, err := pickRevision(mode, g, "target", in.Revision, imp.Revision)
	if err != nil {
		return R{}, err
	}
	scope := "every member of the share"
	if in.NodeID != "" {
		scope = "membership on node " + in.NodeID
	}
	switch {
	case imp.PausedNow == in.Paused:
		imp.Change = "none: already " + map[bool]string{true: "paused", false: "running"}[in.Paused]
	case in.Paused:
		imp.Change = "pause transfers of " + scope
	default:
		imp.Change = "resume transfers of " + scope
	}
	disruptive := in.Paused && !imp.PausedNow
	out := R{Mode: mode, Disruptive: disruptive, RequiresConfirmation: disruptive, Impact: imp}
	if disruptive {
		out.DisruptiveReasons = []string{"pausing stops replication until resumed"}
	}
	if imp.PausedNow == in.Paused {
		out.Next = "Nothing to change."
		return out, nil
	}
	if mode == ModePreview {
		if in.NodeID == "" {
			var mp apiv1.Page[apiv1.ShareMember]
			if err := get(ctx, c, base+"/members", url.Values{"limit": {"200"}}, &mp); err == nil {
				out.Impact.Members = len(mp.Items)
			}
		} else {
			out.Impact.Members = 1
		}
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{"target": imp.Revision}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(disruptive)
		return out, nil
	}
	if disruptive && g == nil {
		return R{}, errNeedConfirmation(out.DisruptiveReasons)
	}
	body := apiv1.SharePause{Schema: apiv1.SchemaSharePause, Paused: in.Paused, Reason: in.Reason}
	var res PauseResult
	if in.NodeID == "" {
		res.Share = &apiv1.Share{}
		err = send(ctx, c, http.MethodPost, path, rev, body, res.Share)
	} else {
		res.Member = &apiv1.ShareMember{}
		err = send(ctx, c, http.MethodPost, path, rev, body, res.Member)
	}
	if err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	return out, nil
}

// pickRevision chooses the revision an apply is checked against: the
// confirmation's, else the caller's (required for apply), and refuses a
// stale one before calling the controller.
func pickRevision(mode string, g *grant, key string, given, current uint64) (uint64, error) {
	rev := current
	switch {
	case g != nil:
		rev = g.revs[key]
	case given != 0:
		rev = given
	case mode == ModeApply:
		return 0, apiv1.NewError(apiv1.CodeInvalidArgument, "revision (or a confirmation) is required to apply").WithField("revision")
	}
	if rev != current {
		return 0, apiv1.Errorf(apiv1.CodeRevisionMismatch, "revision %d is stale (current %d): it changed since it was read", rev, current).
			WithField("revision").WithDetail("current_revision", strconv.FormatUint(current, 10))
	}
	return rev, nil
}

// ---- share_member ----

// ShareMemberInput sets or removes one membership.
type ShareMemberInput struct {
	ShareID      string `json:"share_id"`
	NodeID       string `json:"node_id"`
	Action       string `json:"action" jsonschema:"set (create or replace) or remove"`
	Role         string `json:"role,omitempty" jsonschema:"set: read_write, receive_only or send_only (default: keep, or read_write when new)"`
	Path         string `json:"path,omitempty" jsonschema:"set: absolute node-local folder (default: keep)"`
	Paused       *bool  `json:"paused,omitempty" jsonschema:"set: start paused / pause or resume (default: keep)"`
	Revision     uint64 `json:"revision,omitempty" jsonschema:"membership revision; required to apply a change to an existing membership without a confirmation"`
	Mode         string `json:"mode,omitempty"`
	Confirmation string `json:"confirmation,omitempty"`
}

// MemberImpact describes a membership change.
type MemberImpact struct {
	ShareID  string             `json:"share_id"`
	NodeID   string             `json:"node_id"`
	NodeName string             `json:"node_name,omitempty"`
	NodeOS   string             `json:"node_os,omitempty"`
	Exists   bool               `json:"exists"`
	Revision uint64             `json:"revision,omitempty"`
	Before   *apiv1.ShareMember `json:"before,omitempty"`
	After    *apiv1.ShareMember `json:"after,omitempty" jsonschema:"absent when removed"`
	Change   string             `json:"change"`
}

// MemberResult is the membership after apply (absent when removed).
type MemberResult struct {
	Member  *apiv1.ShareMember `json:"member,omitempty"`
	Removed bool               `json:"removed"`
}

func (m *module) shareMember(ctx context.Context, c *mcpserver.Call, in ShareMemberInput) (ChangeResult[MemberImpact, MemberResult], error) {
	type R = ChangeResult[MemberImpact, MemberResult]
	const tool = "eridian_share_member"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return R{}, err
	}
	if err := checkID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return R{}, err
	}
	if in.Action == "remove" && (in.Role != "" || in.Path != "" || in.Paused != nil) {
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "remove takes no role, path or paused").WithField("action")
	}
	key := struct {
		ShareID, NodeID, Action, Role, Path string
		Paused                              *bool
	}{in.ShareID, in.NodeID, in.Action, in.Role, in.Path, in.Paused}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	var node apiv1.NodeIdentity
	if err := get(ctx, c, "/api/v1/nodes/"+esc(in.NodeID), nil, &node); err != nil {
		return R{}, err
	}
	var sh apiv1.Share
	if err := get(ctx, c, "/api/v1/shares/"+esc(in.ShareID), nil, &sh); err != nil {
		return R{}, err
	}
	mpath := "/api/v1/shares/" + esc(in.ShareID) + "/members/" + esc(in.NodeID)
	imp := MemberImpact{ShareID: in.ShareID, NodeID: in.NodeID, NodeName: node.Name, NodeOS: node.Platform.OS}
	var cur apiv1.ShareMember
	switch err := get(ctx, c, mpath, nil, &cur); {
	case err == nil:
		imp.Exists, imp.Revision, imp.Before = true, cur.Revision, &cur
	case mcpserver.IsCode(err, apiv1.CodeNotFound):
	default:
		return R{}, err
	}
	var warnings, why []string
	if node.Membership != apiv1.MembershipApproved {
		warnings = append(warnings, fmt.Sprintf("node %s is %s: it receives memberships only once approved", node.ID, node.Membership))
	}
	var req apiv1.ShareMemberRequest
	switch in.Action {
	case "remove":
		if !imp.Exists {
			return R{}, apiv1.Errorf(apiv1.CodeNotFound, "node %s holds no membership of share %s", in.NodeID, in.ShareID).WithField("node_id")
		}
		imp.Change = "remove the membership: the node stops syncing " + cur.Path + " (files stay on the node)"
		why = append(why, "removing a membership stops replication on that node")
	case "set":
		req = apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest, Role: apiv1.ShareRole(in.Role), Path: in.Path}
		if imp.Exists {
			req.Paused = cur.Paused
			if req.Role == "" {
				req.Role = cur.Role
			}
			if req.Path == "" {
				req.Path = cur.Path
			}
		} else if req.Role == "" {
			req.Role = apiv1.ShareReadWrite
		}
		if in.Paused != nil {
			req.Paused = *in.Paused
		}
		if req.Path == "" {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "path is required for a new membership").WithField("path")
		}
		if err := req.Validate(); err != nil {
			return R{}, err
		}
		after := apiv1.ShareMember{Schema: apiv1.SchemaShareMember, ShareID: in.ShareID, NodeID: in.NodeID, Role: req.Role, Path: req.Path,
			OS: node.Platform.OS, Paused: req.Paused}
		imp.After = &after
		switch {
		case !imp.Exists:
			imp.Change = fmt.Sprintf("place share %s on %s at %s as %s", sh.Name, node.Name, req.Path, req.Role)
		case cur.Role == req.Role && cur.Path == req.Path && cur.Paused == req.Paused:
			imp.Change = "none: the membership already has these settings"
		default:
			imp.Change = "change the membership"
			if cur.Role != req.Role {
				why = append(why, fmt.Sprintf("role %s -> %s changes what the node sends and applies", cur.Role, req.Role))
			}
			if cur.Path != req.Path {
				why = append(why, "a new folder is indexed and synced from scratch; the old one stops syncing")
			}
			if req.Paused && !cur.Paused {
				why = append(why, "pausing stops replication on that node")
			}
		}
	default:
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "action must be set or remove").WithField("action")
	}
	rev := uint64(0)
	if imp.Exists {
		if rev, err = pickRevision(mode, g, "member", in.Revision, cur.Revision); err != nil {
			return R{}, err
		}
	} else if g != nil && g.revs["member"] != 0 {
		return R{}, apiv1.NewError(apiv1.CodeRevisionMismatch, "the membership was removed since the preview").WithField("node_id")
	}
	out := R{Mode: mode, Disruptive: len(why) > 0, DisruptiveReasons: why, RequiresConfirmation: len(why) > 0, Impact: imp, Warnings: warnings}
	if strings.HasPrefix(imp.Change, "none") {
		out.Next = "Nothing to change."
		return out, nil
	}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{"member": imp.Revision}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(out.Disruptive)
		return out, nil
	}
	if out.Disruptive && g == nil {
		return R{}, errNeedConfirmation(why)
	}
	var res MemberResult
	if in.Action == "remove" {
		if err := send(ctx, c, http.MethodDelete, mpath, rev, nil, nil); err != nil {
			return R{}, err
		}
		res.Removed = true
	} else {
		res.Member = &apiv1.ShareMember{}
		if err := send(ctx, c, http.MethodPut, mpath, rev, req, res.Member); err != nil {
			return R{}, err
		}
	}
	out.Applied, out.Result = true, &res
	return out, nil
}

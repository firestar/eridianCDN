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

// Read tools for the playground APIs (card MCP-PG-F): file versions and
// the decisions that settled them (PG3), conflicts and retained versions
// with their decisions (card 24 + PG3), placement what-if (PG6) and
// per-server catch-up (PG7). All read-only; the what-if is a dry run.

// ---- PG3: files, versions and decisions ----

// ShareFilesInput names a share and optionally one path.
type ShareFilesInput struct {
	ShareID string `json:"share_id"`
	Path    string `json:"path,omitempty" jsonschema:"one share-relative path (e.g. docs/a.txt): also list every member's copy with its version, relation to the newest and the last decision"`
	State   string `json:"state,omitempty" jsonschema:"only files in this state across the members"`
	Cursor  string `json:"cursor,omitempty"`
	Limit   int    `json:"limit,omitempty" jsonschema:"paths per page (1-200, default 50), most recently changed first; total counts all"`
}

// ShareFilesOutput is a page of a share's reported files.
type ShareFilesOutput struct {
	apiv1.ShareFiles
	Matched    int    `json:"matched" jsonschema:"listed files in the state asked for, over every page"`
	NextCursor string `json:"next_cursor,omitempty"`
	HasMore    bool   `json:"has_more"`
}

// ShareConflictsInput lists a share's conflicts, optionally with retained
// versions.
type ShareConflictsInput struct {
	ShareID         string `json:"share_id"`
	NodeID          string `json:"node_id,omitempty" jsonschema:"only this member's conflicts (and retained versions)"`
	Path            string `json:"path,omitempty" jsonschema:"only this share-relative path (a conflict matches its path or its copy path)"`
	IncludeVersions bool   `json:"include_versions,omitempty" jsonschema:"also list retained (replaced or deleted) versions"`
	Cursor          string `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page of conflicts"`
	VersionsCursor  string `json:"versions_cursor,omitempty" jsonschema:"versions.next_cursor of the previous page of retained versions (with include_versions)"`
	Limit           int    `json:"limit,omitempty" jsonschema:"conflicts and versions per page each (1-200, default 50)"`
}

// RetainedVersions is a page of retained versions.
type RetainedVersions struct {
	Total int                 `json:"total" jsonschema:"retained versions matching node_id/path (all, not only those listed)"`
	Bytes int64               `json:"bytes" jsonschema:"their size in bytes"`
	Items []apiv1.NodeVersion `json:"items"`
	// NextCursor continues the versions (versions_cursor).
	NextCursor string `json:"next_cursor,omitempty"`
}

// ShareConflictsOutput is a share's open conflicts and retained versions
// with the decision behind each.
type ShareConflictsOutput struct {
	ShareID string `json:"share_id"`
	// ConflictsTotal counts every open conflict the members reported;
	// ConflictsMatched those matching node_id/path.
	ConflictsTotal   int                  `json:"conflicts_total" jsonschema:"every open conflict the members reported"`
	ConflictsMatched int                  `json:"conflicts_matched" jsonschema:"conflicts matching node_id/path (before limit)"`
	Conflicts        []apiv1.NodeConflict `json:"conflicts"`
	NextCursor       string               `json:"next_cursor,omitempty" jsonschema:"continues the conflicts (cursor)"`
	HasMore          bool                 `json:"has_more" jsonschema:"more conflicts or more retained versions follow"`
	Versions         *RetainedVersions    `json:"versions,omitempty"`
	// Rules counts the listed conflicts and versions by decision rule
	// (follows, conflict, edit_beats_delete, merged, mirror, restored;
	// "unrecorded" when an older agent sent no decision), WinnerBy the
	// tie-breaks of concurrent ones.
	Rules    map[string]int `json:"rules" jsonschema:"listed items by decision rule; unrecorded = no decision reported"`
	WinnerBy map[string]int `json:"winner_by,omitempty" jsonschema:"listed concurrent decisions by tie-break (content_over_delete, later_mtime, larger_hash)"`
}

// ---- PG6: placement what-if ----

// WhatIfServers adds hypothetical receiving servers to a site.
type WhatIfServers struct {
	SiteID   string   `json:"site_id"`
	Count    int      `json:"count" jsonschema:"hypothetical receiving servers to add to this site"`
	GroupIDs []string `json:"group_ids,omitempty" jsonschema:"groups they would join (matters for a policy's group filter)"`
}

// PlacementWhatIfInput asks what a policy would store with hypothetical
// servers added, and how other copy counts compare.
type PlacementWhatIfInput struct {
	ShareID string `json:"share_id"`
	// Placement is the policy to plan; omitted = the share's current one.
	Placement       *PlacementEdit  `json:"placement,omitempty" jsonschema:"policy to plan (omit: the share's current policy)"`
	FullReplication bool            `json:"full_replication,omitempty" jsonschema:"plan full replication (no placement policy)"`
	ExtraServers    []WhatIfServers `json:"extra_servers,omitempty" jsonschema:"hypothetical servers per site (at most 64 sites, 1024 servers in total)"`
	CompareCopies   []int           `json:"compare_copies,omitempty" jsonschema:"copy counts to compare with the same filters and servers (0 = full replication), each once"`
}

// ---- PG7: catch-up ----

// ShareCatchupInput names a share and optionally one member.
type ShareCatchupInput struct {
	ShareID string `json:"share_id"`
	NodeID  string `json:"node_id,omitempty" jsonschema:"only this member's row, with every remaining file it reported"`
	Cursor  string `json:"cursor,omitempty"`
	Limit   int    `json:"limit,omitempty" jsonschema:"member rows per page (1-200, default 50), most behind first; totals count every member"`
}

// ShareCatchupOutput is a page of a share's catch-up rows.
type ShareCatchupOutput struct {
	apiv1.ShareCatchupStatus
	NextCursor string `json:"next_cursor,omitempty"`
	HasMore    bool   `json:"has_more"`
}

// NodeCatchupInput names a server.
type NodeCatchupInput struct {
	NodeID string `json:"node_id"`
}

func (m *module) playground(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_files", Title: "File versions across servers", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show a share's contested and recently changed files across its members (most recently changed first): per path whether every " +
			"member holds the same version (in_sync), some are behind, or concurrent versions are still unsettled, with the newest version vector. " +
			"Pass path for one file: every member's copy with its version, relation to the newest (latest, ancestor, concurrent) and the decision " +
			"that settled it (rule follows/conflict/edit_beats_delete/merged/mirror/restored, winner_by). Members report a bounded set, so this is " +
			"not every file: eridian_share_file_list lists them all. Filter by state. Paginated.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			enum(in, "state", string(apiv1.FileInSync), string(apiv1.FileBehind), string(apiv1.FileConcurrent))
			maxLen(in, 64, "share_id")
			maxLen(in, apiv1.MaxLocalPathLen, "path")
		},
	}, shareFiles)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_conflicts", Title: "Conflicts and retained versions", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "List a share's open conflicts (the winner stays at the path, the other version is kept as a conflict copy) and, with " +
			"include_versions, its retained replaced or deleted versions, each with the decision behind it (rule, winner_by, both versions) " +
			"and counts by rule. Filter by node_id or path. Restore a version or resolve a conflict with eridian_share_action (cluster.edit). Paginated: conflicts and versions each have their own cursor.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			maxLen(in, 512, "versions_cursor")
			maxLen(in, 64, "share_id", "node_id")
			maxLen(in, apiv1.MaxLocalPathLen, "path")
		},
	}, shareConflicts)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_placement_whatif", Title: "Placement what-if", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Dry run, changes nothing: plan a share's placement as if hypothetical receiving servers joined some sites (extra_servers), " +
			"under the current policy, another one (placement) or full replication, and compare copy counts (compare_copies): per zone " +
			"available servers, effective copies, insufficient zones, planned bytes per server and in total, copies kept of each file.",
		Schema: func(in *jsonschema.Schema) {
			placementSchema(in.Properties["placement"])
			maxLen(in, 64, "share_id")
			xs := in.Properties["extra_servers"]
			n := apiv1.MaxPlacementFilters
			xs.MaxItems = &n
			lo, hi := 1.0, float64(apiv1.MaxWhatIfServers)
			xs.Items.Properties["count"].Minimum, xs.Items.Properties["count"].Maximum = &lo, &hi
			maxLen(xs.Items, 64, "site_id")
			g := apiv1.MaxPlacementFilters
			xs.Items.Properties["group_ids"].MaxItems = &g
			cc := in.Properties["compare_copies"]
			k := apiv1.MaxPlacementCopies + 1
			cc.MaxItems = &k
			clo, chi := 0.0, float64(apiv1.MaxPlacementCopies)
			cc.Items.Minimum, cc.Items.Maximum = &clo, &chi
		},
	}, placementWhatIf)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_catchup", Title: "Share catch-up", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show how far each member of a share is behind its sources, most behind first: status (caught_up, syncing, behind, offline, " +
			"sending, unknown), files/bytes/chunks still to fetch, staged chunks kept for resume, versions behind and how many intermediate " +
			"versions it will skip, what changed since an offline member was last seen, running transfers and progress. Totals count every member. Paginated.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			maxLen(in, 64, "share_id", "node_id")
		},
	}, shareCatchup)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_node_catchup", Title: "Server catch-up", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show one server's catch-up row in each of its shares (most behind first): status, what it still has to fetch, versions " +
			"behind and to skip, staged chunks, running transfers, plus its connectivity and last heartbeat.",
		Schema: func(in *jsonschema.Schema) { maxLen(in, 64, "node_id") },
	}, nodeCatchup)
}

// optPath validates an optional share-relative path argument locally.
func optPath(p string) error {
	if p == "" {
		return nil
	}
	if err := apiv1.ValidatePath(p); err != nil {
		return err.(*apiv1.Error).WithField("path")
	}
	return nil
}

func shareFiles(ctx context.Context, c *mcpserver.Call, in ShareFilesInput) (ShareFilesOutput, error) {
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return ShareFilesOutput{}, err
	}
	if err := optPath(in.Path); err != nil {
		return ShareFilesOutput{}, err
	}
	if _, err := mcpserver.PageLimit(in.Limit); err != nil {
		return ShareFilesOutput{}, err
	}
	q := url.Values{}
	setIf(q, "path", in.Path)
	var out ShareFilesOutput
	if err := get(ctx, c, "/api/v1/shares/"+esc(in.ShareID)+"/files", q, &out.ShareFiles); err != nil {
		return ShareFilesOutput{}, err
	}
	items := out.Items
	if in.State != "" {
		items = slices.DeleteFunc(items, func(f apiv1.ShareFile) bool { return string(f.State) != in.State })
	}
	p, err := mcpserver.PaginateSlice(items, in.Cursor, in.Limit)
	if err != nil {
		return ShareFilesOutput{}, err
	}
	out.Items, out.Matched, out.NextCursor, out.HasMore = p.Items, len(items), p.NextCursor, p.HasMore
	return out, nil
}

func shareConflicts(ctx context.Context, c *mcpserver.Call, in ShareConflictsInput) (ShareConflictsOutput, error) {
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return ShareConflictsOutput{}, err
	}
	if err := optID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return ShareConflictsOutput{}, err
	}
	if err := optPath(in.Path); err != nil {
		return ShareConflictsOutput{}, err
	}
	if _, err := mcpserver.PageLimit(in.Limit); err != nil {
		return ShareConflictsOutput{}, err
	}
	if in.VersionsCursor != "" && !in.IncludeVersions {
		return ShareConflictsOutput{}, apiv1.NewError(apiv1.CodeInvalidArgument, "versions_cursor needs include_versions").WithField("versions_cursor")
	}
	base := "/api/v1/shares/" + esc(in.ShareID)
	var cf apiv1.ShareConflicts
	if err := get(ctx, c, base+"/conflicts", nil, &cf); err != nil {
		return ShareConflictsOutput{}, err
	}
	out := ShareConflictsOutput{ShareID: in.ShareID, ConflictsTotal: cf.Total, Conflicts: []apiv1.NodeConflict{},
		Rules: map[string]int{}, WinnerBy: map[string]int{}}
	count := func(d *apiv1.VersionDecision) {
		if d == nil {
			out.Rules["unrecorded"]++
			return
		}
		out.Rules[string(d.Rule)]++
		if d.WinnerBy != "" {
			out.WinnerBy[string(d.WinnerBy)]++
		}
	}
	matched := slices.DeleteFunc(cf.Items, func(x apiv1.NodeConflict) bool {
		return (in.NodeID != "" && x.NodeID != in.NodeID) || (in.Path != "" && x.Path != in.Path && x.CopyPath != in.Path)
	})
	cp, err := mcpserver.PaginateSlice(matched, in.Cursor, in.Limit)
	if err != nil {
		return ShareConflictsOutput{}, err
	}
	out.ConflictsMatched, out.Conflicts, out.NextCursor, out.HasMore = len(matched), cp.Items, cp.NextCursor, cp.HasMore
	for _, x := range cp.Items {
		count(x.Decision)
	}
	if in.IncludeVersions {
		q := url.Values{}
		setIf(q, "node_id", in.NodeID)
		setIf(q, "path", in.Path)
		var vs apiv1.ShareVersions
		if err := get(ctx, c, base+"/versions", q, &vs); err != nil {
			return ShareConflictsOutput{}, err
		}
		vp, err := mcpserver.PaginateSlice(vs.Items, in.VersionsCursor, in.Limit)
		if err != nil {
			return ShareConflictsOutput{}, err.(*apiv1.Error).WithField("versions_cursor")
		}
		rv := &RetainedVersions{Total: vs.Total, Bytes: vs.Bytes, Items: vp.Items, NextCursor: vp.NextCursor}
		out.HasMore = out.HasMore || vp.HasMore
		for _, v := range rv.Items {
			count(v.Decision)
		}
		out.Versions = rv
	}
	if len(out.WinnerBy) == 0 {
		out.WinnerBy = nil
	}
	return out, nil
}

func placementWhatIf(ctx context.Context, c *mcpserver.Call, in PlacementWhatIfInput) (apiv1.PlacementWhatIf, error) {
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return apiv1.PlacementWhatIf{}, err
	}
	if in.Placement != nil && in.FullReplication {
		return apiv1.PlacementWhatIf{}, apiv1.NewError(apiv1.CodeInvalidArgument, "pass placement or full_replication, not both").WithField("full_replication")
	}
	req := apiv1.PlacementWhatIfRequest{Schema: apiv1.SchemaPlacementWhatIfRequest, Placement: in.Placement.policy(),
		CompareCopies: in.CompareCopies}
	for _, x := range in.ExtraServers {
		req.ExtraServers = append(req.ExtraServers, apiv1.PlacementExtraServers{SiteID: x.SiteID, Count: x.Count, GroupIDs: x.GroupIDs})
	}
	if err := req.Validate(); err != nil {
		return apiv1.PlacementWhatIf{}, err
	}
	base := "/api/v1/shares/" + esc(in.ShareID)
	if in.Placement == nil && !in.FullReplication {
		// The share's current policy (nil = full replication).
		var sh apiv1.Share
		if err := get(ctx, c, base, nil, &sh); err != nil {
			return apiv1.PlacementWhatIf{}, err
		}
		req.Placement = sh.Policy.Placement
	}
	var out apiv1.PlacementWhatIf
	err := send(ctx, c, http.MethodPost, base+"/placement/whatif", 0, req, &out)
	return out, err
}

func shareCatchup(ctx context.Context, c *mcpserver.Call, in ShareCatchupInput) (ShareCatchupOutput, error) {
	if err := checkID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return ShareCatchupOutput{}, err
	}
	if err := optID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return ShareCatchupOutput{}, err
	}
	if _, err := mcpserver.PageLimit(in.Limit); err != nil {
		return ShareCatchupOutput{}, err
	}
	q := url.Values{}
	setIf(q, "node_id", in.NodeID)
	var out ShareCatchupOutput
	if err := get(ctx, c, "/api/v1/shares/"+esc(in.ShareID)+"/catchup", q, &out.ShareCatchupStatus); err != nil {
		return ShareCatchupOutput{}, err
	}
	p, err := mcpserver.PaginateSlice(out.Items, in.Cursor, in.Limit)
	if err != nil {
		return ShareCatchupOutput{}, err
	}
	out.Items, out.Sources, out.NextCursor, out.HasMore = p.Items, nonNilSlice(out.Sources), p.NextCursor, p.HasMore
	return out, nil
}

func nodeCatchup(ctx context.Context, c *mcpserver.Call, in NodeCatchupInput) (apiv1.NodeCatchupStatus, error) {
	if err := checkID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return apiv1.NodeCatchupStatus{}, err
	}
	var out apiv1.NodeCatchupStatus
	if err := get(ctx, c, "/api/v1/nodes/"+esc(in.NodeID)+"/catchup", nil, &out); err != nil {
		return apiv1.NodeCatchupStatus{}, err
	}
	out.Items = nonNilSlice(out.Items)
	return out, nil
}

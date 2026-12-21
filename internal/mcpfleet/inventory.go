package mcpfleet

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// NodeRow is one server in the inventory.
type NodeRow struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Hostname        string     `json:"hostname"`
	OS              string     `json:"os"`
	Arch            string     `json:"arch"`
	Roles           []string   `json:"roles"`
	SiteID          string     `json:"site_id,omitempty"`
	GroupIDs        []string   `json:"group_ids,omitempty"`
	Membership      string     `json:"membership" jsonschema:"pending, approved, revoked or decommissioned"`
	Delivery        string     `json:"delivery" jsonschema:"held (default after enrollment), active or draining"`
	Maintenance     bool       `json:"maintenance"`
	Version         string     `json:"version"`
	Fingerprint     string     `json:"fingerprint"`
	Revision        uint64     `json:"revision" jsonschema:"node revision; write tools check it"`
	Connectivity    string     `json:"connectivity"`
	Status          string     `json:"status,omitempty"`
	LastHeartbeatAt *time.Time `json:"last_heartbeat_at,omitempty"`
	InSync          bool       `json:"in_sync"`
	Eligible        bool       `json:"eligible" jsonschema:"lookups may route clients to it now"`
	ReachMode       string     `json:"reach_mode,omitempty" jsonschema:"node_dials (server dials the controller) or controller_dials"`
	// Last heartbeat over a connection the server opened / the controller opened.
	LastNodeDialedAt       *time.Time `json:"last_node_dialed_at,omitempty"`
	LastControllerDialedAt *time.Time `json:"last_controller_dialed_at,omitempty"`
	Shares                 int        `json:"shares" jsonschema:"share memberships held"`
}

func nodeRow(n apiv1.NodeIdentity, h apiv1.NodeHealth, shares int) NodeRow {
	roles := make([]string, len(n.Roles))
	for i, r := range n.Roles {
		roles[i] = string(r)
	}
	return NodeRow{ID: n.ID, Name: n.Name, Hostname: n.Hostname, OS: n.Platform.OS, Arch: n.Platform.Arch, Roles: roles,
		SiteID: n.SiteID, GroupIDs: n.GroupIDs, Membership: string(n.Membership), Delivery: string(n.Delivery),
		Maintenance: n.Maintenance, Version: n.Version, Fingerprint: n.Fingerprint, Revision: n.Revision,
		Connectivity: string(h.Connectivity), Status: string(h.Status), LastHeartbeatAt: h.LastHeartbeatAt,
		InSync: h.InSync, Eligible: h.Eligible, Shares: shares, ReachMode: string(h.ReachMode),
		LastNodeDialedAt: h.LastNodeDialedAt, LastControllerDialedAt: h.LastControllerDialedAt}
}

// FleetListInput filters the inventory.
type FleetListInput struct {
	Q            string `json:"q,omitempty" jsonschema:"substring of name, hostname, ID or fingerprint"`
	SiteID       string `json:"site_id,omitempty" jsonschema:"site ID, or none for nodes without a site"`
	GroupID      string `json:"group_id,omitempty"`
	ShareID      string `json:"share_id,omitempty" jsonschema:"only nodes holding a membership of this share"`
	Membership   string `json:"membership,omitempty"`
	Delivery     string `json:"delivery,omitempty"`
	Maintenance  *bool  `json:"maintenance,omitempty"`
	Connectivity string `json:"connectivity,omitempty"`
	Role         string `json:"role,omitempty"`
	Version      string `json:"version,omitempty"`
	OS           string `json:"os,omitempty"`
	Reach        string `json:"reach,omitempty" jsonschema:"node_dials or controller_dials"`
	Cursor       string `json:"cursor,omitempty"`
	Limit        int    `json:"limit,omitempty"`
}

// FleetListOutput is one inventory page with fleet-wide counts.
type FleetListOutput struct {
	Items      []NodeRow         `json:"items"`
	NextCursor string            `json:"next_cursor,omitempty"`
	HasMore    bool              `json:"has_more"`
	Matching   int               `json:"matching" jsonschema:"nodes matching the filter across all pages"`
	Total      int               `json:"total" jsonschema:"every node except decommissioned ones"`
	Counts     apiv1.FleetCounts `json:"counts"`
	Versions   []string          `json:"versions"`
}

// NodeGetInput names a node.
type NodeGetInput struct {
	NodeID string `json:"node_id"`
}

// NodeGetOutput is one node with health, memberships and the services it
// is selected by.
type NodeGetOutput struct {
	Node        apiv1.NodeIdentity           `json:"node"`
	Health      *apiv1.NodeHealth            `json:"health,omitempty"`
	Memberships []apiv1.ShareMember          `json:"memberships"`
	Services    []apiv1.NodeServicePlacement `json:"services"`
	Warnings    []string                     `json:"warnings,omitempty"`
}

// EnrollmentInput bounds the enrollment report.
type EnrollmentInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"pending nodes and remote enrollments to list (1-200, default 50)"`
}

// PendingNode is a node awaiting approval.
type PendingNode struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Hostname    string    `json:"hostname"`
	OS          string    `json:"os"`
	Arch        string    `json:"arch"`
	Roles       []string  `json:"roles"`
	Version     string    `json:"version"`
	Fingerprint string    `json:"fingerprint" jsonschema:"key fingerprint the user must confirm on the node before approving"`
	Revision    uint64    `json:"revision"`
	EnrolledAt  time.Time `json:"enrolled_at"`
}

// RemoteEnrollmentRow is a Eridian-initiated enrollment.
type RemoteEnrollmentRow struct {
	ID          string    `json:"id"`
	Target      string    `json:"target"`
	Transport   string    `json:"transport"`
	State       string    `json:"state"`
	Step        string    `json:"step,omitempty"`
	Attempts    int       `json:"attempts"`
	MaxAttempts int       `json:"max_attempts"`
	NodeID      string    `json:"node_id,omitempty"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	ErrorCode   string    `json:"error_code,omitempty"`
	Error       string    `json:"error,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// EnrollmentOutput summarizes enrollment.
type EnrollmentOutput struct {
	Counts            apiv1.FleetCounts     `json:"counts"`
	Pending           []PendingNode         `json:"pending"`
	PendingMore       bool                  `json:"pending_more" jsonschema:"more pending nodes exist; use eridian_fleet_list membership=pending"`
	Remote            []RemoteEnrollmentRow `json:"remote_enrollments"`
	RemoteMore        bool                  `json:"remote_more"`
	RemoteUnavailable string                `json:"remote_unavailable,omitempty"`
	Next              string                `json:"next,omitempty"`
}

var (
	membershipEnum   = []string{"pending", "approved", "revoked", "decommissioned"}
	deliveryEnum     = []string{"held", "active", "draining"}
	connectivityEnum = []string{"unknown", "online", "stale", "offline"}
)

func (m *module) inventory(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_fleet_list", Title: "List servers", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "List enrolled servers (nodes) with membership, delivery, maintenance, connectivity, version, revision and share count, " +
			"plus fleet-wide counts. Filter by text, site, group, share, membership, delivery, maintenance, connectivity, role, version, OS " +
			"or reach mode (who opens the control connection). " +
			"Paginated: pass next_cursor back as cursor.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			enum(in, "membership", membershipEnum...)
			enum(in, "delivery", deliveryEnum...)
			enum(in, "connectivity", connectivityEnum...)
			enum(in, "role", "agent", "lookup", "edge")
			enum(in, "os", "linux", "windows")
			enum(in, "reach", "node_dials", "controller_dials")
			maxLen(in, 128, "q", "site_id", "group_id", "share_id")
			maxLen(in, 64, "version")
		},
	}, fleetList)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_node_get", Title: "Show a server", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show one node: identity (roles, platform, site, groups, fingerprint, revision), live health (connectivity, checks, " +
			"applied config revision, in-flight requests, eligibility), its share memberships with their reported state, and the published services selecting it.",
		Schema: func(in *jsonschema.Schema) { maxLen(in, 64, "node_id") },
	}, nodeGet)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_enrollment_status", Title: "Enrollment status", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Report enrollment: fleet counts by membership and delivery, nodes waiting for approval with the fingerprints to confirm, " +
			"and Eridian-initiated (remote) enrollments with their progress and errors. Enrolled nodes stay held until released.",
		Schema: func(in *jsonschema.Schema) { mcpserver.PageSchema(in) },
	}, enrollmentStatus)
}

func fleetQuery(in FleetListInput) (url.Values, error) {
	q := url.Values{}
	for _, f := range []struct{ id, prefix, field string }{{in.GroupID, apiv1.PrefixGroup, "group_id"}, {in.ShareID, apiv1.PrefixShare, "share_id"}} {
		if err := optID(f.id, f.prefix, f.field); err != nil {
			return nil, err
		}
	}
	if in.SiteID != "" && in.SiteID != apiv1.FleetSiteNone {
		if err := checkID(in.SiteID, apiv1.PrefixSite, "site_id"); err != nil {
			return nil, err
		}
	}
	setIf(q, "q", in.Q)
	setIf(q, "site", in.SiteID)
	setIf(q, "group", in.GroupID)
	setIf(q, "share", in.ShareID)
	setIf(q, "membership", in.Membership)
	setIf(q, "delivery", in.Delivery)
	setIf(q, "connectivity", in.Connectivity)
	setIf(q, "role", in.Role)
	setIf(q, "version", in.Version)
	setIf(q, "os", in.OS)
	setIf(q, "reach", in.Reach)
	if in.Maintenance != nil {
		q.Set("maintenance", strconv.FormatBool(*in.Maintenance))
	}
	return q, nil
}

func fleetList(ctx context.Context, c *mcpserver.Call, in FleetListInput) (FleetListOutput, error) {
	q, err := fleetQuery(in)
	if err != nil {
		return FleetListOutput{}, err
	}
	if err := pageQuery(q, "after", in.Cursor, in.Limit); err != nil {
		return FleetListOutput{}, err
	}
	var p apiv1.FleetPage
	if err := get(ctx, c, "/api/v1/fleet", q, &p); err != nil {
		return FleetListOutput{}, err
	}
	out := FleetListOutput{Items: make([]NodeRow, 0, len(p.Items)), NextCursor: p.NextCursor, HasMore: p.NextCursor != "",
		Matching: p.Matching, Total: p.Total, Counts: p.Counts, Versions: p.Versions}
	if out.Versions == nil {
		out.Versions = []string{}
	}
	for _, it := range p.Items {
		out.Items = append(out.Items, nodeRow(it.Node, it.Health, it.Shares))
	}
	return out, nil
}

func nodeGet(ctx context.Context, c *mcpserver.Call, in NodeGetInput) (NodeGetOutput, error) {
	if err := checkID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return NodeGetOutput{}, err
	}
	base := "/api/v1/nodes/" + esc(in.NodeID)
	var out NodeGetOutput
	if err := get(ctx, c, base, nil, &out.Node); err != nil {
		return NodeGetOutput{}, err
	}
	var h apiv1.NodeHealth
	if err := get(ctx, c, base+"/health", nil, &h); err == nil {
		out.Health = &h
	} else {
		out.Warnings = append(out.Warnings, "health unavailable: "+codeOf(err))
	}
	var ms apiv1.Page[apiv1.ShareMember]
	if err := get(ctx, c, base+"/shares", nil, &ms); err != nil {
		out.Warnings = append(out.Warnings, "memberships unavailable: "+codeOf(err))
	}
	out.Memberships = nonNilSlice(ms.Items)
	var sv apiv1.Page[apiv1.NodeServicePlacement]
	if err := get(ctx, c, base+"/services", nil, &sv); err != nil {
		out.Warnings = append(out.Warnings, "published services unavailable: "+codeOf(err))
	}
	out.Services = nonNilSlice(sv.Items)
	return out, nil
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func enrollmentStatus(ctx context.Context, c *mcpserver.Call, in EnrollmentInput) (EnrollmentOutput, error) {
	n, err := mcpserver.PageLimit(in.Limit)
	if err != nil {
		return EnrollmentOutput{}, err
	}
	var p apiv1.FleetPage
	if err := get(ctx, c, "/api/v1/fleet", url.Values{"membership": {"pending"}, "limit": {strconv.Itoa(n)}}, &p); err != nil {
		return EnrollmentOutput{}, err
	}
	out := EnrollmentOutput{Counts: p.Counts, Pending: []PendingNode{}, PendingMore: p.NextCursor != "", Remote: []RemoteEnrollmentRow{}}
	for _, it := range p.Items {
		nd := it.Node
		roles := make([]string, len(nd.Roles))
		for i, r := range nd.Roles {
			roles[i] = string(r)
		}
		out.Pending = append(out.Pending, PendingNode{ID: nd.ID, Name: nd.Name, Hostname: nd.Hostname, OS: nd.Platform.OS,
			Arch: nd.Platform.Arch, Roles: roles, Version: nd.Version, Fingerprint: nd.Fingerprint, Revision: nd.Revision, EnrolledAt: nd.EnrolledAt})
	}
	var re apiv1.Page[apiv1.RemoteEnrollment]
	switch err := get(ctx, c, "/api/v1/remote-enrollments", url.Values{"limit": {strconv.Itoa(n)}}, &re); {
	case err == nil:
	case notFound(err):
		out.RemoteUnavailable = "remote enrollment is not enabled on this controller"
	case mcpserver.IsCode(err, apiv1.CodePermissionDenied), mcpserver.IsCode(err, apiv1.CodeUnauthenticated):
		return EnrollmentOutput{}, err
	default:
		out.RemoteUnavailable = "remote enrollments unavailable: " + codeOf(err)
	}
	out.RemoteMore = re.NextCursor != ""
	for _, e := range re.Items {
		out.Remote = append(out.Remote, RemoteEnrollmentRow{ID: e.ID, Target: e.Target, Transport: string(e.Transport), State: string(e.State),
			Step: redactText(e.Step), Attempts: e.Attempts, MaxAttempts: e.MaxAttempts, NodeID: e.NodeID, Fingerprint: e.Fingerprint,
			ErrorCode: string(e.ErrorCode), Error: redactText(e.Error), UpdatedAt: e.UpdatedAt})
	}
	if len(out.Pending) > 0 {
		out.Next = "Ask the user to compare each pending node's fingerprint with `eridian node status` on that host, then " +
			"approve with eridian_fleet_action action approve, passing the fingerprint they confirmed. Approved nodes stay held until released."
	}
	return out, nil
}

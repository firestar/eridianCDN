package mcpfleet

import (
	"context"
	"net/url"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// TransferListInput filters replication transfer links.
type TransferListInput struct {
	ShareID  string `json:"share_id,omitempty" jsonschema:"only links between members of this share, plus each member's backlog"`
	NodeID   string `json:"node_id,omitempty" jsonschema:"only links into or out of this node"`
	SiteID   string `json:"site_id,omitempty" jsonschema:"only links touching this site (none: nodes without a site)"`
	FromSite string `json:"from_site,omitempty"`
	ToSite   string `json:"to_site,omitempty"`
	State    string `json:"state,omitempty"`
	Cursor   string `json:"cursor,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	// Sites lists site-to-site links (GET /api/v1/telemetry/site-links)
	// instead of node-to-node links.
	Sites bool `json:"sites,omitempty" jsonschema:"list site-to-site links (aggregated per site pair) instead of node links; takes site_id, from_site, to_site, state, cursor, limit but no share_id or node_id"`
}

// MemberBacklog is one share member's replication backlog.
type MemberBacklog struct {
	NodeID     string `json:"node_id"`
	Name       string `json:"name,omitempty"`
	SiteID     string `json:"site_id,omitempty"`
	Role       string `json:"role"`
	State      string `json:"state"`
	Pending    int64  `json:"pending" jsonschema:"paths still waiting for replication work"`
	Surplus    int64  `json:"surplus"`
	Files      int64  `json:"files"`
	Bytes      int64  `json:"bytes"`
	Lost       bool   `json:"lost,omitempty"`
	LostReason string `json:"lost_reason,omitempty"`
}

// ShareBacklog totals a share's backlog.
type ShareBacklog struct {
	ShareID         string          `json:"share_id"`
	Pending         int64           `json:"pending"`
	Surplus         int64           `json:"surplus"`
	UnderReplicated bool            `json:"under_replicated"`
	Members         []MemberBacklog `json:"members"`
}

// TransferListOutput is a page of directional links (receiver's view)
// and, for a share, its backlog.
type TransferListOutput struct {
	Items      []apiv1.LinkHealth `json:"items"`
	Counts     apiv1.LinkCounts   `json:"counts" jsonschema:"links per state over every match"`
	NextCursor string             `json:"next_cursor,omitempty"`
	HasMore    bool               `json:"has_more"`
	Untracked  uint64             `json:"untracked,omitempty"`
	Backlog    *ShareBacklog      `json:"backlog,omitempty"`
}

// TelemetryInput selects a history.
type TelemetryInput struct {
	Scope         string `json:"scope" jsonschema:"fleet, node, link (node to node), site_link, services (live rates), shares (live rates) or events (latency incidents)"`
	Range         string `json:"range,omitempty" jsonschema:"15m (one-minute buckets for fleet and node), 1h (default), 6h or 24h (histories only)"`
	NodeID        string `json:"node_id,omitempty" jsonschema:"scope node"`
	From          string `json:"from,omitempty" jsonschema:"scope link: sending node ID; site_link: site ID or none"`
	To            string `json:"to,omitempty" jsonschema:"scope link: receiving node ID; site_link: site ID or none"`
	IncludePoints bool   `json:"include_points,omitempty" jsonschema:"also return every bucket (default: totals only)"`
	Cursor        string `json:"cursor,omitempty" jsonschema:"scope events: next_cursor of the previous page"`
	Limit         int    `json:"limit,omitempty" jsonschema:"scope events: page size"`
}

// Totals sums a history's buckets.
type Totals struct {
	Buckets          int     `json:"buckets"`
	MissingBuckets   int     `json:"missing_buckets"`
	Requests         uint64  `json:"requests"`
	Bytes            uint64  `json:"bytes"`
	Errors           uint64  `json:"errors"`
	CacheHits        uint64  `json:"cache_hits,omitempty"`
	CacheMisses      uint64  `json:"cache_misses,omitempty"`
	ReplicatedFiles  uint64  `json:"replicated_files,omitempty"`
	ReplicatedBytes  uint64  `json:"replicated_bytes,omitempty"`
	ReplicationFails uint64  `json:"replication_failures,omitempty"`
	MeanLatencyMs    float64 `json:"mean_latency_ms"`
	// WorstP95Ms: percentiles of buckets cannot be summed, so this is the
	// highest one.
	WorstP95Ms   *float64 `json:"worst_latency_p95_ms,omitempty" jsonschema:"highest p95 latency of any bucket; absent when no server sent latency histograms"`
	CacheBypass  uint64   `json:"cache_bypass,omitempty"`
	LastDiskUsed float64  `json:"last_disk_used_ratio,omitempty"`
	LastInFlight int64    `json:"last_in_flight,omitempty"`
	LastCPU      *float64 `json:"last_cpu_ratio,omitempty" jsonschema:"0-1, last bucket that has one (fleet: mean over reporting servers)"`
	LastMem      *float64 `json:"last_mem_ratio,omitempty" jsonschema:"0-1, last bucket that has one (fleet: mean over reporting servers)"`
	// Cache sync between edges and cache written to shares.
	CacheSyncOut      uint64 `json:"cache_sync_out,omitempty" jsonschema:"fills announced to peer edges"`
	CacheSyncIn       uint64 `json:"cache_sync_in,omitempty" jsonschema:"entries stored from peer edges"`
	CacheSyncDropped  uint64 `json:"cache_sync_dropped,omitempty" jsonschema:"announcements and pulls lost"`
	PeerHits          uint64 `json:"peer_hits,omitempty" jsonschema:"cache hits served from entries a peer filled (part of cache_hits)"`
	CacheShareWritten uint64 `json:"cache_share_written,omitempty" jsonschema:"fills written to a share"`
	CacheShareHits    uint64 `json:"cache_share_hits,omitempty" jsonschema:"cache hits served from share copies (part of cache_hits)"`
	CacheShareDropped uint64 `json:"cache_share_dropped,omitempty" jsonschema:"share writes lost"`
	CacheShareEvicted uint64 `json:"cache_share_evicted,omitempty" jsonschema:"files removed over the share's cache size limit"`
}

// FleetInfo is the fleet history's headline.
type FleetInfo struct {
	Nodes       int                   `json:"nodes"`
	Reporting   int                   `json:"reporting"`
	ClockSkewed int                   `json:"clock_skewed"`
	Links       int                   `json:"links"`
	LinkStates  apiv1.LinkCounts      `json:"link_states"`
	Dropped     uint64                `json:"dropped"`
	Reach       *apiv1.FleetReach     `json:"reach,omitempty" jsonschema:"servers per reach mode with the newest heartbeat per direction"`
	Sites       []apiv1.SiteTelemetry `json:"sites,omitempty"`
}

// TelemetryOutput is a summarized history.
type TelemetryOutput struct {
	Scope         string               `json:"scope"`
	Range         string               `json:"range"`
	BucketSeconds int                  `json:"bucket_seconds"`
	Totals        Totals               `json:"totals"`
	Fleet         *FleetInfo           `json:"fleet,omitempty"`
	Node          *apiv1.NodeTelemetry `json:"node,omitempty" jsonschema:"node history header (points only with include_points)"`
	Link          *apiv1.LinkHealth    `json:"link,omitempty"`
	NodePoints    []apiv1.NodePoint    `json:"node_points,omitempty"`
	LinkPoints    []apiv1.LinkPoint    `json:"link_points,omitempty"`
	// Live figures (scopes services, shares, events).
	ServiceRates *apiv1.ServiceRates `json:"service_rates,omitempty" jsonschema:"scope services: request rate and egress per service over the last five minutes"`
	ShareRates   *apiv1.ShareRates   `json:"share_rates,omitempty" jsonschema:"scope shares: receive rate per share over the last five minutes"`
	Events       *apiv1.CDNEventPage `json:"events,omitempty" jsonschema:"scope events: site latency incidents, newest first"`
}

func (m *module) transfers(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_transfer_list", Title: "Replication transfers", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show replication traffic between nodes: each directional link's health as seen by the receiver (state, requests, failures, bytes, " +
			"latency, last error) with counts per state. With share_id, only links between that share's members, plus each member's backlog " +
			"(pending paths, surplus copies, reported files and bytes). With sites, site-to-site links aggregated per site pair instead. Paginated.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			enum(in, "state", string(apiv1.LinkHealthy), string(apiv1.LinkDegraded), string(apiv1.LinkFailing), string(apiv1.LinkIdle), string(apiv1.LinkUnknown))
			maxLen(in, 64, "share_id", "node_id", "site_id", "from_site", "to_site")
		},
	}, transferList)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_telemetry", Title: "Telemetry history", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Read request, latency (mean and p95), cache (hits, bypass, sync between edges, copies in shares), replication, disk, CPU, " +
			"memory and in-flight history over 15m, 1h, 6h or 24h for the fleet (with servers per reach mode), one node, one node-to-node link " +
			"or one site-to-site link. Returns totals over the range (and every bucket with include_points). Missing buckets mean no report, not zero. " +
			"Scopes services and shares return live rates per service (requests/s, egress) and per share (bytes/s received); events " +
			"returns site latency incidents (open, escalate, recover) newest first, paginated.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			enum(in, "scope", "fleet", "node", "link", "site_link", "services", "shares", "events")
			enum(in, "range", string(apiv1.Range15m), string(apiv1.Range1h), string(apiv1.Range6h), string(apiv1.Range24h))
			maxLen(in, 64, "node_id", "from", "to")
		},
	}, telemetryTool)
}

func siteArg(v, field string) error {
	if v == "" || v == apiv1.FleetSiteNone {
		return nil
	}
	return checkID(v, apiv1.PrefixSite, field)
}

func transferList(ctx context.Context, c *mcpserver.Call, in TransferListInput) (TransferListOutput, error) {
	if err := optID(in.ShareID, apiv1.PrefixShare, "share_id"); err != nil {
		return TransferListOutput{}, err
	}
	if err := optID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return TransferListOutput{}, err
	}
	for _, s := range [][2]string{{in.SiteID, "site_id"}, {in.FromSite, "from_site"}, {in.ToSite, "to_site"}} {
		if err := siteArg(s[0], s[1]); err != nil {
			return TransferListOutput{}, err
		}
	}
	q := url.Values{}
	setIf(q, "share", in.ShareID)
	setIf(q, "node", in.NodeID)
	setIf(q, "site", in.SiteID)
	setIf(q, "from_site", in.FromSite)
	setIf(q, "to_site", in.ToSite)
	setIf(q, "state", in.State)
	if err := pageQuery(q, "after", in.Cursor, in.Limit); err != nil {
		return TransferListOutput{}, err
	}
	path := "/api/v1/telemetry/links"
	if in.Sites {
		if in.ShareID != "" || in.NodeID != "" {
			return TransferListOutput{}, apiv1.NewError(apiv1.CodeInvalidArgument, "sites lists site pairs: it takes no share_id or node_id").WithField("sites")
		}
		path = "/api/v1/telemetry/site-links"
	}
	var p apiv1.LinkHealthPage
	if err := get(ctx, c, path, q, &p); err != nil {
		return TransferListOutput{}, err
	}
	out := TransferListOutput{Items: nonNilSlice(p.Items), Counts: p.Counts, NextCursor: p.NextCursor, HasMore: p.NextCursor != "", Untracked: p.Untracked}
	for i := range out.Items {
		out.Items[i].LastError = redactText(out.Items[i].LastError)
	}
	if in.ShareID != "" && in.Cursor == "" {
		var pl apiv1.SharePlacementStatus
		if err := get(ctx, c, "/api/v1/shares/"+esc(in.ShareID)+"/placement", nil, &pl); err != nil {
			return TransferListOutput{}, err
		}
		b := &ShareBacklog{ShareID: pl.ShareID, Pending: pl.Pending, Surplus: pl.Surplus, UnderReplicated: pl.UnderReplicated, Members: []MemberBacklog{}}
		for _, z := range pl.Zones {
			for _, n := range z.Nodes {
				b.Members = append(b.Members, MemberBacklog{NodeID: n.NodeID, Name: n.Name, SiteID: z.SiteID, Role: string(n.Role), State: string(n.State),
					Pending: n.Pending, Surplus: n.Surplus, Files: n.Files, Bytes: n.Bytes, Lost: n.Lost, LostReason: n.LostReason})
			}
		}
		out.Backlog = b
	}
	return out, nil
}

func nodeTotals(ps []apiv1.NodePoint) Totals {
	var t Totals
	var lat float64
	var latN uint64
	for _, p := range ps {
		t.Buckets++
		if p.Missing {
			t.MissingBuckets++
			continue
		}
		t.Requests += p.Requests
		t.Bytes += p.Bytes
		t.Errors += p.Errors
		t.CacheHits += p.CacheHits
		t.CacheMisses += p.CacheMisses
		t.ReplicatedFiles += p.ReplicatedFiles
		t.ReplicatedBytes += p.ReplicatedBytes
		t.ReplicationFails += p.ReplicationFails
		lat += p.LatencyMs * float64(p.Requests)
		latN += p.Requests
		t.LastDiskUsed, t.LastInFlight = p.DiskUsedRatio, p.InFlight
		t.CacheBypass += p.CacheBypass
		t.CacheSyncOut += p.CacheSyncOut
		t.CacheSyncIn += p.CacheSyncIn
		t.CacheSyncDropped += p.CacheSyncDropped
		t.PeerHits += p.PeerHits
		t.CacheShareWritten += p.CacheShareWritten
		t.CacheShareHits += p.CacheShareHits
		t.CacheShareDropped += p.CacheShareDropped
		t.CacheShareEvicted += p.CacheShareEvicted
		if p.LatencyP95Ms != nil && (t.WorstP95Ms == nil || *p.LatencyP95Ms > *t.WorstP95Ms) {
			t.WorstP95Ms = p.LatencyP95Ms
		}
		if p.CPURatio != nil {
			t.LastCPU = p.CPURatio
		}
		if p.MemRatio != nil {
			t.LastMem = p.MemRatio
		}
	}
	if latN > 0 {
		t.MeanLatencyMs = lat / float64(latN)
	}
	return t
}

func linkTotals(ps []apiv1.LinkPoint) Totals {
	var t Totals
	var lat float64
	for _, p := range ps {
		t.Buckets++
		if p.Missing {
			t.MissingBuckets++
			continue
		}
		t.Requests += p.Requests
		t.Errors += p.Failures
		t.Bytes += p.Bytes
		lat += p.LatencyMs * float64(p.Requests)
	}
	if t.Requests > 0 {
		t.MeanLatencyMs = lat / float64(t.Requests)
	}
	return t
}

func telemetryTool(ctx context.Context, c *mcpserver.Call, in TelemetryInput) (TelemetryOutput, error) {
	rng := in.Range
	if rng == "" {
		rng = string(apiv1.Range1h)
	}
	q := url.Values{"range": {rng}}
	out := TelemetryOutput{Scope: in.Scope, Range: rng}
	need := func(ok bool, field, why string) error {
		if !ok {
			return apiv1.NewError(apiv1.CodeInvalidArgument, why).WithField(field)
		}
		return nil
	}
	if (in.Cursor != "" || in.Limit != 0) && in.Scope != "events" {
		return out, apiv1.NewError(apiv1.CodeInvalidArgument, "cursor and limit apply to scope events").WithField("cursor")
	}
	switch in.Scope {
	case "services", "shares", "events":
		if err := need(in.NodeID == "" && in.From == "" && in.To == "" && !in.IncludePoints, "scope",
			"scope "+in.Scope+" takes no node_id, from, to or include_points"); err != nil {
			return out, err
		}
		out.Range = ""
		switch in.Scope {
		case "services":
			var v apiv1.ServiceRates
			if err := get(ctx, c, "/api/v1/telemetry/services", nil, &v); err != nil {
				return out, err
			}
			v.Items = nonNilSlice(v.Items)
			out.ServiceRates = &v
		case "shares":
			var v apiv1.ShareRates
			if err := get(ctx, c, "/api/v1/telemetry/shares", nil, &v); err != nil {
				return out, err
			}
			v.Items = nonNilSlice(v.Items)
			out.ShareRates = &v
		default:
			eq := url.Values{}
			if err := pageQuery(eq, "after", in.Cursor, in.Limit); err != nil {
				return out, err
			}
			var v apiv1.CDNEventPage
			if err := get(ctx, c, "/api/v1/telemetry/events", eq, &v); err != nil {
				return out, err
			}
			v.Items = nonNilSlice(v.Items)
			out.Events = &v
		}
	case "fleet":
		if err := need(in.NodeID == "" && in.From == "" && in.To == "", "scope", "scope fleet takes no node_id, from or to"); err != nil {
			return out, err
		}
		var f apiv1.FleetTelemetry
		if err := get(ctx, c, "/api/v1/telemetry", q, &f); err != nil {
			return out, err
		}
		out.BucketSeconds, out.Totals = f.BucketSeconds, nodeTotals(f.Points)
		out.Fleet = &FleetInfo{Nodes: f.Nodes, Reporting: f.Reporting, ClockSkewed: f.ClockSkewed, Links: f.Links, LinkStates: f.LinkStates,
			Dropped: f.Dropped, Reach: f.Reach, Sites: f.Sites}
		if in.IncludePoints {
			out.NodePoints = nonNilSlice(f.Points)
		}
	case "node":
		if err := checkID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
			return out, err
		}
		var n apiv1.NodeTelemetry
		if err := get(ctx, c, "/api/v1/nodes/"+esc(in.NodeID)+"/telemetry", q, &n); err != nil {
			return out, err
		}
		out.BucketSeconds, out.Totals = n.BucketSeconds, nodeTotals(n.Points)
		if in.IncludePoints {
			out.NodePoints = nonNilSlice(n.Points)
		}
		n.Points = nil
		out.Node = &n
	case "link", "site_link":

		path := "/api/v1/telemetry/links/"
		if in.Scope == "link" {
			if err := checkID(in.From, apiv1.PrefixNode, "from"); err != nil {
				return out, err
			}
			if err := checkID(in.To, apiv1.PrefixNode, "to"); err != nil {
				return out, err
			}
		} else {
			path = "/api/v1/telemetry/site-links/"
			if err := need(in.From != "" && in.To != "", "from", "site_link needs from and to (site IDs or none)"); err != nil {
				return out, err
			}
			if err := siteArg(in.From, "from"); err != nil {
				return out, err
			}
			if err := siteArg(in.To, "to"); err != nil {
				return out, err
			}
		}
		var l apiv1.LinkTelemetry
		if err := get(ctx, c, path+esc(in.From)+"/"+esc(in.To), q, &l); err != nil {
			return out, err
		}
		l.Health.LastError = redactText(l.Health.LastError)
		out.BucketSeconds, out.Totals, out.Link = l.BucketSeconds, linkTotals(l.Points), &l.Health
		if in.IncludePoints {
			out.LinkPoints = nonNilSlice(l.Points)
		}
	default:
		return out, apiv1.NewError(apiv1.CodeInvalidArgument, "scope must be fleet, node, link, site_link, services, shares or events").WithField("scope")
	}
	return out, nil
}

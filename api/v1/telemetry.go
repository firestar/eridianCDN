package v1

import (
	"fmt"
	"time"
)

// Fleet telemetry (card 35). Nodes put cumulative counters (since their
// agent boot) in every heartbeat; the controller turns differences into
// fixed-width buckets of its own clock and keeps bounded local history
// (internal/telemetry). Counters, not rates, cross the wire, so a lost or
// coalesced heartbeat loses resolution, never totals.
//
// Directional links: a node that pulls from a peer (replication, card 10)
// reports what it observed of that peer. Data flows peer -> reporter, so
// the receiver is the only node that sees link A->B; B->A is a different
// link, reported by A.

// Telemetry document schemas.
const (
	SchemaNodeTelemetry  = "eridian.node_telemetry/v1"   // GET /api/v1/nodes/{id}/telemetry
	SchemaFleetTelemetry = "eridian.fleet_telemetry/v1"  // GET /api/v1/telemetry
	SchemaLinkHealthPage = "eridian.link_health_page/v1" // GET /api/v1/telemetry/links
	SchemaLinkTelemetry  = "eridian.link_telemetry/v1"   // GET /api/v1/telemetry/links/{from}/{to}
)

// MaxTelemetryLinks bounds the links one heartbeat reports.
const MaxTelemetryLinks = 1024

// TelemetryReport is a node's cumulative counters since its BootID
// started (Heartbeat.Telemetry). Gauges (disk, cache size, active
// transfers) are the value at send time. Sections are omitted when the
// node does not run that part.
type TelemetryReport struct {
	Edge        *EdgeCounters        `json:"edge,omitempty"`
	Cache       *CacheCounters       `json:"cache,omitempty"`
	Replication *ReplicationCounters `json:"replication,omitempty"`
	Disk        *DiskGauge           `json:"disk,omitempty"`
	// Host are CPU and memory gauges (v25 console); omitted by older
	// agents and where the platform cannot measure them.
	Host *HostGauge `json:"host,omitempty"`
	// Links are the peers this node pulled from: data flows
	// peer_id -> this node.
	Links []LinkCounters `json:"links,omitempty"`
}

// HostGauge is the node's CPU and memory use at send time (0-1). A nil
// ratio was not measured (first sample, unsupported platform).
type HostGauge struct {
	CPURatio *float64 `json:"cpu_ratio,omitempty"`
	MemRatio *float64 `json:"mem_ratio,omitempty"`
}

// LatencyBoundsMs are the upper bounds (inclusive, milliseconds) of the
// edge latency histogram buckets; EdgeCounters.LatencyBuckets has one
// more slot for durations above the last bound.
var LatencyBoundsMs = []float64{1, 2, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000}

// LatencyBucketIndex returns the histogram slot of a duration in
// milliseconds.
func LatencyBucketIndex(msec float64) int {
	for i, b := range LatencyBoundsMs {
		if msec <= b {
			return i
		}
	}
	return len(LatencyBoundsMs)
}

// LatencyQuantile estimates quantile q (0-1) in milliseconds from
// histogram counts h (slots of LatencyBoundsMs plus overflow), linearly
// interpolated inside the slot that holds it; the overflow slot reports
// the last bound. ok is false for an empty histogram.
func LatencyQuantile(h []uint64, q float64) (float64, bool) {
	var total uint64
	for _, n := range h {
		total += n
	}
	if total == 0 {
		return 0, false
	}
	rank := q * float64(total)
	var seen float64
	for i, n := range h {
		if n == 0 {
			continue
		}
		if seen+float64(n) >= rank {
			if i >= len(LatencyBoundsMs) {
				return LatencyBoundsMs[len(LatencyBoundsMs)-1], true
			}
			lo := 0.0
			if i > 0 {
				lo = LatencyBoundsMs[i-1]
			}
			hi := LatencyBoundsMs[i]
			return lo + (hi-lo)*(rank-seen)/float64(n), true
		}
		seen += float64(n)
	}
	return LatencyBoundsMs[len(LatencyBoundsMs)-1], true
}

// EdgeCounters meter published-content requests that passed every
// delivery gate.
type EdgeCounters struct {
	Requests uint64 `json:"requests"`
	Bytes    uint64 `json:"bytes"`  // response body bytes
	Errors   uint64 `json:"errors"` // 5xx answers
	// LatencyMicros is the sum of request durations (monotonic clock).
	LatencyMicros uint64 `json:"latency_us"`
	// LatencyBuckets are cumulative request counts per LatencyBoundsMs
	// slot plus overflow (v25 console, p95); omitted by older agents.
	LatencyBuckets []uint64 `json:"latency_buckets,omitempty"`
}

// CacheCounters meter proxy cache answers by X-Cache state (card 26).
type CacheCounters struct {
	Hits        uint64 `json:"hits"`
	Misses      uint64 `json:"misses"`
	Stale       uint64 `json:"stale"`
	Revalidated uint64 `json:"revalidated"`
	Bypass      uint64 `json:"bypass"`
	Entries     int64  `json:"entries"` // gauge
	Bytes       int64  `json:"bytes"`   // gauge
	// Cache sync (v42; omitted by older agents and edges without it):
	// SyncOut are fills announced to peer edges (accepted announcements),
	// SyncIn entries stored from peers, SyncDropped announcements and
	// pulls lost (queue full, peer unreachable, verification failed) and
	// PeerHits HITs served from entries a peer filled.
	SyncOut     uint64 `json:"cache_sync_out,omitempty"`
	SyncIn      uint64 `json:"cache_sync_in,omitempty"`
	SyncDropped uint64 `json:"cache_sync_dropped,omitempty"`
	PeerHits    uint64 `json:"peer_hits,omitempty"`
	// Cache to share (v43; omitted while zero): ShareWritten fills written
	// to a share, ShareHits HITs served from entries loaded from a share
	// (part of hits), ShareDropped writes lost (queue full, write failed)
	// and ShareEvicted files removed over share.max_total_bytes.
	ShareWritten uint64 `json:"cache_share_written,omitempty"`
	ShareHits    uint64 `json:"cache_share_hits,omitempty"`
	ShareDropped uint64 `json:"cache_share_dropped,omitempty"`
	ShareEvicted uint64 `json:"cache_share_evicted,omitempty"`
}

// ReplicationCounters meter the receiving side of replication (card 10).
type ReplicationCounters struct {
	Files         uint64 `json:"files"` // versions promoted
	Bytes         uint64 `json:"bytes"` // chunk bytes received
	Failures      uint64 `json:"failures"`
	CorruptChunks uint64 `json:"corrupt_chunks"`
	Active        int    `json:"active"` // gauge: transfers running
}

// DiskGauge is the filesystem holding the node's data directory.
type DiskGauge struct {
	FreeBytes  uint64 `json:"free_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
}

// LinkCounters are what this node observed pulling from PeerID.
type LinkCounters struct {
	PeerID   string `json:"peer_id"`
	Requests uint64 `json:"requests"`
	// Failures are requests that got no usable answer (unreachable, 5xx,
	// body interrupted); a subset of Requests.
	Failures uint64 `json:"failures"`
	// Answered are requests that got response headers; LatencyMicros sums
	// their time-to-headers on the reporter's monotonic clock.
	Answered      uint64 `json:"answered"`
	Bytes         uint64 `json:"bytes"` // payload bytes received
	LatencyMicros uint64 `json:"latency_us"`
	LastError     string `json:"last_error,omitempty"`
}

// Validate checks report invariants (also run by agents before sending,
// so one bad section never stops heartbeats).
func (t *TelemetryReport) Validate() error {
	if len(t.Links) > MaxTelemetryLinks {
		return Errorf(CodeInvalidArgument, "at most %d links", MaxTelemetryLinks).WithField("telemetry.links")
	}
	seen := map[string]bool{}
	for i, l := range t.Links {
		f := fmt.Sprintf("telemetry.links[%d]", i)
		if err := ValidateID(l.PeerID, PrefixNode); err != nil {
			return err.(*Error).WithField(f + ".peer_id")
		}
		if seen[l.PeerID] {
			return NewError(CodeInvalidArgument, "duplicate peer").WithField(f + ".peer_id")
		}
		seen[l.PeerID] = true
		if l.Failures > l.Requests || l.Answered > l.Requests {
			return NewError(CodeInvalidArgument, "failures or answered exceed requests").WithField(f + ".failures")
		}
		if !validText(l.LastError, maxMessageLen) {
			return Errorf(CodeInvalidArgument, "last_error must be at most %d printable bytes", maxMessageLen).WithField(f + ".last_error")
		}
	}
	if d := t.Disk; d != nil && d.FreeBytes > d.TotalBytes && d.TotalBytes != 0 {
		return NewError(CodeInvalidArgument, "free_bytes exceed total_bytes").WithField("telemetry.disk")
	}
	if e := t.Edge; e != nil && len(e.LatencyBuckets) > len(LatencyBoundsMs)+1 {
		return Errorf(CodeInvalidArgument, "at most %d latency buckets", len(LatencyBoundsMs)+1).WithField("telemetry.edge.latency_buckets")
	}
	if h := t.Host; h != nil {
		for f, v := range map[string]*float64{"cpu_ratio": h.CPURatio, "mem_ratio": h.MemRatio} {
			if v != nil && !(*v >= 0 && *v <= 1) {
				return NewError(CodeInvalidArgument, "ratio must be between 0 and 1").WithField("telemetry.host." + f)
			}
		}
	}
	return nil
}

// TelemetryRange selects how much history a query returns.
type TelemetryRange string

const (
	Range15m TelemetryRange = "15m" // 60 s buckets, controller memory only
	Range1h  TelemetryRange = "1h"
	Range6h  TelemetryRange = "6h"
	Range24h TelemetryRange = "24h"
)

// Duration is the span of r; 0 for unknown ranges.
func (r TelemetryRange) Duration() time.Duration {
	switch r {
	case Range15m:
		return 15 * time.Minute
	case Range1h:
		return time.Hour
	case Range6h:
		return 6 * time.Hour
	case Range24h:
		return 24 * time.Hour
	}
	return 0
}

// NodePoint is one bucket of a node's or the fleet's history. At is the
// bucket start on the controller's clock. Missing: no heartbeat with
// telemetry arrived in the bucket (unknown, not zero). Rates are derived
// by the reader (value / bucket_seconds).
type NodePoint struct {
	At      time.Time `json:"at"`
	Missing bool      `json:"missing,omitempty"`
	// Nodes is the number of nodes that reported in the bucket (fleet
	// history only).
	Nodes     int     `json:"nodes,omitempty"`
	Requests  uint64  `json:"requests"`
	Bytes     uint64  `json:"bytes"`
	Errors    uint64  `json:"errors"`
	LatencyMs float64 `json:"latency_ms"` // mean request duration
	// LatencyP95Ms is the bucket's p95 request duration from the agents'
	// latency histograms; nil when no node in the bucket sent one.
	LatencyP95Ms *float64 `json:"latency_p95_ms,omitempty"`
	CacheHits    uint64   `json:"cache_hits"` // hits + stale + revalidated
	CacheMisses  uint64   `json:"cache_misses"`
	CacheBypass  uint64   `json:"cache_bypass"`
	// Cache sync (v42; omitted while zero): fills announced to peer edges,
	// entries stored from peers, announcements and pulls lost, and cache
	// hits served from entries a peer filled (a subset of cache_hits).
	// Edges count them over all their services.
	CacheSyncOut     uint64 `json:"cache_sync_out,omitempty"`
	CacheSyncIn      uint64 `json:"cache_sync_in,omitempty"`
	CacheSyncDropped uint64 `json:"cache_sync_dropped,omitempty"`
	PeerHits         uint64 `json:"peer_hits,omitempty"`
	// Cache to share (v43; omitted while zero), as in CacheCounters.
	CacheShareWritten uint64 `json:"cache_share_written,omitempty"`
	CacheShareHits    uint64 `json:"cache_share_hits,omitempty"`
	CacheShareDropped uint64 `json:"cache_share_dropped,omitempty"`
	CacheShareEvicted uint64 `json:"cache_share_evicted,omitempty"`
	ReplicatedFiles   uint64 `json:"replicated_files"`
	ReplicatedBytes   uint64 `json:"replicated_bytes"`
	ReplicationFails  uint64 `json:"replication_failures"`
	// DiskUsedRatio is the last disk gauge in the bucket (0-1; the
	// fleet's is the mean over reporting nodes with a disk gauge).
	DiskUsedRatio float64 `json:"disk_used_ratio"`
	InFlight      int64   `json:"in_flight"` // last (fleet: sum of last)
	// CPURatio and MemRatio are the last host gauges in the bucket (fleet:
	// mean over nodes that reported one); nil when none was reported.
	CPURatio *float64 `json:"cpu_ratio,omitempty"`
	MemRatio *float64 `json:"mem_ratio,omitempty"`
	// Gap: the first sample in the bucket followed a gap longer than two
	// buckets, so its differences span the missing time.
	Gap bool `json:"gap,omitempty"`
}

// NodeTelemetry is one node's history (eridian.node_telemetry/v1).
type NodeTelemetry struct {
	Schema        string         `json:"schema"`
	NodeID        string         `json:"node_id"`
	Range         TelemetryRange `json:"range"`
	BucketSeconds int            `json:"bucket_seconds"`
	// LastSampleAt is when the controller received the last report (its
	// clock); nil before the first.
	LastSampleAt *time.Time `json:"last_sample_at,omitempty"`
	// ClockOffsetMs is the node's sent_at minus the controller's receive
	// time on the last report (positive: node clock ahead; includes
	// one-way network delay). ClockSkewed: |offset| above the threshold.
	// History never uses node timestamps.
	ClockOffsetMs int64 `json:"clock_offset_ms"`
	ClockSkewed   bool  `json:"clock_skewed"`
	// Reach is the node's reach mode and last heartbeat per direction
	// (card PD1, v36 addition); nil when the controller has no reach view.
	Reach  *ReachSeen  `json:"reach,omitempty"`
	Points []NodePoint `json:"points"`
}

// FleetTelemetry is the fleet-wide history (eridian.fleet_telemetry/v1).
type FleetTelemetry struct {
	Schema        string         `json:"schema"`
	Range         TelemetryRange `json:"range"`
	BucketSeconds int            `json:"bucket_seconds"`
	// Nodes tracked, and of them reporting in the last complete bucket.
	Nodes       int         `json:"nodes"`
	Reporting   int         `json:"reporting"`
	ClockSkewed int         `json:"clock_skewed"`
	Links       int         `json:"links"`
	LinkStates  LinkCounts  `json:"link_states"`
	Points      []NodePoint `json:"points"`
	// Dropped counts reports refused because the collector was full
	// (backpressure) since the controller started.
	Dropped uint64 `json:"dropped"`
	// Reach counts tracked nodes per reach mode with the newest heartbeat
	// per direction (card PD1, v36 addition); nil: no reach view.
	Reach *FleetReach `json:"reach,omitempty"`
	// Sites summarize each site's nodes over the range (card 36), in site
	// ID order; FleetSiteNone collects nodes without a site.
	Sites []SiteTelemetry `json:"sites,omitempty"`
}

// SiteTelemetry is one site's totals over a fleet query's range.
// Reporting counts its nodes that reported in the last two buckets;
// LastSampleAt is the newest report from any of them (controller clock).
type SiteTelemetry struct {
	SiteID       string   `json:"site_id"`
	Nodes        int      `json:"nodes"`
	Reporting    int      `json:"reporting"`
	Requests     uint64   `json:"requests"`
	Bytes        uint64   `json:"bytes"`
	Errors       uint64   `json:"errors"`
	LatencyMs    float64  `json:"latency_ms"`
	LatencyP95Ms *float64 `json:"latency_p95_ms,omitempty"` // nil: no histograms
	CacheHits    uint64   `json:"cache_hits"`
	CacheMisses  uint64   `json:"cache_misses"`
	// Cache sync (v42; omitted while zero), as in NodePoint.
	CacheSyncOut     uint64 `json:"cache_sync_out,omitempty"`
	CacheSyncIn      uint64 `json:"cache_sync_in,omitempty"`
	CacheSyncDropped uint64 `json:"cache_sync_dropped,omitempty"`
	PeerHits         uint64 `json:"peer_hits,omitempty"`
	// Cache to share (v43; omitted while zero), as in NodePoint.
	CacheShareWritten uint64     `json:"cache_share_written,omitempty"`
	CacheShareHits    uint64     `json:"cache_share_hits,omitempty"`
	CacheShareDropped uint64     `json:"cache_share_dropped,omitempty"`
	CacheShareEvicted uint64     `json:"cache_share_evicted,omitempty"`
	ReplicatedBytes   uint64     `json:"replicated_bytes"`
	ReplicationFails  uint64     `json:"replication_failures"`
	DiskUsedRatio     float64    `json:"disk_used_ratio"` // mean of the nodes' latest gauges
	LastSampleAt      *time.Time `json:"last_sample_at,omitempty"`
}

// LinkState is the health of one directional link.
type LinkState string

const (
	LinkHealthy  LinkState = "healthy"
	LinkDegraded LinkState = "degraded" // some failures or high latency
	LinkFailing  LinkState = "failing"  // most requests fail
	LinkIdle     LinkState = "idle"     // receiver reports, no requests in the window
	LinkUnknown  LinkState = "unknown"  // receiver's telemetry missing in the window
)

// Valid reports whether s is a known state.
func (s LinkState) Valid() bool {
	switch s {
	case LinkHealthy, LinkDegraded, LinkFailing, LinkIdle, LinkUnknown:
		return true
	}
	return false
}

// LinkCounts counts links per state.
type LinkCounts struct {
	Healthy  int `json:"healthy"`
	Degraded int `json:"degraded"`
	Failing  int `json:"failing"`
	Idle     int `json:"idle"`
	Unknown  int `json:"unknown"`
}

// LinkHealth is the current health of a directional link, as observed by
// the receiving side over the last window_seconds. Node links name both
// nodes (and their sites when known); site links (GET
// /api/v1/telemetry/site-links) aggregate every node link from_site_id ->
// to_site_id and leave the node IDs empty. FleetSiteNone stands for nodes
// without a site.
type LinkHealth struct {
	FromNodeID    string     `json:"from_node_id,omitempty"`
	ToNodeID      string     `json:"to_node_id,omitempty"`
	FromSiteID    string     `json:"from_site_id,omitempty"`
	ToSiteID      string     `json:"to_site_id,omitempty"`
	State         LinkState  `json:"state"`
	Reason        string     `json:"reason,omitempty"`
	WindowSeconds int        `json:"window_seconds"`
	Requests      uint64     `json:"requests"`
	Failures      uint64     `json:"failures"`
	Bytes         uint64     `json:"bytes"`
	LatencyMs     float64    `json:"latency_ms"`
	LastSampleAt  *time.Time `json:"last_sample_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	// SlowMs is the degraded-latency threshold of the node link's policy
	// (card 42c); absent: the fleet default applies.
	SlowMs int `json:"slow_ms,omitempty"`
}

// LinkHealthPage lists links (eridian.link_health_page/v1), sorted by
// from, then to; next_cursor continues. Untracked counts node links not
// kept because the controller's link bound was reached (site links still
// include them).
type LinkHealthPage struct {
	Schema     string       `json:"schema"`
	Items      []LinkHealth `json:"items"`
	Counts     LinkCounts   `json:"counts"` // over every matching link
	NextCursor string       `json:"next_cursor,omitempty"`
	Untracked  uint64       `json:"untracked,omitempty"`
}

// LinkPoint is one bucket of a link's history.
type LinkPoint struct {
	At        time.Time `json:"at"`
	Missing   bool      `json:"missing,omitempty"`
	Requests  uint64    `json:"requests"`
	Failures  uint64    `json:"failures"`
	Bytes     uint64    `json:"bytes"`
	LatencyMs float64   `json:"latency_ms"`
}

// LinkTelemetry is one directional link's history
// (eridian.link_telemetry/v1).
type LinkTelemetry struct {
	Schema        string         `json:"schema"`
	Health        LinkHealth     `json:"health"`
	Range         TelemetryRange `json:"range"`
	BucketSeconds int            `json:"bucket_seconds"`
	Points        []LinkPoint    `json:"points"`
}

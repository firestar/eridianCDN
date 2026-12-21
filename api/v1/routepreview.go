package v1

import (
	"fmt"
	"strings"
	"time"
)

// Route previews (card PG1). An operator replays a burst of zone requests
// through a lookup's real edge selection (internal/routing pick.go) on the
// lookup's current edge health and replica index, optionally with another
// strategy or several strategies side by side and with edges drained for
// the preview only. POST /api/v1/zones/{id}/route-preview
// (eridian.route_preview_request/v1 -> eridian.route_preview/v1). The
// controller forwards the request body to one lookup of the zone under a
// signed trace token that names the body's SHA-256; the lookup runs every
// strategy over the burst on a private copy of its balancing state
// (smooth weighted round robin counters, redirects counted since the last
// probe), so the preview changes nothing: no production counter moves and
// no request reaches an edge.

const (
	SchemaRoutePreviewRequest = "eridian.route_preview_request/v1"
	SchemaRoutePreview        = "eridian.route_preview/v1"
	// MaxPreviewPaths bounds one burst.
	MaxPreviewPaths = 100
	// MaxPreviewBody bounds a preview request body (paths up to
	// MaxRouteTestPath each).
	MaxPreviewBody = 512 << 10
	// MaxPreviewCandidates bounds the candidate rows of one preview across
	// all runs and steps; later steps then omit their candidates
	// (RoutePreview.CandidatesTruncated) but keep their selection.
	MaxPreviewCandidates = 20000
)

// RoutePreviewRequest asks for a route preview
// (eridian.route_preview_request/v1). Strategy overrides the zone's
// strategy; Strategies compares several in one call (at most one of the
// two; neither: the zone's own strategy). Paths are request paths with an
// optional query, replayed in order. DrainedNodeIDs are edges treated as
// draining for this preview only.
type RoutePreviewRequest struct {
	Schema         string            `json:"schema"`
	Strategy       RoutingStrategy   `json:"strategy,omitempty"`
	Strategies     []RoutingStrategy `json:"strategies,omitempty"`
	Paths          []string          `json:"paths"`
	DrainedNodeIDs []string          `json:"drained_node_ids,omitempty"`
	// LookupNodeID picks one of the zone's lookups (default: the first
	// that reported its listener).
	// ClientNetwork replays the burst as a client on a public or an
	// internal network (card PD3 gap, contract v41): public clients are
	// never sent to internal-only edges. Empty: as the controller itself.
	ClientNetwork ClientNetwork `json:"client_network,omitempty"`
	LookupNodeID  string        `json:"lookup_node_id,omitempty"`
}

// ValidPreviewPath reports whether p may be replayed: like a route test
// path, starting with / and printable without spaces, # or \.
func ValidPreviewPath(p string) bool {
	return strings.HasPrefix(p, "/") && len(p) <= MaxRouteTestPath && validText(p, MaxRouteTestPath) &&
		!strings.ContainsAny(p, " #\\")
}

// Validate checks a RoutePreviewRequest.
func (r *RoutePreviewRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaRoutePreviewRequest); err != nil {
		return err
	}
	if r.Strategy != "" && len(r.Strategies) > 0 {
		return NewError(CodeInvalidArgument, "set strategy or strategies, not both").WithField("strategies")
	}
	if r.Strategy != "" && !r.Strategy.Valid() {
		return Errorf(CodeInvalidArgument, "unknown strategy %q", r.Strategy).WithField("strategy")
	}
	if len(r.Strategies) > len(RoutingStrategies) {
		return Errorf(CodeInvalidArgument, "at most %d strategies", len(RoutingStrategies)).WithField("strategies")
	}
	seen := map[RoutingStrategy]bool{}
	for i, s := range r.Strategies {
		f := fmt.Sprintf("strategies[%d]", i)
		if !s.Valid() {
			return Errorf(CodeInvalidArgument, "unknown strategy %q", s).WithField(f)
		}
		if seen[s] {
			return Errorf(CodeInvalidArgument, "duplicate strategy %q", s).WithField(f)
		}
		seen[s] = true
	}
	if len(r.Paths) == 0 || len(r.Paths) > MaxPreviewPaths {
		return Errorf(CodeInvalidArgument, "a burst has 1 to %d paths", MaxPreviewPaths).WithField("paths")
	}
	for i, p := range r.Paths {
		if !ValidPreviewPath(p) {
			return Errorf(CodeInvalidArgument, "path must start with / and be at most %d printable bytes without spaces, # or \\", MaxRouteTestPath).
				WithField(fmt.Sprintf("paths[%d]", i))
		}
	}
	if r.LookupNodeID != "" {
		if err := ValidateID(r.LookupNodeID, PrefixNode); err != nil {
			return err.(*Error).WithField("lookup_node_id")
		}
	}
	if !r.ClientNetwork.Valid() {
		return Errorf(CodeInvalidArgument, "client_network must be public or internal, got %q", r.ClientNetwork).WithField("client_network")
	}
	return validateIDList(r.DrainedNodeIDs, PrefixNode, "drained_node_ids", MaxSimNodes)
}

// RunStrategies is the list of strategies a request asks for (route: the
// zone's strategy, used when the request names none).
func (r *RoutePreviewRequest) RunStrategies(route RoutingStrategy) []RoutingStrategy {
	switch {
	case len(r.Strategies) > 0:
		return append([]RoutingStrategy(nil), r.Strategies...)
	case r.Strategy != "":
		return []RoutingStrategy{r.Strategy}
	case route != "":
		return []RoutingStrategy{route}
	}
	return []RoutingStrategy{StrategyLeastUtilization}
}

// RoutePreviewMetrics are the inputs every strategy compares for one
// eligible candidate at one request of the burst.
type RoutePreviewMetrics struct {
	// InFlight is the edge's last reported in-flight count plus the
	// redirects the lookup issued since, plus the requests this burst
	// already sent it under this run's strategy (least_connections).
	InFlight int64 `json:"in_flight"`
	// Utilization is outbound bytes/s over capacity (least_utilization).
	Utilization            float64 `json:"utilization"`
	BytesPerSecond         int64   `json:"bytes_per_second"`
	CapacityBytesPerSecond int64   `json:"capacity_bytes_per_second"`
	// Weight is the capacity in MiB/s, at least 1 (weighted_round_robin);
	// WRRCurrent is the smooth round robin value compared at this
	// request (current counter plus weight; the largest wins).
	Weight     int64 `json:"weight"`
	WRRCurrent int64 `json:"wrr_current"`
	// HashScore is the rendezvous score: the first 8 bytes of
	// SHA-256(key NUL node_id) as 16 hex digits (consistent_hash: the
	// highest wins).
	HashScore string `json:"hash_score"`
}

// RoutePreviewCandidate is one edge a preview request considered.
type RoutePreviewCandidate struct {
	NodeID    string      `json:"node_id"`
	SiteID    string      `json:"site_id"`
	Host      string      `json:"host"`
	Fallback  bool        `json:"fallback,omitempty"`
	State     TargetState `json:"state"`
	HoldsFile bool        `json:"holds_file"`
	Eligible  bool        `json:"eligible"`
	Selected  bool        `json:"selected,omitempty"`
	// Drained: rejected because the preview drains it (not its real state).
	Drained bool         `json:"drained,omitempty"`
	Reason  RejectReason `json:"reason,omitempty"`
	Detail  string       `json:"detail,omitempty"`
	// Metrics are set for candidates that took part in the choice.
	Metrics *RoutePreviewMetrics `json:"metrics,omitempty"`
}

// RoutePreviewStep is one request of a burst under one strategy.
type RoutePreviewStep struct {
	Path string `json:"path"`
	// Key is the share-relative file the path resolved to.
	Key string `json:"key,omitempty"`
	// Status and Message are what a client would get (307 with an edge).
	Status         int    `json:"status"`
	Message        string `json:"message,omitempty"`
	SelectedNodeID string `json:"selected_node_id,omitempty"`
	Fallback       bool   `json:"fallback,omitempty"`
	// Candidates is empty when the candidate budget ran out
	// (RoutePreview.CandidatesTruncated).
	Candidates []RoutePreviewCandidate `json:"candidates"`
}

// RoutePreviewTotal counts one edge's requests in a run.
type RoutePreviewTotal struct {
	NodeID   string `json:"node_id"`
	SiteID   string `json:"site_id"`
	Host     string `json:"host"`
	Requests int    `json:"requests"`
	// Share is Requests over the burst's length (0..1).
	Share float64 `json:"share"`
}

// RoutePreviewRun is the burst under one strategy.
type RoutePreviewRun struct {
	Strategy RoutingStrategy    `json:"strategy"`
	Steps    []RoutePreviewStep `json:"steps"`
	// Totals lists every selected edge, most requests first.
	Totals []RoutePreviewTotal `json:"totals"`
	// Unrouted counts requests without a redirect (404, 503, ...).
	Unrouted int `json:"unrouted"`
}

// RoutePreview is the result of a route preview (eridian.route_preview/v1).
type RoutePreview struct {
	Schema       string `json:"schema"`
	ZoneID       string `json:"zone_id"`
	ServiceID    string `json:"service_id,omitempty"`
	LookupNodeID string `json:"lookup_node_id"`
	LookupName   string `json:"lookup_name,omitempty"`
	// RouteStrategy is the zone's own strategy (what clients get).
	RouteStrategy    RoutingStrategy   `json:"route_strategy,omitempty"`
	GeneratedAt      time.Time         `json:"generated_at"`
	SnapshotRevision uint64            `json:"snapshot_revision"`
	DrainedNodeIDs   []string          `json:"drained_node_ids,omitempty"`
	Runs             []RoutePreviewRun `json:"runs"`
	// CandidatesTruncated: MaxPreviewCandidates was reached.
	CandidatesTruncated bool `json:"candidates_truncated,omitempty"`
	// ClientNetwork is the network the lookup treated the burst's client
	// as (card PD3 gap, contract v41; empty: a lookup that predates it).
	ClientNetwork ClientNetwork `json:"client_network,omitempty"`
}

// Validate checks RoutePreview invariants.
func (p *RoutePreview) Validate() error {
	if err := CheckSchema(p.Schema, SchemaRoutePreview); err != nil {
		return err
	}
	if p.ZoneID != "" {
		if err := ValidateID(p.ZoneID, PrefixZone); err != nil {
			return err.(*Error).WithField("zone_id")
		}
	}
	if err := ValidateID(p.LookupNodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("lookup_node_id")
	}
	if len(p.Runs) > len(RoutingStrategies) {
		return Errorf(CodeInvalidArgument, "at most %d runs", len(RoutingStrategies)).WithField("runs")
	}
	rows := 0
	for i, run := range p.Runs {
		rf := fmt.Sprintf("runs[%d]", i)
		if !run.Strategy.Valid() {
			return Errorf(CodeInvalidArgument, "unknown strategy %q", run.Strategy).WithField(rf + ".strategy")
		}
		if len(run.Steps) > MaxPreviewPaths {
			return Errorf(CodeInvalidArgument, "at most %d steps", MaxPreviewPaths).WithField(rf + ".steps")
		}
		for j, st := range run.Steps {
			sf := fmt.Sprintf("%s.steps[%d]", rf, j)
			if st.Status < 100 || st.Status > 599 {
				return NewError(CodeInvalidArgument, "status must be an HTTP status").WithField(sf + ".status")
			}
			if !validText(st.Message, maxMessageLen) || !validText(st.Path, MaxRouteTestPath) {
				return NewError(CodeInvalidArgument, "message or path too long or not printable").WithField(sf)
			}
			rows += len(st.Candidates)
			selected := 0
			for k, c := range st.Candidates {
				if c.Selected {
					selected++
					if c.NodeID != st.SelectedNodeID || !c.Eligible {
						return NewError(CodeInvalidArgument, "selected candidate must be eligible and match selected_node_id").
							WithField(fmt.Sprintf("%s.candidates[%d].selected", sf, k))
					}
				}
			}
			if selected > 1 {
				return NewError(CodeInvalidArgument, "at most one selected candidate").WithField(sf + ".candidates")
			}
		}
	}
	if rows > MaxPreviewCandidates {
		return Errorf(CodeInvalidArgument, "at most %d candidate rows", MaxPreviewCandidates).WithField("runs")
	}
	return nil
}

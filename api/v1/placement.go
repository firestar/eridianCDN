package v1

import (
	"fmt"
	"time"
)

// Replica placement (card 12). A share's placement policy decides which of
// its receiving members keep each file. Zones are sites: every site (and
// the members without a site, zone "") places its copies independently.
// Copies 0 is full replication: every eligible receiving member keeps
// every file. Copies N > 0 keeps each file on the N eligible, available
// receiving members of each zone that rank highest for that file under
// rendezvous hashing of (node ID, path), so losing a member moves only the
// files it held. Site and group filters bound eligibility; membership
// always bounds placement. Members that are not eligible keep what they
// already have but receive nothing new.

const (
	SchemaSharePlacement       = "meridian.share_placement/v1"
	SchemaPlacementPlanRequest = "meridian.placement_plan_request/v1"
)

// Placement limits.
const (
	// MaxPlacementCopies bounds copies per zone.
	MaxPlacementCopies = 16
	// MaxPlacementFilters bounds the sites and the groups of a policy.
	MaxPlacementFilters = 64
)

// SharePlacement is a share's replica placement policy (in SharePolicy;
// nil = full replication on every receiving member).
type SharePlacement struct {
	// Copies per zone; 0 = every eligible receiving member keeps every
	// file.
	Copies int `json:"copies"`
	// SiteIDs limit eligible members to these sites (empty = all,
	// including members without a site).
	SiteIDs []string `json:"site_ids,omitempty"`
	// GroupIDs limit eligible members to those in at least one of these
	// groups (empty = all).
	GroupIDs []string `json:"group_ids,omitempty"`
}

// Hashed reports whether p places a bounded number of copies per file.
func (p *SharePlacement) Hashed() bool { return p != nil && p.Copies > 0 }

// Validate checks SharePlacement invariants (the controller also checks
// that the sites and groups exist).
func (p *SharePlacement) Validate() error {
	if p.Copies < 0 || p.Copies > MaxPlacementCopies {
		return Errorf(CodeInvalidArgument, "copies must be 0 (full replication) to %d", MaxPlacementCopies).WithField("copies")
	}
	check := func(ids []string, prefix, field string) error {
		if len(ids) > MaxPlacementFilters {
			return Errorf(CodeInvalidArgument, "at most %d entries", MaxPlacementFilters).WithField(field)
		}
		seen := map[string]bool{}
		for i, id := range ids {
			if err := ValidateID(id, prefix); err != nil || seen[id] {
				return Errorf(CodeInvalidArgument, "invalid or duplicate id %q", id).WithField(fmt.Sprintf("%s[%d]", field, i))
			}
			seen[id] = true
		}
		return nil
	}
	if err := check(p.SiteIDs, PrefixSite, "site_ids"); err != nil {
		return err
	}
	return check(p.GroupIDs, PrefixGroup, "group_ids")
}

// PlacementMode names how a share places copies.
type PlacementMode string

const (
	PlacementFull   PlacementMode = "full"   // every eligible receiving member keeps every file
	PlacementHashed PlacementMode = "hashed" // Copies per zone by rendezvous hashing
)

// Reasons a member does not count as available for placement.
const (
	LostOffline        = "offline"            // node heartbeats overdue past the offline threshold
	LostNeverConnected = "never_connected"    // approved node never reported
	LostFolder         = "folder_unavailable" // node reported the folder rejected or unavailable
)

// PlacementNode is one member in a placement status.
type PlacementNode struct {
	NodeID string      `json:"node_id"`
	Name   string      `json:"name,omitempty"`
	Role   ShareRole   `json:"role"`
	State  MemberState `json:"state"`
	// Eligible: the policy's site and group filters select the member and
	// its role receives.
	Eligible bool `json:"eligible"`
	// Lost: not available for placement (LostReason says why); its files
	// are placed on other members until it returns.
	Lost       bool   `json:"lost,omitempty"`
	LostReason string `json:"lost_reason,omitempty"`
	// ExpectedBytes is the member's planned share of the logical size.
	ExpectedBytes int64 `json:"expected_bytes"`
	// Reported by the node (zero until it reports).
	Files     int64  `json:"files"`
	Bytes     int64  `json:"bytes"`
	FreeBytes uint64 `json:"free_bytes,omitempty"`
	Pending   int64  `json:"pending"`
	Surplus   int64  `json:"surplus"`
	// OverCapacity: the bytes still to place exceed the reported free
	// space.
	OverCapacity bool       `json:"over_capacity,omitempty"`
	ReportedAt   *time.Time `json:"reported_at,omitempty"`
}

// PlacementZone is one zone (site) of a placement status.
type PlacementZone struct {
	SiteID   string `json:"site_id"` // "" = members without a site
	SiteName string `json:"site_name,omitempty"`
	Members  int    `json:"members"`
	Eligible int    `json:"eligible"`
	// Available are eligible members not lost: the candidates for copies.
	Available int `json:"available"`
	Lost      int `json:"lost"`
	// Copies is the policy's target per file (Available in full mode);
	// EffectiveCopies what the zone can hold now (min(copies, available)).
	Copies          int `json:"copies"`
	EffectiveCopies int `json:"effective_copies"`
	// Insufficient: fewer available members than the policy's copies.
	Insufficient bool            `json:"insufficient,omitempty"`
	PlannedBytes int64           `json:"planned_bytes"`
	Nodes        []PlacementNode `json:"nodes"`
}

// SharePlacementStatus is a share's placement and capacity plan
// (meridian.share_placement/v1): per zone how many members can hold
// copies, the bytes each is planned to keep against what it reports, and
// the repair backlog.
type SharePlacementStatus struct {
	Schema    string         `json:"schema"`
	ShareID   string         `json:"share_id"`
	Mode      PlacementMode  `json:"mode"`
	Placement SharePlacement `json:"placement"`
	// LogicalBytes/Files: the largest content any member reports.
	LogicalBytes int64 `json:"logical_bytes"`
	LogicalFiles int64 `json:"logical_files"`
	// FullBytes is what keeping every file on every receiving member
	// would store; PlannedBytes what the policy stores.
	FullBytes    int64 `json:"full_bytes"`
	PlannedBytes int64 `json:"planned_bytes"`
	// UnderReplicated: some zone is insufficient or a planned copy is
	// still pending on an available member.
	UnderReplicated   bool            `json:"under_replicated"`
	InsufficientZones int             `json:"insufficient_zones"`
	OverCapacityNodes int             `json:"over_capacity_nodes"`
	Pending           int64           `json:"pending"`
	Surplus           int64           `json:"surplus"`
	Zones             []PlacementZone `json:"zones"`
	GeneratedAt       time.Time       `json:"generated_at"`
}

// PlacementPlanRequest asks for the placement status a policy would have,
// without changing the share (meridian.placement_plan_request/v1). Nil
// placement plans full replication.
type PlacementPlanRequest struct {
	Schema    string          `json:"schema"`
	Placement *SharePlacement `json:"placement,omitempty"`
}

// Validate checks PlacementPlanRequest invariants.
func (r *PlacementPlanRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaPlacementPlanRequest); err != nil {
		return err
	}
	if r.Placement != nil {
		if err := r.Placement.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("placement." + e.Field)
		}
	}
	return nil
}

// Validate checks SharePlacementStatus invariants.
func (s *SharePlacementStatus) Validate() error {
	if err := CheckSchema(s.Schema, SchemaSharePlacement); err != nil {
		return err
	}
	if err := ValidateID(s.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if s.Mode != PlacementFull && s.Mode != PlacementHashed {
		return Errorf(CodeInvalidArgument, "unknown mode %q", s.Mode).WithField("mode")
	}
	if err := s.Placement.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("placement." + e.Field)
	}
	return nil
}

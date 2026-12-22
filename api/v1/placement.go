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
	SchemaSharePlacement       = "eridian.share_placement/v1"
	SchemaPlacementPlanRequest = "eridian.placement_plan_request/v1"
	// PG6: what-if dry run with hypothetical servers and a copies
	// comparison.
	SchemaPlacementWhatIfRequest = "eridian.placement_whatif_request/v1"
	SchemaPlacementWhatIf        = "eridian.placement_whatif/v1"
)

// Placement limits.
const (
	// MaxPlacementCopies bounds copies per zone.
	MaxPlacementCopies = 16
	// MaxPlacementFilters bounds the sites and the groups of a policy.
	MaxPlacementFilters = 64
	// MaxWhatIfServers bounds the hypothetical servers of one what-if.
	MaxWhatIfServers = 1024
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
	// Hypothetical: a server that does not exist, added by a what-if
	// (PG6); its NodeID is not a node ID.
	Hypothetical bool `json:"hypothetical,omitempty"`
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
// (eridian.share_placement/v1): per zone how many members can hold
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
	// FullBytes is what keeping every file on every available receiving
	// member would store, whatever the policy's filters; PlannedBytes what
	// the policy stores. Both leave out lost members, so in full mode
	// without filters they are equal.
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
	// LinkWarnings name sending and receiving members that cannot
	// connect in either direction (card PD3: private networks dial out
	// only), at most MaxPlacementLinkWarnings; LinkWarningsTotal counts
	// them all.
	LinkWarnings      []PlacementLinkWarning `json:"link_warnings,omitempty"`
	LinkWarningsTotal int                    `json:"link_warnings_total,omitempty"`
}

// PlacementLinkWarning is one receiving member that cannot pull from a
// sending member: neither can dial the other.
type PlacementLinkWarning struct {
	FromNodeID string `json:"from_node_id"`
	FromName   string `json:"from_name,omitempty"`
	ToNodeID   string `json:"to_node_id"`
	ToName     string `json:"to_name,omitempty"`
	Reason     string `json:"reason"`
}

// MaxPlacementLinkWarnings bounds SharePlacementStatus.link_warnings.
const MaxPlacementLinkWarnings = 100

// PlacementPlanRequest asks for the placement status a policy would have,
// without changing the share (eridian.placement_plan_request/v1). Nil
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

// PlacementExtraServers adds Count hypothetical receiving servers to a
// site in a what-if. GroupIDs are the groups they would join (for a
// policy's group filter).
type PlacementExtraServers struct {
	SiteID   string   `json:"site_id"`
	Count    int      `json:"count"`
	GroupIDs []string `json:"group_ids,omitempty"`
}

// PlacementWhatIfRequest asks what a policy would store if the share's
// members were joined by hypothetical servers, and how other copy counts
// compare (eridian.placement_whatif_request/v1). It changes nothing. Nil
// placement plans full replication. CompareCopies lists copy counts
// (0 = full) to plan with the same filters and servers.
type PlacementWhatIfRequest struct {
	Schema        string                  `json:"schema"`
	Placement     *SharePlacement         `json:"placement,omitempty"`
	ExtraServers  []PlacementExtraServers `json:"extra_servers,omitempty"`
	CompareCopies []int                   `json:"compare_copies,omitempty"`
}

// Validate checks PlacementWhatIfRequest invariants (the controller also
// checks that the sites and groups exist).
func (r *PlacementWhatIfRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaPlacementWhatIfRequest); err != nil {
		return err
	}
	if r.Placement != nil {
		if err := r.Placement.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("placement." + e.Field)
		}
	}
	if len(r.ExtraServers) > MaxPlacementFilters {
		return Errorf(CodeInvalidArgument, "at most %d sites", MaxPlacementFilters).WithField("extra_servers")
	}
	seen, total := map[string]bool{}, 0
	for i, x := range r.ExtraServers {
		f := fmt.Sprintf("extra_servers[%d].", i)
		if err := ValidateID(x.SiteID, PrefixSite); err != nil || seen[x.SiteID] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate site id %q", x.SiteID).WithField(f + "site_id")
		}
		seen[x.SiteID] = true
		if x.Count < 1 || x.Count > MaxWhatIfServers {
			return Errorf(CodeInvalidArgument, "count must be 1 to %d", MaxWhatIfServers).WithField(f + "count")
		}
		if total += x.Count; total > MaxWhatIfServers {
			return Errorf(CodeInvalidArgument, "at most %d hypothetical servers in total", MaxWhatIfServers).WithField(f + "count")
		}
		if err := (&SharePlacement{GroupIDs: x.GroupIDs}).Validate(); err != nil {
			return err.(*Error).WithField(f + err.(*Error).Field)
		}
	}
	if len(r.CompareCopies) > MaxPlacementCopies+1 {
		return Errorf(CodeInvalidArgument, "at most %d copy counts", MaxPlacementCopies+1).WithField("compare_copies")
	}
	cs := map[int]bool{}
	for i, c := range r.CompareCopies {
		if c < 0 || c > MaxPlacementCopies || cs[c] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate copy count %d", c).WithField(fmt.Sprintf("compare_copies[%d]", i))
		}
		cs[c] = true
	}
	return nil
}

// PlacementScenarioZone is one zone of a what-if scenario.
type PlacementScenarioZone struct {
	SiteID          string `json:"site_id"`
	Available       int    `json:"available"`
	EffectiveCopies int    `json:"effective_copies"`
	Insufficient    bool   `json:"insufficient,omitempty"`
	PlannedBytes    int64  `json:"planned_bytes"`
	// ServerBytes is each available eligible server's planned share
	// (PlacementNode.ExpectedBytes); 0 when none is available.
	ServerBytes int64 `json:"server_bytes"`
}

// PlacementScenario summarises the plan of one copy count.
type PlacementScenario struct {
	Copies            int           `json:"copies"` // 0 = full replication
	Mode              PlacementMode `json:"mode"`
	FullBytes         int64         `json:"full_bytes"`
	PlannedBytes      int64         `json:"planned_bytes"`
	InsufficientZones int           `json:"insufficient_zones"`
	// Holders is how many copies of each file the share keeps (the sum
	// of the zones' effective copies).
	Holders int                     `json:"holders"`
	Zones   []PlacementScenarioZone `json:"zones"`
}

// PlacementWhatIf answers a PlacementWhatIfRequest
// (eridian.placement_whatif/v1): Plan is the placement status of the
// requested policy over the members plus the hypothetical servers (marked
// Hypothetical), Scenarios the plans of CompareCopies in request order.
type PlacementWhatIf struct {
	Schema              string               `json:"schema"`
	ShareID             string               `json:"share_id"`
	HypotheticalServers int                  `json:"hypothetical_servers"`
	Plan                SharePlacementStatus `json:"plan"`
	Scenarios           []PlacementScenario  `json:"scenarios"`
}

// Validate checks PlacementWhatIf invariants.
func (w *PlacementWhatIf) Validate() error {
	if err := CheckSchema(w.Schema, SchemaPlacementWhatIf); err != nil {
		return err
	}
	if err := ValidateID(w.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if err := w.Plan.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("plan." + e.Field)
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

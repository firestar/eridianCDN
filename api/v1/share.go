package v1

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Shares (card 09). A share is a replicated folder (eridian.share/v1,
// resource "share") with one sync policy: schedule, bandwidth limits,
// retention of replaced versions and exclusions. A membership
// (eridian.share_member/v1, resource "share_member") places a share on one
// node at a node-local folder with a role. Memberships reach the node in its
// ClusterSnapshot; the node validates that the folder is accessible and
// reports the result back in its heartbeats.
//
// Shares and memberships only replicate. They never publish content: a
// share is served only through an explicitly created service (card 11), and
// no share or membership change alters a node's delivery state.

// Share limits.
const (
	// MaxNodeShares bounds memberships per node.
	MaxNodeShares = 256
	// MaxExclusions bounds exclusion patterns per share.
	MaxExclusions = 256
	// MaxScheduleWindows bounds windows per schedule.
	MaxScheduleWindows = 32
	// MaxShareBatch bounds the nodes in one share assignment request.
	MaxShareBatch = 1000
	// MaxLocalPathLen bounds node-local folder paths (bytes).
	MaxLocalPathLen = 4096
	// MinBandwidth and MaxBandwidth bound non-zero limits (bytes/s); 0
	// means unlimited.
	MinBandwidth uint64 = 64 << 10
	MaxBandwidth uint64 = 100 << 30
	// MaxRetentionDays and MaxRetentionVersions bound retention.
	MaxRetentionDays     = 3650
	MaxRetentionVersions = 1000

	maxPatternLen = 256
)

// ShareRole is what a member does with changes.
type ShareRole string

const (
	ShareReadWrite   ShareRole = "read_write"   // sends local changes, applies remote ones
	ShareReceiveOnly ShareRole = "receive_only" // applies remote changes; local changes are never sent
	ShareSendOnly    ShareRole = "send_only"    // sends local changes; remote changes are never applied
)

// Valid reports whether r is a known role.
func (r ShareRole) Valid() bool {
	return r == ShareReadWrite || r == ShareReceiveOnly || r == ShareSendOnly
}

// Receives reports whether the role writes remote changes into the local
// folder, so the folder must be writable.
func (r ShareRole) Receives() bool { return r == ShareReadWrite || r == ShareReceiveOnly }

// ScheduleMode selects when transfers may run.
type ScheduleMode string

const (
	ScheduleContinuous ScheduleMode = "continuous" // always
	ScheduleManual     ScheduleMode = "manual"     // only when an operator starts a sync
	ScheduleWindows    ScheduleMode = "windows"    // only inside the listed windows (UTC)
)

// ScheduleWindow is a daily UTC time range. End before Start wraps past
// midnight into the next day; the window belongs to the day it starts.
type ScheduleWindow struct {
	Days  []string `json:"days,omitempty"` // "mon".."sun"; empty = every day
	Start string   `json:"start"`          // "HH:MM"
	End   string   `json:"end"`            // "HH:MM" or "24:00"
}

// ShareSchedule says when a share's transfers may run.
type ShareSchedule struct {
	Mode    ScheduleMode     `json:"mode"`
	Windows []ScheduleWindow `json:"windows,omitempty"`
}

// ShareBandwidth limits transfer rates in bytes per second; 0 = unlimited.
type ShareBandwidth struct {
	// PerTransfer caps each file transfer of this share.
	PerTransfer uint64 `json:"per_transfer_bytes_per_second,omitempty"`
	// PerNode caps all of this share's transfers into or out of one node.
	PerNode uint64 `json:"per_node_bytes_per_second,omitempty"`
}

// ShareRetention keeps replaced and deleted file versions on members
// (enforced by card 24): at most Versions per file, none older than Days.
// Zero keeps none.
type ShareRetention struct {
	Days     int `json:"days"`
	Versions int `json:"versions"`
}

// SharePolicy is a share's sync policy.
type SharePolicy struct {
	Schedule  ShareSchedule  `json:"schedule"`
	Bandwidth ShareBandwidth `json:"bandwidth"`
	Retention ShareRetention `json:"retention"`
	// Exclusions are share-relative patterns of paths never indexed or
	Exclusions []string `json:"exclusions,omitempty"`
	// Placement decides which receiving members keep each file (card 12);
	// nil = full replication on every receiving member.
	Placement *SharePlacement `json:"placement,omitempty"`
}

// DefaultSharePolicy is used when a share is created without a policy:
// continuous, unlimited, 14 days / 10 versions retained, no exclusions.
func DefaultSharePolicy() SharePolicy {
	return SharePolicy{Schedule: ShareSchedule{Mode: ScheduleContinuous}, Retention: ShareRetention{Days: 14, Versions: 10}}
}

// Share is a replicated folder (eridian.share/v1, resource "share").
type Share struct {
	Schema      string `json:"schema"`
	ID          string `json:"id"` // share_...
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Paused stops every member's transfers; indexing continues.
	Paused      bool        `json:"paused"`
	PauseReason string      `json:"pause_reason,omitempty"`
	Policy      SharePolicy `json:"policy"`
	Revision    uint64      `json:"revision"`
}

// ShareRequest creates or replaces a share (eridian.share_request/v1).
// A nil policy means DefaultSharePolicy on create and "unchanged" on
// replace. Pause has its own request (SharePause).
type ShareRequest struct {
	Schema      string       `json:"schema"`
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	Policy      *SharePolicy `json:"policy,omitempty"`
}

// SharePause pauses or resumes a share or one membership
// (eridian.share_pause/v1).
type SharePause struct {
	Schema string `json:"schema"`
	Paused bool   `json:"paused"`
	Reason string `json:"reason,omitempty"`
}

// MemberState is a membership's state on its node.
type MemberState string

const (
	// MemberPending: the node has not reported on this membership revision
	// yet (offline, or the snapshot is still in flight).
	MemberPending MemberState = "pending"
	MemberActive  MemberState = "active" // folder accepted, indexed, syncing
	MemberPaused  MemberState = "paused" // accepted and indexed; transfers paused
	// MemberRejected: the node refused the folder (overlaps another share
	// or the data directory, inaccessible, not a directory, wrong platform).
	// Nothing is indexed or transferred until the membership is fixed.
	MemberRejected MemberState = "rejected"
	// MemberUnavailable: an accepted folder became inaccessible (e.g.
	// volume unmounted); the index is kept, nothing is deleted.
	MemberUnavailable MemberState = "unavailable"
)

func (s MemberState) reportable() bool {
	return s == MemberActive || s == MemberPaused || s == MemberRejected || s == MemberUnavailable
}

// ShareMemberStatus is the live state of a membership, combined from the
// node's last heartbeat. It is never stored with the membership.
type ShareMemberStatus struct {
	State   MemberState `json:"state"`
	Message string      `json:"message,omitempty"`
	// ReportedAt is the heartbeat that carried the report (absent: none).
	ReportedAt *time.Time `json:"reported_at,omitempty"`
	// ReportedRevision is the membership revision the report is about.
	ReportedRevision uint64 `json:"reported_revision,omitempty"`
	// Writable / WritableRoot as reported (card ST2; ShareReport).
	Writable     *bool  `json:"writable,omitempty"`
	WritableRoot string `json:"writable_root,omitempty"`
}

// ShareMember places a share on a node (eridian.share_member/v1,
// resource "share_member"). Path is canonical for OS, the node's platform
// when the membership was written.
type ShareMember struct {
	Schema   string    `json:"schema"`
	ShareID  string    `json:"share_id"`
	NodeID   string    `json:"node_id"`
	Role     ShareRole `json:"role"`
	Path     string    `json:"path"`
	OS       string    `json:"os"`
	Paused   bool      `json:"paused"`
	Revision uint64    `json:"revision"`
	// Status is filled in API responses only.
	Status *ShareMemberStatus `json:"status,omitempty"`
}

// ShareMemberID is the store ID of the membership of node in share. Node
// first, so one node's memberships are adjacent.
func ShareMemberID(nodeID, shareID string) string { return nodeID + "." + shareID }

// ShareMemberRequest creates or replaces one membership
// (eridian.share_member_request/v1). Path is a node-local absolute folder;
// Windows paths may use '/' or '\'.
type ShareMemberRequest struct {
	Schema string    `json:"schema"`
	Role   ShareRole `json:"role"`
	Path   string    `json:"path"`
	Paused bool      `json:"paused,omitempty"`
}

// ShareAssignmentItem is one node in a ShareAssignment.
type ShareAssignmentItem struct {
	NodeID string    `json:"node_id"`
	Role   ShareRole `json:"role"`
	Path   string    `json:"path"`
	Paused bool      `json:"paused,omitempty"`
}

// ShareAssignment adds, replaces and removes many memberships of one share
// in one all-or-nothing change (eridian.share_assignment/v1).
type ShareAssignment struct {
	Schema string                `json:"schema"`
	Assign []ShareAssignmentItem `json:"assign,omitempty"`
	Remove []string              `json:"remove,omitempty"` // node IDs
}

// ShareAssignmentResult answers a ShareAssignment
// (eridian.share_assignment_result/v1).
type ShareAssignmentResult struct {
	Schema  string        `json:"schema"`
	ShareID string        `json:"share_id"`
	Members []ShareMember `json:"members"` // created or changed
	Removed []string      `json:"removed"` // node IDs removed
}

// NodeShare is one membership as delivered to its node in the
// ClusterSnapshot. Paused is effective: the share or the membership is
// paused.
type NodeShare struct {
	ShareID        string      `json:"share_id"`
	Name           string      `json:"name"`
	Role           ShareRole   `json:"role"`
	Path           string      `json:"path"`
	Paused         bool        `json:"paused"`
	Policy         SharePolicy `json:"policy"`
	ShareRevision  uint64      `json:"share_revision"`
	MemberRevision uint64      `json:"member_revision"`
	// Peers are the share's other members (card 10): receivers pull from
	// peers whose role sends, senders serve peers whose role receives.
	Peers []SharePeer `json:"peers,omitempty"`
	// PeerSet: the peers come from the share's peer set in
	// ControlResponse.PeerSets instead of Peers (card 40 follow-up; only
	// for agents advertising CapabilityPeerSets). Peers is then empty on
	// the wire; the agent fills it in for its consumers.
	PeerSet bool `json:"peer_set,omitempty"`
	// Actions are pending operator restores and conflict resolutions this
	// member executes once each (card 24).
	Actions []ShareAction `json:"actions,omitempty"`
}

// ShareReport is a node's state for one membership, sent in heartbeats.
type ShareReport struct {
	ShareID        string      `json:"share_id"`
	MemberRevision uint64      `json:"member_revision"`
	State          MemberState `json:"state"`
	Message        string      `json:"message,omitempty"`
	// Placement figures (card 12), zero until the replicator knows them:
	// live files and bytes in the local index, free bytes on the folder's
	// volume, paths still waiting for replication work and surplus copies
	// retained until their designated holders are verified.
	Files     int64  `json:"files,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	FreeBytes uint64 `json:"free_bytes,omitempty"`
	Pending   int64  `json:"pending,omitempty"`
	Surplus   int64  `json:"surplus,omitempty"`
	// Conflicts and retention (card 24): open conflicts (newest first, at
	// most MaxReportedConflicts) and their total, retained versions (newest
	// first, at most MaxReportedVersions), their total and bytes, and the
	// outcomes of the snapshot's actions.
	Conflicts     []ShareConflict     `json:"conflicts,omitempty"`
	ConflictCount int                 `json:"conflict_count,omitempty"`
	Versions      []RetainedVersion   `json:"versions,omitempty"`
	VersionCount  int                 `json:"version_count,omitempty"`
	RetainedBytes int64               `json:"retained_bytes,omitempty"`
	ActionResults []ShareActionResult `json:"action_results,omitempty"`
	// FileVersions (PG3): this member's current version of the paths that
	// matter most (open conflicts and their copies, retained paths, then
	// the most recently changed), at most MaxReportedFileVersions. All
	// roles report them. Omitted by older agents.
	FileVersions []FileVersion `json:"file_versions,omitempty"`
	// ReceivedBytes are payload bytes this member received for the share
	// since the agent's boot (cumulative; v25 console transfer rate).
	// Omitted by older agents.
	ReceivedBytes *uint64 `json:"received_bytes,omitempty"`
	// IndexSeq is this member's index change sequence for the share: it
	// grows by one with every change the index records (PG7 catch-up:
	// receivers compare it with the sequence they applied). All roles
	// report it. Omitted by older agents.
	IndexSeq uint64 `json:"index_seq,omitempty"`
	// Catchup (PG7): a receiving member's remaining work, staged chunks
	// and transfers in progress. Omitted by older agents and senders.
	Catchup *ShareCatchup `json:"catchup,omitempty"`
	// Writable (card ST2): whether the folder's mount is read-write for
	// the agent process (Linux; systemd ReadWritePaths); WritableRoot is
	// that mount point. Absent when unknown (other platforms, older
	// agents). The console warns when false: writes fail with EROFS.
	Writable     *bool  `json:"writable,omitempty"`
	WritableRoot string `json:"writable_root,omitempty"`
}

// ---- validation ----

var (
	shareNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
	clockRe     = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$|^24:00$`)
	weekdays    = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday,
		"wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}
)

func validateShareName(name string) error {
	if !shareNameRe.MatchString(name) {
		return NewError(CodeInvalidArgument, "name must start with a letter and use 1-64 letters, digits, '_' or '-'").WithField("name")
	}
	return nil
}

func clockMinutes(s string) int {
	var h, m int
	fmt.Sscanf(s, "%d:%d", &h, &m)
	return h*60 + m
}

// Validate checks ShareSchedule invariants.
func (s *ShareSchedule) Validate() error {
	switch s.Mode {
	case ScheduleContinuous, ScheduleManual:
		if len(s.Windows) > 0 {
			return Errorf(CodeInvalidArgument, "windows are only allowed with mode %q", ScheduleWindows).WithField("windows")
		}
		return nil
	case ScheduleWindows:
	default:
		return Errorf(CodeInvalidArgument, "unknown schedule mode %q", s.Mode).WithField("mode")
	}
	if len(s.Windows) == 0 || len(s.Windows) > MaxScheduleWindows {
		return Errorf(CodeInvalidArgument, "mode %q needs 1-%d windows", ScheduleWindows, MaxScheduleWindows).WithField("windows")
	}
	for i, w := range s.Windows {
		f := fmt.Sprintf("windows[%d]", i)
		if !clockRe.MatchString(w.Start) || w.Start == "24:00" {
			return NewError(CodeInvalidArgument, "start must be HH:MM (00:00-23:59, UTC)").WithField(f + ".start")
		}
		if !clockRe.MatchString(w.End) {
			return NewError(CodeInvalidArgument, "end must be HH:MM (00:00-24:00, UTC)").WithField(f + ".end")
		}
		if clockMinutes(w.Start) == clockMinutes(w.End)%(24*60) {
			return NewError(CodeInvalidArgument, "window must not be empty or a full day; use mode continuous").WithField(f + ".end")
		}
		seen := map[string]bool{}
		for j, d := range w.Days {
			if _, ok := weekdays[d]; !ok || seen[d] {
				return Errorf(CodeInvalidArgument, "invalid or duplicate day %q (mon..sun)", d).WithField(fmt.Sprintf("%s.days[%d]", f, j))
			}
			seen[d] = true
		}
	}
	return nil
}

func windowDay(w ScheduleWindow, d time.Weekday) bool {
	if len(w.Days) == 0 {
		return true
	}
	for _, x := range w.Days {
		if weekdays[x] == d {
			return true
		}
	}
	return false
}

// Allows reports whether transfers may run at t under s. Manual schedules
// never run on their own.
func (s ShareSchedule) Allows(t time.Time) bool {
	switch s.Mode {
	case ScheduleContinuous:
		return true
	case ScheduleWindows:
	default:
		return false
	}
	t = t.UTC()
	m := t.Hour()*60 + t.Minute()
	for _, w := range s.Windows {
		start, end := clockMinutes(w.Start), clockMinutes(w.End)
		if start < end {
			if windowDay(w, t.Weekday()) && m >= start && m < end {
				return true
			}
			continue
		}
		// Wraps midnight: evening part today, morning part from yesterday.
		if (windowDay(w, t.Weekday()) && m >= start) || (windowDay(w, (t.Weekday()+6)%7) && m < end) {
			return true
		}
	}
	return false
}

func validBandwidth(v uint64) bool { return v == 0 || (v >= MinBandwidth && v <= MaxBandwidth) }

// Validate checks SharePolicy invariants.
func (p *SharePolicy) Validate() error {
	if err := p.Schedule.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("schedule." + e.Field)
	}
	if !validBandwidth(p.Bandwidth.PerTransfer) {
		return Errorf(CodeInvalidArgument, "limit must be 0 (unlimited) or %d-%d bytes/s", MinBandwidth, MaxBandwidth).
			WithField("bandwidth.per_transfer_bytes_per_second")
	}
	if !validBandwidth(p.Bandwidth.PerNode) {
		return Errorf(CodeInvalidArgument, "limit must be 0 (unlimited) or %d-%d bytes/s", MinBandwidth, MaxBandwidth).
			WithField("bandwidth.per_node_bytes_per_second")
	}
	if p.Bandwidth.PerNode != 0 && p.Bandwidth.PerTransfer > p.Bandwidth.PerNode {
		return NewError(CodeInvalidArgument, "per-transfer limit must not exceed the per-node limit").
			WithField("bandwidth.per_transfer_bytes_per_second")
	}
	if p.Retention.Days < 0 || p.Retention.Days > MaxRetentionDays {
		return Errorf(CodeInvalidArgument, "retention days must be 0-%d", MaxRetentionDays).WithField("retention.days")
	}
	if p.Retention.Versions < 0 || p.Retention.Versions > MaxRetentionVersions {
		return Errorf(CodeInvalidArgument, "retention versions must be 0-%d", MaxRetentionVersions).WithField("retention.versions")
	}
	if len(p.Exclusions) > MaxExclusions {
		return Errorf(CodeInvalidArgument, "at most %d exclusions", MaxExclusions).WithField("exclusions")
	}
	seen := map[string]bool{}
	for i, x := range p.Exclusions {
		if _, err := compilePattern(x); err != nil || seen[x] {
			msg := "duplicate exclusion"
			if err != nil {
				msg = err.Error()
			}
			return NewError(CodeInvalidArgument, msg).WithField(fmt.Sprintf("exclusions[%d]", i))
		}
		seen[x] = true
	}
	if p.Placement != nil {
		if err := p.Placement.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("placement." + e.Field)
		}
	}
	return nil
}

func validateShareText(desc, reason string) error {
	if !validText(desc, 1024) {
		return NewError(CodeInvalidArgument, "description must be at most 1024 printable characters").WithField("description")
	}
	if !validText(reason, maxReasonLen) {
		return Errorf(CodeInvalidArgument, "reason must be at most %d printable bytes", maxReasonLen).WithField("pause_reason")
	}
	return nil
}

// Validate checks Share invariants.
func (s *Share) Validate() error {
	if err := CheckSchema(s.Schema, SchemaShare); err != nil {
		return err
	}
	if err := ValidateID(s.ID, PrefixShare); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := validateShareName(s.Name); err != nil {
		return err
	}
	if err := validateShareText(s.Description, s.PauseReason); err != nil {
		return err
	}
	if err := s.Policy.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("policy." + e.Field)
	}
	return nil
}

// Validate checks ShareRequest invariants.
func (r *ShareRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaShareRequest); err != nil {
		return err
	}
	if err := validateShareName(r.Name); err != nil {
		return err
	}
	if err := validateShareText(r.Description, ""); err != nil {
		return err
	}
	if r.Policy != nil {
		if err := r.Policy.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("policy." + e.Field)
		}
	}
	return nil
}

// Validate checks SharePause invariants.
func (p *SharePause) Validate() error {
	if err := CheckSchema(p.Schema, SchemaSharePause); err != nil {
		return err
	}
	if !validText(p.Reason, maxReasonLen) {
		return Errorf(CodeInvalidArgument, "reason must be at most %d printable bytes", maxReasonLen).WithField("reason")
	}
	return nil
}

func validateRolePath(role ShareRole, goos, p string, exact bool) error {
	if !role.Valid() {
		return Errorf(CodeInvalidArgument, "unknown role %q (read_write, receive_only, send_only)", role).WithField("role")
	}
	clean, err := CleanLocalPath(goos, p)
	if err != nil {
		return err.(*Error).WithField("path")
	}
	if exact && clean != p {
		return Errorf(CodeInvalidArgument, "path is not canonical, want %q", clean).WithField("path")
	}
	return nil
}

// Validate checks ShareMember invariants.
func (m *ShareMember) Validate() error {
	if err := CheckSchema(m.Schema, SchemaShareMember); err != nil {
		return err
	}
	if err := ValidateID(m.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if err := ValidateID(m.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if m.OS != "linux" && m.OS != "windows" {
		return Errorf(CodeInvalidArgument, "unsupported os %q", m.OS).WithField("os")
	}
	if err := validateRolePath(m.Role, m.OS, m.Path, true); err != nil {
		return err
	}
	if s := m.Status; s != nil && s.State != MemberPending && !s.State.reportable() {
		return Errorf(CodeInvalidArgument, "unknown state %q", s.State).WithField("status.state")
	}
	return nil
}

// Validate checks ShareMemberRequest invariants that do not depend on the
// node (the path is checked against the node's platform by the controller).
func (r *ShareMemberRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaShareMemberRequest); err != nil {
		return err
	}
	return validateRequestRolePath(r.Role, r.Path)
}

func validateRequestRolePath(role ShareRole, p string) error {
	if !role.Valid() {
		return Errorf(CodeInvalidArgument, "unknown role %q (read_write, receive_only, send_only)", role).WithField("role")
	}
	if p == "" || len(p) > MaxLocalPathLen || !utf8.ValidString(p) {
		return Errorf(CodeInvalidArgument, "path must be 1-%d bytes of UTF-8", MaxLocalPathLen).WithField("path")
	}
	return nil
}

// Validate checks ShareAssignment invariants.
func (a *ShareAssignment) Validate() error {
	if err := CheckSchema(a.Schema, SchemaShareAssignment); err != nil {
		return err
	}
	if len(a.Assign)+len(a.Remove) == 0 || len(a.Assign)+len(a.Remove) > MaxShareBatch {
		return Errorf(CodeInvalidArgument, "assign and remove together must name 1-%d nodes", MaxShareBatch).WithField("assign")
	}
	seen := map[string]bool{}
	for i, it := range a.Assign {
		f := fmt.Sprintf("assign[%d]", i)
		if err := ValidateID(it.NodeID, PrefixNode); err != nil || seen[it.NodeID] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate node id %q", it.NodeID).WithField(f + ".node_id")
		}
		seen[it.NodeID] = true
		if err := validateRequestRolePath(it.Role, it.Path); err != nil {
			e := err.(*Error)
			return e.WithField(f + "." + e.Field)
		}
	}
	for i, id := range a.Remove {
		if err := ValidateID(id, PrefixNode); err != nil || seen[id] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate node id %q", id).WithField(fmt.Sprintf("remove[%d]", i))
		}
		seen[id] = true
	}
	return nil
}

// Validate checks NodeShare invariants for node self running goos.
func (s *NodeShare) validate(goos, self string) error {
	if err := ValidateID(s.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if err := validateShareName(s.Name); err != nil {
		return err
	}
	if err := validateRolePath(s.Role, goos, s.Path, true); err != nil {
		return err
	}
	if s.ShareRevision == 0 || s.MemberRevision == 0 {
		return NewError(CodeInvalidArgument, "share_revision and member_revision start at 1").WithField("member_revision")
	}
	if err := s.Policy.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("policy." + e.Field)
	}
	if err := validateSharePeers(s.Peers, self); err != nil {
		return err
	}
	return nil
}

func validateNodeShares(shares []NodeShare, goos, self string) error {
	if len(shares) > MaxNodeShares {
		return Errorf(CodeInvalidArgument, "at most %d shares per node", MaxNodeShares).WithField("shares")
	}
	seen := map[string]bool{}
	for i := range shares {
		if err := shares[i].validate(goos, self); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("shares[%d].%s", i, e.Field))
		}
		if seen[shares[i].ShareID] {
			return NewError(CodeInvalidArgument, "duplicate share").WithField(fmt.Sprintf("shares[%d].share_id", i))
		}
		seen[shares[i].ShareID] = true
	}
	return nil
}

func validateShareReports(reports []ShareReport) error {
	if len(reports) > MaxNodeShares {
		return Errorf(CodeInvalidArgument, "at most %d share reports", MaxNodeShares).WithField("shares")
	}
	seen := map[string]bool{}
	for i, r := range reports {
		f := fmt.Sprintf("shares[%d]", i)
		if err := ValidateID(r.ShareID, PrefixShare); err != nil || seen[r.ShareID] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate share id %q", r.ShareID).WithField(f + ".share_id")
		}
		seen[r.ShareID] = true
		if !r.State.reportable() {
			return Errorf(CodeInvalidArgument, "unknown state %q", r.State).WithField(f + ".state")
		}
		if !validText(r.Message, maxMessageLen) {
			return Errorf(CodeInvalidArgument, "message must be at most %d printable bytes", maxMessageLen).WithField(f + ".message")
		}
		if r.Files < 0 || r.Bytes < 0 || r.Pending < 0 || r.Surplus < 0 {
			return NewError(CodeInvalidArgument, "files, bytes, pending and surplus must be >= 0").WithField(f + ".files")
		}
		if r.Catchup != nil {
			if err := r.Catchup.Validate(f + ".catchup"); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- node-local paths ----

// System locations no share may cover (exact or below).
var (
	linuxSystemDirs   = []string{"/proc", "/sys", "/dev", "/run", "/boot"}
	windowsSystemDirs = []string{`\WINDOWS`}
)

// CleanLocalPath validates p as a share folder on a node running goos
// ("linux" or "windows") and returns its canonical form. Linux paths must
// be absolute and clean, not "/" and not inside /proc, /sys, /dev, /run or
// /boot. Windows paths must be drive paths ("D:\Sync\web", '/' accepted and
// turned into '\', drive letter upper-cased), not a drive root, not inside
// \Windows, without UNC or device prefixes, reserved names, forbidden
// characters or segments ending in a dot or space. Whether the folder
// exists and is accessible is checked by the node.
func CleanLocalPath(goos, p string) (string, error) {
	if p == "" || len(p) > MaxLocalPathLen || !utf8.ValidString(p) {
		return "", Errorf(CodeInvalidArgument, "path must be 1-%d bytes of UTF-8", MaxLocalPathLen)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", NewError(CodeInvalidArgument, "path contains control characters")
		}
	}
	switch goos {
	case "linux":
		return cleanLinux(p)
	case "windows":
		return cleanWindows(p)
	}
	return "", Errorf(CodeInvalidArgument, "unsupported node os %q", goos)
}

func cleanLinux(p string) (string, error) {
	if !strings.HasPrefix(p, "/") {
		return "", Errorf(CodeInvalidArgument, "path %q must be absolute", p)
	}
	if c := path.Clean(p); c != p {
		return "", Errorf(CodeInvalidArgument, "path %q must be clean (no trailing '/', '.', '..' or '//'), want %q", p, c)
	}
	if p == "/" {
		return "", NewError(CodeInvalidArgument, "path must not be the filesystem root")
	}
	for _, d := range linuxSystemDirs {
		if pathWithinSep(p, d, "/") || pathWithinSep(d, p, "/") {
			return "", Errorf(CodeInvalidArgument, "path %q overlaps system directory %s", p, d)
		}
	}
	return p, nil
}

func cleanWindows(p string) (string, error) {
	p = strings.ReplaceAll(p, "/", `\`)
	c := p[0] | 0x20
	if len(p) < 3 || c < 'a' || c > 'z' || p[1] != ':' || p[2] != '\\' || strings.HasPrefix(p, `\\`) {
		return "", Errorf(CodeInvalidArgument, `path %q must be an absolute drive path like D:\Sync\share (UNC and device paths are not supported)`, p)
	}
	rest := p[3:]
	if rest == "" {
		return "", NewError(CodeInvalidArgument, "path must not be a drive root")
	}
	segs := strings.Split(rest, `\`)
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", Errorf(CodeInvalidArgument, `path %q must be clean (no trailing '\', '.', '..' or empty segments)`, p)
		}
		if len(seg) > 255 {
			return "", Errorf(CodeInvalidArgument, "path %q has a segment over 255 bytes", p)
		}
		if strings.ContainsAny(seg, `<>:"|?*`) {
			return "", Errorf(CodeInvalidArgument, `path %q contains one of <>:"|?*`, p)
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return "", Errorf(CodeInvalidArgument, "path %q has a segment ending in dot or space", p)
		}
		base, _, _ := strings.Cut(strings.ToLower(seg), ".")
		if windowsReserved[strings.TrimRight(base, " ")] {
			return "", Errorf(CodeInvalidArgument, "path %q uses reserved name %q", p, seg)
		}
	}
	out := strings.ToUpper(p[:1]) + `:\` + strings.Join(segs, `\`)
	up := strings.ToUpper(out[2:])
	for _, d := range windowsSystemDirs {
		if pathWithinSep(up, d, `\`) || pathWithinSep(d, up, `\`) {
			return "", Errorf(CodeInvalidArgument, "path %q overlaps system directory %s", out, out[:2]+d)
		}
	}
	return out, nil
}

// pathWithinSep reports whether p equals dir or lies below it.
func pathWithinSep(p, dir, sep string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, sep)+sep)
}

// LocalPathsOverlap reports whether canonical paths a and b on a node
// running goos are the same folder or nested in one another. Windows
// compares case-insensitively.
func LocalPathsOverlap(goos, a, b string) bool {
	sep := "/"
	if goos == "windows" {
		sep, a, b = `\`, strings.ToUpper(a), strings.ToUpper(b)
	}
	return pathWithinSep(a, b, sep) || pathWithinSep(b, a, sep)
}

// ---- exclusions ----

// ExclusionSet is a compiled list of exclusion patterns. Patterns use '/'
// and match canonical share-relative paths (ValidatePath), case-sensitive:
//
//   - "*" and "?" match within one segment, "[...]" a character class
//     (path.Match syntax); a "**" segment matches zero or more segments.
//   - A pattern without '/' (e.g. "*.tmp", "node_modules") matches a name
//     at any depth; a pattern with a leading or inner '/' is anchored at
//     the share root ("/build", "logs/*.gz").
//   - A trailing '/' matches directories only ("cache/").
//   - Everything below an excluded directory is excluded.
type ExclusionSet struct {
	pats []exclusion
}

type exclusion struct {
	segs     []string
	anchored bool
	dirOnly  bool
}

func compilePattern(p string) (exclusion, error) {
	var x exclusion
	if p == "" || len(p) > maxPatternLen || !utf8.ValidString(p) {
		return x, fmt.Errorf("exclusion must be 1-%d bytes of UTF-8", maxPatternLen)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return x, fmt.Errorf("exclusion %q must not contain control characters or '\\' (use '/')", p)
		}
	}
	if strings.HasSuffix(p, "/") {
		x.dirOnly, p = true, strings.TrimSuffix(p, "/")
	}
	if strings.HasPrefix(p, "/") {
		x.anchored, p = true, strings.TrimPrefix(p, "/")
	}
	if p == "" {
		return x, fmt.Errorf("exclusion must name something below the share root")
	}
	x.segs = strings.Split(p, "/")
	if len(x.segs) > 1 {
		x.anchored = true
	}
	for _, s := range x.segs {
		if s == "" || s == "." || s == ".." {
			return x, fmt.Errorf("exclusion %q has an empty, '.' or '..' segment", p)
		}
		if s != "**" && strings.Contains(s, "**") {
			return x, fmt.Errorf("exclusion %q: '**' must be a whole segment", p)
		}
		if _, err := path.Match(s, ""); err != nil {
			return x, fmt.Errorf("exclusion %q is not a valid pattern", p)
		}
	}
	return x, nil
}

// CompileExclusions validates and compiles patterns.
func CompileExclusions(patterns []string) (*ExclusionSet, error) {
	set := &ExclusionSet{}
	for i, p := range patterns {
		x, err := compilePattern(p)
		if err != nil {
			return nil, NewError(CodeInvalidArgument, err.Error()).WithField(fmt.Sprintf("exclusions[%d]", i))
		}
		set.pats = append(set.pats, x)
	}
	return set, nil
}

// Empty reports whether the set excludes nothing.
func (e *ExclusionSet) Empty() bool { return e == nil || len(e.pats) == 0 }

// Match reports whether the path rel itself (a directory when dir) matches
// a pattern. Walkers that never descend into excluded directories need
// only this; otherwise use Excluded.
func (e *ExclusionSet) Match(rel string, dir bool) bool {
	if e.Empty() || rel == "" {
		return false
	}
	return e.match(strings.Split(rel, "/"), dir)
}

// Excluded reports whether rel or any of its parent directories matches.
func (e *ExclusionSet) Excluded(rel string, dir bool) bool {
	if e.Empty() || rel == "" {
		return false
	}
	segs := strings.Split(rel, "/")
	for k := 1; k <= len(segs); k++ {
		if e.match(segs[:k], k < len(segs) || dir) {
			return true
		}
	}
	return false
}

func (e *ExclusionSet) match(segs []string, dir bool) bool {
	for _, x := range e.pats {
		if x.dirOnly && !dir {
			continue
		}
		if !x.anchored {
			if ok, _ := path.Match(x.segs[0], segs[len(segs)-1]); ok {
				return true
			}
			continue
		}
		if matchSegs(x.segs, segs) {
			return true
		}
	}
	return false
}

func matchSegs(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(segs); i++ {
				if matchSegs(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, _ := path.Match(pat[0], segs[0]); !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

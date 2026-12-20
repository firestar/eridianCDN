package v1

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Card 24: version vectors, conflicts, retained versions and the
// restore/resolve actions an operator sends to a share member.

// Schema identifiers (card 24).
const (
	SchemaShareConflicts     = "eridian.share_conflicts/v1"
	SchemaShareVersions      = "eridian.share_versions/v1"
	SchemaShareAction        = "eridian.share_action/v1"
	SchemaShareActionRequest = "eridian.share_action_request/v1"
	SchemaShareActionList    = "eridian.share_action_list/v1"
)

// ResourceShareAction is an operator restore/resolve request (sact_...).
const ResourceShareAction ResourceKind = "share_action"

// PrefixShareAction identifies share actions.
const PrefixShareAction = "sact"

func init() { idPrefixes[PrefixShareAction] = true }

// Bounds of the card 24 contracts.
const (
	// MaxVersionVectorNodes bounds the nodes one version vector names.
	MaxVersionVectorNodes = 1024
	// MaxReportedConflicts and MaxReportedVersions bound what one share
	// report lists (newest first); the counts are always complete.
	MaxReportedConflicts = 100
	MaxReportedVersions  = 200
	// MaxNodeShareActions bounds the pending actions delivered per share.
	MaxNodeShareActions = 64
	// MaxReportedActionResults bounds the action results one report lists.
	MaxReportedActionResults = 64
)

// VersionVector says which changes a file version descends from: for every
// node that changed the path, the counter of its latest change included.
// Version order is decided only by vectors, never by clocks, so a node
// with a skewed clock or one rejoining after an outage cannot replace a
// version it has not seen. Two versions where neither vector includes
// the other are concurrent edits: a conflict.
type VersionVector map[string]uint64

// Ordering is the result of comparing two version vectors.
type Ordering int

const (
	VersionEqual      Ordering = iota // same history
	VersionBefore                     // a is an ancestor of b
	VersionAfter                      // a descends from b
	VersionConcurrent                 // neither includes the other
)

func (o Ordering) String() string {
	return [...]string{"equal", "before", "after", "concurrent"}[o]
}

// Compare orders a against b.
func (a VersionVector) Compare(b VersionVector) Ordering {
	less, more := false, false
	for k, av := range a {
		bv := b[k]
		if av > bv {
			more = true
		} else if av < bv {
			less = true
		}
	}
	for k, bv := range b {
		if _, ok := a[k]; !ok && bv > 0 {
			less = true
		}
	}
	switch {
	case less && more:
		return VersionConcurrent
	case less:
		return VersionBefore
	case more:
		return VersionAfter
	}
	return VersionEqual
}

// Merge returns the element-wise maximum of a and b (a new map).
func (a VersionVector) Merge(b VersionVector) VersionVector {
	out := make(VersionVector, max(len(a), len(b)))
	for k, v := range a {
		if v > 0 {
			out[k] = v
		}
	}
	for k, v := range b {
		if v > out[k] {
			out[k] = v
		}
	}
	return out
}

// String encodes v as "key:counter,..." sorted by key ("" when empty), the
// node-local storage form.
func (v VersionVector) String() string {
	keys := make([]string, 0, len(v))
	for k, n := range v {
		if n > 0 {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(strconv.FormatUint(v[k], 10))
	}
	return b.String()
}

// ParseVersionVector decodes the String form.
func ParseVersionVector(s string) (VersionVector, error) {
	v := VersionVector{}
	if s == "" {
		return v, nil
	}
	for _, part := range strings.Split(s, ",") {
		k, n, ok := strings.Cut(part, ":")
		c, err := strconv.ParseUint(n, 10, 64)
		if !ok || k == "" || err != nil {
			return nil, fmt.Errorf("malformed version vector %q", s)
		}
		v[k] = c
	}
	return v, nil
}

// Validate checks a vector on the wire: node ID keys, positive counters.
func (v VersionVector) Validate() error {
	if len(v) > MaxVersionVectorNodes {
		return NewError(CodeInvalidArgument, "version vector names too many nodes").WithField("version")
	}
	for k, n := range v {
		if ValidateID(k, PrefixNode) != nil || n == 0 {
			return Errorf(CodeInvalidArgument, "version vector entry %q:%d must be a node ID with a positive counter", k, n).WithField("version")
		}
	}
	return nil
}

// ShareConflict is a concurrent edit a member detected and settled
// without losing data: the deterministic winner (later mtime, then larger
// hash; content always beats a deletion) stays at Path, the other version
// was kept as CopyPath, a normal file that replicates like any other.
type ShareConflict struct {
	ID         string    `json:"id"` // node-local, unique per member
	Path       string    `json:"path"`
	CopyPath   string    `json:"copy_path"`
	CopyHash   string    `json:"copy_hash"`
	CopySize   int64     `json:"copy_size"`
	WinnerHash string    `json:"winner_hash,omitempty"`
	DetectedAt time.Time `json:"detected_at"`
	// Decision (PG3) explains the outcome: rule "conflict", Local is the
	// version kept as the copy, Peer the winner and WinnerBy the
	// tie-break. Omitted by older agents and for conflicts detected
	// before it was recorded.
	Decision *VersionDecision `json:"decision,omitempty"`
}

// RetainedReason says why a version was retained.
type RetainedReason string

const (
	RetainedReplaced RetainedReason = "replaced" // a newer version from a peer replaced it
	RetainedDeleted  RetainedReason = "deleted"  // a peer's deletion removed it
	RetainedRestored RetainedReason = "restored" // a restore or conflict resolution replaced it
)

// RetainedVersion is a replaced or deleted file version a member keeps
// under the share's retention policy, restorable with a ShareAction.
type RetainedVersion struct {
	ID         string         `json:"id"` // node-local
	Path       string         `json:"path"`
	Hash       string         `json:"hash"`
	Size       int64          `json:"size"`
	ModTime    time.Time      `json:"mtime"`
	Reason     RetainedReason `json:"reason"`
	RetainedAt time.Time      `json:"retained_at"`
	// Decision (PG3): why it was replaced. Local is the retained
	// version's vector, Peer the version that replaced it (absent for a
	// restore or resolution, which is a new local edit). Omitted by older
	// agents.
	Decision *VersionDecision `json:"decision,omitempty"`
}

// ---- PG3: rules, decisions and versions across members ----

// SchemaShareFiles identifies GET /api/v1/shares/{id}/files.
const SchemaShareFiles = "eridian.share_files/v1"

// Bounds of the PG3 contracts.
const (
	// MaxReportedFileVersions bounds the paths one share report lists in
	// FileVersions: open conflicts and their copies, retained paths, then
	// the most recently changed paths.
	MaxReportedFileVersions = 100
	// MaxListedShareFiles bounds GET .../files (most recently changed
	// first).
	MaxListedShareFiles = 1000
)

// VersionRule names the rule that settled two versions of one path.
type VersionRule string

const (
	// RuleFollows: one version descends from the other, so the newer one
	// replaced (or deleted) the older. No conflict.
	RuleFollows VersionRule = "follows"
	// RuleConflict: concurrent edits with different content. Every member
	// picks the same winner, which stays at the path; the loser is kept
	// as a conflict copy.
	RuleConflict VersionRule = "conflict"
	// RuleEditBeatsDelete: a concurrent edit and deletion. The edit wins
	// and the deleting member takes the file back; no conflict is opened.
	RuleEditBeatsDelete VersionRule = "edit_beats_delete"
	// RuleMerged: the same change made on two members on their own; the
	// histories merge and no conflict is opened.
	RuleMerged VersionRule = "merged"
	// RuleMirror: a receive-only member took the senders' version over
	// one that does not follow from it (receive-only members mirror).
	RuleMirror VersionRule = "mirror"
	// RuleRestored: an operator restore or conflict resolution replaced
	// the version with a new local edit.
	RuleRestored VersionRule = "restored"
)

// Valid reports whether r is a known rule.
func (r VersionRule) Valid() bool {
	switch r {
	case RuleFollows, RuleConflict, RuleEditBeatsDelete, RuleMerged, RuleMirror, RuleRestored:
		return true
	}
	return false
}

// WinnerBy is the tie-break that picked the winner of concurrent
// versions, applied in this order.
type WinnerBy string

const (
	WinnerContent WinnerBy = "content_over_delete" // content beats a deletion
	WinnerMtime   WinnerBy = "later_mtime"         // the later saved file
	WinnerHash    WinnerBy = "larger_hash"         // equal mtimes: the larger content hash
)

// VersionDecision records how a member settled its version of a path
// against a peer's. Vectors are in wire form (node ID keys).
type VersionDecision struct {
	Rule VersionRule `json:"rule"`
	// WinnerBy is set when the versions were concurrent.
	WinnerBy WinnerBy `json:"winner_by,omitempty"`
	// Local is this member's version before the decision.
	Local        VersionVector `json:"local,omitempty"`
	LocalModTime *time.Time    `json:"local_mtime,omitempty"`
	LocalDeleted bool          `json:"local_deleted,omitempty"`
	// Peer is the version compared with: the one taken, or for a
	// conflict the winner. PeerNodeID is a member that held it.
	Peer        VersionVector `json:"peer,omitempty"`
	PeerNodeID  string        `json:"peer_node_id,omitempty"`
	PeerModTime *time.Time    `json:"peer_mtime,omitempty"`
	PeerDeleted bool          `json:"peer_deleted,omitempty"`
	// Result is the vector the member adopted.
	Result VersionVector `json:"result,omitempty"`
	At     time.Time     `json:"at"`
}

// FileVersion is one member's current version of a path, as reported in
// ShareReport.FileVersions.
type FileVersion struct {
	Path    string        `json:"path"`
	Kind    EntryKind     `json:"kind"`
	Hash    string        `json:"hash,omitempty"`
	Size    int64         `json:"size,omitempty"`
	ModTime *time.Time    `json:"mtime,omitempty"`
	Deleted bool          `json:"deleted,omitempty"`
	Version VersionVector `json:"version"`
	// Decision is the last rule this member applied at the path, when it
	// still remembers it.
	Decision *VersionDecision `json:"decision,omitempty"`
}

// FileRelation is how one member's version of a path relates to the
// newest version the members reported.
type FileRelation string

const (
	RelationLatest     FileRelation = "latest"     // equal to the newest version
	RelationAncestor   FileRelation = "ancestor"   // an older version the newest descends from
	RelationConcurrent FileRelation = "concurrent" // one of several versions none of which includes the others
)

// FileSyncState summarizes a path across the members that reported it.
type FileSyncState string

const (
	FileInSync     FileSyncState = "in_sync"    // every reported version is equal
	FileBehind     FileSyncState = "behind"     // some members still hold an ancestor
	FileConcurrent FileSyncState = "concurrent" // concurrent versions, not yet settled
)

// NodeFileVersion is one member's version of a path and its relation to
// the newest.
type NodeFileVersion struct {
	NodeID string `json:"node_id"`
	FileVersion
	Relation FileRelation `json:"relation"`
}

// ShareFile is one path across the members that reported it. Copies are
// listed only when one path was requested.
type ShareFile struct {
	Path  string        `json:"path"`
	State FileSyncState `json:"state"`
	// Members is how many members reported the path, Versions how many
	// distinct versions they hold.
	Members  int `json:"members"`
	Versions int `json:"versions"`
	// Latest is the newest reported version (the merge of the frontier
	// when concurrent); Deleted when every newest version is a deletion.
	Latest        VersionVector     `json:"latest"`
	LatestModTime *time.Time        `json:"latest_mtime,omitempty"`
	Deleted       bool              `json:"deleted,omitempty"`
	Copies        []NodeFileVersion `json:"copies,omitempty"`
}

// ShareFiles lists the paths members reported versions for
// (eridian.share_files/v1), most recently changed first. Members report
// a bounded set (MaxReportedFileVersions each), so this is the share's
// contested and recently changed files, not every file.
type ShareFiles struct {
	Schema  string      `json:"schema"`
	ShareID string      `json:"share_id"`
	Total   int         `json:"total"`
	Items   []ShareFile `json:"items"`
	// Reporting counts members that sent file versions; Silent lists
	// members that did not (older agents, offline, or nothing indexed).
	Reporting int      `json:"reporting"`
	Silent    []string `json:"silent,omitempty"`
}

// RelateVersions compares member versions of one path: each gets its
// relation to the newest, and the path its state. Equal vectors with
// different content count as concurrent.
func RelateVersions(vs []NodeFileVersion) (FileSyncState, VersionVector) {
	var latest VersionVector
	if len(vs) == 0 {
		return FileInSync, VersionVector{}
	}
	// The frontier: versions no other version descends from.
	frontier := []int{}
	for i, v := range vs {
		top := true
		for j, o := range vs {
			if i != j && v.Version.Compare(o.Version) == VersionBefore {
				top = false
				break
			}
		}
		if top {
			frontier = append(frontier, i)
		}
	}
	concurrent := false
	f0 := vs[frontier[0]]
	for _, i := range frontier[1:] {
		if !sameFileContent(vs[i].FileVersion, f0.FileVersion) || vs[i].Version.Compare(f0.Version) != VersionEqual {
			concurrent = true
		}
	}
	for _, i := range frontier {
		latest = latest.Merge(vs[i].Version)
	}
	behind := false
	for i := range vs {
		onTop := slices.Contains(frontier, i)
		switch {
		case onTop && concurrent:
			vs[i].Relation = RelationConcurrent
		case onTop:
			vs[i].Relation = RelationLatest
		default:
			vs[i].Relation = RelationAncestor
			behind = true
		}
	}
	switch {
	case concurrent:
		return FileConcurrent, latest
	case behind:
		return FileBehind, latest
	}
	return FileInSync, latest
}

func sameFileContent(a, b FileVersion) bool {
	if a.Deleted || b.Deleted {
		return a.Deleted == b.Deleted
	}
	return a.Kind == b.Kind && (a.Kind != KindFile || a.Hash == b.Hash)
}

// ShareActionKind selects what a ShareAction does.
type ShareActionKind string

const (
	// ActionRestore puts a retained version back at its path, after
	// verifying its content hash; the current file is retained first.
	ActionRestore ShareActionKind = "restore"
	// ActionResolve settles a conflict (see ConflictResolution).
	ActionResolve ShareActionKind = "resolve"
)

// ConflictResolution is how an operator settles a conflict.
type ConflictResolution string

const (
	ResolveKeepBoth    ConflictResolution = "keep_both"    // keep the copy as a normal file
	ResolveKeepCurrent ConflictResolution = "keep_current" // delete the copy (retained)
	ResolveKeepCopy    ConflictResolution = "keep_copy"    // move the verified copy over the path (current retained)
)

// Valid reports whether r is a known resolution.
func (r ConflictResolution) Valid() bool {
	return r == ResolveKeepBoth || r == ResolveKeepCurrent || r == ResolveKeepCopy
}

// ShareActionState is a share action's progress.
type ShareActionState string

const (
	ActionPending ShareActionState = "pending" // delivered with the node's snapshot until it reports
	ActionDone    ShareActionState = "done"
	ActionFailed  ShareActionState = "failed"
)

// ShareAction is one restore or resolve request as delivered to the
// member that executes it (NodeShare.Actions). Every change it makes is a
// normal local edit, so it replicates to the other members.
type ShareAction struct {
	ID         string             `json:"id"` // sact_...
	Kind       ShareActionKind    `json:"kind"`
	Path       string             `json:"path"`
	VersionID  string             `json:"version_id,omitempty"`  // restore
	ConflictID string             `json:"conflict_id,omitempty"` // resolve
	Resolution ConflictResolution `json:"resolution,omitempty"`  // resolve
}

// Validate checks ShareAction invariants.
func (a *ShareAction) Validate() error {
	if err := ValidateID(a.ID, PrefixShareAction); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidatePath(a.Path); err != nil {
		return err.(*Error).WithField("path")
	}
	switch a.Kind {
	case ActionRestore:
		if a.VersionID == "" || len(a.VersionID) > 64 {
			return NewError(CodeInvalidArgument, "restore needs version_id").WithField("version_id")
		}
	case ActionResolve:
		if a.ConflictID == "" || len(a.ConflictID) > 64 {
			return NewError(CodeInvalidArgument, "resolve needs conflict_id").WithField("conflict_id")
		}
		if !a.Resolution.Valid() {
			return Errorf(CodeInvalidArgument, "unknown resolution %q", a.Resolution).WithField("resolution")
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown action kind %q", a.Kind).WithField("kind")
	}
	return nil
}

// ShareActionResult is a member's outcome for one action, sent in its
// share report until the action leaves the snapshot.
type ShareActionResult struct {
	ID      string           `json:"id"`
	State   ShareActionState `json:"state"` // done or failed
	Message string           `json:"message,omitempty"`
	At      time.Time        `json:"at"`
}

// ShareActionRequest asks a member to restore or resolve
// (eridian.share_action_request/v1).
type ShareActionRequest struct {
	Schema     string             `json:"schema"`
	NodeID     string             `json:"node_id"`
	Kind       ShareActionKind    `json:"kind"`
	Path       string             `json:"path"`
	VersionID  string             `json:"version_id,omitempty"`
	ConflictID string             `json:"conflict_id,omitempty"`
	Resolution ConflictResolution `json:"resolution,omitempty"`
}

// Validate checks ShareActionRequest invariants.
func (r *ShareActionRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaShareActionRequest); err != nil {
		return err
	}
	if err := ValidateID(r.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	a := ShareAction{ID: fixedActionID, Kind: r.Kind, Path: r.Path, VersionID: r.VersionID, ConflictID: r.ConflictID, Resolution: r.Resolution}
	return a.Validate()
}

// fixedActionID lets ShareActionRequest reuse ShareAction.Validate.
var fixedActionID = PrefixShareAction + "_" + strings.Repeat("0", idSuffixLen)

// ShareActionRecord is a stored action and its outcome
// (eridian.share_action/v1, resource "share_action").
type ShareActionRecord struct {
	Schema     string           `json:"schema"`
	ShareID    string           `json:"share_id"`
	NodeID     string           `json:"node_id"`
	Action     ShareAction      `json:"action"`
	State      ShareActionState `json:"state"`
	Message    string           `json:"message,omitempty"`
	CreatedAt  time.Time        `json:"created_at"`
	FinishedAt *time.Time       `json:"finished_at,omitempty"`
	Actor      Actor            `json:"actor"`
	Revision   uint64           `json:"revision"`
}

// Validate checks ShareActionRecord invariants.
func (r *ShareActionRecord) Validate() error {
	if err := CheckSchema(r.Schema, SchemaShareAction); err != nil {
		return err
	}
	if err := ValidateID(r.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if err := ValidateID(r.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	switch r.State {
	case ActionPending, ActionDone, ActionFailed:
	default:
		return Errorf(CodeInvalidArgument, "unknown state %q", r.State).WithField("state")
	}
	return r.Action.Validate()
}

// ShareActionList lists a share's actions, newest first
// (eridian.share_action_list/v1).
type ShareActionList struct {
	Schema  string              `json:"schema"`
	ShareID string              `json:"share_id"`
	Items   []ShareActionRecord `json:"items"`
}

// NodeConflict is a conflict as reported by one member.
type NodeConflict struct {
	NodeID string `json:"node_id"`
	ShareConflict
}

// ShareConflicts lists the open conflicts members last reported
// (eridian.share_conflicts/v1). Total counts every open conflict, Items
// at most MaxReportedConflicts per member.
type ShareConflicts struct {
	Schema  string         `json:"schema"`
	ShareID string         `json:"share_id"`
	Total   int            `json:"total"`
	Items   []NodeConflict `json:"items"`
}

// NodeVersion is a retained version as reported by one member.
type NodeVersion struct {
	NodeID string `json:"node_id"`
	RetainedVersion
}

// ShareVersions lists retained versions members last reported
// (eridian.share_versions/v1), optionally for one node and path.
type ShareVersions struct {
	Schema  string        `json:"schema"`
	ShareID string        `json:"share_id"`
	Total   int           `json:"total"`
	Bytes   int64         `json:"bytes"`
	Items   []NodeVersion `json:"items"`
}

package v1

import (
	"fmt"
	"time"
)

// Catch-up (PG7). A server that was disconnected while the source kept
// editing catches up on reconnect chunk by chunk: verified staged chunks
// survive a cut and are resumed, and only the current version of each
// path is fetched (peers offer only their current version), so the
// intermediate versions are skipped.
//
// Receiving members report what is still to fetch in ShareReport.Catchup;
// every member reports its index change sequence in ShareReport.IndexSeq.
// The controller combines them per share (GET /api/v1/shares/{id}/catchup,
// eridian.share_catchup/v1) and per server (GET /api/v1/nodes/{id}/catchup,
// eridian.node_catchup/v1). Offline members keep their last report, and
// the controller adds how far the sources moved since (versions behind).

// Catch-up limits keep reports and documents bounded at 500+ nodes.
const (
	// MaxReportedCatchupFiles bounds the remaining files one report lists
	// (largest remaining first).
	MaxReportedCatchupFiles = 16
	// MaxReportedCatchupTransfers bounds the in-progress transfers one
	// report lists.
	MaxReportedCatchupTransfers = 16
	// MaxReportedCatchupSources bounds the per-source sequences one report
	// lists.
	MaxReportedCatchupSources = 32
	// MaxListedCatchupFiles is how many remaining files each member row of
	// a share catch-up list keeps (all MaxReportedCatchupFiles when one
	// node is requested).
	MaxListedCatchupFiles = 3
	// MaxListedCatchupMembers bounds the member rows of one share catch-up
	// document (most behind first); totals still count every member.
	MaxListedCatchupMembers = 1000
)

// Schemas of the catch-up documents.
const (
	SchemaShareCatchup = "eridian.share_catchup/v1"
	SchemaNodeCatchup  = "eridian.node_catchup/v1"
)

// ShareCatchup is a receiving member's catch-up figures for one share, in
// ShareReport.Catchup. Files, Bytes and Chunks are what is still to fetch:
// the current peer version of every pending path this member keeps, minus
// the verified chunks already staged. Omitted by older agents.
type ShareCatchup struct {
	Files  int64 `json:"files"`
	Bytes  int64 `json:"bytes"`
	Chunks int64 `json:"chunks"`
	// Staged* are the partial downloads kept in staging for wanted
	// versions (resumed, never refetched).
	StagedFiles  int64 `json:"staged_files,omitempty"`
	StagedBytes  int64 `json:"staged_bytes,omitempty"`
	StagedChunks int64 `json:"staged_chunks,omitempty"`
	// Partial: more paths are pending than were examined (Scanned); the
	// figures are a lower bound.
	Partial bool  `json:"partial,omitempty"`
	Scanned int64 `json:"scanned,omitempty"`
	// ReceivedChunks and ResumedChunks count chunks verified from peers
	// and chunks kept from staging when a transfer resumed, since the
	// agent's boot.
	ReceivedChunks int64 `json:"received_chunks"`
	ResumedChunks  int64 `json:"resumed_chunks,omitempty"`
	// SkippedVersions counts intermediate versions never fetched because
	// a newer version replaced them before this member got them (largest
	// count of any source; durable across agent restarts).
	SkippedVersions int64 `json:"skipped_versions,omitempty"`
	// Sources are the index sequences of the sending peers whose
	// inventories this member applied (at most MaxReportedCatchupSources).
	Sources []CatchupSource `json:"sources,omitempty"`
	// Active are the transfers running now (at most
	// MaxReportedCatchupTransfers).
	Active []CatchupTransfer `json:"active,omitempty"`
	// Top are the largest remaining files (at most MaxReportedCatchupFiles).
	Top []CatchupFile `json:"top,omitempty"`
}

// CatchupSource is how far a member has applied one sending peer's index.
type CatchupSource struct {
	NodeID string `json:"node_id"`
	// Seq is the peer's highest index change sequence applied here.
	Seq      uint64     `json:"seq"`
	SyncedAt *time.Time `json:"synced_at,omitempty"`
}

// CatchupTransfer is one file transfer in progress.
type CatchupTransfer struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Chunks int    `json:"chunks"`
	// ChunksDone counts verified chunks, ResumedChunks those kept from
	// staging when this transfer started.
	ChunksDone    int       `json:"chunks_done"`
	ResumedChunks int       `json:"resumed_chunks,omitempty"`
	BytesDone     int64     `json:"bytes_done"`
	From          string    `json:"from,omitempty"` // peer node ID
	StartedAt     time.Time `json:"started_at"`
}

// CatchupFile is one remaining file version to fetch.
type CatchupFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	// Bytes and Chunks still to fetch; StagedChunks are kept in staging.
	Bytes        int64 `json:"bytes"`
	Chunks       int64 `json:"chunks"`
	StagedChunks int64 `json:"staged_chunks,omitempty"`
}

// CatchupStatus is a member's catch-up state.
type CatchupStatus string

const (
	CatchupCaughtUp CatchupStatus = "caught_up" // nothing to fetch
	CatchupSyncing  CatchupStatus = "syncing"   // fetching now
	CatchupBehind   CatchupStatus = "behind"    // work waiting (schedule, retry, paused)
	CatchupOffline  CatchupStatus = "offline"   // stale or offline: catches up on reconnect
	CatchupSending  CatchupStatus = "sending"   // send_only: never fetches
	CatchupUnknown  CatchupStatus = "unknown"   // never reported (or an agent without catch-up figures)
)

// Valid reports whether s is a known status.
func (s CatchupStatus) Valid() bool {
	switch s {
	case CatchupCaughtUp, CatchupSyncing, CatchupBehind, CatchupOffline, CatchupSending, CatchupUnknown:
		return true
	}
	return false
}

// CatchupChanged is what the controller learned from the sources about
// files changed after an offline member was last seen: the sources'
// reported recently changed files (ShareReport.FileVersions) modified
// after LastSeenAt. A lower bound: sources report a bounded set.
type CatchupChanged struct {
	Files int64    `json:"files"`
	Bytes int64    `json:"bytes"`
	Paths []string `json:"paths,omitempty"` // at most MaxListedCatchupFiles (MaxReportedCatchupFiles for one node)
}

// CatchupMember is one member's catch-up row.
type CatchupMember struct {
	NodeID       string        `json:"node_id"`
	Name         string        `json:"name,omitempty"`
	ShareID      string        `json:"share_id"`
	ShareName    string        `json:"share_name,omitempty"`
	Role         ShareRole     `json:"role"`
	Connectivity Connectivity  `json:"connectivity"`
	LastSeenAt   *time.Time    `json:"last_seen_at,omitempty"`
	State        MemberState   `json:"state"`
	Status       CatchupStatus `json:"status"`
	// ReportedAt is the heartbeat the figures come from; for an offline
	// member they are what it reported last.
	ReportedAt *time.Time    `json:"reported_at,omitempty"`
	Catchup    *ShareCatchup `json:"catchup,omitempty"`
	// VersionsBehind counts the changes the sources made that this member
	// has not applied (largest of any source: its index sequence minus
	// the sequence applied here). Unknown sources count 0.
	VersionsBehind uint64 `json:"versions_behind"`
	// WillSkip estimates how many of those are intermediate versions it
	// will skip: VersionsBehind minus the files it will fetch (>= 0).
	WillSkip uint64          `json:"will_skip"`
	Changed  *CatchupChanged `json:"changed_since_seen,omitempty"`
	// Progress is the fetched share of the work known when the member
	// last reported (0-1): staged chunks over staged plus remaining.
	Progress float64 `json:"progress"`
}

// CatchupTotals sums the member rows (every member, also those not listed).
type CatchupTotals struct {
	Members  int   `json:"members"`
	Online   int   `json:"online"`
	Offline  int   `json:"offline"`
	CaughtUp int   `json:"caught_up"`
	Syncing  int   `json:"syncing"`
	Behind   int   `json:"behind"`
	Files    int64 `json:"files"`
	Bytes    int64 `json:"bytes"`
	Chunks   int64 `json:"chunks"`
	Staged   int64 `json:"staged_bytes"`
	// VersionsBehind is the largest of any member.
	VersionsBehind uint64 `json:"versions_behind"`
}

// CatchupSourceSeq is a sending member's current index sequence.
type CatchupSourceSeq struct {
	NodeID   string `json:"node_id"`
	Name     string `json:"name,omitempty"`
	IndexSeq uint64 `json:"index_seq"`
}

// ShareCatchupStatus is GET /api/v1/shares/{id}/catchup
// (eridian.share_catchup/v1): every member's catch-up row, most behind
// first (at most MaxListedCatchupMembers; Total counts all).
type ShareCatchupStatus struct {
	Schema      string             `json:"schema"`
	ShareID     string             `json:"share_id"`
	ShareName   string             `json:"share_name"`
	GeneratedAt time.Time          `json:"generated_at"`
	Totals      CatchupTotals      `json:"totals"`
	Sources     []CatchupSourceSeq `json:"sources"`
	Total       int                `json:"total"`
	Items       []CatchupMember    `json:"items"`
}

// NodeCatchupStatus is GET /api/v1/nodes/{id}/catchup
// (eridian.node_catchup/v1): the node's catch-up row in each of its shares.
type NodeCatchupStatus struct {
	Schema       string          `json:"schema"`
	NodeID       string          `json:"node_id"`
	Connectivity Connectivity    `json:"connectivity"`
	LastSeenAt   *time.Time      `json:"last_seen_at,omitempty"`
	GeneratedAt  time.Time       `json:"generated_at"`
	Items        []CatchupMember `json:"items"`
}

// Validate checks ShareCatchup invariants (heartbeat input).
func (c *ShareCatchup) Validate(field string) error {
	if c.Files < 0 || c.Bytes < 0 || c.Chunks < 0 || c.StagedFiles < 0 || c.StagedBytes < 0 || c.StagedChunks < 0 ||
		c.Scanned < 0 || c.ReceivedChunks < 0 || c.ResumedChunks < 0 || c.SkippedVersions < 0 {
		return NewError(CodeInvalidArgument, "catch-up figures must be >= 0").WithField(field)
	}
	if len(c.Sources) > MaxReportedCatchupSources {
		return Errorf(CodeInvalidArgument, "at most %d sources", MaxReportedCatchupSources).WithField(field + ".sources")
	}
	for i, s := range c.Sources {
		if err := ValidateID(s.NodeID, PrefixNode); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("%s.sources[%d].node_id", field, i))
		}
	}
	if len(c.Active) > MaxReportedCatchupTransfers {
		return Errorf(CodeInvalidArgument, "at most %d active transfers", MaxReportedCatchupTransfers).WithField(field + ".active")
	}
	for i, t := range c.Active {
		f := fmt.Sprintf("%s.active[%d]", field, i)
		if err := ValidatePath(t.Path); err != nil {
			return err.(*Error).WithField(f + ".path")
		}
		if t.Size < 0 || t.Chunks < 0 || t.ChunksDone < 0 || t.ChunksDone > t.Chunks || t.ResumedChunks < 0 ||
			t.ResumedChunks > t.ChunksDone || t.BytesDone < 0 || t.BytesDone > t.Size {
			return NewError(CodeInvalidArgument, "inconsistent transfer progress").WithField(f)
		}
		if t.From != "" {
			if err := ValidateID(t.From, PrefixNode); err != nil {
				return err.(*Error).WithField(f + ".from")
			}
		}
	}
	if len(c.Top) > MaxReportedCatchupFiles {
		return Errorf(CodeInvalidArgument, "at most %d files", MaxReportedCatchupFiles).WithField(field + ".top")
	}
	for i, t := range c.Top {
		f := fmt.Sprintf("%s.top[%d]", field, i)
		if err := ValidatePath(t.Path); err != nil {
			return err.(*Error).WithField(f + ".path")
		}
		if t.Size < 0 || t.Bytes < 0 || t.Bytes > t.Size || t.Chunks < 0 || t.StagedChunks < 0 {
			return NewError(CodeInvalidArgument, "inconsistent file figures").WithField(f)
		}
	}
	return nil
}

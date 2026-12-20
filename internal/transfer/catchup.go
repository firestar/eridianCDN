package transfer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
	"eridian/internal/placement"
)

// Catch-up figures (PG7). A receiving member reports what it still has to
// fetch for each share: the current peer version of every pending path it
// keeps (peers offer only their current version, so intermediate versions
// are never fetched), minus the chunks already staged, plus the transfers
// running now. The peers table remembers the highest index sequence
// applied per peer and how many intermediate versions inventories skipped
// (applyInventory), so the controller can tell how far an offline member
// is behind its sources.

// catchupStateSQL is state schema version 5.
var catchupStateSQL = []string{
	`ALTER TABLE peers ADD COLUMN seq INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE peers ADD COLUMN skipped INTEGER NOT NULL DEFAULT 0`,
}

const (
	// catchupScan bounds the pending paths examined per share and
	// statistics pass; beyond it the figures are a lower bound (Partial).
	catchupScan = 1000
	// catchupNudge paces extra heartbeats while transfers run, so the
	// console's progress stays live.
	catchupNudge = 10 * time.Second
)

// pendingPaths returns up to limit pending paths of share (due first) and
// whether there are more.
func (s *state) pendingPaths(ctx context.Context, share string, limit int) ([]string, bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM pending WHERE share_id = ? ORDER BY next_ns, path LIMIT ?`, share, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, false, err
		}
		out = append(out, p)
	}
	if len(out) > limit {
		return out[:limit], true, rows.Err()
	}
	return out, false, rows.Err()
}

// catchupSources lists the peers' applied index sequences of share and
// the largest per-peer count of skipped intermediate versions.
func (s *state) catchupSources(ctx context.Context, share string) ([]apiv1.CatchupSource, int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT node_id, seq, synced_ns, skipped FROM peers WHERE share_id = ? ORDER BY node_id`, share)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var (
		out     []apiv1.CatchupSource
		skipped int64
	)
	for rows.Next() {
		var (
			id         string
			seq, ns, k int64
		)
		if err := rows.Scan(&id, &seq, &ns, &k); err != nil {
			return nil, 0, err
		}
		skipped = max(skipped, k)
		if len(out) < apiv1.MaxReportedCatchupSources && apiv1.ValidateID(id, apiv1.PrefixNode) == nil {
			cs := apiv1.CatchupSource{NodeID: id, Seq: uint64(max(seq, 0))}
			if ns > 0 {
				t := time.Unix(0, ns).UTC()
				cs.SyncedAt = &t
			}
			out = append(out, cs)
		}
	}
	return out, skipped, rows.Err()
}

// progressBook tracks the transfers in flight (nil-safe).
type progressBook struct {
	mu sync.Mutex
	m  map[string]*apiv1.CatchupTransfer // share|path
}

func (b *progressBook) start(share string, t apiv1.CatchupTransfer) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]*apiv1.CatchupTransfer{}
	}
	b.m[share+"|"+t.Path] = &t
}

// chunk records one more verified chunk of n bytes from peer.
func (b *progressBook) chunk(share, path, peer string, n int64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if t := b.m[share+"|"+path]; t != nil {
		t.ChunksDone = min(t.ChunksDone+1, t.Chunks)
		t.BytesDone = min(t.BytesDone+n, t.Size)
		if peer != "" {
			t.From = peer
		}
	}
}

func (b *progressBook) end(share, path string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.m, share+"|"+path)
}

// list returns share's transfers, oldest first, at most
// MaxReportedCatchupTransfers.
func (b *progressBook) list(share string) []apiv1.CatchupTransfer {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []apiv1.CatchupTransfer
	for k, t := range b.m {
		if strings.HasPrefix(k, share+"|") {
			out = append(out, *t)
		}
	}
	slices.SortFunc(out, func(a, b apiv1.CatchupTransfer) int {
		if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
			return c
		}
		return strings.Compare(a.Path, b.Path)
	})
	if len(out) > apiv1.MaxReportedCatchupTransfers {
		out = out[:apiv1.MaxReportedCatchupTransfers]
	}
	return out
}

// active counts transfers in flight.
func (b *progressBook) active() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.m)
}

// wanted is the file version this member would fetch at path now: the
// read-only part of evaluateVersions (no merges, deletions or folders are
// applied). ok false: nothing to fetch (in sync, not a file, not kept here
// by placement, or no sending peer offers it).
func (r *Replicator) wanted(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, pl *placement.Plan, self, p string, peers map[string]apiv1.SharePeer) (version, bool, error) {
	vs, err := r.st.versions(ctx, sh.ShareID, p)
	if err != nil {
		return version{}, false, err
	}
	ts, err := r.st.peerTombstones(ctx, sh.ShareID, p)
	if err != nil {
		return version{}, false, err
	}
	vs = slices.DeleteFunc(append(vs, ts...), func(v version) bool { _, ok := peers[v.node]; return !ok })
	if len(vs) == 0 {
		return version{}, false, nil
	}
	for i := range vs {
		vs[i].vec = inventory.FromWire(vs[i].vec, self)
	}
	local, has, err := ix.Get(ctx, sh.ShareID, p)
	if err != nil {
		return version{}, false, err
	}
	l := localOf(local, has)
	if has && local.Deleted && local.Kind == apiv1.KindFile {
		if ev, err := r.st.wasEvicted(ctx, sh.ShareID, p, local.Hash); err != nil {
			return version{}, false, err
		} else if ev {
			l = localVersion{vec: apiv1.VersionVector{}}
		}
	}
	d := decide(l, vs, sh.Role == apiv1.ShareReceiveOnly)
	if d.act != actFetch || (has && !local.Deleted && local.Kind != apiv1.KindFile) || !pl.IsTarget(self, p) {
		return version{}, false, nil
	}
	return d.want, true, nil
}

// stagedChunks counts the whole chunks of hash already in staging under
// root (a partial download kept across a cut). They are re-verified
// against the manifest when the transfer resumes.
func stagedChunks(root, hash string, size, cs int64) int64 {
	if size <= 0 || cs <= 0 {
		return 0
	}
	data, _ := stagingNames(hash)
	fi, err := os.Stat(filepath.Join(root, data))
	if err != nil || !fi.Mode().IsRegular() {
		return 0
	}
	n := fi.Size() / cs
	if fi.Size() >= size {
		n = (size + cs - 1) / cs
	}
	return min(n, (size+cs-1)/cs)
}

// catchup computes share sh's catch-up figures for this receiving member.
func (r *Replicator) catchup(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, pl *placement.Plan, self, root string) (*apiv1.ShareCatchup, error) {
	c := &apiv1.ShareCatchup{}
	paths, more, err := r.st.pendingPaths(ctx, sh.ShareID, catchupScan)
	if err != nil {
		return nil, err
	}
	c.Partial, c.Scanned = more, int64(len(paths))
	peers := sendingPeers(sh)
	var top []apiv1.CatchupFile
	for _, p := range paths {
		want, ok, err := r.wanted(ctx, ix, sh, pl, self, p, peers)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		cs := apiv1.ChunkSize(want.size)
		chunks := (want.size + cs - 1) / cs
		staged := stagedChunks(root, want.hash, want.size, cs)
		stagedBytes := min(staged*cs, want.size)
		f := apiv1.CatchupFile{Path: p, Size: want.size, Bytes: want.size - stagedBytes, Chunks: chunks - staged, StagedChunks: staged}
		c.Files++
		c.Bytes += f.Bytes
		c.Chunks += f.Chunks
		if staged > 0 {
			c.StagedFiles++
			c.StagedChunks += staged
			c.StagedBytes += stagedBytes
		}
		top = append(top, f)
	}
	slices.SortFunc(top, func(a, b apiv1.CatchupFile) int {
		if a.Bytes != b.Bytes {
			if a.Bytes > b.Bytes {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	if len(top) > apiv1.MaxReportedCatchupFiles {
		top = top[:apiv1.MaxReportedCatchupFiles]
	}
	c.Top = top
	if c.Sources, c.SkippedVersions, err = r.st.catchupSources(ctx, sh.ShareID); err != nil {
		return nil, err
	}
	return c, nil
}

// liveCatchup completes a stored catch-up report with what changes
// between statistics passes: transfers in flight and chunk tallies.
func (r *Replicator) liveCatchup(share string, base *apiv1.ShareCatchup) *apiv1.ShareCatchup {
	if base == nil {
		return nil
	}
	c := *base
	c.Active = r.progress.list(share)
	c.ReceivedChunks, c.ResumedChunks = r.stats.shareChunks(share)
	return &c
}

// maybeNudge asks for an early heartbeat while transfers run (at most
// every catchupNudge) and once their figures settled, so progress stays
// live without flooding the controller at fleet scale.
func (r *Replicator) maybeNudge(now time.Time) {
	n := r.progress.active()
	r.mu.Lock()
	fire := (n > 0 && now.Sub(r.lastNudge) >= catchupNudge) || r.settled
	if fire {
		r.lastNudge, r.settled = now, false
	}
	r.mu.Unlock()
	if fire && r.Nudge != nil {
		r.Nudge()
	}
}

// catchupSettled reports (once) that transfers ended and none runs now,
// so the settled figures are refreshed at once and a heartbeat carries
// them. Small files finish between steps, so this keys on transfers
// that ended, not on having seen them run.
func (r *Replicator) catchupSettled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active > 0 || !r.finished {
		return false
	}
	r.finished, r.settled = false, true
	return true
}

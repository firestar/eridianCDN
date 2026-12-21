package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
	"eridian/internal/placement"
)

// Replicator defaults.
const (
	DefaultConcurrency    = 4
	DefaultMinFree        = 256 << 20
	DefaultPollInterval   = 10 * time.Second
	DefaultReplanInterval = time.Hour
	stagingMaxAge         = 24 * time.Hour
	maxPolls              = 8
	maxBackoff            = 10 * time.Minute
)

// SnapshotSource is the node's applied cluster state (control.Agent).
type SnapshotSource interface {
	Snapshot() (apiv1.ClusterSnapshot, bool)
	Changed() <-chan struct{}
}

// Replicator is the receiving side of replication ("agent.transfer"). For
// every share this node receives (read_write or receive_only, accepted,
// unpaused, inside its schedule) it pulls the inventories of the share's
// sending peers into a local state database, decides per path whether a
// peer's version should replace the local one, and downloads those
// versions with bounded concurrency, verified chunk by chunk and in full
// before promotion. Only verified files are renamed into the share folder,
// so only verified versions ever reach the local inventory.
//
// Version choice is by version vector (card 24, versions.go): newer
// versions and deletions propagate, concurrent edits keep both sides
// (conflict copies), replaced and deleted files are retained per policy
// and operator restores/resolutions run from the snapshot (actions.go).
// Symlinks are not replicated.
type Replicator struct {
	Creds     Credentials
	Snapshots SnapshotSource
	Shares    ShareState
	Inventory IndexSource
	// StatePath is the replication state database
	// (<data_dir>/node/transfer.db).
	StatePath string
	// Concurrency bounds file transfers running at once (default 4). The
	// cluster's transport settings (card 36), once set, replace it and
	// PollInterval.
	Concurrency int
	// MinFree is disk space a transfer must leave free (default 256 MiB).
	MinFree uint64
	// PollInterval is how often each sending peer's inventory is checked
	// (default 10s, jittered).
	PollInterval time.Duration
	// ReplanInterval re-checks every path peers hold (repairs files skipped
	// locally; default 1h). Files deleted locally are queued at once when
	// the local index records the deletion (repairLocal, card 40).
	ReplanInterval time.Duration
	// EvictAfter is how long a copy placement no longer assigns here stays
	// surplus before it may be dropped (default 10m; damps churn), and
	// only once the designated holders are verified.
	EvictAfter time.Duration
	// EvictInterval paces the surplus scan and evictions (default 30s).
	EvictInterval time.Duration
	// ReplanGap bounds how often a placement change (policy, member
	// joined, lost or back) re-evaluates every path of a share (default
	// 1m), so flapping members cannot keep the node replanning.
	ReplanGap time.Duration
	// MaintainInterval paces conflict and retention housekeeping and the
	// figures heartbeats carry (default 30s, card 24).
	MaintainInterval time.Duration
	// Nudge asks for a heartbeat now (control.Agent.Nudge): called when
	// action outcomes or conflicts change, so the controller learns them
	// promptly. Optional.
	Nudge    func()
	versions versionState
	// Reverse carries the delivered peer link directions (card PD3):
	// pulls from reversed peers go over the connections they opened, peers
	// without a path are not polled. nil: every peer is dialed directly.
	Reverse *Reverse
	Log     *slog.Logger
	Now     func() time.Time

	once  sync.Once
	ready chan struct{}
	wake  chan struct{}
	stats counters
	// progress tracks transfers in flight (PG7 catch-up); lastNudge paces
	// the heartbeats asked for while they run; finished marks a transfer
	// that ended since the last settle and settled one heartbeat owed for
	// the settled figures (under mu).
	progress  progressBook
	lastNudge time.Time
	finished  bool
	settled   bool
	links     linkBook // directional link observations (card 35)

	mu         sync.Mutex
	st         *state
	client     *peerClient
	recv       *receiver
	busy       map[string]bool // share|path in transfer
	active     int
	polling    map[string]bool      // share|peer
	nextPoll   map[string]time.Time // share|peer
	pollFails  map[string]int
	lastReplan map[string]time.Time
	in         map[string]*Limiter // share -> incoming per_node limiter
	problems   map[string]problem  // share -> last failure
	lastRev    uint64
	// placement (card 12), owned by the Run goroutine
	prints    map[string]string    // share -> plan fingerprint acted on
	forced    map[string]time.Time // share -> last placement-driven replan
	cursor    map[string]string    // share -> surplus scan position
	lastEvict map[string]time.Time
	// farUntil: share -> until when other zones' receivers are polled as
	// repair sources; farPaths: share -> the recent paths (at most
	// farPaths, most recent last) whose holders are polled (cards
	// 12c/12d, farHolders). Cleared together.
	farUntil map[string]time.Time
	farPaths map[string][]string
	// localGen is the local index generation last checked for files lost
	// locally (card 40), by share; owned by the Run goroutine.
	localGen   map[string]uint64
	lastStats  map[string]time.Time
	shareStats map[string]shareStats // guarded by mu
	// effective concurrency and poll interval (card 36), guarded by mu
	conc      int
	pollEvery time.Duration
	// transferCap is the node's per-transfer cap in bytes/s (card 42b,
	// 0: none), guarded by mu.
	transferCap uint64
	// agent-side automation actions (card 37b), guarded by mu: peers
	// demoted to last-resort sources until a time, and per-peer caps.
	avoid map[string]time.Time
	caps  map[string]*peerCap
	// link policies (card 42c), guarded by mu: by peer, their receive
	// caps, and the sorted disabled peers last applied.
	linkPol map[string]apiv1.NodeLinkPolicy
	linkLim map[string]*Limiter
	linkOff string

	// test hooks
	freeSpace  func(dir string) (uint64, error)
	openPart   func(rt *os.Root, name string) (partFile, error)
	afterChunk func(path string, index int) error
}

type problem struct {
	msg string
	at  time.Time
}

// counters are cumulative replication statistics.
type counters struct {
	files, bytes, chunks, corruptChunks, resumedBytes, diskFull, failures, evicted atomic.Int64
	conflicts, deletions                                                           atomic.Int64 // card 24
	// shareBytes are chunk bytes received per share (v25 console rate);
	// chunkBy / resumedBy are chunks verified from peers and kept from
	// staging on resume per share (PG7 catch-up tallies).
	shareMu    sync.Mutex
	shareBytes map[string]uint64
	chunkBy    map[string]int64
	resumedBy  map[string]int64
}

func (c *counters) addShare(id string, n int64) {
	if n <= 0 {
		return
	}
	c.shareMu.Lock()
	if c.shareBytes == nil {
		c.shareBytes = map[string]uint64{}
	}
	c.shareBytes[id] += uint64(n)
	c.shareMu.Unlock()
}

func (c *counters) shareReceived(id string) uint64 {
	c.shareMu.Lock()
	defer c.shareMu.Unlock()
	return c.shareBytes[id]
}

// addChunks counts verified (received) and resumed chunks of share id.
func (c *counters) addChunks(id string, received, resumed int64) {
	c.shareMu.Lock()
	defer c.shareMu.Unlock()
	if c.chunkBy == nil {
		c.chunkBy, c.resumedBy = map[string]int64{}, map[string]int64{}
	}
	c.chunkBy[id] += received
	c.resumedBy[id] += resumed
}

func (c *counters) shareChunks(id string) (received, resumed int64) {
	c.shareMu.Lock()
	defer c.shareMu.Unlock()
	return c.chunkBy[id], c.resumedBy[id]
}

// Stats is a snapshot of the replicator's counters.
type Stats struct {
	Files         int64 // versions promoted
	Bytes         int64 // chunk bytes received
	Chunks        int64 // chunks verified
	CorruptChunks int64 // chunks or files that failed verification
	ResumedBytes  int64 // bytes kept from partial downloads
	DiskFull      int64 // transfers stopped for lack of space
	Failures      int64 // failed transfer attempts
	Evicted       int64 // surplus copies dropped after their holders were verified
	Conflicts     int64 // losing local versions kept as conflict copies (card 24)
	Deletions     int64 // peer deletions applied (card 24)
	Active        int   // transfers running now
}

// Name implements lifecycle.Service.
func (r *Replicator) Name() string { return "agent.transfer" }

func (r *Replicator) init() {
	r.once.Do(func() {
		r.ready = make(chan struct{})
		r.wake = make(chan struct{}, 1)
		r.busy, r.polling = map[string]bool{}, map[string]bool{}
		r.nextPoll, r.pollFails = map[string]time.Time{}, map[string]int{}
		r.lastReplan, r.in = map[string]time.Time{}, map[string]*Limiter{}
		r.problems = map[string]problem{}
		r.prints, r.forced, r.cursor = map[string]string{}, map[string]time.Time{}, map[string]string{}
		r.localGen = map[string]uint64{}
		r.avoid, r.caps = map[string]time.Time{}, map[string]*peerCap{}
		r.linkPol, r.linkLim = map[string]apiv1.NodeLinkPolicy{}, map[string]*Limiter{}
		r.lastEvict, r.lastStats, r.shareStats = map[string]time.Time{}, map[string]time.Time{}, map[string]shareStats{}
		r.farUntil, r.farPaths = map[string]time.Time{}, map[string][]string{}
		if r.Concurrency <= 0 {
			r.Concurrency = DefaultConcurrency
		}
		if r.MinFree == 0 {
			r.MinFree = DefaultMinFree
		}
		if r.PollInterval <= 0 {
			r.PollInterval = DefaultPollInterval
		}
		r.conc, r.pollEvery = r.Concurrency, r.PollInterval
		if r.ReplanInterval <= 0 {
			r.ReplanInterval = DefaultReplanInterval
		}
		if r.EvictAfter <= 0 {
			r.EvictAfter = DefaultEvictAfter
		}
		if r.EvictInterval <= 0 {
			r.EvictInterval = DefaultEvictInterval
		}
		if r.ReplanGap <= 0 {
			r.ReplanGap = DefaultReplanGap
		}
		if r.Log == nil {
			r.Log = slog.New(slog.DiscardHandler)
		}
	})
}

func (r *Replicator) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Ready is closed once the state database is open.
func (r *Replicator) Ready() <-chan struct{} { r.init(); return r.ready }

// Stats returns the cumulative counters.
func (r *Replicator) Stats() Stats {
	r.init()
	r.mu.Lock()
	active := r.active
	r.mu.Unlock()
	c := &r.stats
	return Stats{Files: c.files.Load(), Bytes: c.bytes.Load(), Chunks: c.chunks.Load(), CorruptChunks: c.corruptChunks.Load(),
		ResumedBytes: c.resumedBytes.Load(), DiskFull: c.diskFull.Load(), Failures: c.failures.Load(), Evicted: c.evicted.Load(),
		Conflicts: c.conflicts.Load(), Deletions: c.deletions.Load(), Active: active}
}

// Kick asks the replicator to poll and plan now.
func (r *Replicator) Kick() {
	r.init()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// applyTransport makes the cluster's peer transport settings (card 36;
// nil: this replicator's own configuration) effective: concurrency and
// poll interval at once, peer connection timeouts for new connections.
func (r *Replicator) applyTransport(t *apiv1.TransportSettings) {
	r.mu.Lock()
	if t != nil && t.Validate() == nil {
		r.conc, r.pollEvery = t.Concurrency, time.Duration(t.PollIntervalSeconds)*time.Second
	} else {
		r.conc, r.pollEvery, t = r.Concurrency, r.PollInterval, nil
	}
	c := r.client
	r.mu.Unlock()
	if c != nil {
		c.configure(t)
	}
}

// TransportInUse reports the effective concurrency and poll interval.
func (r *Replicator) TransportInUse() (int, time.Duration) {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.conc, r.pollEvery
}

// applyAgent makes the node's resolved agent settings (card 42b; nil:
// none) effective: the per-transfer cap for transfers' next chunks.
func (r *Replicator) applyAgent(a *apiv1.AgentEffective) {
	var c uint64
	if a != nil && a.Validate() == nil {
		c = a.TransferCapBytes()
	}
	r.mu.Lock()
	r.transferCap = c
	r.mu.Unlock()
}

// applyNode makes the node settings (card ST3; nil: none) effective:
// agent.transfer.concurrency (over the transport settings and the file)
// and agent.transfer.min_free_bytes for the next downloads. Call after
// applyTransport.
func (r *Replicator) applyNode(d *apiv1.NodeSettingsDelivery) {
	r.mu.Lock()
	if n, ok := d.Int(apiv1.NodeKeyConcurrency); ok && n >= 1 && n <= 64 {
		r.conc = int(n)
	}
	recv := r.recv
	r.mu.Unlock()
	if recv == nil {
		return
	}
	if n, ok := d.Int(apiv1.NodeKeyMinFree); ok && n >= 0 {
		v := uint64(n)
		recv.minFreeLive.Store(&v)
	} else {
		recv.minFreeLive.Store(nil)
	}
}

// MinFreeInUse is the free space downloads leave (bytes).
func (r *Replicator) MinFreeInUse() uint64 {
	r.init()
	r.mu.Lock()
	recv := r.recv
	r.mu.Unlock()
	if recv == nil {
		return r.MinFree
	}
	if p := recv.minFreeLive.Load(); p != nil {
		return *p
	}
	return recv.minFree
}

// TransferCap is the per-transfer cap in use, bytes/s (0: none).
func (r *Replicator) TransferCap() uint64 {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.transferCap
}

// Probe reports the "transfer" health check: degraded while a share's
// last transfer failed within the last 5 minutes (disk full, peers
// unreachable, corrupt data, conflicts).
func (r *Replicator) Probe(context.Context) apiv1.HealthCheck {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	cut := r.now().Add(-5 * time.Minute)
	var msgs []string
	for id, p := range r.problems {
		if p.at.After(cut) {
			msgs = append(msgs, id+": "+p.msg)
		}
	}
	if len(msgs) == 0 {
		return apiv1.HealthCheck{Name: "transfer", Status: apiv1.StatusOK}
	}
	sort.Strings(msgs)
	return apiv1.HealthCheck{Name: "transfer", Status: apiv1.StatusDegraded, Message: strings.Join(msgs, "; ")}
}

// Run implements lifecycle.Service.
func (r *Replicator) Run(ctx context.Context) error {
	r.init()
	if err := os.MkdirAll(filepath.Dir(r.StatePath), 0o700); err != nil {
		return err
	}
	st, err := openState(r.StatePath)
	if err != nil {
		return err
	}
	defer st.close()
	fs := r.freeSpace
	if fs == nil {
		fs = freeSpace
	}
	r.mu.Lock()
	r.st = st
	r.client = newPeerClient(r.Creds, r.now)
	r.client.links = &r.links
	r.client.rev = r.Reverse
	r.recv = &receiver{client: r.client, shares: r.Shares, now: r.now, minFree: r.MinFree, freeSpace: fs, stats: &r.stats,
		limiters: r.limiters, attempts: r.linkAttempts, openPart: r.openPart, afterChunk: r.afterChunk, progress: &r.progress}
	r.mu.Unlock()
	defer r.client.closeAll()
	close(r.ready)

	wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		r.step(ctx, wctx, &wg)
		select {
		case <-ctx.Done():
			return nil
		case <-r.wake:
		case <-r.Snapshots.Changed():
		case <-tick.C:
		}
	}
}

// limiters returns j's per-transfer limiter, the share's incoming
// per-node limiter, peer's link policy cap (card 42c) and, while
// throttled (card 37b), peer's automation cap.
func (r *Replicator) limiters(j job, peer string) []*Limiter {
	r.mu.Lock()
	defer r.mu.Unlock()
	bw := j.share.Policy.Bandwidth
	l := r.in[j.share.ShareID]
	if l == nil {
		l = NewLimiter(bw.PerNode)
		r.in[j.share.ShareID] = l
	}
	l.SetRate(bw.PerNode)
	out := []*Limiter{l}
	if j.limit != nil {
		// The node's per-transfer cap (card 42b) tightens the share's.
		rate := bw.PerTransfer
		if c := r.transferCap; c > 0 && (rate == 0 || c < rate) {
			rate = c
		}
		j.limit.SetRate(rate)
		out = append(out, j.limit)
	}
	if pc := r.capLocked(peer); pc != nil {
		out = append(out, pc.lim)
	}
	if ll := r.linkLim[peer]; ll != nil {
		out = append(out, ll)
	}
	return out
}

func (r *Replicator) setProblem(share string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		delete(r.problems, share)
		return
	}
	r.problems[share] = problem{msg: err.Error(), at: r.now()}
}

// sendingPeers lists the share's peers this node pulls from.
func sendingPeers(sh apiv1.NodeShare) map[string]apiv1.SharePeer {
	out := map[string]apiv1.SharePeer{}
	for _, p := range sh.Peers {
		if p.Role.Sends() {
			out[p.NodeID] = p
		}
	}
	return out
}

// step reconciles state with the snapshot, starts due inventory polls,
// fills free transfer slots and runs the placement pass.
func (r *Replicator) step(ctx, wctx context.Context, wg *sync.WaitGroup) {
	if ctx.Err() != nil {
		return
	}
	_, _, selfID, ok := r.Creds.PeerCredentials()
	if !ok {
		return
	}
	ix := r.Inventory.Index()
	if ix == nil {
		return
	}
	snap, ok := r.Snapshots.Snapshot()
	r.applyTransport(snap.Transport)
	r.applyLinks(snap.LinkPolicies)
	r.applyAgent(snap.Agent)
	r.applyNode(snap.NodeSettings)
	self := snap.Node
	self.ID = selfID
	receiving := map[string]apiv1.NodeShare{}
	plans := map[string]*placement.Plan{}
	if ok && snap.Node.Membership == apiv1.MembershipApproved {
		for _, sh := range snap.Shares {
			if sh.Role.Receives() {
				receiving[sh.ShareID] = sh
				plans[sh.ShareID] = sharePlan(self, sh)
			}
		}
	}
	if snap.Revision != r.lastRev || r.lastRev == 0 {
		if err := r.forget(ctx, self, receiving, plans); err != nil {
			r.Log.Warn("replication state cleanup failed; retrying", "err", err)
		} else {
			r.lastRev = snap.Revision
		}
	}
	now := r.now()
	ids := make([]string, 0, len(receiving))
	for id := range receiving {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		sh, pl := receiving[id], plans[id]
		if _, st, ok := r.Shares.Share(id); !ok || st != apiv1.MemberActive || !r.Shares.TransfersAllowed(id, now) {
			continue
		}
		ss, err := ix.Share(ctx, id)
		if err != nil || ss.Root == "" || !ss.Complete {
			continue // wait for the local index before comparing
		}
		for _, p := range polledPeers(self, sh, pl, r.farWanted(id, now)) {
			r.maybePoll(wctx, wg, sh, p, now)
		}
		// A placement change (policy, member joined, lost or back)
		// re-evaluates every path, at most once per minute per share.
		if fp := pl.Fingerprint(); fp != r.prints[id] && now.Sub(r.forced[id]) >= r.ReplanGap {
			r.prints[id], r.forced[id], r.lastReplan[id] = fp, now, time.Time{}
		}
		if now.Sub(r.lastReplan[id]) >= r.ReplanInterval {
			if err := r.st.replan(ctx, id); err == nil {
				r.lastReplan[id] = now
				if keep, err := r.st.stagingInUse(ctx, id); err == nil {
					sweepStaging(ss.Root, keep, stagingMaxAge, now)
				}
			}
		}
		r.repairLocal(ctx, ix, id, self.ID, ss)
		r.plan(ctx, wctx, wg, ix, sh, pl, self.ID, ss.Root, now)
		r.placementPass(ctx, ix, sh, pl, self.ID, ss.Root, now)
		r.maintainShare(ctx, ix, sh, self.ID, ss.Root, now)
	}
	if r.catchupSettled() {
		// Transfers just stopped: report the settled figures at once.
		clear(r.lastStats)
	}
	r.refreshStats(ctx, ix, snap.Shares, plans, self.ID, now)
	r.maybeNudge(now)
}

// forget drops state of shares no longer received and peers no longer
// polled in them.
func (r *Replicator) forget(ctx context.Context, self apiv1.NodeIdentity, receiving map[string]apiv1.NodeShare, plans map[string]*placement.Plan) error {
	known, err := r.st.known(ctx)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	now := r.now()
	for share, peers := range known {
		sh, ok := receiving[share]
		if !ok {
			if err := r.st.dropShare(ctx, share); err != nil {
				return err
			}
			delete(r.farUntil, share)
			delete(r.farPaths, share)
			r.mu.Lock()
			delete(r.shareStats, share)
			r.mu.Unlock()
			continue
		}
		cur := polledPeers(self, sh, plans[share], r.farWanted(share, now))
		for p := range peers {
			if _, ok := cur[p]; !ok {
				if err := r.st.dropPeer(ctx, share, p); err != nil {
					return err
				}
			}
		}
	}
	for id, sh := range receiving {
		for p := range polledPeers(self, sh, plans[id], r.farWanted(id, now)) {
			keep[p] = true
		}
	}
	r.client.forget(keep)
	r.links.forget(keep)
	return nil
}

func (r *Replicator) maybePoll(wctx context.Context, wg *sync.WaitGroup, sh apiv1.NodeShare, p apiv1.SharePeer, now time.Time) {
	if !r.client.reachable(p) || r.linkDisabled(p.NodeID) { // no path (card PD3) or disabled by link policy (card 42c)
		return
	}
	key := sh.ShareID + "|" + p.NodeID
	r.mu.Lock()
	n := len(r.polling)
	if r.polling[key] || now.Before(r.nextPoll[key]) || n >= maxPolls {
		r.mu.Unlock()
		return
	}
	r.polling[key] = true
	r.mu.Unlock()
	wg.Add(1)
	go func() {
		defer wg.Done()
		err := r.poll(wctx, sh.ShareID, p)
		r.mu.Lock()
		delete(r.polling, key)
		d := r.pollEvery
		if err != nil && wctx.Err() == nil {
			r.pollFails[key]++
			d = backoff(r.pollFails[key])
			r.Log.Debug("peer inventory poll failed", "share", sh.ShareID, "peer", p.NodeID, "err", err, "retry_in", d)
		} else {
			delete(r.pollFails, key)
		}
		jitter := time.Duration(rand.Int64N(int64(d)/5 + 1))
		r.nextPoll[key] = r.now().Add(d - d/10 + jitter)
		r.mu.Unlock()
		if err == nil {
			r.Kick()
		}
	}()
}

// poll fetches the peer's inventory delta (or full document) and applies
// it.
func (r *Replicator) poll(ctx context.Context, share string, p apiv1.SharePeer) error {
	for attempt := 0; attempt < 2; attempt++ {
		gen, err := r.st.generation(ctx, share, p.NodeID)
		if err != nil {
			return err
		}
		q := url.Values{"tombstones": {"1"}} // full resyncs still learn deletions (card 24)
		if gen > 0 {
			q.Set("base", fmt.Sprint(gen))
		}
		res, err := r.client.get(ctx, p, share, "inventory", q)
		if err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeFailedPrecondition && gen > 0 {
				// Base out of the peer's history: resync in full.
				if err := r.st.dropPeer(ctx, share, p.NodeID); err != nil {
					return err
				}
				continue
			}
			return err
		}
		if res.StatusCode == http.StatusNotModified {
			res.Body.Close()
			return r.st.touch(ctx, share, p.NodeID, r.now())
		}
		g, n, err := r.st.applyInventory(ctx, res.Body, share, p.NodeID, gen, r.now())
		res.Body.Close()
		if err != nil {
			return err
		}
		r.Log.Debug("peer inventory applied", "share", share, "peer", p.NodeID, "generation", g, "entries", n)
		return nil
	}
	return apiv1.Errorf(apiv1.CodeUnavailable, "peer %s keeps refusing inventory deltas", p.NodeID)
}

func backoff(attempts int) time.Duration {
	d := 5 * time.Second
	for i := 1; i < attempts && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}

// newer orders versions: later mtime wins, then the larger hash, so every
// member picks the same winner.
func newer(aMtime int64, aHash string, bMtime int64, bHash string) bool {
	if aMtime != bMtime {
		return aMtime > bMtime
	}
	return aHash > bHash
}

// plan evaluates due pending paths of one share while transfer slots are
// free.
func (r *Replicator) plan(ctx, wctx context.Context, wg *sync.WaitGroup, ix *inventory.Index, sh apiv1.NodeShare, pl *placement.Plan, self, root string, now time.Time) {
	r.mu.Lock()
	free := r.conc - r.active
	r.mu.Unlock()
	if free <= 0 {
		return
	}
	rows, err := r.st.due(ctx, sh.ShareID, now, free*4+16)
	if err != nil {
		r.Log.Warn("cannot read pending replication work", "share", sh.ShareID, "err", err)
		return
	}
	peers := sendingPeers(sh)
	for _, row := range rows {
		key := sh.ShareID + "|" + row.path
		r.mu.Lock()
		if r.busy[key] {
			r.mu.Unlock()
			continue
		}
		if r.active >= r.conc {
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
		j, act, err := r.evaluate(ctx, ix, sh, pl, self, root, row, peers)
		if err != nil {
			r.finish(ctx, sh.ShareID, row, err)
			continue
		}
		if !act {
			if err := r.st.done(ctx, row); err != nil {
				r.Log.Warn("cannot update replication work", "err", err)
			}
			continue
		}
		// Staging files are named by content hash, so two paths with the
		// same content must not download at once (one would truncate or
		// write through the other's promoted file). The row stays due.
		hkey := sh.ShareID + "#" + j.want.hash
		r.mu.Lock()
		if r.busy[hkey] || r.busy[key] {
			r.mu.Unlock()
			continue
		}
		r.busy[key], r.busy[hkey] = true, true
		r.active++
		r.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := r.recv.fetch(wctx, j)
			if err == nil {
				r.stats.files.Add(1)
				r.Log.Debug("replicated file", "share", sh.ShareID, "path", j.path, "hash", j.want.hash, "from", j.sources[0].NodeID)
			}
			r.finish(context.WithoutCancel(wctx), sh.ShareID, row, err)
			r.mu.Lock()
			delete(r.busy, key)
			delete(r.busy, hkey)
			r.active--
			r.finished = true // catch-up figures are refreshed once the burst ends
			r.mu.Unlock()
			r.Kick()
		}()
	}
}

// evaluate decides what path needs: act false means nothing to do;
// folders, peer deletions and vector merges are applied at once; a file
// this node keeps under placement pl becomes a job. Versions are ordered
// by version vector, conflicts keep both sides (card 24, conflicts.go).
func (r *Replicator) evaluate(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, pl *placement.Plan, self, root string, row pendingRow, peers map[string]apiv1.SharePeer) (job, bool, error) {
	return r.evaluateVersions(ctx, ix, sh, pl, self, root, row, peers)
}

// finish records a transfer result: done, or retry with a delay that
// depends on the failure.
func (r *Replicator) finish(ctx context.Context, share string, row pendingRow, err error) {
	if err == nil {
		r.setProblem(share, nil)
		if derr := r.st.done(ctx, row); derr != nil {
			r.Log.Warn("cannot update replication work", "err", derr)
		}
		return
	}
	if errors.Is(err, context.Canceled) {
		return // shutdown: resume later from the verified prefix
	}
	attempts := row.attempts + 1
	var d time.Duration
	switch {
	case reasonOf(err) == ReasonLocalChanged:
		d, attempts = 10*time.Second, row.attempts
	case reasonOf(err) == ReasonConflict:
		d = maxBackoff
	case apiv1.CodeOf(err) == apiv1.CodeResourceExhausted:
		d = time.Minute
	default:
		d = backoff(attempts)
	}
	if reasonOf(err) != ReasonLocalChanged {
		r.stats.failures.Add(1)
		r.setProblem(share, err)
		r.Log.Warn("replication of file failed; will retry", "share", share, "path", row.path, "err", err, "retry_in", d)
	}
	msg := err.Error()
	if len(msg) > 512 {
		msg = msg[:512]
	}
	if rerr := r.st.retry(ctx, row, attempts, r.now().Add(d), msg); rerr != nil {
		r.Log.Warn("cannot update replication work", "err", rerr)
	}
}

// Pending returns the number of paths still waiting in share (tests,
// diagnostics).
func (r *Replicator) Pending(ctx context.Context, share string) (int, error) {
	select {
	case <-r.Ready():
	default:
		return 0, apiv1.NewError(apiv1.CodeUnavailable, "replicator not started")
	}
	return r.st.pendingCount(ctx, share)
}

// repairLocal (card 40) marks paths deleted from the local index since the
// last check pending, so files lost locally (deleted by hand, a restored
// disk) are fetched again within seconds of the scanner noticing instead
// of at the next periodic replan (ReplanInterval, 1h). Paths no peer holds
// settle as nothing to do. The first check only records the generation:
// the replan every Run starts with covers losses from before it. A delta
// the index can no longer produce falls back to a full replan.
func (r *Replicator) repairLocal(ctx context.Context, ix *inventory.Index, share, self string, ss inventory.ShareState) {
	prev, seen := r.localGen[share]
	if seen && prev == ss.Generation {
		return
	}
	if !seen || prev > ss.Generation {
		r.localGen[share] = ss.Generation
		return
	}
	inv, err := ix.Inventory(ctx, self, share, prev)
	switch {
	case errors.Is(err, inventory.ErrUpToDate):
		r.localGen[share] = ss.Generation
		return
	case err != nil:
		if ctx.Err() != nil {
			return
		}
		if err := r.st.replan(ctx, share); err != nil {
			r.Log.Warn("cannot replan after a local index change; retrying", "share", share, "err", err)
			return
		}
		r.localGen[share] = ss.Generation
		return
	}
	var lost []string
	for _, e := range inv.Entries {
		if e.Deleted {
			lost = append(lost, e.Path)
		}
	}
	if err := r.st.markPaths(ctx, share, lost); err != nil {
		r.Log.Warn("cannot queue locally lost files; retrying", "share", share, "err", err)
		return
	}
	r.localGen[share] = inv.Generation
	if len(lost) > 0 {
		r.Log.Debug("local deletions queued for repair", "share", share, "paths", len(lost))
	}
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

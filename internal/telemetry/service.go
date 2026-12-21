package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
)

// Defaults.
const (
	DefaultBucket          = 5 * time.Minute
	DefaultLinkBucket      = 15 * time.Minute
	DefaultRetention       = 24 * time.Hour
	DefaultWindow          = 15 * time.Minute
	DefaultMaxNodes        = 2048
	DefaultMaxLinks        = 8192
	DefaultMaxSiteLinks    = 1024
	DefaultFlushEvery      = time.Minute
	DefaultSkewThreshold   = 30 * time.Second
	DefaultDegradedLatency = 500 * time.Millisecond
	DefaultDegradedRatio   = 0.05
	DefaultFailingRatio    = 0.5

	// FileName is the history database inside <data_dir>/controller.
	FileName = "telemetry.db"
)

// Options configure the collector. Zero values take the defaults.
type Options struct {
	Logger *slog.Logger
	Now    func() time.Time
	// Path is the history database; empty keeps history in memory only.
	Path string
	// Bucket is the width of node and fleet history buckets; LinkBucket
	// that of link history. Retention bounds both (24h).
	Bucket, LinkBucket, Retention time.Duration
	// Window is the span link health is judged over.
	Window time.Duration
	// MaxNodes, MaxLinks and MaxSiteLinks bound tracked series (memory);
	// MaxPending bounds reports waiting to be processed (default
	// MaxNodes). Reports past these bounds are dropped and counted.
	MaxNodes, MaxLinks, MaxSiteLinks, MaxPending int
	// FlushEvery paces writes to Path (default 1m): a crash loses at most
	// this much history.
	FlushEvery time.Duration
	// SkewThreshold flags nodes whose clock offset exceeds it.
	SkewThreshold time.Duration
	// DegradedLatency, DegradedRatio and FailingRatio classify links.
	DegradedLatency             time.Duration
	DegradedRatio, FailingRatio float64
	// ShareMembers resolves the share filter of link lists (card 42c,
	// ?share=): the IDs of the share's member nodes. nil: the filter is
	// refused.
	ShareMembers func(ctx context.Context, shareID string) (map[string]bool, error)
	// Reach returns a node's reach mode and last heartbeat per direction
	// (card PD1) for node and fleet queries. Called with the collector's
	// lock held: must not call back into the collector. nil: omitted.
	Reach func(nodeID string) apiv1.ReachSeen
	// Member reports whether a node still belongs to the fleet (approved
	// or pending). Fleet counts (nodes, reporting, per-site summaries)
	// leave other nodes out; their past traffic stays in the history.
	// Called with the collector's lock held. nil: every tracked node counts.
	Member func(nodeID string) bool
}

func (o *Options) defaults() {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.Bucket, DefaultBucket)
	def(&o.LinkBucket, DefaultLinkBucket)
	def(&o.Retention, DefaultRetention)
	def(&o.Window, DefaultWindow)
	def(&o.FlushEvery, DefaultFlushEvery)
	def(&o.SkewThreshold, DefaultSkewThreshold)
	def(&o.DegradedLatency, DefaultDegradedLatency)
	defi := func(n *int, v int) {
		if *n <= 0 {
			*n = v
		}
	}
	defi(&o.MaxNodes, DefaultMaxNodes)
	defi(&o.MaxLinks, DefaultMaxLinks)
	defi(&o.MaxSiteLinks, DefaultMaxSiteLinks)
	defi(&o.MaxPending, o.MaxNodes)
	if o.DegradedRatio <= 0 {
		o.DegradedRatio = DefaultDegradedRatio
	}
	if o.FailingRatio <= 0 {
		o.FailingRatio = DefaultFailingRatio
	}
}

// sample is one node's report as received.
type sample struct {
	node, site, boot string
	seq              uint64
	at               time.Time // controller clock
	offset           time.Duration
	inFlight         int64
	rep              *apiv1.TelemetryReport
	usage            []apiv1.ServiceUsage
	shares           map[string]uint64 // share -> cumulative received bytes (reported only)
}

// Service is the controller's telemetry collector ("controller.telemetry").
// Observe is called from heartbeat handlers and never blocks: reports wait
// in a map keyed by node, where a newer report replaces an unprocessed
// older one (counters are cumulative, so coalescing loses resolution, not
// totals). Run processes them into bucketed history on the controller's
// clock, persists it to Path and prunes it to Retention.
type Service struct {
	opts   Options
	log    *slog.Logger
	nb, lb int // ring lengths

	pmu       sync.Mutex
	pending   map[string]*sample
	signal    chan struct{}
	dropped   atomic.Uint64 // reports refused: pending full or node bound
	coalesced atomic.Uint64
	panics    atomic.Uint64

	mu         sync.Mutex
	nodes      map[string]*nodeSeries
	links      map[linkKey]*linkSeries
	sites      map[linkKey]*linkSeries
	untracked  uint64
	dirtyNodes map[string]int64 // node -> first epoch touched since flush
	dirtyLinks map[linkKey]int64
	dirtySites map[linkKey]int64
	// slow are per-link degraded-latency thresholds from link policies
	// (card 42c, SetSlowThresholds), by directional node pair.
	slow map[linkKey]time.Duration
	// console holds the v25 console data (rates, incidents).
	console consoleState

	once  sync.Once
	ready chan struct{}
	db    *sql.DB // owned by Run
}

// New returns a collector; Run starts processing and persistence.
func New(opts Options) *Service {
	opts.defaults()
	s := &Service{opts: opts, log: opts.Logger,
		nb: int(opts.Retention / opts.Bucket), lb: int(opts.Retention / opts.LinkBucket),
		pending: map[string]*sample{}, signal: make(chan struct{}, 1),
		nodes: map[string]*nodeSeries{}, links: map[linkKey]*linkSeries{}, sites: map[linkKey]*linkSeries{},
		dirtyNodes: map[string]int64{}, dirtyLinks: map[linkKey]int64{}, dirtySites: map[linkKey]int64{},
		ready: make(chan struct{})}
	s.nb, s.lb = max(s.nb, 1)+1, max(s.lb, 1)+1 // +1: the partial current bucket
	return s
}

// SetSlowThresholds replaces the per-link degraded-latency thresholds
// (card 42c, link policies' slow_ms) by directional node pair; links
// without one use Options.DegradedLatency. Site links always do.
func (s *Service) SetSlowThresholds(m map[[2]string]time.Duration) {
	slow := make(map[linkKey]time.Duration, len(m))
	for k, d := range m {
		if d > 0 {
			slow[linkKey{k[0], k[1]}] = d
		}
	}
	s.mu.Lock()
	s.slow = slow
	s.mu.Unlock()
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.telemetry" }

// Ready is closed once persisted history is loaded.
func (s *Service) Ready() <-chan struct{} { return s.ready }

// Observe queues the telemetry of heartbeat hb from node (in site, ""
// without one) received at the controller time received. It never blocks.
func (s *Service) Observe(node, site string, hb apiv1.Heartbeat, received time.Time) {
	if hb.Telemetry == nil {
		return
	}
	sm := &sample{node: node, site: site, boot: hb.BootID, seq: hb.Seq, at: received,
		offset: hb.SentAt.Sub(received), inFlight: hb.InFlight, rep: hb.Telemetry, usage: hb.Usage}
	for _, r := range hb.Shares {
		if r.ReceivedBytes != nil {
			if sm.shares == nil {
				sm.shares = map[string]uint64{}
			}
			sm.shares[r.ShareID] = *r.ReceivedBytes
		}
	}
	s.pmu.Lock()
	switch old := s.pending[node]; {
	case old != nil:
		s.coalesced.Add(1)
		if old.boot == sm.boot && old.seq >= sm.seq {
			s.pmu.Unlock()
			return
		}
		s.pending[node] = sm
	case len(s.pending) >= s.opts.MaxPending:
		s.pmu.Unlock()
		s.dropped.Add(1)
		return
	default:
		s.pending[node] = sm
	}
	s.pmu.Unlock()
	select {
	case s.signal <- struct{}{}:
	default:
	}
}

// Drain processes every queued report now and returns how many.
func (s *Service) Drain() int {
	s.pmu.Lock()
	p := s.pending
	if len(p) == 0 {
		s.pmu.Unlock()
		return 0
	}
	s.pending = make(map[string]*sample, len(p))
	s.pmu.Unlock()
	ids := make([]string, 0, len(p))
	for id := range p {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		s.applySafe(p[id])
	}
	s.evalIncidentsLocked()
	return len(p)
}

// applySafe applies one report; a panic drops that report only, so one
// malformed report never stops the collector.
func (s *Service) applySafe(sm *sample) {
	defer func() {
		if r := recover(); r != nil {
			s.panics.Add(1)
			s.log.Error("telemetry report dropped after a collector fault", "node_id", sm.node, "panic", fmt.Sprint(r))
		}
	}()
	s.apply(sm)
}

func siteKey(site string) string {
	if site == "" {
		return apiv1.FleetSiteNone
	}
	return site
}

func (s *Service) siteOf(node string) string {
	if ns := s.nodes[node]; ns != nil {
		return siteKey(ns.site)
	}
	return apiv1.FleetSiteNone
}

func markDirty[K comparable](m map[K]int64, k K, ep int64) {
	if cur, ok := m[k]; !ok || ep < cur {
		m[k] = ep
	}
}

// apply folds one report into history. Callers hold s.mu.
//
// Differences against the node's previous report of the same boot go to
// the bucket of the receive time. The first report ever seen from a node
// is only a baseline (its counters may span any length of history); a
// report from a new boot counts in full (its counters started at zero).
// Duplicate or reordered reports (seq not above the last) are ignored.
// Bucket epochs never go backwards per series, so a controller clock
// stepped back lands in the latest bucket instead of overwriting history.
func (s *Service) apply(sm *sample) {
	ns := s.nodes[sm.node]
	if ns == nil {
		if len(s.nodes) >= s.opts.MaxNodes {
			s.dropped.Add(1)
			return
		}
		ns = &nodeSeries{id: sm.node, hist: newNodeRing(s.nb), fine: newNodeRing(fineSlots), links: map[string]apiv1.LinkCounters{}}
		s.nodes[sm.node] = ns
	}
	known := ns.boot != ""
	sameBoot := ns.boot == sm.boot
	if known && sameBoot && sm.seq <= ns.seq {
		return
	}
	ns.site = sm.site
	ep := max(epochOf(sm.at, s.opts.Bucket), ns.lastEp)
	cur := countersOf(sm.rep)
	b := ns.hist.claim(ep, func(b *nodeBucket, e int64) { b.Epoch = e })
	var d counters
	if known {
		d = cur
		if sameBoot {
			d = cur.since(ns.base)
			for i := ns.nc; i < nCounters; i++ {
				d[i] = 0 // no baseline yet: this report sets it
			}
		}
		b.C.add(d)
		if sm.at.Sub(ns.lastAt) > 2*s.opts.Bucket {
			b.Gap = true
		}
	}
	b.Samples++
	if d := sm.rep.Disk; d != nil && d.TotalBytes > 0 {
		b.HasDisk, b.DiskUsed = true, 1-float64(min(d.FreeBytes, d.TotalBytes))/float64(d.TotalBytes)
	}
	b.InFlight = sm.inFlight
	s.applyConsole(ns, sm, b, d, known, sameBoot)
	markDirty(s.dirtyNodes, ns.id, ep)

	next := make(map[string]apiv1.LinkCounters, len(sm.rep.Links))
	toSite := siteKey(sm.site)
	for _, l := range sm.rep.Links {
		next[l.PeerID] = l
		var d apiv1.LinkCounters
		if known {
			prev, had := ns.links[l.PeerID]
			switch {
			case sameBoot && had:
				d = linkSince(l, prev)
			default:
				d = l // new boot, or a link that appeared since the last report
			}
		}
		if ls := s.linkSeries(s.links, linkKey{l.PeerID, sm.node}, s.opts.MaxLinks); ls != nil {
			s.addLink(ls, s.dirtyLinks, sm.at, d, l.LastError)
		}
		if ls := s.linkSeries(s.sites, linkKey{s.siteOf(l.PeerID), toSite}, s.opts.MaxSiteLinks); ls != nil {
			s.addLink(ls, s.dirtySites, sm.at, d, l.LastError)
		}
	}
	// An agent drops every link from a heartbeat that would be too large;
	// keep the old baselines then, so the next full report is not counted
	// again from zero (a peer re-added later restarts below its baseline,
	// which linkSince treats as a reset).
	if len(next) > 0 || !sameBoot {
		ns.links = next
	}
	ns.base, ns.nc, ns.boot, ns.seq = cur, nCounters, sm.boot, sm.seq
	ns.lastAt, ns.lastEp, ns.offset = sm.at, ep, sm.offset
}

func linkSince(cur, prev apiv1.LinkCounters) apiv1.LinkCounters {
	if cur.Requests < prev.Requests || cur.Failures < prev.Failures || cur.Answered < prev.Answered ||
		cur.Bytes < prev.Bytes || cur.LatencyMicros < prev.LatencyMicros {
		return cur // counters were reset
	}
	return apiv1.LinkCounters{PeerID: cur.PeerID, Requests: cur.Requests - prev.Requests, Failures: cur.Failures - prev.Failures,
		Answered: cur.Answered - prev.Answered, Bytes: cur.Bytes - prev.Bytes, LatencyMicros: cur.LatencyMicros - prev.LatencyMicros}
}

// linkSeries returns m's series for k, creating it within limit: when
// full, the least recently sampled series idle for over Window makes room;
// otherwise the link is untracked. Callers hold s.mu.
func (s *Service) linkSeries(m map[linkKey]*linkSeries, k linkKey, limit int) *linkSeries {
	if ls := m[k]; ls != nil {
		return ls
	}
	if len(m) >= limit {
		var oldest *linkSeries
		for _, ls := range m {
			if oldest == nil || ls.lastAt.Before(oldest.lastAt) {
				oldest = ls
			}
		}
		if oldest == nil || s.opts.Now().Sub(oldest.lastAt) <= s.opts.Window {
			s.untracked++
			return nil
		}
		delete(m, oldest.key)
	}
	ls := &linkSeries{key: k, hist: newLinkRing(s.lb)}
	m[k] = ls
	return ls
}

func (s *Service) addLink(ls *linkSeries, dirty map[linkKey]int64, at time.Time, d apiv1.LinkCounters, lastErr string) {
	ep := max(epochOf(at, s.opts.LinkBucket), ls.lastEp)
	b := ls.hist.claim(ep, func(b *linkBucket, e int64) { b.Epoch = e })
	b.add(d)
	if d.Failures > 0 && lastErr != "" {
		ls.lastErr = lastErr
	}
	if at.After(ls.lastAt) {
		ls.lastAt = at
	}
	ls.lastEp = ep
	markDirty(dirty, ls.key, ep)
}

// Run implements lifecycle.Service: it loads persisted history, then
// processes reports as they arrive and flushes every FlushEvery. A
// history database that cannot be opened leaves the collector running in
// memory only (telemetry never stops the controller).
func (s *Service) Run(ctx context.Context) error {
	s.once.Do(func() {
		if s.opts.Path != "" {
			db, err := openDB(s.opts.Path)
			if err != nil {
				s.log.Error("telemetry history database unavailable; keeping history in memory only", "path", s.opts.Path, "err", err)
			} else {
				s.db = db
				if err := s.load(ctx); err != nil {
					s.log.Error("could not load telemetry history; starting empty", "err", err)
				}
			}
		}
		close(s.ready)
	})
	defer func() {
		s.Drain()
		s.Flush(context.WithoutCancel(ctx))
		s.mu.Lock()
		db := s.db
		s.db = nil
		s.mu.Unlock()
		if db != nil {
			db.Close()
		}
	}()
	t := time.NewTicker(s.opts.FlushEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.signal:
			s.Drain()
		case <-t.C:
			s.Drain()
			s.Flush(ctx)
		}
	}
}

// Stats reports collector counters: reports dropped (backpressure or node
// bound), coalesced, and faults recovered from.
func (s *Service) Stats() (dropped, coalesced, faults uint64) {
	return s.dropped.Load(), s.coalesced.Load(), s.panics.Load()
}

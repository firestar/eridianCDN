package inventory

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Root is one share directory indexed on this node.
type Root struct {
	ShareID string
	Path    string // absolute OS path
	// Exclusions are the share's exclusion patterns (apiv1.ExclusionSet).
	Exclusions []string
}

func (r Root) equal(o Root) bool {
	return r.ShareID == o.ShareID && r.Path == o.Path && slices.Equal(r.Exclusions, o.Exclusions)
}

// RootSource supplies roots that change at run time (share memberships,
// internal/shares). Roots must be cheap and current from the first call.
type RootSource interface {
	Roots() []Root
	// RootsChanged is closed when Roots may return something new.
	RootsChanged() <-chan struct{}
}

// Service timing defaults.
const (
	DefaultInterval = 10 * time.Minute       // full reconcile period
	hintQuiet       = 500 * time.Millisecond // batching window for change hints
	retryAfter      = 30 * time.Second       // root unavailable / scan error
)

// Service is the agent's inventory lifecycle service: it owns the index
// file, keeps every root reconciled (initial full scan on start, native
// change hints, settle retries for partial writes, periodic full
// reconcile) and exposes the index once open. Roots come from Source when
// set (static Roots are then ignored); a root that disappears has its
// index entries dropped (files are never touched), a root whose path or
// exclusions change is rescanned in full.
type Service struct {
	IndexPath string
	Roots     []Root
	Source    RootSource
	Interval  time.Duration
	Options   Options
	Log       *slog.Logger
	once      sync.Once
	ready     chan struct{}
	ix        *Index

	// rescans are the running shares' full-scan requests (Rescan);
	// retimes their interval-change signals (SetInterval). override is the
	// controller-set full scan interval (card 42b; 0: Interval).
	rmu      sync.Mutex
	rescans  map[string]chan struct{}
	retimes  map[string]chan struct{}
	override time.Duration
	// touches are the running shares' directory rescan hints (Touch).
	touches map[string]*touchQueue
}

// touchQueue collects directory hints for one running share.
type touchQueue struct {
	mu   sync.Mutex
	dirs []string
	c    chan struct{} // cap 1: hints waiting
}

func (q *touchQueue) take() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	d := q.dirs
	q.dirs = nil
	return d
}

func (s *Service) Name() string { return "agent.inventory" }

func (s *Service) init() {
	s.once.Do(func() {
		s.ready = make(chan struct{})
		s.rescans, s.retimes = map[string]chan struct{}{}, map[string]chan struct{}{}
		s.touches = map[string]*touchQueue{}
	})
}

// Touch asks running share shareID to rescan the share-relative
// directories dirs ("" = the root) now, as a change notification would
// (contract v45: files written through the controller). It reports
// whether the share is running; the next full scan catches anything a
// stopped share missed.
func (s *Service) Touch(shareID string, dirs ...string) bool {
	s.init()
	s.rmu.Lock()
	q := s.touches[shareID]
	s.rmu.Unlock()
	if q == nil {
		return false
	}
	q.mu.Lock()
	for _, d := range dirs {
		if !slices.Contains(q.dirs, d) {
			q.dirs = append(q.dirs, d)
		}
	}
	q.mu.Unlock()
	select {
	case q.c <- struct{}{}:
	default:
	}
	return true
}

// SetInterval replaces the configured full reconcile period with d (the
// node's scan interval from the controller, card 42b); 0 restores
// Interval. Running shares re-arm from their last full scan at once.
func (s *Service) SetInterval(d time.Duration) {
	s.init()
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if d < 0 || d == s.override {
		return
	}
	s.override = d
	for _, ch := range s.retimes {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// ScanInterval is the full reconcile period in use.
func (s *Service) ScanInterval() time.Duration {
	s.init()
	return s.interval()
}

func (s *Service) interval() time.Duration {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if s.override > 0 {
		return s.override
	}
	if s.Interval <= 0 {
		return DefaultInterval
	}
	return s.Interval
}

// Ready is closed once the index is open; Index is valid after that until
// Run returns.
func (s *Service) Ready() <-chan struct{} { s.init(); return s.ready }

// Rescan asks every running share (one share when shareID is set) for a
// full reconcile scan now (card 37b, automation "rescan"); it returns the
// shares asked. A share already scanning runs one more full scan after.
func (s *Service) Rescan(shareID string) (int, error) {
	select {
	case <-s.Ready():
	default:
		return 0, apiv1.NewError(apiv1.CodeUnavailable, "inventory index is not open")
	}
	s.rmu.Lock()
	defer s.rmu.Unlock()
	n := 0
	for id, ch := range s.rescans {
		if shareID != "" && id != shareID {
			continue
		}
		select {
		case ch <- struct{}{}:
		default: // one already queued
		}
		n++
	}
	return n, nil
}

// Index returns the open index (nil before Ready).
func (s *Service) Index() *Index {
	select {
	case <-s.Ready():
		return s.ix
	default:
		return nil
	}
}

func (s *Service) roots() ([]Root, <-chan struct{}) {
	if s.Source == nil {
		return s.Roots, nil
	}
	ch := s.Source.RootsChanged()
	return s.Source.Roots(), ch
}

type runningShare struct {
	root   Root
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *Service) Run(ctx context.Context) error {
	s.init()
	if s.Log == nil {
		s.Log = slog.Default()
	}
	ix, err := Open(s.IndexPath)
	if err != nil {
		return err
	}
	defer ix.Close()
	roots, changed := s.roots()
	known, err := ix.Shares(ctx)
	if err != nil {
		return err
	}
	for _, sh := range known {
		if sh.Root != "" && !slices.ContainsFunc(roots, func(r Root) bool { return r.ShareID == sh.ShareID }) {
			if err := ix.RemoveShare(ctx, sh.ShareID); err != nil {
				return err
			}
			s.Log.Info("inventory share removed", "share", sh.ShareID)
		}
	}
	for _, r := range roots {
		if err := ix.EnsureShare(ctx, r.ShareID, r.Path); err != nil {
			return err
		}
	}
	s.ix = ix
	close(s.ready)
	running := map[string]*runningShare{}
	stop := func(rs *runningShare) {
		rs.cancel()
		<-rs.done
	}
	defer func() {
		for _, rs := range running {
			stop(rs)
		}
	}()
	// apply makes the running scanners match roots. Errors are logged and
	// retried on the next change or recheck: the service must stay up.
	apply := func(roots []Root) bool {
		ok := true
		want := map[string]Root{}
		for _, r := range roots {
			want[r.ShareID] = r
		}
		for id, rs := range running {
			r, keep := want[id]
			if keep && rs.root.equal(r) {
				continue
			}
			stop(rs)
			delete(running, id)
			if !keep {
				if err := ix.RemoveShare(ctx, id); err != nil {
					s.Log.Warn("inventory share removal failed; retrying", "share", id, "err", err)
					ok = false
					continue
				}
				s.Log.Info("inventory share removed", "share", id)
			}
		}
		for _, r := range roots {
			if running[r.ShareID] != nil {
				continue
			}
			if err := ix.EnsureShare(ctx, r.ShareID, r.Path); err != nil {
				s.Log.Warn("inventory share registration failed; retrying", "share", r.ShareID, "err", err)
				ok = false
				continue
			}
			rctx, cancel := context.WithCancel(ctx)
			rs := &runningShare{root: r, cancel: cancel, done: make(chan struct{})}
			running[r.ShareID] = rs
			go func() {
				defer close(rs.done)
				s.runShare(rctx, ix, r)
			}()
		}
		return ok
	}
	ok := apply(roots)
	retry := time.NewTicker(retryAfter)
	defer retry.Stop()
	// With no roots there is nothing to scan, but the service must stay up
	// until shutdown: lifecycle treats an early exit as a failure.
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
			roots, changed = s.roots()
			ok = apply(roots)
		case <-retry.C:
			if !ok {
				roots, changed = s.roots()
				ok = apply(roots)
			}
		}
	}
}

func (s *Service) runShare(ctx context.Context, ix *Index, r Root) {
	log := s.Log.With("share", r.ShareID)
	var w watcher
	opt := s.Options
	opt.OnDir = func(osDir, rel string) {
		if w != nil {
			w.add(osDir, rel)
		}
	}
	if len(r.Exclusions) > 0 {
		ex, err := apiv1.CompileExclusions(r.Exclusions)
		if err != nil {
			log.Error("inventory share disabled: invalid exclusions", "err", err)
			return
		}
		opt.Exclude = ex.Match
	}
	if opt.Settle <= 0 {
		opt.Settle = DefaultSettle
	}
	sc, err := NewScanner(ix, r.ShareID, r.Path, opt)
	if err != nil {
		log.Error("inventory share disabled", "err", err)
		return
	}
	if nw, err := newWatcher(sc.Root(), log); err != nil {
		log.Warn("change notifications unavailable; relying on periodic scans", "err", err)
	} else {
		w = nw
		defer w.close()
	}
	// Full-scan requests (Rescan, card 37b), interval changes
	// (SetInterval, card 42b) and directory hints (Touch, contract v45).
	rescanC := make(chan struct{}, 1)
	retimeC := make(chan struct{}, 1)
	tq := &touchQueue{c: make(chan struct{}, 1)}
	s.init()
	s.rmu.Lock()
	s.rescans[r.ShareID] = rescanC
	s.retimes[r.ShareID] = retimeC
	s.touches[r.ShareID] = tq
	s.rmu.Unlock()
	defer func() {
		s.rmu.Lock()
		if s.rescans[r.ShareID] == rescanC {
			delete(s.rescans, r.ShareID)
		}
		if s.retimes[r.ShareID] == retimeC {
			delete(s.retimes, r.ShareID)
		}
		if s.touches[r.ShareID] == tq {
			delete(s.touches, r.ShareID)
		}
		s.rmu.Unlock()
	}()
	var hintC <-chan struct{}
	if w != nil {
		hintC = w.signal()
	}

	fullT := time.NewTimer(0)
	quietT := stoppedTimer()
	settleT := stoppedTimer()
	defer fullT.Stop()
	defer quietT.Stop()
	defer settleT.Stop()
	complete, quietArmed := false, false
	var lastFull time.Time // end of the last complete full scan
	var pending []string

	afterScan := func(st Stats) {
		if len(st.Pending) > 0 {
			pending = append(pending, st.Pending...)
			settleT.Reset(opt.Settle)
		}
	}
	full := func() {
		if w != nil {
			w.beginEpoch()
		}
		t0 := time.Now()
		st, err := sc.Scan(ctx)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("inventory scan failed", "err", err, "retry_in", min(retryAfter, s.interval()))
				fullT.Reset(min(retryAfter, s.interval()))
			}
			return
		}
		if w != nil {
			w.sweep()
		}
		complete, lastFull = true, time.Now()
		log.Info("inventory scan complete", "generation", st.Generation, "dirs", st.Dirs, "files", st.Files,
			"hashed", st.Hashed, "reused", st.Reused, "changes", st.Changes, "issues", st.Issues, "took", time.Since(t0).Round(time.Millisecond))
		fullT.Reset(s.interval())
		afterScan(st)
	}
	partial := func(dirs []string) {
		st, err := sc.ScanDirs(ctx, dirs)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("inventory rescan failed; scheduling full scan", "err", err)
				fullT.Reset(min(retryAfter, s.interval()))
			}
			return
		}
		if st.Changes > 0 {
			log.Debug("inventory updated", "generation", st.Generation, "changes", st.Changes)
		}
		afterScan(st)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-rescanC:
			log.Info("inventory full rescan requested")
			full()
		case <-retimeC:
			// Re-arm from the last full scan; one overdue under the new
			// interval runs now.
			if complete {
				fullT.Reset(max(time.Until(lastFull.Add(s.interval())), 0))
			}
		case <-fullT.C:
			full()
		case <-tq.c:
			if dirs := tq.take(); !complete {
				full()
			} else if len(dirs) > 0 {
				partial(dirs)
			}
		case <-hintC:
			if !quietArmed {
				quietT.Reset(hintQuiet)
				quietArmed = true
			}
		case <-quietT.C:
			quietArmed = false
			dirs, all := w.drain()
			if !complete || all {
				full()
			} else {
				partial(dirs)
			}
		case <-settleT.C:
			dirs := pending
			pending = nil
			if complete {
				partial(dirs)
			}
		}
	}
}

func stoppedTimer() *time.Timer {
	t := time.NewTimer(time.Hour)
	t.Stop()
	return t
}

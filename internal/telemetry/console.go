package telemetry

import (
	"fmt"
	"math"
	"slices"
	"time"

	apiv1 "eridian/api/v1"
)

// Console data (v25 redesign, docs/console-data-contract.md): 60 s node
// history for the 15m range, p95 from agent latency histograms, host
// gauges, per-service and per-share live rates, and latency incidents per
// site. All of it is additive: nodes that do not report a figure leave it
// out, never zero.

const (
	// FineBucket is the width of the 15m range's history.
	FineBucket = time.Minute
	fineSlots  = 16 // 15 complete minutes + the partial current one
	rateSlots  = int(apiv1.RateWindow/FineBucket) + 2
	// maxRateSeries bounds tracked services and shares (each).
	maxRateSeries = 8192
	// maxCDNEvents bounds the in-memory latency incident feed.
	maxCDNEvents = 1000
	// DefaultEventPage and MaxEventPage bound GET /api/v1/telemetry/events.
	DefaultEventPage = 50
	MaxEventPage     = 500
)

// rateBucket is one minute of a service's (requests, bytes) or a share's
// (received bytes in A) deltas, summed over nodes.
type rateBucket struct {
	Epoch int64
	A, B  uint64
}

func newRateRing() *ring[rateBucket] {
	return &ring[rateBucket]{slots: make([]rateBucket, rateSlots), epoch: func(b *rateBucket) int64 { return b.Epoch }}
}

// consoleState is the collector's console data. Guarded by Service.mu.
type consoleState struct {
	svcRates   map[string]*ring[rateBucket]
	shareRates map[string]*ring[rateBucket]
	// Latency incidents: per-site level (0 none, 1 warning, 2 critical),
	// the last evaluated fine epoch and the event feed (oldest first).
	level  map[string]int
	evalEp int64
	seq    uint64
	events []apiv1.CDNEvent
}

func (c *consoleState) init() {
	if c.svcRates == nil {
		c.svcRates, c.shareRates, c.level = map[string]*ring[rateBucket]{}, map[string]*ring[rateBucket]{}, map[string]int{}
	}
}

// addH adds histogram src into *dst slot by slot, growing it as needed.
func addH(dst *[]uint64, src []uint64) {
	if len(src) == 0 {
		return
	}
	if len(*dst) < len(src) {
		*dst = append(*dst, make([]uint64, len(src)-len(*dst))...)
	}
	for i, v := range src {
		(*dst)[i] += v
	}
}

// histSince is cur - base per slot; a slot below its base (or a different
// slot count) means the histogram was reset: the whole of cur is new.
func histSince(cur, base []uint64) []uint64 {
	if len(base) != len(cur) {
		return slices.Clone(cur)
	}
	d := make([]uint64, len(cur))
	for i := range cur {
		if cur[i] < base[i] {
			return slices.Clone(cur)
		}
		d[i] = cur[i] - base[i]
	}
	return d
}

func ptrCopy(v *float64) *float64 {
	if v == nil {
		return nil
	}
	x := *v
	return &x
}

func round(v float64, scale float64) float64 { return math.Round(v*scale) / scale }

// p95 returns the rounded p95 of h, nil for an empty histogram.
func p95(h []uint64) *float64 {
	v, ok := apiv1.LatencyQuantile(h, 0.95)
	if !ok {
		return nil
	}
	r := round(v, 100)
	return &r
}

// applyConsole folds the console figures of sm into node ns: the
// histogram delta and host gauges into bucket b and the fine bucket, and
// usage and share deltas into the rate rings. d are the counter deltas
// (zero for a first report). Baselines missing for the current boot
// (first report, or the first after an upgrade) only set baselines.
// Callers hold s.mu.
func (s *Service) applyConsole(ns *nodeSeries, sm *sample, b *nodeBucket, d counters, known, sameBoot bool) {
	s.console.init()
	count := known && (ns.ext || !sameBoot)
	if !sameBoot {
		ns.baseH, ns.svc, ns.shr = nil, nil, nil
	}
	var curH, dH []uint64
	if e := sm.rep.Edge; e != nil {
		curH = e.LatencyBuckets
	}
	if count && len(curH) > 0 {
		dH = histSince(curH, ns.baseH)
	}
	ns.baseH = slices.Clone(curH)
	addH(&b.H, dH)
	if h := sm.rep.Host; h != nil {
		if h.CPURatio != nil {
			b.CPU = ptrCopy(h.CPURatio)
		}
		if h.MemRatio != nil {
			b.Mem = ptrCopy(h.MemRatio)
		}
	}

	fep := max(epochOf(sm.at, FineBucket), ns.fineEp)
	fb := ns.fine.claim(fep, func(b *nodeBucket, e int64) { b.Epoch = e })
	fb.C.add(d)
	fb.Samples++
	addH(&fb.H, dH)
	fb.HasDisk, fb.DiskUsed, fb.InFlight = b.HasDisk, b.DiskUsed, b.InFlight
	if b.CPU != nil {
		fb.CPU = ptrCopy(b.CPU)
	}
	if b.Mem != nil {
		fb.Mem = ptrCopy(b.Mem)
	}
	ns.fineEp = fep

	next := make(map[string][2]uint64, len(sm.usage))
	for _, u := range sm.usage {
		next[u.ServiceID] = [2]uint64{u.Requests, u.Bytes}
		if !count {
			continue
		}
		dr, db := u.Requests, u.Bytes
		if prev, had := ns.svc[u.ServiceID]; had {
			dr, db = diff(u.Requests, prev[0]), diff(u.Bytes, prev[1])
		}
		s.addRate(s.console.svcRates, u.ServiceID, fep, dr, db)
	}
	if len(next) > 0 || ns.svc == nil {
		ns.svc = next
	}
	nextShr := make(map[string]uint64, len(sm.shares))
	if ns.moved == nil {
		ns.moved = map[string]time.Time{}
	}
	for id, v := range sm.shares {
		nextShr[id] = v
		if _, seen := ns.moved[id]; !seen {
			ns.moved[id] = sm.at // first report: progress clock starts now
		}
		if !count {
			continue
		}
		dv := v
		if prev, had := ns.shr[id]; had {
			dv = diff(v, prev)
		}
		if dv > 0 {
			ns.moved[id] = sm.at
		}
		s.addRate(s.console.shareRates, id, fep, dv, 0)
	}
	if len(nextShr) > 0 || ns.shr == nil {
		ns.shr = nextShr
	}
	ns.ext = true
}

// ShareMovedAt returns when node last received bytes for share (or first
// reported the counter); ok is false when the node never reported it.
// Callers judge stalled transfers from it (v25 console).
func (s *Service) ShareMovedAt(node, share string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ns := s.nodes[node]; ns != nil {
		t, ok := ns.moved[share]
		return t, ok
	}
	return time.Time{}, false
}

func (s *Service) addRate(m map[string]*ring[rateBucket], id string, ep int64, a, b uint64) {
	r := m[id]
	if r == nil {
		if len(m) >= maxRateSeries {
			return
		}
		r = newRateRing()
		m[id] = r
	}
	rb := r.claim(ep, func(b *rateBucket, e int64) { b.Epoch = e })
	rb.A += a
	rb.B += b
}

// rateWindow is the epochs live rates average over: the last
// RateWindow/FineBucket complete minutes.
func (s *Service) rateWindow() (from, to int64) {
	cur := epochOf(s.opts.Now(), FineBucket)
	return cur - int64(apiv1.RateWindow/FineBucket), cur - 1
}

// rateOf sums r over the window; ok is false when no node reported in it.
func rateOf(r *ring[rateBucket], from, to int64) (a, b uint64, ok bool) {
	for ep := from; ep <= to; ep++ {
		if x := r.at(ep); x != nil {
			a, b, ok = a+x.A, b+x.B, true
		}
	}
	return a, b, ok
}

// pruneRatesLocked drops rate series idle for longer than their ring.
func (s *Service) pruneRatesLocked() {
	floor := epochOf(s.opts.Now(), FineBucket) - int64(rateSlots)
	for _, m := range []map[string]*ring[rateBucket]{s.console.svcRates, s.console.shareRates} {
		for id, r := range m {
			newest := int64(math.MinInt64)
			for i := range r.slots {
				newest = max(newest, r.slots[i].Epoch)
			}
			if newest < floor {
				delete(m, id)
			}
		}
	}
}

func windowSeconds() int { return int(apiv1.RateWindow / time.Second) }

func serviceRate(id string, req, bytes uint64) apiv1.ServiceRate {
	w := apiv1.RateWindow.Seconds()
	return apiv1.ServiceRate{ServiceID: id, RPS: round(float64(req)/w, 1000), EgressBps: round(float64(bytes)/w, 10),
		WindowSeconds: windowSeconds()}
}

// ServiceRates returns every service with usage reported in the window,
// and the edges' cache sync counters over the last hour.
func (s *Service) ServiceRates() apiv1.ServiceRates {
	out := apiv1.ServiceRates{Schema: apiv1.SchemaServiceRates, WindowSeconds: windowSeconds(), Items: []apiv1.ServiceRate{}}
	from, to := s.rateWindow()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, r := range s.console.svcRates {
		if a, b, ok := rateOf(r, from, to); ok {
			out.Items = append(out.Items, serviceRate(id, a, b))
		}
	}
	slices.SortFunc(out.Items, func(x, y apiv1.ServiceRate) int { return cmpStr(x.ServiceID, y.ServiceID) })
	out.CacheSync = s.cacheSyncLocked()
	return out
}

// cacheSyncLocked sums every node's cache sync counters and cache hits
// over apiv1.CacheSyncWindow of Bucket history (the partial current
// bucket included). The counters are per node, not per service (edges
// report one CacheCounters). Nodes without cache activity in the window
// are left out. Callers hold s.mu.
func (s *Service) cacheSyncLocked() *apiv1.CacheSyncSummary {
	from, to, err := s.span(apiv1.Range1h, s.opts.Bucket)
	if err != nil {
		return nil
	}
	out := &apiv1.CacheSyncSummary{WindowSeconds: int(min(apiv1.CacheSyncWindow, s.opts.Retention) / time.Second)}
	for id, ns := range s.nodes {
		var c counters
		for ep := from; ep <= to; ep++ {
			if b := ns.hist.at(ep); b != nil {
				c.add(b.C)
			}
		}
		n := apiv1.CacheSyncNode{NodeID: id, CacheSyncOut: c[cSyncOut], CacheSyncIn: c[cSyncIn], CacheSyncDropped: c[cSyncDropped],
			PeerHits: c[cPeerHits], CacheHits: c[cHits] + c[cStale] + c[cRevalidated],
			CacheShareWritten: c[cShareWritten], CacheShareHits: c[cShareHits], CacheShareDropped: c[cShareDropped],
			CacheShareEvicted: c[cShareEvicted]}
		if n.CacheSyncOut|n.CacheSyncIn|n.CacheSyncDropped|n.PeerHits|n.CacheHits|
			n.CacheShareWritten|n.CacheShareHits|n.CacheShareDropped|n.CacheShareEvicted != 0 {
			out.Nodes = append(out.Nodes, n)
		}
	}
	if len(out.Nodes) == 0 {
		return nil
	}
	slices.SortFunc(out.Nodes, func(x, y apiv1.CacheSyncNode) int { return cmpStr(x.NodeID, y.NodeID) })
	return out
}

// ServiceRate returns service id's live rate; ok is false when no edge
// reported usage for it in the window.
func (s *Service) ServiceRate(id string) (apiv1.ServiceRate, bool) {
	from, to := s.rateWindow()
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.console.svcRates[id]; r != nil {
		if a, b, ok := rateOf(r, from, to); ok {
			return serviceRate(id, a, b), true
		}
	}
	return apiv1.ServiceRate{}, false
}

// ShareRates returns every share whose members reported received bytes
// in the window.
func (s *Service) ShareRates() apiv1.ShareRates {
	out := apiv1.ShareRates{Schema: apiv1.SchemaShareRates, WindowSeconds: windowSeconds(), Items: []apiv1.ShareRate{}}
	from, to := s.rateWindow()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, r := range s.console.shareRates {
		if a, _, ok := rateOf(r, from, to); ok {
			out.Items = append(out.Items, apiv1.ShareRate{ShareID: id, TransferBps: round(float64(a)/apiv1.RateWindow.Seconds(), 10),
				WindowSeconds: windowSeconds()})
		}
	}
	slices.SortFunc(out.Items, func(x, y apiv1.ShareRate) int { return cmpStr(x.ShareID, y.ShareID) })
	return out
}

// ShareRate returns share id's transfer rate in bytes per second; ok is
// false when no member reported the counter in the window.
func (s *Service) ShareRate(id string) (float64, bool) {
	from, to := s.rateWindow()
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.console.shareRates[id]; r != nil {
		if a, _, ok := rateOf(r, from, to); ok {
			return round(float64(a)/apiv1.RateWindow.Seconds(), 10), true
		}
	}
	return 0, false
}

func cmpStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// evalIncidentsLocked judges each site's latency on every complete fine
// bucket not judged yet: p95 (mean when no node sent a histogram) at or
// above DegradedLatency opens a warning, at or above twice it escalates
// to critical, below it recovers. Minutes without requests keep the
// state. Callers hold s.mu.
func (s *Service) evalIncidentsLocked() {
	s.console.init()
	last := epochOf(s.opts.Now(), FineBucket) - 1
	first := max(s.console.evalEp+1, last-fineSlots+2)
	if s.console.evalEp == 0 {
		first = last
	}
	thr := float64(s.opts.DegradedLatency) / float64(time.Millisecond)
	for ep := first; ep <= last; ep++ {
		type acc struct {
			c counters
			h []uint64
		}
		sites := map[string]*acc{}
		for _, ns := range s.nodes {
			b := ns.fine.at(ep)
			if b == nil || b.Samples == 0 {
				continue
			}
			k := siteKey(ns.site)
			a := sites[k]
			if a == nil {
				a = &acc{}
				sites[k] = a
			}
			a.c.add(b.C)
			addH(&a.h, b.H)
		}
		ids := make([]string, 0, len(sites))
		for id := range sites {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		at := epochStart(ep+1, FineBucket)
		for _, id := range ids {
			a := sites[id]
			req := a.c[cRequests]
			if req == 0 {
				continue
			}
			mean := ms(a.c[cLatencyUs], req)
			q := p95(a.h)
			v := mean
			if q != nil {
				v = *q
			}
			level := 0
			switch {
			case v >= 2*thr:
				level = 2
			case v >= thr:
				level = 1
			}
			prev := s.console.level[id]
			ev := apiv1.CDNEvent{At: at, SiteID: id, LatencyMs: mean, LatencyP95Ms: q, Requests: req, ThresholdMs: thr}
			switch {
			case prev == 0 && level > 0:
				ev.Kind, ev.Severity = apiv1.CDNLatencyOpen, apiv1.CDNSeverityWarning
				if level == 2 {
					ev.Severity, ev.ThresholdMs = apiv1.CDNSeverityCritical, 2*thr
				}
			case prev > 0 && level > prev:
				ev.Kind, ev.Severity, ev.ThresholdMs = apiv1.CDNLatencyEscalate, apiv1.CDNSeverityCritical, 2*thr
			case prev > 0 && level == 0:
				ev.Kind, ev.Severity = apiv1.CDNLatencyRecover, apiv1.CDNSeverityInfo
			}
			if level == 0 {
				delete(s.console.level, id)
			} else {
				s.console.level[id] = level
			}
			if ev.Kind == "" {
				continue
			}
			s.console.seq++
			ev.ID = fmt.Sprintf("cdn_%012d", s.console.seq)
			s.console.events = append(s.console.events, ev)
			if n := len(s.console.events); n > maxCDNEvents {
				s.console.events = slices.Delete(s.console.events, 0, n-maxCDNEvents)
			}
		}
	}
	if last > s.console.evalEp {
		s.console.evalEp = last
	}
}

// Events returns the CDN event feed newest first. after is the id of the
// last item of the previous page.
func (s *Service) Events(after string, limit int) (apiv1.CDNEventPage, error) {
	if limit <= 0 {
		limit = DefaultEventPage
	}
	limit = min(limit, MaxEventPage)
	page := apiv1.CDNEventPage{Schema: apiv1.SchemaCDNEventPage, Items: []apiv1.CDNEvent{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evalIncidentsLocked()
	evs := s.console.events
	for i := len(evs) - 1; i >= 0; i-- {
		if after != "" && evs[i].ID >= after {
			continue
		}
		if len(page.Items) == limit {
			page.NextCursor = page.Items[len(page.Items)-1].ID
			break
		}
		page.Items = append(page.Items, evs[i])
	}
	return page, nil
}

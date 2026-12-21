package telemetry

import (
	"encoding/base64"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// Query limits.
const (
	DefaultPageLimit = 100
	MaxPageLimit     = 1000
)

// LinkQuery filters link lists. Node matches either end of a node link;
// Site either end (node links by their nodes' sites). FromSite and ToSite
// match one direction only (card 36): the sending and the receiving end.
// Share (card 42c) keeps node links whose two ends are members of the
// share; Members are those nodes (resolved by the HTTP layer).
type LinkQuery struct {
	Node     string
	Site     string
	FromSite string
	ToSite   string
	State    apiv1.LinkState
	Share    string
	Members  map[string]bool
}

func (s *Service) span(r apiv1.TelemetryRange, w time.Duration) (from, to int64, err error) {
	if r == "" {
		r = apiv1.Range1h
	}
	d := r.Duration()
	if d == 0 {
		return 0, 0, apiv1.Errorf(apiv1.CodeInvalidArgument, "range must be %s, %s, %s or %s", apiv1.Range15m, apiv1.Range1h, apiv1.Range6h, apiv1.Range24h).WithField("range")
	}
	d = min(d, s.opts.Retention)
	now := s.opts.Now()
	to = epochOf(now, w)
	from = to - max(int64(d/w), 1) + 1
	return from, to, nil
}

// nodeWidth is the node history width for r: the 15m range reads the
// 60 s history (fine), every other range the Bucket history.
func (s *Service) nodeWidth(r apiv1.TelemetryRange) (time.Duration, bool) {
	if r == apiv1.Range15m {
		return FineBucket, true
	}
	return s.opts.Bucket, false
}

func (ns *nodeSeries) at(ep int64, fine bool) *nodeBucket {
	if fine {
		return ns.fine.at(ep)
	}
	return ns.hist.at(ep)
}

func ms(us uint64, n uint64) float64 {
	if n == 0 {
		return 0
	}
	return math.Round(float64(us)/float64(n)/10) / 100 // 0.01 ms
}

func nodePoint(b *nodeBucket, at time.Time) apiv1.NodePoint {
	p := apiv1.NodePoint{At: at}
	if b == nil || b.Samples == 0 {
		p.Missing = true
		return p
	}
	c := b.C
	p.Requests, p.Bytes, p.Errors = c[cRequests], c[cBytes], c[cErrors]
	p.LatencyMs = ms(c[cLatencyUs], c[cRequests])
	p.LatencyP95Ms = p95(b.H)
	p.CacheHits, p.CacheMisses, p.CacheBypass = c[cHits]+c[cStale]+c[cRevalidated], c[cMisses], c[cBypass]
	p.CacheSyncOut, p.CacheSyncIn, p.CacheSyncDropped, p.PeerHits = c[cSyncOut], c[cSyncIn], c[cSyncDropped], c[cPeerHits]
	p.CacheShareWritten, p.CacheShareHits, p.CacheShareDropped, p.CacheShareEvicted = c[cShareWritten], c[cShareHits], c[cShareDropped], c[cShareEvicted]
	p.ReplicatedFiles, p.ReplicatedBytes, p.ReplicationFails = c[cFiles], c[cReplBytes], c[cReplFails]
	if b.HasDisk {
		p.DiskUsedRatio = math.Round(b.DiskUsed*10000) / 10000
	}
	p.CPURatio, p.MemRatio = roundPtr(b.CPU), roundPtr(b.Mem)
	p.InFlight, p.Gap = b.InFlight, b.Gap
	return p
}

func roundPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	r := round(*v, 10000)
	return &r
}

func (s *Service) skewed(off time.Duration) bool {
	return off > s.opts.SkewThreshold || off < -s.opts.SkewThreshold
}

// Node returns node id's history over r. A node never heard from has
// every point missing.
func (s *Service) Node(id string, r apiv1.TelemetryRange) (apiv1.NodeTelemetry, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixNode); err != nil {
		return apiv1.NodeTelemetry{}, err.(*apiv1.Error).WithField("id")
	}
	w, fine := s.nodeWidth(r)
	from, to, err := s.span(r, w)
	if err != nil {
		return apiv1.NodeTelemetry{}, err
	}
	if r == "" {
		r = apiv1.Range1h
	}
	out := apiv1.NodeTelemetry{Schema: apiv1.SchemaNodeTelemetry, NodeID: id, Range: r,
		BucketSeconds: int(w / time.Second), Points: make([]apiv1.NodePoint, 0, to-from+1)}
	if s.opts.Reach != nil {
		r := s.opts.Reach(id)
		out.Reach = &r
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[id]
	if ns != nil && !ns.lastAt.IsZero() {
		at := ns.lastAt.UTC()
		out.LastSampleAt = &at
		out.ClockOffsetMs = ns.offset.Milliseconds()
		out.ClockSkewed = s.skewed(ns.offset)
	}
	for ep := from; ep <= to; ep++ {
		var b *nodeBucket
		if ns != nil {
			b = ns.at(ep, fine)
		}
		out.Points = append(out.Points, nodePoint(b, epochStart(ep, w)))
	}
	return out, nil
}

// Fleet returns fleet-wide history over r plus current counts.
func (s *Service) Fleet(r apiv1.TelemetryRange) (apiv1.FleetTelemetry, error) {
	w, fine := s.nodeWidth(r)
	from, to, err := s.span(r, w)
	if err != nil {
		return apiv1.FleetTelemetry{}, err
	}
	if r == "" {
		r = apiv1.Range1h
	}
	now := s.opts.Now()
	out := apiv1.FleetTelemetry{Schema: apiv1.SchemaFleetTelemetry, Range: r, BucketSeconds: int(w / time.Second),
		Points: make([]apiv1.NodePoint, 0, to-from+1), Dropped: s.dropped.Load()}
	s.mu.Lock()
	if s.opts.Reach != nil {
		out.Reach = &apiv1.FleetReach{}
	}
	defer s.mu.Unlock()
	out.Nodes = 0
	// Per-site summaries (card 36).
	type siteAcc struct {
		sum              counters
		h                []uint64
		nodes, reporting int
		last             time.Time
	}
	sites := map[string]*siteAcc{}
	lastDisk := map[string]float64{} // node ID -> latest disk gauge in range
	for _, ns := range s.nodes {
		acc := sites[siteKey(ns.site)]
		if acc == nil {
			acc = &siteAcc{}
			sites[siteKey(ns.site)] = acc
		}
		// Retired nodes keep their history in the buckets below but are
		// no longer counted as servers (not "not reporting").
		if s.opts.Member != nil && !s.opts.Member(ns.id) {
			continue
		}
		out.Nodes++
		acc.nodes++
		if ns.lastAt.After(acc.last) {
			acc.last = ns.lastAt
		}
		if now.Sub(ns.lastAt) <= 2*s.opts.Bucket {
			out.Reporting++
			acc.reporting++
		}
		if s.skewed(ns.offset) {
			out.ClockSkewed++
		}
		if out.Reach != nil {
			addReach(out.Reach, s.opts.Reach(ns.id))
		}
	}
	for ep := from; ep <= to; ep++ {
		var (
			sum               nodeBucket
			disk, cpu, mem    float64
			disks, cpus, mems int
			inFlight          int64
			nodes             int
			gap               bool
		)
		for _, ns := range s.nodes {
			b := ns.at(ep, fine)
			if b == nil || b.Samples == 0 {
				continue
			}
			nodes++
			sum.C.add(b.C)
			addH(&sum.H, b.H)
			acc := sites[siteKey(ns.site)]
			acc.sum.add(b.C)
			addH(&acc.h, b.H)
			if b.HasDisk {
				disk += b.DiskUsed
				disks++
				lastDisk[ns.id] = b.DiskUsed
			}
			if b.CPU != nil {
				cpu += *b.CPU
				cpus++
			}
			if b.Mem != nil {
				mem += *b.Mem
				mems++
			}
			inFlight += b.InFlight
			gap = gap || b.Gap
		}
		at := epochStart(ep, w)
		if nodes == 0 {
			out.Points = append(out.Points, apiv1.NodePoint{At: at, Missing: true})
			continue
		}
		sum.Samples = 1
		p := nodePoint(&sum, at)
		if disks > 0 {
			p.DiskUsedRatio = math.Round(disk/float64(disks)*10000) / 10000
		}
		if cpus > 0 {
			v := cpu / float64(cpus)
			p.CPURatio = roundPtr(&v)
		}
		if mems > 0 {
			v := mem / float64(mems)
			p.MemRatio = roundPtr(&v)
		}
		p.InFlight, p.Gap, p.Nodes = inFlight, gap, nodes
		out.Points = append(out.Points, p)
	}
	ids := make([]string, 0, len(sites))
	for id := range sites {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	disks := map[string][2]float64{} // site -> sum, count
	for _, ns := range s.nodes {
		if d, ok := lastDisk[ns.id]; ok {
			v := disks[siteKey(ns.site)]
			disks[siteKey(ns.site)] = [2]float64{v[0] + d, v[1] + 1}
		}
	}
	for _, id := range ids {
		acc, c := sites[id], sites[id].sum
		st := apiv1.SiteTelemetry{SiteID: id, Nodes: acc.nodes, Reporting: acc.reporting,
			Requests: c[cRequests], Bytes: c[cBytes], Errors: c[cErrors], LatencyMs: ms(c[cLatencyUs], c[cRequests]),
			LatencyP95Ms: p95(acc.h), CacheHits: c[cHits] + c[cStale] + c[cRevalidated], CacheMisses: c[cMisses],
			CacheSyncOut: c[cSyncOut], CacheSyncIn: c[cSyncIn], CacheSyncDropped: c[cSyncDropped], PeerHits: c[cPeerHits],
			CacheShareWritten: c[cShareWritten], CacheShareHits: c[cShareHits], CacheShareDropped: c[cShareDropped],
			CacheShareEvicted: c[cShareEvicted],
			ReplicatedBytes:   c[cReplBytes], ReplicationFails: c[cReplFails]}
		if d := disks[id]; d[1] > 0 {
			st.DiskUsedRatio = math.Round(d[0]/d[1]*10000) / 10000
		}
		if !acc.last.IsZero() {
			at := acc.last.UTC()
			st.LastSampleAt = &at
		}
		out.Sites = append(out.Sites, st)
	}
	out.Links = len(s.links)
	for _, ls := range s.links {
		countState(&out.LinkStates, s.healthLocked(ls, kindNode, now).State)
	}
	return out, nil
}

// addReach counts one node's reach into f, keeping the newest heartbeat
// per direction.
func addReach(f *apiv1.FleetReach, r apiv1.ReachSeen) {
	if r.Mode == apiv1.ReachControllerDials {
		f.ControllerDials++
	} else {
		f.NodeDials++
	}
	newer := func(dst **time.Time, t *time.Time) {
		if t != nil && (*dst == nil || t.After(**dst)) {
			v := t.UTC()
			*dst = &v
		}
	}
	newer(&f.LastNodeDialedAt, r.LastNodeDialedAt)
	newer(&f.LastControllerDialedAt, r.LastControllerDialedAt)
}

func countState(c *apiv1.LinkCounts, st apiv1.LinkState) {
	switch st {
	case apiv1.LinkHealthy:
		c.Healthy++
	case apiv1.LinkDegraded:
		c.Degraded++
	case apiv1.LinkFailing:
		c.Failing++
	case apiv1.LinkIdle:
		c.Idle++
	default:
		c.Unknown++
	}
}

// healthLocked judges ls over Window. A node link's receiver (key.to) must
// have reported within Window, else the link is unknown — missing
// telemetry is never shown as healthy. Callers hold s.mu.
func (s *Service) healthLocked(ls *linkSeries, kind int, now time.Time) apiv1.LinkHealth {
	h := apiv1.LinkHealth{WindowSeconds: int(s.opts.Window / time.Second), LastError: ls.lastErr}
	var reporterAt time.Time
	if kind == kindNode {
		h.FromNodeID, h.ToNodeID = ls.key.from, ls.key.to
		if ns := s.nodes[ls.key.from]; ns != nil && ns.site != "" {
			h.FromSiteID = ns.site
		}
		if ns := s.nodes[ls.key.to]; ns != nil {
			h.ToSiteID, reporterAt = ns.site, ns.lastAt
		}
	} else {
		h.FromSiteID, h.ToSiteID = ls.key.from, ls.key.to
		reporterAt = ls.lastAt
	}
	if !ls.lastAt.IsZero() {
		at := ls.lastAt.UTC()
		h.LastSampleAt = &at
	}
	var answered, latUs uint64
	for ep := epochOf(now.Add(-s.opts.Window), s.opts.LinkBucket); ep <= max(epochOf(now, s.opts.LinkBucket), ls.lastEp); ep++ {
		if b := ls.hist.at(ep); b != nil {
			h.Requests += uint64(b.Requests)
			h.Failures += uint64(b.Failures)
			h.Bytes += b.Bytes
			answered += uint64(b.Answered)
			latUs += b.LatencyUs
		}
	}
	h.LatencyMs = ms(latUs, answered)
	ratio := 0.0
	if h.Requests > 0 {
		ratio = float64(h.Failures) / float64(h.Requests)
	}
	// A link policy's slow_ms (card 42c) replaces the fleet threshold.
	limit := s.opts.DegradedLatency
	if d, ok := s.slow[ls.key]; ok && kind == kindNode {
		limit, h.SlowMs = d, int(d/time.Millisecond)
	}
	switch {
	case reporterAt.IsZero() || now.Sub(reporterAt) > s.opts.Window:
		h.State = apiv1.LinkUnknown
		if reporterAt.IsZero() {
			h.Reason = "no telemetry from the receiving side"
		} else {
			h.Reason = fmt.Sprintf("receiving side silent for %s", now.Sub(reporterAt).Round(time.Second))
		}
	case kind == kindNode && ls.lastAt.Before(reporterAt):
		h.State, h.Reason = apiv1.LinkIdle, "not in the receiving node's last report"
	case h.Requests == 0:
		h.State = apiv1.LinkIdle
	case ratio >= s.opts.FailingRatio:
		h.State, h.Reason = apiv1.LinkFailing, fmt.Sprintf("%d of %d requests failed", h.Failures, h.Requests)
	case ratio >= s.opts.DegradedRatio:
		h.State, h.Reason = apiv1.LinkDegraded, fmt.Sprintf("%d of %d requests failed", h.Failures, h.Requests)
	case answered > 0 && h.LatencyMs >= float64(limit)/float64(time.Millisecond):
		h.State, h.Reason = apiv1.LinkDegraded, fmt.Sprintf("mean latency %.0f ms", h.LatencyMs)
	default:
		h.State = apiv1.LinkHealthy
	}
	return h
}

func encodeCursor(k linkKey) string {
	return base64.RawURLEncoding.EncodeToString([]byte(k.from + "|" + k.to))
}

func decodeCursor(c string) (linkKey, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	from, to, ok := strings.Cut(string(b), "|")
	if err != nil || !ok {
		return linkKey{}, apiv1.NewError(apiv1.CodeInvalidArgument, "malformed cursor").WithField("after")
	}
	return linkKey{from, to}, nil
}

func cmpKey(a, b linkKey) int {
	if c := strings.Compare(a.from, b.from); c != 0 {
		return c
	}
	return strings.Compare(a.to, b.to)
}

func (q LinkQuery) validate() error {
	if q.Node != "" {
		if err := apiv1.ValidateID(q.Node, apiv1.PrefixNode); err != nil {
			return err.(*apiv1.Error).WithField("node")
		}
	}
	for f, v := range map[string]string{"site": q.Site, "from_site": q.FromSite, "to_site": q.ToSite} {
		if v != "" && v != apiv1.FleetSiteNone {
			if err := apiv1.ValidateID(v, apiv1.PrefixSite); err != nil {
				return err.(*apiv1.Error).WithField(f)
			}
		}
	}
	if q.State != "" && !q.State.Valid() {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown link state %q", q.State).WithField("state")
	}
	if q.Share != "" {
		if err := apiv1.ValidateID(q.Share, apiv1.PrefixShare); err != nil {
			return err.(*apiv1.Error).WithField("share")
		}
	}
	return nil
}

// Links lists node links matching q, sorted by from then to.
func (s *Service) Links(q LinkQuery, after string, limit int) (apiv1.LinkHealthPage, error) {
	return s.list(kindNode, q, after, limit)
}

// SiteLinks lists site links matching q (Node and Share are ignored: site
// links aggregate every node link).
func (s *Service) SiteLinks(q LinkQuery, after string, limit int) (apiv1.LinkHealthPage, error) {
	q.Node, q.Share, q.Members = "", "", nil
	return s.list(kindSite, q, after, limit)
}

func (s *Service) list(kind int, q LinkQuery, after string, limit int) (apiv1.LinkHealthPage, error) {
	if err := q.validate(); err != nil {
		return apiv1.LinkHealthPage{}, err
	}
	var start *linkKey
	if after != "" {
		k, err := decodeCursor(after)
		if err != nil {
			return apiv1.LinkHealthPage{}, err
		}
		start = &k
	}
	if limit <= 0 {
		limit = DefaultPageLimit
	}
	limit = min(limit, MaxPageLimit)
	now := s.opts.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.links
	if kind == kindSite {
		m = s.sites
	}
	keys := make([]linkKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, cmpKey)
	page := apiv1.LinkHealthPage{Schema: apiv1.SchemaLinkHealthPage, Items: []apiv1.LinkHealth{}, Untracked: s.untracked}
	for _, k := range keys {
		// Node links of retired servers (decommissioned or revoked) are
		// left out: after a server swap their old links would otherwise
		// show as failing until they age out.
		if kind == kindNode && s.opts.Member != nil && (!s.opts.Member(k.from) || !s.opts.Member(k.to)) {
			continue
		}
		h := s.healthLocked(m[k], kind, now)
		if q.Node != "" && k.from != q.Node && k.to != q.Node {
			continue
		}
		if q.Share != "" && (!q.Members[k.from] || !q.Members[k.to]) {
			continue
		}
		if q.Site != "" && siteKey(h.FromSiteID) != q.Site && siteKey(h.ToSiteID) != q.Site {
			continue
		}
		if q.State != "" && h.State != q.State {
			continue
		}
		if (q.FromSite != "" && siteKey(h.FromSiteID) != q.FromSite) || (q.ToSite != "" && siteKey(h.ToSiteID) != q.ToSite) {
			continue
		}
		countState(&page.Counts, h.State)
		if start != nil && cmpKey(k, *start) <= 0 {
			continue
		}
		if len(page.Items) == limit {
			if page.NextCursor == "" {
				last := page.Items[len(page.Items)-1]
				lk := linkKey{last.FromNodeID, last.ToNodeID}
				if kind == kindSite {
					lk = linkKey{last.FromSiteID, last.ToSiteID}
				}
				page.NextCursor = encodeCursor(lk)
			}
			continue
		}
		page.Items = append(page.Items, h)
	}
	return page, nil
}

// Link returns node link from -> to with its history over r.
func (s *Service) Link(from, to string, r apiv1.TelemetryRange) (apiv1.LinkTelemetry, error) {
	for f, id := range map[string]string{"from": from, "to": to} {
		if err := apiv1.ValidateID(id, apiv1.PrefixNode); err != nil {
			return apiv1.LinkTelemetry{}, err.(*apiv1.Error).WithField(f)
		}
	}
	return s.history(kindNode, linkKey{from, to}, r)
}

// SiteLink returns site link from -> to (FleetSiteNone: no site) with its
// history over r.
func (s *Service) SiteLink(from, to string, r apiv1.TelemetryRange) (apiv1.LinkTelemetry, error) {
	for f, id := range map[string]string{"from": from, "to": to} {
		if id == apiv1.FleetSiteNone {
			continue
		}
		if err := apiv1.ValidateID(id, apiv1.PrefixSite); err != nil {
			return apiv1.LinkTelemetry{}, err.(*apiv1.Error).WithField(f)
		}
	}
	return s.history(kindSite, linkKey{from, to}, r)
}

func (s *Service) history(kind int, k linkKey, r apiv1.TelemetryRange) (apiv1.LinkTelemetry, error) {
	from, to, err := s.span(r, s.opts.LinkBucket)
	if err != nil {
		return apiv1.LinkTelemetry{}, err
	}
	if r == "" {
		r = apiv1.Range1h
	}
	now := s.opts.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.links
	if kind == kindSite {
		m = s.sites
	}
	ls := m[k]
	if ls == nil {
		return apiv1.LinkTelemetry{}, apiv1.NewError(apiv1.CodeNotFound, "no telemetry for this link")
	}
	out := apiv1.LinkTelemetry{Schema: apiv1.SchemaLinkTelemetry, Health: s.healthLocked(ls, kind, now), Range: r,
		BucketSeconds: int(s.opts.LinkBucket / time.Second), Points: make([]apiv1.LinkPoint, 0, to-from+1)}
	for ep := from; ep <= to; ep++ {
		p := apiv1.LinkPoint{At: epochStart(ep, s.opts.LinkBucket)}
		b := ls.hist.at(ep)
		// Missing: the receiving side sent nothing in the bucket (node
		// links check the receiver's own history at its finer width).
		if b == nil && !s.reported(kind, k, ep) {
			p.Missing = true
		}
		if b != nil {
			p.Requests, p.Failures, p.Bytes = uint64(b.Requests), uint64(b.Failures), b.Bytes
			p.LatencyMs = ms(b.LatencyUs, uint64(b.Answered))
		}
		out.Points = append(out.Points, p)
	}
	return out, nil
}

// reported tells whether the receiver of a node link reported during link
// bucket ep. Callers hold s.mu.
func (s *Service) reported(kind int, k linkKey, ep int64) bool {
	if kind != kindNode {
		return false
	}
	ns := s.nodes[k.to]
	if ns == nil {
		return false
	}
	start, end := epochStart(ep, s.opts.LinkBucket), epochStart(ep+1, s.opts.LinkBucket)
	for e := epochOf(start, s.opts.Bucket); epochStart(e, s.opts.Bucket).Before(end); e++ {
		if b := ns.hist.at(e); b != nil && b.Samples > 0 {
			return true
		}
	}
	return false
}

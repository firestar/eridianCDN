package telemetry

import (
	"time"

	apiv1 "eridian/api/v1"
)

// Counter indexes: one node's cumulative counters as an array so deltas,
// sums and persistence loop instead of naming every field.
const (
	cRequests = iota
	cBytes
	cErrors
	cLatencyUs
	cHits
	cMisses
	cStale
	cRevalidated
	cBypass
	cFiles
	cReplBytes
	cReplFails
	// Cache sync (v42), appended: histories persisted before them decode
	// with zeros here.
	cSyncOut
	cSyncIn
	cSyncDropped
	cPeerHits
	// Cache to share (v43), appended likewise.
	cShareWritten
	cShareHits
	cShareDropped
	cShareEvicted
	nCounters
)

// legacyCounters is the counter count of series persisted before v42.
const legacyCounters = cSyncOut

type counters [nCounters]uint64

func countersOf(t *apiv1.TelemetryReport) counters {
	var c counters
	if e := t.Edge; e != nil {
		c[cRequests], c[cBytes], c[cErrors], c[cLatencyUs] = e.Requests, e.Bytes, e.Errors, e.LatencyMicros
	}
	if k := t.Cache; k != nil {
		c[cHits], c[cMisses], c[cStale], c[cRevalidated], c[cBypass] = k.Hits, k.Misses, k.Stale, k.Revalidated, k.Bypass
		c[cSyncOut], c[cSyncIn], c[cSyncDropped], c[cPeerHits] = k.SyncOut, k.SyncIn, k.SyncDropped, k.PeerHits
		c[cShareWritten], c[cShareHits], c[cShareDropped], c[cShareEvicted] = k.ShareWritten, k.ShareHits, k.ShareDropped, k.ShareEvicted
	}
	if r := t.Replication; r != nil {
		c[cFiles], c[cReplBytes], c[cReplFails] = r.Files, r.Bytes, r.Failures
	}
	return c
}

// diff is cur - base per counter. A counter below its base was reset (the
// process restarted it without a new boot, or a source was replaced): the
// whole current value is new.
func diff(cur, base uint64) uint64 {
	if cur < base {
		return cur
	}
	return cur - base
}

func (c counters) since(base counters) counters {
	var d counters
	for i := range c {
		d[i] = diff(c[i], base[i])
	}
	return d
}

func (c *counters) add(d counters) {
	for i := range c {
		c[i] += d[i]
	}
}

// epochOf numbers the bucket of width w holding t.
func epochOf(t time.Time, w time.Duration) int64 {
	n := t.UnixNano()
	e := n / int64(w)
	if n < 0 && n%int64(w) != 0 {
		e--
	}
	return e
}

func epochStart(e int64, w time.Duration) time.Time { return time.Unix(0, e*int64(w)).UTC() }

// nodeBucket is one bucket of one node's history (deltas, controller
// clock). Epoch 0 marks an empty slot.
type nodeBucket struct {
	Epoch    int64    `json:"e"`
	Samples  uint32   `json:"s"`
	Gap      bool     `json:"g,omitempty"`
	C        counters `json:"c"`
	DiskUsed float64  `json:"d,omitempty"`
	HasDisk  bool     `json:"hd,omitempty"`
	InFlight int64    `json:"f,omitempty"`
	// H is the latency histogram delta (apiv1.LatencyBoundsMs slots plus
	// overflow); nil when no report in the bucket carried one.
	H []uint64 `json:"h,omitempty"`
	// CPU and Mem are the last host gauges in the bucket.
	CPU *float64 `json:"cpu,omitempty"`
	Mem *float64 `json:"mem,omitempty"`
}

// linkBucket is one bucket of one directional link's history.
type linkBucket struct {
	Epoch     int64  `json:"e"`
	Requests  uint32 `json:"r"`
	Failures  uint32 `json:"x"`
	Answered  uint32 `json:"a"`
	Bytes     uint64 `json:"b"`
	LatencyUs uint64 `json:"l"`
}

func sat32(v uint64) uint32 { return uint32(min(v, 1<<32-1)) }

func (b *linkBucket) add(d apiv1.LinkCounters) {
	b.Requests = sat32(uint64(b.Requests) + d.Requests)
	b.Failures = sat32(uint64(b.Failures) + d.Failures)
	b.Answered = sat32(uint64(b.Answered) + d.Answered)
	b.Bytes += d.Bytes
	b.LatencyUs += d.LatencyMicros
}

// ring is a fixed-size circular history indexed by epoch: slot e mod n
// holds epoch e only while its stored epoch matches.
type ring[B any] struct {
	slots []B
	epoch func(*B) int64
}

func (r *ring[B]) slot(e int64) *B {
	n := int64(len(r.slots))
	return &r.slots[((e%n)+n)%n]
}

// at returns epoch e's bucket, nil when the slot holds another epoch.
func (r *ring[B]) at(e int64) *B {
	b := r.slot(e)
	if r.epoch(b) != e {
		return nil
	}
	return b
}

// claim returns epoch e's bucket, clearing a slot that held an older
// epoch. reset sets the epoch on a cleared bucket.
func (r *ring[B]) claim(e int64, reset func(*B, int64)) *B {
	b := r.slot(e)
	if r.epoch(b) != e {
		var zero B
		*b = zero
		reset(b, e)
	}
	return b
}

func newNodeRing(n int) ring[nodeBucket] {
	return ring[nodeBucket]{slots: make([]nodeBucket, n), epoch: func(b *nodeBucket) int64 { return b.Epoch }}
}

func newLinkRing(n int) ring[linkBucket] {
	return ring[linkBucket]{slots: make([]linkBucket, n), epoch: func(b *linkBucket) int64 { return b.Epoch }}
}

// nodeSeries is one node's state and history.
type nodeSeries struct {
	id, site string
	boot     string
	seq      uint64
	base     counters
	// nc is how many leading counters of base are baselines: a series
	// persisted before a counter existed (v42 cache sync) has none for it,
	// so its first report only sets that baseline.
	nc     int
	links  map[string]apiv1.LinkCounters // last cumulative link counters by peer
	lastAt time.Time                     // controller clock
	lastEp int64
	offset time.Duration // node sent_at - controller receive time
	hist   ring[nodeBucket]

	// Console data (v25): 60 s history for the 15m range (memory only),
	// and the cumulative baselines of the latency histogram, per-service
	// usage and per-share received bytes. ext: those baselines are known
	// for the current boot (false after an upgrade until the next report).
	fine   ring[nodeBucket]
	fineEp int64
	baseH  []uint64
	svc    map[string][2]uint64 // service -> requests, bytes
	shr    map[string]uint64    // share -> received bytes
	ext    bool
	// moved is when each share last received bytes (memory only).
	moved map[string]time.Time
}

type linkKey struct{ from, to string }

// linkSeries is one directional link's history: node to node, or site to
// site (aggregated).
type linkSeries struct {
	key     linkKey
	lastAt  time.Time // last sample that carried this link
	lastEp  int64
	lastErr string
	hist    ring[linkBucket]
}

package transfer

import (
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	apiv1 "meridian/api/v1"
)

// linkBook keeps what this node observed pulling from each peer (card 35):
// the directional link peer -> this node. Counters are cumulative for the
// process; the controller turns them into history.
type linkBook struct {
	mu    sync.Mutex
	links map[string]*apiv1.LinkCounters
}

func (b *linkBook) get(peer string) *apiv1.LinkCounters {
	if b.links == nil {
		b.links = map[string]*apiv1.LinkCounters{}
	}
	l := b.links[peer]
	if l == nil {
		l = &apiv1.LinkCounters{PeerID: peer}
		b.links[peer] = l
	}
	return l
}

// answered records a request to peer that got response headers after d;
// failed marks a 5xx answer.
func (b *linkBook) answered(peer string, d time.Duration, failed bool, msg string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.get(peer)
	l.Requests++
	l.Answered++
	l.LatencyMicros += uint64(max(d, 0) / time.Microsecond)
	if failed {
		l.Failures++
		l.LastError = cleanLinkError(msg)
	}
}

// unreachable records a request to peer that got no answer.
func (b *linkBook) unreachable(peer string, err error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.get(peer)
	l.Requests++
	l.Failures++
	l.LastError = cleanLinkError(err.Error())
}

// interrupted marks an answered request whose body broke off.
func (b *linkBook) interrupted(peer string, err error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.get(peer)
	if l.Failures < l.Requests {
		l.Failures++
	}
	l.LastError = cleanLinkError(err.Error())
}

func (b *linkBook) received(peer string, n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	b.get(peer).Bytes += uint64(n)
	b.mu.Unlock()
}

// forget drops peers not in keep (no longer share peers).
func (b *linkBook) forget(keep map[string]bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id := range b.links {
		if !keep[id] {
			delete(b.links, id)
		}
	}
}

// report returns the links in peer order, at most apiv1.MaxTelemetryLinks.
func (b *linkBook) report() []apiv1.LinkCounters {
	b.mu.Lock()
	out := make([]apiv1.LinkCounters, 0, len(b.links))
	for _, l := range b.links {
		out = append(out, *l)
	}
	b.mu.Unlock()
	slices.SortFunc(out, func(a, c apiv1.LinkCounters) int { return strings.Compare(a.PeerID, c.PeerID) })
	if len(out) > apiv1.MaxTelemetryLinks {
		out = out[:apiv1.MaxTelemetryLinks]
	}
	return out
}

// cleanLinkError keeps error text within the heartbeat limits: printable,
// at most 200 bytes.
func cleanLinkError(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) {
			r = ' '
		}
		if b.Len()+utf8.RuneLen(r) > 200 {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Telemetry returns the replicator's cumulative counters and directional
// link observations for heartbeats (card 35).
func (r *Replicator) Telemetry() (apiv1.ReplicationCounters, []apiv1.LinkCounters) {
	st := r.Stats()
	rc := apiv1.ReplicationCounters{Files: uint64(st.Files), Bytes: uint64(st.Bytes), Failures: uint64(st.Failures),
		CorruptChunks: uint64(st.CorruptChunks), Active: st.Active}
	return rc, r.links.report()
}

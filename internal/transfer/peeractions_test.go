package transfer

import (
	"net/http"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

type staticSnap struct{ s apiv1.ClusterSnapshot }

func (s staticSnap) Snapshot() (apiv1.ClusterSnapshot, bool) { return s.s, true }
func (s staticSnap) Changed() <-chan struct{}                { return make(chan struct{}) }

// TestPeerActions (card 37b): throttle adds a link cap that lapses,
// alternate path demotes the peer to last-resort source, redial drops
// the peer's transport and clears its poll backoff.
func TestPeerActions(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	slow, fast, other := apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode)
	share := apiv1.NewID(apiv1.PrefixShare)
	sh := apiv1.NodeShare{ShareID: share, Role: apiv1.ShareReadWrite, Peers: []apiv1.SharePeer{
		{NodeID: slow, Role: apiv1.ShareReadWrite, Address: "127.0.0.1:1"}, {NodeID: fast, Role: apiv1.ShareReadWrite, Address: "127.0.0.1:2"}}}
	r := &Replicator{Snapshots: staticSnap{apiv1.ClusterSnapshot{Shares: []apiv1.NodeShare{sh}}}, Now: func() time.Time { return now }}
	r.init()
	if _, err := r.Redial(slow); apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Fatalf("redial before Run: %v", err)
	}
	r.client = newPeerClient(nil, r.now)

	// Throttle.
	j := job{share: sh, limit: NewLimiter(0)}
	if n := len(r.limiters(j, slow)); n != 2 {
		t.Fatalf("%d limiters before throttle", n)
	}
	msg, err := r.ThrottlePeer(slow, 5_000_000, now.Add(10*time.Minute))
	if err != nil || !strings.Contains(msg, "capped at 5000000 B/s") {
		t.Fatalf("throttle: %q %v", msg, err)
	}
	ls := r.limiters(j, slow)
	if len(ls) != 3 || ls[2].Rate() != 5_000_000 || len(r.limiters(j, fast)) != 2 {
		t.Fatalf("limiters while throttled: %d", len(ls))
	}
	if rate, _ := r.PeerLimit(slow); rate != 5_000_000 {
		t.Fatalf("rate %d", rate)
	}
	now = now.Add(11 * time.Minute)
	if len(r.limiters(j, slow)) != 2 {
		t.Fatal("throttle did not lapse")
	}

	// Alternate path.
	msg, err = r.AvoidPeer(slow, now.Add(time.Minute))
	if err != nil || !strings.Contains(msg, "1 of 1 share(s) it sends have another source") {
		t.Fatalf("avoid: %q %v", msg, err)
	}
	src := []apiv1.SharePeer{{NodeID: slow}, {NodeID: fast}, {NodeID: other}}
	r.demoteAvoided(src)
	if src[0].NodeID != fast || src[1].NodeID != other || src[2].NodeID != slow {
		t.Fatalf("order %v", src)
	}
	now = now.Add(2 * time.Minute)
	src = []apiv1.SharePeer{{NodeID: slow}, {NodeID: fast}}
	r.demoteAvoided(src)
	if src[0].NodeID != slow {
		t.Fatal("avoidance did not lapse")
	}

	// Redial.
	r.client.tr[slow] = &peerTransport{key: "k", tr: &http.Transport{}}
	key := share + "|" + slow
	r.nextPoll[key], r.pollFails[key] = now.Add(time.Hour), 5
	msg, err = r.Redial(slow)
	if err != nil || !strings.Contains(msg, "inventory polls of 1 share(s) retried now") {
		t.Fatalf("redial: %q %v", msg, err)
	}
	if _, ok := r.client.tr[slow]; ok {
		t.Fatal("transport kept")
	}
	if _, ok := r.nextPoll[key]; ok || r.pollFails[key] != 0 {
		t.Fatal("poll backoff kept")
	}
}

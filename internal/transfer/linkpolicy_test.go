package transfer

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// Link policies (card 42c) in the snapshot: a disabled link is never
// polled or used, so nothing replicates from the peer; enabling it with a
// receive cap replicates through the cap's limiter; removing the policy
// drops the cap.
func TestReplicatorEnforcesLinkPolicy(t *testing.T) {
	share, a, b := pair(t)
	a.write("f.txt", []byte("over the link"))
	a.scan()
	b.scan()
	sh, _, _ := b.shares.Share(share)
	snap := &fakeSnap{s: apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: b.id, Revision: 1,
		Node: apiv1.NodeIdentity{ID: b.id, Membership: apiv1.MembershipApproved}, Shares: []apiv1.NodeShare{sh},
		LinkPolicies: []apiv1.NodeLinkPolicy{{PolicyID: apiv1.NewID(apiv1.PrefixLinkPolicy), PeerID: a.id, Revision: 1, Enabled: false}}}}
	r := &Replicator{Creds: b.creds, Snapshots: snap, Shares: b.shares, Inventory: staticIndex{b.ix},
		StatePath: filepath.Join(t.TempDir(), StateFile), PollInterval: 50 * time.Millisecond, MinFree: 1}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	<-r.Ready()
	update := func(ps []apiv1.NodeLinkPolicy) {
		snap.mu.Lock()
		snap.s.Revision++
		snap.s.LinkPolicies = ps
		if snap.ch != nil {
			close(snap.ch)
			snap.ch = nil
		}
		snap.mu.Unlock()
		r.Kick()
	}

	waitFor(t, 5*time.Second, "policy applied", func() bool { p, ok := r.LinkPolicyInUse(a.id); return ok && !p.Enabled })
	time.Sleep(500 * time.Millisecond) // ten poll intervals
	if _, err := b.read("f.txt"); err == nil {
		t.Fatal("replicated over a disabled link")
	}
	r.links.mu.Lock()
	n := r.links.get(a.id).Requests
	r.links.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d requests to a peer behind a disabled link", n)
	}

	pol := apiv1.NodeLinkPolicy{PolicyID: apiv1.NewID(apiv1.PrefixLinkPolicy), PeerID: a.id, Revision: 2, Enabled: true,
		ReceiveBytesPerSecond: 1 << 20, MaxAttempts: 7}
	update([]apiv1.NodeLinkPolicy{pol})
	waitContent(t, b, "f.txt", []byte("over the link"))
	if got := r.linkAttempts(a.id); got != 7 {
		t.Fatalf("attempts %d", got)
	}
	lims := r.limiters(job{share: sh}, a.id)
	if len(lims) != 2 || lims[1].Rate() != 1<<20 {
		t.Fatalf("limiters %d", len(lims))
	}

	update(nil)
	waitFor(t, 5*time.Second, "policy removed", func() bool { _, ok := r.LinkPolicyInUse(a.id); return !ok })
	if lims := r.limiters(job{share: sh}, a.id); len(lims) != 1 {
		t.Fatalf("cap kept after removal: %d limiters", len(lims))
	}
	if got := r.linkAttempts(a.id); got != apiv1.DefaultLinkAttempts {
		t.Fatalf("default attempts %d", got)
	}
}

// fetchChunk bounds attempts per source by its link's max_attempts: a
// source out of attempts is dropped and the chunk fails after as many
// attempts in all as the most patient source allows.
func TestFetchChunkAttemptsPerLink(t *testing.T) {
	share, a, b := pair(t)
	data := []byte("chunk bytes")
	a.write("c.bin", data)
	a.scan()
	j := jobFor(t, share, a, b, "c.bin")
	run := func(attempts map[string]int, sources []apiv1.SharePeer) error {
		t.Helper()
		recv := newReceiver(b)
		if attempts != nil {
			recv.attempts = func(peer string) int {
				if n, ok := attempts[peer]; ok {
					return n
				}
				return maxChunkAttempts
			}
		}
		f, err := os.CreateTemp(t.TempDir(), "part")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		idx := 0
		// A wrong chunk hash makes every attempt fail verification.
		return recv.fetchChunk(context.Background(), j, &sources, &idx, 0, 0, int64(len(data)), "sha256:00", sha256.New(), f)
	}
	count := func(want int64, what string, err error) {
		t.Helper()
		if _, reason := reasonCode(err); reason != ReasonCorruptChunk && what != "unreachable" {
			t.Fatalf("%s: %v", what, err)
		}
		if got := a.chunkReqs.Swap(0); got != want {
			t.Fatalf("%s: %d chunk requests to a, want %d", what, got, want)
		}
	}
	src := j.sources[0]
	count(3, "default", run(nil, []apiv1.SharePeer{src}))
	count(5, "max_attempts 5", run(map[string]int{a.id: 5}, []apiv1.SharePeer{src}))
	count(1, "max_attempts 1", run(map[string]int{a.id: 1}, []apiv1.SharePeer{src}))
	// a allows one attempt and is dropped; the unreachable peer allows
	// four, so the chunk fails after four attempts in all.
	gone := apiv1.SharePeer{NodeID: apiv1.NewID(apiv1.PrefixNode), Role: apiv1.ShareReadWrite, Address: "127.0.0.1:1"}
	err := run(map[string]int{a.id: 1, gone.NodeID: 4}, []apiv1.SharePeer{src, gone})
	if err == nil {
		t.Fatal("chunk succeeded")
	}
	count(1, "unreachable", err)
}

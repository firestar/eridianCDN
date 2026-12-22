package transfer

import (
	"context"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestSynced: a member vouches for its files only after a recent poll of
// every sending peer and with no work left.
func TestSynced(t *testing.T) {
	ctx := context.Background()
	share, a, b := pair(t)
	a.write("a.txt", []byte("hello"))
	a.scan()
	b.scan()
	sh, _, _ := b.shares.Share(share)
	if (&Replicator{}).Synced(ctx, share) {
		t.Fatal("synced before it started")
	}
	r := runReplicator(t, b, sh)
	waitContent(t, b, "a.txt", []byte("hello"))
	waitFor(t, 10*time.Second, "synced", func() bool { return r.Synced(ctx, share) })
	if r.Synced(ctx, apiv1.NewID(apiv1.PrefixShare)) {
		t.Error("synced with an unknown share")
	}

	// Outside its window (or paused) the polls stop and grow old.
	b.shares.setPaused(true)
	waitFor(t, 10*time.Second, "polls to end", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return len(r.polling) == 0 })
	if err := r.st.touch(ctx, share, a.id, time.Now().Add(-2*syncedFresh)); err != nil {
		t.Fatal(err)
	}
	if r.Synced(ctx, share) {
		t.Error("synced after an old poll")
	}
	if err := r.st.touch(ctx, share, a.id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !r.Synced(ctx, share) {
		t.Error("not synced after a new poll")
	}
	if err := r.st.markPaths(ctx, share, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if r.Synced(ctx, share) {
		t.Error("synced with work left")
	}
}

// TestSyncedNeedsEveryPeer: one sender that cannot be polled is enough.
func TestSyncedNeedsEveryPeer(t *testing.T) {
	share, a, b := pair(t)
	a.scan()
	b.scan()
	sh, _, _ := b.shares.Share(share)
	sh.Peers = append(sh.Peers, apiv1.SharePeer{NodeID: apiv1.NewID(apiv1.PrefixNode), Role: apiv1.ShareSendOnly, Address: "127.0.0.1:1"})
	r := runReplicator(t, b, sh)
	waitFor(t, 10*time.Second, "the reachable peer polled", func() bool {
		p, err := r.st.polledSince(context.Background(), share, time.Now().Add(-time.Minute))
		return err == nil && p[a.id]
	})
	if r.Synced(context.Background(), share) {
		t.Error("synced without the offline sender")
	}
}

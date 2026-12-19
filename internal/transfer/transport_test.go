package transfer

import (
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// The cluster's transport settings (card 36) in the snapshot replace the
// replicator's own concurrency and poll interval and the peer client's
// connection timeouts; removing them (or an invalid copy) restores the
// local configuration.
func TestReplicatorAppliesTransportSettings(t *testing.T) {
	share, a, b := pair(t)
	sh, _, _ := b.shares.Share(share)
	r := runReplicator(t, b, sh)
	snap := r.Snapshots.(*fakeSnap)
	update := func(ts *apiv1.TransportSettings) {
		snap.mu.Lock()
		snap.s.Revision++
		snap.s.Transport = ts
		if snap.ch != nil {
			close(snap.ch)
			snap.ch = nil
		}
		snap.mu.Unlock()
		r.Kick()
	}
	wait := func(conc int, poll time.Duration) {
		t.Helper()
		waitFor(t, 5*time.Second, "transport settings", func() bool {
			c, p := r.TransportInUse()
			return c == conc && p == poll
		})
	}
	wait(DefaultConcurrency, 50*time.Millisecond)

	ts := apiv1.DefaultTransportSettings()
	ts.Revision, ts.Concurrency, ts.PollIntervalSeconds = 2, 9, 30
	ts.HandshakeTimeoutSeconds, ts.ResponseTimeoutSeconds, ts.IdleTimeoutSeconds, ts.MaxIdlePerPeer = 7, 45, 120, 6
	update(&ts)
	wait(9, 30*time.Second)
	tr, err := r.client.transport(apiv1.SharePeer{NodeID: a.id, Address: a.addr})
	if err != nil {
		t.Fatal(err)
	}
	if tr.TLSHandshakeTimeout != 7*time.Second || tr.ResponseHeaderTimeout != 45*time.Second ||
		tr.IdleConnTimeout != 2*time.Minute || tr.MaxIdleConnsPerHost != 6 {
		t.Fatalf("peer transport %v %v %v %d", tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout, tr.IdleConnTimeout, tr.MaxIdleConnsPerHost)
	}

	bad := ts
	bad.Concurrency = 0
	update(&bad)
	wait(DefaultConcurrency, 50*time.Millisecond)
	update(nil)
	wait(DefaultConcurrency, 50*time.Millisecond)
	tr2, _ := r.client.transport(apiv1.SharePeer{NodeID: a.id, Address: a.addr})
	if tr2 == tr || tr2.TLSHandshakeTimeout != 15*time.Second || tr2.MaxIdleConnsPerHost != 4 {
		t.Fatalf("defaults not restored: %v %d", tr2.TLSHandshakeTimeout, tr2.MaxIdleConnsPerHost)
	}
}

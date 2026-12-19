package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
)

// writeEvidence stores v as <ERIDIAN_EVIDENCE_DIR>/<name>.json when set.
func writeEvidence(t *testing.T, name string, v any) {
	t.Helper()
	dir := config.Env(nil, "EVIDENCE_DIR")
	if dir == "" {
		return
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// startReplicator runs a receiver with production defaults (poll every
// 10 s, 4 transfers, hourly replan) apart from free-space headroom.
func startReplicator(t *testing.T, b *node, sh apiv1.NodeShare) *Replicator {
	t.Helper()
	snap := &fakeSnap{s: apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: b.id, Revision: 1,
		Node: apiv1.NodeIdentity{ID: b.id, Membership: apiv1.MembershipApproved}, Shares: []apiv1.NodeShare{sh}}}
	r := &Replicator{Creds: b.creds, Snapshots: snap, Shares: b.shares, Inventory: staticIndex{b.ix},
		StatePath: filepath.Join(t.TempDir(), StateFile), MinFree: 1}
	if config.Env(nil, "DEBUG") != "" {
		r.Log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("replicator: %v", err)
		}
	})
	<-r.Ready()
	return r
}

// TestReplicationScale (card 40): one read_write source fans a share out
// to three receive_only nodes at once over mutual TLS (loopback, so the
// figures are a CPU-bound upper bound, not a network claim). Measures
// time to full copy and bandwidth, then repair: a tenth of one
// receiver's files vanish locally and must come back byte-identical.
func TestReplicationScale(t *testing.T) {
	if testing.Short() {
		t.Skip("scale test")
	}
	big, bigSize, small := 4, 4<<20, 300
	if config.Env(nil, "SCALE") != "" {
		big, bigSize, small = 16, 16<<20, 5000
	}
	const receivers = 3
	ca := newCA(t)
	share := apiv1.NewID(apiv1.PrefixShare)
	src := newNode(t, ca, share)
	src.serve()
	rs := make([]*node, receivers)
	var peers []apiv1.SharePeer
	for i := range rs {
		rs[i] = newNode(t, ca, share)
		peers = append(peers, rs[i].peer(apiv1.ShareReceiveOnly))
	}
	src.shares.set(nodeShare(share, apiv1.ShareReadWrite, src.root, peers...))
	want := map[string][]byte{}
	var total int64
	for i := range big {
		p := fmt.Sprintf("big/b-%02d.bin", i)
		want[p] = randomData(bigSize, uint64(i+1))
		total += int64(bigSize)
	}
	for i := range small {
		p := fmt.Sprintf("small/%02d/s-%04d.txt", i%50, i)
		want[p] = randomData(4096, uint64(1000+i))
		total += 4096
	}
	for p, d := range want {
		src.write(p, d)
	}
	src.scan()
	for _, r := range rs {
		r.scan()
		r.shares.set(nodeShare(share, apiv1.ShareReceiveOnly, r.root, src.peer(apiv1.ShareReadWrite)))
	}

	complete := func(n *node) bool {
		for p, d := range want {
			got, err := n.read(p)
			if err != nil || !bytes.Equal(got, d) {
				return false
			}
		}
		return true
	}
	t0 := time.Now()
	reps := make([]*Replicator, receivers)
	for i, r := range rs {
		sh, _, _ := r.shares.Share(share)
		reps[i] = startReplicator(t, r, sh)
	}
	var first time.Duration
	doneAt := make([]time.Duration, receivers)
	waitFor(t, 10*time.Minute, "full copies", func() bool {
		all := true
		for i, r := range rs {
			if doneAt[i] == 0 {
				// Cheap check first: pending work drained and file count.
				if n, err := reps[i].Pending(context.Background(), share); err != nil || n > 0 || reps[i].Stats().Files < int64(len(want)) {
					all = false
					continue
				}
				if !complete(r) {
					all = false
					continue
				}
				doneAt[i] = time.Since(t0)
				if first == 0 {
					first = doneAt[i]
				}
			}
		}
		return all
	})
	last := time.Since(t0)
	mib := float64(total) / (1 << 20)
	ev := map[string]any{"receivers": receivers, "files": len(want), "share_mib": mib, "big_files": big, "big_mib": bigSize >> 20, "small_files": small,
		"first_copy_s": first.Seconds(), "all_copies_s": last.Seconds(),
		"per_receiver_mib_s": mib / first.Seconds(), "aggregate_mib_s": mib * receivers / last.Seconds(),
		"files_per_s": float64(len(want)*receivers) / last.Seconds(), "source_chunk_requests": src.chunkReqs.Load()}
	for i, r := range reps {
		if st := r.Stats(); st.CorruptChunks != 0 || st.Failures != 0 {
			t.Fatalf("receiver %d stats %+v", i, st)
		}
	}

	// Repair: a tenth of receiver 0's files are lost locally (both kinds)
	// after its scanner indexed them; the next scan records the deletions
	// and the replicator fetches them again.
	r0 := rs[0]
	r0.scan()
	time.Sleep(1500 * time.Millisecond) // one replicator step sees the indexed copy
	var lost []string
	k := 0
	for p := range want {
		if k%10 == 0 {
			lost = append(lost, p)
			if err := os.Remove(filepath.Join(r0.root, filepath.FromSlash(p))); err != nil {
				t.Fatal(err)
			}
		}
		k++
	}
	tr := time.Now()
	r0.scan()
	detect := time.Since(tr)
	repaired := func() bool {
		for _, p := range lost {
			if got, err := r0.read(p); err != nil || !bytes.Equal(got, want[p]) {
				return false
			}
		}
		return true
	}
	limit := 60 * time.Second
	for !repaired() && time.Since(tr) < limit {
		time.Sleep(50 * time.Millisecond)
	}
	rep := time.Since(tr)
	ok := repaired()
	ev["repair"] = map[string]any{"lost_files": len(lost), "scan_ms": detect.Milliseconds(), "repaired": ok, "repair_s": rep.Seconds()}
	t.Logf("replication scale: %+v", ev)
	writeEvidence(t, "replication", ev)
	if !ok {
		t.Fatalf("%d locally lost files not repaired within %v", len(lost), limit)
	}
}

package transfer

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

func runReplicator(t *testing.T, b *node, sh apiv1.NodeShare) *Replicator {
	t.Helper()
	snap := &fakeSnap{s: apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: b.id, Revision: 1,
		Node: apiv1.NodeIdentity{ID: b.id, Membership: apiv1.MembershipApproved}, Shares: []apiv1.NodeShare{sh}}}
	r := &Replicator{Creds: b.creds, Snapshots: snap, Shares: b.shares, Inventory: staticIndex{b.ix},
		StatePath: filepath.Join(t.TempDir(), StateFile), PollInterval: 50 * time.Millisecond, MinFree: 1}
	if testing.Verbose() {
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

func waitContent(t *testing.T, n *node, rel string, want []byte) {
	t.Helper()
	waitFor(t, 20*time.Second, rel, func() bool {
		got, err := n.read(rel)
		return err == nil && bytes.Equal(got, want)
	})
}

func TestReplicatorEndToEnd(t *testing.T) {
	share, a, b := pair(t)
	data := bigData()
	a.write("a.txt", []byte("hello"))
	a.write("dir/big.bin", data)
	a.write("empty.txt", nil)
	os.Mkdir(filepath.Join(a.root, "emptydir"), 0o755)
	a.scan()
	b.scan()
	sh, _, _ := b.shares.Share(share)
	r := runReplicator(t, b, sh)

	waitContent(t, b, "a.txt", []byte("hello"))
	waitContent(t, b, "dir/big.bin", data)
	waitContent(t, b, "empty.txt", nil)
	waitFor(t, 5*time.Second, "pending drained", func() bool { n, err := r.Pending(context.Background(), share); return err == nil && n == 0 })
	if fi, err := os.Stat(filepath.Join(b.root, "emptydir")); err != nil || !fi.IsDir() {
		t.Fatalf("empty folder not replicated: %v", err)
	}
	if st := r.Stats(); st.Files != 3 || st.CorruptChunks != 0 || st.Chunks != 4 {
		t.Errorf("stats %+v", st)
	}
	if c := r.Probe(context.Background()); c.Status != apiv1.StatusOK {
		t.Errorf("probe %+v", c)
	}
	// The receiver's own inventory now holds the verified versions.
	b.scan()
	for _, rel := range []string{"a.txt", "dir/big.bin", "empty.txt"} {
		ra, _, _ := a.ix.Get(context.Background(), share, rel)
		rb, ok, _ := b.ix.Get(context.Background(), share, rel)
		if !ok || rb.Hash != ra.Hash {
			t.Errorf("%s: receiver index %+v, source %s", rel, rb, ra.Hash)
		}
	}

	// A later edit arrives as an inventory delta.
	a.write("a.txt", []byte("hello, again"))
	future := time.Now().Add(time.Minute)
	os.Chtimes(filepath.Join(a.root, "a.txt"), future, future)
	a.scan()
	waitContent(t, b, "a.txt", []byte("hello, again"))

	// A deletion descending from the receiver's version propagates (card
	// 24); the receiver retains the deleted version.
	os.Remove(filepath.Join(a.root, "empty.txt"))
	a.scan()
	waitFor(t, 10*time.Second, "deletion propagated", func() bool { _, err := b.read("empty.txt"); return os.IsNotExist(err) })
	waitFor(t, 5*time.Second, "deleted version retained", func() bool {
		vs, n, _, err := r.st.listRetained(context.Background(), share, 10)
		return err == nil && n >= 1 && vs[0].Path == "empty.txt" && vs[0].Reason == apiv1.RetainedDeleted
	})
}

// Paths with identical content share one staging name; they must not be
// downloaded concurrently into the same staging file.
func TestReplicatorDuplicateContent(t *testing.T) {
	share, a, b := pair(t)
	data := bigData()
	names := []string{"c1.bin", "c2.bin", "c3.bin", "d/c4.bin", "d/c5.bin", "e1.txt", "e2.txt"}
	for _, n := range names {
		if strings.HasPrefix(n, "e") {
			a.write(n, nil)
		} else {
			a.write(n, data)
		}
	}
	a.scan()
	b.scan()
	sh, _, _ := b.shares.Share(share)
	r := runReplicator(t, b, sh)
	for _, n := range names {
		if strings.HasPrefix(n, "e") {
			waitContent(t, b, n, nil)
		} else {
			waitContent(t, b, n, data)
		}
	}
	waitFor(t, 5*time.Second, "pending drained", func() bool { n, err := r.Pending(context.Background(), share); return err == nil && n == 0 })
	if st := r.Stats(); st.Files != int64(len(names)) || st.Failures != 0 {
		t.Errorf("stats %+v", st)
	}
}

func TestReplicatorPauseAndPeerLoss(t *testing.T) {
	share, a, b := pair(t)
	a.write("a.txt", []byte("one"))
	a.scan()
	b.scan()
	b.shares.setPaused(true)
	sh, _, _ := b.shares.Share(share)
	r := runReplicator(t, b, sh)
	time.Sleep(400 * time.Millisecond)
	if _, err := b.read("a.txt"); err == nil {
		t.Fatal("paused share transferred")
	}
	b.shares.setPaused(false)
	r.Kick()
	waitContent(t, b, "a.txt", []byte("one"))

	// The source refuses for a while (paused on its side): polls back off
	// and replication recovers once it serves again.
	a.shares.setPaused(true)
	a.write("b.txt", []byte("two"))
	a.scan()
	time.Sleep(1500 * time.Millisecond) // at least one poll is refused
	if _, err := b.read("b.txt"); err == nil {
		t.Fatal("paused source served")
	}
	a.shares.setPaused(false)
	waitContent(t, b, "b.txt", []byte("two"))
}

func TestReadWriteVersionChoice(t *testing.T) {
	share, a, b := pair(t)
	b.shares.set(nodeShare(share, apiv1.ShareReadWrite, b.root, a.peer(apiv1.ShareReadWrite)))
	old, now := time.Now().Add(-time.Hour), time.Now()
	set := func(n *node, rel, data string, mt time.Time) {
		n.write(rel, []byte(data))
		os.Chtimes(filepath.Join(n.root, rel), mt, mt)
	}
	// Both created a different file at the same path without seeing the
	// other (concurrent): the later mtime keeps the name.
	set(a, "edited.txt", "remote old", old)
	set(b, "edited.txt", "local new", now)
	set(a, "newer.txt", "remote new", now)
	set(b, "newer.txt", "local old", old)
	// Replicated first, then deleted here: not resurrected.
	set(a, "gone.txt", "same", old)
	a.scan()
	b.scan()

	sh, _, _ := b.shares.Share(share)
	r := runReplicator(t, b, sh)
	waitContent(t, b, "gone.txt", []byte("same"))
	waitContent(t, b, "newer.txt", []byte("remote new"))
	waitFor(t, 5*time.Second, "pending drained", func() bool { n, err := r.Pending(context.Background(), share); return err == nil && n == 0 })
	if got, _ := b.read("edited.txt"); string(got) != "local new" {
		t.Errorf("winning local edit replaced: %q", got)
	}
	// The losing local version of newer.txt was kept as a conflict copy.
	cp := conflictName("newer.txt", old.UnixNano(), sha("local old"))
	if got, err := b.read(cp); err != nil || string(got) != "local old" {
		t.Errorf("conflict copy %s: %q %v", cp, got, err)
	}
	b.scan()
	os.Remove(filepath.Join(b.root, "gone.txt"))
	b.scan()
	r.st.replan(context.Background(), share)
	r.Kick()
	time.Sleep(500 * time.Millisecond)
	if _, err := b.read("gone.txt"); err == nil {
		t.Error("locally deleted file resurrected")
	}
}

// Card 40: a file lost locally on a receive-only member comes back as soon
// as the scanner records the deletion, not at the hourly replan.
func TestReplicatorRepairsLocalLoss(t *testing.T) {
	share, a, b := pair(t)
	a.write("keep.txt", []byte("kept"))
	a.write("d/lost.txt", []byte("lost then back"))
	a.scan()
	b.scan()
	sh, _, _ := b.shares.Share(share)
	r := runReplicator(t, b, sh)
	waitContent(t, b, "d/lost.txt", []byte("lost then back"))
	waitFor(t, 5*time.Second, "pending drained", func() bool { n, err := r.Pending(context.Background(), share); return err == nil && n == 0 })
	b.scan()
	time.Sleep(1500 * time.Millisecond) // a step records the generation
	if err := os.Remove(filepath.Join(b.root, "d", "lost.txt")); err != nil {
		t.Fatal(err)
	}
	b.scan()
	waitContent(t, b, "d/lost.txt", []byte("lost then back"))
	if st := r.Stats(); st.Files != 3 {
		t.Errorf("stats %+v", st)
	}
}
func TestReplicatorRestartResumes(t *testing.T) {
	share, a, b := pair(t)
	data := bigData()
	a.write("big.bin", data)
	a.scan()
	b.scan()
	sh, _, _ := b.shares.Share(share)
	state := filepath.Join(t.TempDir(), StateFile)
	snap := &fakeSnap{s: apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: b.id, Revision: 1,
		Node: apiv1.NodeIdentity{ID: b.id, Membership: apiv1.MembershipApproved}, Shares: []apiv1.NodeShare{sh}}}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	r := &Replicator{Creds: b.creds, Snapshots: snap, Shares: b.shares, Inventory: staticIndex{b.ix}, StatePath: state,
		PollInterval: 50 * time.Millisecond, MinFree: 1,
		afterChunk: func(_ string, i int) error {
			if i == 0 {
				cancel() // process stops mid-file
				<-stopped
			}
			return nil
		}}
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	waitFor(t, 10*time.Second, "first chunk", func() bool { return ctx.Err() != nil })
	close(stopped)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := b.read("big.bin"); err == nil {
		t.Fatal("promoted before completion")
	}
	// After restart the queued work and the verified prefix are reused.
	before := a.chunkReqs.Load()
	r2 := &Replicator{Creds: b.creds, Snapshots: snap, Shares: b.shares, Inventory: staticIndex{b.ix}, StatePath: state,
		PollInterval: 50 * time.Millisecond, MinFree: 1}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go r2.Run(ctx2)
	waitContent(t, b, "big.bin", data)
	if n := a.chunkReqs.Load() - before; n != 2 {
		t.Errorf("restart fetched %d chunks, want 2", n)
	}
	if r2.Stats().ResumedBytes != int64(chunk) {
		t.Errorf("resumed %d", r2.Stats().ResumedBytes)
	}
}

func TestStaleStagingSwept(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, StagingDir), 0o700)
	keep, drop := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, n := range []string{keep + ".part", drop + ".part", drop + ".manifest"} {
		p := filepath.Join(root, StagingDir, n)
		os.WriteFile(p, []byte("x"), 0o600)
		old := time.Now().Add(-48 * time.Hour)
		os.Chtimes(p, old, old)
	}
	sweepStaging(root, map[string]bool{"sha256:" + keep: true}, stagingMaxAge, time.Now())
	ents, _ := os.ReadDir(filepath.Join(root, StagingDir))
	if len(ents) != 1 || ents[0].Name() != keep+".part" {
		t.Fatalf("after sweep: %v", ents)
	}
}

func TestStateInventoryApply(t *testing.T) {
	st, err := openState(filepath.Join(t.TempDir(), StateFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	share, peer := apiv1.NewID(apiv1.PrefixShare), apiv1.NewID(apiv1.PrefixNode)
	h := "sha256:" + strings.Repeat("0", 64)
	doc := func(full bool, gen, base uint64, entries string) string {
		b := `{"schema":"meridian.inventory/v1","node_id":"` + peer + `","share_id":"` + share + `","generation":` + itoa(gen)
		if full {
			b += `,"full":true`
		} else {
			b += `,"full":false,"base_generation":` + itoa(base)
		}
		return b + `,"scanned_at":"2026-01-01T00:00:00Z","entries":[` + entries + `]}`
	}
	f := `{"path":"a","kind":"file","size":1,"mode":420,"mtime":"2026-01-01T00:00:00Z","hash":"` + h + `","seq":1}`
	ctx := context.Background()
	if g, n, err := st.applyInventory(ctx, strings.NewReader(doc(true, 3, 0, f)), share, peer, 0, time.Now()); err != nil || g != 3 || n != 1 {
		t.Fatal(g, n, err)
	}
	// A delta must continue from the held generation.
	if _, _, err := st.applyInventory(ctx, strings.NewReader(doc(false, 5, 4, "")), share, peer, 3, time.Now()); err == nil {
		t.Fatal("delta with wrong base applied")
	}
	tomb := `{"path":"a","kind":"file","deleted":true,"seq":2}`
	if _, _, err := st.applyInventory(ctx, strings.NewReader(doc(false, 4, 3, tomb)), share, peer, 3, time.Now()); err != nil {
		t.Fatal(err)
	}
	if vs, _ := st.versions(ctx, share, "a"); len(vs) != 0 {
		t.Fatalf("tombstone kept version: %v", vs)
	}
	// Truncated, foreign and invalid documents change nothing.
	for _, bad := range []string{
		doc(true, 6, 0, f)[:60],
		strings.Replace(doc(true, 6, 0, f), peer, apiv1.NewID(apiv1.PrefixNode), 1),
		strings.Replace(doc(true, 6, 0, f), `"path":"a"`, `"path":"../a"`, 1),
	} {
		if _, _, err := st.applyInventory(ctx, strings.NewReader(bad), share, peer, 4, time.Now()); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if g, _ := st.generation(ctx, share, peer); g != 4 {
		t.Fatalf("generation %d", g)
	}
}

func itoa(v uint64) string { return strconv.FormatUint(v, 10) }

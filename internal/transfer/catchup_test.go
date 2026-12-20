package transfer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// Inventories count the intermediate versions they skip: every change a
// peer recorded after the sequence held here, minus the paths listed.
func TestStateSkippedVersions(t *testing.T) {
	st, err := openState(filepath.Join(t.TempDir(), StateFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	ctx := context.Background()
	share, peer := apiv1.NewID(apiv1.PrefixShare), apiv1.NewID(apiv1.PrefixNode)
	h := "sha256:" + strings.Repeat("0", 64)
	entry := func(p string, seq uint64) string {
		return `{"path":"` + p + `","kind":"file","size":1,"mode":420,"mtime":"2026-01-01T00:00:00Z","hash":"` + h + `","seq":` + itoa(seq) + `}`
	}
	doc := func(full bool, gen, base, seq uint64, entries ...string) string {
		b := `{"schema":"eridian.inventory/v1","node_id":"` + peer + `","share_id":"` + share + `","generation":` + itoa(gen)
		if full {
			b += `,"full":true`
		} else {
			b += `,"full":false,"base_generation":` + itoa(base)
		}
		if seq > 0 {
			b += `,"seq":` + itoa(seq)
		}
		return b + `,"scanned_at":"2026-01-01T00:00:00Z","entries":[` + strings.Join(entries, ",") + `]}`
	}
	sources := func() ([]apiv1.CatchupSource, int64) {
		t.Helper()
		s, k, err := st.catchupSources(ctx, share)
		if err != nil {
			t.Fatal(err)
		}
		return s, k
	}
	// The first (full) sync counts nothing: there is no earlier sequence.
	if _, _, err := st.applyInventory(ctx, strings.NewReader(doc(true, 2, 0, 3, entry("a", 3), entry("b", 2))), share, peer, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s, k := sources(); len(s) != 1 || s[0].NodeID != peer || s[0].Seq != 3 || k != 0 || s[0].SyncedAt == nil {
		t.Fatalf("after full: %+v skipped %d", s, k)
	}
	// Offline meanwhile: "a" changed four times, "b" once (changes 4..8);
	// the delta lists only the latest of each, so 3 versions are skipped.
	if _, _, err := st.applyInventory(ctx, strings.NewReader(doc(false, 3, 2, 8, entry("a", 8), entry("b", 6))), share, peer, 2, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s, k := sources(); s[0].Seq != 8 || k != 3 {
		t.Fatalf("after delta: %+v skipped %d", s, k)
	}
	// An older peer without a document sequence: the entries' highest
	// sequence counts; skipped versions accumulate.
	if _, _, err := st.applyInventory(ctx, strings.NewReader(doc(false, 4, 3, 0, entry("a", 11))), share, peer, 3, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s, k := sources(); s[0].Seq != 11 || k != 5 {
		t.Fatalf("after legacy delta: %+v skipped %d", s, k)
	}
	// A full resync without tombstones cannot tell deletions from skipped
	// versions: nothing is counted.
	if _, _, err := st.applyInventory(ctx, strings.NewReader(doc(true, 9, 0, 20, entry("a", 11))), share, peer, 4, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s, k := sources(); s[0].Seq != 20 || k != 5 {
		t.Fatalf("after full resync: %+v skipped %d", s, k)
	}
}

func TestProgressBook(t *testing.T) {
	var b progressBook
	share := apiv1.NewID(apiv1.PrefixShare)
	b.start(share, apiv1.CatchupTransfer{Path: "x", Size: 10, Chunks: 2, ChunksDone: 1, ResumedChunks: 1, BytesDone: 5, StartedAt: time.Now()})
	b.chunk(share, "x", "node_peer", 5)
	b.chunk(share, "x", "", 5) // never past the end
	l := b.list(share)
	if len(l) != 1 || l[0].ChunksDone != 2 || l[0].BytesDone != 10 || l[0].From != "node_peer" || b.active() != 1 {
		t.Fatalf("%+v", l)
	}
	if len(b.list(apiv1.NewID(apiv1.PrefixShare))) != 0 {
		t.Fatal("other share listed")
	}
	b.end(share, "x")
	if b.active() != 0 {
		t.Fatal("not ended")
	}
	var nb *progressBook // receivers without a book
	nb.start(share, apiv1.CatchupTransfer{Path: "x"})
	nb.chunk(share, "x", "", 1)
	nb.end(share, "x")
}

// Heartbeats are asked for while transfers run (paced) and once when a
// burst of transfers ended, even one too short to be seen running.
func TestCatchupNudges(t *testing.T) {
	nudges := 0
	r := &Replicator{Nudge: func() { nudges++ }}
	r.init()
	now := time.Now()
	if r.catchupSettled() {
		t.Fatal("settled without transfers")
	}
	r.maybeNudge(now)
	if nudges != 0 {
		t.Fatal("nudged while idle")
	}
	r.mu.Lock()
	r.finished = true // a small file came and went between steps
	r.active = 1      // ...while another still runs
	r.mu.Unlock()
	if r.catchupSettled() {
		t.Fatal("settled while a transfer runs")
	}
	r.mu.Lock()
	r.active = 0
	r.mu.Unlock()
	if !r.catchupSettled() || r.catchupSettled() {
		t.Fatal("settle must be reported exactly once")
	}
	r.maybeNudge(now)
	r.maybeNudge(now)
	if nudges != 1 {
		t.Fatalf("%d nudges after settling, want 1", nudges)
	}
	share := apiv1.NewID(apiv1.PrefixShare)
	r.progress.start(share, apiv1.CatchupTransfer{Path: "big", Chunks: 4, StartedAt: now})
	r.maybeNudge(now.Add(catchupNudge))
	r.maybeNudge(now.Add(catchupNudge + time.Second)) // paced
	r.maybeNudge(now.Add(2 * catchupNudge))
	if nudges != 3 {
		t.Fatalf("%d nudges while running, want 3", nudges)
	}
}

func touchLater(t *testing.T, n *node, rel string, d time.Duration) {
	t.Helper()
	at := time.Now().Add(d)
	if err := os.Chtimes(filepath.Join(n.root, rel), at, at); err != nil {
		t.Fatal(err)
	}
}

// autoscan rescans n's share until the test ends.
func autoscan(t *testing.T, n *node) {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				_, _ = n.sc.Scan(context.Background())
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
}

// A receiver that was disconnected while the source kept editing catches
// up chunk by chunk on reconnect: the chunk staged before a cut is kept
// and resumed, intermediate versions are skipped (only the current one
// is fetched), and its catch-up report says so at every stage. A second
// receiver stays connected throughout. Isolated three-node fixture on
// loopback TLS.
func TestCatchupDisconnectReconnect(t *testing.T) {
	ctx := context.Background()
	ca := newCA(t)
	share := apiv1.NewID(apiv1.PrefixShare)
	a, b, c := newNode(t, ca, share), newNode(t, ca, share), newNode(t, ca, share)
	a.serve()
	a.shares.set(nodeShare(share, apiv1.ShareReadWrite, a.root, b.peer(apiv1.ShareReceiveOnly), c.peer(apiv1.ShareReceiveOnly)))
	b.shares.set(nodeShare(share, apiv1.ShareReceiveOnly, b.root, a.peer(apiv1.ShareReadWrite)))
	c.shares.set(nodeShare(share, apiv1.ShareReceiveOnly, c.root, a.peer(apiv1.ShareReadWrite)))
	a.write("notes.txt", []byte("v1"))
	a.scan()
	b.scan()
	c.scan()
	bsh, _, _ := b.shares.Share(share)
	csh, _, _ := c.shares.Share(share)
	rc := runReplicator(t, c, csh) // stays connected
	// The receivers' scanners keep running, as on a real agent: a
	// promoted version must be indexed before the next one replaces it.
	autoscan(t, b)
	autoscan(t, c)

	state := filepath.Join(t.TempDir(), StateFile)
	snap := &fakeSnap{s: apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: b.id, Revision: 1,
		Node: apiv1.NodeIdentity{ID: b.id, Membership: apiv1.MembershipApproved}, Shares: []apiv1.NodeShare{bsh}}}
	start := func(hook func(string, int) error) (*Replicator, context.CancelFunc, chan error) {
		r := &Replicator{Creds: b.creds, Snapshots: snap, Shares: b.shares, Inventory: staticIndex{b.ix}, StatePath: state,
			PollInterval: 50 * time.Millisecond, MinFree: 1, afterChunk: hook}
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- r.Run(rctx) }()
		<-r.Ready()
		return r, cancel, done
	}
	figures := func(r *Replicator) *apiv1.ShareCatchup {
		t.Helper()
		self := apiv1.NodeIdentity{ID: b.id, Membership: apiv1.MembershipApproved}
		cu, err := r.catchup(ctx, b.ix, bsh, sharePlan(self, bsh), b.id, b.root)
		if err != nil {
			t.Fatal(err)
		}
		return r.liveCatchup(share, cu)
	}
	seqOf := func(n *node) uint64 {
		ss, err := n.ix.Share(ctx, share)
		if err != nil {
			t.Fatal(err)
		}
		return ss.Seq
	}

	// 1. Connected: b takes the first version and is caught up.
	r1, stop1, done1 := start(nil)
	waitContent(t, b, "notes.txt", []byte("v1"))
	waitFor(t, 5*time.Second, "b drained", func() bool { n, err := r1.Pending(ctx, share); return err == nil && n == 0 })
	if f := figures(r1); f.Files != 0 || f.Bytes != 0 || f.SkippedVersions != 0 || len(f.Sources) != 1 || f.Sources[0].Seq != seqOf(a) {
		t.Fatalf("caught up: %+v (source seq %d)", f, seqOf(a))
	}
	// The heartbeat report carries the figures (refreshed every
	// statsInterval; the first pass runs at once).
	waitFor(t, 5*time.Second, "report", func() bool {
		rep := r1.Reports(func() []apiv1.ShareReport { return []apiv1.ShareReport{{ShareID: share, State: apiv1.MemberActive}} })()
		return len(rep) == 1 && rep[0].Catchup != nil
	})

	// 2. Disconnected: the source edits notes.txt three more times and
	// adds a three-chunk file.
	stop1()
	if err := <-done1; err != nil {
		t.Fatal(err)
	}
	for i, v := range []string{"v22", "v333", "v4444"} {
		a.write("notes.txt", []byte(v))
		touchLater(t, a, "notes.txt", time.Duration(i+1)*time.Minute)
		a.scan()
	}
	data := bigData()
	a.write("video.bin", data)
	a.scan()
	waitContent(t, c, "video.bin", data) // the connected receiver follows
	waitContent(t, c, "notes.txt", []byte("v4444"))

	// 3. Reconnect, cut after the first chunk of video.bin.
	cut := make(chan struct{})
	r2, stop2, done2 := start(func(p string, i int) error {
		if p == "video.bin" && i == 0 {
			close(cut)
			return context.Canceled // the connection drops mid-file
		}
		return nil
	})
	<-cut
	waitFor(t, 5*time.Second, "cut recorded", func() bool {
		for _, x := range r2.progress.list(share) {
			if x.Path == "video.bin" {
				return false
			}
		}
		return true
	})
	f := figures(r2)
	stop2()
	if err := <-done2; err != nil {
		t.Fatal(err)
	}
	if f.SkippedVersions != 2 {
		t.Errorf("skipped %d intermediate versions, want 2 (v22, v333)", f.SkippedVersions)
	}
	if f.StagedFiles != 1 || f.StagedChunks != 1 || f.StagedBytes != int64(chunk) {
		t.Errorf("staged after cut: %+v", f)
	}
	var top *apiv1.CatchupFile
	for i := range f.Top {
		if f.Top[i].Path == "video.bin" {
			top = &f.Top[i]
		}
	}
	if top == nil || top.Chunks != 2 || top.StagedChunks != 1 || top.Bytes != int64(len(data)-chunk) || top.Size != int64(len(data)) {
		t.Fatalf("video.bin remaining: %+v", f.Top)
	}
	if f.ReceivedChunks < 1 {
		t.Errorf("received chunks %d", f.ReceivedChunks)
	}

	// 4. Reconnect again: the staged chunk is resumed, not refetched; the
	// transfer shows its progress while it runs.
	before := a.chunkReqs.Load()
	hold, release := make(chan struct{}), make(chan struct{})
	r3, stop3, done3 := start(func(p string, i int) error {
		if p == "video.bin" && i == 1 {
			close(hold)
			<-release
		}
		return nil
	})
	defer func() {
		stop3()
		<-done3
	}()
	<-hold
	live := figures(r3)
	var xfer *apiv1.CatchupTransfer
	for i := range live.Active {
		if live.Active[i].Path == "video.bin" {
			xfer = &live.Active[i]
		}
	}
	if xfer == nil || xfer.Chunks != 3 || xfer.ResumedChunks != 1 || xfer.ChunksDone != 2 || xfer.From != a.id || xfer.BytesDone != 2*int64(chunk) {
		t.Fatalf("in progress: %+v", live.Active)
	}
	if live.ResumedChunks != 1 {
		t.Errorf("resumed chunks %d", live.ResumedChunks)
	}
	close(release)
	waitContent(t, b, "video.bin", data)
	waitContent(t, b, "notes.txt", []byte("v4444"))
	if n := a.chunkReqs.Load() - before; n != 2 {
		t.Errorf("reconnect fetched %d chunks, want 2 (one was staged)", n)
	}
	// A path promoted before the scanner indexed it waits for the index
	// (local_changed, retried after 10s), so draining can take a while.
	waitFor(t, 30*time.Second, "b drained", func() bool { n, err := r3.Pending(ctx, share); return err == nil && n == 0 })
	end := figures(r3)
	if end.Files != 0 || end.Bytes != 0 || end.StagedFiles != 0 || len(end.Active) != 0 || end.SkippedVersions != 2 ||
		end.Sources[0].Seq != seqOf(a) {
		t.Fatalf("after catch-up: %+v", end)
	}
	// The connected receiver ends caught up too.
	self := apiv1.NodeIdentity{ID: c.id, Membership: apiv1.MembershipApproved}
	waitFor(t, 5*time.Second, "c drained", func() bool { n, err := rc.Pending(ctx, share); return err == nil && n == 0 })
	if cf, err := rc.catchup(ctx, c.ix, csh, sharePlan(self, csh), c.id, c.root); err != nil || cf.Files != 0 {
		t.Fatalf("c: %+v %v", cf, err)
	}
}

package shares

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/inventory"
)

type fakeSnaps struct {
	mu      sync.Mutex
	snap    apiv1.ClusterSnapshot
	ok      bool
	changed chan struct{}
}

func (f *fakeSnaps) Snapshot() (apiv1.ClusterSnapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap, f.ok
}

func (f *fakeSnaps) Changed() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changed == nil {
		f.changed = make(chan struct{})
	}
	return f.changed
}

func (f *fakeSnaps) set(shares ...apiv1.NodeShare) {
	f.mu.Lock()
	f.ok = true
	f.snap.Node.Membership = apiv1.MembershipApproved
	f.snap.Shares = shares
	if f.changed != nil {
		close(f.changed)
	}
	f.changed = make(chan struct{})
	f.mu.Unlock()
}

func nodeShare(id string, role apiv1.ShareRole, path string, rev uint64) apiv1.NodeShare {
	return apiv1.NodeShare{ShareID: id, Name: "s" + id[len(id)-4:], Role: role, Path: path, Policy: apiv1.DefaultSharePolicy(),
		ShareRevision: 1, MemberRevision: rev}
}

func reportMap(n *Node) map[string]apiv1.ShareReport {
	out := map[string]apiv1.ShareReport{}
	for _, r := range n.Reports() {
		out[r.ShareID] = r
	}
	return out
}

func rootIDs(n *Node) []string {
	var ids []string
	for _, r := range n.Roots() {
		ids = append(ids, r.ShareID)
	}
	return ids
}

func TestNodeValidatesFolders(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("paths below are Linux paths")
	}
	base := t.TempDir()
	data := filepath.Join(base, "meridian")
	os.MkdirAll(data, 0o700)
	ok := filepath.Join(base, "web")
	os.MkdirAll(ok, 0o755)
	os.WriteFile(filepath.Join(base, "file"), []byte("x"), 0o644)
	os.Symlink(ok, filepath.Join(base, "alias"))
	staticDir := filepath.Join(base, "static")
	os.MkdirAll(staticDir, 0o755)

	ids := make([]string, 12)
	for i := range ids {
		ids[i] = apiv1.NewID(apiv1.PrefixShare)
	}
	slices.Sort(ids) // without prior acceptance, overlaps resolve in share ID order
	static := []inventory.Root{{ShareID: ids[9], Path: staticDir}}
	snaps := &fakeSnaps{}
	nudges := 0
	n := &Node{DataDir: data, Static: static, Snapshots: snaps, Nudge: func() { nudges++ }}

	web := nodeShare(ids[0], apiv1.ShareReadWrite, ok, 1)
	web.Policy.Exclusions = []string{"*.tmp"}
	created := nodeShare(ids[1], apiv1.ShareReceiveOnly, filepath.Join(base, "new"), 1)
	sendMissing := nodeShare(ids[2], apiv1.ShareSendOnly, filepath.Join(base, "missing"), 1)
	deep := nodeShare(ids[3], apiv1.ShareReceiveOnly, filepath.Join(base, "no", "parent"), 1)
	notDir := nodeShare(ids[4], apiv1.ShareSendOnly, filepath.Join(base, "file"), 1)
	inData := nodeShare(ids[5], apiv1.ShareReadWrite, filepath.Join(data, "x"), 1)
	alias := nodeShare(ids[6], apiv1.ShareReadWrite, filepath.Join(base, "alias", "img"), 1) // inside web via symlink
	os.MkdirAll(filepath.Join(ok, "img"), 0o755)
	inStatic := nodeShare(ids[7], apiv1.ShareSendOnly, staticDir, 1)
	paused := nodeShare(ids[8], apiv1.ShareSendOnly, filepath.Join(base, "static2"), 1)
	os.MkdirAll(paused.Path, 0o755)
	paused.Paused = true
	dupStatic := nodeShare(ids[9], apiv1.ShareSendOnly, filepath.Join(base, "elsewhere"), 1)
	os.MkdirAll(dupStatic.Path, 0o755)
	snaps.set(web, created, sendMissing, deep, notDir, inData, alias, inStatic, paused, dupStatic)

	n.Evaluate()
	rep := reportMap(n)
	want := map[string]apiv1.MemberState{
		ids[0]: apiv1.MemberActive, ids[1]: apiv1.MemberActive, ids[2]: apiv1.MemberRejected, ids[3]: apiv1.MemberRejected,
		ids[4]: apiv1.MemberRejected, ids[5]: apiv1.MemberRejected, ids[6]: apiv1.MemberRejected, ids[7]: apiv1.MemberRejected,
		ids[8]: apiv1.MemberPaused, ids[9]: apiv1.MemberRejected,
	}
	for id, st := range want {
		if rep[id].State != st || rep[id].MemberRevision != 1 {
			t.Errorf("%s: %+v, want %s", id, rep[id], st)
		}
	}
	for id, frag := range map[string]string{ids[2]: "does not exist", ids[3]: "does not exist", ids[4]: "not a folder",
		ids[5]: "data directory", ids[6]: "share " + ids[0], ids[7]: "agent.roots", ids[9]: "statically"} {
		if !strings.Contains(rep[id].Message, frag) {
			t.Errorf("%s message %q lacks %q", id, rep[id].Message, frag)
		}
	}
	if fi, err := os.Stat(created.Path); err != nil || !fi.IsDir() {
		t.Errorf("receive-only folder not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "no")); err == nil {
		t.Error("missing parents must never be created")
	}
	if _, err := os.Stat(sendMissing.Path); err == nil {
		t.Error("send-only folder must not be created")
	}
	// Probe files never stay behind.
	if ents, _ := os.ReadDir(ok); len(ents) != 1 {
		t.Errorf("web folder has %d entries", len(ents))
	}
	roots := n.Roots()
	gotIDs := rootIDs(n)
	if len(roots) != 4 || !containsAll(gotIDs, ids[0], ids[1], ids[8], ids[9]) {
		t.Fatalf("roots %v", gotIDs)
	}
	for _, r := range roots {
		if r.ShareID == ids[0] && (len(r.Exclusions) != 1 || r.Exclusions[0] != "*.tmp") {
			t.Errorf("exclusions not passed: %+v", r)
		}
		if r.ShareID == ids[9] && r.Path != staticDir {
			t.Errorf("static root replaced: %+v", r)
		}
	}
	if nudges != 1 {
		t.Errorf("nudges %d", nudges)
	}
	if !n.TransfersAllowed(ids[0], time.Now()) || n.TransfersAllowed(ids[8], time.Now()) || n.TransfersAllowed(ids[2], time.Now()) {
		t.Error("TransfersAllowed")
	}
	if h := n.Probe(context.Background()); h.Status != apiv1.StatusDegraded {
		t.Errorf("probe: %+v", h)
	}

	// No change: no nudge, roots channel stays open.
	ch := n.RootsChanged()
	n.Evaluate()
	select {
	case <-ch:
		t.Error("roots changed without a change")
	default:
	}
	if nudges != 1 {
		t.Errorf("nudged without a change")
	}

	// The accepted folder disappears (unmounted): kept as unavailable so
	// its index survives. Removing a membership drops its root, never files.
	os.Rename(ok, ok+".away")
	snaps.set(web, created)
	n.Evaluate()
	rep = reportMap(n)
	if rep[ids[0]].State != apiv1.MemberUnavailable || rep[ids[1]].State != apiv1.MemberActive || len(rep) != 2 {
		t.Fatalf("after unmount: %+v", rep)
	}
	select {
	case <-ch:
	default:
		t.Error("roots change not signalled")
	}
	if got := rootIDs(n); !containsAll(got, ids[0], ids[1], ids[9]) || len(got) != 3 {
		t.Fatalf("roots %v", got)
	}
	os.Rename(ok+".away", ok)
	n.Evaluate()
	if reportMap(n)[ids[0]].State != apiv1.MemberActive {
		t.Fatal("folder back: not active")
	}
	snaps.set(created)
	n.Evaluate()
	if got := rootIDs(n); len(got) != 2 || containsAll(got, ids[0]) {
		t.Fatalf("removed membership still a root: %v", got)
	}
	if _, err := os.Stat(ok); err != nil {
		t.Fatal("removing a membership deleted the folder")
	}
	// A never-accepted inaccessible folder stays rejected (not unavailable).
	snaps.set(created, nodeShare(ids[10], apiv1.ShareSendOnly, filepath.Join(base, "nope"), 3))
	n.Evaluate()
	if r := reportMap(n)[ids[10]]; r.State != apiv1.MemberRejected || r.MemberRevision != 3 {
		t.Fatalf("new missing: %+v", r)
	}
}

func TestNodeUnwritableFolder(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("needs a non-root Linux user for permission checks")
	}
	dir := filepath.Join(t.TempDir(), "ro")
	os.MkdirAll(dir, 0o555)
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	id := apiv1.NewID(apiv1.PrefixShare)
	snaps := &fakeSnaps{}
	n := &Node{Snapshots: snaps}
	snaps.set(nodeShare(id, apiv1.ShareReceiveOnly, dir, 1))
	n.Evaluate()
	if r := reportMap(n)[id]; r.State != apiv1.MemberRejected || !strings.Contains(r.Message, "not writable") {
		t.Fatalf("receive into read-only folder: %+v", r)
	}
	// Sending from a read-only folder is fine.
	snaps.set(nodeShare(id, apiv1.ShareSendOnly, dir, 2))
	n.Evaluate()
	if r := reportMap(n)[id]; r.State != apiv1.MemberActive {
		t.Fatalf("send from read-only folder: %+v", r)
	}
}

func TestNodeKeepsAcceptedFolderOnConflict(t *testing.T) {
	base := t.TempDir()
	a := filepath.Join(base, "a")
	os.MkdirAll(filepath.Join(a, "b"), 0o755)
	idA, idB := "share_zzzzzzzzzzzzzzzzzzzzzzzzzw", apiv1.NewID(apiv1.PrefixShare) // A sorts last
	if apiv1.ValidateID(idA, apiv1.PrefixShare) != nil {
		t.Fatal("fixture id")
	}
	snaps := &fakeSnaps{}
	n := &Node{Snapshots: snaps}
	sa := nodeShare(idA, apiv1.ShareSendOnly, a, 1)
	if runtime.GOOS == "windows" {
		sa.Path = filepath.Clean(a)
	}
	snaps.set(sa)
	n.Evaluate()
	// B (sorting first) arrives nested in A: A was accepted first and wins.
	snaps.set(sa, nodeShare(idB, apiv1.ShareSendOnly, filepath.Join(a, "b"), 1))
	n.Evaluate()
	rep := reportMap(n)
	if rep[idA].State != apiv1.MemberActive || rep[idB].State != apiv1.MemberRejected {
		t.Fatalf("precedence: %+v", rep)
	}
}

// TestNodeFeedsInventory runs the inventory on the node's roots: an
// accepted membership is indexed with its exclusions, a removed one is
// dropped from the index while its files stay.
func TestNodeFeedsInventory(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "web")
	os.MkdirAll(filepath.Join(dir, "cache"), 0o755)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("hi"), 0o644)
	os.WriteFile(filepath.Join(dir, "x.tmp"), []byte("tmp"), 0o644)
	os.WriteFile(filepath.Join(dir, "cache", "c"), []byte("c"), 0o644)
	id := apiv1.NewID(apiv1.PrefixShare)
	snaps := &fakeSnaps{}
	n := &Node{DataDir: filepath.Join(base, "data"), Snapshots: snaps}
	inv := &inventory.Service{IndexPath: filepath.Join(base, "data", "inventory.db"), Source: n, Interval: time.Hour}
	os.MkdirAll(filepath.Join(base, "data"), 0o700)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- inv.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	<-inv.Ready()
	ix := inv.Index()
	node := apiv1.NewID(apiv1.PrefixNode)
	paths := func() map[string]bool {
		got, err := ix.Inventory(ctx, node, id, 0)
		if err != nil {
			return nil
		}
		m := map[string]bool{}
		for _, e := range got.Entries {
			m[e.Path] = true
		}
		return m
	}
	sh := nodeShare(id, apiv1.ShareReadWrite, dir, 1)
	sh.Policy.Exclusions = []string{"*.tmp", "cache/"}
	snaps.set(sh)
	n.Evaluate()
	waitUntil(t, "indexed with exclusions", func() bool {
		p := paths()
		return p["index.html"] && !p["x.tmp"] && !p["cache"] && !p["cache/c"] && len(p) == 1
	})
	// Dropping the exclusion re-indexes in full.
	sh.Policy.Exclusions = nil
	snaps.set(sh)
	n.Evaluate()
	waitUntil(t, "exclusion removed", func() bool { p := paths(); return p["x.tmp"] && p["cache/c"] })
	snaps.set()
	n.Evaluate()
	waitUntil(t, "membership removed from index", func() bool {
		shares, err := ix.Shares(ctx)
		if err != nil {
			return false
		}
		for _, s := range shares {
			if s.ShareID == id && s.Root != "" {
				return false
			}
		}
		return true
	})
	if _, err := os.Stat(filepath.Join(dir, "index.html")); err != nil {
		t.Fatal("files deleted with the membership")
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func containsAll(have []string, want ...string) bool {
	for _, w := range want {
		found := false
		for _, h := range have {
			found = found || h == w
		}
		if !found {
			return false
		}
	}
	return true
}

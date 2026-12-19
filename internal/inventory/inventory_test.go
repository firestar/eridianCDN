package inventory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

const (
	testNode  = "node_04000000000000000000000004"
	testShare = "share_0g00000000000000000000000g"
)

type fixture struct {
	t    *testing.T
	ctx  context.Context
	dir  string // test temp dir
	root string // share root
	ix   *Index
	sc   *Scanner
	now  time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{t: t, ctx: context.Background(), dir: dir, root: filepath.Join(dir, "share"), now: time.Now().Add(time.Hour)}
	if err := os.MkdirAll(f.root, 0o755); err != nil {
		t.Fatal(err)
	}
	f.open()
	return f
}

func (f *fixture) open() {
	f.t.Helper()
	ix, err := Open(filepath.Join(f.dir, IndexFile))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { ix.Close() })
	f.ix = ix
	if err := ix.EnsureShare(f.ctx, testShare, f.root); err != nil {
		f.t.Fatal(err)
	}
	f.sc = f.scanner(Options{})
}

func (f *fixture) scanner(opt Options) *Scanner {
	f.t.Helper()
	if opt.Now == nil {
		opt.Now = func() time.Time { return f.now } // past every settle window
	}
	sc, err := NewScanner(f.ix, testShare, f.root, opt)
	if err != nil {
		f.t.Fatal(err)
	}
	return sc
}

func (f *fixture) write(rel, content string) {
	f.t.Helper()
	p := filepath.Join(f.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) scan() Stats {
	f.t.Helper()
	st, err := f.sc.Scan(f.ctx)
	if err != nil {
		f.t.Fatalf("scan: %v", err)
	}
	return st
}

func (f *fixture) inv(base uint64) *apiv1.Inventory {
	f.t.Helper()
	inv, err := f.ix.Inventory(f.ctx, testNode, testShare, base)
	if err != nil {
		f.t.Fatalf("inventory(base=%d): %v", base, err)
	}
	if err := inv.Validate(); err != nil {
		f.t.Fatalf("inventory(base=%d) invalid: %v", base, err)
	}
	return inv
}

func entries(inv *apiv1.Inventory) map[string]apiv1.InventoryEntry {
	m := map[string]apiv1.InventoryEntry{}
	for _, e := range inv.Entries {
		m[e.Path] = e
	}
	return m
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(h[:])
}

func TestFullScanAndStableHashes(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "alpha")
	f.write("dir/b.txt", "bravo")
	f.write("dir/sub/c.txt", "charlie")
	f.write("empty.bin", "")
	st := f.scan()
	if st.Hashed != 4 || st.Generation == 0 {
		t.Fatalf("stats = %+v", st)
	}
	inv := f.inv(0)
	if !inv.Full || inv.Generation != st.Generation || inv.NodeID != testNode {
		t.Fatalf("header = %+v", inv)
	}
	got := entries(inv)
	want := map[string]string{"a.txt": "alpha", "dir/b.txt": "bravo", "dir/sub/c.txt": "charlie", "empty.bin": ""}
	for p, c := range want {
		if got[p].Hash != sha(c) || got[p].Size != int64(len(c)) || got[p].Kind != apiv1.KindFile {
			t.Errorf("%s = %+v", p, got[p])
		}
	}
	if got["dir"].Kind != apiv1.KindDir || got["dir/sub"].Kind != apiv1.KindDir || len(got) != 6 {
		t.Errorf("entries = %v", got)
	}
	if !slices.IsSortedFunc(inv.Entries, func(a, b apiv1.InventoryEntry) int { return cmpStr(a.Path, b.Path) }) {
		t.Error("entries not sorted by path")
	}
	seqs := map[uint64]bool{}
	for _, e := range inv.Entries {
		if seqs[e.Seq] {
			t.Errorf("duplicate seq %d", e.Seq)
		}
		seqs[e.Seq] = true
	}

	// Rescan with no changes: nothing re-read, generation stable.
	st2 := f.scan()
	if st2.Hashed != 0 || st2.Changes != 0 || st2.Generation != st.Generation {
		t.Fatalf("rescan stats = %+v (first %+v)", st2, st)
	}
	if _, err := f.ix.Inventory(f.ctx, testNode, testShare, st.Generation); !errors.Is(err, ErrUpToDate) {
		t.Fatalf("delta at current generation: %v", err)
	}

	// Restart: reopen the index file; same generation and hashes, no rehash.
	f.ix.Close()
	f.open()
	st3 := f.scan()
	if st3.Hashed != 0 || st3.Changes != 0 || st3.Generation != st.Generation {
		t.Fatalf("after restart stats = %+v", st3)
	}
	again := f.inv(0)
	a, _ := json.Marshal(inv.Entries)
	b, _ := json.Marshal(again.Entries)
	if !bytes.Equal(a, b) {
		t.Fatalf("entries changed across restart:\n%s\n%s", a, b)
	}
}

func cmpStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func TestModifyDeleteAndDelta(t *testing.T) {
	f := newFixture(t)
	f.write("keep.txt", "same")
	f.write("edit.txt", "v1")
	f.write("gone/x.txt", "x")
	f.write("gone/deep/y.txt", "y")
	g1 := f.scan().Generation

	f.write("edit.txt", "version two")
	if err := os.RemoveAll(filepath.Join(f.root, "gone")); err != nil {
		t.Fatal(err)
	}
	st := f.scan()
	if st.Hashed != 1 || st.Generation <= g1 {
		t.Fatalf("stats = %+v", st)
	}
	d := f.inv(g1)
	if d.Full || d.BaseGeneration != g1 {
		t.Fatalf("delta header = %+v", d)
	}
	got := entries(d)
	if got["edit.txt"].Hash != sha("version two") || got["edit.txt"].Deleted {
		t.Errorf("edit.txt = %+v", got["edit.txt"])
	}
	for _, p := range []string{"gone", "gone/x.txt", "gone/deep", "gone/deep/y.txt"} {
		if !got[p].Deleted {
			t.Errorf("%s should be a tombstone: %+v", p, got[p])
		}
	}
	if _, ok := got["keep.txt"]; ok {
		t.Error("unchanged file in delta")
	}
	if full := entries(f.inv(0)); len(full) != 2 {
		t.Errorf("full after delete = %v", full)
	}

	// Mode-only change is a visible change without rehash.
	if runtime.GOOS != "windows" {
		g2 := st.Generation
		os.Chmod(filepath.Join(f.root, "keep.txt"), 0o600)
		st = f.scan()
		e := entries(f.inv(g2))["keep.txt"]
		if e.Mode != 0o600 || e.Hash != sha("same") {
			t.Errorf("chmod delta = %+v stats %+v", e, st)
		}
	}

	// Prune tombstones: older bases now need a full inventory.
	n, err := f.ix.PruneTombstones(f.ctx, testShare, st.Generation)
	if err != nil || n != 4 {
		t.Fatalf("prune = %d, %v", n, err)
	}
	if _, err := f.ix.Inventory(f.ctx, testNode, testShare, g1); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("delta below floor: %v", err)
	}
	if _, err := f.ix.Inventory(f.ctx, testNode, testShare, st.Generation+5); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("delta ahead of current: %v", err)
	}
}

func TestRenameReusesHash(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("inode identity from lstat is Linux-only")
	}
	f := newFixture(t)
	f.write("a/big.bin", "payload")
	g1 := f.scan().Generation
	if err := os.MkdirAll(filepath.Join(f.root, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(f.root, "a", "big.bin"), filepath.Join(f.root, "b", "moved.bin")); err != nil {
		t.Fatal(err)
	}
	st := f.scan()
	if st.Hashed != 0 || st.Reused != 1 {
		t.Fatalf("rename stats = %+v", st)
	}
	got := entries(f.inv(g1))
	if !got["a/big.bin"].Deleted || got["b/moved.bin"].Hash != sha("payload") {
		t.Fatalf("rename delta = %v", got)
	}
	// Case-only rename on a case-sensitive FS: tombstone + new entry.
	os.Rename(filepath.Join(f.root, "b", "moved.bin"), filepath.Join(f.root, "b", "MOVED.bin"))
	st = f.scan()
	got = entries(f.inv(0))
	if _, ok := got["b/moved.bin"]; ok || got["b/MOVED.bin"].Hash != sha("payload") || st.Hashed != 0 {
		t.Fatalf("case rename = %v %+v", got, st)
	}
}

func TestPlatformPathRules(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("names under test cannot be created on Windows")
	}
	f := newFixture(t)
	f.write("ok.txt", "ok")
	f.write("bad:name.txt", "x")  // colon: unportable to Windows
	f.write("con.txt", "x")       // reserved device name
	f.write("trailing.", "x")     // trailing dot
	f.write("Readme.md", "lower") // case collision pair
	f.write("README.md", "upper")
	f.write("Docs/one.txt", "1") // colliding directories: loser subtree excluded
	f.write("docs/two.txt", "2")
	f.write(PartialPrefix+"incoming", "partial") // own partials ignored silently
	mustSymlink(t, "ok.txt", filepath.Join(f.root, "link.txt"))
	mustSymlink(t, "../outside", filepath.Join(f.root, "escape"))
	mustSymlink(t, filepath.Join(f.root, "Docs"), filepath.Join(f.root, "abs-in"))
	mustSymlink(t, "/etc/passwd", filepath.Join(f.root, "abs-out"))

	st := f.scan()
	got := entries(f.inv(0))
	if got["link.txt"].Kind != apiv1.KindSymlink || got["link.txt"].Target != "ok.txt" {
		t.Errorf("link.txt = %+v", got["link.txt"])
	}
	if got["abs-in"].Target != "Docs" {
		t.Errorf("abs-in = %+v", got["abs-in"])
	}
	// "README.md" < "Readme.md" byte-wise; "Docs" < "docs".
	if _, ok := got["README.md"]; !ok {
		t.Error("collision winner missing")
	}
	for _, p := range []string{"Readme.md", "docs", "docs/two.txt", "bad:name.txt", "con.txt", "trailing.", "escape", "abs-out", PartialPrefix + "incoming"} {
		if _, ok := got[p]; ok {
			t.Errorf("%s should be excluded", p)
		}
	}
	if _, ok := got["Docs/one.txt"]; !ok {
		t.Error("Docs/one.txt missing")
	}
	issues, err := f.ix.Issues(f.ctx, testShare)
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, is := range issues {
		reasons[is.Path] = is.Reason
	}
	want := map[string]string{
		"Readme.md": IssueCaseCollision, "docs": IssueCaseCollision,
		"bad:name.txt": IssueUnportableName, "con.txt": IssueUnportableName, "trailing.": IssueUnportableName,
		"escape": IssueSymlinkEscapes, "abs-out": IssueSymlinkEscapes,
	}
	for p, r := range want {
		if reasons[p] != r {
			t.Errorf("issue %s = %q, want %q (all: %v)", p, reasons[p], r, reasons)
		}
	}
	if len(issues) != len(want) || st.Issues != len(want) {
		t.Errorf("issues = %v, stats %+v", issues, st)
	}
	for _, is := range issues {
		if bytes.Contains([]byte(is.Detail), []byte(f.root)) {
			t.Errorf("issue detail leaks node path: %+v", is)
		}
	}

	// Winner stays stable when it is removed and then a new sibling shows up:
	// the remaining one takes over; fixing an issue clears it.
	os.Remove(filepath.Join(f.root, "README.md"))
	os.Remove(filepath.Join(f.root, "bad:name.txt"))
	f.scan()
	got = entries(f.inv(0))
	if got["Readme.md"].Hash != sha("lower") {
		t.Errorf("Readme.md should take over: %v", got["Readme.md"])
	}
	f.write("README.md", "upper again")
	f.scan()
	got = entries(f.inv(0))
	if _, ok := got["README.md"]; ok || got["Readme.md"].Hash != sha("lower") {
		t.Errorf("indexed sibling must keep winning: %v", got)
	}
	issues, _ = f.ix.Issues(f.ctx, testShare)
	for _, is := range issues {
		if is.Path == "bad:name.txt" {
			t.Error("stale issue kept")
		}
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestPartialWrites(t *testing.T) {
	f := newFixture(t)
	f.write("old.txt", "v1")
	f.scan()
	f.write("new.txt", "still writing")
	f.write("old.txt", "v2 partial")
	clock := time.Now()
	sc := f.scanner(Options{Settle: time.Minute, Now: func() time.Time { return clock }})
	st, err := sc.Scan(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.Pending, []string{""}) {
		t.Fatalf("pending = %v", st.Pending)
	}
	got := entries(f.inv(0))
	if _, ok := got["new.txt"]; ok || got["old.txt"].Hash != sha("v1") {
		t.Fatalf("unsettled files leaked: %v", got)
	}
	clock = clock.Add(2 * time.Minute)
	st, err = sc.ScanDirs(f.ctx, st.Pending)
	if err != nil || len(st.Pending) != 0 {
		t.Fatalf("settled rescan: %+v %v", st, err)
	}
	got = entries(f.inv(0))
	if got["new.txt"].Hash != sha("still writing") || got["old.txt"].Hash != sha("v2 partial") {
		t.Fatalf("settled files missing: %v", got)
	}
}

func TestHashRejectsChangeDuringRead(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	os.WriteFile(p, []byte("one"), 0o644)
	before, _ := os.Lstat(p)
	os.WriteFile(p, []byte("one plus more"), 0o644) // grew after the decision stat
	if _, err := hashFile(context.Background(), p, before); !errors.Is(err, errUnstable) {
		t.Fatalf("err = %v, want errUnstable", err)
	}
	now, _ := os.Lstat(p)
	h, err := hashFile(context.Background(), p, now)
	if err != nil || h != sha("one plus more") {
		t.Fatalf("hash = %s, %v", h, err)
	}
}

func TestReplaceKinds(t *testing.T) {
	f := newFixture(t)
	f.write("x/inner.txt", "i")
	f.write("y", "file")
	g1 := f.scan().Generation
	os.RemoveAll(filepath.Join(f.root, "x"))
	f.write("x", "now a file")
	os.Remove(filepath.Join(f.root, "y"))
	f.write("y/child.txt", "c")
	f.scan()
	d := entries(f.inv(g1))
	if d["x"].Kind != apiv1.KindFile || d["x"].Deleted || !d["x/inner.txt"].Deleted {
		t.Errorf("dir->file delta: %v", d)
	}
	if d["y"].Kind != apiv1.KindDir || d["y/child.txt"].Hash != sha("c") {
		t.Errorf("file->dir delta: %v", d)
	}
	if len(entries(f.inv(0))) != 3 {
		t.Errorf("full = %v", f.inv(0).Entries)
	}
}

func TestUnavailableRootChangesNothing(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "a")
	g := f.scan().Generation
	moved := f.root + ".unmounted"
	if err := os.Rename(f.root, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := f.sc.Scan(f.ctx); apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Fatalf("scan of missing root: %v", err)
	}
	if _, err := f.sc.ScanDirs(f.ctx, []string{""}); apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Fatalf("rescan of missing root: %v", err)
	}
	sh, _ := f.ix.Share(f.ctx, testShare)
	if sh.Generation != g || len(f.inv(0).Entries) != 1 {
		t.Fatalf("index changed while root unavailable: %+v", sh)
	}
	os.Rename(moved, f.root)
	if st := f.scan(); st.Changes != 0 {
		t.Fatalf("remount changes = %+v", st)
	}
}

func TestNotReadyAndRootReassignment(t *testing.T) {
	f := newFixture(t)
	if _, err := f.ix.Inventory(f.ctx, testNode, testShare, 0); apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Fatalf("before first scan: %v", err)
	}
	f.write("a.txt", "a")
	g := f.scan().Generation
	other := filepath.Join(f.dir, "other")
	os.MkdirAll(other, 0o755)
	if err := f.ix.EnsureShare(f.ctx, testShare, other); err != nil {
		t.Fatal(err)
	}
	sh, _ := f.ix.Share(f.ctx, testShare)
	if sh.Generation <= g || sh.Complete || sh.DeltaFloor != sh.Generation {
		t.Fatalf("after reassignment: %+v", sh)
	}
	if _, err := f.ix.Inventory(f.ctx, testNode, testShare, 0); apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Fatalf("after reassignment: %v", err)
	}
	if err := f.ix.RemoveShare(f.ctx, testShare); err != nil {
		t.Fatal(err)
	}
	sh2, _ := f.ix.Share(f.ctx, testShare)
	if sh2.Generation <= sh.Generation {
		t.Fatalf("generation must keep increasing: %+v", sh2)
	}
}

func TestStreamMatchesDocument(t *testing.T) {
	f := newFixture(t)
	for i := range 50 {
		f.write(filepath.ToSlash(filepath.Join("d", string(rune('a'+i%26)), "f"+string(rune('a'+i/26))+".txt")), "x")
	}
	g := f.scan().Generation
	f.write("d/a/new.txt", "n")
	f.scan()
	for _, base := range []uint64{0, g} {
		var buf bytes.Buffer
		if err := f.ix.WriteInventory(f.ctx, &buf, testNode, testShare, base); err != nil {
			t.Fatal(err)
		}
		var streamed apiv1.Inventory
		if err := apiv1.Decode(buf.Bytes(), apiv1.SchemaInventory, &streamed); err != nil {
			t.Fatalf("decode stream: %v\n%s", err, buf.String())
		}
		if err := streamed.Validate(); err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(f.inv(base))
		b, _ := json.Marshal(&streamed)
		if !bytes.Equal(a, b) {
			t.Fatalf("base %d stream differs:\n%s\n%s", base, a, b)
		}
	}
}

func TestBatchingAndChangeEvents(t *testing.T) {
	f := newFixture(t)
	for i := range 30 {
		f.write(filepath.Join("d", "f"+itoa(i)), "x")
	}
	ch, cancel := f.ix.Subscribe()
	defer cancel()
	sc := f.scanner(Options{BatchSize: 7})
	st, err := sc.Scan(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Generation < 4 {
		t.Fatalf("batches should commit separate generations, got %d", st.Generation)
	}
	var last uint64
	for len(ch) > 0 {
		c := <-ch
		if c.ShareID != testShare || c.Generation <= last {
			t.Fatalf("change events out of order: %+v after %d", c, last)
		}
		last = c.Generation
	}
	if last != st.Generation {
		t.Fatalf("last change %d, scan generation %d", last, st.Generation)
	}
	if n := len(f.inv(0).Entries); n != 31 {
		t.Fatalf("entries = %d", n)
	}
}

func TestScanDirsHints(t *testing.T) {
	f := newFixture(t)
	f.write("a/b/one.txt", "1")
	f.write("c/two.txt", "2")
	f.scan()
	f.write("a/b/new.txt", "n")
	f.write("c/unseen.txt", "u")
	f.write("a/b/fresh/deep.txt", "d")
	// Hint for a/b only; a stale hint for a vanished path climbs to an indexed dir.
	st, err := f.sc.ScanDirs(f.ctx, []string{"a/b", "a/b/nope/gone"})
	if err != nil {
		t.Fatal(err)
	}
	got := entries(f.inv(0))
	if _, ok := got["a/b/new.txt"]; !ok {
		t.Error("hinted dir not rescanned")
	}
	if _, ok := got["a/b/fresh/deep.txt"]; !ok {
		t.Error("new subdirectory not walked")
	}
	if _, ok := got["c/unseen.txt"]; ok {
		t.Error("unhinted dir rescanned")
	}
	if st.Dirs != 2 {
		t.Errorf("dirs scanned = %d", st.Dirs)
	}
}

// A directory swapped in under an existing name (blue/green deploy) must be
// walked on a hinted rescan: only its parent raises an event.
func TestScanDirsSwappedDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory identity comes from lstat inode on Unix")
	}
	f := newFixture(t)
	f.write("site/live/old.txt", "old")
	f.scan()
	staging := filepath.Join(f.dir, "staging")
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "new.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(f.root, "site", "live")
	if err := os.Rename(live, filepath.Join(f.dir, "retired")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staging, live); err != nil {
		t.Fatal(err)
	}
	// Keep the swapped-in directory's mode and mtime identical to the old one
	// so only its identity differs.
	if old, ok, _ := f.ix.Get(f.ctx, testShare, "site/live"); ok {
		ts := time.Unix(0, old.MtimeNs)
		os.Chtimes(live, ts, ts)
	}
	if _, err := f.sc.ScanDirs(f.ctx, []string{"site"}); err != nil {
		t.Fatal(err)
	}
	got := entries(f.inv(0))
	if _, ok := got["site/live/new.txt"]; !ok {
		t.Error("swapped-in directory not walked")
	}
	if _, ok := got["site/live/old.txt"]; ok {
		t.Error("stale entry from swapped-out directory kept")
	}
}

func TestHashMemoryBounded(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("writes 64 MiB")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "big")
	fh, _ := os.Create(p)
	chunk := bytes.Repeat([]byte("meridian"), 1<<17) // 1 MiB
	h := sha256.New()
	for range 64 {
		fh.Write(chunk)
		h.Write(chunk)
	}
	fh.Close()
	fi, _ := os.Lstat(p)
	hashFile(context.Background(), p, fi) // warm the buffer pool
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	got, err := hashFile(context.Background(), p, fi)
	runtime.ReadMemStats(&m1)
	if err != nil || got != "sha256:"+hex.EncodeToString(h.Sum(nil)) {
		t.Fatalf("hash = %s, %v", got, err)
	}
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 1<<20 {
		t.Fatalf("hashing 64 MiB allocated %d bytes; want < 1 MiB", alloc)
	}
}

func TestTreeMemoryBounded(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("creates 20k files")
	}
	f := newFixture(t)
	for d := range 100 {
		for i := range 200 {
			f.write(filepath.Join("d"+itoa(d), "f"+itoa(i)), itoa(d*1000+i))
		}
	}
	var m0 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	stop := make(chan struct{})
	peak := make(chan uint64)
	go func() {
		var max uint64
		var m runtime.MemStats
		tk := time.NewTicker(5 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				peak <- max
				return
			case <-tk.C:
				runtime.ReadMemStats(&m)
				if m.HeapInuse > max {
					max = m.HeapInuse
				}
			}
		}
	}()
	st := f.scan()
	close(stop)
	p := <-peak
	if st.Files != 20000 {
		t.Fatalf("files = %d", st.Files)
	}
	if growth := int64(p) - int64(m0.HeapInuse); growth > 64<<20 {
		t.Fatalf("heap grew %d MiB while indexing 20k files", growth>>20)
	}
	t.Logf("heap growth %d KiB for %d files", (int64(p)-int64(m0.HeapInuse))>>10, st.Files)
}

func itoa(i int) string { return string(appendInt(nil, i)) }

func appendInt(b []byte, i int) []byte {
	if i >= 10 {
		b = appendInt(b, i/10)
	}
	return append(b, byte('0'+i%10))
}

func TestFoldKeyAndTargets(t *testing.T) {
	for _, c := range [][2]string{{"README", "readme"}, {"Straße", "STRASSE"}, {"ǅ", "ǆ"}, {"K", "K"}} {
		eq := foldKey(c[0]) == foldKey(c[1])
		if eq != (c[0] != "Straße") { // ß has no simple fold to "SS": not equal
			t.Errorf("foldKey(%q)==foldKey(%q) = %v", c[0], c[1], eq)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	root := "/srv/share"
	for _, c := range []struct {
		link, raw, want string
		ok              bool
	}{
		{"a/l", "b", "a/b", true},
		{"a/l", "../b", "b", true},
		{"a/l", "../../b", "", false},
		{"l", "/srv/share/x/y", "x/y", true},
		{"l", "/srv/other", "", false},
		{"l", ".", "", false},
		{"a/l", "x:y", "", false},
	} {
		got, ok := symlinkTarget(root, c.link, c.raw)
		if got != c.want || ok != c.ok {
			t.Errorf("symlinkTarget(%q,%q) = %q,%v want %q,%v", c.link, c.raw, got, ok, c.want, c.ok)
		}
	}
}

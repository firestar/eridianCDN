package shares

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// startIndex runs a real inventory over the member's folder.
func (f *fileNodeFixture) startIndex(t *testing.T) {
	t.Helper()
	inv := &inventory.Service{IndexPath: filepath.Join(t.TempDir(), inventory.IndexFile), Interval: time.Hour, Source: f.n}
	f.n.Index = inv.Index
	f.snaps.mu.Lock()
	f.snaps.snap.Node.ID = apiv1.NewID(apiv1.PrefixNode)
	f.snaps.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = inv.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	for i := 0; ; i++ {
		if ix := inv.Index(); ix != nil {
			if st, err := ix.Share(ctx, f.share.ShareID); err == nil && st.Complete {
				return
			}
		}
		if i > 200 {
			t.Fatal("the initial scan did not finish")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// settle ages p past the inventory's settle window, so the first scan
// indexes it.
func settle(t *testing.T, p string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
}

func (f *fileNodeFixture) op(k apiv1.ShareFileOpKind, p string) apiv1.ShareFileOp {
	return apiv1.ShareFileOp{ID: apiv1.NewID(apiv1.PrefixShareFileOp), Kind: k, ShareID: f.share.ShareID, Path: p}
}

func (f *fileNodeFixture) read(p, content string) (string, error) {
	op := f.op(apiv1.ShareFileOpRead, p)
	op.Size, op.SHA256 = int64(len(content)), hexSHA([]byte(content))
	r, err := f.n.ReadFile(context.Background(), op)
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return string(b), err
}

// TestNodeShowsShareFiles (contract v46): a member lists and sends exactly
// the regular files its index holds; its own state, temporary files,
// excluded paths, folders, symlinks and everything outside the share are
// refused.
func TestNodeShowsShareFiles(t *testing.T) {
	f := newFileNode(t, apiv1.ShareReadWrite)
	outside := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, s string) {
		t.Helper()
		full := filepath.Join(f.folder, filepath.FromSlash(p))
		must(os.MkdirAll(filepath.Dir(full), 0o755))
		must(os.WriteFile(full, []byte(s), 0o644))
		settle(t, full)
	}
	must(os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside"), 0o644))
	for _, p := range []string{"a.txt", "docs/one.txt", "docs/two.txt", "docs-old/x.txt", "docs0", "z/deep/er.txt", "skip.tmp", "cache/c.bin",
		".eridian-partial-upload-1", ".eridian-versions/a.txt"} {
		write(p, "content of "+p)
	}
	must(os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(f.folder, "leak.txt")))
	must(os.Symlink(outside, filepath.Join(f.folder, "leakdir")))
	must(os.Symlink("docs", filepath.Join(f.folder, "inside")))
	must(os.Symlink(".eridian-versions", filepath.Join(f.folder, "state")))
	wantResultCode(t, "no index yet", f.n.FileOp(context.Background(), f.op(apiv1.ShareFileOpStat, "a.txt"), nil, nil), apiv1.CodeUnavailable)
	f.startIndex(t)

	list := func(folder, after string, limit int) (string, bool) {
		t.Helper()
		op := f.op(apiv1.ShareFileOpList, "")
		op.Folder, op.After, op.Limit = folder, after, limit
		r := f.n.FileOp(context.Background(), op, nil, nil)
		wantResultCode(t, "list", r, "")
		var ps []string
		for _, e := range r.Files {
			if e.Deleted && strings.HasPrefix(e.Path, ".eridian") {
				continue // place holder: never shown, keeps the page's place
			}
			ps = append(ps, e.Path)
			if e.SHA256 != hexSHA([]byte("content of "+e.Path)) || e.Size == 0 || e.ModTime.IsZero() || len(e.Version) == 0 {
				t.Errorf("entry %+v", e)
			}
		}
		r.Schema, r.ID = apiv1.SchemaShareFileOpResult, op.ID
		must(r.Validate())
		return strings.Join(ps, " "), r.More
	}
	if got, more := list("", "", 100); got != "a.txt docs-old/x.txt docs/one.txt docs/two.txt docs0 z/deep/er.txt" || more {
		t.Fatalf("list %q %v", got, more)
	}
	if got, more := list("docs", "", 1); got != "docs/one.txt" || !more {
		t.Fatalf("folder page %q %v", got, more)
	}
	if got, more := list("docs", "docs/one.txt", 1); got != "docs/two.txt" || more {
		t.Fatalf("folder page 2 %q %v", got, more)
	}

	if got, err := f.read("docs/one.txt", "content of docs/one.txt"); err != nil || got != "content of docs/one.txt" {
		t.Fatalf("read %q %v", got, err)
	}
	for _, c := range []struct {
		path string
		code apiv1.Code
	}{
		{"leak.txt", apiv1.CodeNotFound}, {"leakdir/secret.txt", apiv1.CodeNotFound}, {"inside/one.txt", apiv1.CodeNotFound},
		{"state/a.txt", apiv1.CodeNotFound}, {"docs", apiv1.CodeNotFound}, {"skip.tmp", apiv1.CodeNotFound}, {"cache/c.bin", apiv1.CodeNotFound},
		{"nope.txt", apiv1.CodeNotFound}, {".eridian-partial-upload-1", apiv1.CodeInvalidArgument}, {".eridian-versions/a.txt", apiv1.CodeInvalidArgument},
		{"../" + filepath.Base(outside) + "/secret.txt", apiv1.CodeInvalidArgument}, {"docs/../a.txt", apiv1.CodeInvalidArgument},
		{outside + "/secret.txt", apiv1.CodeInvalidArgument},
	} {
		if got, err := f.read(c.path, "content of "+c.path); apiv1.CodeOf(err) != c.code {
			t.Errorf("read %s: %q %v, want %s", c.path, got, err, c.code)
		}
		if r := f.n.FileOp(context.Background(), f.op(apiv1.ShareFileOpStat, c.path), nil, nil); r.Code != c.code {
			t.Errorf("stat %s: %+v, want %s", c.path, r, c.code)
		}
	}
	// Another version than asked for, and an indexed path replaced by a
	// symlink or reached through one since the scan.
	if _, err := f.read("a.txt", "content of b.txt"); apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Errorf("other version: %v", err)
	}
	must(os.Remove(filepath.Join(f.folder, "a.txt")))
	must(os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(f.folder, "a.txt")))
	if got, err := f.read("a.txt", "content of a.txt"); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("swapped for a symlink: %q %v", got, err)
	}
	must(os.Rename(filepath.Join(f.folder, "z", "deep"), filepath.Join(outside, "deep")))
	must(os.Symlink(filepath.Join(outside, "deep"), filepath.Join(f.folder, "z", "deep")))
	if got, err := f.read("z/deep/er.txt", "content of z/deep/er.txt"); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("parent swapped for a symlink: %q %v", got, err)
	}
	// Paused members still show files; other shares do not exist here.
	sh := f.share
	sh.Paused = true
	f.set(sh)
	if _, err := f.read("docs/two.txt", "content of docs/two.txt"); err != nil {
		t.Errorf("paused: %v", err)
	}
	op := f.op(apiv1.ShareFileOpStat, "docs/two.txt")
	op.ShareID = apiv1.NewID(apiv1.PrefixShare)
	wantResultCode(t, "other share", f.n.FileOp(context.Background(), op, nil, nil), apiv1.CodeFailedPrecondition)
}

// TestReceiveOnlyEditsAreNotContent: files made on a receive-only member
// are not the share's.
func TestReceiveOnlyEditsAreNotContent(t *testing.T) {
	f := newFileNode(t, apiv1.ShareReceiveOnly)
	if err := os.WriteFile(filepath.Join(f.folder, "local.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	settle(t, filepath.Join(f.folder, "local.txt"))
	f.startIndex(t)
	if _, ok, err := f.n.Index().Get(context.Background(), f.share.ShareID, "local.txt"); !ok || err != nil {
		t.Fatalf("not indexed: %v", err)
	}
	wantResultCode(t, "stat", f.n.FileOp(context.Background(), f.op(apiv1.ShareFileOpStat, "local.txt"), nil, nil), apiv1.CodeNotFound)
	op := f.op(apiv1.ShareFileOpList, "")
	op.Limit = 10
	for _, e := range f.n.FileOp(context.Background(), op, nil, nil).Files {
		if !e.Deleted {
			t.Errorf("listed %+v", e)
		}
	}
}

package shares

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

func hexSHA(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// fileNodeFixture is a member with one accepted share folder.
type fileNodeFixture struct {
	n       *Node
	snaps   *fakeSnaps
	folder  string
	share   apiv1.NodeShare
	mu      sync.Mutex
	touched []string
}

func newFileNode(t *testing.T, role apiv1.ShareRole) *fileNodeFixture {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("Linux paths")
	}
	base := t.TempDir()
	f := &fileNodeFixture{snaps: &fakeSnaps{}, folder: filepath.Join(base, "docs")}
	os.MkdirAll(f.folder, 0o755)
	f.share = nodeShare(apiv1.NewID(apiv1.PrefixShare), role, f.folder, 1)
	f.share.Policy.Exclusions = []string{"*.tmp", "cache/"}
	f.n = &Node{DataDir: filepath.Join(base, "data"), Snapshots: f.snaps, Touched: func(id string, dirs ...string) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.touched = append(f.touched, id+":"+strings.Join(dirs, ","))
		return true
	}}
	f.set(f.share)
	return f
}

func (f *fileNodeFixture) set(sh apiv1.NodeShare) {
	f.snaps.set(sh)
	f.n.Evaluate()
}

func (f *fileNodeFixture) upload(p string, data []byte, mod func(*apiv1.ShareFileOp)) apiv1.ShareFileOpResult {
	op := apiv1.ShareFileOp{ID: apiv1.NewID(apiv1.PrefixShareFileOp), Kind: apiv1.ShareFileOpUpload, ShareID: f.share.ShareID, Path: p, Size: int64(len(data))}
	if mod != nil {
		mod(&op)
	}
	r := bytes.NewReader(data)
	return f.n.FileOp(context.Background(), op, r, func() string {
		if r.Len() != 0 {
			return ""
		}
		return hexSHA(data)
	})
}

func (f *fileNodeFixture) del(p string) apiv1.ShareFileOpResult {
	return f.n.FileOp(context.Background(), apiv1.ShareFileOp{ID: apiv1.NewID(apiv1.PrefixShareFileOp), Kind: apiv1.ShareFileOpDelete,
		ShareID: f.share.ShareID, Path: p}, nil, nil)
}

// partials lists leftover temp files anywhere under the folder.
func (f *fileNodeFixture) partials(t *testing.T) []string {
	var out []string
	filepath.Walk(f.folder, func(p string, info os.FileInfo, err error) error {
		if err == nil && strings.HasPrefix(info.Name(), inventory.PartialPrefix) {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func wantResultCode(t *testing.T, what string, r apiv1.ShareFileOpResult, code apiv1.Code) {
	t.Helper()
	if r.Code != code {
		t.Fatalf("%s: got %+v, want code %q", what, r, code)
	}
}

// TestNodeWritesShareFiles (contract v45): uploads land atomically in the
// member folder (parents created, mode kept on replace, mtime set), are
// verified against size and the controller's SHA-256, never overwrite
// with no_replace, never leave temp files, and tell the inventory which
// directory to rescan; deletes remove files only.
func TestNodeWritesShareFiles(t *testing.T) {
	f := newFileNode(t, apiv1.ShareReadWrite)
	data := []byte("hello, share\n")
	mt := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	r := f.upload("site/a/index.html", data, func(op *apiv1.ShareFileOp) { op.ModTime = &mt })
	if r.Code != "" || r.Size != int64(len(data)) || r.SHA256 != hexSHA(data) || r.Replaced {
		t.Fatalf("upload: %+v", r)
	}
	target := filepath.Join(f.folder, "site", "a", "index.html")
	if b, _ := os.ReadFile(target); !bytes.Equal(b, data) {
		t.Fatalf("content %q", b)
	}
	if fi, _ := os.Stat(target); !fi.ModTime().Equal(mt) {
		t.Fatalf("mtime %v", fi.ModTime())
	}
	if f.touched[0] != f.share.ShareID+":site/a" {
		t.Fatalf("touched %v", f.touched)
	}
	// Replace keeps the file mode.
	os.Chmod(target, 0o600)
	next := []byte("second version")
	if r := f.upload("site/a/index.html", next, nil); r.Code != "" || !r.Replaced {
		t.Fatalf("replace: %+v", r)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode after replace %v", fi.Mode())
	}
	// no_replace refuses an existing file and keeps it.
	wantResultCode(t, "no_replace", f.upload("site/a/index.html", data, func(op *apiv1.ShareFileOp) { op.NoReplace = true }), apiv1.CodeAlreadyExists)
	if b, _ := os.ReadFile(target); !bytes.Equal(b, next) {
		t.Fatal("no_replace changed the file")
	}
	if r := f.upload("new.txt", data, func(op *apiv1.ShareFileOp) { op.NoReplace = true }); r.Code != "" {
		t.Fatalf("no_replace on a new path: %+v", r)
	}
	// Root directory touch is "".
	if last := f.touched[len(f.touched)-1]; last != f.share.ShareID+":" {
		t.Fatalf("root touch %q", last)
	}
	// Empty file.
	if r := f.upload("empty", nil, nil); r.Code != "" || r.SHA256 != hexSHA(nil) {
		t.Fatalf("empty: %+v", r)
	}

	// Verification failures write nothing.
	op := func(p string, size int64) apiv1.ShareFileOp {
		return apiv1.ShareFileOp{ID: apiv1.NewID(apiv1.PrefixShareFileOp), Kind: apiv1.ShareFileOpUpload, ShareID: f.share.ShareID, Path: p, Size: size}
	}
	bad := []struct {
		what string
		op   apiv1.ShareFileOp
		body io.Reader
		sha  func() string
	}{
		{"sha mismatch", op("bad/sha.txt", 4), strings.NewReader("abcd"), func() string { return hexSHA([]byte("abce")) }},
		{"no trailer (broken stream)", op("bad/broken.txt", 4), strings.NewReader("abcd"), func() string { return "" }},
		{"short body", op("bad/short.txt", 10), strings.NewReader("abcd"), func() string { return hexSHA([]byte("abcd")) }},
		{"long body", op("bad/long.txt", 2), strings.NewReader("abcd"), func() string { return hexSHA([]byte("ab")) }},
		{"read error", op("bad/err.txt", 4), io.MultiReader(strings.NewReader("ab"), errReader{}), func() string { return "" }},
	}
	for _, b := range bad {
		r := f.n.FileOp(context.Background(), b.op, b.body, b.sha)
		wantResultCode(t, b.what, r, apiv1.CodeUnavailable)
		if _, err := os.Stat(filepath.Join(f.folder, filepath.FromSlash(b.op.Path))); !os.IsNotExist(err) {
			t.Fatalf("%s: file written (%v)", b.what, err)
		}
	}
	// A folder or a symlink at the path is never replaced.
	os.MkdirAll(filepath.Join(f.folder, "dir"), 0o755)
	wantResultCode(t, "onto a folder", f.upload("dir", data, nil), apiv1.CodeFailedPrecondition)
	os.Symlink("/etc/hostname", filepath.Join(f.folder, "link"))
	wantResultCode(t, "onto a symlink", f.upload("link", data, nil), apiv1.CodeFailedPrecondition)
	// A symlinked directory leading out of the folder is refused (os.Root).
	outside := t.TempDir()
	os.Symlink(outside, filepath.Join(f.folder, "escape"))
	if r := f.upload("escape/x.txt", data, nil); r.Code == "" {
		t.Fatalf("wrote through a symlink out of the folder: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(outside, "x.txt")); !os.IsNotExist(err) {
		t.Fatal("file written outside the share folder")
	}
	// Excluded and invalid paths.
	wantResultCode(t, "excluded", f.upload("notes.tmp", data, nil), apiv1.CodeFailedPrecondition)
	wantResultCode(t, "excluded dir", f.upload("cache/a.bin", data, nil), apiv1.CodeFailedPrecondition)
	wantResultCode(t, "reserved name", f.upload(".eridian-partial-x", data, nil), apiv1.CodeInvalidArgument)
	wantResultCode(t, "dot-dot", f.upload("../x", data, nil), apiv1.CodeInvalidArgument)
	if p := f.partials(t); len(p) != 0 {
		t.Fatalf("temp files left: %v", p)
	}

	// Deletes.
	if r := f.del("site/a/index.html"); r.Code != "" || r.Size != int64(len(next)) {
		t.Fatalf("delete: %+v", r)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("file still there")
	}
	wantResultCode(t, "delete missing", f.del("site/a/index.html"), apiv1.CodeNotFound)
	wantResultCode(t, "delete folder", f.del("dir"), apiv1.CodeFailedPrecondition)
	wantResultCode(t, "delete unknown share", f.n.FileOp(context.Background(), apiv1.ShareFileOp{ID: apiv1.NewID(apiv1.PrefixShareFileOp),
		Kind: apiv1.ShareFileOpDelete, ShareID: apiv1.NewID(apiv1.PrefixShare), Path: "new.txt"}, nil, nil), apiv1.CodeFailedPrecondition)
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// TestNodeRefusesShareFilesWhenItCannotSend: receive-only and paused
// members write nothing.
func TestNodeRefusesShareFilesWhenItCannotSend(t *testing.T) {
	f := newFileNode(t, apiv1.ShareReceiveOnly)
	wantResultCode(t, "receive_only", f.upload("a.txt", []byte("x"), nil), apiv1.CodeFailedPrecondition)
	sh := f.share
	sh.Role, sh.Paused = apiv1.ShareSendOnly, true
	f.set(sh)
	r := f.upload("a.txt", []byte("x"), nil)
	wantResultCode(t, "paused", r, apiv1.CodeFailedPrecondition)
	if !strings.Contains(r.Message, "paused") {
		t.Fatalf("paused message: %s", r.Message)
	}
	sh.Paused = false
	f.set(sh)
	if r := f.upload("a.txt", []byte("x"), nil); r.Code != "" {
		t.Fatalf("send_only member: %+v", r)
	}
}

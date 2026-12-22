package shares

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// TestNodeVouchesForWholeList: a member calls its list whole only inside
// its window, caught up, with everything received indexed and, receive
// only, without own edits in the page's range.
func TestNodeVouchesForWholeList(t *testing.T) {
	ctx := context.Background()
	f := newFileNode(t, apiv1.ShareReceiveOnly)
	peer := apiv1.NewID(apiv1.PrefixNode)
	for _, p := range []string{"a", "b", "docs/c", "docs/d"} {
		full := filepath.Join(f.folder, p)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(p), 0o644); err != nil {
			t.Fatal(err)
		}
		settle(t, full)
	}
	f.startIndex(t)
	ix, id := f.n.Index(), f.share.ShareID
	content := func(p string) inventory.Content {
		return inventory.Content{Kind: apiv1.KindFile, Hash: "sha256:" + hexSHA([]byte(p))}
	}
	// All but b came from the peer.
	for _, p := range []string{"a", "docs/c", "docs/d"} {
		if ok, err := ix.SetVersion(ctx, id, p, content(p), apiv1.VersionVector{peer: 1}, "self"); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	whole := func(what, folder, after string, limit int, want bool) {
		t.Helper()
		op := f.op(apiv1.ShareFileOpList, "")
		op.Folder, op.After, op.Limit = folder, after, limit
		if r := f.n.FileOp(ctx, op, nil, nil); r.Code != "" || r.Whole != want {
			t.Errorf("%s: whole %v, want %v (%+v)", what, r.Whole, want, r)
		}
	}
	whole("not known to be caught up", "docs", "", 10, false)
	synced := true
	f.n.Synced = func(context.Context, string) bool { return synced }
	whole("no edit below docs", "docs", "", 10, true)
	whole("own edit b", "", "", 10, false)
	whole("page before the edit", "", "", 1, true)
	whole("page after the edit", "", "b", 10, true)
	synced = false
	whole("behind its peers", "docs", "", 10, false)
	synced = true

	// A received file the scanner has not seen yet.
	if err := ix.Expect(ctx, id, "docs/e", content("e"), apiv1.VersionVector{peer: 1}, "self"); err != nil {
		t.Fatal(err)
	}
	whole("index behind the folder", "docs", "", 10, false)
	if err := ix.Unexpect(ctx, id, "docs/e"); err != nil {
		t.Fatal(err)
	}

	// A file deleted here hides the share's too.
	if ok, err := ix.SetVersion(ctx, id, "b", content("b"), apiv1.VersionVector{peer: 1}, "self"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	whole("nothing of its own", "", "", 10, true)
	if err := os.Remove(filepath.Join(f.folder, "b")); err != nil {
		t.Fatal(err)
	}
	sc, err := inventory.NewScanner(ix, id, f.folder, inventory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	whole("own deletion", "", "", 10, false)

	sh := f.share
	sh.Policy.Schedule = apiv1.ShareSchedule{Mode: apiv1.ScheduleManual}
	f.set(sh)
	whole("outside its window", "docs", "", 10, false)
	sh = f.share
	sh.Role = apiv1.ShareSendOnly
	f.set(sh)
	whole("send only", "docs", "", 10, false)
}

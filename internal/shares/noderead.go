package shares

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// Listing and reading share files on a member (contract v46). The index
// decides what exists: a path that is not a live regular file in it
// (Eridian's own state, temporary files, excluded paths, anything reached
// through a symlink) is not found, whatever the disk holds. The bytes are
// then opened through os.Root with every parent a real folder, and must
// still have the indexed size; the controller checks the hash.

// readableIndex returns the index and membership of op's share when this
// member may show its files: an accepted folder (paused ones too).
func (n *Node) readableIndex(ctx context.Context, op apiv1.ShareFileOp) (*inventory.Index, apiv1.NodeShare, error) {
	sh, st, ok := n.Share(op.ShareID)
	switch {
	case !ok:
		return nil, sh, apiv1.Errorf(apiv1.CodeFailedPrecondition, "this server is not a member of share %s", op.ShareID)
	case st != apiv1.MemberActive && st != apiv1.MemberPaused:
		return nil, sh, apiv1.Errorf(apiv1.CodeFailedPrecondition, "share folder %s is %s on this member", sh.Path, st)
	}
	var ix *inventory.Index
	if n.Index != nil {
		ix = n.Index()
	}
	if ix == nil {
		return nil, sh, apiv1.NewError(apiv1.CodeUnavailable, "the inventory is not open yet")
	}
	ss, err := ix.Share(ctx, op.ShareID)
	if err != nil {
		return nil, sh, err
	}
	if !ss.Complete {
		return nil, sh, apiv1.Errorf(apiv1.CodeUnavailable, "the initial scan of share %s has not completed", op.ShareID)
	}
	return ix, sh, nil
}

// shareContent reports whether a row is shown as the share's content:
// edits made on a receive-only member are not (they are never sent and get
// reverted), nor is any reserved .eridian* name, as for uploads.
func shareContent(sh apiv1.NodeShare, r inventory.Row) bool {
	return (sh.Role != apiv1.ShareReceiveOnly || r.Version[inventory.SelfKey] == 0) && apiv1.ValidateShareFilePath(r.Path) == nil
}

func (n *Node) entry(r inventory.Row) apiv1.ShareFileEntry {
	self := ""
	if snap, ok := n.Snapshots.Snapshot(); ok {
		self = snap.Node.ID
	}
	e := apiv1.ShareFileEntry{Path: r.Path, Version: inventory.ToWire(r.Version, self), Deleted: r.Deleted}
	if !r.Deleted {
		e.Size, e.ModTime, e.SHA256 = r.Size, time.Unix(0, r.MtimeNs).UTC(), strings.TrimPrefix(r.Hash, "sha256:")
	}
	return e
}

func (n *Node) listFiles(ctx context.Context, op apiv1.ShareFileOp) (apiv1.ShareFileOpResult, error) {
	var res apiv1.ShareFileOpResult
	ix, sh, err := n.readableIndex(ctx, op)
	if err != nil {
		return res, err
	}
	// Before reading the rows: what completes meanwhile is then in them.
	whole, err := n.caughtUp(ctx, ix, sh)
	if err != nil {
		return res, err
	}
	rows, err := ix.FilesBelow(ctx, op.ShareID, op.Folder, op.After, op.Limit+1, op.Tombstones)
	if err != nil {
		return res, err
	}
	if len(rows) > op.Limit {
		rows, res.More = rows[:op.Limit], true
	}
	size := 0
	for _, r := range rows {
		if !shareContent(sh, r) {
			// Keep the page's place: a deleted entry without a version is
			// older than any other member's.
			r = inventory.Row{Path: r.Path, Kind: r.Kind, Deleted: true}
		}
		e := n.entry(r)
		b, _ := json.Marshal(e)
		if size += len(b) + 1; size > apiv1.MaxShareFileOpResultBytes/2 && len(res.Files) > 0 {
			res.More = true
			break
		}
		res.Files = append(res.Files, e)
	}
	if whole && sh.Role == apiv1.ShareReceiveOnly {
		// Its own edits and deletions hide the share's files.
		through := ""
		if res.More {
			through = res.Files[len(res.Files)-1].Path
		}
		own, err := ix.OwnEdits(ctx, op.ShareID, op.Folder, op.After, through)
		if err != nil {
			return res, err
		}
		whole = !own
	}
	res.Whole = whole
	return res, nil
}

// caughtUp reports whether this member's index is the share as its peers
// know it now: it receives, may transfer now, has followed every peer
// moments ago, has no work left and has indexed what it received.
func (n *Node) caughtUp(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare) (bool, error) {
	if !sh.Role.Receives() || n.Synced == nil || !n.TransfersAllowed(sh.ShareID, time.Now()) || !n.Synced(ctx, sh.ShareID) {
		return false, nil
	}
	ahead, err := ix.Announced(ctx, sh.ShareID)
	return !ahead, err
}

func (n *Node) statFile(ctx context.Context, op apiv1.ShareFileOp) (apiv1.ShareFileOpResult, error) {
	var res apiv1.ShareFileOpResult
	r, _, err := n.indexed(ctx, op)
	if err == nil {
		res.Files = []apiv1.ShareFileEntry{n.entry(r)}
	}
	return res, err
}

// indexed returns the index row of op's path: a regular file of the share,
// live or deleted.
func (n *Node) indexed(ctx context.Context, op apiv1.ShareFileOp) (inventory.Row, apiv1.NodeShare, error) {
	ix, sh, err := n.readableIndex(ctx, op)
	if err != nil {
		return inventory.Row{}, sh, err
	}
	r, ok, err := ix.Get(ctx, op.ShareID, op.Path)
	if err != nil {
		return r, sh, err
	}
	if !ok || r.Kind != apiv1.KindFile || !shareContent(sh, r) {
		return r, sh, apiv1.Errorf(apiv1.CodeNotFound, "%s is not a file of the share on this member", op.Path)
	}
	return r, sh, nil
}

// ReadFile opens the file of a read operation (control.Agent.ShareFileRead):
// op.Size bytes of the version with hash op.SHA256.
func (n *Node) ReadFile(ctx context.Context, op apiv1.ShareFileOp) (io.ReadCloser, error) {
	if err := op.Validate(); err != nil {
		return nil, err
	}
	r, sh, err := n.indexed(ctx, op)
	if err != nil {
		return nil, err
	}
	changed := apiv1.Errorf(apiv1.CodeUnavailable, "%s changed while it was requested; try again", op.Path)
	if r.Deleted || r.Size != op.Size || r.Hash != "sha256:"+op.SHA256 {
		return nil, changed
	}
	root, err := os.OpenRoot(filepath.FromSlash(sh.Path))
	if err != nil {
		return nil, fsError("open share folder", err)
	}
	f, err := openRegular(root, op.Path)
	if err != nil {
		root.Close()
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || fi.Size() != op.Size {
		f.Close()
		root.Close()
		return nil, changed
	}
	n.log().Info("share file read through the controller", "share", op.ShareID, "path", op.Path, "size", op.Size)
	return &rootFile{Reader: io.LimitReader(f, op.Size), f: f, root: root}, nil
}

// openRegular opens rel below root without following any symlink.
func openRegular(root *os.Root, rel string) (*os.File, error) {
	for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
		fi, err := root.Lstat(filepath.FromSlash(dir))
		if err != nil {
			return nil, fsError("inspect "+dir, err)
		}
		if !fi.IsDir() {
			return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a folder (symlinks are not followed)", dir)
		}
	}
	name := filepath.FromSlash(rel)
	li, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, apiv1.Errorf(apiv1.CodeNotFound, "%s is gone from this member", rel)
	case err != nil:
		return nil, fsError("inspect "+rel, err)
	case !li.Mode().IsRegular():
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a regular file (symlink or device)", rel)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, fsError("open "+rel, err)
	}
	// The path may have been swapped since the check.
	if fi, err := f.Stat(); err != nil || !os.SameFile(li, fi) {
		f.Close()
		return nil, apiv1.Errorf(apiv1.CodeUnavailable, "%s changed while it was opened; try again", rel)
	}
	return f, nil
}

type rootFile struct {
	io.Reader
	f    *os.File
	root *os.Root
}

func (r *rootFile) Close() error { return errors.Join(r.f.Close(), r.root.Close()) }

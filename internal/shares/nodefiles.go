package shares

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// Share file uploads and deletes on a member (contract v45). The member
// writes into its accepted folder only (os.Root: no path, symlink or ".."
// leaves it), atomically: a ".eridian-partial-*" temp file next to the
// target (never inventoried), fsynced, verified against the expected size
// and the controller's SHA-256, then renamed into place (linked when the
// caller refused to overwrite, so an existing file is never replaced).
// The inventory is told to rescan the directory at once, so replication
// starts without waiting for a change notification or the next full scan.

// FileOp executes one share file operation (control.Agent.ShareFileOps).
// For uploads body streams exactly op.Size bytes and sha returns the
// controller's hex SHA-256 once body hit EOF.
func (n *Node) FileOp(ctx context.Context, op apiv1.ShareFileOp, body io.Reader, sha func() string) apiv1.ShareFileOpResult {
	var (
		res apiv1.ShareFileOpResult
		err error
	)
	if err = op.Validate(); err == nil {
		switch op.Kind {
		case apiv1.ShareFileOpUpload:
			res, err = n.writeFile(ctx, op, body, sha)
		case apiv1.ShareFileOpDelete:
			res, err = n.deleteFile(op)
		case apiv1.ShareFileOpList:
			res, err = n.listFiles(ctx, op)
		case apiv1.ShareFileOpStat:
			res, err = n.statFile(ctx, op)
		default:
			err = apiv1.Errorf(apiv1.CodeNotImplemented, "operation %s is not run here", op.Kind)
		}
	}
	if err != nil {
		code := apiv1.CodeOf(err)
		if !code.Known() {
			code = apiv1.CodeInternal
		}
		return apiv1.ShareFileOpResult{Code: code, Message: err.Error()}
	}
	return res
}

// writableFolder returns the member folder of op's share when this member
// may write op.Path there now: an accepted, active membership whose role
// sends changes, the share and member not paused, the path not excluded
// and the folder on a writable mount.
func (n *Node) writableFolder(op apiv1.ShareFileOp) (string, error) {
	sh, st, ok := n.Share(op.ShareID)
	switch {
	case !ok:
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "this server is not a member of share %s", op.ShareID)
	case sh.Paused || st == apiv1.MemberPaused:
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "share %s is paused on this member; resume it first", op.ShareID)
	case st != apiv1.MemberActive:
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "share folder %s is %s on this member", sh.Path, st)
	case sh.Role != apiv1.ShareReadWrite && sh.Role != apiv1.ShareSendOnly:
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "member role %s never sends local changes; write on a read_write or send_only member", sh.Role)
	}
	if ex, err := apiv1.CompileExclusions(sh.Policy.Exclusions); err == nil && ex.Excluded(op.Path, false) {
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "path %s is excluded by the share's exclusions (never replicated)", op.Path)
	}
	folder := filepath.FromSlash(sh.Path)
	if w, root, known := writableAt(folder); known && !w {
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "share folder %s is on a read-only mount (%s) for the agent; add it to the service's ReadWritePaths", sh.Path, root)
	}
	return folder, nil
}

// fsError maps a filesystem error to an API error.
func fsError(what string, err error) error {
	var ae *apiv1.Error
	switch {
	case errors.As(err, &ae):
		return ae
	case errors.Is(err, fs.ErrPermission):
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s: permission denied: %v", what, cause(err))
	case errors.Is(err, fs.ErrNotExist):
		return apiv1.Errorf(apiv1.CodeNotFound, "%s: %v", what, cause(err))
	}
	return apiv1.Errorf(apiv1.CodeInternal, "%s: %v", what, cause(err))
}

func (n *Node) touched(shareID, rel string) {
	if n.Touched == nil {
		return
	}
	dir := path.Dir(rel)
	if dir == "." {
		dir = ""
	}
	n.Touched(shareID, dir)
}

// syncDir flushes a directory entry change (best effort; not on Windows).
func syncDir(root *os.Root, dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := root.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

func (n *Node) writeFile(ctx context.Context, op apiv1.ShareFileOp, body io.Reader, sha func() string) (apiv1.ShareFileOpResult, error) {
	var res apiv1.ShareFileOpResult
	folder, err := n.writableFolder(op)
	if err != nil {
		return res, err
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return res, fsError("open share folder", err)
	}
	defer root.Close()
	target := filepath.FromSlash(op.Path)
	dir := filepath.Dir(target)
	if dir != "." {
		if err := root.MkdirAll(dir, 0o750); err != nil {
			return res, fsError("create folder "+path.Dir(op.Path), err)
		}
	}
	mode := fs.FileMode(0o644)
	fi, err := root.Lstat(target)
	switch {
	case err == nil && fi.IsDir():
		return res, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is a folder", op.Path)
	case err == nil && !fi.Mode().IsRegular():
		return res, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a regular file (symlink or device)", op.Path)
	case err == nil && op.NoReplace:
		return res, apiv1.Errorf(apiv1.CodeAlreadyExists, "%s already exists", op.Path)
	case err == nil:
		res.Replaced, mode = true, fi.Mode().Perm()
	case !errors.Is(err, fs.ErrNotExist):
		return res, fsError("inspect "+op.Path, err)
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(dir, inventory.PartialPrefix+"upload-"+hex.EncodeToString(rnd[:]))
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return res, fsError("create temporary file", err)
	}
	// Until the file is in place the temp file goes away again.
	closed, placed := false, false
	defer func() {
		if !closed {
			f.Close()
		}
		if !placed {
			_ = root.Remove(tmp)
		}
	}()
	h := sha256.New()
	// One byte more than announced: a longer stream is refused, and the
	// final read hits EOF so the controller's trailer is available.
	written, err := io.Copy(f, io.TeeReader(io.LimitReader(body, op.Size+1), h))
	if err != nil {
		if ctx.Err() != nil || !errors.Is(err, fs.ErrPermission) {
			return res, apiv1.Wrap(apiv1.CodeUnavailable, err, "upload stream broke before the end: "+err.Error())
		}
		return res, fsError("write "+op.Path, err)
	}
	if written != op.Size {
		return res, apiv1.Errorf(apiv1.CodeUnavailable, "received %d bytes, expected %d", written, op.Size)
	}
	got := hex.EncodeToString(h.Sum(nil))
	want := ""
	if sha != nil {
		want = sha()
	}
	if !apiv1.ValidShareSHA256(want) {
		return res, apiv1.NewError(apiv1.CodeUnavailable, "the controller sent no SHA-256 for the upload")
	}
	if got != want {
		return res, apiv1.Errorf(apiv1.CodeUnavailable, "SHA-256 mismatch: received %s, controller sent %s; nothing was written", got, want)
	}
	if err := f.Sync(); err != nil {
		return res, fsError("flush "+op.Path, err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return res, fsError("close "+op.Path, err)
	}
	if op.ModTime != nil {
		if err := root.Chtimes(tmp, *op.ModTime, *op.ModTime); err != nil {
			return res, fsError("set modification time", err)
		}
	}
	if op.NoReplace {
		// Link fails when the target exists: no race with a writer that
		// created it since the check above.
		if err := root.Link(tmp, target); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return res, apiv1.Errorf(apiv1.CodeAlreadyExists, "%s already exists", op.Path)
			}
			return res, fsError("place "+op.Path, err)
		}
	} else if err := root.Rename(tmp, target); err != nil {
		return res, fsError("place "+op.Path, err)
	} else {
		placed = true // renamed: nothing left to remove
	}
	syncDir(root, dir)
	n.touched(op.ShareID, op.Path)
	n.log().Info("share file written", "share", op.ShareID, "path", op.Path, "size", written, "replaced", res.Replaced)
	res.Size, res.SHA256 = written, got
	return res, nil
}

func (n *Node) deleteFile(op apiv1.ShareFileOp) (apiv1.ShareFileOpResult, error) {
	var res apiv1.ShareFileOpResult
	folder, err := n.writableFolder(op)
	if err != nil {
		return res, err
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return res, fsError("open share folder", err)
	}
	defer root.Close()
	target := filepath.FromSlash(op.Path)
	fi, err := root.Lstat(target)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return res, apiv1.Errorf(apiv1.CodeNotFound, "%s does not exist on member", op.Path)
	case err != nil:
		return res, fsError("inspect "+op.Path, err)
	case fi.IsDir():
		return res, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is a folder; only files are deleted", op.Path)
	}
	if err := root.Remove(target); err != nil {
		return res, fsError(fmt.Sprintf("delete %s", op.Path), err)
	}
	syncDir(root, filepath.Dir(target))
	n.touched(op.ShareID, op.Path)
	n.log().Info("share file deleted", "share", op.ShareID, "path", op.Path, "size", fi.Size())
	res.Size = fi.Size()
	return res, nil
}

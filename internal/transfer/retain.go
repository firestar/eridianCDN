package transfer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// RetainDir is the per-share folder (inside the share root, so retaining
// is a same-volume hard link or rename) holding retained versions, one
// file per version named by its retained ID. Its name carries
// inventory.PartialPrefix, so it is never indexed, replicated or served.
const RetainDir = inventory.PartialPrefix + "versions"

// orphanAge is how long an unrecorded file in RetainDir or a restore
// staging file is left before it is swept (a crash between writing it
// and recording it).
const orphanAge = time.Hour

func newRetainID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func retainName(id string) string { return filepath.Join(RetainDir, id) }

// keeps reports whether the policy keeps any version.
func keeps(p apiv1.ShareRetention) bool { return p.Days > 0 && p.Versions > 0 }

// retainFile keeps the file at p (whose content is hash) as a retained
// version before it is replaced or removed: a hard link where the volume
// supports it (the original inode is never written again: it is replaced
// by rename or unlinked), a copy otherwise. dec (PG3) is the decision
// that replaces it, nil when unknown. It returns the retained ID ("" when
// the policy keeps nothing) and an undo for a change that did not happen.
func (r *Replicator) retainFile(ctx context.Context, rt *os.Root, sh apiv1.NodeShare, p, hash string, reason apiv1.RetainedReason, dec *apiv1.VersionDecision) (string, func(), error) {
	nop := func() {}
	if !keeps(sh.Policy.Retention) {
		return "", nop, nil
	}
	name := filepath.FromSlash(p)
	fi, err := rt.Lstat(name)
	if err != nil {
		return "", nop, apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot retain "+p)
	}
	if err := rt.MkdirAll(RetainDir, 0o700); err != nil {
		return "", nop, apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot create retention folder")
	}
	id := newRetainID()
	dst := retainName(id)
	row := retainedRow{RetainedVersion: apiv1.RetainedVersion{ID: id, Path: p, Hash: hash, Size: fi.Size(),
		ModTime: fi.ModTime().UTC(), Reason: reason, RetainedAt: r.now().UTC(), Decision: dec}, mode: uint32(fi.Mode().Perm())}
	// A link carries the original's (old) mtime: record it before the
	// orphan sweep can see it. A copy is new, so the sweep leaves it be.
	r.versions.retainMu.Lock()
	linked := rt.Link(name, dst) == nil
	if linked {
		err = r.st.addRetained(ctx, sh.ShareID, row)
	}
	r.versions.retainMu.Unlock()
	if !linked {
		if err := copyWithin(rt, name, dst, nil); err != nil {
			_ = rt.Remove(dst)
			return "", nop, (&receiver{stats: &r.stats}).diskError(err, "retain "+p)
		}
		err = r.st.addRetained(ctx, sh.ShareID, row)
	}
	if err != nil {
		_ = rt.Remove(dst)
		return "", nop, err
	}
	return id, func() {
		_ = r.st.dropRetained(context.WithoutCancel(ctx), sh.ShareID, id)
		_ = rt.Remove(dst)
	}, nil
}

// copyWithin copies src to dst inside rt (dst is created, never
// replaced), hashing the bytes into h when given, and syncs it.
func copyWithin(rt *os.Root, src, dst string, h io.Writer) error {
	in, err := rt.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := rt.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	var w io.Writer = out
	if h != nil {
		w = io.MultiWriter(out, h)
	}
	if _, err := io.Copy(w, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// hashWithin returns the content hash and size of name inside rt.
func hashWithin(rt *os.Root, name string) (string, int64, error) {
	f, err := rt.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), n, nil
}

// pruneRetained applies the share's retention policy: versions older than
// its days or beyond its newest versions per path are deleted, and files
// in RetainDir nobody recorded (crash leftovers) are swept.
func (r *Replicator) pruneRetained(ctx context.Context, sh apiv1.NodeShare, root string) error {
	now := r.now()
	rt, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer rt.Close()
	for {
		ids, err := r.st.expiredRetained(ctx, sh.ShareID, sh.Policy.Retention, now, 500)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := rt.Remove(retainName(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err := r.st.dropRetained(ctx, sh.ShareID, id); err != nil {
				return err
			}
		}
		if len(ids) < 500 {
			break
		}
	}
	r.versions.retainMu.Lock()
	defer r.versions.retainMu.Unlock()
	known, err := r.st.retainedIDs(ctx, sh.ShareID)
	if err != nil {
		return err
	}
	d, err := rt.Open(RetainDir)
	if err != nil {
		return nil // nothing retained yet
	}
	ents, _ := d.ReadDir(-1)
	d.Close()
	for _, e := range ents {
		if known[e.Name()] {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > orphanAge && now.Sub(fi.ModTime()) > 0 {
			_ = rt.Remove(filepath.Join(RetainDir, e.Name()))
		}
	}
	return nil
}

// stageVerified copies the retained (or conflict copy) file src into a
// new staging file, verifying that its bytes hash to want: only verified
// content is ever put back. It returns the staging name.
func stageVerified(rt *os.Root, src, want string, size int64, tag string) (string, error) {
	if err := rt.MkdirAll(StagingDir, 0o700); err != nil {
		return "", apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot create staging folder")
	}
	tmp := filepath.Join(StagingDir, tag+"-"+newRetainID()+".part")
	h := sha256.New()
	if err := copyWithin(rt, src, tmp, h); err != nil {
		_ = rt.Remove(tmp)
		if errors.Is(err, fs.ErrNotExist) {
			return "", apiv1.NewError(apiv1.CodeNotFound, "the version's content is gone")
		}
		return "", apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot stage version")
	}
	fi, err := rt.Stat(tmp)
	got := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if err != nil || got != want || fi.Size() != size {
		_ = rt.Remove(tmp)
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "stored version failed verification: content hash %s, expected %s", got, want).
			WithDetail("reason", ReasonCorrupt)
	}
	return tmp, nil
}

// putInPlace renames the verified staging file tmp over p after retaining
// the current file there (if any, and still the indexed one). mode 0
// keeps the default.
func (r *Replicator) putInPlace(ctx context.Context, rt *os.Root, sh apiv1.NodeShare, p, tmp string, mode uint32, mtime time.Time) error {
	ix := r.Inventory.Index()
	if ix == nil {
		return apiv1.NewError(apiv1.CodeUnavailable, "inventory is not open")
	}
	if runtime.GOOS != "windows" {
		if mode&0o777 == 0 {
			mode = 0o644
		}
		if err := rt.Chmod(tmp, os.FileMode(mode&0o777)); err != nil {
			return apiv1.Wrap(apiv1.CodeUnavailable, err, "set file mode")
		}
	}
	if err := rt.Chtimes(tmp, mtime, mtime); err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "set file time")
	}
	row, has, err := ix.Get(ctx, sh.ShareID, p)
	if err != nil {
		return err
	}
	name := filepath.FromSlash(p)
	undo := func() {}
	fi, err := rt.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if has && !row.Deleted {
			return localChanged(p)
		}
		if dir := filepath.Dir(name); dir != "." {
			if err := rt.MkdirAll(dir, 0o755); err != nil {
				return conflict(p, "cannot create its folder: "+err.Error())
			}
		}
	case err != nil:
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot inspect "+p)
	case !fi.Mode().IsRegular():
		return conflict(p, "a "+kindName(fi)+" is in the way")
	case !has || row.Deleted || row.Kind != apiv1.KindFile || fi.Size() != row.Size || fi.ModTime().UnixNano() != row.MtimeNs:
		return localChanged(p)
	default:
		if _, undo, err = r.retainFile(ctx, rt, sh, p, row.Hash, apiv1.RetainedRestored, restoredDecision(row, r.selfID(), r.now())); err != nil {
			return err
		}
	}
	if err := rt.Rename(tmp, name); err != nil {
		undo()
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "put "+p+" in place")
	}
	syncDir(rt, filepath.Dir(name))
	return nil
}

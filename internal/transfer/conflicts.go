package transfer

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
	"eridian/internal/placement"
)

// evaluateVersions decides what path needs from the peers' versions and
// tombstones by version vector (card 24, see versions.go): act false
// means nothing to download; folders, deletions and vector merges are
// applied at once; a file becomes a job. Placement (card 12) still limits
// which files this member downloads.
func (r *Replicator) evaluateVersions(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, pl *placement.Plan, self, root string, row pendingRow, peers map[string]apiv1.SharePeer) (job, bool, error) {
	vs, err := r.st.versions(ctx, sh.ShareID, row.path)
	if err != nil {
		return job{}, false, err
	}
	ts, err := r.st.peerTombstones(ctx, sh.ShareID, row.path)
	if err != nil {
		return job{}, false, err
	}
	vs = slices.DeleteFunc(append(vs, ts...), func(v version) bool { _, ok := peers[v.node]; return !ok })
	if len(vs) == 0 {
		return job{}, false, nil
	}
	for i := range vs {
		vs[i].vec = inventory.FromWire(vs[i].vec, self)
	}
	local, has, err := ix.Get(ctx, sh.ShareID, row.path)
	if err != nil {
		return job{}, false, err
	}
	l := localOf(local, has)
	if has && local.Deleted && local.Kind == apiv1.KindFile {
		// A surplus copy placement dropped here is not a deletion: when
		// placement assigns the file back, take it like a missing one.
		if ev, err := r.st.wasEvicted(ctx, sh.ShareID, row.path, local.Hash); err != nil {
			return job{}, false, err
		} else if ev {
			l = localVersion{vec: apiv1.VersionVector{}}
		}
	}
	live := has && !local.Deleted
	d := decide(l, vs, sh.Role == apiv1.ShareReceiveOnly)
	switch d.act {
	case actNone:
		return job{}, false, nil
	case actMerge:
		if _, err := ix.SetVersion(ctx, sh.ShareID, row.path, inventory.Content{Kind: local.Kind, Hash: local.Hash, Deleted: local.Deleted},
			inventory.ToWire(d.vec, self), self); err != nil {
			return job{}, false, err
		}
		return job{}, false, r.st.recordDecision(ctx, sh.ShareID, row.path, d.record(l, self, r.now()))
	case actDelete:
		return job{}, false, r.applyDelete(ctx, ix, sh, self, root, row.path, local, l, d)
	case actMkdir:
		if live && local.Kind != apiv1.KindDir {
			return job{}, false, conflict(row.path, "a local "+string(local.Kind)+" is where peers have a folder")
		}
		rt, err := os.OpenRoot(root)
		if err != nil {
			return job{}, false, apiv1.Wrap(apiv1.CodeUnavailable, err, "share folder unavailable")
		}
		defer rt.Close()
		if err := ix.Expect(ctx, sh.ShareID, row.path, inventory.Content{Kind: apiv1.KindDir}, inventory.ToWire(d.vec, self), self); err != nil {
			return job{}, false, err
		}
		if err := rt.MkdirAll(filepath.FromSlash(row.path), 0o755); err != nil {
			_ = ix.Unexpect(ctx, sh.ShareID, row.path)
			return job{}, false, conflict(row.path, "cannot create folder: "+err.Error())
		}
		return job{}, false, r.st.recordDecision(ctx, sh.ShareID, row.path, d.record(l, self, r.now()))
	}
	// actFetch
	if live && local.Kind != apiv1.KindFile {
		return job{}, false, conflict(row.path, "a local "+string(local.Kind)+" is where peers have a file")
	}
	if !pl.IsTarget(self, row.path) {
		return job{}, false, nil // placement keeps this file on other members
	}
	j := job{share: sh, root: root, path: row.path, want: d.want, local: local, hasLocal: has, limit: NewLimiter(0)}
	for _, v := range vs {
		if !v.deleted && v.kind == apiv1.KindFile && v.hash == d.want.hash && v.size == d.want.size {
			j.sources = append(j.sources, peers[v.node])
		}
	}
	// Peers whose link is disabled by policy (card 42c) never serve.
	j.sources = r.dropDisabled(j.sources)
	if pl.Hashed() {
		// Card 12b: receiving members holding exactly the version the
		// senders decided are fallback sources (lost senders, or a
		// receive_only zone holding the only copies). They only serve
		// that version; they never take part in decide.
		hs, err := r.holderSources(ctx, sh, self, row.path, d.want, peers)
		if err != nil {
			return job{}, false, err
		}
		j.sources = r.dropDisabled(append(j.sources, hs...))
		// Cards 12c/12d: no available sender or own-zone holder serves
		// it, so poll the other zones' receivers placement keeps it on
		// (farHolders) for a while; their first inventories re-queue
		// their paths, this one too.
		if needFar(j.sources, self, pl) {
			now := r.now()
			if !slices.Contains(r.farWanted(sh.ShareID, now), row.path) {
				r.Log.Debug("no local repair source; polling other zones' holders", "share", sh.ShareID, "path", row.path)
				r.Kick()
			}
			r.noteFar(sh.ShareID, row.path, now)
		}
	}
	if len(j.sources) == 0 {
		return job{}, false, nil
	}
	orderSources(j.sources, self, pl)
	r.demoteAvoided(j.sources) // alternate path (card 37b)
	j.beforePromote = r.promoteHook(context.WithoutCancel(ctx), ix, sh, self, row.path, local, l, live, d)
	return j, true, nil
}

// holderSources lists the share's receiving peers (not already sources as
// senders) whose fresh inventories list path at want's hash and size.
func (r *Replicator) holderSources(ctx context.Context, sh apiv1.NodeShare, self, path string, want version, senders map[string]apiv1.SharePeer) ([]apiv1.SharePeer, error) {
	ids, err := r.st.holders(ctx, sh.ShareID, path, want.hash, want.size, r.now().Add(-evictFresh))
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	var out []apiv1.SharePeer
	for _, p := range sh.Peers {
		if _, isSender := senders[p.NodeID]; isSender || p.NodeID == self || !p.Role.Receives() || !slices.Contains(ids, p.NodeID) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// promoteHook runs right before a verified version replaces the local
// file: a losing local version is kept as a conflict copy, otherwise the
// replaced file is retained; then the index is told to adopt the peer
// version's vector and the decision is remembered (PG3).
func (r *Replicator) promoteHook(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, self, p string, local inventory.Row, l localVersion, live bool, d decision) func(rt *os.Root) (func(), error) {
	return func(rt *os.Root) (func(), error) {
		undo := func() {}
		rec := d.record(l, self, r.now())
		if live && local.Kind == apiv1.KindFile {
			var err error
			if d.conflict {
				err = r.keepConflictCopy(ctx, rt, sh, p, local, d.want.hash, rec)
			} else {
				_, undo, err = r.retainFile(ctx, rt, sh, p, local.Hash, apiv1.RetainedReplaced, rec)
			}
			if err != nil {
				return nil, err
			}
		}
		if err := ix.Expect(ctx, sh.ShareID, p, inventory.Content{Kind: apiv1.KindFile, Hash: d.want.hash}, inventory.ToWire(d.vec, self), self); err != nil {
			undo()
			return nil, err
		}
		if err := r.st.recordDecision(ctx, sh.ShareID, p, rec); err != nil {
			undo()
			_ = ix.Unexpect(ctx, sh.ShareID, p)
			return nil, err
		}
		return func() {
			undo()
			_ = ix.Unexpect(ctx, sh.ShareID, p)
			_ = r.st.dropDecision(ctx, sh.ShareID, p, rec.At)
		}, nil
	}
}

// keepConflictCopy keeps the local version of p (which lost a conflict)
// as a verified copy under its deterministic conflict name and records
// the conflict with its decision. A copy already there (made earlier, or
// by another member and replicated) is reused.
func (r *Replicator) keepConflictCopy(ctx context.Context, rt *os.Root, sh apiv1.NodeShare, p string, local inventory.Row, winner string, dec *apiv1.VersionDecision) error {
	cp := conflictName(p, local.MtimeNs, local.Hash)
	if err := apiv1.ValidatePath(cp); err != nil {
		return conflict(p, "no valid name for a conflict copy: "+err.Error())
	}
	name := filepath.FromSlash(cp)
	fi, err := rt.Lstat(name)
	switch {
	case err == nil && !fi.Mode().IsRegular():
		return conflict(p, "a "+kindName(fi)+" is where its conflict copy goes")
	case err == nil:
		// Already kept.
	case !errors.Is(err, fs.ErrNotExist):
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot inspect "+cp)
	default:
		tmp, err := stageVerified(rt, filepath.FromSlash(p), local.Hash, local.Size, "conflict")
		if err != nil {
			if reasonOf(err) == ReasonCorrupt {
				return localChanged(p) // edited again since indexed
			}
			return err
		}
		mt := time.Unix(0, local.MtimeNs)
		if runtime := local.Mode & 0o777; runtime != 0 {
			_ = rt.Chmod(tmp, os.FileMode(runtime))
		}
		if err := rt.Chtimes(tmp, mt, mt); err != nil {
			_ = rt.Remove(tmp)
			return apiv1.Wrap(apiv1.CodeUnavailable, err, "set file time")
		}
		if _, err := rt.Lstat(name); err == nil {
			_ = rt.Remove(tmp) // appeared meanwhile
		} else if err := rt.Rename(tmp, name); err != nil {
			_ = rt.Remove(tmp)
			return apiv1.Wrap(apiv1.CodeUnavailable, err, "keep conflict copy")
		}
		syncDir(rt, filepath.Dir(name))
	}
	c := apiv1.ShareConflict{ID: conflictID(p, local.Hash), Path: p, CopyPath: cp, CopyHash: local.Hash, CopySize: local.Size,
		WinnerHash: winner, DetectedAt: r.now().UTC(), Decision: dec}
	if err := r.st.addConflict(ctx, sh.ShareID, c); err != nil {
		return err
	}
	r.stats.conflicts.Add(1)
	r.Log.Warn("concurrent edits: kept the local version as a conflict copy", "share", sh.ShareID, "path", p, "copy", cp)
	return nil
}

// applyDelete applies a peer deletion that descends from the local
// version (l): the file is retained (per policy) and removed; a folder is
// removed once empty. The decision is remembered (PG3).
func (r *Replicator) applyDelete(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, self, root, p string, local inventory.Row, l localVersion, d decision) error {
	rt, err := os.OpenRoot(root)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "share folder unavailable")
	}
	defer rt.Close()
	name := filepath.FromSlash(p)
	fi, err := rt.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return localChanged(p) // gone already; the index catches up
	case err != nil:
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot inspect "+p)
	}
	tomb := inventory.Content{Deleted: true}
	rec := d.record(l, self, r.now())
	if local.Kind == apiv1.KindDir {
		if !fi.IsDir() {
			return localChanged(p)
		}
		if err := ix.Expect(ctx, sh.ShareID, p, tomb, inventory.ToWire(d.vec, self), self); err != nil {
			return err
		}
		if err := rt.Remove(name); err != nil {
			_ = ix.Unexpect(ctx, sh.ShareID, p)
			// Not empty yet (its entries are deleted on their own), or
			// holding newer local content, which stays.
			return apiv1.Errorf(apiv1.CodeUnavailable, "folder %s is not empty; retrying", p)
		}
		return r.st.recordDecision(ctx, sh.ShareID, p, rec)
	}
	if !fi.Mode().IsRegular() || local.Kind != apiv1.KindFile || fi.Size() != local.Size || fi.ModTime().UnixNano() != local.MtimeNs {
		return localChanged(p)
	}
	_, undo, err := r.retainFile(ctx, rt, sh, p, local.Hash, apiv1.RetainedDeleted, rec)
	if err != nil {
		return err
	}
	if err := ix.Expect(ctx, sh.ShareID, p, tomb, inventory.ToWire(d.vec, self), self); err != nil {
		undo()
		return err
	}
	if err := rt.Remove(name); err != nil {
		undo()
		_ = ix.Unexpect(ctx, sh.ShareID, p)
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "delete "+p)
	}
	r.stats.deletions.Add(1)
	return r.st.recordDecision(ctx, sh.ShareID, p, rec)
}

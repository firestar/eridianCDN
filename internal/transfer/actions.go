package transfer

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// Card 24 housekeeping per received share, at most every
// MaintainInterval: retention pruning, conflict bookkeeping, operator
// actions (restore, resolve) from the snapshot and the figures heartbeats
// carry.

// DefaultMaintainInterval paces conflict and retention housekeeping.
const DefaultMaintainInterval = 30 * time.Second

const (
	actionResultTTL   = 7 * 24 * time.Hour  // executed action IDs remembered
	resolvedConflicts = 30 * 24 * time.Hour // resolved conflicts remembered
)

// versionState is the replicator's card 24 bookkeeping.
type versionState struct {
	mu      sync.Mutex
	last    map[string]time.Time         // share -> last maintenance
	reports map[string]apiv1.ShareReport // share -> conflict/retention figures
	// retainMu orders retaining a file (link, then record) against the
	// orphan sweep: fetch goroutines retain while housekeeping sweeps, and
	// a hard link keeps the original's old mtime, so an unrecorded link
	// seen mid-retain would look like an old crash leftover.
	retainMu sync.Mutex
}

func (v *versionState) init() {
	if v.last == nil {
		v.last, v.reports = map[string]time.Time{}, map[string]apiv1.ShareReport{}
	}
}

func (r *Replicator) maintainInterval() time.Duration {
	if r.MaintainInterval > 0 {
		return r.MaintainInterval
	}
	return DefaultMaintainInterval
}

// maintainShare runs the housekeeping of one received share (active,
// indexed, transfers allowed) when due, or at once when the snapshot
// carries actions not yet executed.
func (r *Replicator) maintainShare(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, self, root string, now time.Time) {
	vs := &r.versions
	vs.mu.Lock()
	vs.init()
	due := now.Sub(vs.last[sh.ShareID]) >= r.maintainInterval()
	vs.mu.Unlock()
	if !due && !r.hasNewActions(ctx, sh) {
		return
	}
	if err := r.maintain(ctx, ix, sh, self, root, now); err != nil {
		r.Log.Warn("conflict and retention housekeeping failed; retrying", "share", sh.ShareID, "err", err)
		return
	}
	vs.mu.Lock()
	vs.last[sh.ShareID] = now
	vs.mu.Unlock()
}

func (r *Replicator) hasNewActions(ctx context.Context, sh apiv1.NodeShare) bool {
	for _, a := range sh.Actions {
		if _, done, err := r.st.actionResult(ctx, sh.ShareID, a.ID); err == nil && !done {
			return true
		}
	}
	return false
}

func (r *Replicator) maintain(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, self, root string, now time.Time) error {
	id := sh.ShareID
	// Operator actions first (their results go into this round's report).
	results := []apiv1.ShareActionResult{}
	for _, a := range sh.Actions {
		if len(results) >= apiv1.MaxReportedActionResults {
			break
		}
		res, done, err := r.st.actionResult(ctx, id, a.ID)
		if err != nil {
			return err
		}
		if !done {
			var ok bool
			if res, ok = r.runAction(ctx, ix, sh, root, a, now); !ok {
				continue // transient: retried next round
			}
			if err := r.st.recordAction(ctx, id, res); err != nil {
				return err
			}
		}
		results = append(results, res)
	}
	// Conflicts whose copy is gone (deleted or renamed by a user, or by
	// a resolution elsewhere) are settled.
	open, _, err := r.st.openConflicts(ctx, id, 1000)
	if err != nil {
		return err
	}
	for _, c := range open {
		row, has, err := ix.Get(ctx, id, c.CopyPath)
		if err != nil {
			return err
		}
		if has && row.Deleted {
			if err := r.st.resolveConflict(ctx, id, c.ID, apiv1.ResolveKeepCurrent, now); err != nil {
				return err
			}
		}
	}
	if err := r.st.pruneConflicts(ctx, id, now.Add(-resolvedConflicts)); err != nil {
		return err
	}
	if err := r.st.pruneActions(ctx, now.Add(-actionResultTTL)); err != nil {
		return err
	}
	if err := r.pruneRetained(ctx, sh, root); err != nil {
		return err
	}
	if err := r.st.pruneDecisions(ctx, id); err != nil {
		return err
	}
	// Figures for heartbeats.
	cs, cn, err := r.st.openConflicts(ctx, id, apiv1.MaxReportedConflicts)
	if err != nil {
		return err
	}
	rs, rn, rb, err := r.st.listRetained(ctx, id, apiv1.MaxReportedVersions)
	if err != nil {
		return err
	}
	rep := apiv1.ShareReport{ConflictCount: cn, VersionCount: rn, RetainedBytes: rb, ActionResults: results}
	for _, c := range cs {
		rep.Conflicts = append(rep.Conflicts, c.ShareConflict)
	}
	for _, v := range rs {
		rep.Versions = append(rep.Versions, v.RetainedVersion)
	}
	if len(rep.ActionResults) == 0 {
		rep.ActionResults = nil
	}
	vs := &r.versions
	vs.mu.Lock()
	vs.init()
	old, had := vs.reports[id]
	vs.reports[id] = rep
	vs.mu.Unlock()
	if r.Nudge != nil && (!had || len(old.ActionResults) != len(rep.ActionResults) || old.ConflictCount != rep.ConflictCount ||
		old.VersionCount != rep.VersionCount) {
		r.Nudge()
	}
	return nil
}

// fileVersions lists this member's current versions of share's paths
// that matter most (PG3): open conflicts and their copies, retained
// paths, then the most recently changed files, at most
// MaxReportedFileVersions, each with the last decision taken there.
func (r *Replicator) fileVersions(ctx context.Context, ix *inventory.Index, share, self string) ([]apiv1.FileVersion, error) {
	maxN := apiv1.MaxReportedFileVersions
	var order []string
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] && len(order) < maxN {
			seen[p] = true
			order = append(order, p)
		}
	}
	vs := &r.versions
	vs.mu.Lock()
	vs.init()
	rep := vs.reports[share]
	vs.mu.Unlock()
	for _, c := range rep.Conflicts {
		add(c.Path)
		add(c.CopyPath)
	}
	for _, v := range rep.Versions {
		add(v.Path)
	}
	recent, err := ix.Recent(ctx, share, maxN)
	if err != nil {
		return nil, err
	}
	rows := make(map[string]inventory.Row, len(recent))
	for _, row := range recent {
		rows[row.Path] = row
		add(row.Path)
	}
	out := make([]apiv1.FileVersion, 0, len(order))
	for _, p := range order {
		row, ok := rows[p]
		if !ok {
			var has bool
			if row, has, err = ix.Get(ctx, share, p); err != nil {
				return nil, err
			} else if !has {
				continue
			}
		}
		if row.Kind == apiv1.KindDir {
			continue
		}
		fv := apiv1.FileVersion{Path: row.Path, Kind: row.Kind, Deleted: row.Deleted, Version: inventory.ToWire(row.Version, self)}
		if fv.Version == nil {
			fv.Version = apiv1.VersionVector{}
		}
		if !row.Deleted {
			fv.Hash, fv.Size = row.Hash, row.Size
			if row.MtimeNs != 0 {
				t := time.Unix(0, row.MtimeNs).UTC()
				fv.ModTime = &t
			}
		}
		if fv.Decision, err = r.st.decision(ctx, share, p); err != nil {
			return nil, err
		}
		// A local edit since the decision makes it history: the version
		// held now is not what the decision adopted.
		if d := fv.Decision; d != nil && d.Result != nil && d.Result.Compare(fv.Version) != apiv1.VersionEqual {
			fv.Decision = nil
		}
		out = append(out, fv)
	}
	return out, nil
}

// addVersionReport copies share's conflict and retention figures into
// rep (heartbeats).
func (r *Replicator) addVersionReport(rep *apiv1.ShareReport) {
	vs := &r.versions
	vs.mu.Lock()
	defer vs.mu.Unlock()
	vs.init()
	if x, ok := vs.reports[rep.ShareID]; ok {
		rep.Conflicts, rep.ConflictCount = x.Conflicts, x.ConflictCount
		rep.Versions, rep.VersionCount, rep.RetainedBytes = x.Versions, x.VersionCount, x.RetainedBytes
		rep.ActionResults = x.ActionResults
	}
}

// runAction executes one operator action. ok false means a transient
// failure (retry later); otherwise res is the final outcome.
func (r *Replicator) runAction(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, root string, a apiv1.ShareAction, now time.Time) (apiv1.ShareActionResult, bool) {
	res := apiv1.ShareActionResult{ID: a.ID, State: apiv1.ActionDone, At: now.UTC()}
	var err error
	if verr := a.Validate(); verr != nil {
		err = verr
	} else {
		switch a.Kind {
		case apiv1.ActionRestore:
			err = r.restore(ctx, sh, root, a, now)
		case apiv1.ActionResolve:
			err = r.resolve(ctx, ix, sh, root, a, now)
		}
	}
	if err != nil {
		if reasonOf(err) == ReasonLocalChanged || apiv1.CodeOf(err) == apiv1.CodeUnavailable || errors.Is(err, context.Canceled) {
			r.Log.Info("share action waits", "share", sh.ShareID, "action", a.ID, "err", err)
			return res, false
		}
		res.State, res.Message = apiv1.ActionFailed, err.Error()
		r.Log.Warn("share action failed", "share", sh.ShareID, "action", a.ID, "kind", a.Kind, "path", a.Path, "err", err)
		return res, true
	}
	r.Log.Info("share action done", "share", sh.ShareID, "action", a.ID, "kind", a.Kind, "path", a.Path)
	return res, true
}

// restore puts retained version a.VersionID back at a.Path. The stored
// bytes are verified against the recorded hash while they are staged;
// the current file is retained first. The result is a new local edit
// (its vector descends from every version this member knows), so it
// replicates to the other members.
func (r *Replicator) restore(ctx context.Context, sh apiv1.NodeShare, root string, a apiv1.ShareAction, now time.Time) error {
	v, ok, err := r.st.retained(ctx, sh.ShareID, a.VersionID)
	if err != nil {
		return err
	}
	if !ok || v.Path != a.Path {
		return apiv1.Errorf(apiv1.CodeNotFound, "no retained version %s of %s on this member", a.VersionID, a.Path)
	}
	rt, err := os.OpenRoot(root)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "share folder unavailable")
	}
	defer rt.Close()
	tmp, err := stageVerified(rt, retainName(v.ID), v.Hash, v.Size, "restore")
	if err != nil {
		return err
	}
	if err := r.putInPlace(ctx, rt, sh, a.Path, tmp, v.mode, now); err != nil {
		_ = rt.Remove(tmp)
		return err
	}
	return nil
}

// resolve settles conflict a.ConflictID: keep both (the copy stays a
// normal file), keep the current version (the copy is retained and
// deleted) or keep the copy (verified, it replaces the current version,
// which is retained). The changes replicate as normal edits.
func (r *Replicator) resolve(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, root string, a apiv1.ShareAction, now time.Time) error {
	c, ok, err := r.st.conflict(ctx, sh.ShareID, a.ConflictID)
	if err != nil {
		return err
	}
	if !ok || c.Path != a.Path {
		return apiv1.Errorf(apiv1.CodeNotFound, "no conflict %s at %s on this member", a.ConflictID, a.Path)
	}
	if c.resolvedNs != 0 {
		return nil // settled already
	}
	if a.Resolution == apiv1.ResolveKeepBoth {
		return r.st.resolveConflict(ctx, sh.ShareID, c.ID, a.Resolution, now)
	}
	rt, err := os.OpenRoot(root)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "share folder unavailable")
	}
	defer rt.Close()
	cp := filepath.FromSlash(c.CopyPath)
	fi, err := rt.Lstat(cp)
	if errors.Is(err, fs.ErrNotExist) {
		if a.Resolution == apiv1.ResolveKeepCopy {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "conflict copy %s no longer exists", c.CopyPath)
		}
		return r.st.resolveConflict(ctx, sh.ShareID, c.ID, a.Resolution, now)
	}
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot inspect "+c.CopyPath)
	}
	if !fi.Mode().IsRegular() {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "conflict copy %s is no longer a file", c.CopyPath)
	}
	switch a.Resolution {
	case apiv1.ResolveKeepCurrent:
		h, _, err := hashWithin(rt, cp)
		if err != nil {
			return apiv1.Wrap(apiv1.CodeUnavailable, err, "read "+c.CopyPath)
		}
		if h != c.CopyHash {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "conflict copy %s was edited since the conflict; resolve it by hand", c.CopyPath)
		}
		cpRow, _, err := ix.Get(ctx, sh.ShareID, c.CopyPath)
		if err != nil {
			return err
		}
		_, undo, err := r.retainFile(ctx, rt, sh, c.CopyPath, h, apiv1.RetainedRestored, restoredDecision(cpRow, r.selfID(), now))
		if err != nil {
			return err
		}
		if err := rt.Remove(cp); err != nil {
			undo()
			return apiv1.Wrap(apiv1.CodeUnavailable, err, "delete "+c.CopyPath)
		}
	case apiv1.ResolveKeepCopy:
		tmp, err := stageVerified(rt, cp, c.CopyHash, c.CopySize, "resolve")
		if err != nil {
			if reasonOf(err) == ReasonCorrupt {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "conflict copy %s was edited since the conflict; resolve it by hand", c.CopyPath)
			}
			return err
		}
		if err := r.putInPlace(ctx, rt, sh, c.Path, tmp, uint32(fi.Mode().Perm()), now); err != nil {
			_ = rt.Remove(tmp)
			return err
		}
		if err := rt.Remove(cp); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return apiv1.Wrap(apiv1.CodeUnavailable, err, "delete "+c.CopyPath)
		}
	}
	return r.st.resolveConflict(ctx, sh.ShareID, c.ID, a.Resolution, now)
}

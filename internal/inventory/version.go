package inventory

import (
	"context"
	"database/sql"
	"errors"
	"time"

	apiv1 "meridian/api/v1"
)

// Version vectors (card 24). Every entry carries the vector of the
// version it holds. The index stores this node's own counter under SelfKey
// (the index scans before the node has an ID); exports substitute the
// node ID and callers handing in peers' vectors map it back.
//
// A visible content change (kind, hash or symlink target, or a deletion)
// bumps the own counter; metadata-only changes (mtime, mode) keep the
// vector. A change the replicator announced with Expect (a verified peer
// version it is about to put in place, or a peer's deletion it applies)
// adopts that version's vector instead, so replicated content is never
// mistaken for a local edit.

// SelfKey is this node's key in stored version vectors.
const SelfKey = "."

// now is the clock own counters are bumped against (tests replace it).
var now = time.Now

// bump returns v with the own counter advanced. The counter is at least
// the current Unix time in seconds, so a node whose index was rebuilt
// (losing its counters) still produces versions above the ones peers
// already hold from it.
func bump(v apiv1.VersionVector) apiv1.VersionVector {
	out := v.Merge(nil)
	out[SelfKey] = max(out[SelfKey]+1, uint64(now().Unix()))
	return out
}

// ToWire replaces SelfKey with self.
func ToWire(v apiv1.VersionVector, self string) apiv1.VersionVector {
	if len(v) == 0 {
		return nil
	}
	out := make(apiv1.VersionVector, len(v))
	for k, n := range v {
		if k == SelfKey {
			k = self
		}
		out[k] = max(out[k], n)
	}
	return out
}

// FromWire replaces self with SelfKey.
func FromWire(v apiv1.VersionVector, self string) apiv1.VersionVector {
	out := make(apiv1.VersionVector, len(v))
	for k, n := range v {
		if k == self {
			k = SelfKey
		}
		out[k] = max(out[k], n)
	}
	return out
}

func parseVersion(s string) apiv1.VersionVector {
	v, err := apiv1.ParseVersionVector(s)
	if err != nil {
		return apiv1.VersionVector{}
	}
	return v
}

// Content identifies what a version holds, for Expect and SetVersion.
type Content struct {
	Kind    apiv1.EntryKind
	Hash    string // files
	Deleted bool
}

func (c Content) matches(kind apiv1.EntryKind, hash string, deleted bool) bool {
	if c.Deleted || deleted {
		return c.Deleted == deleted
	}
	return c.Kind == kind && (kind != apiv1.KindFile || c.Hash == hash)
}

// Expect announces that path is about to hold c with version v (in wire
// form, self is this node's ID): the next commit of path adopts v if the
// committed content matches c. A later announcement replaces an earlier
// one; a mismatching commit drops it.
func (ix *Index) Expect(ctx context.Context, shareID, path string, c Content, v apiv1.VersionVector, self string) error {
	ix.wmu.Lock()
	defer ix.wmu.Unlock()
	_, err := ix.db.ExecContext(ctx, `INSERT INTO expect (share_id, path, kind, hash, deleted, version) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (share_id, path) DO UPDATE SET kind = excluded.kind, hash = excluded.hash, deleted = excluded.deleted, version = excluded.version`,
		shareID, path, string(c.Kind), c.Hash, boolInt(c.Deleted), FromWire(v, self).String())
	return err
}

// Unexpect withdraws an announcement (the change did not happen).
func (ix *Index) Unexpect(ctx context.Context, shareID, path string) error {
	ix.wmu.Lock()
	defer ix.wmu.Unlock()
	_, err := ix.db.ExecContext(ctx, `DELETE FROM expect WHERE share_id = ? AND path = ?`, shareID, path)
	return err
}

// SetVersion replaces path's version vector with v (wire form) if the
// entry still holds c. It records knowledge only (two members that hold
// the same content merge their histories), so it neither advances the
// generation nor changes the entry's seq. ok is false when the entry
// changed.
func (ix *Index) SetVersion(ctx context.Context, shareID, path string, c Content, v apiv1.VersionVector, self string) (bool, error) {
	ix.wmu.Lock()
	defer ix.wmu.Unlock()
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var kind, hash string
	var del int
	err = tx.QueryRowContext(ctx, `SELECT kind, hash, deleted FROM entries WHERE share_id = ? AND path = ?`, shareID, path).Scan(&kind, &hash, &del)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !c.matches(apiv1.EntryKind(kind), hash, del == 1) {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE entries SET version = ? WHERE share_id = ? AND path = ?`,
		FromWire(v, self).String(), shareID, path); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// nextVersion decides the vector a commit gives path: an announced
// version whose content matches, the old vector for a metadata-only
// change, otherwise the old vector bumped. The announcement is consumed.
func nextVersion(ctx context.Context, tx *sql.Tx, shareID, path string, kind apiv1.EntryKind, hash, target string, deleted bool) (string, error) {
	var ek, eh, ev string
	var ed int
	err := tx.QueryRowContext(ctx, `SELECT kind, hash, deleted, version FROM expect WHERE share_id = ? AND path = ?`, shareID, path).Scan(&ek, &eh, &ed, &ev)
	switch {
	case err == nil:
		if _, err := tx.ExecContext(ctx, `DELETE FROM expect WHERE share_id = ? AND path = ?`, shareID, path); err != nil {
			return "", err
		}
		if (Content{Kind: apiv1.EntryKind(ek), Hash: eh, Deleted: ed == 1}).matches(kind, hash, deleted) {
			return ev, nil
		}
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	var ok, oh, ot, ov string
	var od int
	err = tx.QueryRowContext(ctx, `SELECT kind, hash, target, deleted, version FROM entries WHERE share_id = ? AND path = ?`, shareID, path).Scan(&ok, &oh, &ot, &od, &ov)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return bump(nil).String(), nil
	case err != nil:
		return "", err
	}
	if (od == 1) == deleted && (deleted || (apiv1.EntryKind(ok) == kind && oh == hash && ot == target)) {
		return ov, nil
	}
	return bump(parseVersion(ov)).String(), nil
}

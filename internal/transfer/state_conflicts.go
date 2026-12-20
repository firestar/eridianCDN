package transfer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	apiv1 "eridian/api/v1"
)

// Card 24 state: peers' tombstones and version vectors, detected
// conflicts, retained versions and executed operator actions.
var conflictStateSQL = []string{
	// Peers' vectors (wire form). Rows from before vectors existed are
	// dropped with the peers' generations, forcing a full resync.
	`ALTER TABLE remote ADD COLUMN version TEXT NOT NULL DEFAULT ''`,
	`DELETE FROM remote`,
	`DELETE FROM peers`,
	// remote_deleted: peers' tombstones (deletions to propagate).
	`CREATE TABLE remote_deleted (
		share_id TEXT NOT NULL,
		path     TEXT NOT NULL,
		node_id  TEXT NOT NULL,
		kind     TEXT NOT NULL,
		version  TEXT NOT NULL,
		PRIMARY KEY (share_id, path, node_id)
	) WITHOUT ROWID`,
	`CREATE INDEX remote_deleted_node ON remote_deleted (share_id, node_id)`,
	// conflicts: losing versions this member kept as conflict copies.
	`CREATE TABLE conflicts (
		share_id    TEXT NOT NULL,
		id          TEXT NOT NULL,
		path        TEXT NOT NULL,
		copy_path   TEXT NOT NULL,
		copy_hash   TEXT NOT NULL,
		copy_size   INTEGER NOT NULL,
		winner_hash TEXT NOT NULL,
		detected_ns INTEGER NOT NULL,
		resolved_ns INTEGER NOT NULL DEFAULT 0,
		resolution  TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (share_id, id)
	) WITHOUT ROWID`,
	`CREATE INDEX conflicts_open ON conflicts (share_id, resolved_ns, detected_ns)`,
	// retained: replaced and deleted versions kept under
	// <root>/RetainDir/<id>.
	`CREATE TABLE retained (
		share_id    TEXT NOT NULL,
		id          TEXT NOT NULL,
		path        TEXT NOT NULL,
		hash        TEXT NOT NULL,
		size        INTEGER NOT NULL,
		mode        INTEGER NOT NULL,
		mtime_ns    INTEGER NOT NULL,
		reason      TEXT NOT NULL,
		retained_ns INTEGER NOT NULL,
		PRIMARY KEY (share_id, id)
	) WITHOUT ROWID`,
	`CREATE INDEX retained_path ON retained (share_id, path, retained_ns)`,
	`CREATE INDEX retained_age ON retained (share_id, retained_ns)`,
	// actions: operator actions executed here (each runs once).
	`CREATE TABLE actions (
		share_id TEXT NOT NULL,
		id       TEXT NOT NULL,
		state    TEXT NOT NULL,
		message  TEXT NOT NULL,
		at_ns    INTEGER NOT NULL,
		PRIMARY KEY (share_id, id)
	) WITHOUT ROWID`,
}

// decisionStateSQL (PG3): the rule behind each conflict and retained
// version (JSON apiv1.VersionDecision, "" when unknown), and the last
// rule applied per path (bounded by pruneDecisions).
var decisionStateSQL = []string{
	`ALTER TABLE conflicts ADD COLUMN decision TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE retained ADD COLUMN decision TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE decisions (
		share_id TEXT NOT NULL,
		path     TEXT NOT NULL,
		at_ns    INTEGER NOT NULL,
		data     TEXT NOT NULL,
		PRIMARY KEY (share_id, path)
	) WITHOUT ROWID`,
	`CREATE INDEX decisions_age ON decisions (share_id, at_ns)`,
}

// maxDecisionVectorKeys bounds the vector entries one reported decision
// carries; a decision over vectors naming more nodes keeps its rule only.
const maxDecisionVectorKeys = 96

// encodeDecision is the stored form of d ("" for nil).
func encodeDecision(d *apiv1.VersionDecision) string {
	if d == nil {
		return ""
	}
	b, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	return string(b)
}

// decodeDecision decodes a stored decision, bounding its vectors.
func decodeDecision(s string) *apiv1.VersionDecision {
	if s == "" {
		return nil
	}
	var d apiv1.VersionDecision
	if json.Unmarshal([]byte(s), &d) != nil || !d.Rule.Valid() {
		return nil
	}
	if len(d.Local)+len(d.Peer)+len(d.Result) > maxDecisionVectorKeys {
		d.Local, d.Peer, d.Result = nil, nil, nil
	}
	return &d
}

// recordDecision remembers the last rule applied at path.
func (s *state) recordDecision(ctx context.Context, share, path string, d *apiv1.VersionDecision) error {
	if d == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO decisions (share_id, path, at_ns, data) VALUES (?, ?, ?, ?)
		ON CONFLICT (share_id, path) DO UPDATE SET at_ns = excluded.at_ns, data = excluded.data`,
		share, path, d.At.UnixNano(), encodeDecision(d))
	return err
}

// dropDecision forgets the decision at path recorded at (an undone change).
func (s *state) dropDecision(ctx context.Context, share, path string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM decisions WHERE share_id = ? AND path = ? AND at_ns = ?`, share, path, at.UnixNano())
	return err
}

// decision returns the last decision at path, nil when none is kept.
func (s *state) decision(ctx context.Context, share, path string) (*apiv1.VersionDecision, error) {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM decisions WHERE share_id = ? AND path = ?`, share, path).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return decodeDecision(data), err
}

// maxDecisions bounds the per-path decisions kept per share.
const maxDecisions = 2000

// pruneDecisions keeps the newest maxDecisions decisions of share.
func (s *state) pruneDecisions(ctx context.Context, share string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM decisions WHERE share_id = ? AND at_ns < coalesce((SELECT at_ns FROM decisions
		WHERE share_id = ? ORDER BY at_ns DESC LIMIT 1 OFFSET ?), 0)`, share, share, maxDecisions-1)
	return err
}

// peerVersion is the stored form of a peer entry's vector.
func peerVersion(e apiv1.InventoryEntry, peer string) string { return e.Version.String() }

// storedVector decodes a stored peer vector; a peer that predates vectors
// counts as one change of its own.
func storedVector(s, peer string) apiv1.VersionVector {
	v, err := apiv1.ParseVersionVector(s)
	if err != nil || len(v) == 0 {
		return apiv1.VersionVector{peer: 1}
	}
	return v
}

func putPeerTombstone(ctx context.Context, tx *sql.Tx, share, peer string, e apiv1.InventoryEntry) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO remote_deleted (share_id, path, node_id, kind, version) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (share_id, path, node_id) DO UPDATE SET kind = excluded.kind, version = excluded.version`,
		share, e.Path, peer, string(e.Kind), peerVersion(e, peer)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, markPending, share, e.Path)
	return err
}

// clearPeerTombstones forgets peer's tombstones before a full inventory
// replaces its entries; paths they covered are re-evaluated.
func clearPeerTombstones(ctx context.Context, tx *sql.Tx, share, peer string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO pending (share_id, path) SELECT share_id, path FROM remote_deleted
		WHERE share_id = ? AND node_id = ? ON CONFLICT (share_id, path) DO UPDATE SET mark = pending.mark + 1`, share, peer); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM remote_deleted WHERE share_id = ? AND node_id = ?`, share, peer)
	return err
}

// peerTombstones lists peers' deletions of path.
func (s *state) peerTombstones(ctx context.Context, share, path string) ([]version, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT node_id, kind, version FROM remote_deleted WHERE share_id = ? AND path = ?`, share, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []version
	for rows.Next() {
		var v version
		var kind, vec string
		if err := rows.Scan(&v.node, &kind, &vec); err != nil {
			return nil, err
		}
		v.kind, v.deleted, v.vec = apiv1.EntryKind(kind), true, storedVector(vec, v.node)
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- conflicts ----

type conflictRow struct {
	apiv1.ShareConflict
	resolvedNs int64
}

// addConflict records a conflict copy (idempotent per ID; re-detecting a
// resolved one reopens it).
func (s *state) addConflict(ctx context.Context, share string, c apiv1.ShareConflict) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO conflicts (share_id, id, path, copy_path, copy_hash, copy_size, winner_hash, detected_ns, decision)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (share_id, id) DO UPDATE SET winner_hash = excluded.winner_hash,
		decision = excluded.decision, resolved_ns = 0, resolution = '' WHERE conflicts.resolved_ns <> 0`,
		share, c.ID, c.Path, c.CopyPath, c.CopyHash, c.CopySize, c.WinnerHash, c.DetectedAt.UnixNano(), encodeDecision(c.Decision))
	return err
}

func scanConflict(r interface{ Scan(...any) error }) (conflictRow, error) {
	var c conflictRow
	var det int64
	var dec string
	err := r.Scan(&c.ID, &c.Path, &c.CopyPath, &c.CopyHash, &c.CopySize, &c.WinnerHash, &det, &c.resolvedNs, &dec)
	c.DetectedAt = time.Unix(0, det).UTC()
	c.Decision = decodeDecision(dec)
	return c, err
}

const conflictCols = `id, path, copy_path, copy_hash, copy_size, winner_hash, detected_ns, resolved_ns, decision`

// conflict returns one conflict.
func (s *state) conflict(ctx context.Context, share, id string) (conflictRow, bool, error) {
	c, err := scanConflict(s.db.QueryRowContext(ctx, `SELECT `+conflictCols+` FROM conflicts WHERE share_id = ? AND id = ?`, share, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

// openConflicts lists up to limit open conflicts, newest first, and how
// many are open.
func (s *state) openConflicts(ctx context.Context, share string, limit int) ([]conflictRow, int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM conflicts WHERE share_id = ? AND resolved_ns = 0`, share).Scan(&n); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+conflictCols+` FROM conflicts WHERE share_id = ? AND resolved_ns = 0
		ORDER BY detected_ns DESC, id LIMIT ?`, share, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []conflictRow
	for rows.Next() {
		c, err := scanConflict(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, n, rows.Err()
}

func (s *state) resolveConflict(ctx context.Context, share, id string, how apiv1.ConflictResolution, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE conflicts SET resolved_ns = ?, resolution = ? WHERE share_id = ? AND id = ? AND resolved_ns = 0`,
		now.UnixNano(), string(how), share, id)
	return err
}

// pruneConflicts forgets conflicts resolved before cutoff.
func (s *state) pruneConflicts(ctx context.Context, share string, cutoff time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM conflicts WHERE share_id = ? AND resolved_ns <> 0 AND resolved_ns < ?`, share, cutoff.UnixNano())
	return err
}

// ---- retained versions ----

type retainedRow struct {
	apiv1.RetainedVersion
	mode uint32
}

func (s *state) addRetained(ctx context.Context, share string, r retainedRow) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO retained (share_id, id, path, hash, size, mode, mtime_ns, reason, retained_ns, decision)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, share, r.ID, r.Path, r.Hash, r.Size, int64(r.mode), r.ModTime.UnixNano(),
		string(r.Reason), r.RetainedAt.UnixNano(), encodeDecision(r.Decision))
	return err
}

const retainedCols = `id, path, hash, size, mode, mtime_ns, reason, retained_ns, decision`

func scanRetained(r interface{ Scan(...any) error }) (retainedRow, error) {
	var x retainedRow
	var mode, mt, at int64
	var reason, dec string
	err := r.Scan(&x.ID, &x.Path, &x.Hash, &x.Size, &mode, &mt, &reason, &at, &dec)
	x.mode, x.Reason = uint32(mode), apiv1.RetainedReason(reason)
	x.ModTime, x.RetainedAt = time.Unix(0, mt).UTC(), time.Unix(0, at).UTC()
	x.Decision = decodeDecision(dec)
	return x, err
}

func (s *state) retained(ctx context.Context, share, id string) (retainedRow, bool, error) {
	x, err := scanRetained(s.db.QueryRowContext(ctx, `SELECT `+retainedCols+` FROM retained WHERE share_id = ? AND id = ?`, share, id))
	if errors.Is(err, sql.ErrNoRows) {
		return x, false, nil
	}
	return x, err == nil, err
}

func (s *state) dropRetained(ctx context.Context, share, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM retained WHERE share_id = ? AND id = ?`, share, id)
	return err
}

// listRetained returns up to limit retained versions, newest first, with
// the total count and bytes.
func (s *state) listRetained(ctx context.Context, share string, limit int) ([]retainedRow, int, int64, error) {
	var n int
	var b int64
	if err := s.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(size), 0) FROM retained WHERE share_id = ?`, share).Scan(&n, &b); err != nil {
		return nil, 0, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+retainedCols+` FROM retained WHERE share_id = ? ORDER BY retained_ns DESC, id LIMIT ?`, share, limit)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	var out []retainedRow
	for rows.Next() {
		x, err := scanRetained(rows)
		if err != nil {
			return nil, 0, 0, err
		}
		out = append(out, x)
	}
	return out, n, b, rows.Err()
}

// expiredRetained lists the IDs the policy no longer keeps: older than
// days, or beyond the newest versions per path. Zero in either keeps none.
func (s *state) expiredRetained(ctx context.Context, share string, pol apiv1.ShareRetention, now time.Time, limit int) ([]string, error) {
	cutoff := now.Add(-time.Duration(pol.Days) * 24 * time.Hour).UnixNano()
	if pol.Days <= 0 || pol.Versions <= 0 {
		cutoff, pol.Versions = now.UnixNano()+1, 0
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM (
		SELECT id, retained_ns, row_number() OVER (PARTITION BY path ORDER BY retained_ns DESC, id) AS rn
		FROM retained WHERE share_id = ?) WHERE retained_ns < ? OR rn > ? LIMIT ?`, share, cutoff, pol.Versions, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// retainedIDs lists every retained ID of share (orphan sweep).
func (s *state) retainedIDs(ctx context.Context, share string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM retained WHERE share_id = ?`, share)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// ---- actions ----

func (s *state) actionResult(ctx context.Context, share, id string) (apiv1.ShareActionResult, bool, error) {
	r := apiv1.ShareActionResult{ID: id}
	var st string
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT state, message, at_ns FROM actions WHERE share_id = ? AND id = ?`, share, id).Scan(&st, &r.Message, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	r.State, r.At = apiv1.ShareActionState(st), time.Unix(0, at).UTC()
	return r, err == nil, err
}

func (s *state) recordAction(ctx context.Context, share string, r apiv1.ShareActionResult) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO actions (share_id, id, state, message, at_ns) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (share_id, id) DO NOTHING`, share, r.ID, string(r.State), r.Message, r.At.UnixNano())
	return err
}

// pruneActions forgets results older than cutoff (the controller has
// long seen them).
func (s *state) pruneActions(ctx context.Context, cutoff time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM actions WHERE at_ns < ?`, cutoff.UnixNano())
	return err
}

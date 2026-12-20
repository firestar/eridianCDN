package transfer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	apiv1 "eridian/api/v1"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

// StateFile is the replication state database inside <data_dir>/node.
const StateFile = "transfer.db"

const stateVersion = 6

// StateVersion is the replication state schema this build reads and writes.
const StateVersion = stateVersion

// stateSQL holds each schema version's statements; a database at version
// v runs stateSQL[v:] (append only).
var stateSQL = [][]string{{
	// peers: the last inventory generation applied per (share, peer).
	`CREATE TABLE peers (
		share_id   TEXT NOT NULL,
		node_id    TEXT NOT NULL,
		generation INTEGER NOT NULL,
		synced_ns  INTEGER NOT NULL,
		PRIMARY KEY (share_id, node_id)
	) WITHOUT ROWID`,
	// remote: every live file and directory each polled peer holds.
	`CREATE TABLE remote (
		share_id TEXT NOT NULL,
		path     TEXT NOT NULL,
		node_id  TEXT NOT NULL,
		kind     TEXT NOT NULL,
		size     INTEGER NOT NULL,
		mode     INTEGER NOT NULL,
		mtime_ns INTEGER NOT NULL,
		hash     TEXT NOT NULL,
		PRIMARY KEY (share_id, path, node_id)
	) WITHOUT ROWID`,
	`CREATE INDEX remote_node ON remote (share_id, node_id)`,
	// pending: paths to (re)evaluate, durable across restarts, with
	// per-path retry backoff.
	`CREATE TABLE pending (
		share_id TEXT NOT NULL,
		path     TEXT NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		next_ns  INTEGER NOT NULL DEFAULT 0,
		error    TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (share_id, path)
	) WITHOUT ROWID`,
	`CREATE INDEX pending_due ON pending (share_id, next_ns)`,
}, {
	// Placement (card 12). surplus: local copies placement no longer
	// assigns here, kept until the designated holders are verified, since
	// since_ns (reset when the version changes).
	`CREATE TABLE surplus (
		share_id TEXT NOT NULL,
		path     TEXT NOT NULL,
		hash     TEXT NOT NULL,
		since_ns INTEGER NOT NULL,
		PRIMARY KEY (share_id, path)
	) WITHOUT ROWID`,
	`CREATE INDEX surplus_since ON surplus (share_id, since_ns)`,
	// evicted: versions this node dropped as surplus. Unlike a user
	// deletion, such a tombstone does not stop the node from fetching the
	// version again when placement assigns it back.
	`CREATE TABLE evicted (
		share_id TEXT NOT NULL,
		path     TEXT NOT NULL,
		hash     TEXT NOT NULL,
		at_ns    INTEGER NOT NULL,
		PRIMARY KEY (share_id, path)
	) WITHOUT ROWID`,
}, conflictStateSQL, // version 3: card 24 (state_conflicts.go)
	decisionStateSQL, // version 4: PG3 decisions (state_conflicts.go)
	catchupStateSQL,  // version 5: PG7 catch-up (catchup.go)
	{
		// version 6: pending.mark counts re-marks, so finishing an
		// evaluation or transfer does not drop a path a peer inventory
		// marked again meanwhile (done/retry match the mark read).
		`ALTER TABLE pending ADD COLUMN mark INTEGER NOT NULL DEFAULT 0`,
	},
}

// state is the node-local replication database: what each peer holds and
// which paths still need work. Content never goes here.
type state struct {
	db *sql.DB
}

func openState(path string) (*state, error) {
	if strings.ContainsAny(path, "?#") {
		return nil, fmt.Errorf("transfer: state path %q must not contain '?' or '#'", path)
	}
	db, err := sql.Open("sqlite", path+"?_busy_timeout=10000&_journal_mode=WAL&_synchronous=NORMAL")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; statements are short
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		db.Close()
		return nil, err
	}
	switch {
	case v == stateVersion:
		return &state{db: db}, nil
	case v > stateVersion:
		db.Close()
		return nil, fmt.Errorf("transfer: state schema %d is newer than supported %d", v, stateVersion)
	case v > 0:
		// Upgrading existing state: keep a copy at the old schema first,
		// so the older release can be reinstalled (node rollback in
		// docs/backup-upgrade-recovery.md). A failed copy aborts with the
		// schema untouched.
		if err := preUpgradeCopy(db, path, v); err != nil {
			db.Close()
			return nil, err
		}
	}
	tx, err := db.Begin()
	if err != nil {
		db.Close()
		return nil, err
	}
	defer tx.Rollback()
	for _, step := range stateSQL[v:] {
		for _, s := range step {
			if _, err := tx.Exec(s); err != nil {
				db.Close()
				return nil, err
			}
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, stateVersion)); err != nil {
		db.Close()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		db.Close()
		return nil, err
	}
	return &state{db: db}, nil
}

func (s *state) close() error { return s.db.Close() }

// PreUpgradeName is the copy of the state database at schema v written
// before migrating it: <data_dir>/node/transfer.db.pre-upgrade-v<v>.
func PreUpgradeName(path string, v int) string {
	return fmt.Sprintf("%s.pre-upgrade-v%d", path, v)
}

// preUpgradeCopy writes a consistent copy of db (schema v) next to path
// with VACUUM INTO (one read snapshot, no WAL), replacing an earlier copy
// of the same schema only once the new one is complete and synced.
func preUpgradeCopy(db *sql.DB, path string, v int) (err error) {
	dst := PreUpgradeName(path, v)
	tmp := dst + ".tmp"
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("transfer: pre-upgrade copy of state schema %d: %w", v, err)
	}
	f.Close()
	defer func() {
		if err != nil {
			os.Remove(tmp)
			err = fmt.Errorf("transfer: pre-upgrade copy of state schema %d failed; state left at schema %d: %w", v, v, err)
		}
	}()
	if _, err := db.Exec(`VACUUM INTO ?`, tmp); err != nil {
		return err
	}
	if f, err = os.OpenFile(tmp, os.O_RDWR, 0); err != nil {
		return err
	}
	serr := f.Sync()
	f.Close()
	if serr != nil {
		return serr
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(dst)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

func (s *state) generation(ctx context.Context, share, peer string) (uint64, error) {
	var g int64
	err := s.db.QueryRowContext(ctx, `SELECT generation FROM peers WHERE share_id = ? AND node_id = ?`, share, peer).Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return uint64(g), err
}

// dropPeer forgets everything about peer in share (it left the share or
// must be resynced in full).
func (s *state) dropPeer(ctx context.Context, share, peer string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM remote WHERE share_id = ? AND node_id = ?`, `DELETE FROM remote_deleted WHERE share_id = ? AND node_id = ?`,
		`DELETE FROM peers WHERE share_id = ? AND node_id = ?`} {
		if _, err := tx.ExecContext(ctx, q, share, peer); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// dropShare forgets a share this node no longer receives.
func (s *state) dropShare(ctx context.Context, share string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range []string{"remote", "remote_deleted", "peers", "pending", "surplus", "evicted", "decisions"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+t+` WHERE share_id = ?`, share); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// known lists the (share, peer) pairs with state.
func (s *state) known(ctx context.Context) (map[string]map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT share_id, node_id FROM peers UNION SELECT DISTINCT share_id, '' FROM pending
		UNION SELECT DISTINCT share_id, '' FROM surplus`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var sh, n string
		if err := rows.Scan(&sh, &n); err != nil {
			return nil, err
		}
		if out[sh] == nil {
			out[sh] = map[string]bool{}
		}
		if n != "" {
			out[sh][n] = true
		}
	}
	return out, rows.Err()
}

// maxInventoryEntries bounds one inventory document.
const maxInventoryEntries = 10_000_000

// applyInventory reads a peer's inventory document from r and applies it
// in one transaction: a full document replaces the peer's entries, a delta
// must start at the generation held. Every changed path becomes pending.
// Memory stays bounded per entry.
func (s *state) applyInventory(ctx context.Context, r io.Reader, share, peer string, haveGen uint64, now time.Time) (uint64, int, error) {
	dec := json.NewDecoder(r)
	var head apiv1.Inventory
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return 0, 0, invalidInventory("not a JSON object")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	// PG7: the peer's index sequence applied so far, to count the
	// intermediate versions this inventory skips.
	var oldSeq, maxSeq uint64
	var above int64
	if err := tx.QueryRowContext(ctx, `SELECT seq FROM peers WHERE share_id = ? AND node_id = ?`, share, peer).Scan(&oldSeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, err
	}
	sawEntries, count := false, 0
	headerChecked := false
	checkHeader := func() error {
		if headerChecked {
			return nil
		}
		headerChecked = true
		if err := apiv1.CheckSchema(head.Schema, apiv1.SchemaInventory); err != nil {
			return err
		}
		switch {
		case head.NodeID != peer || head.ShareID != share:
			return invalidInventory("inventory is for another node or share")
		case head.Generation == 0:
			return invalidInventory("generation must be >= 1")
		case !head.Full && head.BaseGeneration != haveGen:
			return invalidInventory(fmt.Sprintf("delta base %d does not match held generation %d", head.BaseGeneration, haveGen))
		case !head.Full && head.BaseGeneration >= head.Generation:
			return invalidInventory("delta base must be below generation")
		}
		if head.Full {
			if err := clearPeerTombstones(ctx, tx, share, peer); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM remote WHERE share_id = ? AND node_id = ?`, share, peer); err != nil {
				return err
			}
		}
		return nil
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return 0, 0, invalidInventory(err.Error())
		}
		key, _ := t.(string)
		var dst any
		switch key {
		case "schema":
			dst = &head.Schema
		case "node_id":
			dst = &head.NodeID
		case "share_id":
			dst = &head.ShareID
		case "generation":
			dst = &head.Generation
		case "full":
			dst = &head.Full
		case "base_generation":
			dst = &head.BaseGeneration
		case "scanned_at":
			dst = &head.ScannedAt
		case "tombstones":
			dst = &head.Tombstones
		case "seq":
			dst = &head.Seq
		case "entries":
			if err := checkHeader(); err != nil {
				return 0, 0, err
			}
			if t, err := dec.Token(); err != nil || t != json.Delim('[') {
				return 0, 0, invalidInventory("entries must be an array")
			}
			for dec.More() {
				var e apiv1.InventoryEntry
				if err := dec.Decode(&e); err != nil {
					return 0, 0, invalidInventory(err.Error())
				}
				if err := e.Validate(); err != nil {
					return 0, 0, err
				}
				if head.Full && e.Deleted && !head.Tombstones {
					return 0, 0, invalidInventory("full inventory must not contain tombstones")
				}
				if count++; count > maxInventoryEntries {
					return 0, 0, invalidInventory("too many entries")
				}
				if err := applyEntry(ctx, tx, share, peer, e); err != nil {
					return 0, 0, err
				}
				maxSeq = max(maxSeq, e.Seq)
				if e.Seq > oldSeq {
					above++
				}
				if err := ctx.Err(); err != nil {
					return 0, 0, err
				}
			}
			if _, err := dec.Token(); err != nil {
				return 0, 0, invalidInventory(err.Error())
			}
			sawEntries = true
			continue
		default:
			var skip json.RawMessage
			dst = &skip
		}
		if err := dec.Decode(dst); err != nil {
			return 0, 0, invalidInventory(err.Error())
		}
	}
	if _, err := dec.Token(); err != nil {
		return 0, 0, invalidInventory("truncated document")
	}
	if !sawEntries {
		return 0, 0, invalidInventory("entries missing")
	}
	newSeq := max(head.Seq, maxSeq)
	if !head.Full {
		newSeq = max(newSeq, oldSeq)
	}
	var skipped int64
	if oldSeq > 0 && newSeq > oldSeq && (!head.Full || head.Tombstones) {
		// Every change the peer recorded after oldSeq is one version; the
		// paths listed above oldSeq are the latest of them. The rest were
		// replaced on the peer before this node saw them.
		skipped = max(int64(newSeq-oldSeq)-above, 0)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO peers (share_id, node_id, generation, synced_ns, seq, skipped) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (share_id, node_id) DO UPDATE SET generation = excluded.generation, synced_ns = excluded.synced_ns,
		seq = excluded.seq, skipped = peers.skipped + excluded.skipped`,
		share, peer, int64(head.Generation), now.UnixNano(), int64(newSeq), skipped); err != nil {
		return 0, 0, err
	}
	return head.Generation, count, tx.Commit()
}

func invalidInventory(msg string) error {
	return apiv1.NewError(apiv1.CodeUnavailable, "peer sent an invalid inventory: "+msg)
}

const markPending = `INSERT INTO pending (share_id, path) VALUES (?, ?)
	ON CONFLICT (share_id, path) DO UPDATE SET attempts = 0, next_ns = 0, error = '', mark = pending.mark + 1`

// markPaths makes the paths of share that some peer holds due now (card
// 40: files lost locally).
func (s *state) markPaths(ctx context.Context, share string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, p := range paths {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pending (share_id, path) SELECT DISTINCT share_id, path FROM remote
			WHERE share_id = ? AND path = ? ON CONFLICT (share_id, path) DO UPDATE SET attempts = 0, next_ns = 0, error = '', mark = pending.mark + 1`, share, p); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func applyEntry(ctx context.Context, tx *sql.Tx, share, peer string, e apiv1.InventoryEntry) error {
	if e.Deleted || e.Kind == apiv1.KindSymlink {
		// Symlinks are not replicated: forget the peer's version. A
		// deletion is kept with its version vector (card 24) and
		// evaluated like any other version.
		if _, err := tx.ExecContext(ctx, `DELETE FROM remote WHERE share_id = ? AND path = ? AND node_id = ?`, share, e.Path, peer); err != nil {
			return err
		}
		if !e.Deleted {
			return nil
		}
		return putPeerTombstone(ctx, tx, share, peer, e)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO remote (share_id, path, node_id, kind, size, mode, mtime_ns, hash, version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (share_id, path, node_id) DO UPDATE SET kind = excluded.kind,
		size = excluded.size, mode = excluded.mode, mtime_ns = excluded.mtime_ns, hash = excluded.hash, version = excluded.version`,
		share, e.Path, peer, string(e.Kind), e.Size, int64(e.Mode), e.ModTime.UnixNano(), e.Hash, peerVersion(e, peer)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM remote_deleted WHERE share_id = ? AND path = ? AND node_id = ?`, share, e.Path, peer); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, markPending, share, e.Path)
	return err
}

// replan marks every path any peer holds in share pending (periodic
// repair of files lost or skipped locally).
func (s *state) replan(ctx context.Context, share string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pending (share_id, path) SELECT share_id, path FROM remote WHERE share_id = ?
		UNION SELECT share_id, path FROM remote_deleted WHERE share_id = ?
		ON CONFLICT (share_id, path) DO NOTHING`, share, share)
	return err
}

type pendingRow struct {
	share, path string
	attempts    int
	// mark is the row's re-mark count when read: done and retry leave a
	// row marked again since (new peer versions) due for another pass.
	mark int64
}

// due returns up to limit pending paths of share whose retry time passed.
func (s *state) due(ctx context.Context, share string, now time.Time, limit int) ([]pendingRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, attempts, mark FROM pending WHERE share_id = ? AND next_ns <= ?
		ORDER BY next_ns, path LIMIT ?`, share, now.UnixNano(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pendingRow
	for rows.Next() {
		r := pendingRow{share: share}
		if err := rows.Scan(&r.path, &r.attempts, &r.mark); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// done drops row's path unless a peer inventory marked it again after
// row was read (then it stays due: the new versions are evaluated next).
func (s *state) done(ctx context.Context, row pendingRow) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pending WHERE share_id = ? AND path = ? AND mark = ?`, row.share, row.path, row.mark)
	return err
}

// retry delays row's path, unless it was marked again since row was read.
func (s *state) retry(ctx context.Context, row pendingRow, attempts int, next time.Time, msg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pending SET attempts = ?, next_ns = ?, error = ? WHERE share_id = ? AND path = ? AND mark = ?`,
		attempts, next.UnixNano(), msg, row.share, row.path, row.mark)
	return err
}

// pendingCount counts the paths still waiting in share.
func (s *state) pendingCount(ctx context.Context, share string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM pending WHERE share_id = ?`, share).Scan(&n)
	return n, err
}

type version struct {
	node    string
	kind    apiv1.EntryKind
	size    int64
	mode    uint32
	mtimeNs int64
	hash    string
	// Card 24: deleted marks a peer tombstone (peerTombstones); vec is
	// the version vector, wire form as stored, local form once
	// localVersions converted it.
	deleted bool
	vec     apiv1.VersionVector
}

// versions lists every peer's version of path.
func (s *state) versions(ctx context.Context, share, path string) ([]version, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT node_id, kind, size, mode, mtime_ns, hash, version FROM remote WHERE share_id = ? AND path = ?`, share, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []version
	for rows.Next() {
		var v version
		var kind, vec string
		var mode int64
		if err := rows.Scan(&v.node, &kind, &v.size, &mode, &v.mtimeNs, &v.hash, &vec); err != nil {
			return nil, err
		}
		v.kind, v.mode = apiv1.EntryKind(kind), uint32(mode)
		v.vec = storedVector(vec, v.node)
		out = append(out, v)
	}
	return out, rows.Err()
}

// stagingInUse lists hashes still pending for share (their partial files
// are kept); used to sweep abandoned staging files.
func (s *state) stagingInUse(ctx context.Context, share string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT r.hash FROM pending p JOIN remote r ON r.share_id = p.share_id AND r.path = p.path
		WHERE p.share_id = ? AND r.kind = 'file'`, share)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = true
	}
	return out, rows.Err()
}

// ---- placement (card 12) ----

// touch records that peer's inventory was confirmed current at now (a 304
// answer), so its versions count as fresh for eviction checks.
func (s *state) touch(ctx context.Context, share, peer string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE peers SET synced_ns = ? WHERE share_id = ? AND node_id = ?`, now.UnixNano(), share, peer)
	return err
}

// peerFile returns the file version (mtime, hash) peer's inventory,
// confirmed current since fresh, lists at path; ok false when it lists
// none or is not fresh.
func (s *state) peerFile(ctx context.Context, share, path, peer string, fresh time.Time) (mtimeNs int64, hash string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT r.mtime_ns, r.hash FROM remote r JOIN peers p ON p.share_id = r.share_id AND p.node_id = r.node_id
		WHERE r.share_id = ? AND r.path = ? AND r.node_id = ? AND r.kind = 'file' AND p.synced_ns >= ?`,
		share, path, peer, fresh.UnixNano()).Scan(&mtimeNs, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	return mtimeNs, hash, err == nil, err
}

// holders lists the polled peers whose inventories, confirmed current
// since fresh, list path as exactly this file version (hash and size):
// verified copies a receiving member can fetch from (card 12b).
func (s *state) holders(ctx context.Context, share, path, hash string, size int64, fresh time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.node_id FROM remote r JOIN peers p ON p.share_id = r.share_id AND p.node_id = r.node_id
		WHERE r.share_id = ? AND r.path = ? AND r.kind = 'file' AND r.hash = ? AND r.size = ? AND p.synced_ns >= ?`,
		share, path, hash, size, fresh.UnixNano())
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

// markSurplus records path (version hash) as surplus since now unless it
// already is with the same hash.
func (s *state) markSurplus(ctx context.Context, share, path, hash string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO surplus (share_id, path, hash, since_ns) VALUES (?, ?, ?, ?)
		ON CONFLICT (share_id, path) DO UPDATE SET hash = excluded.hash, since_ns = excluded.since_ns WHERE surplus.hash <> excluded.hash`,
		share, path, hash, now.UnixNano())
	return err
}

func (s *state) unmarkSurplus(ctx context.Context, share, path string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM surplus WHERE share_id = ? AND path = ?`, share, path)
	return err
}

// clearSurplus forgets every surplus mark of share (placement no longer
// allows evictions there).
func (s *state) clearSurplus(ctx context.Context, share string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM surplus WHERE share_id = ?`, share)
	return err
}

type surplusRow struct {
	path, hash string
}

// surplusDue lists up to limit surplus copies of share marked at or before
// before, oldest first.
func (s *state) surplusDue(ctx context.Context, share string, before time.Time, limit int) ([]surplusRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, hash FROM surplus WHERE share_id = ? AND since_ns <= ? ORDER BY since_ns, path LIMIT ?`,
		share, before.UnixNano(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []surplusRow
	for rows.Next() {
		var r surplusRow
		if err := rows.Scan(&r.path, &r.hash); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *state) surplusCount(ctx context.Context, share string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM surplus WHERE share_id = ?`, share).Scan(&n)
	return n, err
}

// evict records that this node dropped version hash of path as surplus
// and forgets the surplus mark, in one transaction.
func (s *state) evict(ctx context.Context, share, path, hash string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO evicted (share_id, path, hash, at_ns) VALUES (?, ?, ?, ?)
		ON CONFLICT (share_id, path) DO UPDATE SET hash = excluded.hash, at_ns = excluded.at_ns`, share, path, hash, now.UnixNano()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM surplus WHERE share_id = ? AND path = ?`, share, path); err != nil {
		return err
	}
	return tx.Commit()
}

// wasEvicted reports whether this node dropped version hash of path as
// surplus (so its tombstone is not a user deletion).
func (s *state) wasEvicted(ctx context.Context, share, path, hash string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM evicted WHERE share_id = ? AND path = ? AND hash = ?`, share, path, hash).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

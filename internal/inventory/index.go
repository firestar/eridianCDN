package inventory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, CGO-free cross builds

	apiv1 "eridian/api/v1"
)

// IndexFile is the node index file name under <data_dir>/node.
const IndexFile = "inventory.db"

const schemaVersion = 2

// SchemaVersion is the index schema this build reads (PRAGMA user_version).
// The index is a rebuildable cache: deleting it forces a full rescan.
const SchemaVersion = schemaVersion

var schemaSQL = []string{
	`CREATE TABLE shares (
		share_id    TEXT PRIMARY KEY,
		root        TEXT NOT NULL,
		generation  INTEGER NOT NULL DEFAULT 0,
		seq         INTEGER NOT NULL DEFAULT 0,
		delta_floor INTEGER NOT NULL DEFAULT 0,
		complete    INTEGER NOT NULL DEFAULT 0,
		updated_ns  INTEGER NOT NULL DEFAULT 0
	)`,
	// Tombstones keep size, mtime, identity and hash so a rename whose old
	// path is reconciled first can still reuse the hash.
	`CREATE TABLE entries (
		share_id TEXT NOT NULL,
		path     TEXT NOT NULL,
		parent   TEXT NOT NULL,
		kind     TEXT NOT NULL,
		size     INTEGER NOT NULL,
		mode     INTEGER NOT NULL,
		mtime_ns INTEGER NOT NULL,
		ctime_ns INTEGER NOT NULL,
		dev      INTEGER NOT NULL,
		ino      INTEGER NOT NULL,
		hash     TEXT NOT NULL,
		target   TEXT NOT NULL,
		deleted  INTEGER NOT NULL,
		seq      INTEGER NOT NULL,
		gen      INTEGER NOT NULL,
		version  TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (share_id, path)
	) WITHOUT ROWID`,
	`CREATE INDEX entries_parent ON entries (share_id, parent) WHERE deleted = 0`,
	`CREATE INDEX entries_gen ON entries (share_id, gen)`,
	`CREATE INDEX entries_ident ON entries (ino, dev) WHERE ino <> 0`,
	`CREATE TABLE issues (
		share_id TEXT NOT NULL,
		path     TEXT NOT NULL,
		parent   TEXT NOT NULL,
		reason   TEXT NOT NULL,
		detail   TEXT NOT NULL,
		PRIMARY KEY (share_id, path)
	) WITHOUT ROWID`,
	`CREATE INDEX issues_parent ON issues (share_id, parent)`,
	expectSQL,
}

// expectSQL holds versions the replicator announced (Expect, card 24).
const expectSQL = `CREATE TABLE expect (
	share_id TEXT NOT NULL,
	path     TEXT NOT NULL,
	kind     TEXT NOT NULL,
	hash     TEXT NOT NULL,
	deleted  INTEGER NOT NULL,
	version  TEXT NOT NULL,
	PRIMARY KEY (share_id, path)
) WITHOUT ROWID`

// upgradeSQL migrates schema 1 (card 05) to 2 (card 24): existing entries
// get a first own version, so equal content on two members merges and
// different content is a conflict, never a silent overwrite.
var upgradeSQL = []string{
	`ALTER TABLE entries ADD COLUMN version TEXT NOT NULL DEFAULT ''`,
	`UPDATE entries SET version = '.:1'`,
	expectSQL,
}

// Row is one indexed path, including node-local fields that never leave the
// node (ctime, device, inode, parent).
type Row struct {
	Path    string
	Kind    apiv1.EntryKind
	Size    int64
	Mode    uint32
	MtimeNs int64
	CtimeNs int64
	Dev     uint64
	Ino     uint64
	Hash    string
	Target  string
	Deleted bool
	Seq     uint64
	Gen     uint64
	// Version is the stored vector (own counter under SelfKey, card 24).
	Version apiv1.VersionVector
}

// Issue is a path present on disk but excluded from the inventory.
type Issue struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// Change is a hint that a share's inventory advanced to Generation.
type Change struct {
	ShareID    string
	Generation uint64
}

// ShareState is the index bookkeeping for one share.
type ShareState struct {
	ShareID    string
	Root       string
	Generation uint64
	Seq        uint64
	DeltaFloor uint64 // deltas need base_generation >= DeltaFloor
	Complete   bool   // a full scan finished since the root was (re)assigned
	UpdatedAt  time.Time
}

// Index is the node-local SQLite inventory index. Safe for concurrent use;
// writes are serialized in-process and readers see committed snapshots (WAL).
type Index struct {
	db  *sql.DB
	wmu sync.Mutex

	smu  sync.Mutex
	subs map[chan Change]struct{}
}

// Open opens or creates the index at path and migrates its schema.
func Open(path string) (*Index, error) {
	if strings.ContainsAny(path, "?#") {
		return nil, fmt.Errorf("inventory: index path %q must not contain '?' or '#'", path)
	}
	dsn := path + "?_busy_timeout=10000&_journal_mode=WAL&_synchronous=NORMAL&_foreign_keys=1"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	ix := &Index{db: db, subs: map[chan Change]struct{}{}}
	if err := ix.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("inventory: open %s: %w", path, err)
	}
	return ix, nil
}

// Close closes the database.
func (ix *Index) Close() error { return ix.db.Close() }

func (ix *Index) migrate() error {
	var v int
	if err := ix.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	switch {
	case v == schemaVersion:
		return nil
	case v > schemaVersion:
		return fmt.Errorf("index schema version %d is newer than supported %d", v, schemaVersion)
	}
	tx, err := ix.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmts := schemaSQL
	if v == 1 {
		stmts = upgradeSQL
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// Subscribe returns a channel of change hints and a cancel func. Delivery is
// lossy (a slow subscriber misses hints, never blocks the scanner); compare
// Generation against what was last processed.
func (ix *Index) Subscribe() (<-chan Change, func()) {
	ch := make(chan Change, 64)
	ix.smu.Lock()
	ix.subs[ch] = struct{}{}
	ix.smu.Unlock()
	return ch, func() {
		ix.smu.Lock()
		if _, ok := ix.subs[ch]; ok {
			delete(ix.subs, ch)
			close(ch)
		}
		ix.smu.Unlock()
	}
}

func (ix *Index) notify(c Change) {
	ix.smu.Lock()
	defer ix.smu.Unlock()
	for ch := range ix.subs {
		select {
		case ch <- c:
		default:
		}
	}
}

// EnsureShare registers shareID at root. If the share was indexed under a
// different root, its entries are discarded, the generation advances and
// the delta floor moves up so receivers must fetch a full inventory.
func (ix *Index) EnsureShare(ctx context.Context, shareID, root string) error {
	if err := apiv1.ValidateID(shareID, apiv1.PrefixShare); err != nil {
		return err
	}
	ix.wmu.Lock()
	defer ix.wmu.Unlock()
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cur string
	err = tx.QueryRowContext(ctx, `SELECT root FROM shares WHERE share_id = ?`, shareID).Scan(&cur)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT INTO shares (share_id, root) VALUES (?, ?)`, shareID, root)
	case err != nil:
	case cur == root:
		return nil
	default:
		err = resetShare(ctx, tx, shareID, root)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveShare drops a share's entries but keeps its generation counter, so
// a later re-add continues with strictly increasing generations.
func (ix *Index) RemoveShare(ctx context.Context, shareID string) error {
	ix.wmu.Lock()
	defer ix.wmu.Unlock()
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := resetShare(ctx, tx, shareID, ""); err != nil {
		return err
	}
	return tx.Commit()
}

func resetShare(ctx context.Context, tx *sql.Tx, shareID, root string) error {
	for _, q := range []string{`DELETE FROM entries WHERE share_id = ?`, `DELETE FROM issues WHERE share_id = ?`} {
		if _, err := tx.ExecContext(ctx, q, shareID); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE shares SET root = ?, generation = generation + 1,
		delta_floor = generation + 1, complete = 0, updated_ns = ? WHERE share_id = ?`,
		root, time.Now().UnixNano(), shareID)
	return err
}

// Shares lists every share known to the index.
func (ix *Index) Shares(ctx context.Context) ([]ShareState, error) {
	rows, err := ix.db.QueryContext(ctx, `SELECT share_id, root, generation, seq, delta_floor, complete, updated_ns FROM shares ORDER BY share_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShareState
	for rows.Next() {
		s, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Share returns one share's state; apiv1.ErrNotFound-coded if unknown.
func (ix *Index) Share(ctx context.Context, shareID string) (ShareState, error) {
	return shareState(ctx, ix.db, shareID)
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func shareState(ctx context.Context, q queryer, shareID string) (ShareState, error) {
	s, err := scanShare(q.QueryRowContext(ctx, `SELECT share_id, root, generation, seq, delta_floor, complete, updated_ns FROM shares WHERE share_id = ?`, shareID))
	if errors.Is(err, sql.ErrNoRows) {
		return s, apiv1.Errorf(apiv1.CodeNotFound, "share %s is not indexed on this node", shareID)
	}
	return s, err
}

func scanShare(r interface{ Scan(...any) error }) (ShareState, error) {
	var s ShareState
	var gen, seq, floor, updated int64
	var complete int
	if err := r.Scan(&s.ShareID, &s.Root, &gen, &seq, &floor, &complete, &updated); err != nil {
		return s, err
	}
	s.Generation, s.Seq, s.DeltaFloor, s.Complete = uint64(gen), uint64(seq), uint64(floor), complete == 1
	if updated != 0 {
		s.UpdatedAt = time.Unix(0, updated).UTC()
	}
	return s, nil
}

const rowCols = `path, kind, size, mode, mtime_ns, ctime_ns, dev, ino, hash, target, deleted, seq, gen, version`

func scanRow(r interface{ Scan(...any) error }) (Row, error) {
	var x Row
	var kind, version string
	var mode, dev, ino, seq, gen int64
	var del int
	if err := r.Scan(&x.Path, &kind, &x.Size, &mode, &x.MtimeNs, &x.CtimeNs, &dev, &ino, &x.Hash, &x.Target, &del, &seq, &gen, &version); err != nil {
		return x, err
	}
	x.Kind, x.Mode, x.Dev, x.Ino, x.Deleted, x.Seq, x.Gen = apiv1.EntryKind(kind), uint32(mode), uint64(dev), uint64(ino), del == 1, uint64(seq), uint64(gen)
	x.Version = parseVersion(version)
	return x, nil
}

// Children returns the live entries directly under parent ("" = root),
// keyed by base name. Memory is bounded by the directory's size.
func (ix *Index) Children(ctx context.Context, shareID, parent string) (map[string]Row, error) {
	rows, err := ix.db.QueryContext(ctx, `SELECT `+rowCols+` FROM entries WHERE share_id = ? AND parent = ? AND deleted = 0`, shareID, parent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Row{}
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out[r.Path[len(parent)+boolInt(parent != ""):]] = r
	}
	return out, rows.Err()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Get returns the row for path, live or tombstone.
func (ix *Index) Get(ctx context.Context, shareID, path string) (Row, bool, error) {
	r, err := scanRow(ix.db.QueryRowContext(ctx, `SELECT `+rowCols+` FROM entries WHERE share_id = ? AND path = ?`, shareID, path))
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// Files returns up to limit live regular files of shareID with paths after
// after, in path order (card 12 walks a share in bounded batches).
func (ix *Index) Files(ctx context.Context, shareID, after string, limit int) ([]Row, error) {
	rows, err := ix.db.QueryContext(ctx, `SELECT `+rowCols+` FROM entries WHERE share_id = ? AND path > ? AND deleted = 0 AND kind = 'file'
		ORDER BY path LIMIT ?`, shareID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FilesBelow returns up to limit regular files of shareID below folder (""
// = the whole share) with paths after after, in path order; deleted adds
// tombstones.
func (ix *Index) FilesBelow(ctx context.Context, shareID, folder, after string, limit int, deleted bool) ([]Row, error) {
	q := `SELECT ` + rowCols + ` FROM entries WHERE share_id = ? AND path > ? AND kind = 'file'`
	args := []any{shareID, after}
	if folder != "" {
		// "0" is the byte after "/": exactly the paths starting with folder/.
		q += ` AND path > ? AND path < ?`
		args = append(args, folder+"/", folder+"0")
	}
	if !deleted {
		q += ` AND deleted = 0`
	}
	rows, err := ix.db.QueryContext(ctx, q+` ORDER BY path LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Recent returns up to limit regular files of shareID, live or deleted,
// most recently changed first (PG3: the versions members report).
func (ix *Index) Recent(ctx context.Context, shareID string, limit int) ([]Row, error) {
	rows, err := ix.db.QueryContext(ctx, `SELECT `+rowCols+` FROM entries WHERE share_id = ? AND kind = 'file'
		ORDER BY gen DESC, seq DESC LIMIT ?`, shareID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Totals counts the live regular files of shareID and their bytes.
func (ix *Index) Totals(ctx context.Context, shareID string) (files, bytes int64, err error) {
	err = ix.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(size), 0) FROM entries WHERE share_id = ? AND deleted = 0 AND kind = 'file'`,
		shareID).Scan(&files, &bytes)
	return files, bytes, err
}

// hashByIdentity finds a hash recorded for the same file identity, size and
// mtime at another path in any share (renames, hard links and moves between
// shares on one volume). The path itself is excluded: its own row is stale
// by definition when this is consulted.
func (ix *Index) hashByIdentity(ctx context.Context, shareID, path string, dev, ino uint64, size, mtimeNs int64) (string, bool) {
	if ino == 0 {
		return "", false
	}
	var h string
	err := ix.db.QueryRowContext(ctx, `SELECT hash FROM entries WHERE ino = ? AND dev = ? AND kind = 'file'
		AND size = ? AND mtime_ns = ? AND hash <> '' AND NOT (share_id = ? AND path = ?) LIMIT 1`,
		int64(ino), int64(dev), size, mtimeNs, shareID, path).Scan(&h)
	return h, err == nil
}

func (ix *Index) hasIssues(ctx context.Context, shareID, dir string) (bool, error) {
	var n int
	err := ix.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM issues WHERE share_id = ? AND parent = ?)`, shareID, dir).Scan(&n)
	return n == 1, err
}

// Issues lists excluded paths for a share, ordered by path.
func (ix *Index) Issues(ctx context.Context, shareID string) ([]Issue, error) {
	rows, err := ix.db.QueryContext(ctx, `SELECT path, reason, detail FROM issues WHERE share_id = ? ORDER BY path`, shareID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Issue
	for rows.Next() {
		var is Issue
		if err := rows.Scan(&is.Path, &is.Reason, &is.Detail); err != nil {
			return nil, err
		}
		out = append(out, is)
	}
	return out, rows.Err()
}

// PruneTombstones forgets tombstones at or below throughGen and raises the
// delta floor to throughGen: receivers older than that need a full
// inventory. Call once every consumer has acknowledged throughGen.
func (ix *Index) PruneTombstones(ctx context.Context, shareID string, throughGen uint64) (int64, error) {
	ix.wmu.Lock()
	defer ix.wmu.Unlock()
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE share_id = ? AND deleted = 1 AND gen <= ?`, shareID, int64(throughGen))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.ExecContext(ctx, `UPDATE shares SET delta_floor = max(delta_floor, min(?, generation)) WHERE share_id = ?`, int64(throughGen), shareID); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// op kinds in a Batch.
const (
	opPut      = iota // visible change: new seq and generation
	opRefresh         // node-local fields only (ctime, identity): no new seq
	opTomb            // tombstone path and everything below it
	opTombKids        // tombstone everything below path (dir replaced by non-dir)
	opIssues          // replace the issues recorded for directory path
	opAddIssue        // add one issue under directory path
)

type op struct {
	kind   int
	row    Row
	issues []Issue
}

// Batch accumulates changes for one share and commits them atomically as a
// single generation.
type Batch struct {
	ops []op
}

// Len returns the number of queued operations.
func (b *Batch) Len() int { return len(b.ops) }

func (b *Batch) put(r Row)         { b.ops = append(b.ops, op{kind: opPut, row: r}) }
func (b *Batch) refresh(r Row)     { b.ops = append(b.ops, op{kind: opRefresh, row: r}) }
func (b *Batch) tomb(p string)     { b.ops = append(b.ops, op{kind: opTomb, row: Row{Path: p}}) }
func (b *Batch) tombKids(p string) { b.ops = append(b.ops, op{kind: opTombKids, row: Row{Path: p}}) }
func (b *Batch) setIssues(dir string, is []Issue) {
	b.ops = append(b.ops, op{kind: opIssues, row: Row{Path: dir}, issues: is})
}
func (b *Batch) addIssue(dir string, is Issue) {
	b.ops = append(b.ops, op{kind: opAddIssue, row: Row{Path: dir}, issues: []Issue{is}})
}

// Commit applies b in one transaction. If any visible change happened the
// share's generation advances by one and subscribers are notified.
func (ix *Index) Commit(ctx context.Context, shareID string, b *Batch) (uint64, error) {
	if b.Len() == 0 {
		return 0, nil
	}
	ix.wmu.Lock()
	defer ix.wmu.Unlock()
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	st, err := shareState(ctx, tx, shareID)
	if err != nil {
		return 0, err
	}
	gen, seq := int64(st.Generation+1), int64(st.Seq)
	changed := false
	for _, o := range b.ops {
		r := o.row
		switch o.kind {
		case opPut:
			seq++
			changed = true
			var ver string
			if ver, err = nextVersion(ctx, tx, shareID, r.Path, r.Kind, r.Hash, r.Target, false); err != nil {
				return 0, err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO entries (share_id, `+rowCols+`, parent)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)
				ON CONFLICT (share_id, path) DO UPDATE SET kind = excluded.kind, size = excluded.size,
				mode = excluded.mode, mtime_ns = excluded.mtime_ns, ctime_ns = excluded.ctime_ns,
				dev = excluded.dev, ino = excluded.ino, hash = excluded.hash, target = excluded.target,
				deleted = 0, seq = excluded.seq, gen = excluded.gen, version = excluded.version`,
				shareID, r.Path, string(r.Kind), r.Size, int64(r.Mode), r.MtimeNs, r.CtimeNs, int64(r.Dev), int64(r.Ino),
				r.Hash, r.Target, seq, gen, ver, parentOf(r.Path))
		case opRefresh:
			_, err = tx.ExecContext(ctx, `UPDATE entries SET ctime_ns = ?, dev = ?, ino = ? WHERE share_id = ? AND path = ? AND deleted = 0`,
				r.CtimeNs, int64(r.Dev), int64(r.Ino), shareID, r.Path)
		case opTomb, opTombKids:
			var n int64
			n, err = tombstone(ctx, tx, shareID, r.Path, o.kind == opTomb, seq, gen)
			if n > 0 {
				seq += n
				changed = true
			}
		case opIssues, opAddIssue:
			if o.kind == opIssues {
				if _, err = tx.ExecContext(ctx, `DELETE FROM issues WHERE share_id = ? AND parent = ?`, shareID, r.Path); err != nil {
					break
				}
			}
			for _, is := range o.issues {
				if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO issues (share_id, path, parent, reason, detail) VALUES (?, ?, ?, ?, ?)`,
					shareID, is.Path, r.Path, is.Reason, is.Detail); err != nil {
					break
				}
			}
		}
		if err != nil {
			return 0, err
		}
	}
	if !changed {
		gen = int64(st.Generation)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE shares SET generation = ?, seq = ?, updated_ns = ? WHERE share_id = ?`,
		gen, seq, time.Now().UnixNano(), shareID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	b.ops = b.ops[:0]
	if changed {
		ix.notify(Change{ShareID: shareID, Generation: uint64(gen)})
		return uint64(gen), nil
	}
	return 0, nil
}

// tombstone marks path (if self) and every live descendant deleted, giving
// each a distinct seq above base in path order. Issues below are dropped.
func tombstone(ctx context.Context, tx *sql.Tx, shareID, path string, self bool, base, gen int64) (int64, error) {
	lo, hi := path+"/", path+"0" // '0' sorts right after '/'
	cond := `path >= ? AND path < ?`
	args := []any{lo, hi}
	if self {
		cond = `(path = ? OR (path >= ? AND path < ?))`
		args = []any{path, lo, hi}
	}
	// Each tombstone gets its own next version (a bump, or the peer
	// deletion the replicator announced), decided before the rows change.
	rows, err := tx.QueryContext(ctx, `SELECT path, kind, hash, target FROM entries WHERE share_id = ? AND deleted = 0 AND `+cond,
		append([]any{shareID}, args...)...)
	if err != nil {
		return 0, err
	}
	type tomb struct{ path, kind, hash, target string }
	var dead []tomb
	for rows.Next() {
		var t tomb
		if err := rows.Scan(&t.path, &t.kind, &t.hash, &t.target); err != nil {
			rows.Close()
			return 0, err
		}
		dead = append(dead, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	versions := make([]string, len(dead))
	for i, t := range dead {
		if versions[i], err = nextVersion(ctx, tx, shareID, t.path, apiv1.EntryKind(t.kind), t.hash, t.target, true); err != nil {
			return 0, err
		}
	}
	q := `UPDATE entries SET deleted = 1, seq = ? + r.rn, gen = ?
		FROM (SELECT path AS p, row_number() OVER (ORDER BY path) AS rn FROM entries
		      WHERE share_id = ? AND deleted = 0 AND ` + cond + `) AS r
		WHERE entries.share_id = ? AND entries.path = r.p`
	res, err := tx.ExecContext(ctx, q, append(append([]any{base, gen, shareID}, args...), shareID)...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	for i, t := range dead {
		if _, err := tx.ExecContext(ctx, `UPDATE entries SET version = ? WHERE share_id = ? AND path = ?`, versions[i], shareID, t.path); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM issues WHERE share_id = ? AND `+cond,
		append([]any{shareID}, args...)...); err != nil {
		return 0, err
	}
	return n, nil
}

// MarkComplete records that a full scan of the share finished.
func (ix *Index) MarkComplete(ctx context.Context, shareID string) error {
	ix.wmu.Lock()
	defer ix.wmu.Unlock()
	_, err := ix.db.ExecContext(ctx, `UPDATE shares SET complete = 1, updated_ns = ?,
		generation = CASE WHEN generation = 0 THEN 1 ELSE generation END WHERE share_id = ?`, time.Now().UnixNano(), shareID)
	return err
}

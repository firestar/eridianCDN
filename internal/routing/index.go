package routing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	apiv1 "meridian/api/v1"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

// IndexFile is the lookup's replica index inside <data_dir>/node.
const IndexFile = "routing.db"

const indexVersion = 1

// indexSQL holds each schema version's statements (append only).
var indexSQL = [][]string{{
	// indexes: the inventory generation applied per (edge, share) and
	// when it was last confirmed current.
	`CREATE TABLE indexes (
		node_id    TEXT NOT NULL,
		share_id   TEXT NOT NULL,
		generation INTEGER NOT NULL,
		synced_ns  INTEGER NOT NULL,
		PRIMARY KEY (node_id, share_id)
	) WITHOUT ROWID`,
	// replicas: every file and directory each edge holds.
	`CREATE TABLE replicas (
		share_id TEXT NOT NULL,
		path     TEXT NOT NULL,
		node_id  TEXT NOT NULL,
		dir      INTEGER NOT NULL,
		PRIMARY KEY (share_id, path, node_id)
	) WITHOUT ROWID`,
	`CREATE INDEX replicas_node ON replicas (share_id, node_id)`,
}}

// replicaIndex is the lookup's local, versioned view of which edge holds
// which path. Content never goes here; memory stays bounded per entry.
type replicaIndex struct {
	db *sql.DB
}

func openIndex(path string) (*replicaIndex, error) {
	if strings.ContainsAny(path, "?#") {
		return nil, fmt.Errorf("routing: index path %q must not contain '?' or '#'", path)
	}
	db, err := sql.Open("sqlite", path+"?_busy_timeout=10000&_journal_mode=WAL&_synchronous=NORMAL")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*replicaIndex, error) {
		db.Close()
		return nil, err
	}
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return fail(err)
	}
	switch {
	case v == indexVersion:
		return &replicaIndex{db: db}, nil
	case v > indexVersion:
		return fail(fmt.Errorf("routing: index schema %d is newer than supported %d", v, indexVersion))
	}
	tx, err := db.Begin()
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	for _, step := range indexSQL[v:] {
		for _, s := range step {
			if _, err := tx.Exec(s); err != nil {
				return fail(err)
			}
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, indexVersion)); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return &replicaIndex{db: db}, nil
}

func (x *replicaIndex) close() error { return x.db.Close() }

func pairKey(node, share string) string { return node + "|" + share }

// synced returns every (edge, share) index with its generation and the
// time it was last confirmed current.
func (x *replicaIndex) synced(ctx context.Context) (map[string]indexState, error) {
	rows, err := x.db.QueryContext(ctx, `SELECT node_id, share_id, generation, synced_ns FROM indexes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]indexState{}
	for rows.Next() {
		var (
			n, s  string
			g, at int64
		)
		if err := rows.Scan(&n, &s, &g, &at); err != nil {
			return nil, err
		}
		out[pairKey(n, s)] = indexState{node: n, share: s, generation: uint64(g), synced: time.Unix(0, at)}
	}
	return out, rows.Err()
}

type indexState struct {
	node, share string
	generation  uint64
	synced      time.Time
}

func (x *replicaIndex) generation(ctx context.Context, node, share string) (uint64, error) {
	var g int64
	err := x.db.QueryRowContext(ctx, `SELECT generation FROM indexes WHERE node_id = ? AND share_id = ?`, node, share).Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return uint64(g), err
}

func (x *replicaIndex) touch(ctx context.Context, node, share string, now time.Time) error {
	_, err := x.db.ExecContext(ctx, `UPDATE indexes SET synced_ns = ? WHERE node_id = ? AND share_id = ?`, now.UnixNano(), node, share)
	return err
}

// drop forgets an edge's index of share.
func (x *replicaIndex) drop(ctx context.Context, node, share string) error {
	tx, err := x.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM replicas WHERE share_id = ? AND node_id = ?`, share, node); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM indexes WHERE node_id = ? AND share_id = ?`, node, share); err != nil {
		return err
	}
	return tx.Commit()
}

// holders lists the edges whose index has path, and whether it is a
// directory there.
func (x *replicaIndex) holders(ctx context.Context, share, path string) (map[string]bool, error) {
	rows, err := x.db.QueryContext(ctx, `SELECT node_id, dir FROM replicas WHERE share_id = ? AND path = ?`, share, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var (
			n   string
			dir bool
		)
		if err := rows.Scan(&n, &dir); err != nil {
			return nil, err
		}
		out[n] = dir
	}
	return out, rows.Err()
}

// indexEntry is one path below a directory with its holder count.
type indexEntry struct {
	path  string // share-relative
	dir   bool
	edges int
}

// children lists the direct children of share-relative dir ("" for the
// share root) in path order, at most limit; more reports that further
// children exist.
func (x *replicaIndex) children(ctx context.Context, share, dir string, limit int) (out []indexEntry, more bool, err error) {
	lo := ""
	if dir != "" {
		lo = dir + "/"
	}
	// Text compares bytewise; no UTF-8 byte is 0xff, so lo+"\xff" bounds
	// every path starting with lo.
	rows, err := x.db.QueryContext(ctx, `SELECT path, MAX(dir), COUNT(*) FROM replicas
		WHERE share_id = ? AND path >= ? AND path < ? AND instr(substr(path, ?), '/') = 0
		GROUP BY path ORDER BY path LIMIT ?`, share, lo, lo+"\xff", len(lo)+1, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var e indexEntry
		if err := rows.Scan(&e.path, &e.dir, &e.edges); err != nil {
			return nil, false, err
		}
		if e.path == "" {
			continue
		}
		if len(out) == limit {
			more = true
			break
		}
		out = append(out, e)
	}
	return out, more, rows.Err()
}

// maxIndexEntries bounds one inventory document.
const maxIndexEntries = 10_000_000

func badInventory(msg string) error {
	return apiv1.NewError(apiv1.CodeUnavailable, "edge sent an invalid inventory: "+msg)
}

// apply reads an edge's inventory document and applies it in one
// transaction: a full document replaces the edge's entries, a delta must
// start at the generation held. Symlinks are not indexed (edges refuse
// them). Returns the new generation and the entry count.
func (x *replicaIndex) apply(ctx context.Context, r io.Reader, node, share string, have uint64, now time.Time) (uint64, int, error) {
	dec := json.NewDecoder(r)
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return 0, 0, badInventory("not a JSON object")
	}
	tx, err := x.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	var head apiv1.Inventory
	checked, saw, count := false, false, 0
	check := func() error {
		if checked {
			return nil
		}
		checked = true
		if err := apiv1.CheckSchema(head.Schema, apiv1.SchemaInventory); err != nil {
			return err
		}
		switch {
		case head.NodeID != node || head.ShareID != share:
			return badInventory("inventory is for another node or share")
		case head.Generation == 0:
			return badInventory("generation must be >= 1")
		case !head.Full && head.BaseGeneration != have:
			return badInventory(fmt.Sprintf("delta base %d does not match held generation %d", head.BaseGeneration, have))
		case !head.Full && head.BaseGeneration >= head.Generation:
			return badInventory("delta base must be below generation")
		}
		if head.Full {
			if _, err := tx.ExecContext(ctx, `DELETE FROM replicas WHERE share_id = ? AND node_id = ?`, share, node); err != nil {
				return err
			}
		}
		return nil
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return 0, 0, badInventory(err.Error())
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
		case "entries":
			if err := check(); err != nil {
				return 0, 0, err
			}
			if t, err := dec.Token(); err != nil || t != json.Delim('[') {
				return 0, 0, badInventory("entries must be an array")
			}
			for dec.More() {
				var e apiv1.InventoryEntry
				if err := dec.Decode(&e); err != nil {
					return 0, 0, badInventory(err.Error())
				}
				if err := e.Validate(); err != nil {
					return 0, 0, err
				}
				if count++; count > maxIndexEntries {
					return 0, 0, badInventory("too many entries")
				}
				if e.Deleted || e.Kind == apiv1.KindSymlink {
					_, err = tx.ExecContext(ctx, `DELETE FROM replicas WHERE share_id = ? AND path = ? AND node_id = ?`, share, e.Path, node)
				} else {
					_, err = tx.ExecContext(ctx, `INSERT INTO replicas (share_id, path, node_id, dir) VALUES (?, ?, ?, ?)
						ON CONFLICT (share_id, path, node_id) DO UPDATE SET dir = excluded.dir`, share, e.Path, node, e.Kind == apiv1.KindDir)
				}
				if err != nil {
					return 0, 0, err
				}
				if err := ctx.Err(); err != nil {
					return 0, 0, err
				}
			}
			if _, err := dec.Token(); err != nil {
				return 0, 0, badInventory(err.Error())
			}
			saw = true
			continue
		default:
			var skip json.RawMessage
			dst = &skip
		}
		if err := dec.Decode(dst); err != nil {
			return 0, 0, badInventory(err.Error())
		}
	}
	if _, err := dec.Token(); err != nil {
		return 0, 0, badInventory("truncated document")
	}
	if !saw {
		return 0, 0, badInventory("entries missing")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO indexes (node_id, share_id, generation, synced_ns) VALUES (?, ?, ?, ?)
		ON CONFLICT (node_id, share_id) DO UPDATE SET generation = excluded.generation, synced_ns = excluded.synced_ns`,
		node, share, int64(head.Generation), now.UnixNano()); err != nil {
		return 0, 0, err
	}
	return head.Generation, count, tx.Commit()
}

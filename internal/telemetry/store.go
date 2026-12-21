package telemetry

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

// History database (<data_dir>/controller/telemetry.db). It is derived
// data: losing it loses history, never cluster state, so it is not part of
// backups and a schema it cannot read is recreated.
const dbVersion = 1

var schemaSQL = []string{
	`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID`,
	// Node baselines: last boot, seq and cumulative counters, so deltas
	// continue across controller restarts.
	`CREATE TABLE nodes (node_id TEXT PRIMARY KEY, last_at INTEGER NOT NULL, data TEXT NOT NULL) WITHOUT ROWID`,
	`CREATE TABLE node_buckets (node_id TEXT NOT NULL, epoch INTEGER NOT NULL, data TEXT NOT NULL,
		PRIMARY KEY (node_id, epoch)) WITHOUT ROWID`,
	`CREATE INDEX node_buckets_epoch ON node_buckets (epoch)`,
	// kind 0: node link (from/to node IDs), 1: site link.
	`CREATE TABLE links (kind INTEGER NOT NULL, from_id TEXT NOT NULL, to_id TEXT NOT NULL, last_at INTEGER NOT NULL,
		data TEXT NOT NULL, PRIMARY KEY (kind, from_id, to_id)) WITHOUT ROWID`,
	`CREATE TABLE link_buckets (kind INTEGER NOT NULL, from_id TEXT NOT NULL, to_id TEXT NOT NULL, epoch INTEGER NOT NULL,
		data TEXT NOT NULL, PRIMARY KEY (kind, from_id, to_id, epoch)) WITHOUT ROWID`,
	`CREATE INDEX link_buckets_epoch ON link_buckets (epoch)`,
}

const (
	kindNode = 0
	kindSite = 1
)

func openDB(path string) (*sql.DB, error) {
	if strings.ContainsAny(path, "?#") {
		return nil, fmt.Errorf("telemetry: path %q must not contain '?' or '#'", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := migrate(path)
	if err != nil {
		// Derived data: start over rather than refuse to run.
		_ = os.Remove(path)
		_ = os.Remove(path + "-wal")
		_ = os.Remove(path + "-shm")
		db, err = migrate(path)
	}
	return db, err
}

func migrate(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?_busy_timeout=10000&_journal_mode=WAL&_synchronous=NORMAL")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*sql.DB, error) { db.Close(); return nil, err }
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return fail(err)
	}
	switch {
	case v == dbVersion:
		return db, nil
	case v != 0:
		return fail(fmt.Errorf("telemetry: schema %d, want %d", v, dbVersion))
	}
	tx, err := db.Begin()
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	for _, q := range schemaSQL {
		if _, err := tx.Exec(q); err != nil {
			return fail(err)
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, dbVersion)); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return db, nil
}

// nodeRow is the persisted part of a nodeSeries.
type nodeRow struct {
	Site string   `json:"site,omitempty"`
	Boot string   `json:"boot"`
	Seq  uint64   `json:"seq"`
	Base counters `json:"base"`
	// NC is how many counters Base held when written (0: rows from
	// before v42, legacyCounters).
	NC     int                           `json:"nc,omitempty"`
	Links  map[string]apiv1.LinkCounters `json:"links,omitempty"`
	LastAt time.Time                     `json:"last_at"`
	LastEp int64                         `json:"last_ep"`
	Offset time.Duration                 `json:"offset"`
	// Console baselines (v25); Ext marks rows that carry them.
	BaseH []uint64             `json:"base_h,omitempty"`
	Svc   map[string][2]uint64 `json:"svc,omitempty"`
	Shr   map[string]uint64    `json:"shr,omitempty"`
	Ext   bool                 `json:"ext,omitempty"`
}

func (ns *nodeSeries) row() nodeRow {
	return nodeRow{Site: ns.site, Boot: ns.boot, Seq: ns.seq, Base: ns.base, NC: ns.nc, Links: ns.links,
		LastAt: ns.lastAt, LastEp: ns.lastEp, Offset: ns.offset,
		BaseH: slices.Clone(ns.baseH), Svc: maps.Clone(ns.svc), Shr: maps.Clone(ns.shr), Ext: ns.ext}
}

func cloneBucket(b nodeBucket) nodeBucket {
	b.H = slices.Clone(b.H)
	b.CPU, b.Mem = ptrCopy(b.CPU), ptrCopy(b.Mem)
	return b
}

type linkRow struct {
	LastAt  time.Time `json:"last_at"`
	LastEp  int64     `json:"last_ep"`
	LastErr string    `json:"last_error,omitempty"`
}

func (s *Service) layout() string {
	return fmt.Sprintf("%d/%d/%d", s.opts.Bucket, s.opts.LinkBucket, s.opts.Retention)
}

// load restores baselines and history within Retention. History written
// with other bucket widths is discarded (baselines are kept).
func (s *Service) load(ctx context.Context) error {
	db := s.db
	var layout string
	err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'layout'`).Scan(&layout)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if layout != s.layout() {
		for _, q := range []string{`DELETE FROM node_buckets`, `DELETE FROM link_buckets`,
			`INSERT INTO meta (key, value) VALUES ('layout', ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`} {
			args := []any{}
			if strings.Contains(q, "?") {
				args = append(args, s.layout())
			}
			if _, err := db.ExecContext(ctx, q, args...); err != nil {
				return err
			}
		}
	}
	now := s.opts.Now()
	cutoff := now.Add(-s.opts.Retention)
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := db.QueryContext(ctx, `SELECT node_id, data FROM nodes WHERE last_at >= ?`, cutoff.UnixNano())
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, data string
		var r nodeRow
		if rows.Scan(&id, &data) != nil || json.Unmarshal([]byte(data), &r) != nil || len(s.nodes) >= s.opts.MaxNodes {
			continue
		}
		if r.Links == nil {
			r.Links = map[string]apiv1.LinkCounters{}
		}
		if r.NC <= 0 {
			r.NC = legacyCounters
		}
		r.NC = min(r.NC, nCounters)
		s.nodes[id] = &nodeSeries{id: id, site: r.Site, boot: r.Boot, seq: r.Seq, base: r.Base, nc: r.NC, links: r.Links,
			lastAt: r.LastAt, lastEp: r.LastEp, offset: r.Offset, hist: newNodeRing(s.nb), fine: newNodeRing(fineSlots),
			baseH: r.BaseH, svc: r.Svc, shr: r.Shr, ext: r.Ext}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	minNode := epochOf(cutoff, s.opts.Bucket)
	rows, err = db.QueryContext(ctx, `SELECT node_id, epoch, data FROM node_buckets WHERE epoch > ?`, minNode)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, data string
		var ep int64
		var b nodeBucket
		if rows.Scan(&id, &ep, &data) != nil || json.Unmarshal([]byte(data), &b) != nil {
			continue
		}
		if ns := s.nodes[id]; ns != nil && b.Epoch == ep {
			if slot := ns.hist.slot(ep); slot.Epoch < ep {
				*slot = b
			}
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}

	rows, err = db.QueryContext(ctx, `SELECT kind, from_id, to_id, data FROM links WHERE last_at >= ?`, cutoff.UnixNano())
	if err != nil {
		return err
	}
	for rows.Next() {
		var kind int
		var from, to, data string
		var r linkRow
		if rows.Scan(&kind, &from, &to, &data) != nil || json.Unmarshal([]byte(data), &r) != nil {
			continue
		}
		m, limit := s.links, s.opts.MaxLinks
		if kind == kindSite {
			m, limit = s.sites, s.opts.MaxSiteLinks
		}
		if len(m) >= limit {
			continue
		}
		k := linkKey{from, to}
		m[k] = &linkSeries{key: k, lastAt: r.LastAt, lastEp: r.LastEp, lastErr: r.LastErr, hist: newLinkRing(s.lb)}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	minLink := epochOf(cutoff, s.opts.LinkBucket)
	rows, err = db.QueryContext(ctx, `SELECT kind, from_id, to_id, epoch, data FROM link_buckets WHERE epoch > ?`, minLink)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind int
		var from, to, data string
		var ep int64
		var b linkBucket
		if rows.Scan(&kind, &from, &to, &ep, &data) != nil || json.Unmarshal([]byte(data), &b) != nil {
			continue
		}
		m := s.links
		if kind == kindSite {
			m = s.sites
		}
		if ls := m[linkKey{from, to}]; ls != nil && b.Epoch == ep {
			if slot := ls.hist.slot(ep); slot.Epoch < ep {
				*slot = b
			}
		}
	}
	return rows.Err()
}

type pendingWrite struct {
	nodes     map[string]nodeRow
	nodeBkts  map[string][]nodeBucket
	links     map[int]map[linkKey]linkRow
	linkBkts  map[int]map[linkKey][]linkBucket
	dirtyN    map[string]int64
	dirtyL    map[linkKey]int64
	dirtyS    map[linkKey]int64
	cutoff    time.Time
	nodeFloor int64
	linkFloor int64
}

// Flush writes history changed since the last flush and prunes what
// fell out of Retention, in memory and on disk. A failed write keeps the
// changes for the next flush.
func (s *Service) Flush(ctx context.Context) error {
	now := s.opts.Now()
	cutoff := now.Add(-s.opts.Retention)
	w := pendingWrite{nodes: map[string]nodeRow{}, nodeBkts: map[string][]nodeBucket{},
		links: map[int]map[linkKey]linkRow{kindNode: {}, kindSite: {}}, linkBkts: map[int]map[linkKey][]linkBucket{kindNode: {}, kindSite: {}},
		cutoff: cutoff, nodeFloor: epochOf(cutoff, s.opts.Bucket), linkFloor: epochOf(cutoff, s.opts.LinkBucket)}
	s.mu.Lock()
	// Prune series nobody reported for a whole retention period.
	for id, ns := range s.nodes {
		if ns.lastAt.Before(cutoff) {
			delete(s.nodes, id)
			delete(s.dirtyNodes, id)
		}
	}
	for _, m := range []map[linkKey]*linkSeries{s.links, s.sites} {
		for k, ls := range m {
			if ls.lastAt.Before(cutoff) {
				delete(m, k)
			}
		}
	}
	s.console.init()
	s.pruneRatesLocked()
	if s.db == nil {
		clear(s.dirtyNodes)
		clear(s.dirtyLinks)
		clear(s.dirtySites)
		s.mu.Unlock()
		return nil
	}
	for id, from := range s.dirtyNodes {
		ns := s.nodes[id]
		if ns == nil {
			continue
		}
		w.nodes[id] = ns.row()
		for ep := from; ep <= ns.lastEp; ep++ {
			if b := ns.hist.at(ep); b != nil {
				w.nodeBkts[id] = append(w.nodeBkts[id], cloneBucket(*b))
			}
		}
	}
	collect := func(kind int, m map[linkKey]*linkSeries, dirty map[linkKey]int64) {
		for k, from := range dirty {
			ls := m[k]
			if ls == nil {
				continue
			}
			w.links[kind][k] = linkRow{LastAt: ls.lastAt, LastEp: ls.lastEp, LastErr: ls.lastErr}
			for ep := from; ep <= ls.lastEp; ep++ {
				if b := ls.hist.at(ep); b != nil {
					w.linkBkts[kind][k] = append(w.linkBkts[kind][k], *b)
				}
			}
		}
	}
	collect(kindNode, s.links, s.dirtyLinks)
	collect(kindSite, s.sites, s.dirtySites)
	w.dirtyN, w.dirtyL, w.dirtyS = s.dirtyNodes, s.dirtyLinks, s.dirtySites
	s.dirtyNodes, s.dirtyLinks, s.dirtySites = map[string]int64{}, map[linkKey]int64{}, map[linkKey]int64{}
	db := s.db
	s.mu.Unlock()

	if err := write(ctx, db, &w); err != nil {
		s.log.Warn("could not persist telemetry history; retrying at the next flush", "err", err)
		s.mu.Lock()
		for k, v := range w.dirtyN {
			markDirty(s.dirtyNodes, k, v)
		}
		for k, v := range w.dirtyL {
			markDirty(s.dirtyLinks, k, v)
		}
		for k, v := range w.dirtyS {
			markDirty(s.dirtySites, k, v)
		}
		s.mu.Unlock()
		return err
	}
	return nil
}

func write(ctx context.Context, db *sql.DB, w *pendingWrite) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) error {
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	}
	for id, r := range w.nodes {
		data, _ := json.Marshal(r)
		if err := exec(`INSERT INTO nodes (node_id, last_at, data) VALUES (?, ?, ?)
			ON CONFLICT (node_id) DO UPDATE SET last_at = excluded.last_at, data = excluded.data`, id, r.LastAt.UnixNano(), string(data)); err != nil {
			return err
		}
		for _, b := range w.nodeBkts[id] {
			data, _ := json.Marshal(b)
			if err := exec(`INSERT INTO node_buckets (node_id, epoch, data) VALUES (?, ?, ?)
				ON CONFLICT (node_id, epoch) DO UPDATE SET data = excluded.data`, id, b.Epoch, string(data)); err != nil {
				return err
			}
		}
	}
	for kind, m := range w.links {
		for k, r := range m {
			data, _ := json.Marshal(r)
			if err := exec(`INSERT INTO links (kind, from_id, to_id, last_at, data) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (kind, from_id, to_id) DO UPDATE SET last_at = excluded.last_at, data = excluded.data`,
				kind, k.from, k.to, r.LastAt.UnixNano(), string(data)); err != nil {
				return err
			}
			for _, b := range w.linkBkts[kind][k] {
				data, _ := json.Marshal(b)
				if err := exec(`INSERT INTO link_buckets (kind, from_id, to_id, epoch, data) VALUES (?, ?, ?, ?, ?)
					ON CONFLICT (kind, from_id, to_id, epoch) DO UPDATE SET data = excluded.data`,
					kind, k.from, k.to, b.Epoch, string(data)); err != nil {
					return err
				}
			}
		}
	}
	for _, q := range []struct {
		sql string
		arg int64
	}{
		{`DELETE FROM nodes WHERE last_at < ?`, w.cutoff.UnixNano()},
		{`DELETE FROM links WHERE last_at < ?`, w.cutoff.UnixNano()},
		{`DELETE FROM node_buckets WHERE epoch <= ?`, w.nodeFloor},
		{`DELETE FROM link_buckets WHERE epoch <= ?`, w.linkFloor},
	} {
		if err := exec(q.sql, q.arg); err != nil {
			return err
		}
	}
	return tx.Commit()
}

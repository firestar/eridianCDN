package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// v14 is the migration history of releases 1.2.0 and 1.2.1 (contract v47).
var v14 = migrations[:14]

// copyDB copies a closed database file (and nothing else: WAL is
// checkpointed on Close).
func copyDB(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestMigrationDNSFromRelease121: a copy of a database written by the
// migrations of release 1.2.1 upgrades to migration 15 with its data intact,
// the pre-upgrade hook sees 14 -> 15, and the original stays at 14 (what a
// downgrade to 1.2.1 then refuses: newer than this build).
func TestMigrationDNSFromRelease121(t *testing.T) {
	ctx := context.Background()
	if migrations[14].version != 15 || migrations[14].name != "dns_hosted" {
		t.Fatalf("migration 15 is %+v", migrations[14])
	}
	dir := t.TempDir()
	old := filepath.Join(dir, "old", FileName)
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	s := openT(t, old, Options{migrations: v14})
	if s.SchemaVersion() != 14 {
		t.Fatalf("old schema %d", s.SchemaVersion())
	}
	provider := apiv1.NewID(apiv1.PrefixDNSProvider)
	if err := s.Update(ctx, func(tx *Tx) error {
		if _, err := tx.Create(apiv1.ResourceDNSProvider, provider, json.RawMessage(`{"name":"cf","kind":"cloudflare"}`), Change{Actor: userActor}); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO dns_managed_records (zone_id, name, type, created_at) VALUES ('zone_x', 'cdn.example.com', 'A', 1)`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO control_node_edge (node_id, features, reported_at) VALUES ('node_x', '["cors"]', 1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	path := filepath.Join(dir, "new", FileName)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	copyDB(t, old, path)

	var hook [][2]int
	n := openT(t, path, Options{BeforeMigrate: func(_ context.Context, _ string, from, to int) error {
		hook = append(hook, [2]int{from, to})
		return nil
	}})
	if n.SchemaVersion() != len(migrations) || len(hook) != 1 || hook[0] != [2]int{14, len(migrations)} {
		t.Fatalf("upgrade: version %d, hook %v", n.SchemaVersion(), hook)
	}
	// Old data is intact.
	if _, err := n.Get(ctx, apiv1.ResourceDNSProvider, provider); err != nil {
		t.Fatalf("provider lost: %v", err)
	}
	if err := n.View(ctx, func(r *ReadTx) error {
		var c int
		if err := r.QueryRow(`SELECT COUNT(*) FROM dns_managed_records WHERE zone_id = 'zone_x'`).Scan(&c); err != nil || c != 1 {
			t.Errorf("dns_managed_records: %d %v", c, err)
		}
		if err := r.QueryRow(`SELECT COUNT(*) FROM control_node_edge`).Scan(&c); err != nil || c != 1 {
			t.Errorf("control_node_edge: %d %v", c, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	n.Close()
	tables := rawTables(t, path)
	for _, want := range []string{"dns_records", "dns_history", "dns_zone_content", "dns_node_reports", "dns_delegation_checks",
		"dns_nameserver_numbers", "dns_nameserver_records", "dns_nameserver_adopted"} {
		if !slices.Contains(tables, want) {
			t.Errorf("table %s missing: %v", want, tables)
		}
	}
	// The original is untouched, and the build of release 1.2.1 refuses the
	// upgraded copy.
	if st, err := inspect(ctx, old, migrations); err != nil || st.Version != 14 || len(st.Pending) != len(migrations)-14 {
		t.Fatalf("original: %+v %v", st, err)
	}
	if _, err := Open(ctx, path, Options{migrations: v14}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("1.2.1 opened a v15 database: %v", err)
	}
}

// TestMigrationDNSTables: the new tables take the rows the contract
// describes and enforce their keys and checks; one live domain per name.
func TestMigrationDNSTables(t *testing.T) {
	ctx := context.Background()
	path := dbPath(t)
	s := openT(t, path, Options{})
	d1, d2, d3 := apiv1.NewID(apiv1.PrefixDNSDomain), apiv1.NewID(apiv1.PrefixDNSDomain), apiv1.NewID(apiv1.PrefixDNSDomain)
	dom := func(name string) json.RawMessage {
		b, _ := json.Marshal(apiv1.DNSDomain{Schema: apiv1.SchemaDNSDomain, Name: name, Backend: apiv1.DNSBackendEridian})
		return b
	}
	write := func(fn func(tx *Tx) error) error { return s.Update(ctx, fn) }
	if err := write(func(tx *Tx) error {
		_, err := tx.Create(apiv1.ResourceDNSDomain, d1, dom("example.com"), Change{Actor: userActor})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A second live domain of the same name is refused by the index (the
	// controller checks first and answers already_exists).
	if err := write(func(tx *Tx) error {
		_, err := tx.Create(apiv1.ResourceDNSDomain, d2, dom("example.com"), Change{Actor: userActor})
		return err
	}); err == nil {
		t.Fatal("two live domains named example.com")
	}
	// After a delete the name is free again; other kinds are not indexed.
	if err := write(func(tx *Tx) error {
		if _, err := tx.Delete(apiv1.ResourceDNSDomain, d1, 1, Change{Actor: userActor}); err != nil {
			return err
		}
		if _, err := tx.Create(apiv1.ResourceDNSDomain, d3, dom("example.com"), Change{Actor: userActor}); err != nil {
			return err
		}
		_, err := tx.Create(apiv1.ResourceDNSProvider, apiv1.NewID(apiv1.PrefixDNSProvider), json.RawMessage(`{"name":"example.com"}`), Change{Actor: userActor})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	rec := apiv1.DNSRecordSet{Name: "www", Type: apiv1.RecordA, TTL: 300, Values: []string{"192.0.2.1"}}
	vals, _ := json.Marshal(rec.Values)
	if err := write(func(tx *Tx) error {
		if _, err := tx.Exec(`INSERT INTO dns_records (domain_id, name, type, ttl, record_values, owner, owner_ref, version, updated_at) VALUES (?, ?, ?, ?, ?, 'user', '', ?, ?)`,
			d3, rec.Name, string(rec.Type), rec.TTL, string(vals), apiv1.HostedVersion(rec), Nanos(tx.Now())); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO dns_records (domain_id, name, type, record_values, owner, owner_ref, version, updated_at) VALUES (?, 'cdn', 'A', '["192.0.2.2"]', 'zone', 'zone_x', 'v', 1)`, d3); err != nil {
			return err
		}
		items, _ := json.Marshal([]apiv1.DNSChangeItem{{Name: "www", Type: apiv1.RecordA, Action: apiv1.DNSCreate, After: &rec}})
		if _, err := tx.Exec(`INSERT INTO dns_history (domain_id, seq, at, actor_kind, actor_id, kind, revision, serial, items) VALUES (?, 1, 1, 'user', ?, 'change', 2, 2026122401, ?)`,
			d3, userActor.ID, string(items)); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO dns_zone_content (domain_id, serial, sha256, content, generated_at) VALUES (?, 2026122401, ?, ?, 1)`,
			d3, apiv1.NameserverZoneDigest([]byte(`{}`)), []byte(`{}`)); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO dns_node_reports (node_id, features, report, reported_at) VALUES ('node_x', '["nameserver"]', '{}', 1)`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO dns_delegation_checks (domain_id, state, result, checked_at) VALUES (?, 'ok', '{}', 1)`, d3)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for name, stmt := range map[string]string{
		"duplicate set":  `INSERT INTO dns_records (domain_id, name, type, version, updated_at) VALUES ('` + d3 + `', 'www', 'A', 'v', 1)`,
		"system owner":   `INSERT INTO dns_records (domain_id, name, type, owner, version, updated_at) VALUES ('` + d3 + `', '@', 'NS', 'system', 'v', 1)`,
		"negative ttl":   `INSERT INTO dns_records (domain_id, name, type, ttl, version, updated_at) VALUES ('` + d3 + `', 'x', 'A', -1, 'v', 1)`,
		"history seq 0":  `INSERT INTO dns_history (domain_id, seq, at, actor_kind, actor_id, kind, revision, serial) VALUES ('` + d3 + `', 0, 1, 'user', 'u', 'change', 1, 1)`,
		"duplicate seq":  `INSERT INTO dns_history (domain_id, seq, at, actor_kind, actor_id, kind, revision, serial) VALUES ('` + d3 + `', 1, 1, 'user', 'u', 'change', 1, 1)`,
		"no version":     `INSERT INTO dns_records (domain_id, name, type, updated_at) VALUES ('` + d3 + `', 'y', 'A', 1)`,
		"second content": `INSERT INTO dns_zone_content (domain_id, serial, sha256, content, generated_at) VALUES ('` + d3 + `', 1, 'x', x'00', 1)`,
	} {
		if err := write(func(tx *Tx) error { _, err := tx.Exec(stmt); return err }); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// Owned sets are found by owner without a table scan.
	if err := s.View(ctx, func(r *ReadTx) error {
		var plan string
		rows, err := r.Query(`EXPLAIN QUERY PLAN SELECT name FROM dns_records WHERE owner = 'zone' AND owner_ref = 'zone_x'`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent, unused int
			var detail sql.NullString
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				return err
			}
			plan += detail.String
		}
		if !strings.Contains(plan, "dns_records_owner") {
			t.Errorf("query plan %q does not use dns_records_owner", plan)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestMigrationNameserverPending: rows of nameserver records written before
// migration 18 have no write under way, and release 1.4.3 (migration 15)
// refuses the upgraded database.
func TestMigrationNameserverPending(t *testing.T) {
	ctx := context.Background()
	path := dbPath(t)
	s := openT(t, path, Options{migrations: migrations[:17]})
	if err := s.Update(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`INSERT INTO dns_nameserver_records (provider_id, domain_id, domain, name, type, node_id, record_values, managed, adopted, created_at)
			VALUES ('dnsp_x', 'dnsd_x', 'example.com', 'ns1.example.com', 'A', 'node_x', '["192.0.2.1"]', 1, 1, 1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	n := openT(t, path, Options{})
	if err := n.View(ctx, func(r *ReadTx) error {
		var values, pending string
		var managed, adopted bool
		if err := r.QueryRow(`SELECT record_values, managed, adopted, pending_values FROM dns_nameserver_records`).Scan(&values, &managed, &adopted, &pending); err != nil ||
			values != `["192.0.2.1"]` || !managed || !adopted || pending != "[]" {
			t.Errorf("after the upgrade: %s %t %t %s %v", values, managed, adopted, pending, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	n.Close()
	if _, err := Open(ctx, path, Options{migrations: migrations[:15]}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("1.4.3 opened the upgraded database: %v", err)
	}
}

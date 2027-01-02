package dnsrecords

import (
	"encoding/json"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// row is one dns_managed_records row: ownership (managed, adopt) and the
// last reconcile state of a zone's record.
type row struct {
	key                     recKey
	provider                string
	role                    apiv1.ZoneDNSRole
	wanted, found           []string
	managed, adopt          bool
	state                   apiv1.ZoneDNSState
	reason                  string
	created, changed, check time.Time
}

const rowColumns = `zone_id, name, type, provider_id, role, wanted, found, managed, adopt, state, reason, created_at, changed_at, checked_at`

// readRows reads the rows of zone ("" every zone).
func readRows(r *store.ReadTx, zone string) (map[recKey]row, error) {
	q, args := "SELECT "+rowColumns+" FROM dns_managed_records", []any{}
	if zone != "" {
		q, args = q+" WHERE zone_id = ?", append(args, zone)
	}
	rows, err := r.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[recKey]row{}
	for rows.Next() {
		var (
			w                       row
			role, state, wnt, fnd   string
			created, changed, check int64
		)
		if err := rows.Scan(&w.key.zone, &w.key.name, &w.key.typ, &w.provider, &role, &wnt, &fnd, &w.managed, &w.adopt, &state,
			&w.reason, &created, &changed, &check); err != nil {
			return nil, store.DBError(r.Context(), err, "read managed DNS records")
		}
		w.role, w.state = apiv1.ZoneDNSRole(role), apiv1.ZoneDNSState(state)
		_ = json.Unmarshal([]byte(wnt), &w.wanted)
		_ = json.Unmarshal([]byte(fnd), &w.found)
		w.created = store.FromNanos(created).UTC()
		if changed != 0 {
			w.changed = store.FromNanos(changed).UTC()
		}
		if check != 0 {
			w.check = store.FromNanos(check).UTC()
		}
		out[w.key] = w
	}
	return out, store.DBError(r.Context(), rows.Err(), "read managed DNS records")
}

func nanosOr0(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return store.Nanos(t)
}

func jsonList(vs []string) string {
	if vs == nil {
		vs = []string{}
	}
	b, _ := json.Marshal(vs)
	return string(b)
}

// ownerKind is the owner_kind column of a row (migration 19): "service"
// for a site service's records (site.go), "zone" otherwise.
func ownerKind(zone string) string {
	if base, _ := baseZone(zone); isService(base) {
		return "service"
	}
	return "zone"
}

// upsertRow writes w.
func upsertRow(tx *store.Tx, w row) error {
	_, err := tx.Exec(`INSERT INTO dns_managed_records (`+rowColumns+`, owner_kind) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (zone_id, name, type) DO UPDATE SET provider_id = excluded.provider_id, role = excluded.role,
		wanted = excluded.wanted, found = excluded.found, managed = excluded.managed, adopt = excluded.adopt,
		state = excluded.state, reason = excluded.reason, changed_at = excluded.changed_at, checked_at = excluded.checked_at,
		owner_kind = excluded.owner_kind`,
		w.key.zone, w.key.name, w.key.typ, w.provider, string(w.role), jsonList(w.wanted), jsonList(w.found), w.managed, w.adopt,
		string(w.state), w.reason, store.Nanos(w.created), nanosOr0(w.changed), nanosOr0(w.check), ownerKind(w.key.zone))
	return err
}

// deleteRow removes k's row.
func deleteRow(tx *store.Tx, k recKey) error {
	_, err := tx.Exec(`DELETE FROM dns_managed_records WHERE zone_id = ? AND name = ? AND type = ?`, k.zone, k.name, k.typ)
	return err
}

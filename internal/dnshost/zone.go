package dnshost

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// ---- domains ----

func decodeDomain(res store.Resource) (apiv1.DNSDomain, error) {
	var d apiv1.DNSDomain
	if err := json.Unmarshal(res.Data, &d); err != nil {
		return d, apiv1.Wrap(apiv1.CodeInternal, err, "decode dns domain")
	}
	d.Revision = res.Revision
	return d, nil
}

// storedDomain drops derived fields read from other tables.
func storedDomain(d apiv1.DNSDomain) apiv1.DNSDomain {
	d.Revision, d.Delegation = 0, ""
	return d
}

// loadDomain reads domain id with its delegation state.
func loadDomain(r *store.ReadTx, id string) (apiv1.DNSDomain, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixDNSDomain); err != nil {
		return apiv1.DNSDomain{}, err.(*apiv1.Error).WithField("id")
	}
	res, err := r.Get(apiv1.ResourceDNSDomain, id)
	if err != nil {
		return apiv1.DNSDomain{}, err
	}
	d, err := decodeDomain(res)
	if err != nil {
		return d, err
	}
	if d.Backend == apiv1.DNSBackendEridian {
		d.Delegation = apiv1.DelegationUnchecked
		var st string
		err := r.QueryRow(`SELECT state FROM dns_delegation_checks WHERE domain_id = ?`, id).Scan(&st)
		if err == nil {
			d.Delegation = apiv1.DelegationState(st)
		} else if err != sql.ErrNoRows {
			return d, store.DBError(r.Context(), err, "read delegation check")
		}
	}
	return d, nil
}

// ---- record sets ----

// loadSets reads the stored sets of a hosted domain, sorted by name, type.
func loadSets(r *store.ReadTx, id string) ([]apiv1.DNSRecordSet, error) {
	rows, err := r.Query(`SELECT name, type, ttl, record_values, owner, owner_ref, version, updated_at FROM dns_records
		WHERE domain_id = ? ORDER BY name, type`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []apiv1.DNSRecordSet
	for rows.Next() {
		var (
			rs     apiv1.DNSRecordSet
			typ    string
			values string
			owner  string
			at     int64
		)
		if err := rows.Scan(&rs.Name, &typ, &rs.TTL, &values, &owner, &rs.OwnerRef, &rs.Version, &at); err != nil {
			return nil, store.DBError(r.Context(), err, "read dns records")
		}
		rs.Type, rs.Owner = apiv1.RecordType(typ), apiv1.RecordOwner(owner)
		if json.Unmarshal([]byte(values), &rs.Values) != nil {
			return nil, apiv1.Errorf(apiv1.CodeInternal, "unreadable values of %s", rs.Key())
		}
		t := store.FromNanos(at)
		rs.UpdatedAt = &t
		out = append(out, rs)
	}
	return out, store.DBError(r.Context(), rows.Err(), "read dns records")
}

func sortSets(sets []apiv1.DNSRecordSet) {
	slices.SortFunc(sets, func(a, b apiv1.DNSRecordSet) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(string(a.Type), string(b.Type))
	})
}

func ownerOf(rs apiv1.DNSRecordSet) apiv1.RecordOwner {
	if rs.Owner == "" {
		return apiv1.OwnerUser
	}
	return rs.Owner
}

// writeSets replaces the stored sets of domain id with sets (only the
// changed rows are written).
func writeSets(tx *store.Tx, id string, before, after []apiv1.DNSRecordSet, now time.Time) error {
	old := map[string]apiv1.DNSRecordSet{}
	for _, rs := range before {
		old[rs.Key()] = rs
	}
	for _, rs := range after {
		k := rs.Key()
		if o, ok := old[k]; ok && o.Version == rs.Version {
			delete(old, k)
			continue
		}
		delete(old, k)
		values, _ := json.Marshal(rs.Values)
		if _, err := tx.Exec(`INSERT INTO dns_records (domain_id, name, type, ttl, record_values, owner, owner_ref, version, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (domain_id, name, type) DO UPDATE SET ttl = excluded.ttl, record_values = excluded.record_values,
			owner = excluded.owner, owner_ref = excluded.owner_ref, version = excluded.version, updated_at = excluded.updated_at`,
			id, rs.Name, string(rs.Type), rs.TTL, string(values), string(ownerOf(rs)), rs.OwnerRef, rs.Version, store.Nanos(now)); err != nil {
			return err
		}
	}
	for _, rs := range old {
		if _, err := tx.Exec(`DELETE FROM dns_records WHERE domain_id = ? AND name = ? AND type = ?`, id, rs.Name, string(rs.Type)); err != nil {
			return err
		}
	}
	return nil
}

// canonical returns rs with owner, version and time set as stored.
func canonical(rs apiv1.DNSRecordSet) apiv1.DNSRecordSet {
	rs.Owner = ownerOf(rs)
	rs.Proxied, rs.ReadOnly, rs.ReadOnlyReason, rs.UpdatedAt = nil, false, "", nil
	rs.Version = apiv1.HostedVersion(rs)
	return rs
}

// ---- derived (system) sets ----

// systemSets are the derived sets of a hosted domain: apex NS (the
// nameservers' public names in order) and A/AAAA of public names inside
// the domain (glue; in the nameserver domain also of servers that are not
// its nameservers). The SOA is listed separately (soaSet).
func systemSets(dom *apiv1.DNSDomain, ts []target) []apiv1.DNSRecordSet {
	var out []apiv1.DNSRecordSet
	names := nsNames(ts)
	glue := map[string][2][]string{}
	for _, t := range ts {
		rel, in := apiv1.RelativeName(t.name, dom.Name)
		if _, dup := glue[rel]; t.name == "" || t.noGlue || !in || rel == apiv1.ApexName || dup {
			continue
		}
		glue[rel] = [2][]string{t.v4, t.v6}
	}
	if len(names) > 0 {
		vals := slices.Clone(names)
		slices.Sort(vals)
		out = append(out, apiv1.DNSRecordSet{Name: apiv1.ApexName, Type: apiv1.RecordNS, Values: vals, Owner: apiv1.OwnerSystem})
	}
	for rel, g := range glue {
		for i, typ := range []apiv1.RecordType{apiv1.RecordA, apiv1.RecordAAAA} {
			if len(g[i]) == 0 {
				continue
			}
			vals := slices.Clone(g[i])
			slices.Sort(vals)
			vals = slices.Compact(vals)
			out = append(out, apiv1.DNSRecordSet{Name: rel, Type: typ, Values: vals, Owner: apiv1.OwnerSystem})
		}
	}
	sortSets(out)
	for i := range out {
		out[i].Version = apiv1.HostedVersion(out[i])
	}
	return out
}

// nsNames are the public names of the assigned nameservers of ts in order,
// without duplicates.
func nsNames(ts []target) []string {
	var out []string
	for _, t := range ts {
		if t.name != "" && !t.extra && !slices.Contains(out, t.name) {
			out = append(out, t.name)
		}
	}
	return out
}

// soaSet is the apex SOA as a read-only display set ("" primary: none).
func soaSet(dom *apiv1.DNSDomain, ts []target) *apiv1.DNSRecordSet {
	names := nsNames(ts)
	primary := ""
	if len(names) > 0 {
		primary = names[0]
	}
	soa := dom.SOA.EffectiveSOA(dom.Name, primary)
	if soa.PrimaryNS == "" {
		return nil
	}
	v := fmt.Sprintf("%s. %s. %d %d %d %d %d", soa.PrimaryNS, soa.RName(), dom.Serial, soa.Refresh, soa.Retry, soa.Expire, soa.NegativeTTL)
	return &apiv1.DNSRecordSet{Name: apiv1.ApexName, Type: "SOA", TTL: dom.EffectiveTTL(), Values: []string{v}, Owner: apiv1.OwnerSystem,
		ReadOnly: true, ReadOnlyReason: "derived from the domain's SOA settings and serial"}
}

// ---- content ----

// zoneDoc is the NameserverZone of a domain (nil: no nameserver with a
// public name, so nothing to serve).
func zoneDoc(dom *apiv1.DNSDomain, sets []apiv1.DNSRecordSet, ts []target, now time.Time) (*apiv1.NameserverZone, error) {
	names := nsNames(ts)
	if len(names) == 0 {
		return nil, nil
	}
	z := &apiv1.NameserverZone{Schema: apiv1.SchemaNameserverZone, DomainID: dom.ID, Name: dom.Name, Serial: dom.Serial,
		SOA: dom.SOA.EffectiveSOA(dom.Name, names[0]), Nameservers: names, RecordSets: []apiv1.NameserverRecordSet{}, GeneratedAt: now}
	all := slices.Clone(sets)
	for _, sys := range systemSets(dom, ts) {
		if sys.Name == apiv1.ApexName && sys.Type == apiv1.RecordNS {
			continue // apex NS are z.Nameservers
		}
		all = append(all, sys)
	}
	sortSets(all)
	for _, rs := range all {
		ttl := rs.TTL
		if ttl == 0 {
			ttl = dom.EffectiveTTL()
		}
		z.RecordSets = append(z.RecordSets, apiv1.NameserverRecordSet{Name: rs.Name, Type: rs.Type, TTL: ttl, Values: slices.Clone(rs.Values)})
	}
	if err := z.Validate(); err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "the domain's content does not validate")
	}
	return z, nil
}

// sameContent reports whether two zone documents answer the same (serial
// and generation time aside).
func sameContent(a, b *apiv1.NameserverZone) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, y := *a, *b
	x.Serial, y.Serial, x.GeneratedAt, y.GeneratedAt = 0, 0, time.Time{}, time.Time{}
	return bytes.Equal(mustJSON(x), mustJSON(y))
}

// readContent reads the stored zone document of a domain (nil: none).
func readContent(r *store.ReadTx, id string) (*apiv1.NameserverZone, error) {
	var body []byte
	err := r.QueryRow(`SELECT content FROM dns_zone_content WHERE domain_id = ?`, id).Scan(&body)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, store.DBError(r.Context(), err, "read zone content")
	}
	var z apiv1.NameserverZone
	if json.Unmarshal(body, &z) != nil {
		return nil, nil
	}
	return &z, nil
}

// writeContent stores z as the domain's content and sets dom's digest.
func writeContent(tx *store.Tx, dom *apiv1.DNSDomain, z *apiv1.NameserverZone) error {
	if z == nil {
		dom.SHA256 = ""
		_, err := tx.Exec(`DELETE FROM dns_zone_content WHERE domain_id = ?`, dom.ID)
		return err
	}
	z.Serial = dom.Serial
	body, err := json.Marshal(z)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "encode zone content")
	}
	if len(body) > apiv1.MaxNameserverZoneSize {
		return apiv1.Errorf(apiv1.CodeResourceExhausted, "the domain's content would be %d bytes; at most %d", len(body), apiv1.MaxNameserverZoneSize)
	}
	dom.SHA256 = apiv1.NameserverZoneDigest(body)
	_, err = tx.Exec(`INSERT INTO dns_zone_content (domain_id, serial, sha256, content, generated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (domain_id) DO UPDATE SET serial = excluded.serial, sha256 = excluded.sha256, content = excluded.content,
		generated_at = excluded.generated_at`, dom.ID, int64(dom.Serial), dom.SHA256, body, store.Nanos(z.GeneratedAt))
	return err
}

// ---- serial ----

// dateSerial is YYYYMMDD00 of t (UTC).
func dateSerial(t time.Time) uint32 {
	n, _ := strconv.ParseUint(t.UTC().Format("20060102")+"00", 10, 32)
	return uint32(n)
}

// nextSerial is max(prev + 1, YYYYMMDD00) with RFC 1982 wrap-around.
func nextSerial(prev uint32, now time.Time) uint32 {
	next := prev + 1 // wraps past 4294967295
	if d := dateSerial(now); serialLess(next, d) {
		return d
	}
	if next == 0 {
		return 1
	}
	return next
}

// serialLess is RFC 1982 serial number arithmetic: a < b.
func serialLess(a, b uint32) bool { return a != b && int32(b-a) > 0 }

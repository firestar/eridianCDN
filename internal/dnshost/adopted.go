package dnshost

import (
	"context"
	"encoding/json"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Adopted record sets of a hosted nameserver domain (contract v50): a
// stored set that already had the values of a nameserver name when Eridian
// found it. The derived set takes its place, but it is not Eridian's to
// delete, so dns_nameserver_adopted remembers it and it is stored again,
// with the values last published, when nothing derives it any more. A set an
// operator let Eridian take over is not remembered. (At a DNS provider the
// column adopted of dns_nameserver_records does the same, autorecords.go.)

type adoptedSet struct {
	domainID string
	set      apiv1.DNSRecordSet
}

func readAdopted(r *store.ReadTx) ([]adoptedSet, error) {
	rows, err := r.Query(`SELECT domain_id, record FROM dns_nameserver_adopted ORDER BY domain_id, name, type`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adoptedSet
	for rows.Next() {
		var (
			a   adoptedSet
			rec string
		)
		if err := rows.Scan(&a.domainID, &rec); err != nil {
			return nil, store.DBError(r.Context(), err, "read adopted nameserver records")
		}
		if err := json.Unmarshal([]byte(rec), &a.set); err != nil {
			return nil, apiv1.Wrap(apiv1.CodeInternal, err, "decode adopted nameserver record")
		}
		out = append(out, a)
	}
	return out, store.DBError(r.Context(), rows.Err(), "read adopted nameserver records")
}

func (s *Service) writeAdopted(tx *store.Tx, a adoptedSet) error {
	_, err := tx.Exec(`INSERT INTO dns_nameserver_adopted (domain_id, name, type, record, adopted_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (domain_id, name, type) DO UPDATE SET record = excluded.record`,
		a.domainID, a.set.Name, string(a.set.Type), string(mustJSON(a.set)), store.Nanos(s.now()))
	return err
}

func deleteAdopted(tx *store.Tx, domainID, name string, t apiv1.RecordType) error {
	_, err := tx.Exec(`DELETE FROM dns_nameserver_adopted WHERE domain_id = ? AND name = ? AND type = ?`, domainID, name, string(t))
	return err
}

// adoptedPlan is what to do with the adopted sets of one domain.
type adoptedPlan struct {
	update  []adoptedSet // published with other values since
	drop    []adoptedSet // replaced by a user's set, or the server lost that address family
	restore []adoptedSet // nothing derives them any more
}

func (p adoptedPlan) empty() bool { return len(p.update)+len(p.drop)+len(p.restore) == 0 }

// planAdopted decides for the adopted sets of the domain of st.
func planAdopted(st *state, sets []adoptedSet) adoptedPlan {
	var p adoptedPlan
	derived := map[string]apiv1.DNSRecordSet{}
	for _, rs := range systemSets(st.dom, st.ts) {
		derived[rs.Key()] = rs
	}
	names := map[string]*autoName{}
	if st.f.names.On() && st.f.names.Domain.ID == st.dom.ID {
		for _, a := range st.f.auto {
			names[a.rel] = a
		}
	}
	for _, ad := range sets {
		d, published := derived[ad.set.Key()]
		a := names[ad.set.Name]
		switch {
		case published:
			if !slices.Equal(d.Values, sortedCopy(ad.set.Values)) {
				ad.set.Values = slices.Clone(d.Values)
				p.update = append(p.update, ad)
			}
		case slices.ContainsFunc(st.cur, func(rs apiv1.DNSRecordSet) bool {
			return rs.Name == ad.set.Name && (rs.Type == ad.set.Type || rs.Type == apiv1.RecordCNAME || rs.Type == apiv1.RecordALIAS)
		}):
			p.drop = append(p.drop, ad)
		case a == nil:
			p.restore = append(p.restore, ad)
		case !a.noAddress() && len(a.found) == 0:
			p.drop = append(p.drop, ad)
		}
		// Else the name is needed but cannot be published now (no address,
		// or a clash): wait.
	}
	return p
}

// releaseAdopted keeps the adopted sets of hosted domains up to date and
// stores those again that no nameserver name needs any more.
func (s *Service) releaseAdopted(ctx context.Context, st *store.Store) (changed bool, err error) {
	byDomain := map[string]adoptedPlan{}
	plans := func(r *store.ReadTx, only string) (map[string]adoptedPlan, map[string]*state, error) {
		all, err := readAdopted(r)
		if err != nil {
			return nil, nil, err
		}
		sets := map[string][]adoptedSet{}
		for _, a := range all {
			if only == "" || a.domainID == only {
				sets[a.domainID] = append(sets[a.domainID], a)
			}
		}
		out, states := map[string]adoptedPlan{}, map[string]*state{}
		for id, as := range sets {
			st, err := s.readState(r, id)
			if err != nil {
				return nil, nil, err
			}
			if p := planAdopted(st, as); !p.empty() {
				out[id], states[id] = p, st
			}
		}
		return out, states, nil
	}
	if err := st.View(ctx, func(r *store.ReadTx) error {
		byDomain, _, err = plans(r, "")
		return err
	}); err != nil {
		return false, err
	}
	for id := range byDomain {
		err := st.Update(ctx, func(tx *store.Tx) error {
			now, states, err := plans(&tx.ReadTx, id)
			if err != nil {
				return err
			}
			p, ok := now[id]
			if !ok {
				return nil
			}
			for _, a := range p.update {
				if err := s.writeAdopted(tx, a); err != nil {
					return err
				}
			}
			for _, a := range append(slices.Clone(p.drop), p.restore...) {
				if err := deleteAdopted(tx, id, a.set.Name, a.set.Type); err != nil {
					return err
				}
			}
			if len(p.restore) == 0 {
				return nil
			}
			state := states[id]
			next := plan{changed: true, next: slices.Clone(state.cur)}
			for _, a := range p.restore {
				rs := canonical(a.set)
				next.next = append(next.next, rs)
				next.items = append(next.items, apiv1.DNSChangeItem{Name: rs.Name, Type: rs.Type, Action: apiv1.DNSCreate, After: &rs})
			}
			sortSets(next.next)
			const comment = "nameserver address records given back"
			_, err = s.commit(tx, nsNamesActor, state, next, commitInfo{kind: apiv1.HistorySettings, audit: apiv1.AuditDNSRecordsChanged, comment: comment, summary: comment})
			return err
		})
		if err != nil {
			s.log.Warn("adopted nameserver records of a domain not brought up to date; retrying", "domain", id, "err", err)
			continue
		}
		changed = true
	}
	return changed, nil
}

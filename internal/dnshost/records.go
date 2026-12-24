package dnshost

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// RecordQuery filters Records.
type RecordQuery struct {
	Name string           // exact relative name
	Type apiv1.RecordType // exact type
	Q    string           // substring of name or value
}

// Records lists domain id's record sets sorted by name then type; hosted
// domains include the derived SOA, apex NS and nameserver addresses.
func (s *Service) Records(ctx context.Context, id string, q RecordQuery) (apiv1.DNSRecordList, error) {
	st, err := s.view(ctx, id)
	if err != nil {
		return apiv1.DNSRecordList{}, err
	}
	out := apiv1.DNSRecordList{Schema: apiv1.SchemaDNSRecordList, DomainID: st.dom.ID, Domain: st.dom.Name, Backend: st.dom.Backend,
		Revision: st.dom.Revision, Serial: st.dom.Serial, Items: []apiv1.DNSRecordSet{}}
	all := st.cur
	if st.hosted() {
		all = append(all[:len(all):len(all)], systemSets(st.dom, st.ts)...)
		if soa := soaSet(st.dom, st.ts); soa != nil {
			all = append(all, *soa)
		}
		sortSets(all)
		_, out.Warnings = checkNameservers(st.f, st.dom.Name, st.dom.NameserverNodeIDs, false)
	} else {
		now := s.now()
		out.ReadAt = &now
	}
	needle := strings.ToLower(q.Q)
	for _, rs := range all {
		if q.Name != "" && rs.Name != q.Name || q.Type != "" && rs.Type != q.Type {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(rs.Name), needle) && !strings.Contains(strings.ToLower(strings.Join(rs.Values, "\n")), needle) {
			continue
		}
		out.Items = append(out.Items, rs)
	}
	return out, nil
}

// HistoryQuery pages History.
type HistoryQuery struct {
	Limit  int
	Cursor string // seq of the last entry of the previous page
}

// History pages domain id's history newest first (hosted only).
func (s *Service) History(ctx context.Context, id string, q HistoryQuery) (apiv1.Page[apiv1.DNSHistoryEntry], error) {
	out := apiv1.Page[apiv1.DNSHistoryEntry]{Items: []apiv1.DNSHistoryEntry{}}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	before := int64(1) << 62
	if q.Cursor != "" {
		n, err := strconv.ParseInt(q.Cursor, 10, 64)
		if err != nil || n < 1 {
			return out, apiv1.NewError(apiv1.CodeInvalidArgument, "invalid cursor").WithField("cursor")
		}
		before = n
	}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		dom, err := loadDomain(r, id)
		if err != nil {
			return err
		}
		if dom.Backend != apiv1.DNSBackendEridian {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is kept at a DNS provider; Eridian has no history of it", dom.Name)
		}
		rows, err := r.Query(`SELECT seq, at, actor_kind, actor_id, kind, comment, revision, serial, undo_of, items FROM dns_history
			WHERE domain_id = ? AND seq < ? ORDER BY seq DESC LIMIT ?`, id, before, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanHistory(r, rows, id)
			if err != nil {
				return err
			}
			out.Items = append(out.Items, e)
		}
		return store.DBError(r.Context(), rows.Err(), "read dns history")
	})
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		out.NextCursor = strconv.FormatUint(out.Items[limit-1].Seq, 10)
	}
	return out, err
}

type scanner interface{ Scan(dest ...any) error }

func scanHistory(r *store.ReadTx, row scanner, id string) (apiv1.DNSHistoryEntry, error) {
	var (
		e                       = apiv1.DNSHistoryEntry{Schema: apiv1.SchemaDNSHistoryEntry, DomainID: id}
		seq, at, rev, ser, undo int64
		actorKind, kind, items  string
	)
	if err := row.Scan(&seq, &at, &actorKind, &e.Actor.ID, &kind, &e.Comment, &rev, &ser, &undo, &items); err != nil {
		return e, store.DBError(r.Context(), err, "read dns history")
	}
	e.Seq, e.At, e.Actor.Kind, e.Kind = uint64(seq), store.FromNanos(at), apiv1.ActorKind(actorKind), apiv1.DNSHistoryKind(kind)
	e.Revision, e.Serial, e.UndoOf = uint64(rev), uint32(ser), uint64(undo)
	if json.Unmarshal([]byte(items), &e.Items) != nil || e.Items == nil {
		e.Items = []apiv1.DNSChangeItem{}
	}
	return e, nil
}

func historyEntry(r *store.ReadTx, id string, seq uint64) (apiv1.DNSHistoryEntry, error) {
	row := r.QueryRow(`SELECT seq, at, actor_kind, actor_id, kind, comment, revision, serial, undo_of, items FROM dns_history
		WHERE domain_id = ? AND seq = ?`, id, int64(seq))
	e, err := scanHistory(r, row, id)
	if apiv1.CodeOf(err) != "" && isNoRows(err) {
		return e, apiv1.Errorf(apiv1.CodeNotFound, "history entry %d of %s not found (pruned or never written)", seq, id)
	}
	return e, err
}

func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows) || strings.Contains(err.Error(), sql.ErrNoRows.Error())
}

// checkUndoable refuses undo of entries that are not user changes.
func checkUndoable(r *store.ReadTx, id string, seq uint64) error {
	e, err := historyEntry(r, id, seq)
	if err != nil {
		return err
	}
	switch e.Kind {
	case apiv1.HistoryZone, apiv1.HistoryACME, apiv1.HistorySettings:
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "history entry %d (%s) cannot be undone: its owner keeps those records", seq, e.Kind).WithField("undo_of")
	}
	return nil
}

// Undo previews the reversal of history entry seq of domain id: the
// answer's change_set restores every set as the entry found it, each
// change guarded by the version the entry left (so a set changed since
// shows as revision_mismatch).
func (s *Service) Undo(ctx context.Context, id string, seq uint64) (apiv1.DNSChangePreview, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.DNSChangePreview{}, err
	}
	var (
		state *state
		entry apiv1.DNSHistoryEntry
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		var err error
		if state, err = s.readState(r, id); err != nil {
			return err
		}
		if !state.hosted() {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is kept at a DNS provider; Eridian has no history of it", state.dom.Name)
		}
		if err := checkUndoable(r, id, seq); err != nil {
			return err
		}
		entry, err = historyEntry(r, id, seq)
		return err
	})
	if err != nil {
		return apiv1.DNSChangePreview{}, err
	}
	cs := apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, ExpectedRevision: state.dom.Revision, UndoOf: seq,
		Comment: "undo of change " + strconv.FormatUint(seq, 10)}
	for _, it := range entry.Items {
		version := ""
		if it.After != nil {
			version = it.After.Version
		}
		switch {
		case it.Before == nil && it.After == nil:
			continue
		case it.Before == nil: // created: delete it again
			cs.Changes = append(cs.Changes, apiv1.DNSChange{Op: apiv1.DNSDelete, Name: it.Name, Type: it.Type, Version: version})
		default: // updated or deleted: put the old set back
			cs.Changes = append(cs.Changes, apiv1.DNSChange{Op: apiv1.DNSUpsert, Name: it.Name, Type: it.Type, TTL: it.Before.TTL,
				Values: it.Before.Values, Version: version})
		}
	}
	if len(cs.Changes) == 0 {
		return apiv1.DNSChangePreview{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "history entry %d changed nothing to undo", seq)
	}
	p := s.preview(state, cs)
	// A set deleted by the entry and created again since is "changed since".
	for i, ch := range cs.Changes {
		it := entry.Items[0]
		for _, e := range entry.Items {
			if e.Name == ch.Name && e.Type == ch.Type {
				it = e
			}
		}
		if it.After == nil && ch.Op == apiv1.DNSUpsert && i < len(p.Items) && p.Items[i].Before != nil {
			p.Problems = append(p.Problems, apiv1.DNSProblem{Field: "changes[" + strconv.Itoa(i) + "].version", Code: apiv1.CodeRevisionMismatch,
				Message: ch.Name + " " + string(ch.Type) + " changed since: it was created again after the change"})
		}
	}
	p.ChangeSet = &cs
	return p, nil
}

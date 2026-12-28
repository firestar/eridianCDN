package dnshost

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Address records of nameserver names at a DNS provider (contract v50).
// The nameserver domain may be kept at a provider: the controller then
// writes each name's A and AAAA sets there. Ownership is a
// dns_nameserver_records row with managed = 1 (owner nameserver, the
// server). What is about to be written is stored first (pending), so that a
// controller that stops in between still knows its own record. A set
// without either is never changed or deleted. adopted = 1 marks a set that was
// there before with the wanted values: Eridian keeps its addresses current
// but leaves it in place when the name is not needed any more. Every write
// names the version it read, so a set changed in between is left alone.

// nsKey identifies a record row: one name and type at one provider.
type nsKey struct{ provider, name, typ string }

type nsRow struct {
	key              nsKey
	domainID, domain string
	nodeID           string
	values           []string // last written or adopted
	pending          []string // being written, or the outcome is not known
	managed          bool
	adopted          bool
	state            apiv1.NameserverRecordState
	reason           string
	found            []apiv1.NameserverFoundRecord
	created          time.Time
	changed, checked time.Time
}

func readNSRows(r *store.ReadTx) (map[nsKey]nsRow, error) {
	rows, err := r.Query(`SELECT provider_id, name, type, domain_id, domain, node_id, record_values, managed, adopted, state, reason, found,
		created_at, changed_at, checked_at, pending_values FROM dns_nameserver_records`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[nsKey]nsRow{}
	for rows.Next() {
		var (
			w                          nsRow
			values, state, found, pend string
			created, changed, checked  int64
		)
		if err := rows.Scan(&w.key.provider, &w.key.name, &w.key.typ, &w.domainID, &w.domain, &w.nodeID, &values, &w.managed, &w.adopted, &state,
			&w.reason, &found, &created, &changed, &checked, &pend); err != nil {
			return nil, store.DBError(r.Context(), err, "read nameserver records")
		}
		_ = json.Unmarshal([]byte(values), &w.values)
		_ = json.Unmarshal([]byte(pend), &w.pending)
		w.state, w.found = apiv1.NameserverRecordState(state), unmarshalFound(found)
		w.created, w.changed, w.checked = store.FromNanos(created), store.FromNanos(changed), store.FromNanos(checked)
		out[w.key] = w
	}
	return out, store.DBError(r.Context(), rows.Err(), "read nameserver records")
}

func upsertNSRow(tx *store.Tx, w nsRow) error {
	list := func(v []string) string {
		if v == nil {
			v = []string{}
		}
		return string(mustJSON(v))
	}
	found := w.found
	if found == nil {
		found = []apiv1.NameserverFoundRecord{}
	}
	at := func(t time.Time) int64 {
		if t.IsZero() {
			return 0
		}
		return store.Nanos(t)
	}
	_, err := tx.Exec(`INSERT INTO dns_nameserver_records (provider_id, name, type, domain_id, domain, node_id, record_values, managed, adopted, state, reason,
		found, created_at, changed_at, checked_at, pending_values) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (provider_id, name, type) DO UPDATE SET domain_id = excluded.domain_id, domain = excluded.domain, node_id = excluded.node_id,
		record_values = excluded.record_values, managed = excluded.managed, adopted = excluded.adopted, state = excluded.state, reason = excluded.reason,
		found = excluded.found, changed_at = excluded.changed_at, checked_at = excluded.checked_at,
		pending_values = excluded.pending_values`,
		w.key.provider, w.key.name, w.key.typ, w.domainID, w.domain, w.nodeID, list(w.values), w.managed, w.adopted, string(w.state), w.reason,
		string(mustJSON(found)), store.Nanos(w.created), at(w.changed), at(w.checked), list(w.pending))
	return err
}

func deleteNSRow(tx *store.Tx, k nsKey) error {
	_, err := tx.Exec(`DELETE FROM dns_nameserver_records WHERE provider_id = ? AND name = ? AND type = ?`, k.provider, k.name, k.typ)
	return err
}

// addressTypes in the order they are written.
var addressTypes = []apiv1.RecordType{apiv1.RecordA, apiv1.RecordAAAA}

// providerNameState is the state of a at the provider of dom, from the
// last pass (both rows of a name carry it).
func providerNameState(a *autoName, dom *apiv1.DNSDomain, rows map[nsKey]nsRow) nameState {
	out := nameState{state: apiv1.NSRecordPending}
	for _, t := range addressTypes {
		w, ok := rows[nsKey{dom.ProviderID, a.name, string(t)}]
		if !ok || w.nodeID != a.nodeID {
			return nameState{state: apiv1.NSRecordPending}
		}
		out = nameState{state: w.state, reason: w.reason, found: w.found}
		if w.state == apiv1.NSRecordInSync && !slices.Equal(w.values, a.want(t)) {
			return nameState{state: apiv1.NSRecordPending} // addresses changed since
		}
	}
	return out
}

// nameRetry is the backoff of one name after a provider failure.
type nameRetry struct {
	fails int
	next  time.Time
}

func retryKey(provider string, a *autoName) string {
	return strings.Join([]string{provider, a.name, a.nodeID, strings.Join(a.v4, ","), strings.Join(a.v6, ",")}, "|")
}

// SyncNameRecords brings the names' records at the DNS provider up to date
// when something changed, a retry is due or apiv1.ZoneDNSInterval passed
// since the last pass, and removes records Eridian owns there that no name
// needs any more.
func (s *Service) SyncNameRecords(ctx context.Context) error {
	_, err := s.syncNameRecords(ctx, "")
	return err
}

// takeOverAtProvider is a pass over server nodeID's name that also replaces
// what holds it; it returns the replaced sets, or the provider's error.
func (s *Service) takeOverAtProvider(ctx context.Context, nodeID string) ([]apiv1.NameserverFoundRecord, error) {
	return s.syncNameRecords(ctx, nodeID)
}

func (s *Service) syncNameRecords(ctx context.Context, takeOver string) ([]apiv1.NameserverFoundRecord, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	var (
		f    *fleet
		rows map[nsKey]nsRow
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		if rows, err = readNSRows(r); err != nil {
			return err
		}
		f, err = s.readFleet(r)
		return err
	}); err != nil {
		return nil, err
	}
	var wants []*autoName
	dom := f.names.Domain
	if dom != nil && dom.Backend == apiv1.DNSBackendProvider {
		for _, id := range f.order {
			if a := f.auto[id]; a != nil && a.dup == "" && !a.noAddress() {
				wants = append(wants, a)
			}
		}
	}
	if len(wants) == 0 && len(rows) == 0 {
		return nil, nil
	}
	now := s.now()
	fp := recordsFingerprint(dom, wants, rows)
	s.mu.Lock()
	due := fp != s.recordsFP || now.Sub(s.recordsAt) >= apiv1.ZoneDNSInterval
	for _, b := range s.nameRetries {
		due = due || !now.Before(b.next)
	}
	s.mu.Unlock()
	if !due && takeOver == "" {
		return nil, nil
	}
	if s.opts.Providers == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "editing records at DNS providers is not available in this build")
	}

	var (
		writes   []nsRow
		deletes  []nsKey
		replaced []apiv1.NameserverFoundRecord
		failure  error
		outcome  = map[string]map[string]string{} // domain ID -> key -> action
		touched  = map[string]string{}            // domain ID -> name
	)
	note := func(domainID, domain, key string, act apiv1.DNSChangeAction) {
		if outcome[domainID] == nil {
			outcome[domainID] = map[string]string{}
		}
		outcome[domainID][key], touched[domainID] = string(act), domain
	}
	// Names in the current domain keep their records, also of a server
	// that has lost its addresses for now.
	needed := map[string]bool{}
	for _, a := range f.auto {
		needed[a.name] = true
	}
	retries := map[string]nameRetry{}
	for _, a := range wants {
		pair := s.nameRows(dom, a, rows, now)
		if takeOver != "" && a.nodeID != takeOver {
			continue
		}
		key := retryKey(dom.ProviderID, a)
		s.mu.Lock()
		b, failed := s.nameRetries[key]
		s.mu.Unlock()
		if failed && takeOver == "" && now.Before(b.next) {
			retries[key] = b
			continue
		}
		rep, err := s.reconcileName(ctx, st, dom, a, pair, takeOver == a.nodeID, now, func(k string, act apiv1.DNSChangeAction) { note(dom.ID, dom.Name, k, act) })
		replaced = append(replaced, rep...)
		if err != nil {
			failure = err
			b.fails++
			b.next = now.Add(min(nameBackoff<<min(b.fails-1, 8), apiv1.ZoneDNSInterval))
			retries[key] = b
			s.log.Warn("nameserver address records not written; retrying", "domain", dom.Name, "name", a.name, "server", a.nodeID, "retry_at", b.next, "err", err)
		}
		for _, w := range pair {
			writes = append(writes, *w)
		}
	}
	if takeOver == "" {
		for _, k := range sortedNSKeys(rows) {
			w := rows[k]
			if dom != nil && w.domainID == dom.ID && needed[k.name] {
				// Wanted: handled above. After the domain moved to another
				// provider the old one keeps its copy, because resolvers use
				// it until the delegation changed.
				continue
			}
			gone, err := s.removeNameSet(ctx, w, func(act apiv1.DNSChangeAction) { note(w.domainID, w.domain, k.name+"/"+k.typ, act) })
			if err != nil {
				key := "remove|" + k.provider + "|" + k.name + "|" + k.typ
				s.mu.Lock()
				b := s.nameRetries[key]
				s.mu.Unlock()
				b.fails++
				b.next = now.Add(min(nameBackoff<<min(b.fails-1, 8), apiv1.ZoneDNSInterval))
				retries[key] = b
				s.log.Warn("nameserver address record not removed; retrying", "domain", w.domain, "name", k.name, "type", k.typ, "err", err)
				continue
			}
			if gone {
				deletes = append(deletes, k)
			}
		}
	}
	if err := st.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		for _, w := range writes {
			if err := upsertNSRow(tx, w); err != nil {
				return err
			}
		}
		for _, k := range deletes {
			if err := deleteNSRow(tx, k); err != nil {
				return err
			}
		}
		for id, o := range outcome {
			if _, err := tx.Append(dnsEvent(apiv1.AuditDNSRecordsChanged, nsNamesActor, id, 0, map[string]any{"domain_id": id,
				"domain": touched[id], "backend": apiv1.DNSBackendProvider, "outcome": o})); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if takeOver != "" {
		return replaced, failure
	}
	for _, w := range writes {
		rows[w.key] = w
	}
	for _, k := range deletes {
		delete(rows, k)
	}
	s.mu.Lock()
	s.nameRetries, s.recordsAt, s.recordsFP = retries, now, recordsFingerprint(dom, wants, rows)
	s.mu.Unlock()
	return nil, nil
}

// nameBackoff is the first retry delay after a provider failure; it doubles
// up to apiv1.ZoneDNSInterval.
const nameBackoff = 30 * time.Second

func recordsFingerprint(dom *apiv1.DNSDomain, wants []*autoName, rows map[nsKey]nsRow) string {
	var b strings.Builder
	if dom != nil {
		fmt.Fprintf(&b, "%s|%s|%d\n", dom.ID, dom.ProviderID, dom.EffectiveTTL())
	}
	for _, a := range wants {
		fmt.Fprintln(&b, retryKey("", a))
	}
	for _, k := range sortedNSKeys(rows) {
		fmt.Fprintf(&b, "row|%s|%s|%s|%s|%t|%s\n", k.provider, k.name, k.typ, rows[k].nodeID, rows[k].managed, strings.Join(rows[k].pending, ","))
	}
	return b.String()
}

func sortedNSKeys(rows map[nsKey]nsRow) []nsKey {
	keys := make([]nsKey, 0, len(rows))
	for k := range rows {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b nsKey) int {
		return strings.Compare(a.provider+" "+a.name+" "+a.typ, b.provider+" "+b.name+" "+b.typ)
	})
	return keys
}

// nameRows are the A and AAAA rows of a, existing or new. A row of a name
// another server had is taken along: the record is Eridian's either way.
func (s *Service) nameRows(dom *apiv1.DNSDomain, a *autoName, rows map[nsKey]nsRow, now time.Time) []*nsRow {
	var out []*nsRow
	for _, t := range addressTypes {
		k := nsKey{dom.ProviderID, a.name, string(t)}
		w, ok := rows[k]
		if !ok {
			w = nsRow{key: k, created: now}
		}
		w.domainID, w.domain, w.nodeID = dom.ID, dom.Name, a.nodeID
		out = append(out, &w)
	}
	return out
}

// ours reports whether f, found at a name, is what an earlier write of
// Eridian left there whose outcome is not stored (pending): all of it, or a
// part when the provider stopped in the middle.
func ours(f apiv1.NameserverFoundRecord, pending []string) bool {
	return len(pending) > 0 && len(f.Values) > 0 && (ownerEditable(f.Owner) || f.Owner == apiv1.OwnerNameserver) && !f.ReadOnly && !f.Proxied &&
		!slices.ContainsFunc(f.Values, func(v string) bool { return !slices.Contains(pending, v) })
}

// writeSet makes w's set at the provider want (none: delete it) if it still
// has version. What is about to be written is stored first (pending), so a
// record is known as Eridian's own also when the controller stops before it
// can store the outcome.
func (s *Service) writeSet(ctx context.Context, st *store.Store, dom *apiv1.DNSDomain, w *nsRow, want []string, version string, now time.Time) error {
	p, t := s.opts.Providers, apiv1.RecordType(w.key.typ)
	if len(want) > 0 {
		next := *w
		next.pending, next.state, next.reason, next.found = slices.Clone(want), apiv1.NSRecordPending, "", nil
		if err := st.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error { return upsertNSRow(tx, next) }); err != nil {
			return err
		}
		w.pending = next.pending
	}
	err := p.WriteNameserverSet(ctx, w.key.provider, dom.Name, w.key.name, t, want, dom.EffectiveTTL(), version)
	if err == nil {
		w.managed, w.values, w.changed, w.pending = len(want) > 0, slices.Clone(want), now, nil
		if len(want) == 0 {
			w.adopted = false
		}
		return nil
	}
	if len(want) == 0 {
		return err
	}
	if apiv1.CodeOf(err) == apiv1.CodeRevisionMismatch {
		w.pending = nil // refused before anything was written
		return err
	}
	// An error does not say that nothing was written. Look, so that a record
	// someone makes by hand after a refusal is not taken for this write;
	// when that is not possible either, the next pass decides.
	cur, rerr := p.ReadRecordSet(ctx, w.key.provider, dom.Name, w.key.name, t)
	if rerr != nil {
		return err
	}
	if cur != nil {
		if f := foundRecord(cur); ours(f, w.pending) {
			w.managed, w.values, w.changed = true, f.Values, now
		}
	}
	w.pending = nil
	return err
}

// reconcileName brings one name to its addresses. Both rows of pair get the
// name's state. With force, foreign address sets are replaced (returned).
func (s *Service) reconcileName(ctx context.Context, st *store.Store, dom *apiv1.DNSDomain, a *autoName, pair []*nsRow, force bool, now time.Time,
	note func(key string, act apiv1.DNSChangeAction)) (replaced []apiv1.NameserverFoundRecord, err error) {
	settle := func(state apiv1.NameserverRecordState, reason string, found []apiv1.NameserverFoundRecord) {
		for _, w := range pair {
			w.state, w.reason, w.found, w.checked = state, reason, found, now
		}
	}
	fail := func(err error) error {
		settle(apiv1.NSRecordError, truncate("the DNS provider did not take the records: "+errMessage(err), 400), nil)
		return err
	}
	p := s.opts.Providers
	cname, err := p.ReadRecordSet(ctx, dom.ProviderID, dom.Name, a.name, apiv1.RecordCNAME)
	if err != nil {
		return nil, fail(err)
	}
	var foreign []apiv1.NameserverFoundRecord
	if cname != nil {
		foreign = append(foreign, foundRecord(cname))
	}
	cur := make([]*apiv1.DNSRecordSet, len(pair))
	mine := make([]bool, len(pair))
	for i, w := range pair {
		t := addressTypes[i]
		if cur[i], err = p.ReadRecordSet(ctx, dom.ProviderID, dom.Name, a.name, t); err != nil {
			return nil, fail(err)
		}
		// What is there now tells how an interrupted write ended.
		pending := w.pending
		w.pending = nil
		if cur[i] == nil {
			// Gone at the provider: what was ours is written again, and is
			// Eridian's own then.
			mine[i], w.adopted = w.managed, false
			continue
		}
		f := foundRecord(cur[i])
		switch {
		case ours(f, pending):
			mine[i], w.managed, w.values = true, true, f.Values
		case w.managed && f.Owner == apiv1.OwnerNameserver && !f.ReadOnly:
			mine[i] = true
		case ownerEditable(f.Owner) && !f.ReadOnly && !f.Proxied && len(f.Values) > 0 && slices.Equal(f.Values, a.want(t)):
			mine[i], w.adopted = true, true // equal values are adopted silently
		default:
			w.managed, w.adopted = false, false // someone else's now (e.g. a zone route)
			foreign = append(foreign, f)
		}
	}
	if len(foreign) > 0 && force && replaceable(foreign) {
		replaced = foreign
		foreign = nil
	}
	for i, w := range pair {
		t := addressTypes[i]
		want := a.want(t)
		if len(foreign) > 0 && !mine[i] {
			continue // clash: nothing new is created beside foreign records
		}
		var have []string
		version := ""
		act := apiv1.DNSCreate
		if cur[i] != nil {
			f := foundRecord(cur[i])
			have, version, act = f.Values, cur[i].Version, apiv1.DNSUpdate
			if f.Proxied {
				have = nil // written again without the proxy
			}
		}
		switch {
		case len(want) == 0 && cur[i] == nil:
			w.managed, w.adopted, w.values = false, false, nil
			continue
		case len(want) == 0:
			act = apiv1.DNSRemove
		case slices.Equal(have, want):
			w.managed, w.values = true, slices.Clone(want)
			continue
		}
		if err := s.writeSet(ctx, st, dom, w, want, version, now); err != nil {
			return replaced, fail(err)
		}
		note(a.name+"/"+string(t), act)
	}
	if len(foreign) > 0 {
		settle(apiv1.NSRecordClash, clashReason(a.name, foreign), foreign)
		return replaced, nil
	}
	settle(apiv1.NSRecordInSync, "", nil)
	return replaced, nil
}

// removeNameSet deletes the set of a row no name needs any more, if Eridian
// created it or took it over and it is unchanged; gone reports that the row
// can be dropped.
func (s *Service) removeNameSet(ctx context.Context, w nsRow, note func(apiv1.DNSChangeAction)) (gone bool, err error) {
	if !w.managed && len(w.pending) == 0 {
		return true, nil
	}
	if w.adopted {
		s.log.Info("adopted nameserver record left at the provider", "domain", w.domain, "name", w.key.name, "type", w.key.typ)
		return true, nil
	}
	t := apiv1.RecordType(w.key.typ)
	cur, err := s.opts.Providers.ReadRecordSet(ctx, w.key.provider, w.domain, w.key.name, t)
	if err != nil {
		if e, ok := err.(*apiv1.Error); ok && (e.Code == apiv1.CodeNotFound || e.Code == apiv1.CodeFailedPrecondition && e.Field == "provider_id") {
			s.log.Warn("DNS provider of a nameserver record is gone or no longer has its zone; the record is left there", "domain", w.domain, "name", w.key.name, "type", t)
			return true, nil
		}
		return false, err
	}
	if cur == nil {
		return true, nil
	}
	f := foundRecord(cur)
	if unchanged := w.managed && f.Owner == apiv1.OwnerNameserver && !f.ReadOnly && slices.Equal(f.Values, w.values); !unchanged && !ours(f, w.pending) {
		s.log.Info("nameserver record changed by someone else; left at the provider", "domain", w.domain, "name", w.key.name, "type", t)
		return true, nil
	}
	if err := s.opts.Providers.WriteNameserverSet(ctx, w.key.provider, w.domain, w.key.name, t, nil, 0, cur.Version); err != nil {
		return false, err
	}
	note(apiv1.DNSRemove)
	return true, nil
}

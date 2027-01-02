package dnshost

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// who is the owner a plan writes as.
type who struct {
	owner apiv1.RecordOwner
	ref   string
	// adopt lets a zone owner take over a user set or another zone's set
	// (OwnedChange.Adopt); acme and system sets are never taken.
	adopt bool
}

var asUser = who{owner: apiv1.OwnerUser}

// state is one domain as a plan reads it.
type state struct {
	dom *apiv1.DNSDomain
	cur []apiv1.DNSRecordSet // stored (hosted) or read (provider) sets
	f   *fleet
	ts  []target
}

func (st *state) hosted() bool { return st.dom.Backend == apiv1.DNSBackendEridian }

// plan is the outcome of a change set against a state (contract 4.1).
type plan struct {
	items    []apiv1.DNSChangeItem
	changes  []apiv1.DNSChange // normalized, aligned with items
	next     []apiv1.DNSRecordSet
	problems []apiv1.DNSProblem
	warnings []apiv1.DNSWarning
	changed  bool
}

func (p *plan) problem(field string, code apiv1.Code, format string, a ...any) {
	p.problems = append(p.problems, apiv1.DNSProblem{Field: field, Code: code, Message: fmt.Sprintf(format, a...)})
}

func (p *plan) err() error {
	if len(p.problems) == 0 {
		return nil
	}
	pr := p.problems[0]
	e := apiv1.NewError(pr.Code, pr.Message).WithField(pr.Field)
	if len(p.problems) > 1 {
		e = e.WithDetail("problems", strconv.Itoa(len(p.problems)))
	}
	return e
}

func warn(code, name string, t apiv1.RecordType, format string, a ...any) apiv1.DNSWarning {
	return apiv1.DNSWarning{Code: code, Name: name, Type: t, Message: fmt.Sprintf(format, a...)}
}

// makePlan applies changes to st as owner w, checking the rules of
// contract section 4.1 one by one.
func makePlan(st *state, changes []apiv1.DNSChange, w who) plan {
	var p plan
	hosted := st.hosted()
	cur := map[string]apiv1.DNSRecordSet{}
	for _, rs := range st.cur {
		cur[rs.Key()] = rs
	}
	next := map[string]apiv1.DNSRecordSet{}
	for k, rs := range cur {
		next[k] = rs
	}
	sys := map[string]bool{}
	kept := keptNames(st)
	if hosted {
		for _, rs := range systemSets(st.dom, st.ts) {
			sys[rs.Key()] = true
		}
	}
	ownedAt := map[string]apiv1.DNSRecordSet{} // name -> an owned set there
	for _, rs := range st.cur {
		if !ownerOf(rs).Editable() {
			ownedAt[rs.Name] = rs
		}
	}
	seen := map[string]int{}
	changedBy := map[string]int{}
	for i, ch := range changes {
		f := fmt.Sprintf("changes[%d]", i)
		n, err := apiv1.NormalizeChange(ch, st.dom.Name, hosted)
		if err != nil {
			e, _ := err.(*apiv1.Error)
			if e == nil {
				e = apiv1.Wrap(apiv1.CodeInvalidArgument, err, err.Error())
			}
			p.problem(f+"."+e.Field, e.Code, "%s", e.Message)
			continue
		}
		key := apiv1.RecordKey(n.Name, n.Type)
		if j, dup := seen[key]; dup {
			p.problem(f, apiv1.CodeInvalidArgument, "changes[%d] and changes[%d] both change %s %s; one change per set", j, i, n.Name, n.Type)
			continue
		}
		seen[key] = i
		before, has := cur[key]
		switch {
		case sys[key]:
			p.problem(f+".name", apiv1.CodeFailedPrecondition, "%s %s is derived from the domain's nameservers; change nameserver_node_ids or the servers' public names instead", n.Name, n.Type)
			continue
		case kept[n.Name] && n.Op != apiv1.DNSDelete && holdsName(n.Type):
			// The other address family or a CNAME beside a nameserver's
			// address would send resolvers elsewhere (contract v50).
			p.problem(f+".name", apiv1.CodeFailedPrecondition, "%s is a nameserver's name; its address records follow the server", n.Name)
			continue
		case has && before.ReadOnly:
			p.problem(f+".name", apiv1.CodeFailedPrecondition, "%s %s is read-only: %s", n.Name, n.Type, before.ReadOnlyReason)
			continue
		case has && w.owner == apiv1.OwnerUser && !ownerOf(before).Editable():
			p.problems = append(p.problems, apiv1.OwnedProblem(f, before.Owner, before.OwnerRef,
				fmt.Sprintf("%s %s is kept by %s %s (owner %s); it changes with its owner", n.Name, n.Type, ownerNoun(before.Owner), before.OwnerRef, before.Owner)))
			continue
		case has && w.owner != apiv1.OwnerUser && (ownerOf(before) != w.owner || before.OwnerRef != w.ref) &&
			!(w.adopt && adoptable(w.owner, ownerOf(before))):
			p.problems = append(p.problems, apiv1.OwnedProblem(f, ownerOf(before), before.OwnerRef,
				fmt.Sprintf("%s %s is kept by owner %s %s; %s %s cannot shadow it", n.Name, n.Type, ownerOf(before), before.OwnerRef, w.owner, w.ref)))
			continue
		}
		if n.Version != "" && (!has || before.Version != n.Version) {
			what := "changed since it was read"
			if !has {
				what = "does not exist any more"
			}
			p.problem(f+".version", apiv1.CodeRevisionMismatch, "%s %s %s", n.Name, n.Type, what)
			continue
		}
		item := apiv1.DNSChangeItem{Name: n.Name, Type: n.Type}
		if has {
			b := before
			item.Before = &b
		}
		if n.Version == "" && has && !hosted && w.owner == apiv1.OwnerUser {
			item.Warnings = append(item.Warnings, warn(apiv1.WarnNoVersion, n.Name, n.Type, "%s %s is replaced as it is now, without a version check", n.Name, n.Type))
		}
		switch n.Op {
		case apiv1.DNSDelete:
			if !has {
				item.Action = apiv1.DNSUnchanged
			} else {
				item.Action = apiv1.DNSRemove
				delete(next, key)
			}
		default:
			after := apiv1.DNSRecordSet{Name: n.Name, Type: n.Type, TTL: n.TTL, Values: n.Values, Owner: w.owner, OwnerRef: w.ref}
			if hosted {
				after = canonical(after)
			} else {
				after.Proxied = n.Proxied
			}
			switch {
			case has && hosted && before.Version == after.Version:
				item.Action = apiv1.DNSUnchanged
			case has && !hosted && sameProviderSet(before, after):
				item.Action = apiv1.DNSUnchanged
			case has:
				item.Action = apiv1.DNSUpdate
			default:
				item.Action = apiv1.DNSCreate
			}
			a := after
			item.After = &a
			next[key] = after
			if hosted && n.Type == apiv1.RecordALIAS {
				for _, t := range assigned(st.ts) {
					if sv := st.f.byID[t.nodeID]; sv != nil && !sv.view.Report.Has(apiv1.FeatureDNSAlias) {
						p.problem(f+".type", apiv1.CodeFailedPrecondition, "nameserver %s cannot answer ALIAS records (its build lacks feature alias)", t.nodeName)
						break
					}
				}
			}
		}
		if item.Action != apiv1.DNSUnchanged {
			p.changed = true
			changedBy[key] = i
			if w.owner == apiv1.OwnerUser {
				item.Warnings = append(item.Warnings, changeWarnings(n, item.Action)...)
				if o, ok := ownedAt[n.Name]; ok && o.Key() != key {
					item.Warnings = append(item.Warnings, warn(apiv1.WarnOwnedRecord, n.Name, n.Type, "%s also has %s records kept by %s %s", n.Name, o.Type, ownerNoun(o.Owner), o.OwnerRef))
				}
			}
		}
		p.items = append(p.items, item)
		p.changes = append(p.changes, n)
	}
	p.next = make([]apiv1.DNSRecordSet, 0, len(next))
	for _, rs := range next {
		p.next = append(p.next, rs)
	}
	sortSets(p.next)
	// A delegation (an NS set below the apex) hands every name at and below
	// it to other nameservers, so it may not cover a set kept by an owner
	// (zone records, a DNS-01 challenge), in either order: a user could
	// otherwise take an owned name over without changing it, and an owner
	// would write records that are only glue (card D8 security review).
	// Only checked when this change set touches the NS or the owned set.
	if len(p.problems) == 0 && p.changed {
		for _, ns := range p.next {
			if ns.Type != apiv1.RecordNS || ns.Name == apiv1.ApexName {
				continue
			}
			for _, o := range p.next {
				if ownerOf(o).Editable() || (o.Name != ns.Name && !strings.HasSuffix(o.Name, "."+ns.Name)) {
					continue
				}
				i, byNS := changedBy[ns.Key()]
				j, byOwned := changedBy[o.Key()]
				if !byNS && !byOwned {
					continue
				}
				if !byNS {
					i = j
				}
				p.problems = append(p.problems, apiv1.OwnedProblem(fmt.Sprintf("changes[%d]", i), ownerOf(o), o.OwnerRef,
					fmt.Sprintf("%s %s is kept by %s %s; delegating %s to other nameservers would take it over", o.Name, o.Type, ownerNoun(o.Owner), o.OwnerRef, ns.Name)))
			}
		}
	}
	if len(p.problems) == 0 && p.changed {
		check := slices.Clone(p.next)
		if hosted {
			for _, rs := range systemSets(st.dom, st.ts) {
				if rs.Name != apiv1.ApexName {
					check = append(check, rs)
				}
			}
			sortSets(check)
		}
		if err := apiv1.CheckRecordSets(stripSystemApex(check), hosted); err != nil {
			e := err.(*apiv1.Error)
			field := e.Field
			if idx, rest, ok := recordSetIndex(field); ok && idx < len(check) {
				if i, by := changedBy[check[idx].Key()]; by {
					field = fmt.Sprintf("changes[%d]%s", i, rest)
				} else {
					field = check[idx].Name + "/" + string(check[idx].Type)
				}
			}
			p.problem(field, e.Code, "%s", e.Message)
		}
	}
	return p
}

// stripSystemApex leaves the derived apex NS out (CheckRecordSets refuses
// apex NS on hosted domains; it is not a stored set).
func stripSystemApex(sets []apiv1.DNSRecordSet) []apiv1.DNSRecordSet {
	return slices.DeleteFunc(sets, func(rs apiv1.DNSRecordSet) bool {
		return rs.Owner == apiv1.OwnerSystem && rs.Name == apiv1.ApexName
	})
}

// recordSetIndex parses "record_sets[i]rest".
func recordSetIndex(field string) (int, string, bool) {
	rest, ok := strings.CutPrefix(field, "record_sets[")
	if !ok {
		return 0, "", false
	}
	num, rest, ok := strings.Cut(rest, "]")
	if !ok {
		return 0, "", false
	}
	i, err := strconv.Atoi(num)
	return i, rest, err == nil
}

func sameProviderSet(a, b apiv1.DNSRecordSet) bool {
	pa, pb := a.Proxied != nil && *a.Proxied, b.Proxied != nil && *b.Proxied
	return a.TTL == b.TTL && slices.Equal(a.Values, b.Values) && pa == pb
}

// adoptable reports whether owned writes of owner with adopt on may take
// over a set held by before: a zone route takes user and zone sets, a site
// service (contract v51) user and service sets; ACME, nameserver and
// system sets are never taken.
func adoptable(owner, before apiv1.RecordOwner) bool {
	switch owner {
	case apiv1.OwnerZone:
		return before == apiv1.OwnerUser || before == apiv1.OwnerZone
	case apiv1.OwnerService:
		return before == apiv1.OwnerUser || before == apiv1.OwnerService
	}
	return false
}

func ownerNoun(o apiv1.RecordOwner) string {
	switch o {
	case apiv1.OwnerZone:
		return "zone route"
	case apiv1.OwnerService:
		return "site service"
	case apiv1.OwnerACME:
		return "certificate"
	case apiv1.OwnerNameserver:
		return "the nameserver name of server"
	}
	return string(o)
}

// changeWarnings are the per-change warnings of a user change.
func changeWarnings(n apiv1.DNSChange, act apiv1.DNSChangeAction) []apiv1.DNSWarning {
	var out []apiv1.DNSWarning
	mail := n.Type == apiv1.RecordMX || n.Name == "_dmarc" || strings.HasPrefix(n.Name, "_dmarc.") || strings.Contains(n.Name, "._domainkey") ||
		strings.HasPrefix(n.Name, "_domainkey") || (n.Type == apiv1.RecordTXT && slices.ContainsFunc(n.Values, func(v string) bool { return strings.HasPrefix(v, "v=spf1") }))
	if mail {
		out = append(out, warn(apiv1.WarnMailRecords, n.Name, n.Type, "%s %s affects mail delivery; check it twice", n.Name, n.Type))
	}
	if act == apiv1.DNSCreate && apiv1.IsWildcard(n.Name) {
		out = append(out, warn(apiv1.WarnWildcard, n.Name, n.Type, "%s answers every name below it that has no records of its own", n.Name))
	}
	return out
}

// ---- reading state ----

// readState reads domain id's state; provider domains read their sets
// through Options.Providers (outside the transaction).
func (s *Service) readState(r *store.ReadTx, id string) (*state, error) {
	dom, err := loadDomain(r, id)
	if err != nil {
		return nil, err
	}
	st := &state{dom: &dom}
	if st.f, err = s.readFleet(r); err != nil {
		return nil, err
	}
	if st.hosted() {
		st.ts = targets(st.f, &dom)
		st.cur, err = loadSets(r, id)
	}
	return st, err
}

func (s *Service) providerSets(ctx context.Context, dom *apiv1.DNSDomain) ([]apiv1.DNSRecordSet, error) {
	if s.opts.Providers == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "editing records at DNS providers is not available in this build")
	}
	sets, err := s.opts.Providers.ListRecordSets(ctx, dom.ProviderID, dom.Name)
	if err != nil {
		s.providerFailed(ctx, dom, err)
		return nil, err
	}
	s.providerOK(ctx, dom)
	for i := range sets {
		if sets[i].Owner == "" {
			sets[i].Owner = apiv1.OwnerUser
		}
	}
	sortSets(sets)
	return sets, nil
}

// view reads a domain's state in one transaction (provider sets live).
func (s *Service) view(ctx context.Context, id string) (*state, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out *state
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		out, err = s.readState(r, id)
		return err
	}); err != nil {
		return nil, err
	}
	if !out.hosted() {
		if out.cur, err = s.providerSets(ctx, out.dom); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---- preview and apply ----

// Preview previews change set cs on domain id (never writes).
func (s *Service) Preview(ctx context.Context, id string, cs apiv1.DNSChangeSet) (apiv1.DNSChangePreview, error) {
	if err := cs.Validate(); err != nil {
		return apiv1.DNSChangePreview{}, err
	}
	dom, err := s.Get(ctx, id)
	if err != nil {
		return apiv1.DNSChangePreview{}, err
	}
	if dom.Backend == apiv1.DNSBackendProvider {
		if s.opts.Providers == nil {
			return apiv1.DNSChangePreview{}, apiv1.NewError(apiv1.CodeUnavailable, "editing records at DNS providers is not available in this build")
		}
		p, err := s.opts.Providers.PreviewChanges(ctx, dom.ProviderID, dom.Name, cs)
		if err != nil {
			return apiv1.DNSChangePreview{}, err
		}
		p.Schema, p.DomainID, p.Domain, p.Revision = apiv1.SchemaDNSChangePreview, dom.ID, dom.Name, dom.Revision
		if p.Items == nil {
			p.Items = []apiv1.DNSChangeItem{}
		}
		return p, nil
	}
	st, err := s.view(ctx, id)
	if err != nil {
		return apiv1.DNSChangePreview{}, err
	}
	return s.preview(st, cs), nil
}

func (s *Service) preview(st *state, cs apiv1.DNSChangeSet) apiv1.DNSChangePreview {
	p := makePlan(st, cs.Changes, asUser)
	out := apiv1.DNSChangePreview{Schema: apiv1.SchemaDNSChangePreview, DomainID: st.dom.ID, Domain: st.dom.Name, Revision: st.dom.Revision,
		Serial: st.dom.Serial, Items: p.items, Problems: p.problems, Warnings: p.warnings}
	if out.Items == nil {
		out.Items = []apiv1.DNSChangeItem{}
	}
	if st.hosted() {
		_, w := checkNameservers(st.f, st.dom.Name, st.dom.NameserverNodeIDs, false)
		out.Warnings = append(out.Warnings, w...)
	}
	return out
}

// Apply applies change set cs to domain id.
func (s *Service) Apply(ctx context.Context, actor apiv1.Actor, id string, cs apiv1.DNSChangeSet) (apiv1.DNSChangeResult, error) {
	if err := cs.Validate(); err != nil {
		return apiv1.DNSChangeResult{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.DNSChangeResult{}, err
	}
	var dom apiv1.DNSDomain
	if err := st.View(ctx, func(r *store.ReadTx) error {
		dom, err = loadDomain(r, id)
		return err
	}); err != nil {
		return apiv1.DNSChangeResult{}, err
	}
	if dom.Backend == apiv1.DNSBackendProvider {
		return s.applyProvider(ctx, actor, id, cs)
	}
	if cs.ExpectedRevision == 0 {
		return apiv1.DNSChangeResult{}, apiv1.NewError(apiv1.CodeInvalidArgument, "expected_revision is required to change a hosted domain").WithField("expected_revision")
	}
	kind, audit := apiv1.HistoryChange, apiv1.AuditDNSRecordsChanged
	switch {
	case cs.UndoOf != 0:
		kind, audit = apiv1.HistoryUndo, apiv1.AuditDNSChangeUndone
	case cs.Kind == apiv1.ChangeKindImport:
		kind, audit = apiv1.HistoryImport, apiv1.AuditDNSRecordsImported
	}
	var res apiv1.DNSChangeResult
	err = st.Update(ctx, func(tx *store.Tx) error {
		state, err := s.readState(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if cs.ExpectedRevision != state.dom.Revision {
			return apiv1.Errorf(apiv1.CodeRevisionMismatch, "domain %s changed: expected revision %d, current %d", state.dom.Name, cs.ExpectedRevision, state.dom.Revision).
				WithField("expected_revision").WithDetail("current", strconv.FormatUint(state.dom.Revision, 10))
		}
		if cs.UndoOf != 0 {
			if err := checkUndoable(&tx.ReadTx, id, cs.UndoOf); err != nil {
				return err
			}
		}
		p := makePlan(state, cs.Changes, asUser)
		if err := p.err(); err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeInvalidArgument && len(p.next) > apiv1.MaxDomainRecordSets {
				return apiv1.Errorf(apiv1.CodeResourceExhausted, "at most %d record sets per domain", apiv1.MaxDomainRecordSets).WithField("changes")
			}
			return err
		}
		res, err = s.commit(tx, actor, state, p, commitInfo{kind: kind, audit: audit, comment: cs.Comment, undoOf: cs.UndoOf})
		return err
	})
	if err != nil {
		return apiv1.DNSChangeResult{}, err
	}
	if res.HistorySeq != 0 {
		s.changed()
	}
	return res, nil
}

type commitInfo struct {
	kind    apiv1.DNSHistoryKind
	audit   string
	comment string
	undoOf  uint64
	summary string
}

// commit writes plan p of a hosted domain: records, domain (revision,
// serial, digest, count), content, history and audit, in tx. A plan that
// changes nothing is a no-op.
func (s *Service) commit(tx *store.Tx, actor apiv1.Actor, st *state, p plan, ci commitInfo) (apiv1.DNSChangeResult, error) {
	dom := st.dom
	res := apiv1.DNSChangeResult{Schema: apiv1.SchemaDNSChangeResult, DomainID: dom.ID, Revision: dom.Revision, Serial: dom.Serial, Items: p.items}
	if !p.changed {
		return res, nil
	}
	now := s.now() // the service clock: serials follow it
	if err := writeSets(tx, dom.ID, st.cur, p.next, now); err != nil {
		return res, err
	}
	dom.Serial = nextSerial(dom.Serial, now)
	dom.RecordSets, dom.UpdatedAt = len(p.next), &now
	z, err := zoneDoc(dom, p.next, st.ts, now)
	if err != nil {
		return res, err
	}
	if err := writeContent(tx, dom, z); err != nil {
		return res, err
	}
	var keys []string
	counts := map[apiv1.DNSChangeAction]int{}
	for _, it := range p.items {
		counts[it.Action]++
		if it.Action != apiv1.DNSUnchanged && len(keys) < 50 {
			keys = append(keys, apiv1.RecordKey(it.Name, it.Type))
		}
	}
	summary := ci.summary
	if summary == "" {
		summary = "DNS records changed"
	}
	rev, err := tx.Update(apiv1.ResourceDNSDomain, dom.ID, dom.Revision, mustJSON(storedDomain(*dom)), store.Change{Actor: actor, Summary: summary,
		EventData: mustJSON(map[string]any{"serial": dom.Serial, "kind": ci.kind})})
	if err != nil {
		return res, err
	}
	dom.Revision = rev.Number
	seq, err := appendHistory(tx, dom, actor, ci, p.items, now)
	if err != nil {
		return res, err
	}
	if _, err := tx.Append(dnsEvent(ci.audit, actor, dom.ID, dom.Revision, map[string]any{"domain_id": dom.ID, "domain": dom.Name,
		"history_seq": seq, "kind": ci.kind, "created": counts[apiv1.DNSCreate], "updated": counts[apiv1.DNSUpdate],
		"deleted": counts[apiv1.DNSRemove], "keys": keys, "serial": dom.Serial, "undo_of": ci.undoOf})); err != nil {
		return res, err
	}
	res.Revision, res.Serial, res.HistorySeq = dom.Revision, dom.Serial, seq
	return res, nil
}

// applyProvider runs a change set through the provider in order; the first
// failure stops it.
func (s *Service) applyProvider(ctx context.Context, actor apiv1.Actor, id string, cs apiv1.DNSChangeSet) (apiv1.DNSChangeResult, error) {
	dom, err := s.Get(ctx, id)
	if err != nil {
		return apiv1.DNSChangeResult{}, err
	}
	if cs.ExpectedRevision != 0 && cs.ExpectedRevision != dom.Revision {
		return apiv1.DNSChangeResult{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "domain %s changed: expected revision %d, current %d", dom.Name, cs.ExpectedRevision, dom.Revision).WithField("expected_revision")
	}
	if cs.UndoOf != 0 {
		return apiv1.DNSChangeResult{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "provider domains have no history to undo").WithField("undo_of")
	}
	if s.opts.Providers == nil {
		return apiv1.DNSChangeResult{}, apiv1.NewError(apiv1.CodeUnavailable, "editing records at DNS providers is not available in this build")
	}
	res, err := s.opts.Providers.ApplyChanges(ctx, dom.ProviderID, dom.Name, cs)
	if err != nil {
		if c := apiv1.CodeOf(err); c == apiv1.CodeUnavailable || c == apiv1.CodeDeadlineExceeded {
			s.providerFailed(ctx, &dom, err)
		}
		return apiv1.DNSChangeResult{}, err
	}
	res.Schema, res.DomainID, res.Revision = apiv1.SchemaDNSChangeResult, id, dom.Revision
	outcome := map[string]string{}
	for _, it := range res.Items {
		key := apiv1.RecordKey(it.Name, it.Type)
		switch {
		case it.Error != nil && it.Error.Details["reason"] == "aborted":
			outcome[key] = "aborted"
		case it.Error != nil:
			outcome[key] = string(it.Error.Code)
		case it.Action != apiv1.DNSUnchanged:
			outcome[key] = string(it.Action)
		}
	}
	st, err := s.store()
	if err != nil {
		return res, err
	}
	if err := st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Append(dnsEvent(apiv1.AuditDNSRecordsChanged, actor, id, dom.Revision, map[string]any{"domain_id": id,
			"domain": dom.Name, "backend": dom.Backend, "outcome": outcome}))
		return err
	}); err != nil {
		s.log.Warn("DNS provider change not audited", "domain", id, "err", err)
	}
	return res, nil
}

// ---- owned records (card D4) ----

// OwnedChange is what an owner (a zone route's managed records, a DNS-01
// challenge) writes into a hosted domain.
type OwnedChange struct {
	// Owner is apiv1.OwnerZone, apiv1.OwnerService (a site service's
	// managed DNS, contract v51) or apiv1.OwnerACME; Ref the zone route,
	// certificate ID.
	Owner apiv1.RecordOwner
	Ref   string
	// Upserts replace the owner's sets (TTL, values); Deletes remove the
	// owner's sets by relative name and type.
	Upserts []apiv1.DNSRecordSet
	Deletes []apiv1.DNSRecordSet
	Comment string
	// Adopt (owner zone only) takes over a set a user or another zone
	// holds at an upserted key (managed zone DNS: adopt, or equal values
	// adopted silently). Acme and system sets are never taken.
	Adopt bool
}

// WriteOwned writes an owner's record sets into hosted domain id (the
// internal API of card D4: kind eridian DNS providers). A set held by
// another owner or by a user cannot be replaced (owned records never
// shadow user records, and users cannot shadow them); the history entry
// has kind zone or acme. Deleting a set the owner does not have is a
// no-op.
func (s *Service) WriteOwned(ctx context.Context, actor apiv1.Actor, id string, ch OwnedChange) (apiv1.DNSChangeResult, error) {
	var kind apiv1.DNSHistoryKind
	switch ch.Owner {
	case apiv1.OwnerZone:
		kind = apiv1.HistoryZone
		if apiv1.ValidateID(ch.Ref, apiv1.PrefixZone) != nil {
			return apiv1.DNSChangeResult{}, apiv1.NewError(apiv1.CodeInvalidArgument, "owner zone needs a zone route ID").WithField("owner_ref")
		}
	case apiv1.OwnerService:
		// Managed DNS of a site service (contract v51): recorded in the
		// history like zone records (kind zone, owner service).
		kind = apiv1.HistoryZone
		if apiv1.ValidateID(ch.Ref, apiv1.PrefixService) != nil {
			return apiv1.DNSChangeResult{}, apiv1.NewError(apiv1.CodeInvalidArgument, "owner service needs a service ID").WithField("owner_ref")
		}
	case apiv1.OwnerACME:
		kind = apiv1.HistoryACME
		if ch.Ref == "" {
			return apiv1.DNSChangeResult{}, apiv1.NewError(apiv1.CodeInvalidArgument, "owner acme needs a certificate ID").WithField("owner_ref")
		}
	default:
		return apiv1.DNSChangeResult{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "owner must be zone, service or acme, got %q", ch.Owner).WithField("owner")
	}
	var changes []apiv1.DNSChange
	for _, rs := range ch.Upserts {
		changes = append(changes, apiv1.DNSChange{Op: apiv1.DNSUpsert, Name: rs.Name, Type: rs.Type, TTL: rs.TTL, Values: rs.Values})
	}
	for _, rs := range ch.Deletes {
		changes = append(changes, apiv1.DNSChange{Op: apiv1.DNSDelete, Name: rs.Name, Type: rs.Type})
	}
	if len(changes) == 0 || len(changes) > apiv1.MaxDNSChanges {
		return apiv1.DNSChangeResult{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "1-%d changes required", apiv1.MaxDNSChanges).WithField("changes")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.DNSChangeResult{}, err
	}
	var res apiv1.DNSChangeResult
	err = st.Update(ctx, func(tx *store.Tx) error {
		state, err := s.readState(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if !state.hosted() {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is not hosted on Eridian nameservers", state.dom.Name)
		}
		w := who{owner: ch.Owner, ref: ch.Ref, adopt: ch.Adopt && (ch.Owner == apiv1.OwnerZone || ch.Owner == apiv1.OwnerService)}
		// A delete of a set the owner does not hold is a no-op, not a
		// conflict with whoever holds it.
		kept := changes[:0:0]
		for _, c := range changes {
			if c.Op == apiv1.DNSDelete {
				n, err := apiv1.NormalizeRecordName(c.Name, state.dom.Name)
				if err == nil && !slices.ContainsFunc(state.cur, func(rs apiv1.DNSRecordSet) bool {
					return rs.Name == n && rs.Type == c.Type && rs.Owner == w.owner && rs.OwnerRef == w.ref
				}) {
					continue
				}
			}
			kept = append(kept, c)
		}
		if len(kept) == 0 {
			res = apiv1.DNSChangeResult{Schema: apiv1.SchemaDNSChangeResult, DomainID: id, Revision: state.dom.Revision, Serial: state.dom.Serial, Items: []apiv1.DNSChangeItem{}}
			return nil
		}
		p := makePlan(state, kept, w)
		if err := p.err(); err != nil {
			return err
		}
		res, err = s.commit(tx, actor, state, p, commitInfo{kind: kind, audit: apiv1.AuditDNSRecordsChanged, comment: ch.Comment,
			summary: fmt.Sprintf("DNS records of %s %s changed", ownerNoun(ch.Owner), ch.Ref)})
		return err
	})
	if err != nil {
		return apiv1.DNSChangeResult{}, err
	}
	if res.HistorySeq != 0 {
		s.changed()
	}
	return res, nil
}

// ---- history rows ----

func appendHistory(tx *store.Tx, dom *apiv1.DNSDomain, actor apiv1.Actor, ci commitInfo, items []apiv1.DNSChangeItem, now time.Time) (uint64, error) {
	var last int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM dns_history WHERE domain_id = ?`, dom.ID).Scan(&last); err != nil {
		return 0, store.DBError(tx.Context(), err, "read dns history")
	}
	seq := uint64(last) + 1
	clean := make([]apiv1.DNSChangeItem, 0, len(items))
	for _, it := range items {
		if it.Action == apiv1.DNSUnchanged {
			continue
		}
		it.Warnings, it.Error = nil, nil
		clean = append(clean, it)
	}
	if _, err := tx.Exec(`INSERT INTO dns_history (domain_id, seq, at, actor_kind, actor_id, kind, comment, revision, serial, undo_of, items)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, dom.ID, int64(seq), store.Nanos(now), string(actor.Kind), actor.ID, string(ci.kind),
		ci.comment, int64(dom.Revision), int64(dom.Serial), int64(ci.undoOf), string(mustJSON(clean))); err != nil {
		return 0, err
	}
	if seq > apiv1.MaxDNSHistoryEntries {
		if _, err := tx.Exec(`DELETE FROM dns_history WHERE domain_id = ? AND seq <= ?`, dom.ID, int64(seq-apiv1.MaxDNSHistoryEntries)); err != nil {
			return 0, err
		}
	}
	return seq, nil
}

// keptNames are the relative names of a hosted domain whose addresses
// Eridian keeps for nameservers (contract v50): nobody else writes an
// address or CNAME there.
func keptNames(st *state) map[string]bool {
	out := map[string]bool{}
	if !st.hosted() {
		return out
	}
	for _, t := range st.ts {
		if rel, in := apiv1.RelativeName(t.name, st.dom.Name); in && t.kept && !t.noGlue {
			out[rel] = true
		}
	}
	return out
}

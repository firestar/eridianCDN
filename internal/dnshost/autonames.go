package dnshost

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/nsauto"
	"eridian/internal/store"
)

// Automatic nameserver names (contract v50, docs/dns-contract.md
// "Automatic nameserver names"). The cluster setting dns.nameserver_domain
// names a domain; every approved server with nameserver.enabled gets a
// number N (internal/nsauto) and the name ns<N>.<domain>. This file assigns
// the numbers and keeps the names' addresses in a hosted domain, where they
// are derived sets like the glue of assigned nameservers; autorecords.go
// keeps them at a DNS provider. While a record with other values holds a
// name, nothing is published there (state clash) until an operator takes it
// over or removes it. A set that already has the wanted values is adopted
// silently and stays when the name is not needed any more (adopted.go).

// Problems of a nameserver, for people: a setting is named by its title,
// with the key only where it is what to change.
const (
	problemNoName    = "this server has no nameserver name: set its Nameserver name (nameserver.public_name)"
	problemGroupName = "a Nameserver name (nameserver.public_name) is set on a group or the cluster default; it only counts in a server's own settings"
	problemNoAddress = "no public IP address: add a public address with the role Nameserver (DNS) to this server"
)

// nsNamesActor is the actor of automatic writes (history and audit).
var nsNamesActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "nameserver_names"}

// autoName is one nameserver name inside the nameserver domain whose
// address records Eridian keeps: an automatic name or a manual one there.
type autoName struct {
	nodeID, name, rel string
	v4, v6            []string // wanted values, sorted
	// dup is another server with the same name, which has the records.
	dup string
	// found are the stored sets at the name in a hosted domain (any owner);
	// while there are any, no address is derived.
	found []apiv1.NameserverFoundRecord
}

func (a *autoName) want(t apiv1.RecordType) []string {
	switch t {
	case apiv1.RecordA:
		return a.v4
	case apiv1.RecordAAAA:
		return a.v6
	}
	return nil
}

func (a *autoName) noAddress() bool { return len(a.v4)+len(a.v6) == 0 }

// foreign lists the found sets that are not what the name should have.
func (a *autoName) foreign() []apiv1.NameserverFoundRecord {
	var out []apiv1.NameserverFoundRecord
	for _, f := range a.found {
		if !isAddress(f.Type) || !ownerEditable(f.Owner) || f.ReadOnly || f.Proxied || !slices.Equal(f.Values, a.want(f.Type)) {
			out = append(out, f)
		}
	}
	return out
}

func isAddress(t apiv1.RecordType) bool { return t == apiv1.RecordA || t == apiv1.RecordAAAA }

func ownerEditable(o apiv1.RecordOwner) bool { return o.Editable() }

// holdsName reports whether a set of type t at a name keeps address
// records away from it.
func holdsName(t apiv1.RecordType) bool {
	return isAddress(t) || t == apiv1.RecordCNAME || t == apiv1.RecordALIAS
}

// replaceable reports whether a take-over may replace every set of found:
// addresses that no zone route or certificate keeps.
func replaceable(found []apiv1.NameserverFoundRecord) bool {
	return len(found) > 0 && !slices.ContainsFunc(found, func(f apiv1.NameserverFoundRecord) bool {
		return !isAddress(f.Type) || !ownerEditable(f.Owner) || f.ReadOnly
	})
}

func foundRecord(rs *apiv1.DNSRecordSet) apiv1.NameserverFoundRecord {
	f := apiv1.NameserverFoundRecord{Type: rs.Type, Values: sortedCopy(rs.Values), Owner: ownerOf(*rs), OwnerRef: rs.OwnerRef,
		ReadOnly: rs.ReadOnly, Proxied: rs.Proxied != nil && *rs.Proxied}
	if f.Values == nil {
		f.Values = []string{}
	}
	return f
}

// describeFound is "A 192.0.2.1, 192.0.2.2; CNAME x.example.com".
func describeFound(found []apiv1.NameserverFoundRecord) string {
	parts := make([]string, 0, len(found))
	for _, f := range found {
		p := string(f.Type) + " " + strings.Join(f.Values, ", ")
		if f.Proxied {
			p += " (proxied)"
		}
		if !ownerEditable(f.Owner) {
			p += fmt.Sprintf(" (kept by %s %s)", ownerNoun(f.Owner), f.OwnerRef)
		}
		parts = append(parts, p)
	}
	return truncate(strings.Join(parts, "; "), 300)
}

// clashReason explains a clash and its way out.
func clashReason(name string, found []apiv1.NameserverFoundRecord) string {
	fix := "take them over or delete them"
	if !replaceable(found) {
		fix = "delete or move them first"
	}
	return fmt.Sprintf("%s already has other records (%s), which Eridian does not overwrite: %s", name, describeFound(found), fix)
}

// readAutoNames fills f.auto: the names inside the nameserver domain of
// approved servers with the nameserver on, by server ID, with the stored
// sets that hold them when the domain is hosted.
func readAutoNames(r *store.ReadTx, f *fleet) error {
	f.auto = map[string]*autoName{}
	dom := f.names.Domain
	if dom == nil {
		return nil
	}
	first := map[string]*autoName{}
	for _, id := range f.order {
		sv := f.byID[id]
		if sv.n.Membership != apiv1.MembershipApproved || !sv.set.Enabled || sv.set.PublicName == "" {
			continue
		}
		rel, in := apiv1.RelativeName(sv.set.PublicName, dom.Name)
		if !in || rel == apiv1.ApexName {
			continue
		}
		a := &autoName{nodeID: id, name: sv.set.PublicName, rel: rel, v4: sortedCopy(sv.v4), v6: sortedCopy(sv.v6)}
		f.auto[id] = a
		// One name is one server: the holder of its number, else the first.
		switch o := first[a.name]; {
		case o == nil:
			first[a.name] = a
		case f.names.Number(id) > 0 && f.names.Number(id) == apiv1.NameserverNumber(a.name, dom.Name):
			o.dup, first[a.name] = id, a
		default:
			a.dup = o.nodeID
		}
	}
	for _, a := range f.auto { // a loser of two rounds names the winner
		if a.dup != "" {
			a.dup = first[a.name].nodeID
		}
	}
	if dom.Backend != apiv1.DNSBackendEridian || len(f.auto) == 0 {
		return nil
	}
	sets, err := loadSets(r, dom.ID)
	if err != nil {
		return err
	}
	for _, a := range f.auto {
		for i := range sets {
			if sets[i].Name == a.rel && holdsName(sets[i].Type) {
				a.found = append(a.found, foundRecord(&sets[i]))
			}
		}
	}
	return nil
}

// ---- numbers ----

// candidates are the servers that have a number (approved, nameserver on)
// and those that are off with a typed name, which nobody else gets.
func candidates(f *fleet) []nsauto.Candidate {
	var out []nsauto.Candidate
	for _, id := range f.order {
		sv := f.byID[id]
		c := nsauto.Candidate{NodeID: id, NodeName: sv.n.Name, Off: !sv.set.Enabled}
		if sv.set.Source == apiv1.NameSourceManual {
			c.Manual = sv.set.PublicName
		}
		if sv.n.Membership == apiv1.MembershipApproved && (!c.Off || c.Manual != "") {
			out = append(out, c)
		}
	}
	return out
}

func wantedNumbers(f *fleet) map[string]int {
	dom := ""
	if f.names.On() {
		dom = f.names.Domain.Name
	}
	return nsauto.Assign(dom, candidates(f), f.names.Numbers)
}

// assignNumbers brings the stored numbers up to date (moved: some changed).
func (s *Service) assignNumbers(ctx context.Context, st *store.Store) (moved bool, err error) {
	idle := false
	if err := st.View(ctx, func(r *store.ReadTx) error {
		names, err := nsauto.Read(r)
		if err != nil {
			return err
		}
		if idle = !names.On() && len(names.Numbers) == 0; idle {
			return nil
		}
		f, err := s.readFleet(r)
		if err != nil {
			return err
		}
		idle = maps.Equal(wantedNumbers(f), f.names.Numbers)
		return nil
	}); err != nil || idle {
		return false, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		f, err := s.readFleet(&tx.ReadTx)
		if err != nil {
			return err
		}
		old, next := f.names.Numbers, wantedNumbers(f)
		ids := slices.Collect(maps.Keys(old))
		for id := range next {
			if _, ok := old[id]; !ok {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		ids = slices.DeleteFunc(ids, func(id string) bool { return old[id] == next[id] })
		// Freed first: numbers are unique at every statement.
		for _, id := range ids {
			if _, err := tx.Exec(`DELETE FROM dns_nameserver_numbers WHERE node_id = ?`, id); err != nil {
				return err
			}
		}
		for _, id := range ids {
			if n := next[id]; n > 0 {
				if _, err := tx.Exec(`INSERT INTO dns_nameserver_numbers (node_id, number, assigned_at) VALUES (?, ?, ?)`, id, n, store.Nanos(s.now())); err != nil {
					return err
				}
			}
			data := map[string]any{"from": old[id], "to": next[id]}
			if f.names.On() {
				data["domain_id"], data["domain"] = f.names.Domain.ID, f.names.Domain.Name
			}
			if _, err := tx.Append(nodeEvent(apiv1.AuditDNSNameserverNumber, nsNamesActor, id, data)); err != nil {
				return err
			}
		}
		moved = len(ids) > 0
		return nil
	})
	if err != nil {
		return false, err
	}
	return moved, nil
}

// nodeEvent is an audit event about server id.
func nodeEvent(typ string, actor apiv1.Actor, id string, data any) apiv1.Event {
	return apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceNode, ID: id}, Data: mustJSON(data)}
}

// ---- hosted domain ----

// adoptEqual removes stored sets that already have the values a name
// derives, so the derived set takes their place (silent adoption).
func (s *Service) adoptEqual(ctx context.Context, st *store.Store) (bool, error) {
	adopt := func(f *fleet) []*autoName {
		var out []*autoName
		for _, id := range f.order {
			if a := f.auto[id]; a != nil && a.dup == "" && !a.noAddress() && len(a.found) > 0 && len(a.foreign()) == 0 {
				out = append(out, a)
			}
		}
		return out
	}
	n := 0
	if err := st.View(ctx, func(r *store.ReadTx) error {
		names, err := nsauto.Read(r)
		if err != nil || !names.On() || names.Domain.Backend != apiv1.DNSBackendEridian {
			return err
		}
		f, err := s.readFleet(r)
		if err == nil {
			n = len(adopt(f))
		}
		return err
	}); err != nil || n == 0 {
		return false, err
	}
	err := st.Update(ctx, func(tx *store.Tx) error {
		f, err := s.readFleet(&tx.ReadTx)
		if err != nil {
			return err
		}
		as := adopt(f)
		if len(as) == 0 {
			return nil
		}
		return s.replaceStored(tx, nsNamesActor, f.names.Domain.ID, as, "nameserver address records adopted")
	})
	return err == nil, err
}

// replaceStored deletes the stored address sets at the names as of hosted
// domain id, so the derived ones take their place, as one history entry.
// Sets that already had the wanted values are remembered as adopted; the
// others (a take-over) are Eridian's from now on.
func (s *Service) replaceStored(tx *store.Tx, actor apiv1.Actor, id string, as []*autoName, comment string) error {
	before, err := loadSets(&tx.ReadTx, id)
	if err != nil {
		return err
	}
	var gone []apiv1.DNSRecordSet
	for _, rs := range before {
		i := slices.IndexFunc(as, func(a *autoName) bool { return a.rel == rs.Name })
		if i < 0 || !isAddress(rs.Type) {
			continue
		}
		gone = append(gone, rs)
		if _, err := tx.Exec(`DELETE FROM dns_records WHERE domain_id = ? AND name = ? AND type = ?`, id, rs.Name, string(rs.Type)); err != nil {
			return err
		}
		if slices.Equal(sortedCopy(rs.Values), as[i].want(rs.Type)) {
			err = s.writeAdopted(tx, adoptedSet{domainID: id, set: rs})
		} else {
			err = deleteAdopted(tx, id, rs.Name, rs.Type)
		}
		if err != nil {
			return err
		}
	}
	// The state without them derives the addresses.
	state, err := s.readState(&tx.ReadTx, id)
	if err != nil {
		return err
	}
	derived := map[string]apiv1.DNSRecordSet{}
	for _, rs := range systemSets(state.dom, state.ts) {
		derived[rs.Key()] = rs
	}
	p := plan{changed: true, next: state.cur}
	for _, rs := range gone {
		it := apiv1.DNSChangeItem{Name: rs.Name, Type: rs.Type, Action: apiv1.DNSRemove, Before: &rs}
		if d, ok := derived[rs.Key()]; ok {
			it.Action, it.After = apiv1.DNSUpdate, &d
		}
		p.items = append(p.items, it)
	}
	_, err = s.commit(tx, actor, state, p, commitInfo{kind: apiv1.HistorySettings, audit: apiv1.AuditDNSRecordsChanged, comment: comment, summary: comment})
	return err
}

// ---- state ----

// nameState is the record state of one name.
type nameState struct {
	state  apiv1.NameserverRecordState
	reason string
	found  []apiv1.NameserverFoundRecord
}

// nameStates are the record states by server ID (servers without a name in
// the nameserver domain are absent).
func nameStates(r *store.ReadTx, f *fleet) (map[string]nameState, error) {
	out := map[string]nameState{}
	dom := f.names.Domain
	if dom == nil || len(f.auto) == 0 {
		return out, nil
	}
	var (
		content *apiv1.NameserverZone
		rows    map[nsKey]nsRow
		err     error
	)
	hosted := dom.Backend == apiv1.DNSBackendEridian
	if hosted {
		content, err = readContent(r, dom.ID)
	} else {
		rows, err = readNSRows(r)
	}
	if err != nil {
		return nil, err
	}
	for id, a := range f.auto {
		var ns nameState
		switch {
		case a.dup != "":
			ns = nameState{state: apiv1.NSRecordError, reason: fmt.Sprintf("%s is also the name of server %s; give this server another name", a.name, serverLabel(f, a.dup))}
		case a.noAddress():
			ns = nameState{state: apiv1.NSRecordError, reason: problemNoAddress}
		case hosted:
			ns = hostedNameState(a, content)
		default:
			ns = providerNameState(a, dom, rows)
		}
		out[id] = ns
	}
	return out, nil
}

func serverLabel(f *fleet, id string) string {
	if sv := f.byID[id]; sv != nil && sv.n.Name != "" {
		return sv.n.Name
	}
	return id
}

func hostedNameState(a *autoName, content *apiv1.NameserverZone) nameState {
	if fs := a.foreign(); len(fs) > 0 {
		return nameState{state: apiv1.NSRecordClash, reason: clashReason(a.name, fs), found: fs}
	}
	if content == nil {
		return nameState{state: apiv1.NSRecordPending, reason: "the nameserver domain has no nameservers assigned yet, so nothing answers for it"}
	}
	for _, t := range []apiv1.RecordType{apiv1.RecordA, apiv1.RecordAAAA} {
		var have []string
		for _, rs := range content.RecordSets {
			if rs.Name == a.rel && rs.Type == t {
				have = rs.Values
			}
		}
		if !slices.Equal(have, a.want(t)) {
			return nameState{state: apiv1.NSRecordPending}
		}
	}
	return nameState{state: apiv1.NSRecordInSync}
}

// ---- keeping up ----

// namesFingerprint identifies everything the names depend on.
func namesFingerprint(f *fleet) string {
	type server struct {
		ID, Name string
		Source   apiv1.NameserverNameSource
		Enabled  bool
		Number   int
		V4, V6   []string
	}
	var out struct {
		Domain, Name, Provider string
		TTL                    int
		Servers                []server
	}
	if d := f.names.Domain; d != nil {
		out.Domain, out.Name, out.Provider, out.TTL = d.ID, d.Name, d.ProviderID, d.DefaultTTL
	}
	for _, id := range f.order {
		if sv := f.byID[id]; sv.n.Membership == apiv1.MembershipApproved {
			out.Servers = append(out.Servers, server{id, sv.set.PublicName, sv.set.Source, sv.set.Enabled, f.names.Numbers[id], sv.v4, sv.v6})
		}
	}
	return string(mustJSON(out))
}

// KickNames asks Run to check the automatic names soon (every committed
// change: control.Options.Rebuilt, clustersettings OnChange); never blocks.
// The check costs one settings read while the feature was never used.
func (s *Service) KickNames() {
	select {
	case s.nameKick <- struct{}{}:
	default:
	}
}

// syncNames refreshes numbers and records when something the names depend
// on changed since the last time.
func (s *Service) syncNames(ctx context.Context) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	fp := ""
	if err := st.View(ctx, func(r *store.ReadTx) error {
		names, err := nsauto.Read(r)
		if err != nil {
			return err
		}
		if !names.On() && len(names.Numbers) == 0 {
			rows, err := readNSRows(r)
			if err != nil || len(rows) == 0 {
				return err
			}
		}
		f, err := s.readFleet(r)
		if err == nil {
			fp = namesFingerprint(f)
		}
		return err
	}); err != nil {
		return err
	}
	s.mu.Lock()
	same := fp == s.namesFP
	s.mu.Unlock()
	if same {
		return nil
	}
	if err := s.Refresh(ctx); err != nil {
		return err
	}
	if err := s.SyncNameRecords(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	s.namesFP = fp
	s.mu.Unlock()
	return nil
}

// ---- take-over ----

// TakeOver replaces the address records found at server nodeID's
// nameserver name with the server's addresses (state clash) and answers the
// nameserver list. Without a clash it changes nothing. CNAMEs, records the
// editor cannot write and records kept by a zone route are refused
// (failed_precondition, details reason not_replaceable).
func (s *Service) TakeOver(ctx context.Context, actor apiv1.Actor, nodeID string) (apiv1.DNSNameserverList, error) {
	fail := func(err error) (apiv1.DNSNameserverList, error) { return apiv1.DNSNameserverList{}, err }
	if err := apiv1.ValidateID(nodeID, apiv1.PrefixNode); err != nil {
		return fail(err.(*apiv1.Error).WithField("node_id"))
	}
	st, err := s.store()
	if err != nil {
		return fail(err)
	}
	// Numbers first, so a server just switched on has its name.
	if err := s.Refresh(ctx); err != nil {
		return fail(err)
	}
	refused := func(reason, format string, a ...any) error {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, format, a...).WithDetail("reason", reason)
	}
	check := func(r *store.ReadTx) (*fleet, *autoName, error) {
		f, err := s.readFleet(r)
		if err != nil {
			return nil, nil, err
		}
		sv := f.byID[nodeID]
		if sv == nil || sv.n.Membership != apiv1.MembershipApproved {
			return nil, nil, apiv1.Errorf(apiv1.CodeNotFound, "no approved server %s", nodeID).WithField("node_id")
		}
		a := f.auto[nodeID]
		switch {
		case !f.names.On():
			return nil, nil, refused("feature_off", "automatic nameserver names are off (setting %s)", apiv1.SettingDNSNameserverDomain)
		case a == nil:
			return nil, nil, refused("no_record_name", "server %s has no nameserver name in %s: its nameserver is off or its name is in another domain", sv.n.Name, f.names.Domain.Name)
		case a.dup != "":
			return nil, nil, refused("duplicate_public_name", "%s is also the name of server %s; give this server another name", a.name, serverLabel(f, a.dup))
		case a.noAddress():
			return nil, nil, refused("no_public_address", "server %s has no public IP address to publish", sv.n.Name)
		}
		return f, a, nil
	}
	notReplaceable := func(a *autoName, found []apiv1.NameserverFoundRecord) error {
		e := apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s", clashReason(a.name, found)).WithDetail("reason", "not_replaceable")
		for _, f := range found {
			if !isAddress(f.Type) || !ownerEditable(f.Owner) || f.ReadOnly {
				return e.WithDetail("type", string(f.Type)).WithDetail("owner", string(f.Owner)).WithDetail("owner_ref", f.OwnerRef)
			}
		}
		return e
	}
	audit := func(tx *store.Tx, f *fleet, a *autoName, found []apiv1.NameserverFoundRecord) error {
		_, err := tx.Append(nodeEvent(apiv1.AuditDNSNameserverTakeOver, actor, nodeID, map[string]any{"name": a.name,
			"domain_id": f.names.Domain.ID, "domain": f.names.Domain.Name, "replaced": found, "values": append(slices.Clone(a.v4), a.v6...)}))
		return err
	}
	provider := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		f, a, err := check(&tx.ReadTx)
		if err != nil {
			return err
		}
		if provider = f.names.Domain.Backend == apiv1.DNSBackendProvider; provider {
			return nil
		}
		found := a.foreign()
		if len(found) == 0 {
			return nil
		}
		if !replaceable(found) {
			return notReplaceable(a, found)
		}
		if err := s.replaceStored(tx, actor, f.names.Domain.ID, []*autoName{a}, "records at "+a.name+" taken over for the nameserver"); err != nil {
			return err
		}
		return audit(tx, f, a, found)
	})
	if err != nil {
		return fail(err)
	}
	if provider {
		replaced, err := s.takeOverAtProvider(ctx, nodeID)
		if err != nil {
			return fail(err)
		}
		if err := st.Update(ctx, func(tx *store.Tx) error {
			f, a, err := check(&tx.ReadTx)
			if err != nil {
				return nil // changed meanwhile; the records are written
			}
			ns, err := nameStates(&tx.ReadTx, f)
			if err != nil {
				return err
			}
			if cur := ns[nodeID]; cur.state == apiv1.NSRecordClash {
				return notReplaceable(a, cur.found)
			}
			if len(replaced) == 0 {
				return nil
			}
			return audit(tx, f, a, replaced)
		}); err != nil {
			return fail(err)
		}
	}
	s.Kick() // resolves the clash alert
	s.changed()
	return s.Nameservers(ctx)
}

// addNameState fills the v50 fields of ns from the fleet and states.
func addNameState(ns *apiv1.DNSNameserver, f *fleet, sv *server, states map[string]nameState) {
	ns.PublicNameSource, ns.Number = sv.set.Source, f.names.Number(ns.NodeID)
	st, ok := states[ns.NodeID]
	if !ok {
		return
	}
	ns.RecordState, ns.RecordError, ns.RecordFound = st.state, st.reason, st.found
	ns.CanTakeOver = st.state == apiv1.NSRecordClash && replaceable(st.found)
	switch st.state {
	case apiv1.NSRecordClash, apiv1.NSRecordError:
		// "no public IP address" is listed already.
		if a := f.auto[ns.NodeID]; a.dup != "" || !a.noAddress() {
			ns.Problems = append(ns.Problems, cmp.Or(st.reason, "the name's address records could not be written"))
		}
	}
}

func unmarshalFound(s string) []apiv1.NameserverFoundRecord {
	var out []apiv1.NameserverFoundRecord
	_ = json.Unmarshal([]byte(s), &out)
	return out
}

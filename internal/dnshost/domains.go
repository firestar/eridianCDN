package dnshost

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// domainEvent is the audit data of domain writes (never records).
func domainEvent(d apiv1.DNSDomain) json.RawMessage {
	return mustJSON(map[string]any{"name": d.Name, "backend": d.Backend, "provider_id": d.ProviderID,
		"nameserver_node_ids": d.NameserverNodeIDs, "default_ttl": d.DefaultTTL})
}

// liveDomains lists every live domain.
func liveDomains(r *store.ReadTx) ([]apiv1.DNSDomain, error) {
	var out []apiv1.DNSDomain
	err := listAll(r, apiv1.ResourceDNSDomain, func(res store.Resource) error {
		d, err := decodeDomain(res)
		if err == nil {
			out = append(out, d)
		}
		return nil // one bad record must not hide the others
	})
	return out, err
}

// checkProvider validates a provider domain's provider: it exists and its
// zones contain name exactly. It returns the provider's zone ID.
func checkProvider(r *store.ReadTx, providerID, name string) (string, error) {
	res, err := r.Get(apiv1.ResourceDNSProvider, providerID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "DNS provider %s does not exist", providerID).WithField("provider_id")
	}
	if err != nil {
		return "", err
	}
	var p apiv1.DNSProvider
	if err := json.Unmarshal(res.Data, &p); err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "decode dns provider")
	}
	if p.Kind == apiv1.DNSEridian {
		return "", apiv1.NewError(apiv1.CodeFailedPrecondition, "a provider of kind eridian serves hosted domains; use backend eridian").WithField("provider_id")
	}
	if !slices.Contains(p.Zones, name) {
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "DNS provider %s does not list zone %s; add it to the provider's zones first", p.Name, name).WithField("provider_id")
	}
	zid := ""
	if p.LastTest != nil {
		zid = p.LastTest.Zones[name]
	}
	return zid, nil
}

// Create adds a domain.
func (s *Service) Create(ctx context.Context, actor apiv1.Actor, req apiv1.DNSDomainRequest) (apiv1.DNSDomain, error) {
	if err := req.Validate(); err != nil {
		return apiv1.DNSDomain{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.DNSDomain{}, err
	}
	now := s.now()
	d := apiv1.DNSDomain{Schema: apiv1.SchemaDNSDomain, ID: apiv1.NewID(apiv1.PrefixDNSDomain), Name: req.Name, Backend: req.Backend,
		ProviderID: req.ProviderID, NameserverNodeIDs: slices.Clone(req.NameserverNodeIDs), DefaultTTL: req.DefaultTTL, SOA: req.SOA,
		CreatedAt: now, CreatedBy: actor.ID}
	if u := apiv1.ToUnicodeName(d.Name); u != d.Name {
		d.DisplayName = u
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		all, err := liveDomains(&tx.ReadTx)
		if err != nil {
			return err
		}
		if len(all) >= apiv1.MaxDNSDomains {
			return apiv1.Errorf(apiv1.CodeResourceExhausted, "at most %d DNS domains", apiv1.MaxDNSDomains)
		}
		for _, o := range all {
			if o.Name == d.Name {
				return apiv1.Errorf(apiv1.CodeAlreadyExists, "domain %s exists (%s)", d.Name, o.ID).WithField("name").WithDetail("domain_id", o.ID)
			}
		}
		var f *fleet
		switch d.Backend {
		case apiv1.DNSBackendEridian:
			if f, err = s.readFleet(&tx.ReadTx); err != nil {
				return err
			}
			if err, _ := checkNameservers(f, d.Name, d.NameserverNodeIDs, false); err != nil {
				return err
			}
			d.Serial = dateSerial(now) + 1
			z, err := zoneDoc(&d, nil, targets(f, &d), now)
			if err != nil {
				return err
			}
			if err := writeContent(tx, &d, z); err != nil {
				return err
			}
		case apiv1.DNSBackendProvider:
			if d.ProviderZoneID, err = checkProvider(&tx.ReadTx, d.ProviderID, d.Name); err != nil {
				return err
			}
		}
		rev, err := tx.Create(apiv1.ResourceDNSDomain, d.ID, mustJSON(storedDomain(d)), store.Change{Actor: actor, Summary: "DNS domain added", EventData: domainEvent(d)})
		d.Revision = rev.Number
		return err
	})
	if err != nil {
		return apiv1.DNSDomain{}, err
	}
	if d.Backend == apiv1.DNSBackendEridian {
		d.Delegation = apiv1.DelegationUnchecked
		s.scheduleCheck(d.ID)
	}
	s.changed()
	return d, nil
}

// Get returns domain id.
func (s *Service) Get(ctx context.Context, id string) (d apiv1.DNSDomain, err error) {
	st, err := s.store()
	if err != nil {
		return d, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		d, err = loadDomain(r, id)
		return err
	})
	return d, err
}

// ListQuery filters List.
type ListQuery struct {
	Backend apiv1.DNSBackend
	Q       string // substring of the name (ASCII or Unicode)
	Limit   int
	Cursor  string // the last ID of the previous page
}

// List returns domains by name.
func (s *Service) List(ctx context.Context, q ListQuery) (apiv1.Page[apiv1.DNSDomain], error) {
	out := apiv1.Page[apiv1.DNSDomain]{Items: []apiv1.DNSDomain{}}
	if q.Backend != "" && !q.Backend.Valid() {
		return out, apiv1.Errorf(apiv1.CodeInvalidArgument, "backend must be eridian or provider, got %q", q.Backend).WithField("backend")
	}
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	var all []apiv1.DNSDomain
	err = st.View(ctx, func(r *store.ReadTx) error {
		ds, err := liveDomains(r)
		if err != nil {
			return err
		}
		needle := strings.ToLower(strings.TrimSpace(q.Q))
		for _, d := range ds {
			if q.Backend != "" && d.Backend != q.Backend {
				continue
			}
			if needle != "" && !strings.Contains(d.Name, needle) && !strings.Contains(strings.ToLower(d.DisplayName), needle) {
				continue
			}
			full, err := loadDomain(r, d.ID)
			if err != nil {
				return err
			}
			all = append(all, full)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	slices.SortFunc(all, func(a, b apiv1.DNSDomain) int { return strings.Compare(a.Name+"\x00"+a.ID, b.Name+"\x00"+b.ID) })
	start := 0
	if q.Cursor != "" {
		start = slices.IndexFunc(all, func(d apiv1.DNSDomain) bool { return d.ID == q.Cursor }) + 1
	}
	for i := start; i < len(all) && len(out.Items) < limit; i++ {
		out.Items = append(out.Items, all[i])
	}
	if end := start + len(out.Items); end < len(all) && len(out.Items) > 0 {
		out.NextCursor = out.Items[len(out.Items)-1].ID
	}
	return out, nil
}

// Update replaces domain id's settings at revision expected. Name and
// backend never change. A change of nameservers, default TTL or SOA on a
// hosted domain is a history entry of kind settings with a new serial.
func (s *Service) Update(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.DNSDomainRequest) (apiv1.DNSDomain, error) {
	if err := req.Validate(); err != nil {
		return apiv1.DNSDomain{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.DNSDomain{}, err
	}
	var d apiv1.DNSDomain
	nsChanged := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		state, err := s.readState(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		cur := *state.dom
		if err := apiv1.CheckRevision(apiv1.ResourceDNSDomain, id, expected, cur.Revision); err != nil {
			return err
		}
		if req.Name != cur.Name {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s cannot be renamed; add a new domain and import the records", cur.Name).WithField("name")
		}
		if req.Backend != cur.Backend {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is %s; its backend cannot change (add a new domain and import)", cur.Name, cur.Backend).WithField("backend")
		}
		d = cur
		d.ProviderID, d.NameserverNodeIDs, d.DefaultTTL, d.SOA = req.ProviderID, slices.Clone(req.NameserverNodeIDs), req.DefaultTTL, req.SOA
		now := tx.Now()
		d.UpdatedAt = &now
		if d.Backend == apiv1.DNSBackendProvider {
			if d.ProviderZoneID, err = checkProvider(&tx.ReadTx, d.ProviderID, d.Name); err != nil {
				return err
			}
		} else {
			nsChanged = !slices.Equal(d.NameserverNodeIDs, cur.NameserverNodeIDs)
			if nsChanged {
				alias := slices.ContainsFunc(state.cur, func(rs apiv1.DNSRecordSet) bool { return rs.Type == apiv1.RecordALIAS })
				if err, _ := checkNameservers(state.f, d.Name, d.NameserverNodeIDs, alias); err != nil {
					return err
				}
			}
			after := targets(state.f, &d)
			// The stored sets must still fit beside the new derived ones
			// (a user set at a new in-domain nameserver name).
			for _, sys := range systemSets(&d, after) {
				if slices.ContainsFunc(state.cur, func(rs apiv1.DNSRecordSet) bool { return rs.Key() == sys.Key() }) {
					return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s %s is a record set of the domain, but the nameserver %s needs it for its address; delete it first",
						sys.Name, sys.Type, apiv1.AbsoluteName(sys.Name, d.Name)).WithField("nameserver_node_ids")
				}
			}
			if err := s.settingsChanged(tx, actor, state, &d, after, "DNS domain updated"); err != nil {
				return err
			}
			return nil
		}
		rev, err := tx.Update(apiv1.ResourceDNSDomain, id, cur.Revision, mustJSON(storedDomain(d)), store.Change{Actor: actor, Summary: "DNS domain updated", EventData: domainEvent(d)})
		d.Revision = rev.Number
		return err
	})
	if err != nil {
		return apiv1.DNSDomain{}, err
	}
	if nsChanged {
		s.scheduleCheck(id)
	}
	s.changed()
	return s.Get(ctx, id)
}

// settingsChanged writes domain d (state's domain with new settings, or
// with new derived nameserver data) with content regenerated; when the
// content changes, the serial rises and a history entry of kind settings
// lists the derived sets before and after.
func (s *Service) settingsChanged(tx *store.Tx, actor apiv1.Actor, st *state, d *apiv1.DNSDomain, after []target, summary string) error {
	now := s.now()
	old, err := readContent(&tx.ReadTx, d.ID)
	if err != nil {
		return err
	}
	z, err := zoneDoc(d, st.cur, after, now)
	if err != nil {
		return err
	}
	contentMoved := !sameContent(old, z)
	if contentMoved {
		d.Serial = nextSerial(d.Serial, now)
		if err := writeContent(tx, d, z); err != nil {
			return err
		}
	}
	rev, err := tx.Update(apiv1.ResourceDNSDomain, d.ID, st.dom.Revision, mustJSON(storedDomain(*d)), store.Change{Actor: actor, Summary: summary, EventData: domainEvent(*d)})
	if err != nil {
		return err
	}
	d.Revision = rev.Number
	if !contentMoved {
		return nil
	}
	items := diffSystem(st.dom, st.ts, d, after)
	_, err = appendHistory(tx, d, actor, commitInfo{kind: apiv1.HistorySettings, comment: summary}, items, now)
	return err
}

// diffSystem lists the derived sets (SOA, apex NS, nameserver addresses)
// that differ between two states of a domain.
func diffSystem(a *apiv1.DNSDomain, ta []target, b *apiv1.DNSDomain, tb []target) []apiv1.DNSChangeItem {
	all := func(d *apiv1.DNSDomain, ts []target) map[string]apiv1.DNSRecordSet {
		m := map[string]apiv1.DNSRecordSet{}
		for _, rs := range systemSets(d, ts) {
			m[rs.Key()] = rs
		}
		if soa := soaSet(d, ts); soa != nil {
			m[soa.Key()] = *soa
		}
		return m
	}
	before, after := all(a, ta), all(b, tb)
	keys := map[string]bool{}
	for k := range before {
		keys[k] = true
	}
	for k := range after {
		keys[k] = true
	}
	var out []apiv1.DNSChangeItem
	for k := range keys {
		x, hx := before[k]
		y, hy := after[k]
		if hx && hy && slices.Equal(x.Values, y.Values) && x.TTL == y.TTL {
			continue
		}
		it := apiv1.DNSChangeItem{}
		switch {
		case hx && hy:
			it.Name, it.Type, it.Action, it.Before, it.After = x.Name, x.Type, apiv1.DNSUpdate, &x, &y
		case hx:
			it.Name, it.Type, it.Action, it.Before = x.Name, x.Type, apiv1.DNSRemove, &x
		default:
			it.Name, it.Type, it.Action, it.After = y.Name, y.Type, apiv1.DNSCreate, &y
		}
		out = append(out, it)
	}
	slices.SortFunc(out, func(p, q apiv1.DNSChangeItem) int {
		return strings.Compare(apiv1.RecordKey(p.Name, p.Type), apiv1.RecordKey(q.Name, q.Type))
	})
	return out
}

// Delete removes domain id. Hosted domains drop their records, content,
// history and checks (audit events stay); refused while a DNS provider of
// kind eridian lists the domain or it is the nameserver domain (setting
// dns.nameserver_domain). Provider domains are only forgotten.
func (s *Service) Delete(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := loadDomain(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceDNSDomain, id, expected, cur.Revision); err != nil {
			return err
		}
		// Card D4: the refusal names the zone routes and certificates
		// that use the domain through the provider; contract v50: the
		// cluster setting that names it.
		providers, zones, certs, settings, err := DomainUsers(&tx.ReadTx, cur.Name)
		if err != nil {
			return err
		}
		if len(settings) > 0 {
			return settingError(cur.Name, settings)
		}
		if len(providers) > 0 {
			return usersError(cur.Name, providers, zones, certs)
		}
		for _, q := range []string{`DELETE FROM dns_records WHERE domain_id = ?`, `DELETE FROM dns_history WHERE domain_id = ?`,
			`DELETE FROM dns_zone_content WHERE domain_id = ?`, `DELETE FROM dns_delegation_checks WHERE domain_id = ?`,
			`DELETE FROM dns_nameserver_adopted WHERE domain_id = ?`} {
			if _, err := tx.Exec(q, id); err != nil {
				return err
			}
		}
		_, err = tx.Delete(apiv1.ResourceDNSDomain, id, cur.Revision, store.Change{Actor: actor, Summary: "DNS domain deleted", EventData: domainEvent(cur)})
		return err
	})
	if err == nil {
		s.mu.Lock()
		delete(s.nextCheck, id)
		s.mu.Unlock()
		s.changed()
	}
	return err
}

// Refresh assigns the automatic nameserver names, then regenerates the
// content of every hosted domain whose derived data (nameserver names,
// their addresses) moved since it was written, as a history entry of kind
// settings with a new serial.
func (s *Service) Refresh(ctx context.Context) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	moved, err := s.assignNumbers(ctx, st)
	if err != nil {
		return err
	}
	if adopted, err := s.adoptEqual(ctx, st); err != nil {
		return err
	} else if adopted {
		moved = true
	}
	var stale []string
	renamed := map[string]bool{} // stale domains whose nameserver names change
	if released, err := s.releaseAdopted(ctx, st); err != nil {
		return err
	} else if released {
		moved = true
	}
	if err := st.View(ctx, func(r *store.ReadTx) error {
		ds, err := liveDomains(r)
		if err != nil {
			return err
		}
		f, err := s.readFleet(r)
		if err != nil {
			return err
		}
		s.noteAddresses(f)
		for _, d := range ds {
			if d.Backend != apiv1.DNSBackendEridian {
				continue
			}
			old, err := readContent(r, d.ID)
			if err != nil {
				return err
			}
			sets, err := loadSets(r, d.ID)
			if err != nil {
				return err
			}
			z, err := zoneDoc(&d, sets, targets(f, &d), s.now())
			if err != nil || !sameContent(old, z) {
				stale = append(stale, d.ID)
				renamed[d.ID] = err == nil && old != nil && (z == nil || !slices.Equal(old.Nameservers, z.Nameservers))
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, id := range stale {
		err := st.Update(ctx, func(tx *store.Tx) error {
			state, err := s.readState(&tx.ReadTx, id)
			if err != nil {
				return err
			}
			d := *state.dom
			after := state.ts
			return s.settingsChanged(tx, apiv1.Actor{Kind: apiv1.ActorSystem, ID: "dns"}, state, &d, after, "nameserver names or addresses changed")
		})
		if err != nil {
			s.log.Warn("DNS content of a domain not refreshed", "domain", id, "err", err)
			continue
		}
		moved = true
		if renamed[id] {
			// The registrar still lists the old names: check soon, so that
			// the delegation alert follows a rename.
			s.scheduleCheck(id)
		}
	}
	if moved {
		s.changed()
	}
	return nil
}

// assignedTo lists the hosted domains that name node id as a nameserver.
func assignedTo(r *store.ReadTx, id string) ([]apiv1.DNSDomain, error) {
	ds, err := liveDomains(r)
	if err != nil {
		return nil, err
	}
	var out []apiv1.DNSDomain
	for _, d := range ds {
		if d.Backend == apiv1.DNSBackendEridian && slices.Contains(d.NameserverNodeIDs, id) {
			out = append(out, d)
		}
	}
	return out, nil
}

// InUse returns the hosted domains server id answers for (empty: none):
// switching it off, draining it to removal or deleting it needs explicit
// confirmation while there are any (CheckRemoval).
func (s *Service) InUse(ctx context.Context, id string) ([]apiv1.DNSDomain, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []apiv1.DNSDomain
	err = st.View(ctx, func(r *store.ReadTx) error {
		out, err = assignedTo(r, id)
		return err
	})
	return out, err
}

// CheckRemoval refuses (failed_precondition, details reason
// nameserver_assigned and the domains) to take server id out of service
// while it is an assigned nameserver, unless confirmed.
func (s *Service) CheckRemoval(ctx context.Context, id, what string, confirmed bool) error {
	if confirmed {
		return nil
	}
	ds, err := s.InUse(ctx, id)
	if err != nil || len(ds) == 0 {
		return err
	}
	names := make([]string, len(ds))
	for i, d := range ds {
		names[i] = d.Name
	}
	return apiv1.Errorf(apiv1.CodeFailedPrecondition, "server %s is a nameserver of %s: %s it stops answering for them; take it out of their nameservers first, or confirm",
		id, strings.Join(names, ", "), what).WithDetail("reason", "nameserver_assigned").WithDetail("domains", strings.Join(names, ",")).
		WithField("confirm_nameserver")
}

func (s *Service) scheduleCheck(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextCheck[id] = s.now().Add(s.opts.CheckAfter)
}

// noteAddresses remembers each assigned server's glue addresses and when
// they last changed (alert dns_nameserver_address).
func (s *Service) noteAddresses(f *fleet) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, id := range f.order {
		sv := f.byID[id]
		cur := fmt.Sprint(sv.v4, sv.v6)
		if old, ok := s.addrs[id]; ok && old != cur {
			s.addrMoved[id] = now
		}
		s.addrs[id] = cur
	}
}

package dnsrecords

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

func loadZone(r *store.ReadTx, id string) (apiv1.ZoneRoute, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixZone); err != nil {
		return apiv1.ZoneRoute{}, err.(*apiv1.Error).WithField("id")
	}
	res, err := r.Get(apiv1.ResourceZone, id)
	if err != nil {
		return apiv1.ZoneRoute{}, err
	}
	var z apiv1.ZoneRoute
	if err := json.Unmarshal(res.Data, &z); err != nil {
		return z, apiv1.Wrap(apiv1.CodeInternal, err, "decode zone route")
	}
	z.Revision = res.Revision
	return z, nil
}

var roleOrder = map[apiv1.ZoneDNSRole]int{apiv1.ZoneDNSRoleZone: 0, apiv1.ZoneDNSRoleSite: 0, apiv1.ZoneDNSRoleEdge: 1, apiv1.ZoneDNSRoleFallbackEdge: 2, apiv1.ZoneDNSRoleStale: 3}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// Status returns zone id's managed records: the wanted ones (pending
// until the first pass checked them) and stale ones still being removed.
func (s *Service) Status(ctx context.Context, id string) (apiv1.ZoneDNSStatus, error) {
	out := apiv1.ZoneDNSStatus{Schema: apiv1.SchemaZoneDNSStatus, ZoneID: id, Records: []apiv1.ZoneDNSRecord{}}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	var (
		z   apiv1.ZoneRoute
		cur state
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		if z, err = loadZone(r, id); err != nil {
			return err
		}
		cur, err = s.read(r)
		return err
	}); err != nil {
		return out, err
	}
	out.DNS = z.DNS
	if z.DNS != nil && s.opts.DNS != nil {
		if p, err := s.opts.DNS.Get(ctx, z.DNS.ProviderID); err == nil {
			out.ProviderName, out.ProviderKind = p.Name, p.Kind
		}
	}
	var last time.Time
	out.Records, last = s.records(ctx, cur, id)
	out.Count()
	out.LastSync, out.NextSync, out.LastError = s.syncTimes(id, z.DNS != nil || len(out.Records) > 0, last)
	return out, nil
}

// records lists owner id's (zone route or site service) records: the
// wanted ones (pending until the first pass checked them), stale ones
// still being removed and those kept at a previous DNS provider; last is
// the latest check.
func (s *Service) records(ctx context.Context, cur state, id string) ([]apiv1.ZoneDNSRecord, time.Time) {
	out := []apiv1.ZoneDNSRecord{}
	seen := map[recKey]bool{}
	var last time.Time
	for _, w := range desired(cur) {
		if w.zone != id {
			continue
		}
		seen[w.key()] = true
		rec := apiv1.ZoneDNSRecord{Name: w.name, Type: w.typ, Role: w.role, NodeIDs: w.nodeIDs, NodeNames: w.nodeNames,
			Wanted: nonNil(w.values), Found: []string{}, State: apiv1.ZoneDNSPending}
		if r, ok := cur.rows[w.key()]; ok && slices.Equal(r.wanted, w.values) && r.state != "" && (r.state == apiv1.ZoneDNSKept) == w.kept {
			rec.Found, rec.State, rec.Reason, rec.Managed = nonNil(r.found), r.state, r.reason, r.managed
			rec.CheckedAt, rec.ChangedAt = timePtr(r.check), timePtr(r.changed)
			last = maxTime(last, r.check)
		} else if ok {
			rec.Found, rec.Managed = nonNil(r.found), r.managed
		}
		out = append(out, rec)
	}
	for k, r := range cur.rows {
		if k.zone != id || seen[k] || !r.managed {
			continue
		}
		state := r.state
		if state != apiv1.ZoneDNSError && !cur.unreadable[id] { // an unreadable service's records stay
			state = apiv1.ZoneDNSRemoving
		}
		out = append(out, apiv1.ZoneDNSRecord{Name: k.name, Type: k.typ, Role: apiv1.ZoneDNSRoleStale, Wanted: []string{},
			Found: nonNil(r.found), State: state, Reason: r.reason, Managed: true, CheckedAt: timePtr(r.check), ChangedAt: timePtr(r.changed)})
		last = maxTime(last, r.check)
	}
	// Card D4: records kept at the owner's previous DNS provider.
	out = append(out, s.retiredRecords(ctx, cur, id)...)
	slices.SortFunc(out, func(a, b apiv1.ZoneDNSRecord) int {
		if d := roleOrder[a.Role] - roleOrder[b.Role]; d != 0 {
			return d
		}
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.Type, b.Type)
	})
	return out, last
}

// syncTimes returns owner id's last and next pass and last provider error;
// managed says whether a next pass is due at all.
func (s *Service) syncTimes(id string, managed bool, last time.Time) (*time.Time, *time.Time, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.lastSync[id]; ok {
		last = t
	}
	next := time.Time{}
	if managed {
		base := last
		if base.IsZero() {
			base = s.now()
		}
		next = base.Add(s.opts.Interval)
		for k, b := range s.retry {
			if k.zone == id && b.next.Before(next) {
				next = b.next
			}
		}
	}
	return timePtr(last), timePtr(next), s.lastErr[id]
}

func nonNil(vs []string) []string {
	if vs == nil {
		return []string{}
	}
	return slices.Clone(vs)
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// Sync runs a pass for zone id now (backoff ignored) and returns its
// status.
func (s *Service) Sync(ctx context.Context, id string) (apiv1.ZoneDNSStatus, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.ZoneDNSStatus{}, err
	}
	if err := st.View(ctx, func(r *store.ReadTx) error { _, err := loadZone(r, id); return err }); err != nil {
		return apiv1.ZoneDNSStatus{}, err
	}
	if err := s.pass(ctx, id, true, false); err != nil {
		return apiv1.ZoneDNSStatus{}, err
	}
	return s.Status(ctx, id)
}

// Adopt marks one wanted record of zone id for take-over (its current
// values are replaced and Eridian manages it from then on; audited as
// zone.dns_record_adopted), runs a pass for the zone and returns its
// status.
func (s *Service) Adopt(ctx context.Context, actor apiv1.Actor, id string, req apiv1.ZoneDNSAdopt) (apiv1.ZoneDNSStatus, error) {
	req.Name = apiv1.NormalizeDomain(req.Name)
	if err := req.Validate(); err != nil {
		return apiv1.ZoneDNSStatus{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ZoneDNSStatus{}, err
	}
	now := s.now()
	err = st.Update(ctx, func(tx *store.Tx) error {
		z, err := loadZone(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if z.DNS == nil {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "zone %s does not manage DNS records (set dns first)", id)
		}
		if err := hostedAdopt(ctx, &tx.ReadTx, z.DNS.ProviderID); err != nil {
			return err
		}
		cur, err := s.read(&tx.ReadTx)
		if err != nil {
			return err
		}
		return s.markAdopt(tx, actor, cur, recKey{id, req.Name, req.Type}, now, "zone.dns_record_adopted",
			apiv1.Subject{Kind: apiv1.ResourceZone, ID: id}, "zone "+id)
	})
	if err != nil {
		return apiv1.ZoneDNSStatus{}, err
	}
	s.log.Info("managed DNS record adopted", "zone", id, "name", req.Name, "type", req.Type)
	if err := s.pass(ctx, id, true, false); err != nil {
		return apiv1.ZoneDNSStatus{}, err
	}
	return s.Status(ctx, id)
}

// hostedAdopt (card D8 F3 residual): adopting through a DNS provider of
// kind eridian replaces a record set in a hosted domain that a dns.edit
// user made, so it needs dns.edit besides the route's cluster.edit.
// Calls without a principal (controller-internal) are not checked.
func hostedAdopt(ctx context.Context, r *store.ReadTx, providerID string) error {
	p, ok := auth.PrincipalFrom(ctx)
	if !ok || p == nil || p.Can(auth.PermDNSEdit) {
		return nil
	}
	res, err := r.Get(apiv1.ResourceDNSProvider, providerID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return nil // the pass reports the missing provider
	}
	if err != nil {
		return err
	}
	var dp apiv1.DNSProvider
	if err := json.Unmarshal(res.Data, &dp); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "decode dns provider")
	}
	if dp.Kind != apiv1.DNSEridian {
		return nil
	}
	return apiv1.NewError(apiv1.CodePermissionDenied, "adopting a record through a DNS provider of kind eridian replaces a record set "+
		"in a hosted domain: it needs permission dns.edit")
}

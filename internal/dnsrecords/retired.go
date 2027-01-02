package dnsrecords

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Moving a zone to another DNS provider (card D4), for example from
// Cloudflare to a hosted domain (kind eridian): the new provider's
// records are written first, as for any zone; the records Eridian kept at
// the previous provider stay there, untouched, because resolvers keep
// asking the previous provider until the domain's delegation moves. They
// are removed only when the operator confirms (POST
// /api/v1/zones/{id}/dns/sync?remove_previous=true), and only once the
// replacement record is in sync.
//
// Such a record keeps its dns_managed_records row under the zone ID
// "<zone>|<previous provider>" (the table's key is zone, name, type; no
// migration needed), with role stale.

const retiredSep = "|"

// retiredKey is the row key of k kept at provider.
func retiredKey(k recKey, provider string) recKey {
	return recKey{zone: k.zone + retiredSep + provider, name: k.name, typ: k.typ}
}

// baseZone returns the zone route of a row's zone column and whether the
// row is a record kept at a previous provider.
func baseZone(z string) (string, bool) {
	zone, _, retired := strings.Cut(z, retiredSep)
	return zone, retired
}

// retiredReason explains a kept record in the owner's status.
func retiredReason(providerName, provider, zone string) string {
	path := "zones"
	if isService(zone) {
		path = "services"
	}
	return fmt.Sprintf("kept at the previous DNS provider %s (%s): resolvers use it until the domain's delegation moves to the new provider; "+
		"remove it with POST /api/v1/%s/%s/dns/sync?remove_previous=true once the delegation changed", providerName, provider, path, zone)
}

// loadOwner checks that owner id (zone route or site service) exists.
func loadOwner(r *store.ReadTx, id string) error {
	if isService(id) {
		_, err := loadSiteService(r, id)
		return err
	}
	_, err := loadZone(r, id)
	return err
}

// retiredRecords lists zone id's kept records for its status.
func (s *Service) retiredRecords(ctx context.Context, cur state, id string) []apiv1.ZoneDNSRecord {
	var out []apiv1.ZoneDNSRecord
	names := map[string]string{}
	for k, r := range cur.rows {
		zone, retired := baseZone(k.zone)
		if !retired || zone != id {
			continue
		}
		name, ok := names[r.provider]
		if !ok {
			name = r.provider
			if s.opts.DNS != nil {
				if p, err := s.opts.DNS.Get(ctx, r.provider); err == nil {
					name = p.Name
				}
			}
			names[r.provider] = name
		}
		state, reason := apiv1.ZoneDNSRemoving, retiredReason(name, r.provider, id)
		if r.state == apiv1.ZoneDNSError {
			// Keep the "previous DNS provider" wording: the console and MCP
			// tell kept records from ordinary stale ones by it.
			state, reason = r.state, fmt.Sprintf("kept at the previous DNS provider %s (%s); removing it failed: %s", name, r.provider, r.reason)
		}
		out = append(out, apiv1.ZoneDNSRecord{Name: k.name, Type: k.typ, Role: apiv1.ZoneDNSRoleStale, Wanted: []string{},
			Found: nonNil(r.found), State: state, Reason: reason, Managed: true, CheckedAt: timePtr(r.check), ChangedAt: timePtr(r.changed)})
	}
	return out
}

// RemovePrevious removes the records zone (or site service) id kept at
// its previous DNS providers (audited as zone.dns_previous_removed or
// service.dns_previous_removed). Refused (failed_precondition, details
// reason not_in_sync and the records) while a replacement record at the
// owner's provider is not in sync: removing the old one first could leave
// resolvers without an answer. A site service gets an empty status back
// (ServiceStatus has its own).
func (s *Service) RemovePrevious(ctx context.Context, actor apiv1.Actor, id string) (apiv1.ZoneDNSStatus, error) {
	s.passMu.Lock()
	st, err := s.store()
	if err != nil {
		s.passMu.Unlock()
		return apiv1.ZoneDNSStatus{}, err
	}
	var cur state
	if err := st.View(ctx, func(r *store.ReadTx) error {
		if err := loadOwner(r, id); err != nil {
			return err
		}
		cur, err = s.read(r)
		return err
	}); err != nil {
		s.passMu.Unlock()
		return apiv1.ZoneDNSStatus{}, err
	}
	var kept []recKey
	var blocked []string
	for k := range cur.rows {
		zone, retired := baseZone(k.zone)
		if !retired || zone != id {
			continue
		}
		kept = append(kept, k)
		if now, ok := cur.rows[recKey{id, k.name, k.typ}]; ok && now.state != apiv1.ZoneDNSInSync {
			blocked = append(blocked, fmt.Sprintf("%s %s (%s)", k.name, k.typ, now.state))
		}
	}
	slices.SortFunc(kept, func(a, b recKey) int { return strings.Compare(a.zone+a.name+a.typ, b.zone+b.name+b.typ) })
	if len(blocked) > 0 {
		s.passMu.Unlock()
		slices.Sort(blocked)
		return apiv1.ZoneDNSStatus{}, apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"the zone's records at its new DNS provider are not in sync yet: %s; removing the previous ones now could leave resolvers without an answer",
			strings.Join(blocked, ", ")).WithDetail("reason", "not_in_sync").WithDetail("records", strings.Join(blocked, ","))
	}
	ps := &providers{dns: s.opts.DNS, m: map[string]provider{}}
	now := s.now()
	var (
		writes        []row
		deletes       []recKey
		removed, left []string
	)
	for _, k := range kept {
		r, gone := s.remove(ctx, ps, cur.rows[k], now, true)
		label := k.name + " " + k.typ + " at " + r.provider
		if gone {
			deletes = append(deletes, k)
			removed = append(removed, label)
		} else {
			writes = append(writes, r)
			left = append(left, label+": "+r.reason)
		}
	}
	err = st.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		for _, w := range writes {
			if err := upsertRow(tx, w); err != nil {
				return err
			}
		}
		for _, k := range deletes {
			if err := deleteRow(tx, k); err != nil {
				return err
			}
		}
		if len(kept) == 0 {
			return nil
		}
		data, _ := json.Marshal(map[string]any{"removed": nonNil(removed), "failed": nonNil(left)})
		ev, subject := "zone.dns_previous_removed", apiv1.Subject{Kind: apiv1.ResourceZone, ID: id}
		if isService(id) {
			ev, subject = "service.dns_previous_removed", apiv1.Subject{Kind: apiv1.ResourceService, ID: id}
		}
		_, err := tx.Append(apiv1.Event{Type: ev, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
			Subject: subject, Data: data})
		return err
	})
	s.passMu.Unlock()
	if err != nil {
		return apiv1.ZoneDNSStatus{}, err
	}
	if len(kept) > 0 {
		s.log.Info("records at the previous DNS provider removed", "zone", id, "removed", len(removed), "failed", len(left))
	}
	if isService(id) {
		return apiv1.ZoneDNSStatus{}, nil
	}
	return s.Status(ctx, id)
}

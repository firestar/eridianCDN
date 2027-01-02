package acmedns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// DNS providers of kind eridian (contract v48 section 11, card D4): the
// zones are domains hosted on Eridian nameservers (internal/dnshost), so
// records are written into the controller's own store as owned sets:
// managed zone address records (owner zone, owner_ref the zone route) and
// DNS-01 challenges (owner acme, owner_ref the certificate). Both go
// through the hosted domains' one apply path (store transaction, serial,
// content, snapshot rebuild, history kind zone or acme). There is no
// credential and nothing outbound except the propagation check, which asks
// every assigned nameserver directly.

// Hosted is the hosted-domain side (dnshost.Service). Only apiv1 types
// cross it: dnshost imports control, which imports certs, whose tests
// import this package.
type Hosted interface {
	// HostedDomainByName returns the live hosted domain named name
	// (failed_precondition when there is none).
	HostedDomainByName(ctx context.Context, name string) (apiv1.DNSDomain, error)
	// HostedSet returns domain id's set at relative name and type (any
	// owner, system sets included); nil when absent.
	HostedSet(ctx context.Context, id, name string, typ apiv1.RecordType) (*apiv1.DNSRecordSet, error)
	// WriteOwnedSets writes an owner's sets (dnshost.WriteOwned).
	WriteOwnedSets(ctx context.Context, actor apiv1.Actor, id string, owner apiv1.RecordOwner, ref string,
		upserts, deletes []apiv1.DNSRecordSet, adopt bool) (apiv1.DNSChangeResult, error)
	// ServingTargets returns the domain's status and, per assigned
	// server, the addresses (host:port) to ask.
	ServingTargets(ctx context.Context, id string) (apiv1.DNSDomainStatus, map[string][]string, error)
}

// UseHosted connects the hosted domains (controller wiring); before it,
// eridian providers answer unavailable.
func (s *Service) UseHosted(h Hosted) { s.hosted = h }

func (s *Service) hostedSvc() (Hosted, error) {
	if s.hosted == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "hosted domains are not available on this controller")
	}
	return s.hosted, nil
}

// Actors of owned writes (history and audit).
var (
	zoneDNSActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "zone_dns"}
	// siteDNSActor writes the address sets of site service domains
	// (contract v51, owner service).
	siteDNSActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "service_dns"}
	acmeActor    = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "acme"}
)

// hostedAPI is the adapter of an eridian provider (zoneAPI and
// addressAPI; DNS-01 runs through presentHosted / cleanupHosted).
type hostedAPI struct {
	s *Service
	h Hosted
	p apiv1.DNSProvider
}

func (s *Service) eridianAPI(p apiv1.DNSProvider) (zoneAPI, error) {
	h, err := s.hostedSvc()
	if err != nil {
		return nil, err
	}
	return &hostedAPI{s: s, h: h, p: p}, nil
}

// ZoneID is the hosted domain's ID.
func (a *hostedAPI) ZoneID(ctx context.Context, zone string) (string, error) {
	d, err := a.h.HostedDomainByName(ctx, zone)
	if err != nil {
		return "", err
	}
	return d.ID, nil
}

func (a *hostedAPI) Add(ctx context.Context, z zoneRef, name string, values []string, ttl int) error {
	_, err := a.s.writeChallenge(ctx, a.h, a.p, z, name, values, ttl)
	return err
}

func (a *hostedAPI) Remove(ctx context.Context, z zoneRef, name string, values []string) error {
	return a.s.removeChallenge(ctx, a.h, z, name, values)
}

// Records reads name's typ set of the hosted domain (any owner).
func (a *hostedAPI) Records(ctx context.Context, z zoneRef, name, typ string) ([]string, error) {
	rs, err := a.h.HostedSet(ctx, z.ID, relName(name, z.Name), apiv1.RecordType(typ))
	if err != nil || rs == nil {
		return nil, err
	}
	return slices.Clone(rs.Values), nil
}

// SetRecords needs the zone route that owns the records:
// Service.SetZoneAddressRecords is the path for hosted domains.
func (a *hostedAPI) SetRecords(context.Context, zoneRef, string, string, []string, int) error {
	return apiv1.NewError(apiv1.CodeFailedPrecondition, "hosted domains take address records only from a zone route (owner zone)")
}

// ---- provider checks ----

// checkHostedZones refuses eridian provider zones that are not hosted
// domains (contract 11).
func checkHostedZones(r *store.ReadTx, p *apiv1.DNSProvider) error {
	hosted := map[string]bool{}
	other := map[string]bool{}
	after := ""
	for {
		page, err := r.List(apiv1.ResourceDNSDomain, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			var d apiv1.DNSDomain
			if json.Unmarshal(res.Data, &d) != nil {
				continue
			}
			if d.Backend == apiv1.DNSBackendEridian {
				hosted[d.Name] = true
			} else {
				other[d.Name] = true
			}
		}
		if len(page) < 1000 {
			break
		}
		after = page[len(page)-1].ID
	}
	for i, z := range p.Zones {
		f := fmt.Sprintf("zones[%d]", i)
		switch {
		case hosted[z]:
		case other[z]:
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is kept at a DNS provider, not hosted on Eridian nameservers; use that provider", z).WithField(f)
		default:
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a hosted domain: add it under DNS > Domains (backend eridian) first", z).WithField(f)
		}
	}
	return nil
}

// HostedKinds is the kind catalog: kind eridian is offered once a hosted
// domain exists (it has nothing to manage before).
func (s *Service) HostedKinds(ctx context.Context) apiv1.DNSProviderKindList {
	l := apiv1.DNSKinds()
	offered := false
	if st, err := s.store(); err == nil {
		_ = st.View(ctx, func(r *store.ReadTx) error {
			page, err := r.List(apiv1.ResourceDNSDomain, "", apiv1.MaxDNSDomains)
			for _, res := range page {
				var d apiv1.DNSDomain
				if json.Unmarshal(res.Data, &d) == nil && d.Backend == apiv1.DNSBackendEridian {
					offered = true
				}
			}
			if err != nil || offered {
				return err
			}
			// An eridian provider left after its domains were removed still
			// needs its kind to be shown and edited.
			return eachProvider(r, func(p apiv1.DNSProvider) { offered = offered || p.Kind == apiv1.DNSEridian })
		})
	}
	if !offered {
		l.Kinds = slices.DeleteFunc(l.Kinds, func(k apiv1.DNSProviderKindInfo) bool { return k.Kind == apiv1.DNSEridian })
	}
	return l
}

// ---- managed zone address records (owner zone) ----

// SetZoneAddressRecords replaces name's typ set for zone route zoneID
// through provider id (empty values: delete it). Kind eridian writes an
// owned set (owner zone, owner_ref zoneID) into the hosted domain and
// takes over a user set or another zone's set there (dnsrecords decided
// the write is allowed: it was empty, Eridian manages it, or the zone
// adopts it); a set of the same values another live zone with this
// provider holds is shared and left alone. Other kinds:
// SetAddressRecords.
func (s *Service) SetZoneAddressRecords(ctx context.Context, id, zoneID, name, typ string, values []string, ttl int) error {
	p, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if p.Kind != apiv1.DNSEridian {
		if err := s.checkNotNameserver(ctx, id, name, typ); err != nil {
			return err
		}
		return s.SetAddressRecords(ctx, id, name, typ, values, ttl)
	}
	api, z, err := s.addressTarget(ctx, id, name, typ)
	if err != nil {
		return err
	}
	h := api.(*hostedAPI).h
	vs := normalizeAddrs(values)
	for _, v := range vs {
		ip, err := netip.ParseAddr(v)
		if err != nil || (typ == "A") != ip.Is4() {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s is not a %s value", v, typ)
		}
	}
	name = apiv1.NormalizeDomain(name)
	rel := relName(name, z.Name)
	cur, err := h.HostedSet(ctx, z.ID, rel, apiv1.RecordType(typ))
	if err != nil {
		return fmt.Errorf("read %s %s: %w", typ, name, err)
	}
	set := apiv1.DNSRecordSet{Name: rel, Type: apiv1.RecordType(typ), TTL: ttl, Values: vs}
	// The owner is the zone route, or the site service (contract v51)
	// whose domain this is: dnsrecords passes its ID in zoneID.
	owner, actor := apiv1.OwnerZone, zoneDNSActor
	if strings.HasPrefix(zoneID, apiv1.PrefixService+"_") {
		owner, actor = apiv1.OwnerService, siteDNSActor
	}
	if len(vs) == 0 {
		if cur == nil || cur.Owner != owner || cur.OwnerRef != zoneID {
			return nil // not this owner's set: nothing of ours to remove
		}
		_, err = h.WriteOwnedSets(ctx, actor, z.ID, owner, zoneID, nil, []apiv1.DNSRecordSet{set}, false)
	} else {
		if cur != nil && cur.Owner == owner && cur.OwnerRef != zoneID && slices.Equal(normalizeAddrs(cur.Values), vs) && s.zoneUses(ctx, cur.OwnerRef, id) {
			return nil // shared with another zone that wants the same values
		}
		_, err = h.WriteOwnedSets(ctx, actor, z.ID, owner, zoneID, []apiv1.DNSRecordSet{set}, nil, true)
	}
	if err != nil {
		return fmt.Errorf("write %s %s: %w", typ, name, err)
	}
	s.log.Info("managed DNS record set in hosted domain", "provider", id, "domain", z.Name, "name", name, "type", typ, "values", len(vs))
	return nil
}

// zoneUses reports whether zone route zoneID (or site service, contract
// v51) exists and manages its DNS through provider id.
func (s *Service) zoneUses(ctx context.Context, zoneID, id string) bool {
	st, err := s.store()
	if err != nil {
		return false
	}
	ok := false
	_ = st.View(ctx, func(r *store.ReadTx) error {
		if strings.HasPrefix(zoneID, apiv1.PrefixService+"_") {
			res, err := r.Get(apiv1.ResourceService, zoneID)
			if err != nil {
				return err
			}
			var sv apiv1.Service
			ok = json.Unmarshal(res.Data, &sv) == nil && sv.Delivery.Site() && sv.Delivery.DNS != nil && sv.Delivery.DNS.ProviderID == id
			return nil
		}
		res, err := r.Get(apiv1.ResourceZone, zoneID)
		if err != nil {
			return err
		}
		var z apiv1.ZoneRoute
		ok = json.Unmarshal(res.Data, &z) == nil && z.DNS != nil && z.DNS.ProviderID == id
		return nil
	})
	return ok
}

// ---- DNS-01 (owner acme) ----

// writeChallenge adds values to the _acme-challenge TXT set name (owner
// acme; a set already there keeps its values and owner_ref) and returns
// the serial that carries them.
func (s *Service) writeChallenge(ctx context.Context, h Hosted, p apiv1.DNSProvider, z zoneRef, name string, values []string, ttl int) (uint32, error) {
	rel := relName(name, z.Name)
	cur, err := h.HostedSet(ctx, z.ID, rel, apiv1.RecordTXT)
	if err != nil {
		return 0, err
	}
	ref := ""
	all := slices.Clone(values)
	if cur != nil {
		if cur.Owner != apiv1.OwnerACME {
			who := "a user record"
			if cur.Owner != apiv1.OwnerUser {
				who = fmt.Sprintf("kept by %s %s", cur.Owner, cur.OwnerRef)
			}
			return 0, apiv1.Errorf(apiv1.CodeFailedPrecondition, "TXT %s in hosted domain %s is %s; remove it so DNS-01 can publish its challenge there", name, z.Name, who).
				WithDetail("owner", string(cur.Owner)).WithDetail("owner_ref", cur.OwnerRef)
		}
		ref, all = cur.OwnerRef, union(cur.Values, values)
	}
	if ref == "" {
		if ref = s.challengeCert(ctx, p.ID, name); ref == "" {
			ref = p.ID // a challenge started outside a certificate (tests, tools)
		}
	}
	sort.Strings(all)
	res, err := h.WriteOwnedSets(ctx, acmeActor, z.ID, apiv1.OwnerACME, ref,
		[]apiv1.DNSRecordSet{{Name: rel, Type: apiv1.RecordTXT, TTL: ttl, Values: all}}, nil, false)
	if err != nil {
		return 0, err
	}
	return res.Serial, nil
}

// removeChallenge removes values from the acme TXT set name (deleted when
// none is left); a set that is not owned by acme is left alone.
func (s *Service) removeChallenge(ctx context.Context, h Hosted, z zoneRef, name string, values []string) error {
	rel := relName(name, z.Name)
	cur, err := h.HostedSet(ctx, z.ID, rel, apiv1.RecordTXT)
	if err != nil || cur == nil || cur.Owner != apiv1.OwnerACME {
		return err
	}
	left := minus(cur.Values, values)
	if len(left) == len(cur.Values) {
		return nil
	}
	set := apiv1.DNSRecordSet{Name: rel, Type: apiv1.RecordTXT, TTL: cur.TTL, Values: left}
	if len(left) == 0 {
		_, err = h.WriteOwnedSets(ctx, acmeActor, z.ID, apiv1.OwnerACME, cur.OwnerRef, nil, []apiv1.DNSRecordSet{set}, false)
	} else {
		_, err = h.WriteOwnedSets(ctx, acmeActor, z.ID, apiv1.OwnerACME, cur.OwnerRef, []apiv1.DNSRecordSet{set}, nil, false)
	}
	return err
}

// presentHosted publishes values at TXT name in hosted domain z and waits
// until every assigned nameserver serves them (Present of kind eridian).
func (s *Service) presentHosted(ctx context.Context, p apiv1.DNSProvider, api zoneAPI, z zoneRef, name string, values []string) error {
	h := api.(*hostedAPI).h
	serial, err := s.writeChallenge(ctx, h, p, z, name, values, p.RecordTTL())
	if err != nil {
		return fmt.Errorf("publish TXT %s: %w", name, err)
	}
	s.log.Info("ACME DNS-01 record written into hosted domain", "provider", p.ID, "domain", z.Name, "record", name, "serial", serial)
	return s.waitHosted(ctx, h, p, z, name, values, serial)
}

// cleanupHosted removes values from TXT name (CleanUp of kind eridian).
func (s *Service) cleanupHosted(ctx context.Context, api zoneAPI, z zoneRef, name string, values []string) error {
	if err := s.removeChallenge(ctx, api.(*hostedAPI).h, z, name, values); err != nil {
		return fmt.Errorf("remove TXT %s: %w", name, err)
	}
	s.log.Info("ACME DNS-01 record removed from hosted domain", "domain", z.Name, "record", name)
	return nil
}

// errNameserverDown marks a nameserver that will not serve the record
// without an operator (switched off, no nameserver in its build): the
// wait ends at once.
var errNameserverDown = errors.New("nameserver down")

// serving reports whether server sv serves serial (or a later one) and,
// when not, why; fatal when waiting cannot help.
func servingSerial(sv apiv1.DNSDomainServer, serial uint32) (why string, fatal bool) {
	switch sv.State {
	case apiv1.NSUnsupported:
		return "its build has no nameserver (or cannot answer this domain): upgrade it or take it out of the domain's nameservers", true
	case apiv1.NSNotServing:
		why := "not serving (nameserver.enabled off or not listening)"
		if sv.Error != "" {
			why += ": " + sv.Error
		}
		return why + "; turn it on or take it out of the domain's nameservers", true
	case apiv1.NSOffline:
		why := "offline (no connection to the controller)"
		if sv.Error != "" {
			why = sv.Error
		}
		return why, false
	case apiv1.NSServing, apiv1.NSStale:
		if sv.Serial == serial || serialAfter(sv.Serial, serial) {
			return "", false
		}
		return fmt.Sprintf("answers serial %d, waiting for %d", sv.Serial, serial), false
	}
	why = string(sv.State)
	if sv.Error != "" {
		why += ": " + sv.Error
	}
	return why, false
}

// serialAfter is RFC 1982 a > b.
func serialAfter(a, b uint32) bool { return a != b && int32(a-b) > 0 }

// waitHosted polls until every assigned nameserver of hosted domain z
// both reports serial (or later) and answers every value of TXT name
// over DNS at one of its addresses. A nameserver that is switched off or
// lacks the nameserver ends the wait at once; an offline one is waited
// for until the provider's propagation time. Either way the error names
// the servers and the fix; the certificate retries later (backoff) and the
// record is cleaned up by the caller.
func (s *Service) waitHosted(ctx context.Context, h Hosted, p apiv1.DNSProvider, z zoneRef, name string, values []string, serial uint32) error {
	wait := p.Propagation()
	// The deadline is checked between rounds; each round's reads and
	// queries run on ctx (their own timeouts) so the last round still
	// sees why a server is late.
	deadline := time.Now().Add(wait)
	last := map[string]string{}
	for {
		status, addrs, err := h.ServingTargets(ctx, z.ID)
		if err != nil {
			return fmt.Errorf("TXT %s: %w", name, err)
		}
		if len(status.Servers) == 0 {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "hosted domain %s has no nameservers assigned: nothing would answer TXT %s", z.Name, name)
		}
		label := map[string]string{}
		var pending, fatal []string
		for _, sv := range status.Servers {
			l := sv.Name
			if l == "" {
				l = sv.NodeID
			}
			if sv.NodeName != "" {
				l += " (" + sv.NodeName + ")"
			}
			label[sv.NodeID] = l
			why, dead := servingSerial(sv, serial)
			if why == "" {
				why = s.askNameserver(ctx, addrs[sv.NodeID], name, values)
			}
			if why == "" {
				delete(last, sv.NodeID)
				continue
			}
			last[sv.NodeID] = why
			pending = append(pending, sv.NodeID)
			if dead {
				fatal = append(fatal, sv.NodeID)
			}
		}
		if len(pending) == 0 {
			s.log.Info("ACME DNS-01 record served by every nameserver", "domain", z.Name, "record", name, "nameservers", len(status.Servers), "serial", serial)
			return nil
		}
		if len(fatal) > 0 {
			return fmt.Errorf("%w: TXT %s cannot be served by every nameserver of %s (the CA may ask any of them): %s; the certificate retries later",
				errNameserverDown, name, z.Name, describe(fatal, label, last))
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("TXT %s not served within %s by every nameserver of %s (the CA may ask any of them): %s; "+
				"bring them back or take them out of the domain's nameservers; the certificate retries later",
				name, wait, z.Name, describe(pending, label, last))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(s.opts.Poll, time.Until(deadline)+time.Millisecond)):
		}
	}
}

func describe(ids []string, label, why map[string]string) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, label[id]+": "+why[id])
	}
	return strings.Join(parts, "; ")
}

// askNameserver queries addrs in order for TXT name; "" when one answers
// every value, else the last reason.
func (s *Service) askNameserver(ctx context.Context, addrs []string, name string, values []string) string {
	if len(addrs) == 0 {
		return "no address to ask (add a reach record with role dns)"
	}
	why := ""
	for _, a := range addrs {
		qctx, qc := context.WithTimeout(ctx, 3*time.Second)
		got, err := queryTXT(qctx, s.opts.Dial, a, name)
		qc()
		switch {
		case err != nil:
			why = fmt.Sprintf("%s: %v", a, err)
		case len(minus(values, got)) > 0:
			why = fmt.Sprintf("%s answers %d of %d values", a, len(values)-len(minus(values, got)), len(values))
		default:
			return ""
		}
	}
	return why
}

// ---- readiness ----

// hostedReadiness is Readiness for kind eridian.
func (s *Service) hostedReadiness(ctx context.Context, p apiv1.DNSProvider, domain string) []apiv1.CertificateCheck {
	block := func(id, title, detail, fix string) []apiv1.CertificateCheck {
		return []apiv1.CertificateCheck{{ID: id, Status: apiv1.ReadyBlocking, Title: title, Detail: detail, Fix: fix}}
	}
	zone := apiv1.ZoneFor(p.Zones, domain)
	if zone == "" {
		return block("dns_zone", fmt.Sprintf("%s is not in a zone of %s", domain, p.Name),
			"Zones: "+strings.Join(p.Zones, ", ")+".", "Add the hosted domain to the provider, or pick another provider.")
	}
	h, err := s.hostedSvc()
	if err != nil {
		return block("dns_zone", "Hosted domains are not available on this controller", "", "")
	}
	d, err := h.HostedDomainByName(ctx, zone)
	if err != nil {
		return block("dns_zone", zone+" is not a hosted domain", err.Error(), "Add it under DNS > Domains with Eridian nameservers.")
	}
	out := []apiv1.CertificateCheck{{ID: "dns_zone", Status: apiv1.ReadyOK,
		Title: fmt.Sprintf("%s publishes TXT %s in hosted domain %s", p.Name, apiv1.ACMERecordName(domain), zone),
		Detail: fmt.Sprintf("No inbound port and no credential: the controller writes the record into the domain, waits up to %s until every "+
			"assigned nameserver serves it (node reports and a DNS query to each), then the CA validates it and the record is removed. Wildcards work.",
			p.Propagation())}}
	status, _, err := h.ServingTargets(ctx, d.ID)
	switch {
	case err != nil:
		out = append(out, apiv1.CertificateCheck{ID: "dns_test", Status: apiv1.ReadyWarning, Title: "The nameservers' state is unknown", Detail: err.Error()})
	case len(status.Servers) == 0:
		return append(out, apiv1.CertificateCheck{ID: "dns_test", Status: apiv1.ReadyBlocking, Title: zone + " has no nameservers assigned",
			Fix: "Assign nameservers to the domain."})
	default:
		var down []string
		for _, sv := range status.Servers {
			if why, _ := servingSerial(sv, status.Serial); why != "" {
				down = append(down, sv.Name+" ("+sv.NodeName+"): "+why)
			}
		}
		if len(down) > 0 {
			out = append(out, apiv1.CertificateCheck{ID: "dns_test", Status: apiv1.ReadyWarning, Title: "Not every nameserver serves the domain",
				Detail: strings.Join(down, "; "), Fix: "Issuance waits for every assigned nameserver: bring them back or take them out of the domain's nameservers."})
		} else {
			out = append(out, apiv1.CertificateCheck{ID: "dns_test", Status: apiv1.ReadyOK, Title: "Every nameserver serves the domain",
				Detail: fmt.Sprintf("%d nameserver(s) at serial %d", len(status.Servers), status.Serial)})
		}
	}
	if d.Delegation != apiv1.DelegationOK {
		out = append(out, apiv1.CertificateCheck{ID: "dns_delegation", Status: apiv1.ReadyWarning, Title: "The domain's delegation is not confirmed (" + string(d.Delegation) + ")",
			Detail: "The CA finds the record through the parent zone's NS records: until the registrar delegates the domain to its nameservers, validation fails.",
			Fix:    "Follow the registrar instructions of the domain, then check the delegation."})
	}
	return out
}

package dnshost

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// readCheck reads the last delegation check of a domain (nil: none).
func readCheck(r *store.ReadTx, id string) (*apiv1.DNSDelegationCheck, error) {
	var res string
	err := r.QueryRow(`SELECT result FROM dns_delegation_checks WHERE domain_id = ?`, id).Scan(&res)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, store.DBError(r.Context(), err, "read delegation check")
	}
	var c apiv1.DNSDelegationCheck
	if json.Unmarshal([]byte(res), &c) != nil {
		return nil, nil
	}
	return &c, nil
}

// Delegation is what to enter at the registrar for hosted domain id, with
// the last check.
func (s *Service) Delegation(ctx context.Context, id string) (apiv1.DNSDelegation, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.DNSDelegation{}, err
	}
	var out apiv1.DNSDelegation
	err = st.View(ctx, func(r *store.ReadTx) error {
		state, err := s.readState(r, id)
		if err != nil {
			return err
		}
		if !state.hosted() {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is kept at a DNS provider; its delegation is the provider's", state.dom.Name)
		}
		check, err := readCheck(r, id)
		if err != nil {
			return err
		}
		out = registrar(state, check)
		return nil
	})
	return out, err
}

// registrar builds the registrar instructions of a hosted domain.
func registrar(st *state, check *apiv1.DNSDelegationCheck) apiv1.DNSDelegation {
	out := apiv1.DNSDelegation{Schema: apiv1.SchemaDNSDelegation, DomainID: st.dom.ID, Domain: st.dom.Name,
		Nameservers: []apiv1.DNSNameserverTarget{}, Instructions: []string{}, Check: check}
	var glue, names []string
	for _, id := range st.dom.NameserverNodeIDs {
		sv := st.f.byID[id]
		if sv == nil {
			out.Nameservers = append(out.Nameservers, apiv1.DNSNameserverTarget{NodeID: id, Problems: []string{"the server does not exist any more"}})
			continue
		}
		t := apiv1.DNSNameserverTarget{NodeID: id, NodeName: sv.n.Name, Name: sv.set.PublicName, Addresses: sv.addrs(),
			Problems: slices.Clone(sv.problems)}
		if t.Name == "" {
			t.Problems = append(t.Problems, "nameserver.public_name is not set on this server")
		} else {
			names = append(names, t.Name)
			if rel, in := apiv1.RelativeName(t.Name, st.dom.Name); in && rel != apiv1.ApexName {
				t.Glue = true
				glue = append(glue, fmt.Sprintf("%s → %s", t.Name, strings.Join(t.Addresses, ", ")))
			}
		}
		if len(t.Addresses) == 0 {
			t.Problems = append(t.Problems, "no public IP address (reach record, role dns)")
		}
		if sv.internal {
			t.Problems = append(t.Problems, "its exposure is internal: resolvers on the internet cannot reach it")
		}
		out.Nameservers = append(out.Nameservers, t)
	}
	if check != nil && check.DSAtParent {
		out.Instructions = append(out.Instructions, fmt.Sprintf("The parent zone has DS (DNSSEC) records for %s. Remove them at the registrar first: Eridian does not sign, so resolution breaks while they exist.", st.dom.Name))
	}
	if len(glue) > 0 {
		out.Instructions = append(out.Instructions, "At the registrar, register these host (glue) records: "+strings.Join(glue, "; ")+".")
	}
	if len(names) > 0 {
		out.Instructions = append(out.Instructions, fmt.Sprintf("Set the nameservers of %s at the registrar to: %s.", st.dom.Name, strings.Join(names, ", ")))
		out.Instructions = append(out.Instructions, "Wait until the parent zone's TTL has passed (often a few hours, up to 48), then run the delegation check.")
	} else {
		out.Instructions = append(out.Instructions, "Assign at least two nameservers with a public name to the domain first.")
	}
	return out
}

// CheckDelegation runs a delegation check of hosted domain id now and
// records it (audit dns.delegation_checked).
func (s *Service) CheckDelegation(ctx context.Context, actor apiv1.Actor, id string) (apiv1.DNSDelegation, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.DNSDelegation{}, err
	}
	var state0 *state
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		state0, err = s.readState(r, id)
		return err
	}); err != nil {
		return apiv1.DNSDelegation{}, err
	}
	if !state0.hosted() {
		return apiv1.DNSDelegation{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is kept at a DNS provider; its delegation is the provider's", state0.dom.Name)
	}
	check := s.check(ctx, state0)
	err = st.Update(ctx, func(tx *store.Tx) error {
		if _, err := loadDomain(&tx.ReadTx, id); err != nil {
			return err // deleted meanwhile
		}
		if _, err := tx.Exec(`INSERT INTO dns_delegation_checks (domain_id, state, result, checked_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (domain_id) DO UPDATE SET state = excluded.state, result = excluded.result, checked_at = excluded.checked_at`,
			id, string(check.State), string(mustJSON(check)), store.Nanos(check.CheckedAt)); err != nil {
			return err
		}
		_, err := tx.Append(dnsEvent(apiv1.AuditDNSDelegationCheck, actor, id, state0.dom.Revision, map[string]any{"domain_id": id,
			"domain": state0.dom.Name, "state": check.State, "missing": check.Missing, "extra": check.Extra, "ds_at_parent": check.DSAtParent}))
		return err
	})
	if err != nil {
		return apiv1.DNSDelegation{}, err
	}
	s.mu.Lock()
	s.nextCheck[id] = check.CheckedAt.Add(s.opts.CheckEvery)
	s.mu.Unlock()
	return registrar(state0, &check), nil
}

// check asks the parent zone and every nameserver (outbound only).
func (s *Service) check(ctx context.Context, st *state) apiv1.DNSDelegationCheck {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res := s.opts.Resolver
	out := apiv1.DNSDelegationCheck{CheckedAt: s.now(), ParentNS: []string{}, Servers: []apiv1.DNSServerCheck{}}
	fail := func(format string, a ...any) apiv1.DNSDelegationCheck {
		out.State, out.Message = apiv1.DelegationError, fmt.Sprintf(format, a...)
		return out
	}
	zone, parents, err := res.parent(ctx, st.dom.Name)
	if err != nil {
		return fail("%v", err)
	}
	glue := map[string][]string{}
	answered := false
	for _, p := range parents[:min(len(parents), 4)] {
		m, err := res.query(ctx, p, st.dom.Name, dnsmessage.TypeNS)
		if err != nil {
			continue
		}
		if rcodeErr(m) != nil {
			continue
		}
		answered = true
		for _, rr := range append(m.Answers, m.Authorities...) {
			if ns, ok := rr.Body.(*dnsmessage.NSResource); ok && rrName(rr.Header.Name) == st.dom.Name {
				if n := rrName(ns.NS); !slices.Contains(out.ParentNS, n) {
					out.ParentNS = append(out.ParentNS, n)
				}
			}
		}
		for _, rr := range m.Additionals {
			name := rrName(rr.Header.Name)
			switch b := rr.Body.(type) {
			case *dnsmessage.AResource:
				glue[name] = appendUnique(glue[name], net.IP(b.A[:]).String())
			case *dnsmessage.AAAAResource:
				glue[name] = appendUnique(glue[name], net.IP(b.AAAA[:]).String())
			}
		}
		if dm, err := res.query(ctx, p, st.dom.Name, typeDS); err == nil {
			for _, rr := range dm.Answers {
				if rr.Header.Type == typeDS {
					out.DSAtParent = true
				}
			}
		}
		if len(out.ParentNS) > 0 {
			break
		}
	}
	if !answered {
		return fail("the nameservers of the parent zone %s did not answer", zone)
	}
	slices.Sort(out.ParentNS)
	expected := nsNames(st.ts)
	addrsOf := map[string][]string{}
	for _, t := range st.ts {
		if t.name != "" {
			addrsOf[t.name] = append(append([]string{}, t.v4...), t.v6...)
		}
	}
	for _, n := range expected {
		if !slices.Contains(out.ParentNS, n) {
			out.Missing = append(out.Missing, n)
		}
	}
	for _, n := range out.ParentNS {
		if !slices.Contains(expected, n) {
			out.Extra = append(out.Extra, n)
		}
	}
	out.GlueOK = true
	for _, n := range expected {
		rel, in := apiv1.RelativeName(n, st.dom.Name)
		if !in || rel == apiv1.ApexName || !slices.Contains(out.ParentNS, n) {
			continue
		}
		g := glue[n]
		if len(g) == 0 {
			out.GlueOK = false
			continue
		}
		for _, a := range g {
			if !slices.Contains(addrsOf[n], a) {
				out.GlueOK = false
			}
		}
	}
	// Every listed and every assigned nameserver, at its addresses.
	names := slices.Clone(expected)
	for _, n := range out.ParentNS {
		names = appendUnique(names, n)
	}
	lame, stale := false, false
	for _, n := range names {
		addrs := addrsOf[n]
		if len(addrs) == 0 {
			addrs = glue[n]
		}
		if len(addrs) == 0 {
			hs, err := res.lookupHost(ctx, n)
			if err != nil {
				out.Servers = append(out.Servers, apiv1.DNSServerCheck{Name: n, Error: "no address: " + err.Error()})
				if slices.Contains(expected, n) {
					lame = true
				}
				continue
			}
			addrs = hs
		}
		for _, a := range addrs[:min(len(addrs), 2)] {
			sc := apiv1.DNSServerCheck{Name: n, Address: a}
			m, err := res.query(ctx, net.JoinHostPort(a, res.port()), st.dom.Name, dnsmessage.TypeSOA)
			switch {
			case err != nil:
				sc.Error = err.Error()
			case rcodeErr(m) != nil:
				sc.Error = rcodeErr(m).Error()
			default:
				sc.Authoritative = m.Header.Authoritative
				for _, rr := range m.Answers {
					if soa, ok := rr.Body.(*dnsmessage.SOAResource); ok {
						sc.Serial = soa.Serial
					}
				}
				if !sc.Authoritative {
					sc.Error = "not authoritative for the domain"
				}
			}
			if slices.Contains(expected, n) {
				if !sc.Authoritative {
					lame = true
				} else if serialLess(sc.Serial, st.dom.Serial) {
					stale = true
				}
			}
			out.Servers = append(out.Servers, sc)
		}
	}
	listed := 0
	for _, n := range expected {
		if slices.Contains(out.ParentNS, n) {
			listed++
		}
	}
	switch {
	case len(expected) == 0:
		out.State, out.Message = apiv1.DelegationNotDelegated, "the domain has no nameserver with a public name yet"
	case listed == 0:
		out.State, out.Message = apiv1.DelegationNotDelegated, fmt.Sprintf("the parent zone %s lists other nameservers (%s)", zone, strings.Join(out.ParentNS, ", "))
	case len(out.Missing) > 0 || len(out.Extra) > 0:
		out.State, out.Message = apiv1.DelegationMismatch, "the parent zone lists other or only some of the domain's nameservers"
	case !out.GlueOK:
		out.State, out.Message = apiv1.DelegationMismatch, "the parent zone's glue addresses are missing or not the servers' current addresses"
	case lame:
		out.State, out.Message = apiv1.DelegationLame, "some nameservers do not answer authoritatively"
	case stale:
		out.State, out.Message = apiv1.DelegationStaleSerial, "some nameservers answer an older serial"
	default:
		out.State = apiv1.DelegationOK
	}
	if out.DSAtParent {
		out.Message = strings.TrimSpace(out.Message + " The parent has DS records: remove them, Eridian does not sign.")
	}
	return out
}

func appendUnique(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

// dsAtParent asks the parent zone whether it has DS records for name.
func (s *Service) dsAtParent(ctx context.Context, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, parents, err := s.opts.Resolver.parent(ctx, name)
	if err != nil {
		return false, err
	}
	for _, p := range parents[:min(len(parents), 3)] {
		m, err := s.opts.Resolver.query(ctx, p, name, typeDS)
		if err != nil {
			continue
		}
		for _, rr := range m.Answers {
			if rr.Header.Type == typeDS {
				return true, nil
			}
		}
		return false, nil
	}
	return false, fmt.Errorf("the parent zone did not answer")
}

// runDueChecks runs the delegation checks that are due: every CheckEvery,
// and CheckAfter after a nameserver change.
func (s *Service) runDueChecks(ctx context.Context) {
	st, err := s.store()
	if err != nil {
		return
	}
	var due []string
	now := s.now()
	_ = st.View(ctx, func(r *store.ReadTx) error {
		ds, err := liveDomains(r)
		if err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, d := range ds {
			if d.Backend != apiv1.DNSBackendEridian || len(d.NameserverNodeIDs) == 0 {
				continue
			}
			next, ok := s.nextCheck[d.ID]
			if !ok {
				var at int64
				if r.QueryRow(`SELECT checked_at FROM dns_delegation_checks WHERE domain_id = ?`, d.ID).Scan(&at) == nil {
					next = store.FromNanos(at).Add(s.opts.CheckEvery)
				} else {
					next = now.Add(s.opts.CheckAfter) // first check soon after start
				}
				s.nextCheck[d.ID] = next
			}
			if !now.Before(next) {
				due = append(due, d.ID)
				s.nextCheck[d.ID] = now.Add(s.opts.CheckEvery)
			}
		}
		return nil
	})
	for _, id := range due {
		if _, err := s.CheckDelegation(ctx, apiv1.Actor{Kind: apiv1.ActorSystem, ID: "dns"}, id); err != nil && ctx.Err() == nil {
			s.log.Warn("delegation check failed", "domain", id, "err", err)
		}
	}
}

package dnshost

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// maxMoveSets bounds the sets one move check compares.
const maxMoveSets = 500

// MoveCheck compares, per record set, what the domain's current
// nameservers (those the parent lists now) answer with what the assigned
// Eridian nameservers answer, before the registrar is switched. names are
// extra relative names to compare. Outbound queries only.
func (s *Service) MoveCheck(ctx context.Context, id string, names []string) (apiv1.DNSMoveCheck, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.DNSMoveCheck{}, err
	}
	var state0 *state
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		state0, err = s.readState(r, id)
		return err
	}); err != nil {
		return apiv1.DNSMoveCheck{}, err
	}
	if !state0.hosted() {
		return apiv1.DNSMoveCheck{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is kept at a DNS provider; the move check compares a hosted domain", state0.dom.Name)
	}
	out := apiv1.DNSMoveCheck{Schema: apiv1.SchemaDNSMoveCheck, DomainID: id, Domain: state0.dom.Name, CheckedAt: s.now(), CurrentNS: []string{}, Records: []apiv1.DNSMoveRecord{}}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	res := s.opts.Resolver
	// The current provider: the nameservers the parent lists now.
	_, parents, err := res.parent(ctx, state0.dom.Name)
	if err != nil {
		return out, apiv1.Wrap(apiv1.CodeUnavailable, err, "the parent zone could not be found")
	}
	glue := map[string][]string{}
	for _, p := range parents[:min(len(parents), 4)] {
		m, err := res.query(ctx, p, state0.dom.Name, dnsmessage.TypeNS)
		if err != nil || rcodeErr(m) != nil {
			continue
		}
		for _, rr := range append(m.Answers, m.Authorities...) {
			if ns, ok := rr.Body.(*dnsmessage.NSResource); ok && rrName(rr.Header.Name) == state0.dom.Name {
				out.CurrentNS = appendUnique(out.CurrentNS, rrName(ns.NS))
			}
		}
		for _, rr := range m.Additionals {
			switch b := rr.Body.(type) {
			case *dnsmessage.AResource:
				glue[rrName(rr.Header.Name)] = appendUnique(glue[rrName(rr.Header.Name)], net.IP(b.A[:]).String())
			case *dnsmessage.AAAAResource:
				glue[rrName(rr.Header.Name)] = appendUnique(glue[rrName(rr.Header.Name)], net.IP(b.AAAA[:]).String())
			}
		}
		if len(out.CurrentNS) > 0 {
			break
		}
	}
	if len(out.CurrentNS) == 0 {
		return out, apiv1.NewError(apiv1.CodeUnavailable, "the parent zone lists no nameservers for the domain (or did not answer)")
	}
	ours := nsNames(state0.ts)
	if slices.Equal(sortedCopy(out.CurrentNS), sortedCopy(ours)) {
		out.Message = "the parent already delegates to the Eridian nameservers"
	}
	current := s.firstAddr(ctx, out.CurrentNS, glue, nil)
	var eridian string
	for _, t := range assigned(state0.ts) {
		if a := append(append([]string{}, t.v4...), t.v6...); len(a) > 0 {
			eridian, out.EridianNS = net.JoinHostPort(a[0], res.port()), t.name
			break
		}
	}
	if current == "" || eridian == "" {
		return out, apiv1.NewError(apiv1.CodeFailedPrecondition, "no address to ask: the current nameservers or the assigned Eridian nameservers have none")
	}
	// Names and types to compare: the domain's sets, the extra names, and
	// the apex.
	type key struct {
		name string
		typ  apiv1.RecordType
	}
	var keys []key
	seen := map[key]bool{}
	add := func(n string, t apiv1.RecordType) {
		k := key{n, t}
		if !seen[k] && len(keys) < maxMoveSets {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, rs := range state0.cur {
		add(rs.Name, rs.Type)
	}
	extra := append([]string{apiv1.ApexName}, names...)
	for _, n := range extra {
		rel, err := apiv1.NormalizeRecordName(n, state0.dom.Name)
		if err != nil {
			continue
		}
		for _, t := range []apiv1.RecordType{apiv1.RecordA, apiv1.RecordAAAA, apiv1.RecordMX, apiv1.RecordTXT, apiv1.RecordCAA} {
			add(rel, t)
		}
	}
	for _, k := range keys {
		qt, ok := wireType(k.typ)
		if !ok {
			continue
		}
		fq := apiv1.AbsoluteName(k.name, state0.dom.Name)
		cur, cerr := answerValues(ctx, res, current, fq, qt, k.typ)
		eri, eerr := answerValues(ctx, res, eridian, fq, qt, k.typ)
		rec := apiv1.DNSMoveRecord{Name: k.name, Type: k.typ, Current: cur, Eridian: eri}
		switch {
		case cerr != nil || eerr != nil:
			rec.State = apiv1.MoveError
			rec.Error = strings.TrimSpace(fmt.Sprintf("%v %v", errOrEmpty(cerr), errOrEmpty(eerr)))
		case len(cur) == 0 && len(eri) == 0:
			continue // neither has it
		case slices.Equal(cur, eri):
			rec.State = apiv1.MoveSame
		case len(eri) == 0:
			rec.State = apiv1.MoveOnlyCurrent
		case len(cur) == 0:
			rec.State = apiv1.MoveOnlyEridian
		default:
			rec.State = apiv1.MoveDifferent
		}
		if rec.State == apiv1.MoveSame {
			out.Same++
		} else {
			out.Differing++
		}
		out.Records = append(out.Records, rec)
	}
	out.Ready = out.Differing == 0
	// DS records at the parent block the move: Eridian does not sign, so
	// validating resolvers would fail the domain after the switch.
	if ds, err := s.dsAtParent(ctx, state0.dom.Name); err == nil && ds {
		out.Ready = false
		out.Message = strings.TrimSpace(out.Message + " The parent zone has DS records: remove them at the registrar first (Eridian does not sign).")
	}
	return out, nil
}

func errOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func sortedCopy(s []string) []string {
	c := slices.Clone(s)
	slices.Sort(c)
	return c
}

// firstAddr is a host:port of the first named server with an address.
func (s *Service) firstAddr(ctx context.Context, names []string, glue map[string][]string, own map[string][]string) string {
	for _, n := range names {
		addrs := append(own[n], glue[n]...)
		if len(addrs) == 0 {
			addrs, _ = s.opts.Resolver.lookupHost(ctx, n)
		}
		if len(addrs) > 0 {
			return net.JoinHostPort(addrs[0], s.opts.Resolver.port())
		}
	}
	return ""
}

func wireType(t apiv1.RecordType) (dnsmessage.Type, bool) {
	switch t {
	case apiv1.RecordA, apiv1.RecordALIAS:
		return dnsmessage.TypeA, true
	case apiv1.RecordAAAA:
		return dnsmessage.TypeAAAA, true
	case apiv1.RecordCNAME:
		return dnsmessage.TypeCNAME, true
	case apiv1.RecordMX:
		return dnsmessage.TypeMX, true
	case apiv1.RecordTXT:
		return dnsmessage.TypeTXT, true
	case apiv1.RecordNS:
		return dnsmessage.TypeNS, true
	case apiv1.RecordSRV:
		return dnsmessage.TypeSRV, true
	case apiv1.RecordCAA:
		return dnsmessage.Type(257), true
	}
	return 0, false
}

// answerValues asks server for fq/qt and returns the canonical values of
// the answer records of that name (sorted; NXDOMAIN and NODATA: none).
func answerValues(ctx context.Context, res *Resolver, server, fq string, qt dnsmessage.Type, t apiv1.RecordType) ([]string, error) {
	m, err := res.query(ctx, server, fq, qt)
	if err != nil {
		return nil, err
	}
	if err := rcodeErr(m); err != nil {
		return nil, err
	}
	return messageValues(m, fq, qt, t), nil
}

// messageValues are the canonical values of m's answer records of fq/qt
// (sorted, unique).
func messageValues(m *dnsmessage.Message, fq string, qt dnsmessage.Type, t apiv1.RecordType) []string {
	var out []string
	for _, rr := range m.Answers {
		if rrName(rr.Header.Name) != fq || rr.Header.Type != qt {
			continue
		}
		v := ""
		switch b := rr.Body.(type) {
		case *dnsmessage.AResource:
			v = netip.AddrFrom4(b.A).String()
		case *dnsmessage.AAAAResource:
			v = netip.AddrFrom16(b.AAAA).String()
		case *dnsmessage.CNAMEResource:
			v = rrName(b.CNAME)
		case *dnsmessage.NSResource:
			v = rrName(b.NS)
		case *dnsmessage.MXResource:
			v = fmt.Sprintf("%d %s", b.Pref, rrNameOrRoot(b.MX))
		case *dnsmessage.SRVResource:
			v = fmt.Sprintf("%d %d %d %s", b.Priority, b.Weight, b.Port, rrNameOrRoot(b.Target))
		case *dnsmessage.TXTResource:
			v = strings.Join(b.TXT, "")
		case *dnsmessage.UnknownResource:
			if len(b.Data) >= 2 && int(b.Data[1])+2 <= len(b.Data) { // CAA: flags, tag length, tag, value
				v = fmt.Sprintf("%d %s %q", b.Data[0], string(b.Data[2:2+b.Data[1]]), string(b.Data[2+b.Data[1]:]))
			}
		}
		if v == "" {
			continue
		}
		if c, err := apiv1.NormalizeRecordValue(t, v); err == nil {
			v = c
		}
		out = appendUnique(out, v)
	}
	slices.Sort(out)
	return out
}

func rrNameOrRoot(n dnsmessage.Name) string {
	if n.String() == "." {
		return "."
	}
	return rrName(n)
}

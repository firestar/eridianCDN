package dnshost

import (
	"context"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	apiv1 "eridian/api/v1"
)

// DefaultResolver makes the Resolver of a Service created without one.
// Fixtures that run the controller in-process (tools/routefixture
// -nameservers) replace it before the controller starts, so checks reach
// nameservers listening on unprivileged ports; production never changes it.
var DefaultResolver = func() *Resolver { return &Resolver{} }

// maxAnswerServers bounds the addresses one answer check asks.
const maxAnswerServers = 26

// Answers asks the domain's nameservers what they answer now for one name
// and type (card D6, api/v1/dns_answers.go): the assigned Eridian
// nameservers of a hosted domain at each public address, or the
// nameservers the parent zone lists for a provider domain. Outbound
// queries only, without recursion.
func (s *Service) Answers(ctx context.Context, id, name string, typ apiv1.RecordType) (apiv1.DNSAnswerCheck, error) {
	if !typ.Valid() {
		return apiv1.DNSAnswerCheck{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown record type %q", typ).WithField("type")
	}
	st, err := s.view(ctx, id)
	if err != nil {
		return apiv1.DNSAnswerCheck{}, err
	}
	rel, err := apiv1.NormalizeRecordName(name, st.dom.Name)
	if err != nil {
		return apiv1.DNSAnswerCheck{}, err.(*apiv1.Error).WithField("name")
	}
	out := apiv1.DNSAnswerCheck{Schema: apiv1.SchemaDNSAnswerCheck, DomainID: id, Domain: st.dom.Name, Name: rel, Type: typ,
		CheckedAt: s.now(), Servers: []apiv1.DNSServerAnswer{}}
	sets := st.cur
	if st.hosted() {
		sets = append(slices.Clone(sets), systemSets(st.dom, st.ts)...)
	}
	var saved *apiv1.DNSRecordSet
	for i := range sets {
		if sets[i].Name == rel && sets[i].Type == typ {
			saved = &sets[i]
			break
		}
	}
	comparable := typ != apiv1.RecordALIAS
	if saved != nil {
		out.Expected = slices.Clone(saved.Values)
		if saved.Proxied != nil && *saved.Proxied {
			comparable = false // the provider answers its own proxy addresses
		}
	}
	qt, ok := wireType(typ)
	if !ok {
		return out, apiv1.Errorf(apiv1.CodeInvalidArgument, "type %s cannot be asked", typ).WithField("type")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res := s.opts.Resolver
	// The servers to ask.
	var ask []apiv1.DNSServerAnswer
	if st.hosted() {
		if len(assigned(st.ts)) == 0 {
			out.Message = "no nameservers are assigned to this domain"
			return out, nil
		}
		for _, t := range assigned(st.ts) {
			base := apiv1.DNSServerAnswer{Name: t.name, NodeID: t.nodeID, NodeName: t.nodeName}
			addrs := append(append([]string{}, t.v4...), t.v6...)
			if t.name == "" {
				base.State, base.Error = apiv1.AnswerUnreachable, "the server has no public name"
				out.Servers = append(out.Servers, base)
				continue
			}
			if len(addrs) == 0 {
				base.State, base.Error = apiv1.AnswerUnreachable, "the server has no public address"
				out.Servers = append(out.Servers, base)
				continue
			}
			for _, a := range addrs {
				b := base
				b.Address = a
				ask = append(ask, b)
			}
		}
	} else {
		_, parents, err := res.parent(ctx, st.dom.Name)
		if err != nil {
			out.Message = "the parent zone could not be found: " + err.Error()
			return out, nil
		}
		var names []string
		glue := map[string][]string{}
		for _, p := range parents[:min(len(parents), 4)] {
			m, err := res.query(ctx, p, st.dom.Name, dnsmessage.TypeNS)
			if err != nil || rcodeErr(m) != nil {
				continue
			}
			for _, rr := range append(m.Answers, m.Authorities...) {
				if ns, ok := rr.Body.(*dnsmessage.NSResource); ok && rrName(rr.Header.Name) == st.dom.Name {
					names = appendUnique(names, rrName(ns.NS))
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
			if len(names) > 0 {
				break
			}
		}
		if len(names) == 0 {
			out.Message = "the parent zone lists no nameservers for the domain (or did not answer)"
			return out, nil
		}
		for _, n := range names {
			addrs := glue[n]
			if len(addrs) == 0 {
				addrs, _ = res.lookupHost(ctx, n)
			}
			if len(addrs) == 0 {
				out.Servers = append(out.Servers, apiv1.DNSServerAnswer{Name: n, State: apiv1.AnswerUnreachable, Error: "its address could not be found"})
				continue
			}
			ask = append(ask, apiv1.DNSServerAnswer{Name: n, Address: addrs[0]})
		}
	}
	if len(ask) > maxAnswerServers {
		ask = ask[:maxAnswerServers]
	}
	fq := apiv1.AbsoluteName(rel, st.dom.Name)
	var wg sync.WaitGroup
	for i := range ask {
		wg.Add(1)
		go func(a *apiv1.DNSServerAnswer) {
			defer wg.Done()
			start := time.Now()
			m, err := res.query(ctx, net.JoinHostPort(a.Address, res.port()), fq, qt)
			a.Millis = int(time.Since(start).Milliseconds())
			if err != nil {
				a.State, a.Error = apiv1.AnswerUnreachable, err.Error()
				return
			}
			if err := rcodeErr(m); err != nil {
				a.State, a.Error = apiv1.AnswerRefused, err.Error()
				return
			}
			a.Values = messageValues(m, fq, qt, typ)
			a.State = compareAnswer(m.Header.Authoritative, comparable, out.Expected, a.Values)
		}(&ask[i])
	}
	wg.Wait()
	out.Servers = append(out.Servers, ask...)
	slices.SortStableFunc(out.Servers, func(a, b apiv1.DNSServerAnswer) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// compareAnswer is the state of an answer with values got against the
// saved values want.
func compareAnswer(authoritative, comparable bool, want, got []string) apiv1.DNSAnswerState {
	switch {
	case !authoritative:
		return apiv1.AnswerNotAuthoritative
	case len(got) == 0 && len(want) == 0:
		return apiv1.AnswerAbsent
	case len(got) == 0:
		return apiv1.AnswerMissing
	case !comparable:
		return apiv1.AnswerAnswered
	case slices.Equal(got, want):
		return apiv1.AnswerMatch
	}
	return apiv1.AnswerDifferent
}

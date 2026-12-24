package nameserver

import (
	"net"
	"net/netip"
	"strings"

	"github.com/miekg/dns"
)

// maxCNAMEHops bounds the CNAME chain followed inside served domains.
const maxCNAMEHops = 8

// table is the set of domains the server answers for. A new table replaces
// the old one atomically; tables are never modified once published.
type table struct {
	zones map[string]*entry // by lowercase fqdn of the domain
}

// entry is one delivered domain: its content (nil while none is loaded:
// SERVFAIL) and whether it expired (SERVFAIL).
type entry struct {
	z       *zone
	expired bool
}

func (e *entry) serving() bool { return e != nil && e.z != nil && !e.expired }

// find returns the delivered domain holding lname (lowercase fqdn): the
// longest one, so a hosted child domain wins over its parent.
func (t *table) find(lname string) *entry {
	if t == nil || len(t.zones) == 0 {
		return nil
	}
	for _, i := range dns.Split(lname) {
		if e := t.zones[lname[i:]]; e != nil {
			return e
		}
	}
	return nil
}

type lookupKind int

const (
	kindNX lookupKind = iota
	kindNode
	kindReferral
)

// lookup finds lname (lowercase fqdn inside z) in z: the node itself, the
// wildcard that covers it (RFC 4592), the delegation above it, or nothing.
func (z *zone) lookup(lname string, qtype uint16) (lookupKind, *node) {
	if lname == z.fqdn {
		return kindNode, z.nodes[z.fqdn]
	}
	rel := lname[:len(lname)-len(z.fqdn)]
	idx := dns.Split(rel)
	closest := z.fqdn
	for i := len(idx) - 1; i >= 0; i-- {
		name := lname[idx[i]:]
		n := z.nodes[name]
		if n == nil {
			if w := z.nodes["*."+closest]; w != nil {
				return kindNode, w
			}
			return kindNX, nil
		}
		// DS at a cut belongs to the parent side (this zone).
		if n.cut && (i != 0 || qtype != dns.TypeDS) {
			return kindReferral, n
		}
		closest = name
	}
	return kindNode, z.nodes[lname]
}

// glue returns the in-domain addresses of NS targets (also below cuts).
func (z *zone) glue(ns []dns.RR) []dns.RR {
	var out []dns.RR
	for _, rr := range ns {
		r, ok := rr.(*dns.NS)
		if !ok {
			continue
		}
		t := strings.ToLower(r.Ns)
		if !dns.IsSubDomain(z.fqdn, t) {
			continue
		}
		if n := z.nodes[t]; n != nil {
			out = append(out, n.get(dns.TypeA)...)
			out = append(out, n.get(dns.TypeAAAA)...)
		}
	}
	return out
}

// aliasLookup returns the addresses (of qtype A or AAAA) an ALIAS target
// has; ok false: unknown (SERVFAIL).
type aliasLookup func(target string, qtype uint16, ttl uint32) (addrs []netip.Addr, ok bool)

// answer fills resp (already a reply to the query) for qname/qtype from t.
// qname keeps the query's letter case; matching is case-insensitive.
func (t *table) answer(resp *dns.Msg, qname string, qtype uint16, alias aliasLookup) {
	owner := qname
	lname := strings.ToLower(qname)
	e := t.find(lname)
	if e == nil {
		resp.Rcode = dns.RcodeRefused
		return
	}
	if !e.serving() {
		resp.Rcode = dns.RcodeServerFailure
		return
	}
	resp.Authoritative = true
	z := e.z
	for hop := 0; ; hop++ {
		kind, n := z.lookup(lname, qtype)
		switch kind {
		case kindNX:
			resp.Rcode = dns.RcodeNameError
			resp.Ns = append(resp.Ns, z.negSOA)
			return
		case kindReferral:
			if len(resp.Answer) == 0 {
				resp.Authoritative = false
			}
			ns := n.get(dns.TypeNS)
			resp.Ns = append(resp.Ns, ns...)
			resp.Extra = append(resp.Extra, z.glue(ns)...)
			return
		}
		if c := n.get(dns.TypeCNAME); c != nil && qtype != dns.TypeCNAME {
			resp.Answer = append(resp.Answer, withName(c, owner)...)
			if qtype == dns.TypeANY {
				return // RFC 8482: the CNAME alone
			}
			target := c[0].(*dns.CNAME).Target
			if hop+1 >= maxCNAMEHops {
				return
			}
			te := t.find(strings.ToLower(target))
			if !te.serving() {
				return // outside: the resolver follows it
			}
			z, owner, lname = te.z, target, strings.ToLower(target)
			continue
		}
		if qtype == dns.TypeANY {
			if len(n.sets) == 0 {
				resp.Ns = append(resp.Ns, z.negSOA)
				return
			}
			// RFC 8482: one synthesized HINFO instead of everything.
			resp.Answer = append(resp.Answer, &dns.HINFO{Hdr: dns.RR_Header{Name: owner, Rrtype: dns.TypeHINFO,
				Class: dns.ClassINET, Ttl: ApexTTL}, Cpu: "RFC8482"})
			return
		}
		rrs := n.get(qtype)
		if rrs == nil && z.alias != "" && (qtype == dns.TypeA || qtype == dns.TypeAAAA) && n == z.nodes[z.fqdn] {
			if alias == nil {
				resp.Ns = append(resp.Ns, z.negSOA)
				return
			}
			addrs, ok := alias(z.alias, qtype, z.aliasTTL)
			if !ok {
				resp.Rcode = dns.RcodeServerFailure
				resp.Authoritative = false
				resp.Answer, resp.Ns, resp.Extra = nil, nil, nil
				return
			}
			rrs = addressRRs(owner, qtype, z.aliasTTL, addrs)
		}
		if len(rrs) == 0 {
			resp.Ns = append(resp.Ns, z.negSOA)
			return
		}
		resp.Answer = append(resp.Answer, withName(rrs, owner)...)
		if qtype == dns.TypeNS {
			resp.Extra = append(resp.Extra, z.glue(rrs)...)
		}
		return
	}
}

func addressRRs(owner string, qtype uint16, ttl uint32, addrs []netip.Addr) []dns.RR {
	out := make([]dns.RR, 0, len(addrs))
	for _, a := range addrs {
		h := dns.RR_Header{Name: owner, Rrtype: qtype, Class: dns.ClassINET, Ttl: ttl}
		switch {
		case qtype == dns.TypeA && a.Is4():
			out = append(out, &dns.A{Hdr: h, A: net.IP(a.AsSlice())})
		case qtype == dns.TypeAAAA && a.Is6() && !a.Is4In6():
			out = append(out, &dns.AAAA{Hdr: h, AAAA: net.IP(a.AsSlice())})
		}
	}
	return out
}

// localAddresses answers an ALIAS target from served domains: handled is
// false when the target is in none of them.
func (t *table) localAddresses(target string, qtype uint16) (addrs []netip.Addr, handled, ok bool) {
	e := t.find(strings.ToLower(target))
	if e == nil {
		return nil, false, false
	}
	m := new(dns.Msg)
	t.answer(m, target, qtype, nil) // no ALIAS inside ALIAS: no loops
	switch m.Rcode {
	case dns.RcodeSuccess, dns.RcodeNameError:
	default:
		return nil, true, false
	}
	for _, rr := range m.Answer {
		switch r := rr.(type) {
		case *dns.A:
			if a, ok := netip.AddrFromSlice(r.A.To4()); ok && qtype == dns.TypeA {
				addrs = append(addrs, a)
			}
		case *dns.AAAA:
			if a, ok := netip.AddrFromSlice(r.AAAA.To16()); ok && qtype == dns.TypeAAAA {
				addrs = append(addrs, a)
			}
		}
	}
	return addrs, true, true
}

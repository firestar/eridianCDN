package nameserver

import (
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
)

// ApexTTL is the TTL of the apex SOA and NS records (the NameserverZone
// carries no TTL for them).
const ApexTTL = 3600

// zone is one domain compiled for answering. It is never modified after
// compile, so queries read it without locks.
type zone struct {
	id     string
	name   string // lowercase, no trailing dot
	fqdn   string // lowercase with trailing dot (node keys use this form)
	serial uint32
	sum    string
	size   int64
	// negSOA is the apex SOA with TTL min(ApexTTL, negative_ttl), as put
	// in the authority section of negative answers.
	negSOA *dns.SOA
	expire time.Duration
	nodes  map[string]*node
	// alias is the apex ALIAS target (fqdn, "" none) and its TTL.
	alias    string
	aliasTTL uint32
}

// node is one owner name: its record sets; none for an empty non-terminal.
type node struct {
	sets []rrset
	// cut: an NS set below the apex (a delegation).
	cut bool
}

type rrset struct {
	t   uint16
	rrs []dns.RR
}

func (n *node) get(t uint16) []dns.RR {
	for _, s := range n.sets {
		if s.t == t {
			return s.rrs
		}
	}
	return nil
}

func (n *node) add(t uint16, rrs []dns.RR) {
	n.sets = append(n.sets, rrset{t: t, rrs: rrs})
}

// wireType maps a record type to its DNS type code (ALIAS: none).
func wireType(t apiv1.RecordType) uint16 {
	switch t {
	case apiv1.RecordA:
		return dns.TypeA
	case apiv1.RecordAAAA:
		return dns.TypeAAAA
	case apiv1.RecordCNAME:
		return dns.TypeCNAME
	case apiv1.RecordMX:
		return dns.TypeMX
	case apiv1.RecordTXT:
		return dns.TypeTXT
	case apiv1.RecordNS:
		return dns.TypeNS
	case apiv1.RecordSRV:
		return dns.TypeSRV
	case apiv1.RecordCAA:
		return dns.TypeCAA
	}
	return 0
}

func absTarget(t string) string {
	if t == "." {
		return "."
	}
	return t + "."
}

// txtEscape writes s in the escaped form miekg/dns packs TXT strings from
// (backslash is its escape character); the wire bytes stay s.
func txtEscape(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	return strings.ReplaceAll(s, `\`, `\\`)
}

// makeRR builds one record of type t from a parsed value.
func makeRR(owner string, t apiv1.RecordType, ttl uint32, d apiv1.RecordData) (dns.RR, error) {
	h := dns.RR_Header{Name: owner, Rrtype: wireType(t), Class: dns.ClassINET, Ttl: ttl}
	switch t {
	case apiv1.RecordA:
		return &dns.A{Hdr: h, A: net.IP(d.Addr.AsSlice())}, nil
	case apiv1.RecordAAAA:
		return &dns.AAAA{Hdr: h, AAAA: net.IP(d.Addr.AsSlice())}, nil
	case apiv1.RecordCNAME:
		return &dns.CNAME{Hdr: h, Target: absTarget(d.Target)}, nil
	case apiv1.RecordNS:
		return &dns.NS{Hdr: h, Ns: absTarget(d.Target)}, nil
	case apiv1.RecordMX:
		return &dns.MX{Hdr: h, Preference: d.Pref, Mx: absTarget(d.Target)}, nil
	case apiv1.RecordSRV:
		return &dns.SRV{Hdr: h, Priority: d.Priority, Weight: d.Weight, Port: d.Port, Target: absTarget(d.Target)}, nil
	case apiv1.RecordTXT:
		chunks := apiv1.TXTChunks(d.Text)
		for i, c := range chunks {
			chunks[i] = txtEscape(c)
		}
		return &dns.TXT{Hdr: h, Txt: chunks}, nil
	case apiv1.RecordCAA:
		return &dns.CAA{Hdr: h, Flag: d.CAAFlags, Tag: d.CAATag, Value: d.CAAValue}, nil
	}
	return nil, fmt.Errorf("record type %s cannot be served", t)
}

// compile turns a validated NameserverZone into its answering form.
func compile(z *apiv1.NameserverZone, sum string, size int64) (*zone, error) {
	name := strings.ToLower(z.Name)
	c := &zone{id: z.DomainID, name: name, fqdn: name + ".", serial: z.Serial, sum: sum, size: size,
		expire: time.Duration(z.SOA.Expire) * time.Second, nodes: map[string]*node{}}
	ensure := func(owner string) *node {
		n := c.nodes[owner]
		if n == nil {
			n = &node{}
			c.nodes[owner] = n
			// Empty non-terminals up to the apex make NODATA and
			// NXDOMAIN tell apart correctly (RFC 8020).
			for p := owner; p != c.fqdn; {
				i := strings.IndexByte(p, '.')
				if i < 0 || i+1 >= len(p) {
					break
				}
				p = p[i+1:]
				if _, ok := c.nodes[p]; ok {
					break
				}
				c.nodes[p] = &node{}
			}
		}
		return n
	}
	apex := ensure(c.fqdn)
	soa := &dns.SOA{Hdr: dns.RR_Header{Name: c.fqdn, Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: ApexTTL},
		Ns: absTarget(z.SOA.PrimaryNS), Mbox: z.SOA.RName() + ".", Serial: z.Serial,
		Refresh: uint32(z.SOA.Refresh), Retry: uint32(z.SOA.Retry), Expire: uint32(z.SOA.Expire), Minttl: uint32(z.SOA.NegativeTTL)}
	if _, ok := dns.IsDomainName(soa.Mbox); !ok {
		return nil, fmt.Errorf("soa contact %q is not a valid mailbox name", z.SOA.Contact)
	}
	apex.add(dns.TypeSOA, []dns.RR{soa})
	neg := *soa
	neg.Hdr.Ttl = min(uint32(ApexTTL), uint32(z.SOA.NegativeTTL))
	c.negSOA = &neg
	var nsRRs []dns.RR
	for _, n := range z.Nameservers {
		nsRRs = append(nsRRs, &dns.NS{Hdr: dns.RR_Header{Name: c.fqdn, Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: ApexTTL}, Ns: absTarget(n)})
	}
	apex.add(dns.TypeNS, nsRRs)
	for _, rs := range z.RecordSets {
		owner := strings.ToLower(apiv1.AbsoluteName(rs.Name, z.Name)) + "."
		ttl := uint32(rs.TTL)
		if rs.Type == apiv1.RecordALIAS {
			if owner != c.fqdn || len(rs.Values) != 1 {
				return nil, fmt.Errorf("ALIAS only at the apex with one value")
			}
			d, err := apiv1.ParseRecordValue(rs.Type, rs.Values[0])
			if err != nil {
				return nil, err
			}
			c.alias, c.aliasTTL = absTarget(d.Target), ttl
			continue
		}
		wt := wireType(rs.Type)
		if wt == 0 {
			return nil, fmt.Errorf("record type %s cannot be served", rs.Type)
		}
		n := ensure(owner)
		if n.get(wt) != nil {
			return nil, fmt.Errorf("two %s sets at %s", rs.Type, owner)
		}
		rrs := make([]dns.RR, 0, len(rs.Values))
		for _, v := range rs.Values {
			d, err := apiv1.ParseRecordValue(rs.Type, v)
			if err != nil {
				return nil, err
			}
			rr, err := makeRR(owner, rs.Type, ttl, d)
			if err != nil {
				return nil, err
			}
			rrs = append(rrs, rr)
		}
		n.add(wt, rrs)
		if wt == dns.TypeNS && owner != c.fqdn {
			n.cut = true
		}
	}
	// Every record must pack: a set that cannot would fail whole answers.
	for owner, n := range c.nodes {
		for _, s := range n.sets {
			m := &dns.Msg{Answer: s.rrs}
			if _, err := m.Pack(); err != nil {
				return nil, fmt.Errorf("records at %s do not encode: %w", owner, err)
			}
		}
	}
	return c, nil
}

// withName returns rrs with owner name, copying only when it differs
// (wildcard synthesis and the query's letter case).
func withName(rrs []dns.RR, name string) []dns.RR {
	if len(rrs) == 0 || rrs[0].Header().Name == name {
		return rrs
	}
	out := make([]dns.RR, len(rrs))
	for i, rr := range rrs {
		c := dns.Copy(rr)
		c.Header().Name = name
		out[i] = c
	}
	return out
}

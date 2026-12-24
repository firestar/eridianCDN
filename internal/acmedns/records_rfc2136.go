package acmedns

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	apiv1 "eridian/api/v1"
)

// RFC 2136 record editing (contract 10.1/10.2): the zone is listed by a
// zone transfer (AXFR over TCP, signed with the TSIG key); a primary that
// refuses it gives failed_precondition and sets are then read one by one
// with plain queries. A write is one signed update: a prerequisite on the
// set as read (RFC 2136 2.4.2 exact RRset, or 2.4.3 RRset does not
// exist), delete the RRset, add the new records. The server refuses it
// (NXRRSET/YXRRSET) when the set changed in between.
//
// The answers of the zone transfer are not TSIG-verified (like the update
// replies of DNS-01): the key protects what is written, not what is read.

const typeAXFR dnsmessage.Type = 252

var typeCodes = map[string]dnsmessage.Type{"A": 1, "NS": 2, "CNAME": 5, "SOA": 6, "PTR": 12, "HINFO": 13, "MX": 15, "TXT": 16,
	"AAAA": 28, "LOC": 29, "SRV": 33, "NAPTR": 35, "DS": 43, "SSHFP": 44, "RRSIG": 46, "NSEC": 47, "DNSKEY": 48, "NSEC3": 50,
	"NSEC3PARAM": 51, "TLSA": 52, "SVCB": 64, "HTTPS": 65, "SPF": 99, "URI": 256, "CAA": 257}

// TypeName is the mnemonic of DNS type t ("TYPE<n>" when unknown).
func TypeName(t dnsmessage.Type) string {
	for n, c := range typeCodes {
		if c == t {
			return n
		}
	}
	return "TYPE" + strconv.Itoa(int(t))
}

// TypeCode is the DNS type of mnemonic name.
func TypeCode(name string) (dnsmessage.Type, bool) {
	name = strings.ToUpper(name)
	if t, ok := typeCodes[name]; ok {
		return t, true
	}
	if n, ok := strings.CutPrefix(name, "TYPE"); ok {
		if v, err := strconv.ParseUint(n, 10, 16); err == nil {
			return dnsmessage.Type(v), true
		}
	}
	return 0, false
}

func wireName(n string) (dnsmessage.Name, error) {
	if n == "." || n == "" {
		return dnsmessage.NewName(".")
	}
	return dnsmessage.NewName(fqdn(n))
}

func nameStr(n dnsmessage.Name) string {
	s := n.String()
	if s == "." {
		return "."
	}
	return strings.ToLower(strings.TrimSuffix(s, "."))
}

// AppendRecord adds one record of type typ with presentation value
// (canonical form; SOA "mname rname serial refresh retry expire minimum";
// RFC 3597 "\# <len> <hex>" for other types) to b's current section.
func AppendRecord(b *dnsmessage.Builder, h dnsmessage.ResourceHeader, typ, value string) error {
	return appendRR(b, h, typ, value, nil)
}

func appendRR(b *dnsmessage.Builder, h dnsmessage.ResourceHeader, typ, value string, txt []string) error {
	t, ok := TypeCode(typ)
	if !ok {
		return fmt.Errorf("unknown record type %q", typ)
	}
	h.Type = t
	if rt := apiv1.RecordType(typ); editableType(typ) {
		d, err := apiv1.ParseRecordValue(rt, value)
		if err != nil {
			return err
		}
		switch rt {
		case apiv1.RecordA:
			return b.AResource(h, dnsmessage.AResource{A: d.Addr.As4()})
		case apiv1.RecordAAAA:
			return b.AAAAResource(h, dnsmessage.AAAAResource{AAAA: d.Addr.As16()})
		case apiv1.RecordCNAME, apiv1.RecordNS:
			n, err := wireName(d.Target)
			if err != nil {
				return err
			}
			if rt == apiv1.RecordNS {
				return b.NSResource(h, dnsmessage.NSResource{NS: n})
			}
			return b.CNAMEResource(h, dnsmessage.CNAMEResource{CNAME: n})
		case apiv1.RecordMX:
			n, err := wireName(d.Target)
			if err != nil {
				return err
			}
			return b.MXResource(h, dnsmessage.MXResource{Pref: d.Pref, MX: n})
		case apiv1.RecordSRV:
			n, err := wireName(d.Target)
			if err != nil {
				return err
			}
			return b.SRVResource(h, dnsmessage.SRVResource{Priority: d.Priority, Weight: d.Weight, Port: d.Port, Target: n})
		case apiv1.RecordTXT:
			if txt == nil {
				txt = apiv1.TXTChunks(d.Text)
			}
			return b.TXTResource(h, dnsmessage.TXTResource{TXT: txt})
		case apiv1.RecordCAA:
			data := []byte{d.CAAFlags, byte(len(d.CAATag))}
			data = append(append(data, d.CAATag...), d.CAAValue...)
			return b.UnknownResource(h, dnsmessage.UnknownResource{Type: t, Data: data})
		}
	}
	f := strings.Fields(value)
	switch {
	case t == dnsmessage.TypeSOA && len(f) == 7:
		ns, err1 := wireName(f[0])
		mb, err2 := wireName(f[1])
		var nums [5]uint32
		for i := range nums {
			v, err := strconv.ParseUint(f[2+i], 10, 32)
			if err != nil {
				return fmt.Errorf("bad SOA %q", value)
			}
			nums[i] = uint32(v)
		}
		if err := errors.Join(err1, err2); err != nil {
			return err
		}
		return b.SOAResource(h, dnsmessage.SOAResource{NS: ns, MBox: mb, Serial: nums[0], Refresh: nums[1], Retry: nums[2], Expire: nums[3], MinTTL: nums[4]})
	case t == dnsmessage.TypePTR && len(f) == 1:
		n, err := wireName(f[0])
		if err != nil {
			return err
		}
		return b.PTRResource(h, dnsmessage.PTRResource{PTR: n})
	case len(f) >= 2 && f[0] == `\#`:
		data, err := hex.DecodeString(strings.Join(f[2:], ""))
		if err != nil {
			return fmt.Errorf("bad RFC 3597 data %q", value)
		}
		return b.UnknownResource(h, dnsmessage.UnknownResource{Type: t, Data: data})
	}
	return fmt.Errorf("cannot encode %s %q", typ, value)
}

// ParseRecord reads the record with header h at p's position: its type
// mnemonic and presentation value (CAA canonical, others RFC 3597).
func ParseRecord(p *dnsmessage.Parser, h dnsmessage.ResourceHeader) (string, string, error) {
	t, v, _, err := parseRR(p, h)
	return t, v, err
}

func parseRR(p *dnsmessage.Parser, h dnsmessage.ResourceHeader) (string, string, []string, error) {
	typ := TypeName(h.Type)
	var v string
	var txt []string
	switch h.Type {
	case dnsmessage.TypeA:
		r, err := p.AResource()
		if err != nil {
			return typ, "", nil, err
		}
		v = netip.AddrFrom4(r.A).String()
	case dnsmessage.TypeAAAA:
		r, err := p.AAAAResource()
		if err != nil {
			return typ, "", nil, err
		}
		v = netip.AddrFrom16(r.AAAA).String()
	case dnsmessage.TypeCNAME:
		r, err := p.CNAMEResource()
		if err != nil {
			return typ, "", nil, err
		}
		v = nameStr(r.CNAME)
	case dnsmessage.TypeNS:
		r, err := p.NSResource()
		if err != nil {
			return typ, "", nil, err
		}
		v = nameStr(r.NS)
	case dnsmessage.TypePTR:
		r, err := p.PTRResource()
		if err != nil {
			return typ, "", nil, err
		}
		v = nameStr(r.PTR)
	case dnsmessage.TypeMX:
		r, err := p.MXResource()
		if err != nil {
			return typ, "", nil, err
		}
		v = fmt.Sprintf("%d %s", r.Pref, nameStr(r.MX))
	case dnsmessage.TypeSRV:
		r, err := p.SRVResource()
		if err != nil {
			return typ, "", nil, err
		}
		v = fmt.Sprintf("%d %d %d %s", r.Priority, r.Weight, r.Port, nameStr(r.Target))
	case dnsmessage.TypeTXT:
		r, err := p.TXTResource()
		if err != nil {
			return typ, "", nil, err
		}
		txt, v = r.TXT, strings.Join(r.TXT, "")
	case dnsmessage.TypeSOA:
		r, err := p.SOAResource()
		if err != nil {
			return typ, "", nil, err
		}
		v = fmt.Sprintf("%s %s %d %d %d %d %d", nameStr(r.NS), nameStr(r.MBox), r.Serial, r.Refresh, r.Retry, r.Expire, r.MinTTL)
	default:
		r, err := p.UnknownResource()
		if err != nil {
			return typ, "", nil, err
		}
		if h.Type == 257 && len(r.Data) >= 2 && len(r.Data) >= 2+int(r.Data[1]) {
			tag := string(r.Data[2 : 2+int(r.Data[1])])
			v = fmt.Sprintf("%d %s %q", r.Data[0], tag, string(r.Data[2+int(r.Data[1]):]))
		} else {
			v = fmt.Sprintf(`\# %d %s`, len(r.Data), hex.EncodeToString(r.Data))
		}
	}
	return typ, v, txt, nil
}

// rr is one record read from the primary.
type rr struct {
	name, typ string
	ttl       int
	value     string
	txt       []string
}

func rrGroup(rrs []rr) []provSet {
	by := map[string][]rr{}
	var keys []string
	for _, r := range rrs {
		k := r.typ + " " + r.name
		if _, ok := by[k]; !ok {
			keys = append(keys, k)
		}
		by[k] = append(by[k], r)
	}
	slices.Sort(keys)
	out := make([]provSet, 0, len(keys))
	for _, k := range keys {
		rs := by[k]
		slices.SortFunc(rs, func(a, b rr) int { return strings.Compare(a.value, b.value) })
		rs = slices.CompactFunc(rs, func(a, b rr) bool { return a.value == b.value })
		ps := provSet{Name: rs[0].name, Type: rs[0].typ, TTL: rs[0].ttl, native: rs}
		var vals []string
		for _, r := range rs {
			ps.TTL = min(ps.TTL, r.ttl)
			vals = append(vals, r.value)
		}
		ps.Values = vals
		ps.fp = fingerprint("rfc2136", ps.TTL, vals)
		ps.settle("the primary nameserver")
		out = append(out, ps)
	}
	return out
}

// errPrereq: an update prerequisite failed (NXRRSET, YXRRSET).
var errPrereq = errors.New("the record set changed on the server since it was read (update prerequisite failed)")

func (r *rfc2136) listSets(ctx context.Context, z zoneRef, l *lister) ([]provSet, error) {
	rrs, err := r.axfr(ctx, z.Name, l)
	if err != nil {
		return nil, err
	}
	return rrGroup(rrs), nil
}

// axfr transfers zone from the primary. The answer must carry valid TSIG
// signatures for the key (RFC 8945 5.3.1: first and last message signed,
// at most 99 unsigned in a row); error answers carry no records and are
// reported without it.
func (r *rfc2136) axfr(ctx context.Context, zone string, l *lister) ([]rr, error) {
	n, err := wireName(zone)
	if err != nil {
		return nil, err
	}
	id := uint16(rand.Uint32())
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id})
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{Name: n, Type: typeAXFR, Class: dnsmessage.ClassINET})
	msg, err := b.Finish()
	if err != nil {
		return nil, err
	}
	msg, reqMAC, err := signTSIGMAC(msg, r.keyName, r.alg, r.secret, r.env.now())
	if err != nil {
		return nil, err
	}
	sig := newTSIGStream(r.keyName, r.alg, r.secret, reqMAC, r.env.now())
	conn, err := r.env.dial(ctx, "tcp", r.server)
	if err != nil {
		return nil, fmt.Errorf("rfc2136: zone transfer from %s: %w", r.server, err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(DefaultListTimeout))
	}
	if _, err := conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(msg))), msg...)); err != nil {
		return nil, fmt.Errorf("rfc2136: zone transfer from %s: %w", r.server, err)
	}
	var out []rr
	soas := 0
	for first := true; ; first = false {
		var lb [2]byte
		if _, err := io.ReadFull(conn, lb[:]); err != nil {
			return nil, fmt.Errorf("rfc2136: zone transfer from %s ended early: %w", r.server, err)
		}
		resp := make([]byte, binary.BigEndian.Uint16(lb[:]))
		if _, err := io.ReadFull(conn, resp); err != nil {
			return nil, fmt.Errorf("rfc2136: zone transfer from %s ended early: %w", r.server, err)
		}
		var p dnsmessage.Parser
		h, err := p.Start(resp)
		if err != nil || h.ID != id {
			return nil, fmt.Errorf("rfc2136: zone transfer from %s: malformed reply", r.server)
		}
		if h.RCode != dnsmessage.RCodeSuccess {
			// NOTAUTH is a rejected TSIG key, not a refused transfer: it
			// is reported as such (rcodeError) and never falls back.
			if first && (h.RCode == dnsmessage.RCodeRefused || h.RCode == dnsmessage.RCodeNotImplemented) {
				return nil, fmt.Errorf("%w: %s answered %s to the zone transfer of %s; allow transfers (AXFR) for TSIG key %s to list the zone. "+
					"Records can still be read and changed by name", errTransferRefused, r.server, rcodeName(h.RCode), zone, strings.TrimSuffix(r.keyName, "."))
			}
			return nil, fmt.Errorf("rfc2136: zone transfer from %s: %w", r.server, rcodeError(h.RCode))
		}
		if err := sig.add(resp); err != nil {
			return nil, fmt.Errorf("rfc2136: zone transfer from %s: %w", r.server, err)
		}
		if err := p.SkipAllQuestions(); err != nil {
			return nil, err
		}
		count := 0
		for {
			ah, err := p.AnswerHeader()
			if err == dnsmessage.ErrSectionDone {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("rfc2136: zone transfer from %s: %w", r.server, err)
			}
			typ, v, txt, err := parseRR(&p, ah)
			if err != nil {
				return nil, fmt.Errorf("rfc2136: zone transfer from %s: %w", r.server, err)
			}
			if ah.Type == dnsmessage.TypeSOA {
				if soas++; soas == 2 {
					if err := sig.done(); err != nil {
						return nil, fmt.Errorf("rfc2136: zone transfer from %s: %w", r.server, err)
					}
					if err := l.add(count); err != nil {
						return nil, err
					}
					return out, nil
				}
			}
			count++
			out = append(out, rr{name: nameStr(ah.Name), typ: typ, ttl: int(ah.TTL), value: v, txt: txt})
		}
		if first && soas == 0 {
			return nil, fmt.Errorf("rfc2136: zone transfer from %s did not start with the SOA", r.server)
		}
		if err := l.add(count); err != nil {
			return nil, err
		}
	}
}

func rcodeName(rc dnsmessage.RCode) string {
	switch rc {
	case dnsmessage.RCodeRefused:
		return "REFUSED"
	case dnsmessage.RCodeNotImplemented:
		return "NOTIMP"
	case 9:
		return "NOTAUTH"
	}
	return rc.String()
}

func (r *rfc2136) readSet(ctx context.Context, z zoneRef, name, typ string) (*provSet, error) {
	t, ok := TypeCode(typ)
	if !ok {
		return nil, fmt.Errorf("unknown record type %q", typ)
	}
	n, err := wireName(name)
	if err != nil {
		return nil, err
	}
	id := uint16(rand.Uint32())
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id})
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{Name: n, Type: t, Class: dnsmessage.ClassINET})
	msg, err := b.Finish()
	if err != nil {
		return nil, err
	}
	resp, err := exchangeTCP(ctx, r.env.dial, r.server, msg)
	if err != nil {
		return nil, fmt.Errorf("rfc2136: query %s: %w", r.server, err)
	}
	var p dnsmessage.Parser
	h, err := p.Start(resp)
	if err != nil || h.ID != id {
		return nil, fmt.Errorf("rfc2136: %s: malformed reply", r.server)
	}
	if h.RCode == dnsmessage.RCodeNameError {
		return nil, nil
	}
	if h.RCode != dnsmessage.RCodeSuccess {
		return nil, fmt.Errorf("rfc2136: %s answered %s", r.server, rcodeName(h.RCode))
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil, err
	}
	var rrs []rr
	for {
		ah, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err != nil {
			return nil, err
		}
		if ah.Type != t || nameStr(ah.Name) != norm(name) {
			if err := p.SkipAnswer(); err != nil {
				return nil, err
			}
			continue
		}
		typ, v, txt, err := parseRR(&p, ah)
		if err != nil {
			return nil, err
		}
		rrs = append(rrs, rr{name: nameStr(ah.Name), typ: typ, ttl: int(ah.TTL), value: v, txt: txt})
	}
	if len(rrs) == 0 {
		return nil, nil
	}
	return &rrGroup(rrs)[0], nil
}

func (r *rfc2136) ttlFor(ttl int, _ bool) (int, string) {
	if ttl == 0 {
		return apiv1.DefaultDomainTTL, fmt.Sprintf("dynamic updates have no automatic TTL; %d seconds is used", apiv1.DefaultDomainTTL)
	}
	return ttl, ""
}

func (r *rfc2136) writeSet(ctx context.Context, z zoneRef, cur, want *provSet) error {
	set := want
	if set == nil {
		set = cur
	}
	if set == nil {
		return nil
	}
	t, ok := TypeCode(set.Type)
	if !ok {
		return fmt.Errorf("unknown record type %q", set.Type)
	}
	zn, err := wireName(z.Name)
	if err != nil {
		return err
	}
	n, err := wireName(set.Name)
	if err != nil {
		return err
	}
	id := uint16(rand.Uint32())
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, OpCode: opUpdate})
	_ = b.StartQuestions()
	if err := b.Question(dnsmessage.Question{Name: zn, Type: dnsmessage.TypeSOA, Class: dnsmessage.ClassINET}); err != nil {
		return err
	}
	// Prerequisites.
	if err := b.StartAnswers(); err != nil {
		return err
	}
	if cur == nil {
		if err := b.UnknownResource(dnsmessage.ResourceHeader{Name: n, Class: classNone}, dnsmessage.UnknownResource{Type: t}); err != nil {
			return err
		}
	} else {
		olds, _ := cur.native.([]rr)
		for _, o := range olds {
			if err := appendRR(&b, dnsmessage.ResourceHeader{Name: n, Class: dnsmessage.ClassINET}, o.typ, o.value, o.txt); err != nil {
				return fmt.Errorf("rfc2136: %w", err)
			}
		}
	}
	// Updates.
	if err := b.StartAuthorities(); err != nil {
		return err
	}
	if err := b.UnknownResource(dnsmessage.ResourceHeader{Name: n, Class: classANY}, dnsmessage.UnknownResource{Type: t}); err != nil {
		return err
	}
	if want != nil {
		for _, v := range want.Values {
			if err := appendRR(&b, dnsmessage.ResourceHeader{Name: n, Class: dnsmessage.ClassINET, TTL: uint32(want.TTL)}, want.Type, v, nil); err != nil {
				return fmt.Errorf("rfc2136: %w", err)
			}
		}
	}
	msg, err := b.Finish()
	if err != nil {
		return err
	}
	if err := sendSigned(ctx, r.env.dial, r.server, r.keyName, r.alg, r.secret, id, msg, r.env.now()); err != nil {
		if errors.Is(err, errPrereq) {
			return apiv1.NewError(apiv1.CodeRevisionMismatch, "the record set changed on "+r.server+" since it was read; read the records again")
		}
		return fmt.Errorf("rfc2136: %w", err)
	}
	return nil
}

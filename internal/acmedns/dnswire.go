package acmedns

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// DNS wire helpers: TXT queries for the propagation check and RFC 2136
// updates signed with TSIG (RFC 8945). Only what DNS-01 needs.

// Classes and types not in dnsmessage.
const (
	classNone dnsmessage.Class = 254
	classANY  dnsmessage.Class = 255
	typeTSIG  dnsmessage.Type  = 250
	opUpdate                   = 5
	tsigFudge                  = 300
)

// fqdn returns name with exactly one trailing dot, lowercased.
func fqdn(name string) string { return strings.ToLower(strings.TrimSuffix(name, ".")) + "." }

// NameWire encodes name in uncompressed wire form (lowercase).
func NameWire(name string) []byte {
	var b []byte
	for _, l := range strings.Split(strings.TrimSuffix(strings.ToLower(name), "."), ".") {
		if l == "" {
			continue
		}
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	return append(b, 0)
}

// TSIGHash returns the hash of a TSIG algorithm name.
func TSIGHash(alg string) (func() hash.Hash, error) {
	switch strings.TrimSuffix(strings.ToLower(alg), ".") {
	case "hmac-sha256":
		return sha256.New, nil
	case "hmac-sha512":
		return sha512.New, nil
	case "hmac-sha384":
		return sha512.New384, nil
	case "hmac-sha1":
		return sha1.New, nil
	}
	return nil, fmt.Errorf("unsupported TSIG algorithm %q", alg)
}

// TSIGVariables are the TSIG fields covered by the MAC.
type TSIGVariables struct {
	KeyName, Algorithm string
	TimeSigned         uint64
	Fudge              uint16
	Error              uint16
	Other              []byte
}

// TSIGMAC computes the MAC of msg (without the TSIG record) and v.
func TSIGMAC(secret, msg []byte, v TSIGVariables) ([]byte, error) {
	h, err := TSIGHash(v.Algorithm)
	if err != nil {
		return nil, err
	}
	m := hmac.New(h, secret)
	m.Write(msg)
	m.Write(NameWire(v.KeyName))
	m.Write([]byte{0, byte(classANY), 0, 0, 0, 0}) // class ANY, TTL 0
	m.Write(NameWire(v.Algorithm))
	var t [6]byte
	t[0], t[1] = byte(v.TimeSigned>>40), byte(v.TimeSigned>>32)
	binary.BigEndian.PutUint32(t[2:], uint32(v.TimeSigned))
	m.Write(t[:])
	m.Write(binary.BigEndian.AppendUint16(nil, v.Fudge))
	m.Write(binary.BigEndian.AppendUint16(nil, v.Error))
	m.Write(binary.BigEndian.AppendUint16(nil, uint16(len(v.Other))))
	m.Write(v.Other)
	return m.Sum(nil), nil
}

// signTSIG appends a TSIG record to msg (ARCOUNT incremented).
func signTSIG(msg []byte, keyName, alg string, secret []byte, now time.Time) ([]byte, error) {
	out, _, err := signTSIGMAC(msg, keyName, alg, secret, now)
	return out, err
}

// signTSIGMAC is signTSIG that also returns the request MAC (the reply's
// MAC covers it, RFC 8945 5.3).
func signTSIGMAC(msg []byte, keyName, alg string, secret []byte, now time.Time) ([]byte, []byte, error) {
	v := TSIGVariables{KeyName: keyName, Algorithm: fqdn(alg), TimeSigned: uint64(now.Unix()), Fudge: tsigFudge}
	mac, err := TSIGMAC(secret, msg, v)
	if err != nil {
		return nil, nil, err
	}
	id := binary.BigEndian.Uint16(msg[0:2])
	var rd []byte
	rd = append(rd, NameWire(v.Algorithm)...)
	rd = append(rd, byte(v.TimeSigned>>40), byte(v.TimeSigned>>32))
	rd = binary.BigEndian.AppendUint32(rd, uint32(v.TimeSigned))
	rd = binary.BigEndian.AppendUint16(rd, v.Fudge)
	rd = binary.BigEndian.AppendUint16(rd, uint16(len(mac)))
	rd = append(rd, mac...)
	rd = binary.BigEndian.AppendUint16(rd, id)
	rd = binary.BigEndian.AppendUint16(rd, 0) // error
	rd = binary.BigEndian.AppendUint16(rd, 0) // other len
	out := append([]byte(nil), msg...)
	out = append(out, NameWire(keyName)...)
	out = binary.BigEndian.AppendUint16(out, uint16(typeTSIG))
	out = binary.BigEndian.AppendUint16(out, uint16(classANY))
	out = binary.BigEndian.AppendUint32(out, 0)
	out = binary.BigEndian.AppendUint16(out, uint16(len(rd)))
	out = append(out, rd...)
	binary.BigEndian.PutUint16(out[10:12], binary.BigEndian.Uint16(out[10:12])+1)
	return out, mac, nil
}

// TSIGTimersMAC computes the MAC of a later message of a multi-message
// answer (RFC 8945 5.3.1): data is the prior MAC (2-byte length and MAC)
// followed by the messages since it (without TSIG); only the timers are
// covered of the TSIG variables.
func TSIGTimersMAC(secret []byte, alg string, data []byte, timeSigned uint64, fudge uint16) ([]byte, error) {
	h, err := TSIGHash(alg)
	if err != nil {
		return nil, err
	}
	m := hmac.New(h, secret)
	m.Write(data)
	var t [6]byte
	t[0], t[1] = byte(timeSigned>>40), byte(timeSigned>>32)
	binary.BigEndian.PutUint32(t[2:], uint32(timeSigned))
	m.Write(t[:])
	m.Write(binary.BigEndian.AppendUint16(nil, fudge))
	return m.Sum(nil), nil
}

// TSIGRecord is the TSIG record ending a message (RFC 8945 4.2).
type TSIGRecord struct {
	KeyName, Algorithm string // lowercase, with trailing dot
	TimeSigned         uint64
	Fudge              uint16
	MAC                []byte
	OrigID             uint16
	Error              uint16
	Other              []byte
	// Stripped is the message as it was signed: without the TSIG
	// record, ARCOUNT one less, ID the original ID.
	Stripped []byte
}

// errTSIGFormat: a message whose TSIG record cannot be read.
var errTSIGFormat = fmt.Errorf("malformed TSIG record")

// readWireName reads the (possibly compressed) name at off of msg and
// returns it lowercase with a trailing dot, and the offset after it.
func readWireName(msg []byte, off int) (string, int, error) {
	var labels []string
	next, hops := -1, 0
	for {
		if off >= len(msg) {
			return "", 0, errTSIGFormat
		}
		l := int(msg[off])
		switch {
		case l == 0:
			if next < 0 {
				next = off + 1
			}
			return strings.ToLower(strings.Join(labels, ".")) + ".", next, nil
		case l&0xC0 == 0xC0:
			if off+1 >= len(msg) || hops > 64 {
				return "", 0, errTSIGFormat
			}
			if next < 0 {
				next = off + 2
			}
			off, hops = int(binary.BigEndian.Uint16(msg[off:])&0x3FFF), hops+1
		case l&0xC0 != 0:
			return "", 0, errTSIGFormat
		default:
			if off+1+l > len(msg) {
				return "", 0, errTSIGFormat
			}
			labels = append(labels, string(msg[off+1:off+1+l]))
			off += 1 + l
		}
	}
}

// ParseTSIG returns the TSIG record that ends msg (false: msg is not
// signed). A TSIG record anywhere but last is an error.
func ParseTSIG(msg []byte) (TSIGRecord, bool, error) {
	if len(msg) < 12 {
		return TSIGRecord{}, false, errTSIGFormat
	}
	qd := int(binary.BigEndian.Uint16(msg[4:]))
	rrs := int(binary.BigEndian.Uint16(msg[6:])) + int(binary.BigEndian.Uint16(msg[8:])) + int(binary.BigEndian.Uint16(msg[10:]))
	off := 12
	for range qd {
		_, n, err := readWireName(msg, off)
		if err != nil || n+4 > len(msg) {
			return TSIGRecord{}, false, errTSIGFormat
		}
		off = n + 4
	}
	for i := range rrs {
		start := off
		owner, n, err := readWireName(msg, off)
		if err != nil || n+10 > len(msg) {
			return TSIGRecord{}, false, errTSIGFormat
		}
		typ := dnsmessage.Type(binary.BigEndian.Uint16(msg[n:]))
		rdlen := int(binary.BigEndian.Uint16(msg[n+8:]))
		off = n + 10 + rdlen
		if off > len(msg) {
			return TSIGRecord{}, false, errTSIGFormat
		}
		if typ != typeTSIG {
			continue
		}
		if i != rrs-1 || binary.BigEndian.Uint16(msg[10:]) == 0 || off != len(msg) {
			return TSIGRecord{}, false, fmt.Errorf("%w: not the last record", errTSIGFormat)
		}
		t := TSIGRecord{KeyName: owner}
		rd := msg[n+10 : off]
		alg, a, err := readWireName(rd, 0)
		if err != nil || a+10 > len(rd) {
			return TSIGRecord{}, false, errTSIGFormat
		}
		t.Algorithm = alg
		t.TimeSigned = uint64(rd[a])<<40 | uint64(rd[a+1])<<32 | uint64(binary.BigEndian.Uint32(rd[a+2:]))
		t.Fudge = binary.BigEndian.Uint16(rd[a+6:])
		ml := int(binary.BigEndian.Uint16(rd[a+8:]))
		a += 10
		if a+ml+6 > len(rd) {
			return TSIGRecord{}, false, errTSIGFormat
		}
		t.MAC = rd[a : a+ml]
		a += ml
		t.OrigID = binary.BigEndian.Uint16(rd[a:])
		t.Error = binary.BigEndian.Uint16(rd[a+2:])
		ol := int(binary.BigEndian.Uint16(rd[a+4:]))
		if a+6+ol != len(rd) {
			return TSIGRecord{}, false, errTSIGFormat
		}
		t.Other = rd[a+6:]
		t.Stripped = append([]byte(nil), msg[:start]...)
		binary.BigEndian.PutUint16(t.Stripped[0:], t.OrigID)
		binary.BigEndian.PutUint16(t.Stripped[10:], binary.BigEndian.Uint16(t.Stripped[10:])-1)
		return t, true, nil
	}
	if off != len(msg) {
		return TSIGRecord{}, false, errTSIGFormat
	}
	return TSIGRecord{}, false, nil
}

// errTSIGVerify: a reply whose TSIG is missing or wrong.
var errTSIGVerify = fmt.Errorf("the reply failed TSIG verification")

// maxUnsignedTSIG is how many messages of a multi-message answer may go
// unsigned in a row (RFC 8945 5.3.1).
const maxUnsignedTSIG = 99

// tsigStream verifies the TSIG of the messages answering one signed
// request (RFC 8945 5.3, 5.3.1): the first must be signed (MAC over the
// request MAC, the message and all TSIG variables); later ones may go
// unsigned up to maxUnsignedTSIG in a row, each signed one covers the
// previous MAC, the messages since it and the timers; the last must be
// signed (done).
type tsigStream struct {
	keyName, alg string // fqdn, lowercase
	secret       []byte
	now          time.Time
	prior        []byte // request MAC, then the last verified MAC
	pending      []byte // unsigned messages since prior
	unsigned     int
	signed       bool
}

func newTSIGStream(keyName, alg string, secret, requestMAC []byte, now time.Time) *tsigStream {
	return &tsigStream{keyName: fqdn(keyName), alg: fqdn(alg), secret: secret, now: now, prior: requestMAC}
}

// add verifies the next message msg.
func (v *tsigStream) add(msg []byte) error {
	t, ok, err := ParseTSIG(msg)
	if err != nil {
		return fmt.Errorf("%w: %w", errTSIGVerify, err)
	}
	if !ok {
		if !v.signed {
			return fmt.Errorf("%w: the first message is not signed", errTSIGVerify)
		}
		if v.unsigned++; v.unsigned > maxUnsignedTSIG {
			return fmt.Errorf("%w: more than %d messages in a row are not signed", errTSIGVerify, maxUnsignedTSIG)
		}
		v.pending = append(v.pending, msg...)
		return nil
	}
	if t.KeyName != v.keyName || t.Algorithm != v.alg {
		return fmt.Errorf("%w: signed with key %s (%s), not %s (%s)", errTSIGVerify, t.KeyName, t.Algorithm, v.keyName, v.alg)
	}
	if t.Error != 0 {
		return fmt.Errorf("%w: the server reports TSIG error %d (16 BADSIG, 17 BADKEY, 18 BADTIME)", errTSIGVerify, t.Error)
	}
	data := binary.BigEndian.AppendUint16(nil, uint16(len(v.prior)))
	data = append(data, v.prior...)
	data = append(data, v.pending...)
	data = append(data, t.Stripped...)
	var want []byte
	if !v.signed {
		want, err = TSIGMAC(v.secret, data, TSIGVariables{KeyName: t.KeyName, Algorithm: t.Algorithm, TimeSigned: t.TimeSigned,
			Fudge: t.Fudge, Error: t.Error, Other: t.Other})
	} else {
		want, err = TSIGTimersMAC(v.secret, t.Algorithm, data, t.TimeSigned, t.Fudge)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errTSIGVerify, err)
	}
	if !hmac.Equal(want, t.MAC) {
		return fmt.Errorf("%w: wrong MAC (the reply was not signed with this key)", errTSIGVerify)
	}
	if d := v.now.Sub(time.Unix(int64(t.TimeSigned), 0)); d > time.Duration(t.Fudge)*time.Second || d < -time.Duration(t.Fudge)*time.Second {
		return fmt.Errorf("%w: signed at %s, outside %ds of now (clock skew)", errTSIGVerify, time.Unix(int64(t.TimeSigned), 0).UTC().Format(time.RFC3339), t.Fudge)
	}
	v.prior, v.pending, v.unsigned, v.signed = t.MAC, nil, 0, true
	return nil
}

// done checks that the answer ended with a signed message.
func (v *tsigStream) done() error {
	if !v.signed || v.unsigned > 0 {
		return fmt.Errorf("%w: the last message is not signed", errTSIGVerify)
	}
	return nil
}

// UpdateOp is one RFC 2136 change of a TXT record.
type UpdateOp struct {
	Delete bool // delete this value (class NONE) instead of adding it
	Name   string
	Value  string
	TTL    uint32
}

// buildUpdate builds an UPDATE message for zone.
func buildUpdate(id uint16, zone string, ops []UpdateOp) ([]byte, error) {
	zn, err := dnsmessage.NewName(fqdn(zone))
	if err != nil {
		return nil, err
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, OpCode: opUpdate})
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(dnsmessage.Question{Name: zn, Type: dnsmessage.TypeSOA, Class: dnsmessage.ClassINET}); err != nil {
		return nil, err
	}
	if err := b.StartAuthorities(); err != nil {
		return nil, err
	}
	for _, op := range ops {
		n, err := dnsmessage.NewName(fqdn(op.Name))
		if err != nil {
			return nil, err
		}
		h := dnsmessage.ResourceHeader{Name: n, Class: dnsmessage.ClassINET, TTL: op.TTL}
		if op.Delete {
			h.Class, h.TTL = classNone, 0
		}
		if err := b.TXTResource(h, dnsmessage.TXTResource{TXT: []string{op.Value}}); err != nil {
			return nil, err
		}
	}
	return b.Finish()
}

// addrType maps "A"/"AAAA" to the DNS type.
func addrType(typ string) (dnsmessage.Type, error) {
	switch typ {
	case "A":
		return dnsmessage.TypeA, nil
	case "AAAA":
		return dnsmessage.TypeAAAA, nil
	}
	return 0, fmt.Errorf("unsupported record type %q", typ)
}

// buildAddrUpdate builds an UPDATE message for zone that replaces name's
// typ RRset: delete the RRset (class ANY, RFC 2136 2.5.2), then add one
// record per value.
func buildAddrUpdate(id uint16, zone, name, typ string, values []string, ttl int) ([]byte, error) {
	t, err := addrType(typ)
	if err != nil {
		return nil, err
	}
	zn, err := dnsmessage.NewName(fqdn(zone))
	if err != nil {
		return nil, err
	}
	n, err := dnsmessage.NewName(fqdn(name))
	if err != nil {
		return nil, err
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, OpCode: opUpdate})
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(dnsmessage.Question{Name: zn, Type: dnsmessage.TypeSOA, Class: dnsmessage.ClassINET}); err != nil {
		return nil, err
	}
	if err := b.StartAuthorities(); err != nil {
		return nil, err
	}
	if err := b.UnknownResource(dnsmessage.ResourceHeader{Name: n, Type: t, Class: classANY}, dnsmessage.UnknownResource{Type: t}); err != nil {
		return nil, err
	}
	h := dnsmessage.ResourceHeader{Name: n, Class: dnsmessage.ClassINET, TTL: uint32(ttl)}
	for _, v := range values {
		ip, err := netip.ParseAddr(v)
		if err != nil {
			return nil, fmt.Errorf("%q is not an IP address", v)
		}
		switch {
		case t == dnsmessage.TypeA && ip.Is4():
			err = b.AResource(h, dnsmessage.AResource{A: ip.As4()})
		case t == dnsmessage.TypeAAAA && ip.Is6() && !ip.Is4In6():
			err = b.AAAAResource(h, dnsmessage.AAAAResource{AAAA: ip.As16()})
		default:
			err = fmt.Errorf("%s is not a %s value", v, typ)
		}
		if err != nil {
			return nil, err
		}
	}
	return b.Finish()
}

// queryAddr asks server over TCP for name's typ records ("A"/"AAAA").
// NXDOMAIN and no data return none.
func queryAddr(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), server, name, typ string) ([]string, error) {
	t, err := addrType(typ)
	if err != nil {
		return nil, err
	}
	n, err := dnsmessage.NewName(fqdn(name))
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
	resp, err := exchangeTCP(ctx, dial, server, msg)
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", server, err)
	}
	var p dnsmessage.Parser
	h, err := p.Start(resp)
	if err != nil || h.ID != id {
		return nil, fmt.Errorf("%s: malformed reply", server)
	}
	if h.RCode == dnsmessage.RCodeNameError {
		return nil, nil
	}
	if h.RCode != dnsmessage.RCodeSuccess {
		return nil, fmt.Errorf("%s answered %s", server, h.RCode)
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil, err
	}
	var out []string
	for {
		ah, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		switch {
		case ah.Type == dnsmessage.TypeA && t == dnsmessage.TypeA && strings.EqualFold(ah.Name.String(), fqdn(name)):
			r, err := p.AResource()
			if err != nil {
				return nil, err
			}
			out = append(out, netip.AddrFrom4(r.A).String())
		case ah.Type == dnsmessage.TypeAAAA && t == dnsmessage.TypeAAAA && strings.EqualFold(ah.Name.String(), fqdn(name)):
			r, err := p.AAAAResource()
			if err != nil {
				return nil, err
			}
			out = append(out, netip.AddrFrom16(r.AAAA).String())
		default:
			if err := p.SkipAnswer(); err != nil {
				return nil, err
			}
		}
	}
}

// exchangeTCP sends msg to server over TCP and returns the reply.
func exchangeTCP(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), server string, msg []byte) ([]byte, error) {
	conn, err := dial(ctx, "tcp", server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	}
	if _, err := conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(msg))), msg...)); err != nil {
		return nil, err
	}
	var l [2]byte
	if _, err := io.ReadFull(conn, l[:]); err != nil {
		return nil, err
	}
	out := make([]byte, binary.BigEndian.Uint16(l[:]))
	_, err = io.ReadFull(conn, out)
	return out, err
}

// rcodeErr is a DNS server's refusal (a response code, not a network
// failure).
type rcodeErr struct {
	rc  dnsmessage.RCode
	msg string
}

func (e *rcodeErr) Error() string { return e.msg }

// rcodeError describes a DNS response code.
func rcodeError(rc dnsmessage.RCode) error {
	switch rc {
	case dnsmessage.RCodeSuccess:
		return nil
	case 5:
		return &rcodeErr{rc, "REFUSED: the server does not accept updates from this key or for this zone"}
	case 9:
		return &rcodeErr{rc, "NOTAUTH: the TSIG signature was rejected (wrong key name, secret or algorithm, or clock skew)"}
	case 10:
		return &rcodeErr{rc, "NOTZONE: the name is outside the zone"}
	case 7, 8: // YXRRSET, NXRRSET
		return errPrereq
	}
	return &rcodeErr{rc, fmt.Sprintf("DNS error %s", rc)}
}

// sendUpdate signs and sends an update and checks the response code.
func sendUpdate(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), server, zone, keyName, alg string,
	secret []byte, ops []UpdateOp, now time.Time) error {
	id := uint16(rand.Uint32())
	msg, err := buildUpdate(id, zone, ops)
	if err != nil {
		return err
	}
	return sendSigned(ctx, dial, server, keyName, alg, secret, id, msg, now)
}

// sendSigned signs the update msg (message ID id), sends it and checks
// the response code.
func sendSigned(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), server, keyName, alg string,
	secret []byte, id uint16, msg []byte, now time.Time) error {
	msg, err := signTSIG(msg, keyName, alg, secret, now)
	if err != nil {
		return err
	}
	resp, err := exchangeTCP(ctx, dial, server, msg)
	if err != nil {
		return fmt.Errorf("update to %s: %w", server, err)
	}
	var p dnsmessage.Parser
	h, err := p.Start(resp)
	if err != nil {
		return fmt.Errorf("update to %s: malformed reply", server)
	}
	if h.ID != id {
		return fmt.Errorf("update to %s: reply for another message", server)
	}
	if err := rcodeError(h.RCode); err != nil {
		return fmt.Errorf("update to %s refused: %w", server, err)
	}
	return nil
}

// queryTXT asks server for the TXT records of name (UDP, TCP when
// truncated). NXDOMAIN and no data return none.
func queryTXT(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), server, name string) ([]string, error) {
	n, err := dnsmessage.NewName(fqdn(name))
	if err != nil {
		return nil, err
	}
	id := uint16(rand.Uint32())
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id})
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{Name: n, Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET})
	msg, err := b.Finish()
	if err != nil {
		return nil, err
	}
	resp, err := exchangeUDP(ctx, dial, server, msg)
	if err != nil {
		return nil, err
	}
	var p dnsmessage.Parser
	h, err := p.Start(resp)
	if err == nil && h.Truncated {
		if resp, err = exchangeTCP(ctx, dial, server, msg); err != nil {
			return nil, err
		}
		h, err = p.Start(resp)
	}
	if err != nil || h.ID != id {
		return nil, fmt.Errorf("%s: malformed reply", server)
	}
	if h.RCode == dnsmessage.RCodeNameError {
		return nil, nil
	}
	if h.RCode != dnsmessage.RCodeSuccess {
		return nil, fmt.Errorf("%s answered %s", server, h.RCode)
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil, err
	}
	var out []string
	for {
		ah, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if ah.Type != dnsmessage.TypeTXT || !strings.EqualFold(ah.Name.String(), fqdn(name)) {
			if err := p.SkipAnswer(); err != nil {
				return nil, err
			}
			continue
		}
		r, err := p.TXTResource()
		if err != nil {
			return nil, err
		}
		out = append(out, strings.Join(r.TXT, ""))
	}
}

func exchangeUDP(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), server string, msg []byte) ([]byte, error) {
	conn, err := dial(ctx, "udp", server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	dl := time.Now().Add(3 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	_ = conn.SetDeadline(dl)
	if _, err := conn.Write(msg); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

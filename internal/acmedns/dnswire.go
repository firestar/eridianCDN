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
	v := TSIGVariables{KeyName: keyName, Algorithm: fqdn(alg), TimeSigned: uint64(now.Unix()), Fudge: tsigFudge}
	mac, err := TSIGMAC(secret, msg, v)
	if err != nil {
		return nil, err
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
	return out, nil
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

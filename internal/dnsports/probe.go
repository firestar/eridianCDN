package dnsports

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// Answer is what one probe query got.
type Answer struct {
	// RCode is the response code (0 NOERROR, 2 SERVFAIL, 3 NXDOMAIN, 5
	// REFUSED ...). Any answer proves the port is reachable.
	RCode int
	// Authoritative is the AA bit.
	Authoritative bool
	// Serial is the SOA serial of an authoritative SOA answer (0: none).
	Serial uint32
}

// Query types and classes the probe uses.
const (
	typeSOA   = 6
	classINET = 1
)

// DefaultQueryTimeout bounds one probe query (contract 7.6: 3 s).
const DefaultQueryTimeout = 3 * time.Second

// Query asks addr (host:port) over network "udp" or "tcp" for the SOA of
// name (a domain the server should answer for; "." when it has none yet)
// without recursion. It returns an error only when no DNS answer came
// back: refused or failed answers are answers.
func Query(ctx context.Context, network, addr, name string, timeout time.Duration) (Answer, error) {
	if timeout <= 0 {
		timeout = DefaultQueryTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	q, id, err := buildQuery(name)
	if err != nil {
		return Answer{}, err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return Answer{}, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	var resp []byte
	switch network {
	case "tcp", "tcp4", "tcp6":
		msg := make([]byte, 2+len(q))
		binary.BigEndian.PutUint16(msg, uint16(len(q)))
		copy(msg[2:], q)
		if _, err := conn.Write(msg); err != nil {
			return Answer{}, err
		}
		var l [2]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return Answer{}, err
		}
		resp = make([]byte, binary.BigEndian.Uint16(l[:]))
		if _, err := io.ReadFull(conn, resp); err != nil {
			return Answer{}, err
		}
	default:
		if _, err := conn.Write(q); err != nil {
			return Answer{}, err
		}
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return Answer{}, err
			}
			if n >= 12 && binary.BigEndian.Uint16(buf) == id {
				resp = buf[:n]
				break
			}
		}
	}
	return parseAnswer(resp, id)
}

// buildQuery returns a SOA query for name with a random ID, RD clear.
func buildQuery(name string) ([]byte, uint16, error) {
	var idb [2]byte
	_, _ = rand.Read(idb[:])
	id := binary.BigEndian.Uint16(idb[:])
	msg := make([]byte, 12, 64)
	binary.BigEndian.PutUint16(msg[0:], id)
	binary.BigEndian.PutUint16(msg[4:], 1) // QDCOUNT
	name = strings.TrimSuffix(name, ".")
	if name != "" {
		for _, label := range strings.Split(name, ".") {
			if label == "" || len(label) > 63 {
				return nil, 0, fmt.Errorf("probe: bad name %q", name)
			}
			msg = append(msg, byte(len(label)))
			msg = append(msg, label...)
		}
	}
	msg = append(msg, 0, 0, typeSOA, 0, classINET)
	return msg, id, nil
}

var errMalformed = errors.New("malformed DNS answer")

// parseAnswer reads the header and, for an authoritative NOERROR answer,
// the serial of the first SOA record in the answer section.
func parseAnswer(b []byte, id uint16) (Answer, error) {
	if len(b) < 12 || binary.BigEndian.Uint16(b) != id || b[2]&0x80 == 0 {
		return Answer{}, errMalformed
	}
	a := Answer{RCode: int(b[3] & 0x0f), Authoritative: b[2]&0x04 != 0}
	qd, an := int(binary.BigEndian.Uint16(b[4:])), int(binary.BigEndian.Uint16(b[6:]))
	off := 12
	for range qd {
		var ok bool
		if off, ok = skipName(b, off); !ok || off+4 > len(b) {
			return a, nil
		}
		off += 4
	}
	for range an {
		var ok bool
		if off, ok = skipName(b, off); !ok || off+10 > len(b) {
			return a, nil
		}
		typ := binary.BigEndian.Uint16(b[off:])
		rdlen := int(binary.BigEndian.Uint16(b[off+8:]))
		off += 10
		if off+rdlen > len(b) {
			return a, nil
		}
		if typ == typeSOA {
			p, ok := skipName(b, off)
			if ok {
				p, ok = skipName(b, p)
			}
			if ok && p+4 <= off+rdlen {
				a.Serial = binary.BigEndian.Uint32(b[p:])
			}
			return a, nil
		}
		off += rdlen
	}
	return a, nil
}

// skipName returns the offset after the (possibly compressed) name at off.
func skipName(b []byte, off int) (int, bool) {
	for range 128 {
		if off >= len(b) {
			return 0, false
		}
		l := int(b[off])
		switch {
		case l == 0:
			return off + 1, true
		case l&0xc0 == 0xc0:
			if off+2 > len(b) {
				return 0, false
			}
			return off + 2, true
		case l&0xc0 != 0:
			return 0, false
		}
		off += 1 + l
	}
	return 0, false
}

// RCodeName names common response codes.
func RCodeName(rc int) string {
	switch rc {
	case 0:
		return "NOERROR"
	case 1:
		return "FORMERR"
	case 2:
		return "SERVFAIL"
	case 3:
		return "NXDOMAIN"
	case 4:
		return "NOTIMP"
	case 5:
		return "REFUSED"
	}
	return fmt.Sprintf("RCODE%d", rc)
}

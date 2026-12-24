package dnshost

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// typeDS is the DS record type (not named in dnsmessage).
const typeDS dnsmessage.Type = 43

// Resolver makes the controller's outbound DNS queries (never recursive
// on its own: every query has RD clear and goes to one named server).
// Tests replace Exchange, Parent and LookupHost; nothing here listens.
type Resolver struct {
	// Exchange sends msg to addr (host:port) over network "udp" or "tcp"
	// and returns the answer; nil: a real UDP/TCP exchange.
	Exchange func(ctx context.Context, network, addr string, msg []byte) ([]byte, error)
	// Parent finds the parent zone of name and its nameservers'
	// addresses (host:port); nil: the system resolver.
	Parent func(ctx context.Context, name string) (zone string, servers []string, err error)
	// LookupHost resolves a host name (nil: the system resolver).
	LookupHost func(ctx context.Context, host string) ([]string, error)
	// Port is the DNS port (default "53"); Timeout bounds one query
	// (default 3s).
	Port    string
	Timeout time.Duration
}

func (r *Resolver) port() string {
	if r.Port == "" {
		return "53"
	}
	return r.Port
}

func (r *Resolver) timeout() time.Duration {
	if r.Timeout <= 0 {
		return 3 * time.Second
	}
	return r.Timeout
}

func (r *Resolver) lookupHost(ctx context.Context, host string) ([]string, error) {
	if r.LookupHost != nil {
		return r.LookupHost(ctx, host)
	}
	return net.DefaultResolver.LookupHost(ctx, host)
}

// parent returns the parent zone and its servers of name.
func (r *Resolver) parent(ctx context.Context, name string) (string, []string, error) {
	if r.Parent != nil {
		return r.Parent(ctx, name)
	}
	labels := strings.Split(name, ".")
	for i := 1; i < len(labels); i++ {
		cand := strings.Join(labels[i:], ".")
		nss, err := net.DefaultResolver.LookupNS(ctx, cand)
		if err != nil || len(nss) == 0 {
			continue
		}
		var addrs []string
		for _, ns := range nss {
			hs, err := r.lookupHost(ctx, strings.TrimSuffix(ns.Host, "."))
			if err != nil {
				continue
			}
			for _, h := range hs {
				addrs = append(addrs, net.JoinHostPort(h, r.port()))
			}
			if len(addrs) >= 8 {
				break
			}
		}
		if len(addrs) > 0 {
			return cand, addrs, nil
		}
	}
	return "", nil, fmt.Errorf("no parent zone of %s found (the system resolver knows no NS records above it)", name)
}

// query asks server addr (host:port) for name/qtype without recursion; a
// truncated UDP answer is asked again over TCP.
func (r *Resolver) query(ctx context.Context, addr, name string, qtype dnsmessage.Type) (*dnsmessage.Message, error) {
	qn, err := dnsmessage.NewName(strings.TrimSuffix(name, ".") + ".")
	if err != nil {
		return nil, err
	}
	id := uint16(rand.Uint32())
	msg := dnsmessage.Message{Header: dnsmessage.Header{ID: id},
		Questions: []dnsmessage.Question{{Name: qn, Type: qtype, Class: dnsmessage.ClassINET}}}
	b, err := msg.Pack()
	if err != nil {
		return nil, err
	}
	for _, network := range []string{"udp", "tcp"} {
		qctx, cancel := context.WithTimeout(ctx, r.timeout())
		var raw []byte
		if r.Exchange != nil {
			raw, err = r.Exchange(qctx, network, addr, b)
		} else {
			raw, err = exchange(qctx, network, addr, b)
		}
		cancel()
		if err != nil {
			return nil, err
		}
		var ans dnsmessage.Message
		if err := ans.Unpack(raw); err != nil {
			return nil, fmt.Errorf("malformed answer from %s: %v", addr, err)
		}
		if ans.Header.ID != id || !ans.Header.Response {
			return nil, fmt.Errorf("answer from %s does not match the query", addr)
		}
		if ans.Header.Truncated && network == "udp" {
			continue
		}
		return &ans, nil
	}
	return nil, fmt.Errorf("truncated answer from %s", addr)
}

// exchange is a real DNS exchange over UDP or TCP (2-byte length framing).
func exchange(ctx context.Context, network, addr string, msg []byte) ([]byte, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if network == "udp" {
		if _, err := conn.Write(msg); err != nil {
			return nil, err
		}
		buf := make([]byte, 65535)
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		return buf[:n], nil
	}
	framed := make([]byte, 2+len(msg))
	binary.BigEndian.PutUint16(framed, uint16(len(msg)))
	copy(framed[2:], msg)
	if _, err := conn.Write(framed); err != nil {
		return nil, err
	}
	var l [2]byte
	if _, err := io.ReadFull(conn, l[:]); err != nil {
		return nil, err
	}
	out := make([]byte, binary.BigEndian.Uint16(l[:]))
	if _, err := io.ReadFull(conn, out); err != nil {
		return nil, err
	}
	return out, nil
}

// rrName is a resource's owner name without the trailing dot, lowercase.
func rrName(n dnsmessage.Name) string {
	return strings.ToLower(strings.TrimSuffix(n.String(), "."))
}

func rcodeErr(m *dnsmessage.Message) error {
	switch m.Header.RCode {
	case dnsmessage.RCodeSuccess, dnsmessage.RCodeNameError:
		return nil
	}
	return errors.New("answered " + strings.TrimPrefix(m.Header.RCode.String(), "RCode"))
}

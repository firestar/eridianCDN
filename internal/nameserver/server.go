package nameserver

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"

	apiv1 "eridian/api/v1"
)

// Limits of the packet path (contract 7.4).
const (
	// MaxUDPSize is the largest UDP answer (DNS flag day 2020;
	// apiv1.DefaultNameserverUDP).
	MaxUDPSize = 1232
	// DefaultMaxTCP bounds open TCP connections.
	DefaultMaxTCP = 256
	// DefaultTCPIdle closes TCP connections without a full query for it.
	DefaultTCPIdle = 10 * time.Second
	// maxTCPQueries is the most queries answered on one TCP connection.
	maxTCPQueries = 100
	// udpReadSize is the receive buffer; larger datagrams are not queries.
	udpReadSize = 4096
)

// Server answers DNS queries for the domains of its table on UDP and TCP.
// Its zero value is ready; set the exported fields before Listen.
type Server struct {
	Log *slog.Logger
	Now func() time.Time
	// RateLimit is UDP answers per second per client prefix (0: default,
	// negative: off).
	RateLimit int
	// MaxTCP bounds open TCP connections (0: DefaultMaxTCP).
	MaxTCP int
	// TCPIdle is the TCP idle timeout (0: DefaultTCPIdle).
	TCPIdle time.Duration
	// UDPWorkers is the readers per UDP socket (0: GOMAXPROCS, 2 to 8).
	UDPWorkers int
	// Resolve looks up ALIAS targets outside the served domains (nil:
	// the system resolver).
	Resolve ResolveFunc
	// Interfaces lists the local addresses to bind one by one when the
	// wildcard address is taken (nil: every interface address).
	Interfaces func() ([]netip.Addr, error)

	once   sync.Once
	tab    atomic.Pointer[table]
	c      counters
	alias  *aliasCache
	rl     *rateLimiter
	tcpSem chan struct{}
	panics atomic.Int64
	logged atomic.Int64 // unix seconds of the last panic log

	mu  sync.Mutex
	cur *binding
}

type counters struct {
	queries, noerror, nxdomain, refused, servfail, truncated, tcp, dropped atomic.Uint64
}

func (s *Server) init() {
	s.once.Do(func() {
		if s.Log == nil {
			s.Log = slog.New(slog.DiscardHandler)
		}
		limit := s.RateLimit
		if limit == 0 {
			limit = DefaultRateLimit
		}
		s.rl = newRateLimiter(limit)
		n := s.MaxTCP
		if n <= 0 {
			n = DefaultMaxTCP
		}
		s.tcpSem = make(chan struct{}, n)
		s.alias = newAliasCache(s.Resolve, s.now)
		s.alias.onPanic = s.recovered
	})
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// setTable makes t the answered content.
func (s *Server) setTable(t *table) {
	s.init()
	s.tab.Store(t)
}

// Counters are the cumulative counters since the server was made.
func (s *Server) Counters() apiv1.NameserverCounters {
	return apiv1.NameserverCounters{Queries: s.c.queries.Load(), NoError: s.c.noerror.Load(), NXDomain: s.c.nxdomain.Load(),
		Refused: s.c.refused.Load(), ServFail: s.c.servfail.Load(), Truncated: s.c.truncated.Load(), TCP: s.c.tcp.Load(),
		Dropped: s.c.dropped.Load()}
}

// recovered counts a panic in the packet path; it is logged at most once
// a minute so a packet that triggers one cannot flood the log.
func (s *Server) recovered(r any) {
	s.panics.Add(1)
	s.c.dropped.Add(1)
	now := time.Now().Unix()
	if last := s.logged.Load(); now-last >= 60 && s.logged.CompareAndSwap(last, now) {
		buf := make([]byte, 4096)
		buf = buf[:runtime.Stack(buf, false)]
		s.Log.Error("nameserver recovered from a panic; the packet was dropped", "panic", fmt.Sprint(r), "stack", string(buf))
	}
}

// ---- packets ----

// handle answers one query message; nil: no answer (dropped).
func (s *Server) handle(req []byte, from netip.Addr, tcp bool, buf []byte) (out []byte) {
	defer func() {
		if r := recover(); r != nil {
			s.recovered(r)
			out = nil
		}
	}()
	if len(req) < 12 || req[2]&0x80 != 0 {
		// Too short for a header, or a response (never answered: no
		// loops between servers).
		s.c.dropped.Add(1)
		return nil
	}
	var q dns.Msg
	if err := q.Unpack(req); err != nil {
		s.c.dropped.Add(1)
		return nil
	}
	s.c.queries.Add(1)
	if tcp {
		s.c.tcp.Add(1)
	}
	resp := new(dns.Msg)
	resp.SetReply(&q)
	resp.RecursionAvailable = false
	if !tcp {
		switch s.rl.check(from, s.now()) {
		case slip:
			resp.Truncated = true
			return s.finish(resp, &q, tcp, buf)
		case drop:
			s.c.dropped.Add(1)
			return nil
		}
	}
	opt := q.IsEdns0()
	switch {
	case q.Opcode != dns.OpcodeQuery:
		resp.Rcode = dns.RcodeNotImplemented
	case len(q.Question) != 1 || len(q.Answer) > 0 || len(q.Ns) > 0 || countOPT(q.Extra) > 1:
		resp.Rcode = dns.RcodeFormatError
	case opt != nil && opt.Version() != 0:
		resp.Rcode = dns.RcodeBadVers
	default:
		s.query(resp, q.Question[0])
	}
	return s.finish(resp, &q, tcp, buf)
}

func countOPT(rrs []dns.RR) int {
	n := 0
	for _, rr := range rrs {
		if rr.Header().Rrtype == dns.TypeOPT {
			n++
		}
	}
	return n
}

func (s *Server) query(resp *dns.Msg, q dns.Question) {
	if q.Qclass != dns.ClassINET && q.Qclass != dns.ClassANY {
		// CHAOS (version.bind, hostname.bind) and the rest: nothing to
		// disclose.
		resp.Rcode = dns.RcodeRefused
		return
	}
	switch q.Qtype {
	case dns.TypeAXFR, dns.TypeIXFR:
		resp.Rcode = dns.RcodeRefused // no zone transfers (contract 18)
		return
	case dns.TypeOPT:
		resp.Rcode = dns.RcodeFormatError
		return
	}
	t := s.tab.Load()
	t.answer(resp, q.Name, q.Qtype, func(target string, qtype uint16, ttl uint32) ([]netip.Addr, bool) {
		if addrs, handled, ok := t.localAddresses(target, qtype); handled {
			return addrs, ok
		}
		return s.alias.get(target, qtype, ttl)
	})
}

// finish adds the OPT record, fits the answer to the transport, packs it
// and counts it.
func (s *Server) finish(resp, q *dns.Msg, tcp bool, buf []byte) []byte {
	size := dns.MinMsgSize
	if opt := q.IsEdns0(); opt != nil {
		size = min(max(int(opt.UDPSize()), dns.MinMsgSize), MaxUDPSize)
		resp.SetEdns0(MaxUDPSize, opt.Do()) // the OPT record only: no options echoed
	}
	if tcp {
		size = dns.MaxMsgSize
	}
	resp.Compress = true
	resp.Truncate(size)
	if resp.Truncated && !tcp {
		// A truncated UDP answer carries no records (card D8 security
		// review): the client asks again over TCP anyway, and a partial
		// answer only makes the server a better amplifier (a 50-byte query
		// drew about 1100 bytes).
		resp.Answer, resp.Ns = nil, nil
		resp.Extra = slices.DeleteFunc(resp.Extra, func(rr dns.RR) bool { return rr.Header().Rrtype != dns.TypeOPT })
	}
	out, err := resp.PackBuffer(buf)
	if err != nil {
		fail := new(dns.Msg)
		fail.SetRcode(q, dns.RcodeServerFailure)
		fail.RecursionAvailable = false
		if out, err = fail.PackBuffer(buf); err != nil {
			s.c.dropped.Add(1)
			return nil
		}
		resp = fail
	}
	switch resp.Rcode {
	case dns.RcodeSuccess:
		s.c.noerror.Add(1)
	case dns.RcodeNameError:
		s.c.nxdomain.Add(1)
	case dns.RcodeRefused:
		s.c.refused.Add(1)
	case dns.RcodeServerFailure:
		s.c.servfail.Add(1)
	}
	if resp.Truncated {
		s.c.truncated.Add(1)
	}
	return out
}

// ---- sockets ----

// binding is the sockets of one listen address.
type binding struct {
	listen     string
	host, port string
	perAddress bool // the wildcard was taken: every local address bound
	socks      []*sockPair
	skipped    map[netip.Addr]string // per-address mode: last bind error, logged once
	err        error
	wg         sync.WaitGroup

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
}

type sockPair struct {
	ip  netip.Addr // bound address (invalid: wildcard)
	udp *net.UDPConn
	tcp net.Listener
}

// serving reports whether queries from other hosts can arrive: a socket is
// open and, in per-address mode, one on an address other than loopback.
func (b *binding) serving() bool {
	if !b.perAddress {
		return len(b.socks) > 0
	}
	return slices.ContainsFunc(b.socks, func(p *sockPair) bool { return !p.ip.IsLoopback() })
}

// Listen binds UDP and TCP on addr in place of the current sockets. When
// the host is empty and the wildcard address is taken (systemd-resolved
// on 127.0.0.53:53), every local address is bound one by one instead; that
// succeeds when an address other than loopback is bound.
func (s *Server) Listen(addr string) error {
	s.init()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil {
		s.cur.close()
		s.cur = nil
	}
	b := &binding{listen: addr, conns: map[net.Conn]struct{}{}, skipped: map[netip.Addr]string{}}
	s.cur = b
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		b.err = fmt.Errorf("listen %q: %w", addr, err)
		return b.err
	}
	b.host, b.port = host, port
	p, err := bindPair(host, port)
	if err == nil {
		b.add(s, p)
		return nil
	}
	if host == "" && inUse(err) {
		b.perAddress = true
		s.rescanLocked(b)
		if b.serving() {
			s.Log.Info("the wildcard DNS address is taken; listening on each local address", "listen", addr, "addresses", len(b.socks), "err", err)
			return nil
		}
		return b.err
	}
	b.err = explain(err, port)
	return b.err
}

// Rescan binds local addresses that appeared since Listen (per-address
// mode only).
func (s *Server) Rescan() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil && s.cur.perAddress {
		s.rescanLocked(s.cur)
	}
}

// rescanLocked binds every local address not bound yet and sets b.err: nil
// once an address other than loopback answers. An address that cannot be
// bound never keeps the others from being bound.
func (s *Server) rescanLocked(b *binding) {
	addrs, err := s.localAddrs()
	if err != nil {
		err = listError(b.listen, err)
		if b.err == nil || b.err.Error() != err.Error() {
			s.Log.Warn("nameserver cannot list the local addresses", "listen", b.listen, "err", err)
		}
		b.err = err
		return
	}
	var failed error // first failure on an address other than loopback
	for _, a := range addrs {
		if resolvedStub(a) || b.has(a) {
			continue
		}
		p, err := bindPair(a.String(), b.port)
		if err != nil {
			// Taken by another server, not usable yet (IPv6 duplicate
			// address detection) or gone: the next rescan tries again.
			if failed == nil && !a.IsLoopback() {
				failed = err
			}
			if b.skipped[a] != err.Error() {
				b.skipped[a] = err.Error()
				s.Log.Info("nameserver skips a local address it cannot bind", "address", a.String(), "err", err)
			}
			continue
		}
		delete(b.skipped, a)
		p.ip = a
		b.add(s, p)
	}
	switch {
	case b.serving():
		b.err = nil
	case failed != nil:
		b.err = explain(failed, b.port)
	default:
		b.err = fmt.Errorf("listen %s: the wildcard address is taken and this server has no address besides loopback to listen on", b.listen)
	}
}

func (s *Server) localAddrs() ([]netip.Addr, error) {
	if s.Interfaces != nil {
		return s.Interfaces()
	}
	ifs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, ia := range ifs {
		n, ok := ia.(*net.IPNet)
		if !ok {
			continue
		}
		a, ok := netip.AddrFromSlice(n.IP)
		if !ok {
			continue
		}
		a = a.Unmap()
		if a.IsLinkLocalUnicast() || a.IsMulticast() || a.IsUnspecified() {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

// Close stops listening.
func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil {
		s.cur.close()
		s.cur = nil
	}
}

// Status reports the sockets: listening, the bound address and the error
// of the last bind or, in per-address mode, of the last address listing
// (which can fail while the sockets bound earlier keep answering).
func (s *Server) Status() (listening bool, bound string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.cur
	if b == nil {
		return false, "", nil
	}
	if !b.serving() {
		return false, "", b.err
	}
	if len(b.socks) == 1 && !b.perAddress {
		return true, b.socks[0].udp.LocalAddr().String(), nil
	}
	return true, b.listen, b.err
}

// Listen address as configured ("" while none).
func (s *Server) listenAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil {
		return ""
	}
	return s.cur.listen
}

func inUse(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "address already in use") || strings.Contains(m, "only one usage of each socket address")
}

func denied(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "permission denied") || strings.Contains(m, "access permissions")
}

// explain adds the likely cause to a bind error (shown in the console).
func explain(err error, port string) error {
	switch {
	case inUse(err) && port == "53":
		return fmt.Errorf("%w (systemd-resolved? another DNS service holds port 53: set nameserver.listen to this server's address, such as 203.0.113.5:53)", err)
	case inUse(err):
		return fmt.Errorf("%w (another program holds the port)", err)
	case denied(err):
		return fmt.Errorf("%w (ports below 1024 need CAP_NET_BIND_SERVICE or root)", err)
	}
	return err
}

// listError says that the wildcard address is taken and the local
// addresses to bind instead are unknown. It leaves out the wildcard's own
// "address already in use": the controller turns that phrase into advice
// about another DNS service, which is not what is wrong here. The "listen"
// prefix marks a listener error (Node.clearListenErr).
func listError(listen string, err error) error {
	hint := ""
	if strings.Contains(err.Error(), "address family not supported") {
		hint = "; eridian.service must allow AF_NETLINK in RestrictAddressFamilies: update the package and restart, or set nameserver.listen to this server's address"
	}
	return fmt.Errorf("listen %s: the wildcard address is taken and Eridian could not list this server's addresses: %w%s", listen, err, hint)
}

// resolvedStub reports the addresses systemd-resolved's stub listeners use.
func resolvedStub(a netip.Addr) bool {
	return a == netip.AddrFrom4([4]byte{127, 0, 0, 53}) || a == netip.AddrFrom4([4]byte{127, 0, 0, 54})
}

func bindPair(host, port string) (*sockPair, error) {
	// Port 0 (tests): the kernel's free UDP port may be taken for TCP;
	// try a few.
	tries := 1
	if port == "0" {
		tries = 20
	}
	var (
		udp *net.UDPConn
		ln  net.Listener
		err error
	)
	for range tries {
		var pc net.PacketConn
		if pc, err = net.ListenPacket("udp", net.JoinHostPort(host, port)); err != nil {
			return nil, err
		}
		var ok bool
		if udp, ok = pc.(*net.UDPConn); !ok {
			pc.Close()
			return nil, errors.New("not a UDP socket")
		}
		lport := udp.LocalAddr().(*net.UDPAddr).Port
		if ln, err = net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(lport))); err == nil {
			break
		}
		udp.Close()
	}
	if err != nil {
		return nil, err
	}
	if ip := udp.LocalAddr().(*net.UDPAddr).IP; ip == nil || ip.IsUnspecified() {
		// A wildcard socket must answer from the address it was asked
		// on: ask for the destination of each packet (best effort; not
		// on every platform).
		_ = ipv4.NewPacketConn(udp).SetControlMessage(ipv4.FlagDst|ipv4.FlagInterface, true)
		_ = ipv6.NewPacketConn(udp).SetControlMessage(ipv6.FlagDst|ipv6.FlagInterface, true)
	}
	return &sockPair{udp: udp, tcp: ln}, nil
}

func (b *binding) has(a netip.Addr) bool {
	for _, p := range b.socks {
		if p.ip == a {
			return true
		}
	}
	return false
}

func (b *binding) add(s *Server, p *sockPair) {
	b.socks = append(b.socks, p)
	workers := s.UDPWorkers
	if workers <= 0 {
		workers = min(max(runtime.GOMAXPROCS(0), 2), 8)
	}
	for range workers {
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			s.serveUDP(p.udp)
		}()
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		s.serveTCP(b, p.tcp)
	}()
}

func (b *binding) close() {
	b.mu.Lock()
	b.closed = true
	for c := range b.conns {
		c.Close()
	}
	b.mu.Unlock()
	for _, p := range b.socks {
		p.udp.Close()
		p.tcp.Close()
	}
	b.wg.Wait()
}

func (b *binding) track(c net.Conn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.conns[c] = struct{}{}
	return true
}

func (b *binding) untrack(c net.Conn) {
	b.mu.Lock()
	delete(b.conns, c)
	b.mu.Unlock()
}

func addrOf(a net.Addr) netip.Addr {
	switch v := a.(type) {
	case *net.UDPAddr:
		ip, _ := netip.AddrFromSlice(v.IP)
		return ip.Unmap()
	case *net.TCPAddr:
		ip, _ := netip.AddrFromSlice(v.IP)
		return ip.Unmap()
	}
	return netip.Addr{}
}

func (s *Server) serveUDP(conn *net.UDPConn) {
	buf := make([]byte, udpReadSize)
	out := make([]byte, 2048)
	for {
		n, sess, err := dns.ReadFromSessionUDP(conn, buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(10 * time.Millisecond) // e.g. ICMP errors reported on the socket
			continue
		}
		resp := s.handle(buf[:n], addrOf(sess.RemoteAddr()), false, out)
		if resp != nil {
			_, _ = dns.WriteToSessionUDP(conn, resp, sess)
		}
	}
}

func (s *Server) serveTCP(b *binding, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(20 * time.Millisecond) // out of descriptors and alike
			continue
		}
		select {
		case s.tcpSem <- struct{}{}:
		default:
			s.c.dropped.Add(1) // too many connections
			c.Close()
			continue
		}
		if !b.track(c) {
			<-s.tcpSem
			c.Close()
			return
		}
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			defer func() { <-s.tcpSem }()
			defer b.untrack(c)
			defer c.Close()
			s.serveConn(c)
		}()
	}
}

// serveConn answers length-prefixed queries on one TCP connection.
func (s *Server) serveConn(c net.Conn) {
	defer func() {
		if r := recover(); r != nil {
			s.recovered(r)
		}
	}()
	idle := s.TCPIdle
	if idle <= 0 {
		idle = DefaultTCPIdle
	}
	from := addrOf(c.RemoteAddr())
	var hdr [2]byte
	var req []byte
	var out []byte
	for range maxTCPQueries {
		// The whole next query must arrive within the idle timeout.
		_ = c.SetReadDeadline(time.Now().Add(idle))
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return
		}
		n := int(binary.BigEndian.Uint16(hdr[:]))
		if n < 12 {
			s.c.dropped.Add(1)
			return
		}
		if cap(req) < n {
			req = make([]byte, n)
		}
		req = req[:n]
		if _, err := io.ReadFull(c, req); err != nil {
			return
		}
		if out == nil {
			out = make([]byte, 2+4096)
		}
		resp := s.handle(req, from, true, out[2:])
		if resp == nil {
			return
		}
		msg := make([]byte, 2+len(resp))
		binary.BigEndian.PutUint16(msg, uint16(len(resp)))
		copy(msg[2:], resp)
		_ = c.SetWriteDeadline(time.Now().Add(idle))
		if _, err := c.Write(msg); err != nil {
			return
		}
	}
}

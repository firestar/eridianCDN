package nameserver

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func newTestServer(t *testing.T, host string) (string, *fakeResolver, *Server) {
	t.Helper()
	fr := &fakeResolver{}
	fr.set(nil, "198.51.100.80", "198.51.100.81", "2001:db8::80")
	s := &Server{Resolve: fr.resolve, RateLimit: -1}
	addr := startServer(t, s, tableOf(t, comZone(t, 2026122401), orgZone(t), infoZone(t), subZone(t)), host)
	return addr, fr, s
}

func rrStrings(rrs []dns.RR) []string {
	var out []string
	for _, rr := range rrs {
		out = append(out, rr.String())
	}
	return out
}

func wantAnswer(t *testing.T, m *dns.Msg, n int, qtype uint16) {
	t.Helper()
	got := 0
	for _, rr := range m.Answer {
		if rr.Header().Rrtype == qtype {
			got++
		}
	}
	if m.Rcode != dns.RcodeSuccess || got != n || !m.Authoritative || m.RecursionAvailable {
		t.Fatalf("want %d %s, got %s aa=%v ra=%v answer %v", n, dns.TypeToString[qtype], rcode(m), m.Authoritative, m.RecursionAvailable, rrStrings(m.Answer))
	}
}

func soaIn(m *dns.Msg) *dns.SOA {
	for _, rr := range m.Ns {
		if s, ok := rr.(*dns.SOA); ok {
			return s
		}
	}
	return nil
}

// TestAnswersOverUDPAndTCP queries every record type, wildcards, CNAME
// chains, delegations and negative answers with a real DNS client over UDP
// and TCP, on IPv4 and IPv6 loopback.
func TestAnswersOverUDPAndTCP(t *testing.T) {
	hosts := []string{"127.0.0.1"}
	if ln, err := net.ListenPacket("udp", "[::1]:0"); err == nil {
		ln.Close()
		hosts = append(hosts, "[::1]")
	} else {
		t.Logf("no IPv6 loopback: %v", err)
	}
	for _, host := range hosts {
		addr, _, _ := newTestServer(t, strings.Trim(host, "[]"))
		for _, network := range []string{"udp", "tcp"} {
			t.Run(host+"/"+network, func(t *testing.T) {
				q := func(name string, qtype uint16, opts ...qopt) *dns.Msg {
					return ask(t, addr, network, name, qtype, opts...)
				}
				wantAnswer(t, q("example.com.", dns.TypeA), 1, dns.TypeA)
				wantAnswer(t, q("example.com.", dns.TypeAAAA), 1, dns.TypeAAAA)
				wantAnswer(t, q("example.com.", dns.TypeMX), 2, dns.TypeMX)
				wantAnswer(t, q("example.com.", dns.TypeTXT), 1, dns.TypeTXT)
				wantAnswer(t, q("example.com.", dns.TypeCAA), 1, dns.TypeCAA)
				wantAnswer(t, q("_sip._tcp.example.com.", dns.TypeSRV), 1, dns.TypeSRV)
				soa := q("example.com.", dns.TypeSOA)
				wantAnswer(t, soa, 1, dns.TypeSOA)
				if s := soa.Answer[0].(*dns.SOA); s.Serial != 2026122401 || s.Ns != "ns1.example.com." || s.Mbox != "hostmaster.example.com." || s.Minttl != 300 {
					t.Fatalf("soa %v", s)
				}
				// Apex NS with in-domain glue.
				ns := q("example.com.", dns.TypeNS)
				wantAnswer(t, ns, 2, dns.TypeNS)
				if len(ns.Extra) < 2 {
					t.Fatalf("apex NS glue: %v", rrStrings(ns.Extra))
				}
				// TXT split into strings of at most 255 bytes, bytes kept.
				long := q("long.example.com.", dns.TypeTXT, edns(1232))
				wantAnswer(t, long, 1, dns.TypeTXT)
				txt := long.Answer[0].(*dns.TXT).Txt
				if len(txt) < 2 || unescapeTXT(strings.Join(txt, "")) != longTXT {
					t.Fatalf("long TXT: %d strings %q", len(txt), txt)
				}
				// CNAME chains inside served domains, across domains.
				www := q("www.example.com.", dns.TypeA)
				wantAnswer(t, www, 2, dns.TypeA)
				if www.Answer[0].Header().Rrtype != dns.TypeCNAME {
					t.Fatalf("cname first: %v", rrStrings(www.Answer))
				}
				wantAnswer(t, q("c1.example.com.", dns.TypeA), 2, dns.TypeA)
				toorg := q("toorg.example.com.", dns.TypeA)
				wantAnswer(t, toorg, 1, dns.TypeA)
				// A loop ends after 8 CNAMEs; an outside target is not chased.
				if loop := q("loop1.example.com.", dns.TypeA); loop.Rcode != dns.RcodeSuccess || len(loop.Answer) != maxCNAMEHops {
					t.Fatalf("loop: %s %d", rcode(loop), len(loop.Answer))
				}
				if out := q("out.example.com.", dns.TypeA); out.Rcode != dns.RcodeSuccess || len(out.Answer) != 1 {
					t.Fatalf("outside cname: %v", rrStrings(out.Answer))
				}
				// CNAME query itself.
				wantAnswer(t, q("www.example.com.", dns.TypeCNAME), 1, dns.TypeCNAME)
				// Wildcards (RFC 4592): synthesized with the query's name,
				// not over existing names.
				w := q("a.b.wild.example.com.", dns.TypeA)
				wantAnswer(t, w, 1, dns.TypeA)
				if w.Answer[0].Header().Name != "a.b.wild.example.com." || w.Answer[0].Header().Ttl != 120 {
					t.Fatalf("wildcard owner: %v", w.Answer[0])
				}
				if ex := q("exists.wild.example.com.", dns.TypeA); ex.Rcode != dns.RcodeSuccess || len(ex.Answer) != 0 || soaIn(ex) == nil {
					t.Fatalf("existing name under a wildcard: %s %v", rcode(ex), rrStrings(ex.Answer))
				}
				cdn := q("img.cdn.example.com.", dns.TypeAAAA)
				if len(cdn.Answer) != 1 || cdn.Answer[0].(*dns.CNAME).Target != "edge.example.net." || cdn.Answer[0].Header().Name != "img.cdn.example.com." {
					t.Fatalf("wildcard cname: %v", rrStrings(cdn.Answer))
				}
				// NXDOMAIN and NODATA carry the SOA, TTL min(SOA TTL, negative TTL).
				nx := q("nope.example.com.", dns.TypeA)
				if nx.Rcode != dns.RcodeNameError || !nx.Authoritative || soaIn(nx) == nil || soaIn(nx).Hdr.Ttl != 300 {
					t.Fatalf("nxdomain: %s %v", rcode(nx), rrStrings(nx.Ns))
				}
				nd := q("web.example.com.", dns.TypeMX)
				if nd.Rcode != dns.RcodeSuccess || len(nd.Answer) != 0 || soaIn(nd) == nil {
					t.Fatalf("nodata: %s %v", rcode(nd), rrStrings(nd.Ns))
				}
				// An empty non-terminal exists (NODATA, RFC 8020).
				if ent := q("ent.example.com.", dns.TypeA); ent.Rcode != dns.RcodeSuccess || soaIn(ent) == nil {
					t.Fatalf("empty non-terminal: %s", rcode(ent))
				}
				// Delegation: referral with glue, AA clear; DS at the cut
				// is the parent's NODATA.
				ref := q("www.sub.example.com.", dns.TypeA)
				if ref.Rcode != dns.RcodeSuccess || ref.Authoritative || len(ref.Answer) != 0 || len(ref.Ns) != 2 || len(ref.Extra) != 1 {
					t.Fatalf("referral: %s aa=%v ns=%v extra=%v", rcode(ref), ref.Authoritative, rrStrings(ref.Ns), rrStrings(ref.Extra))
				}
				if g := ref.Extra[0].(*dns.A); g.Hdr.Name != "ns.sub.example.com." || g.A.String() != "192.0.2.54" {
					t.Fatalf("glue %v", g)
				}
				if ref := q("sub.example.com.", dns.TypeNS); ref.Authoritative || len(ref.Ns) != 2 {
					t.Fatalf("NS at the cut: %v", rrStrings(ref.Ns))
				}
				if ds := q("sub.example.com.", dns.TypeDS); ds.Rcode != dns.RcodeSuccess || !ds.Authoritative || soaIn(ds) == nil {
					t.Fatalf("DS at the cut: %s", rcode(ds))
				}
				// Glue below the cut is not answered authoritatively.
				if g := q("ns.sub.example.com.", dns.TypeA); g.Authoritative || len(g.Answer) != 0 {
					t.Fatalf("occluded glue answered: %v", rrStrings(g.Answer))
				}
				// A hosted child domain wins over its parent.
				h := q("hosted.example.com.", dns.TypeA)
				wantAnswer(t, h, 1, dns.TypeA)
				if h.Answer[0].(*dns.A).A.String() != "203.0.113.3" {
					t.Fatalf("child domain: %v", h.Answer)
				}
				// Null MX.
				if mx := q("example.info.", dns.TypeMX); len(mx.Answer) != 1 || mx.Answer[0].(*dns.MX).Mx != "." {
					t.Fatalf("null mx: %v", rrStrings(mx.Answer))
				}
			})
		}
	}
}

// unescapeTXT turns miekg/dns presentation escapes (\X, \DDD) back into
// the wire bytes.
func unescapeTXT(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b = append(b, s[i])
			continue
		}
		if i+3 < len(s) && isDigit(s[i+1]) && isDigit(s[i+2]) && isDigit(s[i+3]) {
			b = append(b, byte((s[i+1]-'0')*100+(s[i+2]-'0')*10+(s[i+3]-'0')))
			i += 3
			continue
		}
		b = append(b, s[i+1])
		i++
	}
	return string(b)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// TestCaseAndSafety: matching ignores case and keeps the query's; foreign
// names, transfers, CHAOS and other opcodes are refused; no recursion; ANY
// is minimal; EDNS is answered with 1232 and no options; BADVERS.
func TestCaseAndSafety(t *testing.T) {
	addr, _, _ := newTestServer(t, "127.0.0.1")
	m := ask(t, addr, "udp", "WwW.ExAmPlE.CoM.", dns.TypeA)
	if m.Rcode != dns.RcodeSuccess || len(m.Answer) != 3 || m.Answer[0].Header().Name != "WwW.ExAmPlE.CoM." || m.Question[0].Name != "WwW.ExAmPlE.CoM." {
		t.Fatalf("case: %v %v", m.Question, rrStrings(m.Answer))
	}
	for _, name := range []string{"example.net.", "google.com.", ".", "com.", "xexample.com."} {
		r := ask(t, addr, "udp", name, dns.TypeA)
		if r.Rcode != dns.RcodeRefused || len(r.Answer) != 0 || r.RecursionAvailable || r.Authoritative {
			t.Fatalf("%s: %s aa=%v ra=%v", name, rcode(r), r.Authoritative, r.RecursionAvailable)
		}
	}
	// RD is copied but never acted on.
	if r := ask(t, addr, "udp", "www.example.com.", dns.TypeA); !r.RecursionDesired || r.RecursionAvailable {
		t.Fatalf("rd/ra: %v %v", r.RecursionDesired, r.RecursionAvailable)
	}
	for _, qt := range []uint16{dns.TypeAXFR, dns.TypeIXFR} {
		if r := ask(t, addr, "tcp", "example.com.", qt); r.Rcode != dns.RcodeRefused || len(r.Answer) != 0 {
			t.Fatalf("%s: %s", dns.TypeToString[qt], rcode(r))
		}
	}
	ver := new(dns.Msg)
	ver.SetQuestion("version.bind.", dns.TypeTXT)
	ver.Question[0].Qclass = dns.ClassCHAOS
	if r, err := dns.Exchange(ver, addr); err != nil || r.Rcode != dns.RcodeRefused || len(r.Answer) != 0 {
		t.Fatalf("version.bind: %v %v", r, err)
	}
	notify := new(dns.Msg)
	notify.SetNotify("example.com.")
	if r, err := dns.Exchange(notify, addr); err != nil || r.Rcode != dns.RcodeNotImplemented {
		t.Fatalf("notify: %v %v", r, err)
	}
	upd := new(dns.Msg)
	upd.SetUpdate("example.com.")
	if r, err := dns.Exchange(upd, addr); err != nil || r.Rcode != dns.RcodeNotImplemented {
		t.Fatalf("update: %v %v", r, err)
	}
	// ANY: one HINFO (RFC 8482), never every set.
	anyr := ask(t, addr, "udp", "example.com.", dns.TypeANY)
	if len(anyr.Answer) != 1 || anyr.Answer[0].Header().Rrtype != dns.TypeHINFO {
		t.Fatalf("any: %v", rrStrings(anyr.Answer))
	}
	if anyr := ask(t, addr, "udp", "www.example.com.", dns.TypeANY); len(anyr.Answer) != 1 || anyr.Answer[0].Header().Rrtype != dns.TypeCNAME {
		t.Fatalf("any at a cname: %v", rrStrings(anyr.Answer))
	}
	// EDNS: OPT with 1232, options not echoed, DO copied.
	e := new(dns.Msg)
	e.SetQuestion("example.com.", dns.TypeA)
	e.SetEdns0(4096, true)
	opt := e.IsEdns0()
	opt.Option = append(opt.Option, &dns.EDNS0_NSID{Code: dns.EDNS0NSID}, &dns.EDNS0_COOKIE{Code: dns.EDNS0COOKIE, Cookie: "0102030405060708"})
	r, err := dns.Exchange(e, addr)
	if err != nil {
		t.Fatal(err)
	}
	ro := r.IsEdns0()
	if ro == nil || ro.UDPSize() != MaxUDPSize || len(ro.Option) != 0 || !ro.Do() {
		t.Fatalf("opt: %v", ro)
	}
	bv := new(dns.Msg)
	bv.SetQuestion("example.com.", dns.TypeA)
	bv.SetEdns0(1232, false)
	bv.IsEdns0().SetVersion(1)
	if r, err := dns.Exchange(bv, addr); err != nil || r.Rcode != dns.RcodeBadVers {
		t.Fatalf("badvers: %v %v", r, err)
	}
}

// TestTruncationAndTCPRetry: an answer over the UDP limit sets TC (512
// bytes without EDNS, at most 1232 with), fits over TCP, and the client's
// TCP retry gets all of it.
func TestTruncationAndTCPRetry(t *testing.T) {
	addr, _, _ := newTestServer(t, "127.0.0.1")
	plain := ask(t, addr, "udp", "big.example.com.", dns.TypeTXT)
	if !plain.Truncated {
		t.Fatalf("no TC without EDNS: %d answers", len(plain.Answer))
	}
	m := new(dns.Msg)
	m.SetQuestion("big.example.com.", dns.TypeTXT)
	m.SetEdns0(65000, false)
	c := &dns.Client{Net: "udp", UDPSize: 65000, Timeout: 3 * time.Second}
	r, _, err := c.Exchange(m, addr)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Truncated || r.Len() > MaxUDPSize {
		t.Fatalf("EDNS answer: tc=%v %d bytes", r.Truncated, r.Len())
	}
	// Card D8: a truncated UDP answer carries no records (no partial
	// answer to amplify with), only the OPT record.
	if len(plain.Answer)+len(plain.Ns)+len(r.Answer)+len(r.Ns) != 0 || r.IsEdns0() == nil || r.Len() > 64 {
		t.Fatalf("truncated answers carry records: %d/%d and %d/%d, %d bytes", len(plain.Answer), len(plain.Ns), len(r.Answer), len(r.Ns), r.Len())
	}
	tr := ask(t, addr, "tcp", "big.example.com.", dns.TypeTXT)
	if tr.Truncated || len(tr.Answer) != len(bigTXT()) {
		t.Fatalf("tcp: tc=%v %d answers", tr.Truncated, len(tr.Answer))
	}
	// What a stub does: retry over TCP on TC.
	if r := retryTCP(t, addr, "big.example.com.", dns.TypeTXT); r.Truncated || len(r.Answer) != len(bigTXT()) {
		t.Fatalf("retry: %d", len(r.Answer))
	}
}

func retryTCP(t *testing.T, addr, name string, qtype uint16) *dns.Msg {
	r := ask(t, addr, "udp", name, qtype)
	if r.Truncated {
		r = ask(t, addr, "tcp", name, qtype)
	}
	return r
}

// TestAlias: apex ALIAS answers with the target's addresses, from served
// domains directly and from the resolver otherwise; cached for min(TTL,
// 300 s) (at least 30 s); stale answers for up to one hour when lookups
// fail, then SERVFAIL.
func TestAlias(t *testing.T) {
	addr, fr, _ := newTestServer(t, "127.0.0.1")
	// Inside: example.org -> web.example.com (two A, no AAAA).
	org := ask(t, addr, "udp", "example.org.", dns.TypeA)
	wantAnswer(t, org, 2, dns.TypeA)
	if org.Answer[0].Header().Name != "example.org." || org.Answer[0].Header().Ttl != 300 {
		t.Fatalf("alias owner/ttl: %v", org.Answer[0])
	}
	if r := ask(t, addr, "udp", "example.org.", dns.TypeAAAA); r.Rcode != dns.RcodeSuccess || len(r.Answer) != 0 || soaIn(r) == nil {
		t.Fatalf("alias nodata: %v", r)
	}
	if fr.count() != 0 {
		t.Fatalf("resolver asked for a served target")
	}
	// Outside.
	info := ask(t, addr, "udp", "example.info.", dns.TypeA)
	wantAnswer(t, info, 2, dns.TypeA)
	wantAnswer(t, ask(t, addr, "udp", "example.info.", dns.TypeAAAA), 1, dns.TypeAAAA)
	n := fr.count()
	wantAnswer(t, ask(t, addr, "tcp", "EXAMPLE.info.", dns.TypeA), 2, dns.TypeA)
	if fr.count() != n {
		t.Fatalf("not cached: %d lookups", fr.count())
	}
}

func TestAliasCacheStaleAndExpiry(t *testing.T) {
	clk := &tclock{t: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	clock := clk.Now
	fr := &fakeResolver{}
	fr.set(nil, "198.51.100.80")
	c := newAliasCache(fr.resolve, clock)
	get := func() ([]netip.Addr, bool) { return c.get("lb.example.net.", dns.TypeA, 10) }
	if a, ok := get(); !ok || len(a) != 1 {
		t.Fatalf("first: %v %v", a, ok)
	}
	// TTL 10 is raised to 30 s.
	clk.Add(29 * time.Second)
	get()
	if fr.count() != 1 {
		t.Fatalf("refetched inside 30 s: %d", fr.count())
	}
	// Stale: the old answer is served while refreshes fail.
	fr.set(&net.DNSError{Err: "server misbehaving", Name: "lb.example.net"})
	clk.Add(2 * time.Second)
	if a, ok := get(); !ok || len(a) != 1 {
		t.Fatalf("stale not served: %v %v", a, ok)
	}
	waitUntil(t, "refresh attempt", func() bool { return fr.count() >= 2 })
	clk.Add(59 * time.Minute)
	if a, ok := get(); !ok || len(a) != 1 {
		t.Fatalf("stale within the hour: %v %v", a, ok)
	}
	// Past one hour stale: SERVFAIL.
	clk.Add(2 * time.Minute)
	waitUntil(t, "no lookup in flight", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, e := range c.entries {
			if e.busy != nil {
				return false
			}
		}
		return true
	})
	if a, ok := get(); ok {
		t.Fatalf("served past the stale hour: %v", a)
	}
	// Recovery; a cap of 300 s on long TTLs; not found = empty answer.
	fr.set(nil, "198.51.100.90")
	clk.Add(aliasRetry + time.Second)
	if a, ok := get(); !ok || len(a) != 1 || a[0].String() != "198.51.100.90" {
		t.Fatalf("recovered: %v %v", a, ok)
	}
	if aliasTTL(86400) != 300*time.Second || aliasTTL(0) != 30*time.Second {
		t.Fatal("ttl bounds")
	}
	fr.set(&net.DNSError{Err: "no such host", Name: "lb.example.net", IsNotFound: true})
	clk.Add(400 * time.Second)
	get()
	waitUntil(t, "refresh", func() bool {
		a, ok := get()
		return ok && len(a) == 0
	})
}

// TestAliasHangingResolverHoldsOneWorker: while a lookup hangs, only the
// query that started it waits; others fail at once instead of tying up
// every UDP worker.
func TestAliasHangingResolverHoldsOneWorker(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	started := make(chan struct{}, 1)
	c := newAliasCache(func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}, time.Now)
	go c.get("slow.example.net.", dns.TypeA, 60)
	<-started
	t0 := time.Now()
	if a, ok := c.get("slow.example.net.", dns.TypeA, 60); ok {
		t.Fatalf("answer without data: %v", a)
	}
	if d := time.Since(t0); d > aliasWait/2 {
		t.Fatalf("second query waited %v for the lookup in flight", d)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestNoAnswerForResponsesAndGarbage: responses, short and malformed
// packets are dropped and counted; the server keeps answering.
func TestNoAnswerForResponsesAndGarbage(t *testing.T) {
	addr, _, s := newTestServer(t, "127.0.0.1")
	conn, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	resp := new(dns.Msg)
	resp.SetQuestion("example.com.", dns.TypeA)
	resp.Response = true
	b, _ := resp.Pack()
	for _, p := range [][]byte{b, {1, 2, 3}, make([]byte, 12), append(b[:12:12], 0xff, 0xff, 0xff), {0, 1, 0, 0, 0, 5, 0, 0, 0, 0, 0, 0, 3, 'c', 'o'}} {
		conn.Write(p)
	}
	conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	buf := make([]byte, 2048)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			break
		}
		var m dns.Msg
		if m.Unpack(buf[:n]) == nil && m.Rcode == dns.RcodeSuccess && len(m.Answer) > 0 {
			t.Fatalf("garbage answered: %v", m)
		}
	}
	wantAnswer(t, ask(t, addr, "udp", "example.com.", dns.TypeA), 1, dns.TypeA)
	if c := s.Counters(); c.Dropped < 3 {
		t.Fatalf("dropped %d", c.Dropped)
	}
}

// TestRateLimit: over the per-prefix limit every second answer is TC and
// the rest dropped; TCP is not limited.
func TestRateLimit(t *testing.T) {
	r := newRateLimiter(3)
	now := time.Unix(1000, 0)
	a := netip.MustParseAddr("192.0.2.7")
	b := netip.MustParseAddr("192.0.2.200") // same /24
	var got []verdict
	for i := range 7 {
		ip := a
		if i%2 == 1 {
			ip = b
		}
		got = append(got, r.check(ip, now))
	}
	want := []verdict{allow, allow, allow, slip, drop, slip, drop}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("verdicts %v, want %v", got, want)
		}
	}
	if r.check(netip.MustParseAddr("192.0.3.1"), now) != allow {
		t.Fatal("other /24 limited")
	}
	if r.check(a, now.Add(time.Second)) != allow {
		t.Fatal("next second still limited")
	}
	v6a, v6b := netip.MustParseAddr("2001:db8:0:1::1"), netip.MustParseAddr("2001:db8:0:ff::2") // same /56
	r = newRateLimiter(1)
	if r.check(v6a, now) != allow || r.check(v6b, now) != slip {
		t.Fatal("ipv6 /56 not shared")
	}
	// Card D8: spoofed fresh prefixes fill the table within one second;
	// an untracked prefix then gets TC only (the limit cannot be bypassed
	// by rotating sources), and the next second the table is swept.
	r = newRateLimiter(200)
	for i := range rlShards*rlShardLimit + 4096 {
		r.check(netip.AddrFrom4([4]byte{byte(10 + i>>16), byte(i >> 8), byte(i), 1}), now)
	}
	victim := netip.MustParseAddr("198.51.100.9")
	if v := r.check(victim, now); v != slip {
		t.Fatalf("untracked prefix in a full table: %v, want slip", v)
	}
	if v := r.check(victim, now.Add(time.Second)); v != allow {
		t.Fatalf("after the sweep: %v, want allow", v)
	}

	// End to end.
	fr := &fakeResolver{}
	// A fixed clock keeps the burst inside one one-second window.
	s := &Server{Resolve: fr.resolve, RateLimit: 5, Now: func() time.Time { return now }}
	addr := startServer(t, s, tableOf(t, comZone(t, 1)), "127.0.0.1")
	conn, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	q := new(dns.Msg)
	q.SetQuestion("example.com.", dns.TypeA)
	pkt, _ := q.Pack()
	for range 15 {
		conn.Write(pkt)
	}
	waitUntil(t, "15 queries handled", func() bool { return s.Counters().Queries >= 15 })
	conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var full, tc int
	buf := make([]byte, 2048)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			break
		}
		var m dns.Msg
		if m.Unpack(buf[:n]) != nil {
			continue
		}
		if m.Truncated && len(m.Answer) == 0 {
			tc++
		} else if len(m.Answer) == 1 {
			full++
		}
	}
	if full != 5 || tc != 5 {
		t.Fatalf("full %d tc %d (want 5 and 5)", full, tc)
	}
	if c := s.Counters(); c.Dropped != 5 || c.Truncated != 5 {
		t.Fatalf("counters %+v", c)
	}
	// TCP is never limited.
	wantAnswer(t, ask(t, addr, "tcp", "example.com.", dns.TypeA), 1, dns.TypeA)
}

// TestTCPLimits: connections beyond MaxTCP are closed at once; idle
// connections close after TCPIdle; several queries share a connection.
func TestTCPLimits(t *testing.T) {
	s := &Server{MaxTCP: 2, TCPIdle: 200 * time.Millisecond, RateLimit: -1}
	addr := startServer(t, s, tableOf(t, comZone(t, 1)), "127.0.0.1")
	c1, _ := net.Dial("tcp", addr)
	c2, _ := net.Dial("tcp", addr)
	defer c1.Close()
	defer c2.Close()
	time.Sleep(50 * time.Millisecond)
	c3, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	c3.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c3.Read(make([]byte, 1)); err == nil {
		t.Fatal("third connection kept")
	}
	c3.Close()
	// Idle close frees the slots.
	c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c1.Read(make([]byte, 1)); err == nil {
		t.Fatal("idle connection kept")
	}
	time.Sleep(50 * time.Millisecond)
	dc, err := (&dns.Client{Net: "tcp", Timeout: 2 * time.Second}).Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	for range 3 {
		q := new(dns.Msg)
		q.SetQuestion("web.example.com.", dns.TypeA)
		if err := dc.WriteMsg(q); err != nil {
			t.Fatal(err)
		}
		r, err := dc.ReadMsg()
		if err != nil || len(r.Answer) != 2 {
			t.Fatalf("pipelined query: %v %v", r, err)
		}
	}
	if s.Counters().TCP < 3 {
		t.Fatalf("tcp counter %d", s.Counters().TCP)
	}
}

// TestCountersAndExpiredAndLoading: counters per rcode; an expired or not
// yet loaded domain answers SERVFAIL.
func TestCountersAndExpiredAndLoading(t *testing.T) {
	tab := tableOf(t, comZone(t, 1))
	tab.zones["example.org."] = &entry{} // delivered, nothing loaded yet
	s := &Server{RateLimit: -1}
	addr := startServer(t, s, tab, "127.0.0.1")
	ask(t, addr, "udp", "example.com.", dns.TypeA)
	ask(t, addr, "udp", "nope.example.com.", dns.TypeA)
	ask(t, addr, "udp", "example.net.", dns.TypeA)
	if r := ask(t, addr, "udp", "example.org.", dns.TypeA); r.Rcode != dns.RcodeServerFailure || r.Authoritative {
		t.Fatalf("loading: %s", rcode(r))
	}
	exp := &table{zones: map[string]*entry{"example.com.": {z: tab.zones["example.com."].z, expired: true}}}
	s.setTable(exp)
	if r := ask(t, addr, "udp", "example.com.", dns.TypeA); r.Rcode != dns.RcodeServerFailure {
		t.Fatalf("expired: %s", rcode(r))
	}
	c := s.Counters()
	if c.Queries != 5 || c.NoError != 1 || c.NXDomain != 1 || c.Refused != 1 || c.ServFail != 2 {
		t.Fatalf("counters %+v", c)
	}
}

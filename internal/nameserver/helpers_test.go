package nameserver

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
)

// rs is a record set in test shorthand.
func rs(name string, t apiv1.RecordType, ttl int, values ...string) apiv1.NameserverRecordSet {
	return apiv1.NameserverRecordSet{Name: name, Type: t, TTL: ttl, Values: values}
}

// makeZone builds a valid NameserverZone (values canonicalized as the
// controller would).
func makeZone(t testing.TB, id, name string, serial uint32, nameservers []string, sets ...apiv1.NameserverRecordSet) *apiv1.NameserverZone {
	t.Helper()
	z := &apiv1.NameserverZone{Schema: apiv1.SchemaNameserverZone, DomainID: id, Name: name, Serial: serial,
		SOA: apiv1.DNSSOA{}.EffectiveSOA(name, nameservers[0]), Nameservers: nameservers,
		GeneratedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)}
	for _, s := range sets {
		r := apiv1.DNSRecordSet{Name: s.Name, Type: s.Type, TTL: s.TTL, Values: s.Values}
		if err := apiv1.NormalizeRecordSet(&r, name, true); err != nil {
			t.Fatalf("set %s/%s: %v", s.Name, s.Type, err)
		}
		z.RecordSets = append(z.RecordSets, apiv1.NameserverRecordSet{Name: r.Name, Type: r.Type, TTL: s.TTL, Values: r.Values})
	}
	if err := z.Validate(); err != nil {
		t.Fatalf("zone %s invalid: %v", name, err)
	}
	return z
}

func zoneJSON(t testing.TB, z *apiv1.NameserverZone) []byte {
	t.Helper()
	b, err := json.Marshal(z)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var (
	idCom  = apiv1.NewID(apiv1.PrefixDNSDomain)
	idOrg  = apiv1.NewID(apiv1.PrefixDNSDomain)
	idInfo = apiv1.NewID(apiv1.PrefixDNSDomain)
	idSub  = apiv1.NewID(apiv1.PrefixDNSDomain)
)

// bigTXT is a set of TXT values larger than any UDP answer.
func bigTXT() []string {
	var v []string
	for i := range 8 {
		v = append(v, strings.Repeat(string(rune('a'+i)), 300))
	}
	return v
}

// longTXT is one value split into several strings, with a backslash and
// a quote kept exactly.
var longTXT = strings.Repeat("x", 250) + `a\b"c` + strings.Repeat("é", 20)

func comZone(t testing.TB, serial uint32) *apiv1.NameserverZone {
	return makeZone(t, idCom, "example.com", serial, []string{"ns1.example.com", "ns2.example.net"},
		rs("@", apiv1.RecordA, 300, "192.0.2.1"),
		rs("@", apiv1.RecordAAAA, 300, "2001:db8::1"),
		rs("@", apiv1.RecordMX, 3600, "10 mail.example.com", "20 mail2.example.net"),
		rs("@", apiv1.RecordTXT, 300, "v=spf1 -all"),
		rs("@", apiv1.RecordCAA, 300, `0 issue "letsencrypt.org"`),
		rs("www", apiv1.RecordCNAME, 300, "web.example.com"),
		rs("web", apiv1.RecordA, 60, "192.0.2.10", "192.0.2.11"),
		rs("ns1", apiv1.RecordA, 3600, "192.0.2.53"),
		rs("ns1", apiv1.RecordAAAA, 3600, "2001:db8::53"),
		rs("mail", apiv1.RecordA, 300, "192.0.2.25"),
		rs("_sip._tcp", apiv1.RecordSRV, 300, "10 5 5060 sip.example.com"),
		rs("big", apiv1.RecordTXT, 300, bigTXT()...),
		rs("long", apiv1.RecordTXT, 300, longTXT),
		rs("*.cdn", apiv1.RecordCNAME, 300, "edge.example.net"),
		rs("*.wild", apiv1.RecordA, 120, "192.0.2.99"),
		rs("exists.wild", apiv1.RecordTXT, 300, "here"),
		rs("a.ent", apiv1.RecordTXT, 300, "deep"),
		rs("sub", apiv1.RecordNS, 3600, "ns.sub.example.com", "ns.other.example"),
		rs("ns.sub", apiv1.RecordA, 3600, "192.0.2.54"),
		rs("loop1", apiv1.RecordCNAME, 300, "loop2.example.com"),
		rs("loop2", apiv1.RecordCNAME, 300, "loop1.example.com"),
		rs("c1", apiv1.RecordCNAME, 300, "c2.example.com"),
		rs("c2", apiv1.RecordCNAME, 300, "web.example.com"),
		rs("out", apiv1.RecordCNAME, 300, "www.elsewhere.example"),
		rs("toorg", apiv1.RecordCNAME, 300, "host.example.org"),
	)
}

func orgZone(t testing.TB) *apiv1.NameserverZone {
	// ALIAS to a name in a served domain: answered from own data.
	return makeZone(t, idOrg, "example.org", 7, []string{"ns1.example.com"},
		rs("@", apiv1.RecordALIAS, 300, "web.example.com"),
		rs("host", apiv1.RecordA, 300, "198.51.100.7"),
	)
}

func infoZone(t testing.TB) *apiv1.NameserverZone {
	// ALIAS to an outside name: the resolver answers.
	return makeZone(t, idInfo, "example.info", 9, []string{"ns1.example.com"},
		rs("@", apiv1.RecordALIAS, 120, "lb.example.net"),
		rs("@", apiv1.RecordMX, 300, "0 ."),
	)
}

// subZone is a hosted child of example.com: it wins over the parent.
func subZone(t testing.TB) *apiv1.NameserverZone {
	return makeZone(t, idSub, "hosted.example.com", 3, []string{"ns1.example.com"},
		rs("@", apiv1.RecordA, 300, "203.0.113.3"),
	)
}

func tableOf(t testing.TB, zs ...*apiv1.NameserverZone) *table {
	t.Helper()
	tab := &table{zones: map[string]*entry{}}
	for _, z := range zs {
		b := zoneJSON(t, z)
		c, err := compile(z, apiv1.NameserverZoneDigest(b), int64(len(b)))
		if err != nil {
			t.Fatalf("compile %s: %v", z.Name, err)
		}
		tab.zones[z.Name+"."] = &entry{z: c}
	}
	return tab
}

// fakeResolver answers ALIAS lookups and counts them.
type fakeResolver struct {
	mu    sync.Mutex
	addrs map[string][]netip.Addr
	err   error
	calls int
}

func (f *fakeResolver) resolve(_ context.Context, network, host string) ([]netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	var out []netip.Addr
	for _, a := range f.addrs[strings.TrimSuffix(host, ".")] {
		if (network == "ip4") == a.Is4() {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f *fakeResolver) set(err error, addrs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
	f.addrs = map[string][]netip.Addr{}
	for _, a := range addrs {
		f.addrs["lb.example.net"] = append(f.addrs["lb.example.net"], netip.MustParseAddr(a))
	}
}

func (f *fakeResolver) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// startServer listens on a free loopback port with tab.
func startServer(t testing.TB, s *Server, tab *table, host string) string {
	t.Helper()
	s.setTable(tab)
	if err := s.Listen(net.JoinHostPort(host, "0")); err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(s.Close)
	ok, bound, err := s.Status()
	if !ok || err != nil {
		t.Fatalf("not listening: %v", err)
	}
	return bound
}

type qopt func(*dns.Msg)

func edns(size uint16) qopt { return func(m *dns.Msg) { m.SetEdns0(size, false) } }

// ask queries addr over network ("udp" or "tcp").
func ask(t testing.TB, addr, network, name string, qtype uint16, opts ...qopt) *dns.Msg {
	t.Helper()
	m := new(dns.Msg)
	m.SetQuestion(name, qtype)
	for _, o := range opts {
		o(m)
	}
	c := &dns.Client{Net: network, Timeout: 3 * time.Second, UDPSize: 65535}
	r, _, err := c.Exchange(m, addr)
	if err != nil {
		t.Fatalf("%s %s %s: %v", network, name, dns.TypeToString[qtype], err)
	}
	return r
}

func rcode(m *dns.Msg) string { return dns.RcodeToString[m.Rcode] }

// tclock is a settable clock safe for concurrent reads.
type tclock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *tclock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *tclock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

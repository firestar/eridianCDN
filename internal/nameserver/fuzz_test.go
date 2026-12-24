package nameserver

import (
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
)

var (
	fuzzOnce sync.Once
	fuzzSrv  *Server
)

func fuzzServer(t testing.TB) *Server {
	fuzzOnce.Do(func() {
		fr := &fakeResolver{}
		fr.set(nil, "198.51.100.80")
		fuzzSrv = &Server{Resolve: fr.resolve, RateLimit: -1}
		fuzzSrv.setTable(tableOf(t, comZone(t, 1), orgZone(t), infoZone(t), subZone(t)))
	})
	return fuzzSrv
}

// FuzzHandle feeds arbitrary bytes to the packet path: it must never
// panic (recovered panics are counted and fail here), every answer must
// be a response to the query's ID, and UDP answers fit 1232 bytes.
func FuzzHandle(f *testing.F) {
	for _, q := range []struct {
		name  string
		qtype uint16
		edns  bool
	}{
		{"example.com.", dns.TypeA, false}, {"WWW.example.com.", dns.TypeA, true}, {"big.example.com.", dns.TypeTXT, true},
		{"x.cdn.example.com.", dns.TypeANY, false}, {"www.sub.example.com.", dns.TypeA, true}, {"example.org.", dns.TypeAAAA, true},
		{"example.com.", dns.TypeAXFR, false}, {"loop1.example.com.", dns.TypeA, false}, {"nope.example.com.", dns.TypeMX, true},
	} {
		m := new(dns.Msg)
		m.SetQuestion(q.name, q.qtype)
		if q.edns {
			m.SetEdns0(4096, true)
		}
		b, _ := m.Pack()
		f.Add(b, false)
		f.Add(b, true)
	}
	f.Add([]byte{0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0}, false)
	f.Add([]byte{0, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 1, 0xc0, 0x0c, 0, 1, 0, 1}, false) // compression loop
	f.Fuzz(func(t *testing.T, pkt []byte, tcp bool) {
		s := fuzzServer(t)
		before := s.panics.Load()
		out := s.handle(pkt, netip.MustParseAddr("192.0.2.1"), tcp, make([]byte, 512))
		if s.panics.Load() != before {
			t.Fatalf("panic on %x", pkt)
		}
		if out == nil {
			return
		}
		var m dns.Msg
		if err := m.Unpack(out); err != nil {
			t.Fatalf("answer does not parse: %v", err)
		}
		if !m.Response || m.Id != uint16(pkt[0])<<8|uint16(pkt[1]) || m.RecursionAvailable {
			t.Fatalf("bad answer header %v", m.MsgHdr)
		}
		if !tcp && len(out) > MaxUDPSize {
			t.Fatalf("udp answer of %d bytes", len(out))
		}
	})
}

// BenchmarkHandle measures the packet path in-process (no sockets).
func BenchmarkHandle(b *testing.B) {
	s := fuzzServer(b)
	var pkts [][]byte
	for _, n := range []string{"example.com.", "www.example.com.", "a.b.wild.example.com.", "nope.example.com.", "example.net."} {
		m := new(dns.Msg)
		m.SetQuestion(n, dns.TypeA)
		m.SetEdns0(1232, false)
		p, _ := m.Pack()
		pkts = append(pkts, p)
	}
	from := netip.MustParseAddr("192.0.2.1")
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		buf := make([]byte, 2048)
		i := 0
		for pb.Next() {
			if s.handle(pkts[i%len(pkts)], from, false, buf) == nil {
				panic("no answer")
			}
			i++
		}
	})
}

// BenchmarkUDP measures answers over real UDP sockets on loopback. Run with
// -cpu 2 for a t3a.nano-sized machine.
func BenchmarkUDP(b *testing.B) {
	s := &Server{RateLimit: -1}
	addr := startServer(b, s, tableOf(b, comZone(b, 1)), "127.0.0.1")
	m := new(dns.Msg)
	m.SetQuestion("www.example.com.", dns.TypeA)
	pkt, _ := m.Pack()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		c, err := net.Dial("udp", addr)
		if err != nil {
			panic(err)
		}
		defer c.Close()
		buf := make([]byte, 2048)
		for pb.Next() {
			c.Write(pkt)
			c.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := c.Read(buf); err != nil {
				continue // lost on an overloaded loopback: counted as an op anyway
			}
		}
	})
}

// BenchmarkZoneMemory loads synthetic content and reports the heap it
// takes (contract limits: 1000 domains, 10000 sets per domain).
func BenchmarkZoneMemory(b *testing.B) {
	for _, size := range []struct{ domains, sets int }{{1, 10000}, {100, 100}, {1000, 20}} {
		b.Run(fmt.Sprintf("%dx%d", size.domains, size.sets), func(b *testing.B) {
			var zs []*apiv1.NameserverZone
			for d := range size.domains {
				name := "d" + strconv.Itoa(d) + ".example"
				var sets []apiv1.NameserverRecordSet
				for i := range size.sets {
					h := "h" + strconv.Itoa(i)
					switch i % 3 {
					case 0:
						sets = append(sets, rs(h, apiv1.RecordA, 300, fmt.Sprintf("10.%d.%d.%d", (i>>16)&255, (i>>8)&255, i&255)))
					case 1:
						sets = append(sets, rs(h, apiv1.RecordCNAME, 300, "h0."+name))
					default:
						sets = append(sets, rs(h, apiv1.RecordTXT, 300, "v=spf1 include:_spf.example.net ~all"))
					}
				}
				zs = append(zs, makeZone(b, apiv1.NewID(apiv1.PrefixDNSDomain), name, 1, []string{"ns1.example.net"}, sets...))
			}
			b.ResetTimer()
			for b.Loop() {
				runtime.GC()
				var m0, m1 runtime.MemStats
				runtime.ReadMemStats(&m0)
				tab := tableOf(b, zs...)
				runtime.GC()
				runtime.ReadMemStats(&m1)
				b.ReportMetric(float64(int64(m1.HeapAlloc)-int64(m0.HeapAlloc))/(1<<20), "heap-MiB")
				runtime.KeepAlive(tab)
			}
		})
	}
}

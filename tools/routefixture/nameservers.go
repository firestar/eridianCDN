package main

// -nameservers (card D6): hosted DNS domains answered by real node
// nameservers, for browser tests of the DNS console. Nothing leaves this
// host: the nodes' nameservers listen on 127.0.0.1 ports, and the
// controller's outbound DNS checks (delegation, move check, answers) go
// through a fixture resolver (dnshost.DefaultResolver) that maps each
// server's public address (203.0.113.x:53, reach role dns) to its local
// port and answers as the parent zone "test" itself. The mock DNS provider
// (dnstest, -dns) answers for route.test and example.net.
//
//	go run ./tools/routefixture -dir .fixture/route -nameservers
//
// Domains: eridian-demo.test (hosted on sfo-edge-01 and lax-edge-01,
// delegated, glue inside the domain, every record type), big-catalog.test
// (3000 records), 40 small client-NN.test domains, shop.test (hosted, the
// parent does not delegate it yet; its third nameserver sfo-edge-02 is
// unreachable from the controller) and route.test (at the Cloudflare mock,
// proxied records). example.net stays at a second Cloudflare mock provider
// for the move wizard. A registrar endpoint changes what the parent lists:
//
//	curl -X POST 'http://127.0.0.1:<port>/registrar?domain=example.net&ns=ns1.eridian-demo.test,ns2.eridian-demo.test'

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/dnshost"
)

var nsFlag = flag.Bool("nameservers", false, "also run node nameservers with hosted DNS domains, a fake parent zone and a registrar endpoint (implies -dns)")

// parentAddr is the fake parent zone server ("test" and every other parent).
const parentAddr = "192.0.2.253:53"

// fakeNet is the fixture's view of public DNS.
type fakeNet struct {
	mu        sync.Mutex
	ports     map[string]string   // public ip:53 -> local listener
	delegated map[string][]string // domain -> NS names the parent lists
	hosts     map[string]string   // NS name -> public IPv4 (glue)
}

var fnet = &fakeNet{ports: map[string]string{}, delegated: map[string][]string{}, hosts: map[string]string{}}

// installResolver points the controller's DNS checks at the fixture.
func installResolver() {
	dnshost.DefaultResolver = func() *dnshost.Resolver {
		return &dnshost.Resolver{
			Exchange: fnet.exchange,
			Parent: func(context.Context, string) (string, []string, error) {
				return "test", []string{parentAddr}, nil
			},
			LookupHost: func(_ context.Context, h string) ([]string, error) {
				fnet.mu.Lock()
				defer fnet.mu.Unlock()
				if ip, ok := fnet.hosts[strings.TrimSuffix(h, ".")]; ok {
					return []string{ip}, nil
				}
				return nil, fmt.Errorf("no such host %s", h)
			},
			Timeout: 2 * time.Second,
		}
	}
}

func (f *fakeNet) exchange(ctx context.Context, network, addr string, msg []byte) ([]byte, error) {
	if addr == parentAddr {
		return f.parent(msg)
	}
	f.mu.Lock()
	local, ok := f.ports[addr]
	f.mu.Unlock()
	if !ok {
		<-time.After(300 * time.Millisecond)
		return nil, fmt.Errorf("read udp %s: i/o timeout", addr)
	}
	return realExchange(ctx, network, local, msg)
}

// parent answers NS queries for delegated domains with glue (no AA, like a
// referral) and nothing else.
func (f *fakeNet) parent(msg []byte) ([]byte, error) {
	var q dnsmessage.Message
	if err := q.Unpack(msg); err != nil || len(q.Questions) == 0 {
		return nil, errors.New("bad query")
	}
	qq := q.Questions[0]
	name := strings.TrimSuffix(strings.ToLower(qq.Name.String()), ".")
	ans := dnsmessage.Message{Header: dnsmessage.Header{ID: q.Header.ID, Response: true}, Questions: q.Questions}
	f.mu.Lock()
	nss := f.delegated[name]
	if qq.Type == dnsmessage.TypeNS {
		for _, ns := range nss {
			nn := dnsmessage.MustNewName(ns + ".")
			ans.Authorities = append(ans.Authorities, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: qq.Name, Class: dnsmessage.ClassINET, TTL: 3600},
				Body: &dnsmessage.NSResource{NS: nn}})
			if ip, ok := f.hosts[ns]; ok && strings.HasSuffix(ns, "."+name) {
				a := netip.MustParseAddr(ip).As4()
				ans.Additionals = append(ans.Additionals, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: nn, Class: dnsmessage.ClassINET, TTL: 3600},
					Body: &dnsmessage.AResource{A: a}})
			}
		}
	}
	f.mu.Unlock()
	return ans.Pack()
}

// realExchange sends msg to addr over network and reads one answer.
func realExchange(ctx context.Context, network, addr string, msg []byte) ([]byte, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	if network == "udp" {
		if _, err := c.Write(msg); err != nil {
			return nil, err
		}
		buf := make([]byte, 65535)
		n, err := c.Read(buf)
		if err != nil {
			return nil, err
		}
		return buf[:n], nil
	}
	if _, err := c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(msg))), msg...)); err != nil {
		return nil, err
	}
	var l [2]byte
	if _, err := io.ReadFull(c, l[:]); err != nil {
		return nil, err
	}
	out := make([]byte, binary.BigEndian.Uint16(l[:]))
	_, err = io.ReadFull(c, out)
	return out, err
}

// setupNameservers turns the nameserver on for some nodes and creates the
// domains. idx are the indexes of nodes in nodes (edge public address
// 203.0.113.<11+i>).
func setupNameservers(c *client, nodes []*node, listens map[string]string, next func() string, mock *dnstest.Server, cf apiv1.DNSProvider) string {
	fnet.mu.Lock()
	mockAddr := mock.DNSAddr()
	for i, ns := range []string{"ns1.route.test", "ns2.route.test", "ns1.example.net", "ns2.example.net"} {
		ip := fmt.Sprintf("198.51.100.%d", 201+i)
		fnet.hosts[ns] = ip
		fnet.ports[ip+":53"] = mockAddr
	}
	fnet.delegated["route.test"] = []string{"ns1.route.test", "ns2.route.test"}
	fnet.delegated["example.net"] = []string{"ns1.example.net", "ns2.example.net"}
	fnet.mu.Unlock()

	type nsNode struct {
		i      int
		public string // "" = no public name (a problem in the console)
	}
	plan := []nsNode{{0, "ns1.eridian-demo.test"}, {2, "ns2.eridian-demo.test"}, {1, "ns3.eridian-demo.test"}, {3, ""}}
	for _, p := range plan {
		n := nodes[p.i]
		listen := next()
		ip := fmt.Sprintf("203.0.113.%d", 11+p.i)
		role := apiv1.ReachRoleEdgeHTTP
		if !strings.Contains(strings.Join(n.roles, ","), "edge") {
			role = apiv1.ReachRoleLookupHTTP
		}
		addrs := []apiv1.ReachAddress{{Role: role, LAN: listens[n.name], Public: ip + ":80"}}
		if p.public != "" {
			addrs = append(addrs, apiv1.ReachAddress{Role: apiv1.ReachRoleDNS, LAN: listen, Public: ip + ":53"})
		}
		var rs struct {
			Record struct {
				Revision uint64 `json:"revision"`
			} `json:"record"`
		}
		c.mustDo("GET", "/api/v1/nodes/"+n.id+"/reach", nil, &rs)
		var rh map[string]string
		if rs.Record.Revision > 0 {
			rh = map[string]string{"If-Match": apiv1.ETag(rs.Record.Revision)}
		}
		must(c.do("PUT", "/api/v1/nodes/"+n.id+"/reach", apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest, Addresses: addrs}, nil, rh))
		vals := map[string]json.RawMessage{apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`), apiv1.NodeKeyNameserverListen: mustJSON(listen)}
		if p.public != "" {
			vals[apiv1.NodeKeyNameserverPublicName] = mustJSON(p.public)
		}
		var cur apiv1.NodeAgentSettings
		c.mustDo("GET", "/api/v1/nodes/"+n.id+"/agent-settings", nil, &cur)
		var hdr map[string]string
		if cur.Override.Revision > 0 {
			hdr = map[string]string{"If-Match": apiv1.ETag(cur.Override.Revision)}
		}
		must(c.do("PUT", "/api/v1/nodes/"+n.id+"/agent-settings", apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: vals}, nil, hdr))
		fnet.mu.Lock()
		fnet.ports[ip+":53"] = listen
		if p.public != "" {
			fnet.hosts[p.public] = ip
		}
		fnet.mu.Unlock()
	}
	// Wait until the nameserver nodes report the feature with the settings.
	want := []string{nodes[0].id, nodes[2].id, nodes[1].id}
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(time.Second) {
		var l apiv1.DNSNameserverList
		c.mustDo("GET", "/api/v1/dns/nameservers", nil, &l)
		ready := 0
		for _, s := range l.Items {
			for _, id := range want {
				if s.NodeID == id && s.Supported && s.Enabled && s.PublicName != "" && s.Report != nil && s.Report.Listening {
					ready++
				}
			}
		}
		if ready == len(want) {
			break
		}
		if time.Now().After(deadline) {
			log.Fatalf("nameservers not ready (%d of %d listening)", ready, len(want))
		}
	}
	fnet.mu.Lock()
	fnet.delegated["eridian-demo.test"] = []string{"ns1.eridian-demo.test", "ns2.eridian-demo.test"}
	fnet.mu.Unlock()

	hosted := func(name string, ns ...string) apiv1.DNSDomain {
		var d apiv1.DNSDomain
		c.mustDo("POST", "/api/v1/dns/domains", apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: name,
			Backend: apiv1.DNSBackendEridian, NameserverNodeIDs: ns}, &d)
		return d
	}
	apply := func(d *apiv1.DNSDomain, comment string, changes []apiv1.DNSChange) {
		for len(changes) > 0 {
			n := min(len(changes), apiv1.MaxDNSChanges)
			var res apiv1.DNSChangeResult
			c.mustDo("POST", "/api/v1/dns/domains/"+d.ID+"/changes", apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet,
				ExpectedRevision: d.Revision, Changes: changes[:n], Comment: comment}, &res)
			d.Revision = res.Revision
			changes = changes[n:]
		}
	}
	up := func(name string, t apiv1.RecordType, ttl int, v ...string) apiv1.DNSChange {
		return apiv1.DNSChange{Op: apiv1.DNSUpsert, Name: name, Type: t, TTL: ttl, Values: v}
	}
	ids := []string{nodes[0].id, nodes[2].id}
	demo := hosted("eridian-demo.test", ids...)
	apply(&demo, "fixture: first records", []apiv1.DNSChange{
		up("@", apiv1.RecordA, 300, "203.0.113.11", "203.0.113.13"),
		up("www", apiv1.RecordCNAME, 3600, "eridian-demo.test"),
		up("cdn", apiv1.RecordCNAME, 300, "cdn.route.test"),
		up("@", apiv1.RecordMX, 3600, "10 mail.example.net", "20 backup-mail.example.net"),
		up("@", apiv1.RecordTXT, 3600, "v=spf1 include:mail.example.net -all"),
		up("_dmarc", apiv1.RecordTXT, 3600, "v=DMARC1; p=quarantine"),
		up("@", apiv1.RecordCAA, 3600, `0 issue "letsencrypt.org"`),
		up("_sip._tcp", apiv1.RecordSRV, 3600, "10 5 5060 sip.example.net"),
		up("status", apiv1.RecordA, 60, "203.0.113.80"),
		up("v6", apiv1.RecordAAAA, 300, "2001:db8::80"),
		up("*.preview", apiv1.RecordA, 300, "203.0.113.90"),
		up("lab", apiv1.RecordNS, 3600, "ns1.example.net"),
	})
	apply(&demo, "fixture: point status at the new host", []apiv1.DNSChange{up("status", apiv1.RecordA, 60, "203.0.113.81")})
	big := hosted("big-catalog.test", ids...)
	var many []apiv1.DNSChange
	for i := range 3000 {
		many = append(many, up(fmt.Sprintf("host-%04d", i), apiv1.RecordA, 300, fmt.Sprintf("10.%d.%d.%d", i/65536, (i/256)%256, i%256)))
	}
	apply(&big, "fixture: 3000 hosts", many)
	for i := range 40 {
		ns := ids
		if i%3 == 0 {
			ns = ids[:1] // fewer than two: a warning
		}
		d := hosted(fmt.Sprintf("client-%02d.test", i+1), ns...)
		apply(&d, "", []apiv1.DNSChange{up("www", apiv1.RecordA, 0, fmt.Sprintf("203.0.113.%d", 100+i))})
	}
	shop := hosted("shop.test", append(slices.Clone(ids), nodes[1].id)...)
	apply(&shop, "", []apiv1.DNSChange{up("@", apiv1.RecordA, 0, "203.0.113.70"), up("www", apiv1.RecordCNAME, 0, "shop.test")})
	// sfo-edge-02 (ns3) answers on its port, but the controller cannot reach
	// its public address: checks show it unreachable.
	fnet.mu.Lock()
	delete(fnet.ports, "203.0.113.12:53")
	fnet.mu.Unlock()

	// route.test at the Cloudflare mock: one proxied and one DNS-only record.
	t := true
	f := false
	mock.SetRecord("www.route.test", "A", 300, "203.0.113.30")
	mock.SetFeature("www.route.test", "A", dnstest.Feature{Proxied: &t})
	mock.SetRecord("mail.route.test", "A", 3600, "203.0.113.25")
	mock.SetFeature("mail.route.test", "A", dnstest.Feature{Proxied: &f})
	mock.SetRecord("route.test", "MX", 3600, "10 mail.route.test")
	var rd apiv1.DNSDomain
	c.mustDo("POST", "/api/v1/dns/domains", apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: "route.test",
		Backend: apiv1.DNSBackendProvider, ProviderID: cf.ID}, &rd)
	// example.net stays at a Cloudflare provider for the move wizard.
	mock.SetRecord("example.net", "A", 300, "203.0.113.40")
	mock.SetFeature("example.net", "A", dnstest.Feature{Proxied: &t})
	mock.SetRecord("www.example.net", "CNAME", 300, "example.net")
	mock.SetFeature("www.example.net", "CNAME", dnstest.Feature{Proxied: &t})
	mock.SetRecord("example.net", "MX", 3600, "10 mail.example.net")
	mock.SetRecord("mail.example.net", "A", 3600, "203.0.113.41")
	mock.SetRecord("example.net", "TXT", 3600, "v=spf1 mx -all")

	// The registrar: change what the parent lists for a domain.
	addr := next()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /registrar", func(w http.ResponseWriter, r *http.Request) {
		dom := strings.ToLower(r.URL.Query().Get("domain"))
		var ns []string
		for _, n := range strings.Split(r.URL.Query().Get("ns"), ",") {
			if n = strings.TrimSpace(strings.TrimSuffix(n, ".")); n != "" {
				ns = append(ns, strings.ToLower(n))
			}
		}
		fnet.mu.Lock()
		fnet.delegated[dom] = ns
		fnet.mu.Unlock()
		fmt.Fprintf(w, "%s now delegated to %v\n", dom, ns)
	})
	// The DNS provider mock: refuse writes (?deny=1|0), or change a set as
	// another client would just before the next write (?name=&type=&value=),
	// so a change set of a provider domain stops part way.
	mux.HandleFunc("POST /provider/deny", func(w http.ResponseWriter, r *http.Request) {
		mock.DenyWrites(r.URL.Query().Get("deny") == "1")
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("POST /provider/concurrent", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mock.ConcurrentChange(q.Get("name"), q.Get("type"), 300, q["value"]...)
		fmt.Fprintln(w, "ok")
	})
	go func() {
		if err := (&http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}).ListenAndServe(); err != nil {
			log.Printf("registrar: %v", err)
		}
	}()
	return addr
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	must(err)
	return b
}

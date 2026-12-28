//go:build linux

package main

// Flow 19 helpers: the lab around the cluster (fake parent zone, address
// map for the lab controller, DNS provider mock, HTTPS proxy for stock
// binaries), DNS queries, nameserver switches and an MCP stdio client.

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns/dnstest"
)

// beforeController runs in setup just before the controller starts.
var beforeController func(c *cluster)

// dnsLab is what flow 19 adds around the cluster.
type dnsLab struct {
	mu        sync.Mutex
	path      string              // address map read by dnsctl
	parent    string              // fake parent zone server
	ports     map[string]string   // public ip:53 -> loopback listener
	hosts     map[string]string   // nameserver name -> public IP
	delegated map[string][]string // domain -> NS names the parent lists

	cf    *dnstest.Server // the DNS provider mock (Cloudflare API and its nameserver)
	cfURL string
}

func (l *dnsLab) write() {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, _ := json.MarshalIndent(map[string]any{"parent": l.parent, "ports": l.ports, "hosts": l.hosts}, "", "  ")
	must(os.WriteFile(l.path, b, 0o600))
}

// delegate makes the fake parent list ns for domain.
func (l *dnsLab) delegate(domain string, ns ...string) {
	l.mu.Lock()
	l.delegated[domain] = ns
	l.mu.Unlock()
}

// startDNSLab starts the lab and makes ctlBin (dnsctl) the controller.
func (c *cluster) startDNSLab(ctlBin string) {
	l := &dnsLab{path: filepath.Join(c.dir, "dnsmap.json"), ports: map[string]string{}, hosts: map[string]string{}, delegated: map[string][]string{}}
	l.parent = c.nextAddr()
	l.serveParent()
	cfDNS, cfHTTP := c.nextAddr(), c.nextAddr()
	l.cf = dnstest.NewOn(tb{}, cfDNS, cfHTTP, "moved.flow.test", autoProvider)
	l.cfURL = "http://" + cfHTTP
	for i, ns := range []string{"ns1.cfmock.test", "ns2.cfmock.test"} {
		ip := fmt.Sprintf("127.0.1.%d", 201+i)
		l.hosts[ns] = ip
		l.ports[ip+":53"] = l.cf.DNSAddr()
	}
	l.delegate("moved.flow.test", "ns1.cfmock.test", "ns2.cfmock.test")
	l.write()
	c.ctl.bin = ctlBin
	c.ctl.env = []string{"FLOW_DNS_MAP=" + l.path, "FLOW_DNS_PROVIDER_URL=" + l.cfURL}
	c.dns = l
}

// serveParent answers NS queries of delegated domains as a referral with
// glue, DS with nothing, everything else REFUSED.
func (l *dnsLab) serveParent() {
	h := dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		if len(r.Question) != 1 {
			m.Rcode = dns.RcodeFormatError
			w.WriteMsg(m)
			return
		}
		q := r.Question[0]
		name := strings.TrimSuffix(strings.ToLower(q.Name), ".")
		l.mu.Lock()
		nss, ok := l.delegated[name]
		switch {
		case ok && q.Qtype == dns.TypeNS:
			for _, ns := range nss {
				m.Ns = append(m.Ns, &dns.NS{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: 3600}, Ns: ns + "."})
				if ip, ok := l.hosts[ns]; ok && strings.HasSuffix(ns, "."+name) {
					m.Extra = append(m.Extra, &dns.A{Hdr: dns.RR_Header{Name: ns + ".", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 3600}, A: net.ParseIP(ip)})
				}
			}
		case ok:
		default:
			m.Rcode = dns.RcodeRefused
		}
		l.mu.Unlock()
		w.WriteMsg(m)
	})
	pc, err := net.ListenPacket("udp", l.parent)
	must(err)
	ln, err := net.Listen("tcp", l.parent)
	must(err)
	us, ts := &dns.Server{PacketConn: pc, Handler: h}, &dns.Server{Listener: ln, Handler: h}
	go us.ActivateAndServe()
	go ts.ActivateAndServe()
	testServers = append(testServers, func() { us.Shutdown(); ts.Shutdown() })
}

// ---- DNS queries ----

// ask sends one query to addr over udp or tcp (from: source address).
func ask53(addr, network, name string, qtype uint16, opt ...func(*dns.Msg)) (*dns.Msg, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), qtype)
	m.RecursionDesired = false
	for _, o := range opt {
		o(m)
	}
	cl := &dns.Client{Net: network, Timeout: 2 * time.Second}
	r, _, err := cl.Exchange(m, addr)
	return r, err
}

// values are the answer values of type qtype at name (CNAMEs followed in
// the answer section), as strings.
func values(r *dns.Msg, qtype uint16) []string {
	if r == nil {
		return nil
	}
	var out []string
	for _, rr := range r.Answer {
		if rr.Header().Rrtype != qtype {
			continue
		}
		switch x := rr.(type) {
		case *dns.A:
			out = append(out, x.A.String())
		case *dns.AAAA:
			out = append(out, x.AAAA.String())
		case *dns.TXT:
			out = append(out, wireText(strings.Join(x.Txt, "")))
		case *dns.NS:
			out = append(out, strings.TrimSuffix(x.Ns, "."))
		case *dns.CNAME:
			out = append(out, strings.TrimSuffix(x.Target, "."))
		case *dns.MX:
			out = append(out, fmt.Sprintf("%d %s", x.Preference, strings.TrimSuffix(x.Mx, ".")))
		default:
			out = append(out, rr.String())
		}
	}
	slices.Sort(out)
	return out
}
// wireText undoes miekg/dns's presentation escapes of TXT strings (\X and
// \DDD), giving the bytes on the wire.
func wireText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if i+3 < len(s) && isDigit(s[i+1]) && isDigit(s[i+2]) && isDigit(s[i+3]) {
				b.WriteByte((s[i+1]-'0')*100 + (s[i+2]-'0')*10 + s[i+3] - '0')
				i += 3
				continue
			}
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func soaSerial(r *dns.Msg) uint32 {
	if r == nil {
		return 0
	}
	for _, rr := range append(slices.Clone(r.Answer), r.Ns...) {
		if s, ok := rr.(*dns.SOA); ok {
			return s.Serial
		}
	}
	return 0
}

func short(r *dns.Msg, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	if r == nil {
		return "no answer"
	}
	var a []string
	for _, rr := range r.Answer {
		a = append(a, strings.ReplaceAll(rr.String(), "\t", " "))
	}
	return fmt.Sprintf("%s aa=%t ra=%t tc=%t [%s]", dns.RcodeToString[r.Rcode], r.Authoritative, r.RecursionAvailable, r.Truncated, strings.Join(a, "; "))
}

// ---- nameservers ----

// nsNode is a node with its nameserver on.
type nsNode struct {
	n                    *node
	name, listen, public string // public name, loopback listener, public IP
}

// setReach replaces the node's reach addresses of the roles in addrs.
func (c *cluster) setReach(n *node, addrs ...apiv1.ReachAddress) {
	var cur struct {
		Record struct {
			Revision  uint64               `json:"revision"`
			Addresses []apiv1.ReachAddress `json:"addresses"`
		} `json:"record"`
	}
	c.owner.must("GET", "/api/v1/nodes/"+n.id+"/reach", nil, &cur)
	keep := slices.DeleteFunc(cur.Record.Addresses, func(a apiv1.ReachAddress) bool {
		return slices.ContainsFunc(addrs, func(b apiv1.ReachAddress) bool { return a.Role == b.Role })
	})
	c.owner.mustRev("PUT", "/api/v1/nodes/"+n.id+"/reach", cur.Record.Revision,
		apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest, Addresses: append(keep, addrs...)}, nil)
	c.changed()
}

// agentSettings writes the node's own settings values (merged into its
// record), the way the console's server settings do; query is added to the
// path (?confirm_nameserver=true).
func (c *cluster) agentSettings(n *node, query string, vals map[string]any) (int, string) {
	var cur apiv1.NodeAgentSettings
	c.owner.must("GET", "/api/v1/nodes/"+n.id+"/agent-settings", nil, &cur)
	out := map[string]json.RawMessage{}
	for k, v := range cur.Override.Values {
		out[k] = v
	}
	for k, v := range vals {
		if v == nil {
			delete(out, k)
			continue
		}
		b, _ := json.Marshal(v)
		out[k] = b
	}
	return c.owner.call("PUT", "/api/v1/nodes/"+n.id+"/agent-settings"+query, cur.Override.Revision,
		apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: out}, nil)
}

// enableNS turns the nameserver of n on (public name, a loopback port) and
// gives it a reach address of role dns (public ip:53, mapped to the port).
// Without a public name the server is left to the automatic names (19a).
func (c *cluster) enableNS(n *node, public, ip string) *nsNode {
	s := &nsNode{n: n, name: public, listen: c.nextAddr(), public: ip}
	c.setReach(n, apiv1.ReachAddress{Role: apiv1.ReachRoleDNS, LAN: s.listen, Public: ip + ":53"})
	vals := map[string]any{apiv1.NodeKeyNameserverEnabled: true, apiv1.NodeKeyNameserverListen: s.listen}
	if public != "" {
		vals[apiv1.NodeKeyNameserverPublicName] = public
	}
	if code, body := c.agentSettings(n, "", vals); code != 200 {
		must(fmt.Errorf("nameserver settings of %s: %d %s", n.name, code, body))
	}
	l := c.dns
	l.mu.Lock()
	l.ports[ip+":53"] = s.listen
	if public != "" {
		l.hosts[public] = ip
	}
	l.mu.Unlock()
	l.write()
	return s
}

// nameserver is the controller's view of n.
func (c *cluster) nameserver(n *node) apiv1.DNSNameserver {
	var l apiv1.DNSNameserverList
	c.owner.must("GET", "/api/v1/dns/nameservers", nil, &l)
	for _, s := range l.Items {
		if s.NodeID == n.id {
			return s
		}
	}
	return apiv1.DNSNameserver{}
}

func (c *cluster) listening(s *nsNode) bool {
	v := c.nameserver(s.n)
	return v.Supported && v.Enabled && v.Report != nil && v.Report.Listening
}

// ---- domains ----

func (c *cluster) domain(id string) (d apiv1.DNSDomain) {
	c.owner.must("GET", "/api/v1/dns/domains/"+id, nil, &d)
	return d
}

// applyDNS applies changes to d (refreshed) and returns the result.
func (c *cluster) applyDNS(d *apiv1.DNSDomain, comment string, changes ...apiv1.DNSChange) apiv1.DNSChangeResult {
	*d = c.domain(d.ID)
	var res apiv1.DNSChangeResult
	c.owner.must("POST", "/api/v1/dns/domains/"+d.ID+"/changes", apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, ExpectedRevision: d.Revision,
		Changes: changes, Comment: comment}, &res)
	*d = c.domain(d.ID)
	return res
}

func upsert(name string, t apiv1.RecordType, ttl int, v ...string) apiv1.DNSChange {
	return apiv1.DNSChange{Op: apiv1.DNSUpsert, Name: name, Type: t, TTL: ttl, Values: v}
}

// serves reports whether every server answers name/qtype with want and
// serial over UDP and TCP; the evidence names each answer.
func serves(ss []*nsNode, name string, qtype uint16, serial uint32, want ...string) (bool, string) {
	slices.Sort(want)
	ok := true
	var ev []string
	for _, s := range ss {
		for _, network := range []string{"udp", "tcp"} {
			r, err := ask53(s.listen, network, name, qtype)
			sr, _ := ask53(s.listen, network, name[strings.Index(name, ".")+1:], dns.TypeSOA)
			got := values(r, qtype)
			good := err == nil && r.Rcode == dns.RcodeSuccess && r.Authoritative && slices.Equal(got, want) && (serial == 0 || soaSerial(sr) == serial)
			ok = ok && good
			ev = append(ev, fmt.Sprintf("%s/%s %v serial %d", s.name, network, got, soaSerial(sr)))
		}
	}
	return ok, strings.Join(ev, ", ")
}

// alert returns the newest alert with key, or nil.
func (c *cluster) alert(key string) *apiv1.Alert {
	var page struct {
		Items []apiv1.Alert `json:"items"`
	}
	c.owner.must("GET", "/api/v1/alerts?source=dns&limit=200", nil, &page)
	for i := range page.Items {
		if page.Items[i].Key == key {
			return &page.Items[i]
		}
	}
	return nil
}

// rss is the resident memory of a node process in KiB.
func rss(p *proc) int {
	if p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", p.cmd.Process.Pid))
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "VmRSS:"); ok {
			n, _ := strconv.Atoi(strings.Fields(v)[0])
			return n
		}
	}
	return 0
}

// ---- MCP ----

// mcpClient starts `eridian mcp stdio` with a new API credential, the way
// docs/mcp-clients configure it.
func (c *cluster) mcpClient(perms ...string) *mcp.ClientSession {
	var out apiv1.APICredentialSecret
	c.owner.must("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
		Name: "flow dns agent", Permissions: perms, ExpiresInDays: 1, Password: password}, &out)
	addSecret("API credential", out.Token)
	f := filepath.Join(c.dir, "mcp.credential")
	must(os.WriteFile(f, []byte(out.Token+"\n"), 0o600))
	lf, err := os.OpenFile(filepath.Join(c.dir, "mcp-stdio.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	must(err)
	cmd := exec.Command(c.bin, "mcp", "stdio")
	cmd.Env = append(os.Environ(), "ERIDIAN_API_URL="+c.api, "ERIDIAN_API_CREDENTIAL_FILE="+f)
	cmd.Stderr = lf
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "flowtestnet", Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	must(err)
	c.closers = append(c.closers, func() { cs.Close(); lf.Close() })
	return cs
}

// tool calls an MCP tool and decodes its structured result into out.
func tool(cs *mcp.ClientSession, name string, args map[string]any, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err
	}
	var text string
	for _, ct := range res.Content {
		if t, ok := ct.(*mcp.TextContent); ok {
			text += t.Text
		}
	}
	if res.IsError {
		return fmt.Errorf("%s: %s", name, text)
	}
	b := []byte(text)
	if res.StructuredContent != nil {
		b, _ = json.Marshal(res.StructuredContent)
	}
	return json.Unmarshal(b, out)
}

// ---- stock binaries and the Cloudflare API (flow 19u) ----

// startProviderProxy serves the DNS provider mock as api.cloudflare.com
// through an HTTPS proxy only the controller uses (HTTPS_PROXY), with a
// lab CA the controller trusts (SSL_CERT_FILE). Any other host is refused,
// so nothing leaves 127.0.0.1.
func (c *cluster) startProviderProxy() {
	l := &dnsLab{ports: map[string]string{}, hosts: map[string]string{}, delegated: map[string][]string{}}
	cfDNS, cfHTTP, proxy := c.nextAddr(), c.nextAddr(), c.nextAddr()
	l.cf = dnstest.NewOn(tb{}, cfDNS, cfHTTP, "cfzone.flow.test")
	l.cfURL = "http://" + cfHTTP
	c.dns = l
	chain, key := c.ca.Pair(tb{}, time.Now().Add(-time.Hour), 30*24*time.Hour, "api.cloudflare.com")
	cert, err := tls.X509KeyPair([]byte(chain), []byte(key))
	must(err)
	caFile := filepath.Join(c.dir, "lab-ca.pem")
	must(os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.ca.DER}), 0o644))
	target, _ := url.Parse(l.cfURL)
	rp := httputil.NewSingleHostReverseProxy(target)
	inner := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/cf" + strings.TrimPrefix(r.URL.Path, "/client/v4")
		r.Host = target.Host
		rp.ServeHTTP(w, r)
	}), TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	tlsConns := make(chan net.Conn)
	ln := &chanListener{c: tlsConns, done: make(chan struct{})}
	go inner.ServeTLS(ln, "", "")
	outer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "api.cloudflare.com:443" {
			http.Error(w, "flow proxy: only api.cloudflare.com", http.StatusForbidden)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		if buf.Reader.Buffered() > 0 {
			conn.Close()
			return
		}
		select {
		case tlsConns <- conn:
		case <-ln.done:
			conn.Close()
		}
	})}
	pl, err := net.Listen("tcp", proxy)
	must(err)
	go outer.Serve(pl)
	testServers = append(testServers, func() { outer.Close(); ln.Close(); inner.Close() })
	c.ctl.env = []string{"HTTPS_PROXY=http://" + proxy, "SSL_CERT_FILE=" + caFile}
}

// chanListener hands proxied connections to the TLS server.
type chanListener struct {
	c    chan net.Conn
	done chan struct{}
	once sync.Once
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.c:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *chanListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *chanListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// cfRecords lists the mock's records of zone as sorted lines (the provider
// state flow 19u compares).
func cfRecords(l *dnsLab, zone string) []string {
	req, _ := http.NewRequest("GET", l.cfURL+"/cf/zones/cfzone-"+zone+"/dns_records?per_page=500", nil)
	req.Header.Set("Authorization", "Bearer "+l.cf.CloudflareToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return []string{"error: " + err.Error()}
	}
	defer res.Body.Close()
	var page struct {
		Result []map[string]any `json:"result"`
	}
	json.NewDecoder(res.Body).Decode(&page)
	var out []string
	for _, r := range page.Result {
		out = append(out, fmt.Sprintf("%v %v %v %v ttl=%v proxied=%v comment=%v", r["id"], r["name"], r["type"], r["content"], r["ttl"], r["proxied"], r["comment"]))
	}
	slices.Sort(out)
	return out
}

func cfWrites(l *dnsLab) int {
	return l.cf.Calls("cf.create") + l.cf.Calls("cf.patch") + l.cf.Calls("cf.delete")
}

// Package dnstest mocks DNS providers for ACME DNS-01 tests (card PD5):
// one authoritative DNS server (UDP and TCP, TXT answers, RFC 2136
// updates verified with TSIG) and HTTP mocks of the Cloudflare, Route 53,
// Azure DNS and Google Cloud DNS APIs, all writing the same in-memory
// records. Managed zone DNS (v41) adds A/AAAA record sets on every kind
// (list, create, replace, delete; Address, SetAddress, SetFailing).
// Credentials are checked like the real services do (bearer tokens,
// SigV4, OAuth). No network beyond loopback.
package dnstest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"eridian/internal/acmedns"
)

// Server is the mock.
type Server struct {
	t   TB
	srv *httptest.Server
	udp net.PacketConn
	tcp net.Listener

	// Zones served (apex names).
	Zones []string
	// Lag delays when a written record becomes visible over DNS
	// (propagation).
	Lag time.Duration

	// Credentials the mocks accept.
	CloudflareToken string
	// CloudflareAccountToken makes the token behave like an account-owned
	// token: /user/tokens/verify refuses it, zone calls accept it.
	CloudflareAccountToken   bool
	AWSKeyID, AWSSecret      string
	AzureTenant, AzureClient string
	AzureSecret, AzureSub    string
	AzureRG                  string
	GoogleProject            string
	GoogleSA                 []byte // service account JSON
	TSIGName                 string
	TSIGSecret               []byte

	googleKey *rsa.PrivateKey

	mu      sync.Mutex
	recs    map[string][]rec // fqdn (no dot) -> TXT values
	addrs   map[string][]rec // "<type> <fqdn>" -> A/AAAA values (managed zone DNS, v41)
	failing bool
	n       int
	calls   map[string]int
	changes map[string]int // route53 change id -> polls left
}

type rec struct {
	id      string
	value   string
	ttl     int
	at      time.Time
	comment string
}

// TB is what the mock needs of a test (testing.TB satisfies it; browser
// fixtures supply their own).
type TB interface {
	Helper()
	Fatal(args ...any)
	Cleanup(func())
}

// New starts the mock (stopped at cleanup) serving zones.
func New(t TB, zones ...string) *Server { return NewOn(t, "", "", zones...) }

// NewOn starts the mock with its nameserver (UDP and TCP) on dnsAddr and
// its provider APIs on httpAddr (host:port; empty: loopback ports). The
// PD6 private-controller lab serves it on its public network.
func NewOn(t TB, dnsAddr, httpAddr string, zones ...string) *Server {
	t.Helper()
	if len(zones) == 0 {
		zones = []string{"example.com"}
	}
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	s := &Server{t: t, Zones: zones, recs: map[string][]rec{}, addrs: map[string][]rec{}, calls: map[string]int{}, changes: map[string]int{},
		CloudflareToken: "cf-test-token-0123456789", AWSKeyID: "AKIATESTKEY000000001", AWSSecret: "aws-test-secret/abc+def",
		AzureTenant: "00000000-0000-0000-0000-0000000000aa", AzureClient: "00000000-0000-0000-0000-0000000000bb", AzureSecret: "azure-secret~1",
		AzureSub: "00000000-0000-0000-0000-0000000000cc", AzureRG: "dns-rg", GoogleProject: "dns-proj",
		TSIGName: "acme-update.", TSIGSecret: []byte("0123456789abcdef0123456789abcdef"), googleKey: key}
	s.GoogleSA, _ = json.Marshal(map[string]string{"type": "service_account", "project_id": s.GoogleProject,
		"client_email": "acme@dns-proj.iam.gserviceaccount.com", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))})
	if httpAddr == "" {
		s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	} else {
		ln, err := net.Listen("tcp", httpAddr)
		if err != nil {
			t.Fatal(err)
		}
		s.srv = httptest.NewUnstartedServer(http.HandlerFunc(s.serveHTTP))
		s.srv.Listener.Close()
		s.srv.Listener = ln
		s.srv.Start()
	}
	t.Cleanup(s.srv.Close)
	if dnsAddr == "" {
		dnsAddr = "127.0.0.1:0"
	}
	var err error
	if s.udp, err = net.ListenPacket("udp", dnsAddr); err != nil {
		t.Fatal(err)
	}
	if s.tcp, err = net.Listen("tcp", s.udp.LocalAddr().String()); err != nil {
		if s.tcp, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { s.udp.Close(); s.tcp.Close() })
	go s.serveUDP()
	go s.serveTCP()
	return s
}

// DNSAddr is the UDP nameserver address (host:port).
func (s *Server) DNSAddr() string { return s.udp.LocalAddr().String() }

// TCPAddr is the TCP address (RFC 2136 updates).
func (s *Server) TCPAddr() string { return s.tcp.Addr().String() }

// Endpoints point acmedns at the mocks.
func (s *Server) Endpoints() acmedns.Endpoints {
	u := s.srv.URL
	return acmedns.Endpoints{Cloudflare: u + "/cf", Route53: u + "/r53", AzureLogin: u + "/aad", AzureARM: u + "/arm",
		GoogleToken: u + "/gtoken", GoogleDNS: u + "/gdns"}
}

// Credential returns the stored-credential data for kind (dns.<kind>).
func (s *Server) Credential(kind string) map[string]string {
	switch kind {
	case "cloudflare":
		return map[string]string{"api_token": s.CloudflareToken}
	case "route53":
		return map[string]string{"access_key_id": s.AWSKeyID, "secret_access_key": s.AWSSecret}
	case "azure_dns":
		return map[string]string{"tenant_id": s.AzureTenant, "client_id": s.AzureClient, "client_secret": s.AzureSecret}
	case "google_dns":
		return map[string]string{"service_account_json": string(s.GoogleSA)}
	case "rfc2136":
		return map[string]string{"tsig_secret": base64.StdEncoding.EncodeToString(s.TSIGSecret)}
	}
	return nil
}

// Calls returns how often an operation ran ("cf.create", "r53.change",
// "rfc2136.update", ...).
func (s *Server) Calls(op string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls[op] }

func (s *Server) count(op string) { s.calls[op]++ }

func norm(name string) string { return strings.TrimSuffix(strings.ToLower(name), ".") }

// TXT returns the values at name visible now (DNS view, after Lag).
func (s *Server) TXT(name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.visible(norm(name))
}

// Records returns every value at name, visible or not.
func (s *Server) Records(name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.recs[norm(name)] {
		out = append(out, r.value)
	}
	return out
}

// Names lists names that hold records.
func (s *Server) Names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for n, rs := range s.recs {
		if len(rs) > 0 {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Server) visible(name string) []string {
	var out []string
	for _, r := range s.recs[name] {
		if !time.Now().Before(r.at.Add(s.Lag)) {
			out = append(out, r.value)
		}
	}
	return out
}

func (s *Server) inZone(name string) bool {
	name = norm(name)
	for _, z := range s.Zones {
		if name == z || strings.HasSuffix(name, "."+z) {
			return true
		}
	}
	return false
}

func (s *Server) add(name, value string, ttl int) string {
	name = norm(name)
	for _, r := range s.recs[name] {
		if r.value == value {
			return r.id
		}
	}
	s.n++
	id := fmt.Sprintf("rec%04d", s.n)
	s.recs[name] = append(s.recs[name], rec{id: id, value: value, ttl: ttl, at: time.Now()})
	return id
}

func (s *Server) remove(name, value string) {
	name = norm(name)
	s.recs[name] = slices.DeleteFunc(s.recs[name], func(r rec) bool { return r.value == value })
}

// ---- address records (managed zone DNS, v41) ----

func isAddr(typ string) bool { return typ == "A" || typ == "AAAA" }

func akey(name, typ string) string { return typ + " " + norm(name) }

// Address returns the values of name's typ ("A" or "AAAA") set, sorted.
func (s *Server) Address(name, typ string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addrValues(name, typ, true)
}

// AddressComments returns the comments of name's typ records (Cloudflare
// keeps them), in value order.
func (s *Server) AddressComments(name, typ string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs := slices.Clone(s.addrs[akey(name, typ)])
	slices.SortFunc(rs, func(a, b rec) int { return strings.Compare(a.value, b.value) })
	var out []string
	for _, r := range rs {
		out = append(out, r.comment)
	}
	return out
}

// SetAddress replaces name's typ set as if an operator wrote it (no
// values: delete it).
func (s *Server) SetAddress(name, typ string, values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addrReplace(name, typ, values, 300, "")
}

// AddressNames lists "<type> <name>" of every address set that holds
// records, sorted.
func (s *Server) AddressNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k, rs := range s.addrs {
		if len(rs) > 0 {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// SetFailing makes every provider API call fail (HTTP 503; DNS SERVFAIL)
// while on.
func (s *Server) SetFailing(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = on
}

func (s *Server) addrValues(name, typ string, sorted bool) []string {
	var out []string
	for _, r := range s.addrs[akey(name, typ)] {
		out = append(out, r.value)
	}
	if sorted {
		slices.Sort(out)
	}
	return out
}

func (s *Server) addrTTL(name, typ string) int {
	if rs := s.addrs[akey(name, typ)]; len(rs) > 0 {
		return rs[0].ttl
	}
	return 0
}

func (s *Server) addrAdd(name, typ, value string, ttl int, comment string) string {
	k := akey(name, typ)
	for _, r := range s.addrs[k] {
		if r.value == value {
			return r.id
		}
	}
	s.n++
	id := fmt.Sprintf("rec%04d", s.n)
	s.addrs[k] = append(s.addrs[k], rec{id: id, value: value, ttl: ttl, at: time.Now(), comment: comment})
	return id
}

func (s *Server) addrReplace(name, typ string, values []string, ttl int, comment string) {
	k := akey(name, typ)
	delete(s.addrs, k)
	for _, v := range values {
		s.addrAdd(name, typ, v, ttl, comment)
	}
}

// addrRemoveID deletes the address record with id; false when none.
func (s *Server) addrRemoveID(id string) bool {
	for k, rs := range s.addrs {
		for i, r := range rs {
			if r.id == id {
				s.addrs[k] = slices.Delete(rs, i, i+1)
				return true
			}
		}
	}
	return false
}

// ---- DNS ----

func (s *Server) serveUDP() {
	buf := make([]byte, 4096)
	for {
		n, addr, err := s.udp.ReadFrom(buf)
		if err != nil {
			return
		}
		if out := s.handleDNS(append([]byte(nil), buf[:n]...)); out != nil {
			s.udp.WriteTo(out, addr)
		}
	}
}

func (s *Server) serveTCP() {
	for {
		c, err := s.tcp.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			var l [2]byte
			if _, err := io.ReadFull(c, l[:]); err != nil {
				return
			}
			msg := make([]byte, binary.BigEndian.Uint16(l[:]))
			if _, err := io.ReadFull(c, msg); err != nil {
				return
			}
			if out := s.handleDNS(msg); out != nil {
				c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(out))), out...))
			}
		}()
	}
}

func reply(h dnsmessage.Header, q []dnsmessage.Question, rc dnsmessage.RCode, answers func(b *dnsmessage.Builder)) []byte {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true, OpCode: h.OpCode, Authoritative: true, RCode: rc})
	_ = b.StartQuestions()
	for _, x := range q {
		_ = b.Question(x)
	}
	if answers != nil {
		_ = b.StartAnswers()
		answers(&b)
	}
	out, _ := b.Finish()
	return out
}

func (s *Server) handleDNS(msg []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil {
		return nil
	}
	qs, err := p.AllQuestions()
	if err != nil || len(qs) != 1 {
		return reply(h, nil, dnsmessage.RCodeFormatError, nil)
	}
	s.mu.Lock()
	failing := s.failing
	s.mu.Unlock()
	if failing {
		return reply(h, qs, dnsmessage.RCodeServerFailure, nil)
	}
	if h.OpCode == 5 {
		return s.handleUpdate(msg, h, qs, &p)
	}
	q := qs[0]
	name := norm(q.Name.String())
	if !s.inZone(name) {
		return reply(h, qs, dnsmessage.RCodeRefused, nil)
	}
	s.mu.Lock()
	vals := s.visible(name)
	v4, v6 := s.addrValues(name, "A", true), s.addrValues(name, "AAAA", true)
	s.count("dns.query")
	s.mu.Unlock()
	return reply(h, qs, dnsmessage.RCodeSuccess, func(b *dnsmessage.Builder) {
		hdr := dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: 60}
		switch q.Type {
		case dnsmessage.TypeTXT:
			for _, v := range vals {
				_ = b.TXTResource(hdr, dnsmessage.TXTResource{TXT: []string{v}})
			}
		case dnsmessage.TypeA:
			for _, v := range v4 {
				if ip, err := netip.ParseAddr(v); err == nil && ip.Is4() {
					_ = b.AResource(hdr, dnsmessage.AResource{A: ip.As4()})
				}
			}
		case dnsmessage.TypeAAAA:
			for _, v := range v6 {
				if ip, err := netip.ParseAddr(v); err == nil && ip.Is6() {
					_ = b.AAAAResource(hdr, dnsmessage.AAAAResource{AAAA: ip.As16()})
				}
			}
		}
	})
}

// handleUpdate applies an RFC 2136 update after verifying its TSIG: TXT
// adds and value deletes (DNS-01), and A/AAAA RRset deletes (class ANY),
// value deletes (class NONE) and adds (managed zone DNS).
func (s *Server) handleUpdate(msg []byte, h dnsmessage.Header, qs []dnsmessage.Question, p *dnsmessage.Parser) []byte {
	if !s.verifyTSIG(msg) {
		s.mu.Lock()
		s.count("rfc2136.badsig")
		s.mu.Unlock()
		return reply(h, qs, 9, nil) // NOTAUTH
	}
	zone := norm(qs[0].Name.String())
	if !slices.Contains(s.Zones, zone) {
		return reply(h, qs, 10, nil) // NOTZONE
	}
	_ = p.SkipAllAnswers()
	type op struct {
		del, delSet bool
		typ         string // "" TXT, else A/AAAA
		name, value string
		ttl         int
	}
	var ops []op
	for {
		ah, err := p.AuthorityHeader()
		if err != nil {
			break
		}
		n := norm(ah.Name.String())
		if n != zone && !strings.HasSuffix(n, "."+zone) {
			return reply(h, qs, 10, nil)
		}
		switch {
		case ah.Type == dnsmessage.TypeTXT:
			r, err := p.TXTResource()
			if err != nil {
				return reply(h, qs, dnsmessage.RCodeFormatError, nil)
			}
			ops = append(ops, op{del: ah.Class == 254, name: n, value: strings.Join(r.TXT, ""), ttl: int(ah.TTL)})
		case ah.Type == dnsmessage.TypeA || ah.Type == dnsmessage.TypeAAAA:
			typ := "A"
			if ah.Type == dnsmessage.TypeAAAA {
				typ = "AAAA"
			}
			if ah.Class == 255 { // delete the RRset (no RDATA)
				_ = p.SkipAuthority()
				ops = append(ops, op{delSet: true, typ: typ, name: n})
				continue
			}
			var v string
			if typ == "A" {
				r, err := p.AResource()
				if err != nil {
					return reply(h, qs, dnsmessage.RCodeFormatError, nil)
				}
				v = netip.AddrFrom4(r.A).String()
			} else {
				r, err := p.AAAAResource()
				if err != nil {
					return reply(h, qs, dnsmessage.RCodeFormatError, nil)
				}
				v = netip.AddrFrom16(r.AAAA).String()
			}
			ops = append(ops, op{del: ah.Class == 254, typ: typ, name: n, value: v, ttl: int(ah.TTL)})
		default:
			_ = p.SkipAuthority()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count("rfc2136.update")
	for _, o := range ops {
		switch {
		case o.typ == "" && o.del:
			s.remove(o.name, o.value)
		case o.typ == "":
			s.add(o.name, o.value, o.ttl)
		case o.delSet:
			delete(s.addrs, akey(o.name, o.typ))
		case o.del:
			k := akey(o.name, o.typ)
			s.addrs[k] = slices.DeleteFunc(s.addrs[k], func(r rec) bool { return r.value == o.value })
		default:
			s.addrAdd(o.name, o.typ, o.value, o.ttl, "")
		}
	}
	return reply(h, qs, dnsmessage.RCodeSuccess, nil)
}

// verifyTSIG finds the trailing TSIG record and checks its MAC.
func (s *Server) verifyTSIG(msg []byte) bool {
	kn := acmedns.NameWire(s.TSIGName)
	for start := 12; start+len(kn)+10 <= len(msg); start++ {
		if string(msg[start:start+len(kn)]) != string(kn) {
			continue
		}
		o := start + len(kn)
		if binary.BigEndian.Uint16(msg[o:]) != 250 {
			continue
		}
		rdlen := int(binary.BigEndian.Uint16(msg[o+8:]))
		if o+10+rdlen != len(msg) {
			continue
		}
		rd := msg[o+10:]
		// algorithm name
		i := 0
		var alg []string
		for i < len(rd) && rd[i] != 0 {
			l := int(rd[i])
			alg = append(alg, string(rd[i+1:i+1+l]))
			i += 1 + l
		}
		i++
		ts := uint64(rd[i])<<40 | uint64(rd[i+1])<<32 | uint64(binary.BigEndian.Uint32(rd[i+2:]))
		fudge := binary.BigEndian.Uint16(rd[i+6:])
		macLen := int(binary.BigEndian.Uint16(rd[i+8:]))
		mac := rd[i+10 : i+10+macLen]
		if d := time.Since(time.Unix(int64(ts), 0)); d > time.Duration(fudge)*time.Second || d < -time.Duration(fudge)*time.Second {
			return false
		}
		orig := append([]byte(nil), msg[:start]...)
		binary.BigEndian.PutUint16(orig[10:12], binary.BigEndian.Uint16(orig[10:12])-1)
		want, err := acmedns.TSIGMAC(s.TSIGSecret, orig, acmedns.TSIGVariables{KeyName: s.TSIGName, Algorithm: strings.Join(alg, ".") + ".",
			TimeSigned: ts, Fudge: fudge})
		return err == nil && string(want) == string(mac)
	}
	return false
}

// ---- HTTP APIs ----

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing {
		s.count("fail")
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"success": false,
			"errors": []any{map[string]any{"code": 503, "message": "service unavailable"}}})
		return
	}
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/cf/"):
		s.cloudflare(w, r, strings.TrimPrefix(p, "/cf"), body)
	case strings.HasPrefix(p, "/r53/"):
		s.route53(w, r, strings.TrimPrefix(p, "/r53/2013-04-01"), body)
	case strings.HasPrefix(p, "/aad/"):
		s.azureToken(w, r, body)
	case strings.HasPrefix(p, "/arm/"):
		s.azure(w, r, strings.TrimPrefix(p, "/arm"), body)
	case p == "/gtoken":
		s.googleToken(w, r, body)
	case strings.HasPrefix(p, "/gdns/"):
		s.google(w, r, strings.TrimPrefix(p, "/gdns"), body)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// -- Cloudflare --

func (s *Server) cloudflare(w http.ResponseWriter, r *http.Request, p string, body []byte) {
	cfErr := func(status, code int, msg string) {
		writeJSON(w, status, map[string]any{"success": false, "errors": []any{map[string]any{"code": code, "message": msg}}, "result": nil})
	}
	ok := func(v any) { writeJSON(w, 200, map[string]any{"success": true, "errors": []any{}, "result": v}) }
	if r.Header.Get("Authorization") != "Bearer "+s.CloudflareToken {
		cfErr(403, 10000, "Authentication error")
		return
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/user/tokens/verify":
		if s.CloudflareAccountToken {
			// Like Cloudflare for account-owned tokens (cfat_...).
			cfErr(401, 1000, "Invalid API Token")
			return
		}
		ok(map[string]any{"id": "tok1", "status": "active"})
	case p == "/zones":
		var out []any
		for _, z := range s.Zones {
			if z == r.URL.Query().Get("name") {
				out = append(out, map[string]any{"id": "cfzone-" + z, "name": z})
			}
		}
		ok(out)
	case len(parts) >= 3 && parts[0] == "zones" && parts[2] == "dns_records":
		zone := strings.TrimPrefix(parts[1], "cfzone-")
		if !slices.Contains(s.Zones, zone) {
			cfErr(404, 7003, "Could not route to /zones/"+parts[1])
			return
		}
		switch {
		case r.Method == http.MethodGet:
			name := norm(r.URL.Query().Get("name"))
			var out []any
			if typ := r.URL.Query().Get("type"); isAddr(typ) {
				for _, x := range s.addrs[akey(name, typ)] {
					out = append(out, map[string]any{"id": x.id, "type": typ, "name": name, "content": x.value, "ttl": x.ttl,
						"proxied": false, "comment": x.comment})
				}
				ok(out)
				return
			}
			for _, x := range s.recs[name] {
				out = append(out, map[string]any{"id": x.id, "type": "TXT", "name": name, "content": `"` + x.value + `"`, "ttl": x.ttl})
			}
			ok(out)
		case r.Method == http.MethodPost:
			var in struct {
				Type, Name, Content, Comment string
				TTL                          int
				Proxied                      *bool
			}
			_ = json.Unmarshal(body, &in)
			n := norm(in.Name)
			if (in.Type != "TXT" && !isAddr(in.Type)) || (n != zone && !strings.HasSuffix(n, "."+zone)) {
				cfErr(400, 9000, "DNS name is invalid")
				return
			}
			s.count("cf.create")
			if isAddr(in.Type) {
				if in.Proxied != nil && *in.Proxied {
					cfErr(400, 9004, "managed records must not be proxied")
					return
				}
				ok(map[string]any{"id": s.addrAdd(n, in.Type, in.Content, in.TTL, in.Comment)})
				return
			}
			ok(map[string]any{"id": s.add(n, in.Content, in.TTL)})
		case r.Method == http.MethodDelete && len(parts) == 4:
			if s.addrRemoveID(parts[3]) {
				s.count("cf.delete")
				ok(map[string]any{"id": parts[3]})
				return
			}
			for n, rs := range s.recs {
				for _, x := range rs {
					if x.id == parts[3] {
						s.remove(n, x.value)
						s.count("cf.delete")
						ok(map[string]any{"id": x.id})
						return
					}
				}
			}
			cfErr(404, 81044, "Record does not exist.")
		}
	default:
		cfErr(404, 7000, "No route for that URI")
	}
}

// -- Route 53 --

type r53Set struct {
	XMLName xml.Name `xml:"ResourceRecordSet"`
	Name    string   `xml:"Name"`
	Type    string   `xml:"Type"`
	TTL     int      `xml:"TTL"`
	Values  []string `xml:"ResourceRecords>ResourceRecord>Value"`
}

func (s *Server) route53(w http.ResponseWriter, r *http.Request, p string, body []byte) {
	xmlErr := func(status int, code, msg string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `<ErrorResponse><Error><Code>%s</Code><Message>%s</Message></Error></ErrorResponse>`, code, msg)
	}
	// Verify SigV4 by recomputing it over the request as received.
	chk, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	for k, vs := range r.Header {
		if strings.EqualFold(k, "content-type") || strings.HasPrefix(strings.ToLower(k), "x-amz-") {
			chk.Header[k] = vs
		}
	}
	if !strings.Contains(r.Header.Get("Authorization"), "Credential="+s.AWSKeyID+"/") ||
		r.Header.Get("Authorization") != acmedns.SigV4(chk, body, s.AWSKeyID, s.AWSSecret, "us-east-1", "route53") {
		xmlErr(403, "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided.")
		return
	}
	zoneID := func(z string) string { return "Z" + strings.ToUpper(strings.ReplaceAll(z, ".", "")) }
	byID := func(id string) string {
		for _, z := range s.Zones {
			if zoneID(z) == id {
				return z
			}
		}
		return ""
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/hostedzone" && r.Method == http.MethodGet:
		fmt.Fprint(w, `<ListHostedZonesResponse><HostedZones></HostedZones><IsTruncated>false</IsTruncated><MaxItems>1</MaxItems></ListHostedZonesResponse>`)
	case p == "/hostedzonesbyname":
		var b strings.Builder
		for _, z := range s.Zones {
			if z >= norm(r.URL.Query().Get("dnsname")) {
				fmt.Fprintf(&b, `<HostedZone><Id>/hostedzone/%s</Id><Name>%s.</Name><Config><PrivateZone>false</PrivateZone></Config></HostedZone>`, zoneID(z), z)
			}
		}
		fmt.Fprintf(w, `<ListHostedZonesByNameResponse><HostedZones>%s</HostedZones></ListHostedZonesByNameResponse>`, b.String())
	case len(parts) == 2 && parts[0] == "hostedzone":
		z := byID(parts[1])
		if z == "" {
			xmlErr(404, "NoSuchHostedZone", "No hosted zone found with ID: "+parts[1])
			return
		}
		fmt.Fprintf(w, `<GetHostedZoneResponse><HostedZone><Id>/hostedzone/%s</Id><Name>%s.</Name></HostedZone></GetHostedZoneResponse>`, parts[1], z)
	case len(parts) == 3 && parts[0] == "hostedzone" && parts[2] == "rrset" && r.Method == http.MethodGet:
		name := norm(r.URL.Query().Get("name"))
		if typ := r.URL.Query().Get("type"); isAddr(typ) {
			out := `<ListResourceRecordSetsResponse><ResourceRecordSets>`
			if vs := s.addrValues(name, typ, false); len(vs) > 0 {
				b, _ := xml.Marshal(r53Set{Name: name + ".", Type: typ, TTL: s.addrTTL(name, typ), Values: vs})
				out += string(b)
			}
			fmt.Fprint(w, out+`</ResourceRecordSets><IsTruncated>false</IsTruncated></ListResourceRecordSetsResponse>`)
			return
		}
		out := `<ListResourceRecordSetsResponse><ResourceRecordSets>`
		if rs := s.recs[name]; len(rs) > 0 {
			set := r53Set{Name: name + ".", Type: "TXT", TTL: rs[0].ttl}
			for _, x := range rs {
				set.Values = append(set.Values, `"`+x.value+`"`)
			}
			b, _ := xml.Marshal(set)
			out += string(b)
		}
		fmt.Fprint(w, out+`</ResourceRecordSets><IsTruncated>false</IsTruncated></ListResourceRecordSetsResponse>`)
	case len(parts) == 3 && parts[0] == "hostedzone" && parts[2] == "rrset" && r.Method == http.MethodPost:
		z := byID(parts[1])
		var req struct {
			Changes []struct {
				Action string `xml:"Action"`
				Set    r53Set `xml:"ResourceRecordSet"`
			} `xml:"ChangeBatch>Changes>Change"`
		}
		if z == "" || xml.Unmarshal(body, &req) != nil || len(req.Changes) == 0 {
			xmlErr(400, "InvalidInput", "bad change batch")
			return
		}
		for _, c := range req.Changes {
			n := norm(c.Set.Name)
			if n != z && !strings.HasSuffix(n, "."+z) {
				xmlErr(400, "InvalidChangeBatch", "name outside zone")
				return
			}
			if isAddr(c.Set.Type) {
				switch c.Action {
				case "UPSERT":
					s.addrReplace(n, c.Set.Type, c.Set.Values, c.Set.TTL, "")
				case "DELETE":
					if !slices.Equal(s.addrValues(n, c.Set.Type, true), slices.Sorted(slices.Values(c.Set.Values))) {
						xmlErr(400, "InvalidChangeBatch", "Tried to delete resource record set but the values provided do not match the current values")
						return
					}
					delete(s.addrs, akey(n, c.Set.Type))
				}
				continue
			}
			var vals []string
			for _, v := range c.Set.Values {
				vals = append(vals, strings.Trim(v, `"`))
			}
			switch c.Action {
			case "UPSERT":
				keep := s.recs[n]
				s.recs[n] = nil
				for _, v := range vals {
					s.add(n, v, c.Set.TTL)
				}
				for i := range s.recs[n] { // unchanged values keep their time
					for _, k := range keep {
						if k.value == s.recs[n][i].value {
							s.recs[n][i].at = k.at
						}
					}
				}
			case "DELETE":
				var have []string
				for _, x := range s.recs[n] {
					have = append(have, x.value)
				}
				if !slices.Equal(have, vals) {
					xmlErr(400, "InvalidChangeBatch", "Tried to delete resource record set but the values provided do not match the current values")
					return
				}
				delete(s.recs, n)
			}
		}
		s.count("r53.change")
		s.n++
		id := fmt.Sprintf("C%04d", s.n)
		s.changes[id] = 1
		fmt.Fprintf(w, `<ChangeResourceRecordSetsResponse><ChangeInfo><Id>/change/%s</Id><Status>PENDING</Status></ChangeInfo></ChangeResourceRecordSetsResponse>`, id)
	case len(parts) == 2 && parts[0] == "change":
		st := "INSYNC"
		if s.changes[parts[1]] > 0 {
			s.changes[parts[1]]--
			st = "PENDING"
		}
		fmt.Fprintf(w, `<GetChangeResponse><ChangeInfo><Id>/change/%s</Id><Status>%s</Status></ChangeInfo></GetChangeResponse>`, parts[1], st)
	default:
		xmlErr(404, "NotFound", p)
	}
}

// -- Azure --

func (s *Server) azureToken(w http.ResponseWriter, r *http.Request, body []byte) {
	f, _ := url.ParseQuery(string(body))
	if r.URL.Path != "/aad/"+s.AzureTenant+"/oauth2/v2.0/token" || f.Get("client_id") != s.AzureClient || f.Get("client_secret") != s.AzureSecret {
		writeJSON(w, 401, map[string]string{"error": "invalid_client", "error_description": "AADSTS7000215: Invalid client secret provided.\r\nTrace ID: x"})
		return
	}
	writeJSON(w, 200, map[string]any{"access_token": "az-access-" + s.AzureClient, "expires_in": 3600, "token_type": "Bearer"})
}

func (s *Server) azure(w http.ResponseWriter, r *http.Request, p string, body []byte) {
	if r.Header.Get("Authorization") != "Bearer az-access-"+s.AzureClient {
		writeJSON(w, 401, map[string]any{"error": map[string]string{"code": "InvalidAuthenticationToken", "message": "The access token is invalid."}})
		return
	}
	if r.URL.Query().Get("api-version") == "" {
		writeJSON(w, 400, map[string]any{"error": map[string]string{"code": "MissingApiVersionParameter", "message": "api-version required"}})
		return
	}
	prefix := "/subscriptions/" + s.AzureSub + "/resourceGroups/" + s.AzureRG + "/providers/Microsoft.Network/dnsZones/"
	rest, ok := strings.CutPrefix(p, prefix)
	notFound := func() {
		writeJSON(w, 404, map[string]any{"error": map[string]string{"code": "ResourceNotFound", "message": "not found: " + p}})
	}
	if !ok {
		notFound()
		return
	}
	parts := strings.Split(rest, "/")
	zone := parts[0]
	if !slices.Contains(s.Zones, zone) {
		notFound()
		return
	}
	if len(parts) == 1 {
		writeJSON(w, 200, map[string]any{"id": prefix + zone, "name": zone})
		return
	}
	if len(parts) != 3 || (parts[1] != "TXT" && !isAddr(parts[1])) {
		notFound()
		return
	}
	name := zone
	if parts[2] != "@" {
		name = parts[2] + "." + zone
	}
	if isAddr(parts[1]) {
		s.azureAddr(w, r, parts[1], name, body, notFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		rs := s.recs[name]
		if len(rs) == 0 {
			notFound()
			return
		}
		var txt []any
		for _, x := range rs {
			txt = append(txt, map[string]any{"value": []string{x.value}})
		}
		writeJSON(w, 200, map[string]any{"properties": map[string]any{"TTL": rs[0].ttl, "TXTRecords": txt}})
	case http.MethodPut:
		var in struct {
			Properties struct {
				TTL        int `json:"TTL"`
				TXTRecords []struct {
					Value []string `json:"value"`
				} `json:"TXTRecords"`
			} `json:"properties"`
		}
		if json.Unmarshal(body, &in) != nil {
			writeJSON(w, 400, map[string]any{"error": map[string]string{"code": "BadRequest", "message": "bad body"}})
			return
		}
		keep := s.recs[name]
		s.recs[name] = nil
		for _, t := range in.Properties.TXTRecords {
			s.add(name, strings.Join(t.Value, ""), in.Properties.TTL)
		}
		for i := range s.recs[name] {
			for _, k := range keep {
				if k.value == s.recs[name][i].value {
					s.recs[name][i].at = k.at
				}
			}
		}
		s.count("azure.put")
		writeJSON(w, 200, map[string]any{"name": parts[2]})
	case http.MethodDelete:
		delete(s.recs, name)
		s.count("azure.delete")
		w.WriteHeader(200)
	}
}

// azureAddr serves an A or AAAA record set.
func (s *Server) azureAddr(w http.ResponseWriter, r *http.Request, typ, name string, body []byte, notFound func()) {
	field, key := "ARecords", "ipv4Address"
	if typ == "AAAA" {
		field, key = "AAAARecords", "ipv6Address"
	}
	switch r.Method {
	case http.MethodGet:
		vs := s.addrValues(name, typ, false)
		if len(vs) == 0 {
			notFound()
			return
		}
		var recs []any
		for _, v := range vs {
			recs = append(recs, map[string]string{key: v})
		}
		writeJSON(w, 200, map[string]any{"properties": map[string]any{"TTL": s.addrTTL(name, typ), field: recs}})
	case http.MethodPut:
		var in struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		var ttl int
		var recs []map[string]string
		if json.Unmarshal(body, &in) != nil || json.Unmarshal(in.Properties["TTL"], &ttl) != nil ||
			json.Unmarshal(in.Properties[field], &recs) != nil || len(recs) == 0 {
			writeJSON(w, 400, map[string]any{"error": map[string]string{"code": "BadRequest", "message": "bad body"}})
			return
		}
		var vs []string
		for _, rc := range recs {
			vs = append(vs, rc[key])
		}
		s.addrReplace(name, typ, vs, ttl, "")
		s.count("azure.put")
		writeJSON(w, 200, map[string]any{"name": name})
	case http.MethodDelete:
		delete(s.addrs, akey(name, typ))
		s.count("azure.delete")
		w.WriteHeader(200)
	}
}

// -- Google --

func (s *Server) googleToken(w http.ResponseWriter, r *http.Request, body []byte) {
	f, _ := url.ParseQuery(string(body))
	parts := strings.Split(f.Get("assertion"), ".")
	fail := func(msg string) {
		writeJSON(w, 400, map[string]string{"error": "invalid_grant", "error_description": msg})
	}
	if f.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || len(parts) != 3 {
		fail("bad grant")
		return
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&s.googleKey.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		fail("Invalid JWT Signature.")
		return
	}
	cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Iss, Scope, Aud string
	}
	_ = json.Unmarshal(cb, &c)
	if c.Iss != "acme@dns-proj.iam.gserviceaccount.com" || !strings.Contains(c.Scope, "clouddns") {
		fail("bad claims")
		return
	}
	writeJSON(w, 200, map[string]any{"access_token": "g-access-1", "expires_in": 3600, "token_type": "Bearer"})
}

// gChange is one record set in a Cloud DNS change.
type gChange struct {
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	TTL     int      `json:"ttl"`
	RRDatas []string `json:"rrdatas"`
}

func (s *Server) google(w http.ResponseWriter, r *http.Request, p string, body []byte) {
	gErr := func(status int, msg string) {
		writeJSON(w, status, map[string]any{"error": map[string]any{"code": status, "message": msg, "status": http.StatusText(status)}})
	}
	if r.Header.Get("Authorization") != "Bearer g-access-1" {
		gErr(401, "Request had invalid authentication credentials.")
		return
	}
	prefix := "/projects/" + s.GoogleProject + "/managedZones"
	rest, ok := strings.CutPrefix(p, prefix)
	if !ok {
		gErr(403, "The caller does not have permission")
		return
	}
	mz := func(z string) string { return "mz-" + strings.ReplaceAll(z, ".", "-") }
	zoneOf := func(id string) string {
		for _, z := range s.Zones {
			if mz(z) == id {
				return z
			}
		}
		return ""
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	switch {
	case rest == "" && r.Method == http.MethodGet:
		var out []any
		for _, z := range s.Zones {
			if z+"." == r.URL.Query().Get("dnsName") {
				out = append(out, map[string]any{"name": mz(z), "dnsName": z + ".", "visibility": "public"})
			}
		}
		writeJSON(w, 200, map[string]any{"managedZones": out})
	case len(parts) == 2 && parts[1] == "rrsets":
		name := norm(r.URL.Query().Get("name"))
		var out []any
		if typ := r.URL.Query().Get("type"); isAddr(typ) {
			if vs := s.addrValues(name, typ, false); len(vs) > 0 {
				out = append(out, map[string]any{"name": name + ".", "type": typ, "ttl": s.addrTTL(name, typ), "rrdatas": vs})
			}
			writeJSON(w, 200, map[string]any{"rrsets": out})
			return
		}
		if rs := s.recs[name]; len(rs) > 0 {
			var d []string
			for _, x := range rs {
				d = append(d, `"`+x.value+`"`)
			}
			out = append(out, map[string]any{"name": name + ".", "type": "TXT", "ttl": rs[0].ttl, "rrdatas": d})
		}
		writeJSON(w, 200, map[string]any{"rrsets": out})
	case len(parts) == 2 && parts[1] == "changes" && r.Method == http.MethodPost:
		z := zoneOf(parts[0])
		var in struct {
			Additions, Deletions []gChange
		}
		if z == "" || json.Unmarshal(body, &in) != nil {
			gErr(400, "bad change")
			return
		}
		for _, d := range in.Deletions {
			n := norm(d.Name)
			var have []string
			if isAddr(d.Type) {
				have = s.addrValues(n, d.Type, false)
			} else {
				for _, x := range s.recs[n] {
					have = append(have, `"`+x.value+`"`)
				}
			}
			if !slices.Equal(have, d.RRDatas) {
				gErr(412, "The resource record set to delete does not match the existing one")
				return
			}
		}
		for _, a := range in.Additions {
			if !isAddr(a.Type) {
				continue
			}
			deleted := slices.ContainsFunc(in.Deletions, func(d gChange) bool {
				return norm(d.Name) == norm(a.Name) && d.Type == a.Type
			})
			if !deleted && len(s.addrValues(a.Name, a.Type, false)) > 0 {
				gErr(409, "The resource record set already exists")
				return
			}
		}
		keep := map[string][]rec{}
		for _, d := range in.Deletions {
			if isAddr(d.Type) {
				delete(s.addrs, akey(d.Name, d.Type))
				continue
			}
			keep[norm(d.Name)] = s.recs[norm(d.Name)]
			delete(s.recs, norm(d.Name))
		}
		for _, a := range in.Additions {
			n := norm(a.Name)
			if isAddr(a.Type) {
				s.addrReplace(n, a.Type, a.RRDatas, a.TTL, "")
				continue
			}
			for _, v := range a.RRDatas {
				s.add(n, strings.Trim(v, `"`), a.TTL)
			}
			for i := range s.recs[n] {
				for _, k := range keep[n] {
					if k.value == s.recs[n][i].value {
						s.recs[n][i].at = k.at
					}
				}
			}
		}
		s.count("google.change")
		writeJSON(w, 200, map[string]any{"id": "1", "status": "pending"})
	default:
		gErr(404, "not found")
	}
}

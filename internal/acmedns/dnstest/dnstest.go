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
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

	mu         sync.Mutex
	recs       map[string][]rec // fqdn (no dot) -> TXT values
	addrs      map[string][]rec // "<type> <fqdn>" -> A/AAAA values (managed zone DNS, v41)
	other      map[string][]rec // "<type> <fqdn>" -> every other type (CNAME, MX, NS, SRV, CAA, SOA, ...)
	feat       map[string]Feature
	failing    bool
	rateLimit  int
	denyWrites bool
	pending    *pendingChange
	page       int  // SetPageSize
	refuseAXFR bool // RefuseTransfers
	axfrSign   TransferSigning
	n          int
	calls      map[string]int
	changes    map[string]int // route53 change id -> polls left
}

type rec struct {
	id       string
	value    string
	ttl      int
	at       time.Time
	comment  string
	tags     []string
	proxied  bool
	settings map[string]bool
	mod      int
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
	s := &Server{t: t, Zones: zones, recs: map[string][]rec{}, addrs: map[string][]rec{}, other: map[string][]rec{}, feat: map[string]Feature{},
		calls: map[string]int{}, changes: map[string]int{},
		CloudflareToken: "cf-test-token-0123456789", AWSKeyID: "AKIATESTKEY000000001", AWSSecret: "aws-test-secret/abc+def",
		AzureTenant: "00000000-0000-0000-0000-0000000000aa", AzureClient: "00000000-0000-0000-0000-0000000000bb", AzureSecret: "azure-secret~1",
		AzureSub: "00000000-0000-0000-0000-0000000000cc", AzureRG: "dns-rg", GoogleProject: "dns-proj",
		TSIGName: "acme-update.", TSIGSecret: []byte("0123456789abcdef0123456789abcdef"), googleKey: key}
	s.GoogleSA, _ = json.Marshal(map[string]string{"type": "service_account", "project_id": s.GoogleProject,
		"client_email": "acme@dns-proj.iam.gserviceaccount.com", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))})
	for _, z := range zones {
		s.seedZone(z)
	}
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
			for _, out := range s.handleTCP(msg) {
				if _, err := c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(out))), out...)); err != nil {
					return
				}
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

// verifyTSIG finds the trailing TSIG record and checks its MAC.
func (s *Server) verifyTSIG(msg []byte) bool {
	_, _, ok := s.requestTSIG(msg)
	return ok
}

// requestTSIG verifies msg's trailing TSIG and returns its MAC and
// algorithm (the reply is signed over the MAC, RFC 8945 5.3).
func (s *Server) requestTSIG(msg []byte) ([]byte, string, bool) {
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
			return nil, "", false
		}
		orig := append([]byte(nil), msg[:start]...)
		binary.BigEndian.PutUint16(orig[10:12], binary.BigEndian.Uint16(orig[10:12])-1)
		want, err := acmedns.TSIGMAC(s.TSIGSecret, orig, acmedns.TSIGVariables{KeyName: s.TSIGName, Algorithm: strings.Join(alg, ".") + ".",
			TimeSigned: ts, Fudge: fudge})
		return mac, strings.Join(alg, ".") + ".", err == nil && string(want) == string(mac)
	}
	return nil, "", false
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
	if s.rateLimited(w, p) {
		return
	}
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

// -- Azure --

func (s *Server) azureToken(w http.ResponseWriter, r *http.Request, body []byte) {
	f, _ := url.ParseQuery(string(body))
	if r.URL.Path != "/aad/"+s.AzureTenant+"/oauth2/v2.0/token" || f.Get("client_id") != s.AzureClient || f.Get("client_secret") != s.AzureSecret {
		writeJSON(w, 401, map[string]string{"error": "invalid_client", "error_description": "AADSTS7000215: Invalid client secret provided.\r\nTrace ID: x"})
		return
	}
	writeJSON(w, 200, map[string]any{"access_token": "az-access-" + s.AzureClient, "expires_in": 3600, "token_type": "Bearer"})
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

package dnstest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Record sets of every type (card D3): the mocks list whole zones with
// paging, read and replace record sets of A, AAAA, CNAME, MX, TXT, NS,
// SRV, CAA (and show SOA, PTR and others), keep provider-only options
// (Feature), and can rate limit (RateLimit), refuse writes (DenyWrites),
// change a set behind the client's back (ConcurrentChange) and refuse
// zone transfers (RefuseAXFR).
//
// Values are kept in the editor's canonical form ("10 mail.example.com",
// `0 issue "ca.example"`, TXT text unquoted); each provider mock shows them
// in its own form.

// Feature is a provider-only option of a record set.
type Feature struct {
	// Cloudflare, applied to every record of the set.
	Proxied  *bool
	Comment  string
	Tags     []string
	Settings map[string]bool
	// Route 53: the set is an alias (values are ignored) or split into
	// two weighted record sets.
	AliasTarget, AliasZone string
	Weighted               bool
	// Azure: an alias record set (target resource ID); metadata.
	AzureTarget   string
	AzureMetadata map[string]string
	// Google: a routing policy (JSON of routingPolicy).
	GoogleRouting string
}

// Rec is one record as the mock holds it.
type Rec struct {
	Value, Comment string
	Tags           []string
	Proxied        bool
	TTL            int
}

type pendingChange struct {
	name, typ string
	ttl       int
	values    []string
}

// ---- store ----

func (s *Server) list(name, typ string) []rec {
	switch {
	case typ == "TXT":
		return s.recs[norm(name)]
	case isAddr(typ):
		return s.addrs[akey(name, typ)]
	}
	return s.other[akey(name, typ)]
}

func (s *Server) setList(name, typ string, rs []rec) {
	m, k := s.other, akey(name, typ)
	switch {
	case typ == "TXT":
		m, k = s.recs, norm(name)
	case isAddr(typ):
		m = s.addrs
	}
	if len(rs) == 0 {
		delete(m, k)
		return
	}
	m[k] = rs
}

func (s *Server) newID() string {
	s.n++
	return fmt.Sprintf("rec%04d", s.n)
}

// SetPageSize caps the list pages of every provider mock and the
// messages of a zone transfer (0: each provider's default).
func (s *Server) SetPageSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.page = n
}

// RefuseTransfers makes the nameserver refuse zone transfers (REFUSED).
func (s *Server) RefuseTransfers(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuseAXFR = on
}

// TransferSigning is how the nameserver signs zone transfer messages
// (RFC 8945 5.3.1). Zero value: every message signed correctly.
type TransferSigning struct {
	// Every signs every Nth message only (and always the first and the
	// last); 0 or 1 signs all.
	Every int
	// Forge spoils one message: "first" or "last" gives that message a
	// wrong MAC (as a forged reply would have), "unsigned_last" leaves the
	// last message unsigned, "wrong_key" signs every message with another
	// secret, "unsigned" signs nothing.
	Forge string
}

// SetTransferSigning sets how zone transfers are signed.
func (s *Server) SetTransferSigning(t TransferSigning) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.axfrSign = t
}

// putSet replaces name's typ set; records of values that stay keep their
// ID, time, comment, tags and proxied.
func (s *Server) putSet(name, typ string, values []string, ttl int) {
	old := s.list(name, typ)
	var out []rec
	for _, v := range values {
		if slices.ContainsFunc(out, func(r rec) bool { return r.value == v }) {
			continue
		}
		if i := slices.IndexFunc(old, func(r rec) bool { return r.value == v }); i >= 0 {
			r := old[i]
			if r.ttl != ttl {
				s.n++
				r.ttl, r.mod = ttl, s.n
			}
			out = append(out, r)
			continue
		}
		out = append(out, rec{id: s.newID(), value: v, ttl: ttl, at: time.Now(), mod: s.n})
	}
	s.setList(name, typ, out)
}

func (s *Server) delSet(name, typ string) {
	s.setList(name, typ, nil)
	delete(s.feat, akey(name, typ))
}

// addRec adds one record (no duplicate values) and returns it.
func (s *Server) addRec(name, typ, value string, ttl int) *rec {
	rs := s.list(name, typ)
	for i := range rs {
		if rs[i].value == value {
			return &rs[i]
		}
	}
	rs = append(rs, rec{id: s.newID(), value: value, ttl: ttl, at: time.Now(), mod: s.n})
	s.setList(name, typ, rs)
	rs = s.list(name, typ)
	return &rs[len(rs)-1]
}

func (s *Server) removeValue(name, typ, value string) {
	s.setList(name, typ, slices.DeleteFunc(slices.Clone(s.list(name, typ)), func(r rec) bool { return r.value == value }))
}

// byID finds a record by ID.
func (s *Server) byID(id string) (name, typ string, r *rec) {
	for n, rs := range s.recs {
		for i := range rs {
			if rs[i].id == id {
				return n, "TXT", &rs[i]
			}
		}
	}
	for _, m := range []map[string][]rec{s.addrs, s.other} {
		for k, rs := range m {
			for i := range rs {
				if rs[i].id == id {
					t, n, _ := strings.Cut(k, " ")
					return n, t, &rs[i]
				}
			}
		}
	}
	return "", "", nil
}

type mkey struct{ name, typ string }

// keys lists every set in zone, sorted by name then type.
func (s *Server) keys(zone string) []mkey {
	var out []mkey
	in := func(n string) bool { return n == zone || strings.HasSuffix(n, "."+zone) }
	for n, rs := range s.recs {
		if len(rs) > 0 && in(n) {
			out = append(out, mkey{n, "TXT"})
		}
	}
	for _, m := range []map[string][]rec{s.addrs, s.other} {
		for k, rs := range m {
			t, n, _ := strings.Cut(k, " ")
			if len(rs) > 0 && in(n) {
				out = append(out, mkey{n, t})
			}
		}
	}
	slices.SortFunc(out, func(a, b mkey) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		return strings.Compare(a.typ, b.typ)
	})
	return out
}

func values(rs []rec) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.value)
	}
	return out
}

func sortedValues(rs []rec) []string {
	out := values(rs)
	slices.Sort(out)
	return out
}

func ttlOf(rs []rec) int {
	if len(rs) == 0 {
		return 0
	}
	return rs[0].ttl
}

// etag is the Azure etag of a set.
func (s *Server) etag(name, typ string) string {
	rs := s.list(name, typ)
	b, _ := json.Marshal([]any{ttlOf(rs), sortedValues(rs), s.feat[akey(name, typ)]})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// writeHook runs before a provider write is applied: a pending
// ConcurrentChange lands now. false: writes are denied.
func (s *Server) writeHook() bool {
	if p := s.pending; p != nil {
		s.pending = nil
		if len(p.values) == 0 {
			s.delSet(p.name, p.typ)
		} else {
			s.putSet(p.name, p.typ, p.values, p.ttl)
		}
		s.count("concurrent")
	}
	if s.denyWrites {
		s.count("denied")
		return false
	}
	return true
}

func (s *Server) seedZone(z string) {
	s.other[akey(z, "SOA")] = []rec{{id: s.newID(), value: "ns1." + z + " hostmaster." + z + " 1 7200 3600 1209600 300", ttl: 3600}}
	s.other[akey(z, "NS")] = []rec{{id: s.newID(), value: "ns1." + z, ttl: 172800}, {id: s.newID(), value: "ns2." + z, ttl: 172800}}
}

// ---- operator helpers (tests) ----

// SetRecord replaces name's typ set as if an operator wrote it at the
// provider (no values: delete it).
func (s *Server) SetRecord(name, typ string, ttl int, values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(values) == 0 {
		s.delSet(name, typ)
		return
	}
	s.putSet(name, typ, values, ttl)
}

// Record returns name's typ set: TTL and sorted values (none: absent).
func (s *Server) Record(name, typ string) (int, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs := s.list(name, typ)
	if len(rs) == 0 {
		return 0, nil
	}
	return ttlOf(rs), sortedValues(rs)
}

// Recs returns the records of name's typ set, sorted by value.
func (s *Server) Recs(name, typ string) []Rec {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Rec
	for _, r := range s.list(name, typ) {
		out = append(out, Rec{Value: r.value, Comment: r.comment, Tags: r.tags, Proxied: r.proxied, TTL: r.ttl})
	}
	slices.SortFunc(out, func(a, b Rec) int { return strings.Compare(a.Value, b.Value) })
	return out
}

// SetFeature gives name's typ set a provider-only option.
func (s *Server) SetFeature(name, typ string, f Feature) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs := s.list(name, typ)
	for i := range rs {
		if f.Proxied != nil {
			rs[i].proxied = *f.Proxied
		}
		if f.Comment != "" {
			rs[i].comment = f.Comment
		}
		if f.Tags != nil {
			rs[i].tags = f.Tags
		}
		if f.Settings != nil {
			rs[i].settings = f.Settings
		}
	}
	s.feat[akey(name, typ)] = f
}

// SetProxied sets proxied on one record (Cloudflare).
func (s *Server) SetProxied(name, typ, value string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs := s.list(name, typ)
	for i := range rs {
		if rs[i].value == value {
			rs[i].proxied = on
		}
	}
}

// AzureMetadata returns the metadata of name's typ set (Azure).
func (s *Server) AzureMetadata(name, typ string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.feat[akey(name, typ)].AzureMetadata
}

// RateLimit makes the next n provider API calls answer HTTP 429.
func (s *Server) RateLimit(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rateLimit = n
}

// DenyWrites makes every write answer a permission error (HTTP 403;
// REFUSED for RFC 2136) while on; reads still work.
func (s *Server) DenyWrites(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denyWrites = on
}

// ConcurrentChange replaces name's typ set (no values: deletes it) just
// before the next write reaches the mock, as another client would.
func (s *Server) ConcurrentChange(name, typ string, ttl int, values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = &pendingChange{name: norm(name), typ: typ, ttl: ttl, values: values}
}

// ---- presentation forms ----

// dot writes the names of canonical value v absolute (trailing dot).
func dot(typ, v string) string {
	f := strings.Fields(v)
	abs := func(n string) string {
		if n == "." {
			return n
		}
		return n + "."
	}
	switch {
	case (typ == "CNAME" || typ == "NS" || typ == "PTR") && len(f) == 1:
		return abs(f[0])
	case typ == "MX" && len(f) == 2:
		return f[0] + " " + abs(f[1])
	case typ == "SRV" && len(f) == 4:
		return strings.Join(f[:3], " ") + " " + abs(f[3])
	case typ == "SOA" && len(f) == 7:
		return abs(f[0]) + " " + abs(f[1]) + " " + strings.Join(f[2:], " ")
	}
	return v
}

// undot is dot reversed (names lowercased).
func undot(typ, v string) string {
	f := strings.Fields(v)
	rel := func(n string) string {
		if n == "." {
			return n
		}
		return strings.TrimSuffix(strings.ToLower(n), ".")
	}
	switch {
	case (typ == "CNAME" || typ == "NS" || typ == "PTR") && len(f) == 1:
		return rel(f[0])
	case typ == "MX" && len(f) == 2:
		return f[0] + " " + rel(f[1])
	case typ == "SRV" && len(f) == 4:
		return strings.Join(f[:3], " ") + " " + rel(f[3])
	}
	return strings.TrimSpace(v)
}

// quote writes a TXT value as quoted strings of at most 255 bytes;
// octal: \ooo escapes (Route 53), else \DDD.
func quote(v string, octal bool) string {
	var parts []string
	for len(v) > 255 {
		parts = append(parts, v[:255])
		v = v[255:]
	}
	parts = append(parts, v)
	var b strings.Builder
	for i, p := range parts {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteByte('"')
		for j := 0; j < len(p); j++ {
			c := p[j]
			switch {
			case c == '"' || c == '\\':
				b.WriteByte('\\')
				b.WriteByte(c)
			case c < 0x20 || c > 0x7e:
				if octal {
					fmt.Fprintf(&b, "\\%03o", c)
				} else {
					fmt.Fprintf(&b, "\\%03d", c)
				}
			default:
				b.WriteByte(c)
			}
		}
		b.WriteByte('"')
	}
	return b.String()
}

// unquote reads quoted TXT strings (joined); unquoted text is returned
// as is.
func unquote(v string, octal bool) string {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, `"`) {
		return v
	}
	base := 10
	if octal {
		base = 8
	}
	var out []byte
	in := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case !in && c == '"':
			in = true
		case !in:
		case c == '"':
			in = false
		case c == '\\' && i+3 < len(v) && isDigit(v[i+1]) && isDigit(v[i+2]) && isDigit(v[i+3]):
			n, _ := strconv.ParseUint(v[i+1:i+4], base, 8)
			out = append(out, byte(n))
			i += 3
		case c == '\\' && i+1 < len(v):
			out = append(out, v[i+1])
			i++
		default:
			out = append(out, c)
		}
	}
	return string(out)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// caa splits a canonical CAA value.
func caa(v string) (int, string, string) {
	flags, rest, _ := strings.Cut(v, " ")
	tag, val, _ := strings.Cut(rest, " ")
	f, _ := strconv.Atoi(flags)
	return f, tag, strings.Trim(val, `"`)
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

package v1

import (
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DNS names, record types and values (contract v48, docs/dns-contract.md
// section 6). Every part of the DNS editor and the nameserver uses these
// helpers, so the controller, the nodes, the console's server-side checks
// and MCP agree on what a valid name and value is.
//
// Names on the wire are ASCII: lowercase, no trailing dot, internationalized
// labels as punycode A-labels ("xn--..."). ToASCIIName converts what a user
// typed; ToUnicodeName gives the form to display. The IDN mapping is the
// IDNA2008 core without Unicode tables the standard library lacks: labels
// are lowercased rune by rune and must consist of letters, digits, marks and
// hyphens; input is expected in NFC (what browsers and operating systems
// send). ß and ς are kept (non-transitional processing, like browsers).

// DNS limits.
const (
	MaxDNSNameLen  = 253
	MaxDNSLabelLen = 63
	// MinRecordTTL and MaxRecordTTL bound record and default TTLs.
	MinRecordTTL = 30
	MaxRecordTTL = 604800 // one week
	// MaxRecordValues bounds the values of one record set.
	MaxRecordValues = 100
	// MaxTXTValueBytes bounds one TXT value; it is sent as strings of at
	// most 255 bytes (TXTChunks).
	MaxTXTValueBytes = 4000
	// MaxCAAValueBytes bounds a CAA value.
	MaxCAAValueBytes = 1024
	// MaxRecordSetWireBytes bounds the wire size of one record set
	// (RecordSetWireSize) so any answer fits a TCP message.
	MaxRecordSetWireBytes = 16 << 10
	// MaxDomainRecordSets bounds the record sets of one domain.
	MaxDomainRecordSets = 10000
)

// RecordType is a DNS record type the editor handles.
type RecordType string

// Record types.
const (
	RecordA     RecordType = "A"
	RecordAAAA  RecordType = "AAAA"
	RecordCNAME RecordType = "CNAME"
	RecordMX    RecordType = "MX"
	RecordTXT   RecordType = "TXT"
	RecordNS    RecordType = "NS"
	RecordSRV   RecordType = "SRV"
	RecordCAA   RecordType = "CAA"
	// RecordALIAS is not a DNS type: at the apex of a hosted domain the
	// nameserver answers A and AAAA queries with the addresses of its
	// target. Only hosted domains (backend eridian) have it.
	RecordALIAS RecordType = "ALIAS"
)

// RecordTypes lists the types in display order.
func RecordTypes() []RecordType {
	return []RecordType{RecordA, RecordAAAA, RecordCNAME, RecordALIAS, RecordMX, RecordTXT, RecordNS, RecordSRV, RecordCAA}
}

// Valid reports whether t is a known type.
func (t RecordType) Valid() bool { return slices.Contains(RecordTypes(), t) }

// ---- names ----

// NameRule says which labels a name may have.
type NameRule int

const (
	// NameHost: letters, digits and hyphens (domains, nameserver names,
	// NS, MX and SRV targets).
	NameHost NameRule = iota
	// NameTarget: NameHost plus underscores (CNAME and ALIAS targets such
	// as s1._domainkey.example.net).
	NameTarget
	// NameOwner: NameTarget plus one leading "*" label (record names).
	NameOwner
)

// ToASCIIName lowercases s, drops one trailing dot and converts labels
// with non-ASCII letters to punycode A-labels. It checks nothing else:
// call ValidateDNSName on the result (NormalizeDNSName does both).
func ToASCIIName(s string) (string, error) {
	s = strings.TrimSuffix(strings.TrimSpace(s), ".")
	if s == "" {
		return "", nil
	}
	labels := strings.Split(s, ".")
	for i, l := range labels {
		ascii := true
		for j := 0; j < len(l); j++ {
			if l[j] >= utf8.RuneSelf {
				ascii = false
				break
			}
		}
		if ascii {
			labels[i] = strings.ToLower(l)
			continue
		}
		if !utf8.ValidString(l) {
			return "", Errorf(CodeInvalidArgument, "label %q is not valid UTF-8", l)
		}
		var b strings.Builder
		for _, r := range l {
			r = unicode.ToLower(r)
			if !uLabelRune(r) {
				return "", Errorf(CodeInvalidArgument, "label %q has the character %q, which domain names cannot have", l, r)
			}
			b.WriteRune(r)
		}
		enc, err := punyEncode(b.String())
		if err != nil {
			return "", Errorf(CodeInvalidArgument, "label %q cannot be encoded: %v", l, err)
		}
		labels[i] = "xn--" + enc
	}
	return strings.Join(labels, "."), nil
}

// uLabelRune reports whether r may be in an internationalized label: a
// letter, digit, combining mark or hyphen.
func uLabelRune(r rune) bool {
	return r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r)
}

// validALabel reports whether the part of an A-label after "xn--" decodes
// to a lowercase label of letters, digits, marks and hyphens.
func validALabel(s string) bool {
	u, err := punyDecode(s)
	if err != nil {
		return false
	}
	for _, r := range u {
		if !uLabelRune(r) || unicode.ToLower(r) != r {
			return false
		}
	}
	return true
}

// ToUnicodeName returns the display form of an ASCII name: A-labels
// decoded. Labels that do not decode stay as they are.
func ToUnicodeName(s string) string {
	if !strings.Contains(s, "xn--") {
		return s
	}
	labels := strings.Split(s, ".")
	for i, l := range labels {
		if strings.HasPrefix(l, "xn--") {
			if u, err := punyDecode(l[4:]); err == nil {
				labels[i] = u
			}
		}
	}
	return strings.Join(labels, ".")
}

// ValidateDNSName checks an ASCII name (lowercase, no trailing dot) under
// rule: lengths, label characters, hyphens, valid A-labels and wildcards.
func ValidateDNSName(n string, rule NameRule) error {
	if n == "" {
		return NewError(CodeInvalidArgument, "name required")
	}
	if len(n) > MaxDNSNameLen {
		return Errorf(CodeInvalidArgument, "name %q is longer than %d characters", n, MaxDNSNameLen)
	}
	labels := strings.Split(n, ".")
	for i, l := range labels {
		if l == "" {
			return Errorf(CodeInvalidArgument, "name %q has an empty label", n)
		}
		if len(l) > MaxDNSLabelLen {
			return Errorf(CodeInvalidArgument, "label %q of %q is longer than %d characters", l, n, MaxDNSLabelLen)
		}
		if l == "*" {
			if rule != NameOwner || i != 0 {
				return Errorf(CodeInvalidArgument, "%q: a wildcard must be the whole first label of a record name", n)
			}
			continue
		}
		for j := 0; j < len(l); j++ {
			c := l[j]
			switch {
			case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
			case c == '_' && rule != NameHost:
			case c >= 'A' && c <= 'Z':
				return Errorf(CodeInvalidArgument, "name %q must be lowercase", n)
			default:
				return Errorf(CodeInvalidArgument, "name %q has the character %q (letters, digits and hyphens only)", n, string(c))
			}
		}
		if l[0] == '-' || l[len(l)-1] == '-' {
			return Errorf(CodeInvalidArgument, "label %q of %q must not start or end with a hyphen", l, n)
		}
		if strings.HasPrefix(l, "xn--") && !validALabel(l[4:]) {
			return Errorf(CodeInvalidArgument, "label %q of %q is not a valid internationalized label", l, n)
		}
	}
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return Errorf(CodeInvalidArgument, "name %q has a numeric last label", n)
	}
	return nil
}

// NormalizeDNSName converts s (ToASCIIName) and validates it under rule.
func NormalizeDNSName(s string, rule NameRule) (string, error) {
	n, err := ToASCIIName(s)
	if err != nil {
		return "", err
	}
	return n, ValidateDNSName(n, rule)
}

// ApexName is the record name of a domain's apex.
const ApexName = "@"

// AbsoluteName is the fully qualified form of record name rel in domain.
func AbsoluteName(rel, domain string) string {
	if rel == "" || rel == ApexName {
		return domain
	}
	return rel + "." + domain
}

// RelativeName is the record name of fqdn in domain ("@" for the apex);
// ok is false when fqdn is not in domain.
func RelativeName(fqdn, domain string) (string, bool) {
	switch {
	case fqdn == domain:
		return ApexName, true
	case strings.HasSuffix(fqdn, "."+domain):
		return strings.TrimSuffix(fqdn, "."+domain), true
	}
	return "", false
}

// NormalizeRecordName turns what a user typed as a record name into its
// relative ASCII form: "" and "@" are the apex; a name ending with a dot is
// absolute; a name without one that equals the domain or ends with
// ".<domain>" is taken as absolute too (the common mistake of typing the
// full name); anything else is relative to domain.
func NormalizeRecordName(s, domain string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == ApexName {
		return ApexName, nil
	}
	abs := strings.HasSuffix(s, ".")
	n, err := ToASCIIName(s)
	if err != nil {
		return "", err
	}
	if rel, ok := RelativeName(n, domain); ok {
		return rel, ValidateDNSName(AbsoluteName(rel, domain), NameOwner)
	}
	if abs {
		return "", Errorf(CodeInvalidArgument, "%q is not in %s", s, domain)
	}
	return n, ValidateDNSName(AbsoluteName(n, domain), NameOwner)
}

// IsWildcard reports whether record name rel is a wildcard.
func IsWildcard(rel string) bool { return rel == "*" || strings.HasPrefix(rel, "*.") }

// ---- values ----

// RecordData is a parsed record value. Only the fields of its type are set.
type RecordData struct {
	Addr     netip.Addr // A, AAAA
	Target   string     // CNAME, ALIAS, NS, MX, SRV ("." for a null MX or SRV)
	Pref     uint16     // MX
	Priority uint16     // SRV
	Weight   uint16     // SRV
	Port     uint16     // SRV
	Text     string     // TXT
	CAAFlags uint8      // CAA
	CAATag   string     // CAA
	CAAValue string     // CAA
}

// CAA tags the editor accepts (RFC 8659, 8657 and 9495).
var CAATags = []string{"issue", "issuewild", "iodef", "issuemail", "issuevmc", "contactemail", "contactphone"}

func u16(s, what string) (uint16, error) {
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, Errorf(CodeInvalidArgument, "%s must be a number from 0 to 65535", what)
	}
	return uint16(n), nil
}

func targetName(s string, rule NameRule, allowRoot bool) (string, error) {
	if allowRoot && s == "." {
		return ".", nil
	}
	n, err := NormalizeDNSName(s, rule)
	if err != nil {
		return "", err
	}
	if !strings.Contains(n, ".") {
		return "", Errorf(CodeInvalidArgument, "target %q must be a fully qualified name such as host.example.com", s)
	}
	return n, nil
}

// ParseRecordValue parses one value of type t in its presentation form:
//
//	A      192.0.2.10
//	AAAA   2001:db8::10
//	CNAME  target.example.net          (absolute; one trailing dot allowed)
//	ALIAS  target.example.net
//	NS     ns1.example.net
//	MX     10 mail.example.com         ("0 ." is a null MX)
//	TXT    any text                    (UTF-8, no control characters but tab)
//	SRV    10 5 5060 sip.example.com   (priority weight port target; target "." = none)
//	CAA    0 issue "letsencrypt.org"   (flags tag "value")
func ParseRecordValue(t RecordType, v string) (RecordData, error) {
	var d RecordData
	if t != RecordTXT {
		v = strings.TrimSpace(v)
	}
	fields := strings.Fields(v)
	switch t {
	case RecordA, RecordAAAA:
		a, err := netip.ParseAddr(v)
		if err != nil || a.Zone() != "" {
			return d, Errorf(CodeInvalidArgument, "%q is not an IP address", v)
		}
		if t == RecordA && !a.Is4() {
			return d, Errorf(CodeInvalidArgument, "%q is not an IPv4 address (use AAAA for IPv6)", v)
		}
		if t == RecordAAAA && !a.Is6() {
			return d, Errorf(CodeInvalidArgument, "%q is not an IPv6 address (use A for IPv4)", v)
		}
		d.Addr = a
	case RecordCNAME, RecordALIAS:
		n, err := targetName(v, NameTarget, false)
		if err != nil {
			return d, err
		}
		d.Target = n
	case RecordNS:
		n, err := targetName(v, NameHost, false)
		if err != nil {
			return d, err
		}
		d.Target = n
	case RecordMX:
		if len(fields) != 2 {
			return d, Errorf(CodeInvalidArgument, "MX value %q must be \"<preference> <mail host>\"", v)
		}
		p, err := u16(fields[0], "MX preference")
		if err != nil {
			return d, err
		}
		n, err := targetName(fields[1], NameHost, true)
		if err != nil {
			return d, err
		}
		if n == "." && p != 0 {
			return d, NewError(CodeInvalidArgument, `a null MX is written "0 ."`)
		}
		d.Pref, d.Target = p, n
	case RecordSRV:
		if len(fields) != 4 {
			return d, Errorf(CodeInvalidArgument, "SRV value %q must be \"<priority> <weight> <port> <target>\"", v)
		}
		var err error
		if d.Priority, err = u16(fields[0], "SRV priority"); err != nil {
			return d, err
		}
		if d.Weight, err = u16(fields[1], "SRV weight"); err != nil {
			return d, err
		}
		if d.Port, err = u16(fields[2], "SRV port"); err != nil {
			return d, err
		}
		if d.Target, err = targetName(fields[3], NameHost, true); err != nil {
			return d, err
		}
	case RecordTXT:
		if len(v) > MaxTXTValueBytes {
			return d, Errorf(CodeInvalidArgument, "TXT value is longer than %d bytes", MaxTXTValueBytes)
		}
		if !utf8.ValidString(v) {
			return d, NewError(CodeInvalidArgument, "TXT value is not valid UTF-8")
		}
		for _, r := range v {
			if r != '\t' && unicode.IsControl(r) {
				return d, NewError(CodeInvalidArgument, "TXT value has a control character")
			}
		}
		d.Text = v
	case RecordCAA:
		// Tabs separate fields like spaces (zone files use both); a CAA
		// value itself is printable ASCII, so it never holds a tab.
		v = strings.ReplaceAll(v, "\t", " ")
		flags, rest, _ := strings.Cut(v, " ")
		rest = strings.TrimSpace(rest)
		tag, val, _ := strings.Cut(rest, " ")
		val = strings.TrimSpace(val)
		f, err := strconv.ParseUint(flags, 10, 8)
		if err != nil {
			return d, Errorf(CodeInvalidArgument, "CAA value %q must be \"<flags> <tag> \\\"<value>\\\"\" with flags 0 to 255", v)
		}
		tag = strings.ToLower(tag)
		if !slices.Contains(CAATags, tag) {
			return d, Errorf(CodeInvalidArgument, "CAA tag %q must be one of %s", tag, strings.Join(CAATags, ", "))
		}
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		if len(val) > MaxCAAValueBytes || strings.ContainsAny(val, "\"\\") {
			return d, Errorf(CodeInvalidArgument, "CAA value must be at most %d bytes without quotes or backslashes", MaxCAAValueBytes)
		}
		for i := 0; i < len(val); i++ {
			if val[i] < 0x20 || val[i] > 0x7e {
				return d, NewError(CodeInvalidArgument, "CAA value must be printable ASCII")
			}
		}
		d.CAAFlags, d.CAATag, d.CAAValue = uint8(f), tag, val
	default:
		return d, Errorf(CodeInvalidArgument, "unknown record type %q", t)
	}
	return d, nil
}

// String is d's canonical presentation form for type t.
func (d RecordData) String(t RecordType) string {
	switch t {
	case RecordA, RecordAAAA:
		return d.Addr.String()
	case RecordCNAME, RecordALIAS, RecordNS:
		return d.Target
	case RecordMX:
		return fmt.Sprintf("%d %s", d.Pref, d.Target)
	case RecordSRV:
		return fmt.Sprintf("%d %d %d %s", d.Priority, d.Weight, d.Port, d.Target)
	case RecordTXT:
		return d.Text
	case RecordCAA:
		return fmt.Sprintf("%d %s %q", d.CAAFlags, d.CAATag, d.CAAValue)
	}
	return ""
}

// NormalizeRecordValue returns v's canonical form (ParseRecordValue then
// String): what the controller stores and compares.
func NormalizeRecordValue(t RecordType, v string) (string, error) {
	d, err := ParseRecordValue(t, v)
	if err != nil {
		return "", err
	}
	return d.String(t), nil
}

// TXTChunks splits a TXT value into the strings of at most 255 bytes it is
// sent as, never inside a UTF-8 character. An empty value is one empty
// string.
func TXTChunks(v string) []string {
	if v == "" {
		return []string{""}
	}
	var out []string
	for len(v) > 255 {
		cut := 255
		for cut > 0 && !utf8.RuneStart(v[cut]) {
			cut--
		}
		out = append(out, v[:cut])
		v = v[cut:]
	}
	return append(out, v)
}

// RecordSetWireSize estimates the wire bytes of a record set with owner
// name fqdn (uncompressed): what MaxRecordSetWireBytes bounds.
func RecordSetWireSize(fqdn string, t RecordType, values []string) int {
	nameLen := func(n string) int {
		if n == "." {
			return 1
		}
		return len(n) + 2
	}
	total := 0
	for _, v := range values {
		d, err := ParseRecordValue(t, v)
		if err != nil {
			continue
		}
		rd := 0
		switch t {
		case RecordA:
			rd = 4
		case RecordAAAA:
			rd = 16
		case RecordCNAME, RecordALIAS, RecordNS:
			rd = nameLen(d.Target)
		case RecordMX:
			rd = 2 + nameLen(d.Target)
		case RecordSRV:
			rd = 6 + nameLen(d.Target)
		case RecordTXT:
			for _, c := range TXTChunks(d.Text) {
				rd += 1 + len(c)
			}
		case RecordCAA:
			rd = 2 + len(d.CAATag) + len(d.CAAValue)
		}
		if t == RecordALIAS {
			rd = 16 // answered as addresses
		}
		total += nameLen(fqdn) + 10 + rd
	}
	return total
}

// ValidateTTL checks a record or default TTL (0: inherit).
func ValidateTTL(ttl int) error {
	if ttl != 0 && (ttl < MinRecordTTL || ttl > MaxRecordTTL) {
		return Errorf(CodeInvalidArgument, "ttl must be 0 (default) or %d to %d seconds", MinRecordTTL, MaxRecordTTL)
	}
	return nil
}

// ---- punycode (RFC 3492) ----

const (
	punyBase        = 36
	punyTMin        = 1
	punyTMax        = 26
	punySkew        = 38
	punyDamp        = 700
	punyInitialBias = 72
	punyInitialN    = 128
)

func punyAdapt(delta, numPoints int, first bool) int {
	if first {
		delta /= punyDamp
	} else {
		delta /= 2
	}
	delta += delta / numPoints
	k := 0
	for delta > ((punyBase-punyTMin)*punyTMax)/2 {
		delta /= punyBase - punyTMin
		k += punyBase
	}
	return k + (punyBase-punyTMin+1)*delta/(delta+punySkew)
}

func punyDigit(d int) byte {
	if d < 26 {
		return byte('a' + d)
	}
	return byte('0' + d - 26)
}

func punyEncode(s string) (string, error) {
	rs := []rune(s)
	var out []byte
	for _, r := range rs {
		if r < 0x80 {
			out = append(out, byte(r))
		}
	}
	b := len(out)
	h := b
	if b > 0 {
		out = append(out, '-')
	}
	n, delta, bias := punyInitialN, 0, punyInitialBias
	for h < len(rs) {
		m := math.MaxInt32
		for _, r := range rs {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}
		if (m - n) > (math.MaxInt32-delta)/(h+1) {
			return "", fmt.Errorf("overflow")
		}
		delta += (m - n) * (h + 1)
		n = m
		for _, r := range rs {
			if int(r) < n {
				delta++
			}
			if int(r) == n {
				q := delta
				for k := punyBase; ; k += punyBase {
					t := k - bias
					if t < punyTMin {
						t = punyTMin
					} else if t > punyTMax {
						t = punyTMax
					}
					if q < t {
						break
					}
					out = append(out, punyDigit(t+(q-t)%(punyBase-t)))
					q = (q - t) / (punyBase - t)
				}
				out = append(out, punyDigit(q))
				bias = punyAdapt(delta, h+1, h == b)
				delta = 0
				h++
			}
		}
		delta++
		n++
	}
	return string(out), nil
}

func punyDecode(s string) (string, error) {
	if s == "" {
		return "", fmt.Errorf("empty")
	}
	var out []rune
	pos := 0
	if i := strings.LastIndexByte(s, '-'); i >= 0 {
		for _, c := range s[:i] {
			if c >= 0x80 {
				return "", fmt.Errorf("non-ASCII basic code point")
			}
			out = append(out, c)
		}
		pos = i + 1
	}
	n, i, bias := punyInitialN, 0, punyInitialBias
	for pos < len(s) {
		oldi, w := i, 1
		for k := punyBase; ; k += punyBase {
			if pos >= len(s) {
				return "", fmt.Errorf("truncated")
			}
			c := s[pos]
			pos++
			var digit int
			switch {
			case c >= 'a' && c <= 'z':
				digit = int(c - 'a')
			case c >= '0' && c <= '9':
				digit = int(c-'0') + 26
			default:
				return "", fmt.Errorf("bad digit %q", c)
			}
			if digit > (math.MaxInt32-i)/w {
				return "", fmt.Errorf("overflow")
			}
			i += digit * w
			t := k - bias
			if t < punyTMin {
				t = punyTMin
			} else if t > punyTMax {
				t = punyTMax
			}
			if digit < t {
				break
			}
			if w > math.MaxInt32/(punyBase-t) {
				return "", fmt.Errorf("overflow")
			}
			w *= punyBase - t
		}
		bias = punyAdapt(i-oldi, len(out)+1, oldi == 0)
		if i/(len(out)+1) > math.MaxInt32-n {
			return "", fmt.Errorf("overflow")
		}
		n += i / (len(out) + 1)
		i %= len(out) + 1
		if n > utf8.MaxRune || (n >= 0xd800 && n <= 0xdfff) {
			return "", fmt.Errorf("invalid code point")
		}
		out = slices.Insert(out, i, rune(n))
		i++
	}
	// A valid A-label holds at least one non-ASCII character and is in
	// canonical (lowercase, re-encodable) form.
	u := string(out)
	if enc, err := punyEncode(u); err != nil || enc != s {
		return "", fmt.Errorf("not canonical")
	}
	ascii := true
	for _, r := range out {
		if r >= 0x80 {
			ascii = false
		}
	}
	if ascii {
		return "", fmt.Errorf("no non-ASCII character")
	}
	return u, nil
}

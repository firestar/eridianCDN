package dnshost

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// Zone files (contract section 5): an RFC 1035 master file parser for
// import and the exporter. The parser keeps going after a bad line and
// reports every one with its line number.

// lineError is one line the parser could not read.
type lineError struct {
	line int
	msg  string
}

func (e lineError) problem() apiv1.DNSProblem {
	return apiv1.DNSProblem{Field: "content", Code: apiv1.CodeInvalidArgument, Message: fmt.Sprintf("line %d: %s", e.line, e.msg)}
}

// parsed is a zone file read into record sets of a domain.
type parsed struct {
	sets    []apiv1.DNSRecordSet // normalized, sorted
	skipped []apiv1.DNSWarning
	errs    []lineError
}

// maxZoneFileErrors bounds the reported line errors.
const maxZoneFileErrors = 100

// zfRecord is one record line before grouping.
type zfRecord struct {
	line  int
	owner string // absolute, lowercase, no trailing dot
	ttl   int
	typ   string
	rdata []string // tokens (quoted strings unquoted, marked by quoted)
	quote []bool
}

// parseZoneFile reads content as records of domain (hosted says whether
// apex NS are replaced by the domain's nameservers).
func parseZoneFile(content, domain string, hosted bool) parsed {
	var out parsed
	origin := domain
	defTTL := -1
	lastOwner := ""
	lastTTL := -1
	var recs []zfRecord
	addErr := func(line int, format string, a ...any) {
		if len(out.errs) < maxZoneFileErrors {
			out.errs = append(out.errs, lineError{line, fmt.Sprintf(format, a...)})
		}
	}
	skip := func(line int, code, name string, t apiv1.RecordType, format string, a ...any) {
		if len(out.skipped) < apiv1.MaxDNSWarnings {
			out.skipped = append(out.skipped, apiv1.DNSWarning{Code: code, Name: name, Type: t, Message: fmt.Sprintf("line %d: ", line) + fmt.Sprintf(format, a...)})
		}
	}
	for _, ent := range entries(content, addErr) {
		toks, quoted, line := ent.toks, ent.quoted, ent.line
		if len(toks) == 0 {
			continue
		}
		if !quoted[0] && strings.HasPrefix(toks[0], "$") {
			switch strings.ToUpper(toks[0]) {
			case "$ORIGIN":
				if len(toks) != 2 {
					addErr(line, "$ORIGIN takes one name")
					continue
				}
				o, err := absName(toks[1], origin)
				if err != nil {
					addErr(line, "$ORIGIN %s: %s", toks[1], err)
					continue
				}
				origin = o
			case "$TTL":
				if len(toks) != 2 {
					addErr(line, "$TTL takes one value")
					continue
				}
				t, err := parseTTL(toks[1])
				if err != nil {
					addErr(line, "$TTL: %s", err)
					continue
				}
				defTTL = t
			default:
				skip(line, apiv1.WarnUnsupportedType, "", "", "%s is not supported; the line was skipped", toks[0])
			}
			continue
		}
		i := 0
		owner := lastOwner
		if !ent.blankOwner {
			o, err := absName(toks[0], origin)
			if err != nil {
				addErr(line, "owner %q: %s", toks[0], err)
				lastOwner = ""
				continue
			}
			owner = o
			i = 1
		}
		if owner == "" {
			addErr(line, "the line has no owner name and no earlier line set one")
			continue
		}
		lastOwner = owner
		ttl, class := -1, ""
		for ; i < len(toks) && !quoted[i]; i++ {
			u := strings.ToUpper(toks[i])
			if t, err := parseTTL(toks[i]); err == nil && ttl < 0 && toks[i][0] >= '0' && toks[i][0] <= '9' {
				ttl = t
				continue
			}
			if class == "" && (u == "IN" || u == "CH" || u == "HS" || u == "CS" || u == "NONE" || u == "ANY") {
				class = u
				continue
			}
			break
		}
		if i >= len(toks) {
			addErr(line, "no record type")
			continue
		}
		typ := strings.ToUpper(toks[i])
		if class != "" && class != "IN" {
			skip(line, apiv1.WarnUnsupportedType, "", "", "class %s is not supported; the line was skipped", class)
			continue
		}
		if ttl < 0 {
			switch {
			case defTTL >= 0:
				ttl = defTTL
			case lastTTL >= 0:
				ttl = lastTTL
			default:
				ttl = 0
			}
		}
		lastTTL = ttl
		recs = append(recs, zfRecord{line: line, owner: owner, ttl: ttl, typ: typ, rdata: toks[i+1:], quote: quoted[i+1:]})
	}
	// Group by name and type.
	type group struct {
		set   apiv1.DNSRecordSet
		lines []int
	}
	groups := map[string]*group{}
	var order []string
	for _, r := range recs {
		rel, in := apiv1.RelativeName(r.owner, domain)
		if !in {
			skip(r.line, apiv1.WarnOutOfZone, r.owner, apiv1.RecordType(r.typ), "%s is not in %s; skipped", r.owner, domain)
			continue
		}
		// The record name as the change set path will read it
		// (NormalizeRecordName): a relative name that itself ends with the
		// domain ("www.example.com" without the dot) is the full name, so
		// "example.com" there is the apex. Checking the apex rules below on
		// that name keeps an apex NS or SOA from slipping in (card D8 fuzz).
		if n, err := apiv1.NormalizeRecordName(rel, domain); err == nil {
			rel = n
		}
		t := apiv1.RecordType(r.typ)
		switch {
		case r.typ == "SOA":
			skip(r.line, apiv1.WarnSOAIgnored, rel, "SOA", "the SOA comes from the domain's settings; skipped")
			continue
		case hosted && t == apiv1.RecordNS && rel == apiv1.ApexName:
			skip(r.line, apiv1.WarnApexNSReplaced, rel, t, "the apex NS records follow the domain's nameservers; skipped")
			continue
		case !t.Valid():
			skip(r.line, apiv1.WarnUnsupportedType, rel, t, "type %s is not supported by the editor; skipped", r.typ)
			continue
		}
		value, err := rdataValue(t, r.rdata, r.quote, origin)
		if err != nil {
			addErr(r.line, "%s %s: %s", rel, r.typ, err)
			continue
		}
		c, err := apiv1.NormalizeRecordValue(t, value)
		if err != nil {
			addErr(r.line, "%s %s: %s", rel, r.typ, errMessage(err))
			continue
		}
		ttl := r.ttl
		if ttl != 0 && ttl < apiv1.MinRecordTTL {
			skip(r.line, apiv1.WarnTTLRaised, rel, t, "TTL %d raised to %d", ttl, apiv1.MinRecordTTL)
			ttl = apiv1.MinRecordTTL
		}
		if ttl > apiv1.MaxRecordTTL {
			addErr(r.line, "TTL %d is above %d", ttl, apiv1.MaxRecordTTL)
			continue
		}
		key := apiv1.RecordKey(rel, t)
		g := groups[key]
		if g == nil {
			g = &group{set: apiv1.DNSRecordSet{Name: rel, Type: t, TTL: ttl}}
			groups[key] = g
			order = append(order, key)
		}
		if slices.Contains(g.set.Values, c) {
			skip(r.line, apiv1.WarnDuplicateMerged, rel, t, "duplicate of an earlier %s record; merged", r.typ)
			continue
		}
		if ttl != 0 && (g.set.TTL == 0 || ttl < g.set.TTL) {
			g.set.TTL = ttl // the set's TTL is its lowest
		}
		g.set.Values = append(g.set.Values, c)
		g.lines = append(g.lines, r.line)
	}
	for _, key := range order {
		g := groups[key]
		rs := g.set
		if err := apiv1.NormalizeRecordSet(&rs, domain, hosted); err != nil {
			addErr(g.lines[0], "%s %s: %s", g.set.Name, g.set.Type, errMessage(err))
			continue
		}
		out.sets = append(out.sets, rs)
	}
	sortSets(out.sets)
	return out
}

func errMessage(err error) string {
	if e, ok := err.(*apiv1.Error); ok {
		return e.Message
	}
	return err.Error()
}

type entry struct {
	line       int
	toks       []string
	quoted     []bool
	blankOwner bool
}

// entries splits content into logical entries: comments dropped,
// parentheses joined, quoted strings kept with their escapes resolved.
func entries(content string, addErr func(int, string, ...any)) []entry {
	var out []entry
	var cur *entry
	depth := 0
	line := 1
	i := 0
	n := len(content)
	startLine := func() {
		if cur == nil {
			cur = &entry{line: line}
			cur.blankOwner = i < n && (content[i] == ' ' || content[i] == '\t')
		}
	}
	flush := func() {
		if cur != nil && len(cur.toks) > 0 {
			out = append(out, *cur)
		}
		cur = nil
	}
	for i < n {
		c := content[i]
		switch {
		case c == '\n':
			line++
			i++
			if depth == 0 {
				flush()
			}
		case c == '\r':
			i++
		case c == ' ' || c == '\t':
			startLine()
			i++
		case c == ';':
			for i < n && content[i] != '\n' {
				i++
			}
		case c == '(':
			startLine()
			depth++
			i++
		case c == ')':
			startLine()
			if depth == 0 {
				addErr(line, "unbalanced )")
			} else {
				depth--
			}
			i++
		case c == '"':
			startLine()
			i++
			var b strings.Builder
			closed := false
			for i < n {
				ch := content[i]
				if ch == '"' {
					closed = true
					i++
					break
				}
				if ch == '\n' {
					break
				}
				if ch == '\\' && i+1 < n {
					if i+3 < n && isDigit(content[i+1]) && isDigit(content[i+2]) && isDigit(content[i+3]) {
						v, _ := strconv.Atoi(content[i+1 : i+4])
						if v > 255 {
							addErr(line, "escape \\%s is above 255", content[i+1:i+4])
						}
						b.WriteByte(byte(v))
						i += 4
						continue
					}
					b.WriteByte(content[i+1])
					i += 2
					continue
				}
				b.WriteByte(ch)
				i++
			}
			if !closed {
				addErr(line, "unterminated quoted string")
			}
			cur.toks = append(cur.toks, b.String())
			cur.quoted = append(cur.quoted, true)
		default:
			startLine()
			j := i
			for j < n && !strings.ContainsRune(" \t\r\n;()\"", rune(content[j])) {
				if content[j] == '\\' && j+1 < n {
					j++
				}
				j++
			}
			cur.toks = append(cur.toks, content[i:j])
			cur.quoted = append(cur.quoted, false)
			i = j
		}
	}
	if depth != 0 {
		addErr(line, "unbalanced (")
	}
	flush()
	return out
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// absName resolves a zone file name against origin ("@": origin).
func absName(s, origin string) (string, error) {
	if s == "@" {
		return origin, nil
	}
	s = unescapeName(s)
	var n string
	if strings.HasSuffix(s, ".") {
		n = strings.TrimSuffix(s, ".")
	} else {
		n = s + "." + origin
	}
	a, err := apiv1.ToASCIIName(n)
	if err != nil {
		return "", fmt.Errorf("%s", errMessage(err))
	}
	return a, nil
}

func unescapeName(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if i+3 < len(s) && isDigit(s[i+1]) && isDigit(s[i+2]) && isDigit(s[i+3]) {
				v, _ := strconv.Atoi(s[i+1 : i+4])
				b.WriteByte(byte(v))
				i += 3
				continue
			}
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseTTL reads a TTL with optional units (1h, 2d, 1w, 1h30m).
func parseTTL(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty TTL")
	}
	if n, err := strconv.ParseUint(s, 10, 31); err == nil {
		return int(n), nil
	}
	total, num := 0, -1
	for _, c := range strings.ToLower(s) {
		if c >= '0' && c <= '9' {
			if num < 0 {
				num = 0
			}
			num = num*10 + int(c-'0')
			if num > 1<<30 {
				return 0, fmt.Errorf("TTL %q is too large", s)
			}
			continue
		}
		mult := map[rune]int{'s': 1, 'm': 60, 'h': 3600, 'd': 86400, 'w': 604800}[c]
		if mult == 0 || num < 0 {
			return 0, fmt.Errorf("%q is not a TTL", s)
		}
		total += num * mult
		num = -1
	}
	if num >= 0 || total > 1<<31-1 {
		return 0, fmt.Errorf("%q is not a TTL", s)
	}
	return total, nil
}

// rdataValue is the presentation value of a record's data tokens.
func rdataValue(t apiv1.RecordType, toks []string, quoted []bool, origin string) (string, error) {
	target := func(s string) (string, error) {
		if s == "." {
			return ".", nil
		}
		return absName(s, origin)
	}
	need := func(n int) error {
		if len(toks) != n {
			return fmt.Errorf("expects %d fields, got %d", n, len(toks))
		}
		return nil
	}
	switch t {
	case apiv1.RecordA, apiv1.RecordAAAA:
		if err := need(1); err != nil {
			return "", err
		}
		return toks[0], nil
	case apiv1.RecordCNAME, apiv1.RecordALIAS, apiv1.RecordNS:
		if err := need(1); err != nil {
			return "", err
		}
		return target(toks[0])
	case apiv1.RecordMX:
		if err := need(2); err != nil {
			return "", err
		}
		h, err := target(toks[1])
		return toks[0] + " " + h, err
	case apiv1.RecordSRV:
		if err := need(4); err != nil {
			return "", err
		}
		h, err := target(toks[3])
		return strings.Join(toks[:3], " ") + " " + h, err
	case apiv1.RecordTXT:
		if len(toks) == 0 {
			return "", fmt.Errorf("a TXT record needs a string")
		}
		return strings.Join(toks, ""), nil // several strings are one value
	case apiv1.RecordCAA:
		if err := need(3); err != nil {
			return "", err
		}
		return toks[0] + " " + toks[1] + " " + strconv.Quote(toks[2]), nil
	}
	return "", fmt.Errorf("unsupported type %s", t)
}

// ---- export ----

// quoteTXT is a TXT value as zone file strings: TXTChunks, each quoted
// with `"` and `\` escaped and other bytes outside printable ASCII as \DDD.
func quoteTXT(v string) string {
	var parts []string
	for _, c := range apiv1.TXTChunks(v) {
		var b strings.Builder
		b.WriteByte('"')
		for i := 0; i < len(c); i++ {
			ch := c[i]
			switch {
			case ch == '"' || ch == '\\':
				b.WriteByte('\\')
				b.WriteByte(ch)
			case ch < 0x20 || ch > 0x7e:
				fmt.Fprintf(&b, "\\%03d", ch)
			default:
				b.WriteByte(ch)
			}
		}
		b.WriteByte('"')
		parts = append(parts, b.String())
	}
	return strings.Join(parts, " ")
}

func exportValue(t apiv1.RecordType, v string) string {
	d, err := apiv1.ParseRecordValue(t, v)
	if err != nil {
		return v
	}
	dot := func(n string) string {
		if n == "." {
			return "."
		}
		return n + "."
	}
	switch t {
	case apiv1.RecordCNAME, apiv1.RecordALIAS, apiv1.RecordNS:
		return dot(d.Target)
	case apiv1.RecordMX:
		return fmt.Sprintf("%d %s", d.Pref, dot(d.Target))
	case apiv1.RecordSRV:
		return fmt.Sprintf("%d %d %d %s", d.Priority, d.Weight, d.Port, dot(d.Target))
	case apiv1.RecordTXT:
		return quoteTXT(d.Text)
	}
	return d.String(t)
}

// exportZone writes a domain's sets (system ones included) as a master
// file; read-only provider sets become comments.
func exportZone(dom *apiv1.DNSDomain, sets []apiv1.DNSRecordSet, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "; Zone %s", dom.Name)
	if dom.Backend == apiv1.DNSBackendEridian {
		fmt.Fprintf(&b, ", serial %d", dom.Serial)
	}
	fmt.Fprintf(&b, ", exported by Eridian at %s\n; ALIAS lines are Eridian extensions (apex only).\n", now.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "$ORIGIN %s.\n$TTL %d\n", dom.Name, dom.EffectiveTTL())
	order := func(rs apiv1.DNSRecordSet) int {
		switch {
		case rs.Type == "SOA":
			return 0
		case rs.Name == apiv1.ApexName && rs.Type == apiv1.RecordNS:
			return 1
		}
		return 2
	}
	sorted := slices.Clone(sets)
	slices.SortStableFunc(sorted, func(a, c apiv1.DNSRecordSet) int { return order(a) - order(c) })
	for _, rs := range sorted {
		name := rs.Name
		ttl := ""
		if rs.TTL != 0 {
			ttl = strconv.Itoa(rs.TTL) + " "
		}
		prefix := ""
		if rs.ReadOnly && rs.Type != "SOA" {
			prefix = "; read-only (" + rs.ReadOnlyReason + "): "
		}
		for _, v := range rs.Values {
			val := v
			if rs.Type != "SOA" {
				val = exportValue(rs.Type, v)
			}
			fmt.Fprintf(&b, "%s%s\t%sIN\t%s\t%s\n", prefix, name, ttl, rs.Type, val)
		}
	}
	return b.String()
}

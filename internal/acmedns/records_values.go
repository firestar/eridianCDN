package acmedns

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
)

// Record values between the providers' presentation forms and the
// editor's canonical form (apiv1.NormalizeRecordValue, contract v48
// section 6.3). Providers write absolute names with or without a trailing
// dot and TXT values as quoted strings with escapes; the editor compares
// canonical values only.

// norm is a DNS name lowercase without the trailing dot.
func norm(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
}

// editableType reports whether provider domains edit type t (every
// RecordTypes entry but ALIAS, which only hosted domains have).
func editableType(t string) bool {
	rt := apiv1.RecordType(t)
	return rt.Valid() && rt != apiv1.RecordALIAS
}

// canonValues returns the canonical, sorted, unique form of vals of type
// t. When a value cannot be represented, it returns vals sorted as given
// and the reason (the set is then read-only, never rewritten).
func canonValues(t string, vals []string) ([]string, string) {
	if !editableType(t) {
		out := slices.Clone(vals)
		slices.Sort(out)
		return slices.Compact(out), ""
	}
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		c, err := apiv1.NormalizeRecordValue(apiv1.RecordType(t), v)
		if err != nil {
			msg := err.Error()
			if e, ok := err.(*apiv1.Error); ok {
				msg = e.Message
			}
			raw := slices.Clone(vals)
			slices.Sort(raw)
			return slices.Compact(raw), "the value " + strconv.Quote(truncate(v, 80)) + " cannot be edited here (" + msg + "); change it at the provider"
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out, ""
}

// dotted is canonical value v of type t with its names absolute (one
// trailing dot), the zone file presentation Route 53, Google and RFC 2136
// tools use. TXT values are not changed (see quoteChunks).
func dotted(t apiv1.RecordType, v string) string {
	d, err := apiv1.ParseRecordValue(t, v)
	if err != nil {
		return v
	}
	abs := func(n string) string {
		if n == "." {
			return "."
		}
		return n + "."
	}
	switch t {
	case apiv1.RecordCNAME, apiv1.RecordNS, apiv1.RecordALIAS:
		return abs(d.Target)
	case apiv1.RecordMX:
		return fmt.Sprintf("%d %s", d.Pref, abs(d.Target))
	case apiv1.RecordSRV:
		return fmt.Sprintf("%d %d %d %s", d.Priority, d.Weight, d.Port, abs(d.Target))
	}
	return d.String(t)
}

// quoteChunks is TXT value v as quoted strings of at most 255 bytes
// (apiv1.TXTChunks) separated by spaces. '"' and '\' are escaped with a
// backslash, bytes outside printable ASCII as \ooo (octal, Route 53) or
// \DDD (decimal, RFC 1035).
func quoteChunks(v string, octal bool) string {
	parts := apiv1.TXTChunks(v)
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

// parseQuoted reads presentation TXT data: one or more quoted strings
// (joined) or one unquoted word. Escapes: \X for any X, \ooo (octal) or
// \DDD (decimal). ok is false for malformed input.
func parseQuoted(s string, octal bool) (string, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, `"`) {
		return s, true
	}
	var out []byte
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i == len(s) {
			break
		}
		if s[i] != '"' {
			return "", false
		}
		i++
		closed := false
		for i < len(s) {
			c := s[i]
			if c == '"' {
				i++
				closed = true
				break
			}
			if c == '\\' && i+1 < len(s) {
				if n, w := escapedByte(s[i+1:], octal); w > 0 {
					out = append(out, n)
					i += 1 + w
					continue
				}
				out = append(out, s[i+1])
				i += 2
				continue
			}
			out = append(out, c)
			i++
		}
		if !closed {
			return "", false
		}
	}
	return string(out), true
}

// escapedByte decodes three digits at the start of s (octal or decimal);
// w is 0 when s does not start with three digits.
func escapedByte(s string, octal bool) (byte, int) {
	if len(s) < 3 {
		return 0, 0
	}
	base, maxDigit := 10, byte('9')
	if octal {
		base, maxDigit = 8, '7'
	}
	for k := 0; k < 3; k++ {
		if s[k] < '0' || s[k] > maxDigit {
			return 0, 0
		}
	}
	n, err := strconv.ParseUint(s[:3], base, 16)
	if err != nil || n > 255 {
		return 0, 0
	}
	return byte(n), 3
}

// unescapeName decodes \ooo (octal, Route 53: \052 is '*') or \DDD
// escapes in a DNS name and returns it lowercase without the trailing dot.
func unescapeName(s string, octal bool) string {
	if strings.Contains(s, `\`) {
		var b []byte
		for i := 0; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				if n, w := escapedByte(s[i+1:], octal); w > 0 {
					b = append(b, n)
					i += w
					continue
				}
				b = append(b, s[i+1])
				i++
				continue
			}
			b = append(b, s[i])
		}
		s = string(b)
	}
	return strings.TrimSuffix(strings.ToLower(s), ".")
}

// presentationValues turns provider presentation values (names with or
// without dots, TXT quoted) into what canonValues takes.
func presentationValues(t string, vals []string, octal bool) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if t == string(apiv1.RecordTXT) {
			if s, ok := parseQuoted(v, octal); ok {
				v = s
			}
		}
		out = append(out, v)
	}
	return out
}

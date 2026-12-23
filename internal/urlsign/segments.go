package urlsign

import "strings"

// How origin servers, and proxies in front of them, may read a path. The
// edge compares paths as text, so a segment that another server takes for
// ".." would lead out of a signed folder or into a guarded one.

// PlainSegment reads a path segment like the most lenient server: it ends at
// a ";parameter" (Java servers) or a ":stream" name, and spaces around it
// and dots at its end do not count (Windows). The result is ".." for the
// folder above and "" for no folder at all.
func PlainSegment(s string) string {
	if at := strings.IndexAny(s, ";:"); at >= 0 {
		s = s[:at]
	}
	if s = strings.Trim(s, " "); s == ".." {
		return s
	}
	return strings.TrimRight(s, ". ")
}

// maxReadings bounds how often a path is decoded once more.
const maxReadings = 4

// spelled are other spellings of dot, slash and backslash: overlong UTF-8,
// the %u form, and the characters that some systems map to them.
var spelled = strings.NewReplacer(
	`\`, "/", "\uff3c", "/", "\ufe68", "/", "\uff0f", "/",
	"\uff0e", ".", "\u2024", ".", "\ufe52", ".", "\u2025", "..",
	"\xc0\xae", ".", "\xe0\x80\xae", ".", "\xc0\xaf", "/", "\xe0\x80\xaf", "/", "\xc1\x9c", "/",
	"%u002e", ".", "%u002E", ".", "%u002f", "/", "%u002F", "/", "%u005c", "/", "%u005C", "/")

// AnyReading reports whether f holds for the decoded path p in one of the
// ways a server may read it: as it is, with other spellings of dots and
// slashes, or decoded again.
func AnyReading(p string, f func(string) bool) bool {
	for range maxReadings {
		q := p
		if hasOther(p) {
			q = spelled.Replace(p)
		}
		if f(q) {
			return true
		}
		next := unescape(p, false)
		if next == p {
			return false
		}
		p = next
	}
	return false
}

func hasOther(p string) bool {
	for i := range len(p) {
		if p[i] >= 0x80 || p[i] == '\\' || p[i] == '%' {
			return true
		}
	}
	return false
}

// HasDotSegment reports whether a server may read a segment of the decoded
// path p as "." or "..", as in "/a/..;/b", "/a/..%20/b" or "/a/%252e%252e/b".
func HasDotSegment(p string) bool {
	return AnyReading(p, func(p string) bool {
		if !strings.Contains(p, ".") {
			return false
		}
		for seg := range strings.SplitSeq(p, "/") {
			// What follows a "?", "#" or control character may be cut off.
			if at := strings.IndexFunc(seg, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '?' || r == '#' }); at >= 0 {
				if dots(seg[:at]) {
					return true
				}
				seg = strings.Map(func(r rune) rune {
					if r < 0x20 || r == 0x7f {
						return -1
					}
					return r
				}, seg)
			}
			if dots(seg) {
				return true
			}
		}
		return false
	})
}

// dots reports whether seg is nothing but dots to a lenient server.
func dots(seg string) bool {
	switch PlainSegment(seg) {
	case "..":
		return true
	case "":
		return strings.HasPrefix(strings.TrimLeft(seg, " "), ".")
	}
	return false
}

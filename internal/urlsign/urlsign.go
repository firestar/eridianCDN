// Package urlsign makes and checks signed, expiring URLs
// (docs/edge-features-contract.md section 9). The edge, the controller and
// `eridian sign-url` share it, so there is one reading of the format.
//
// Nothing here returns or logs a key, a signature or a query in an error.
package urlsign

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Parameters of a signed URL. Every name starting with "eri_" is reserved
// on a service with signed URLs.
const (
	ParamExpires   = "eri_exp"
	ParamPrefix    = "eri_prefix"
	ParamIP        = "eri_ip"
	ParamSignature = "eri_sig"
	reservedPrefix = "eri_"
)

const (
	version = "eridian-url-v1"
	// Skew is how long after its expiry a link still works, for clocks that
	// disagree.
	Skew = 60 * time.Second
	// MinKeyLen and MaxKeyLen bound a signing key, in bytes.
	MinKeyLen = 32
	MaxKeyLen = 64
	// MaxQueryLen and MaxPathLen bound what is looked at for a signature.
	MaxQueryLen = 16 << 10
	MaxPathLen  = 8 << 10
	// maxExpires keeps time arithmetic far from overflow (year 5138).
	maxExpires = 99999999999
)

// Reason says why a request is refused; it is part of the edge's answer.
type Reason string

const (
	OK           Reason = ""
	Missing      Reason = "signature_missing"
	Invalid      Reason = "signature_invalid"
	Expired      Reason = "link_expired"
	TooLong      Reason = "link_too_long"
	WrongAddress Reason = "link_wrong_address"
)

// sigEncoding is strict: a signature has exactly one spelling.
var sigEncoding = base64.RawURLEncoding.Strict()

var sigLen = sigEncoding.EncodedLen(sha256.Size)

// ParseKey reads a signing key in its text form (base64url, padding
// optional). Errors never contain the key.
func ParseKey(s string) ([]byte, error) {
	key, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(s), "="))
	if err != nil {
		return nil, errors.New("the key must be base64url text")
	}
	if len(key) < MinKeyLen || len(key) > MaxKeyLen {
		return nil, errors.New("the key must be 32 to 64 bytes long")
	}
	return key, nil
}

// FormatKey is the text form of key.
func FormatKey(key []byte) string { return base64.RawURLEncoding.EncodeToString(key) }

// Link is what a signature covers.
type Link struct {
	ServiceID string
	Expires   int64 // Unix seconds
	// Prefix: Path is a folder (ending in "/") and the link opens everything
	// below it. Otherwise Path is the one request path.
	Prefix bool
	// Path is percent-decoded and includes the service's path prefix.
	Path string
	// IP binds the link to a client (CanonicalIP); empty: anyone.
	IP string
	// Query is the raw query without eri_ parameters. It is not signed for
	// prefix links.
	Query string
}

func (l *Link) message() []byte {
	kind, query := "path", l.Query
	if l.Prefix {
		kind, query = "prefix", ""
	}
	return []byte(strings.Join([]string{version, l.ServiceID, strconv.FormatInt(l.Expires, 10), kind, l.Path, l.IP, query}, "\n"))
}

func mac(key, message []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(message)
	return h.Sum(nil)
}

// Signature is the eri_sig value of l.
func (l *Link) Signature(key []byte) string { return sigEncoding.EncodeToString(mac(key, l.message())) }

// Target is the signed request target of l: path, query and signature
// parameters. For a prefix link it is the folder itself; the parameters
// work for every path below it.
func (l *Link) Target(key []byte) string {
	var b strings.Builder
	b.WriteString((&url.URL{Path: l.Path}).EscapedPath())
	b.WriteByte('?')
	if l.Query != "" {
		b.WriteString(l.Query)
		b.WriteByte('&')
	}
	b.WriteString(ParamExpires + "=" + strconv.FormatInt(l.Expires, 10))
	if l.Prefix {
		b.WriteString("&" + ParamPrefix + "=" + url.QueryEscape(l.Path))
	}
	if l.IP != "" {
		b.WriteString("&" + ParamIP + "=" + url.QueryEscape(l.IP))
	}
	b.WriteString("&" + ParamSignature + "=" + l.Signature(key))
	return b.String()
}

// CanonicalIP is the form a link is bound to: an IPv4 address, or the /64
// of an IPv6 one ("" for an invalid address).
func CanonicalIP(a netip.Addr) string {
	a = a.Unmap().WithZone("")
	if !a.IsValid() {
		return ""
	}
	if a.Is4() {
		return a.String()
	}
	return netip.PrefixFrom(a, 64).Masked().String()
}

// BoundTo is an address that a link with this raw query is bound to; not
// valid when it is bound to none, or to a text no client can match. It does
// not check the signature.
func BoundTo(rawQuery string) netip.Addr {
	p, _, ok := split(rawQuery)
	if !ok || p.ip == "" {
		return netip.Addr{}
	}
	text, err := url.QueryUnescape(p.ip)
	if err != nil {
		return netip.Addr{}
	}
	a, err := netip.ParseAddr(strings.TrimSuffix(text, "/64"))
	if err != nil || CanonicalIP(a) != text {
		return netip.Addr{}
	}
	return a
}

// pathProblem says why no signature covers path p (decoded). Control
// characters could shift values between the lines of the message; dot
// segments could leave a signed folder.
func pathProblem(p string) string {
	switch {
	case !strings.HasPrefix(p, "/"):
		return "must start with /"
	case len(p) > MaxPathLen:
		return "is too long"
	case !utf8.ValidString(p):
		return "must be UTF-8"
	case strings.Contains(p, `\`):
		return `must not contain \`
	}
	for i := range len(p) {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "must not contain control characters"
		}
	}
	if HasDotSegment(p) {
		return `must not contain . or .. segments, nor what servers may read as one, such as "..;"`
	}
	return ""
}

// CheckNewPath checks the decoded path of a link to be made. Verification
// is less strict in one point: here a literal "%2F" is refused too, as it
// is nearly always a path that was escaped already, and edges refuse
// encoded slashes on signed services.
func CheckNewPath(p string, prefix bool) error {
	if msg := pathProblem(p); msg != "" {
		return errors.New("the path " + msg)
	}
	if strings.Contains(strings.ToLower(p), "%2f") {
		return errors.New("the path must not contain an encoded slash (%2F); give the path without percent-encoding")
	}
	if prefix && !strings.HasSuffix(p, "/") {
		return errors.New("the folder of a prefix link must end with /")
	}
	return nil
}

// CheckNewQuery checks the raw query of a link to be made.
func CheckNewQuery(q string) error {
	if len(q) > MaxQueryLen/2 {
		return errors.New("the query is too long")
	}
	for i := range len(q) {
		if q[i] <= 0x20 || q[i] >= 0x7f || q[i] == '#' {
			return errors.New("the query must be percent-encoded and must not contain #")
		}
	}
	for piece := range strings.SplitSeq(q, "&") {
		if reserved(piece) {
			return errors.New("parameter names starting with eri_ are reserved")
		}
	}
	return nil
}

// reserved reports whether a piece of a query (between two "&") names a
// parameter that some reader could take for one of ours: in any letter
// case, percent-encoded, with spaces around it, or behind a ";", which some
// servers treat like "&".
func reserved(piece string) bool {
	for sub := range strings.SplitSeq(piece, ";") {
		name, _, _ := strings.Cut(sub, "=")
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(lenientUnescape(name))), reservedPrefix) {
			return true
		}
	}
	return false
}

// lenientUnescape decodes the valid percent escapes of s and "+", and keeps
// the rest.
func lenientUnescape(s string) string { return unescape(s, true) }

// unescape decodes the valid percent escapes of s, and "+" if plus is set.
func unescape(s string, plus bool) string {
	if !strings.ContainsAny(s, "%+") {
		return s
	}
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '+' && plus:
			b = append(b, ' ')
		case s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			n, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
			b = append(b, byte(n))
			i += 2
		default:
			b = append(b, s[i])
		}
	}
	return string(b)
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// params are the signature parameters of a request, as text.
type params struct {
	expires, prefix, ip, sig string
}

// split takes the signature parameters out of a raw query. ok is false when
// a parameter is given twice or empty, or a reserved name is unknown or
// written in another way than ours.
func split(raw string) (p params, rest string, ok bool) {
	var keep []string
	for piece := range strings.SplitSeq(raw, "&") {
		name, value, _ := strings.Cut(piece, "=")
		var dst *string
		switch name {
		case ParamExpires:
			dst = &p.expires
		case ParamPrefix:
			dst = &p.prefix
		case ParamIP:
			dst = &p.ip
		case ParamSignature:
			dst = &p.sig
		default:
			if reserved(piece) {
				return params{}, "", false
			}
			keep = append(keep, piece)
			continue
		}
		if value == "" || *dst != "" {
			return params{}, "", false
		}
		*dst = value
	}
	return p, strings.Join(keep, "&"), true
}

// parseExpires accepts plain decimal digits only: no sign, no leading zero.
func parseExpires(s string) (int64, bool) {
	if s == "" || len(s) > 11 || s[0] == '0' {
		return 0, false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n <= maxExpires
}

// Request is a request to a service with signed URLs.
type Request struct {
	ServiceID   string
	PathPrefix  string        // the service's path prefix
	MaxLifetime time.Duration // longest time a link may still have to run
	Path        string        // decoded request path
	RawQuery    string
	Client      netip.Addr
	Now         time.Time
}

// Verify checks r's signature against every key. When it is good (OK),
// query is the raw query without the signature parameters and expires the
// link's expiry. The caller must have refused encoded slashes in the path.
func Verify(r *Request, keys [][]byte) (query string, expires time.Time, reason Reason) {
	bad := func(why Reason) (string, time.Time, Reason) { return "", time.Time{}, why }
	if len(r.RawQuery) > MaxQueryLen {
		return bad(Invalid)
	}
	p, rest, ok := split(r.RawQuery)
	if !ok {
		return bad(Invalid)
	}
	if p.sig == "" {
		return bad(Missing)
	}
	exp, ok := parseExpires(p.expires)
	if !ok || len(p.sig) != sigLen || pathProblem(r.Path) != "" {
		return bad(Invalid)
	}
	sig, err := sigEncoding.DecodeString(p.sig)
	if err != nil {
		return bad(Invalid)
	}
	l := Link{ServiceID: r.ServiceID, Expires: exp, Path: r.Path, Query: rest}
	if p.prefix != "" {
		// Every encoder writes a plus sign as %2B, so "+" is a space here.
		if l.Path, err = url.QueryUnescape(p.prefix); err != nil || pathProblem(l.Path) != "" {
			return bad(Invalid)
		}
		l.Prefix = true
	}
	if p.ip != "" {
		if l.IP, err = url.QueryUnescape(p.ip); err != nil || len(l.IP) > 64 || strings.ContainsAny(l.IP, "\r\n") {
			return bad(Invalid)
		}
	}
	// Every key is tried, also after a match, so the time taken does not
	// tell which one signed.
	msg, good := l.message(), false
	for _, key := range keys {
		if hmac.Equal(mac(key, msg), sig) {
			good = true
		}
	}
	if !good {
		return bad(Invalid)
	}
	// The link is genuine; only now may answers tell more.
	expires = time.Unix(exp, 0)
	switch {
	case r.Now.After(expires.Add(Skew)):
		return bad(Expired)
	case expires.Sub(r.Now) > r.MaxLifetime+Skew:
		return bad(TooLong)
	case l.Prefix && (!strings.HasSuffix(l.Path, "/") || !strings.HasPrefix(l.Path, r.PathPrefix) || !strings.HasPrefix(r.Path, l.Path)):
		return bad(Invalid)
	case l.IP != "" && l.IP != CanonicalIP(r.Client):
		return bad(WrongAddress)
	}
	return rest, expires, OK
}

package publish

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	apiv1 "eridian/api/v1"
)

// Access logs (package G, contract section 12): what a line holds and how a
// request hands it over. accesslog_files.go writes the lines, and
// accesslog_http.go reads them through the controller.
//
// A request only copies a few short strings into a record and puts it into
// a queue without waiting. Everything else, also turning it into JSON, is
// done by the one writer.

const accessLogBuilt = true

// Longest values kept of what clients and origins send.
const (
	maxLogPath      = 1024
	maxLogUserAgent = 256
	maxLogToken     = 32
	maxLogRange     = 128
	maxLogHost      = 253
)

// logPlan is access_log as compiled for one service.
type logPlan struct {
	service, customer string
	clientIP          apiv1.LogClientIP
	retentionDays     int
	maxBytes          int64
	proxy             bool
}

func compileLog(sv *apiv1.NodeService) (*logPlan, error) {
	l := sv.AccessLog
	if l == nil {
		return nil, nil
	}
	if err := l.Validate(); err != nil || !l.Enabled {
		return nil, err
	}
	// Settings are complete here: Validate refuses empty values.
	p := &logPlan{service: sv.ServiceID, customer: sv.CustomerID, clientIP: l.ClientIP, retentionDays: l.RetentionDays,
		maxBytes: l.MaxTotalBytes, proxy: sv.OriginKind == apiv1.OriginProxy}
	return p, nil
}

// logRecord is the line of one request while it runs. It holds copies only:
// a string cut out of a request would keep the whole request in memory
// while it waits in the queue.
type logRecord struct {
	plan      *logPlan
	countries CountryDB
	at        time.Time
	begin     time.Time // monotonic
	host      string
	method    string
	path      string
	proto     string
	rng       string
	referer   string
	agent     string
	tls       uint16
	addr      netip.Addr

	status          int
	bytes           int64
	duration        time.Duration
	cache, encoding string
	rule, refused   string
	// reqBytes are the request body bytes a site passed to the origin
	// (contract v51 section 7; 0 otherwise).
	reqBytes int64
}

// startLog is step 5. With logging on it sets st.rec and returns a writer
// that counts, and a function that finishes the record (step 20). It wraps
// the connection's own writer, so it sees the bytes and headers sent. The
// function runs also when the response is aborted (http.ErrAbortHandler).
func (e *Edge) startLog(w http.ResponseWriter, r *http.Request, st *reqState) (http.ResponseWriter, func()) {
	p := st.rt.rules.log
	if p == nil || e.Logs == nil {
		return w, nil
	}
	rec := &logRecord{plan: p, countries: e.Countries, at: e.Logs.now(), begin: time.Now(), host: clip(st.host, maxLogHost),
		method: clip(r.Method, maxLogToken), path: logPath(r.URL.Path), proto: clip(r.Proto, maxLogToken), rng: logRange(r.Header.Get("Range")),
		referer: refererHost(r.Header.Get("Referer")), agent: clip(r.Header.Get("User-Agent"), maxLogUserAgent), addr: st.clientAddr(r)}
	if r.TLS != nil {
		rec.tls = r.TLS.Version
	}
	st.rec = rec
	lw := &logWriter{ResponseWriter: w, rec: rec, head: r.Method == http.MethodHead}
	return lw, func() {
		rec.duration = time.Since(rec.begin)
		rec.refused, rec.rule = st.reason, ruleName(st)
		e.Logs.add(rec)
	}
}

// ruleName is the name of the matched path rule. Compiled rules are in the
// order of the service's rules.
func ruleName(st *reqState) string {
	if st.rule == nil || len(st.rt.rules.rules) != len(st.rt.svc.Rules) {
		return ""
	}
	for i := range st.rt.rules.rules {
		if &st.rt.rules.rules[i] == st.rule {
			return st.rt.svc.Rules[i].Name
		}
	}
	return ""
}

// logDropped counts lines dropped since the process started.
func (e *Edge) logDropped() uint64 {
	if e.Logs == nil {
		return 0
	}
	return e.Logs.dropped.Load()
}

// logWriter notes status, headers and body bytes of the answer.
type logWriter struct {
	http.ResponseWriter
	rec  *logRecord
	head bool
}

func (w *logWriter) note(status int) {
	if w.rec.status != 0 {
		return
	}
	w.rec.status = status
	h := w.Header()
	w.rec.encoding = clip(h.Get("Content-Encoding"), maxLogToken)
	if w.rec.plan.proxy {
		w.rec.cache = clip(h.Get("X-Cache"), maxLogToken)
	}
}

func (w *logWriter) WriteHeader(status int) {
	if status >= 200 {
		w.note(status)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *logWriter) count(n int64) {
	if n > 0 && !w.head {
		w.rec.bytes += n
	}
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.note(http.StatusOK)
	n, err := w.ResponseWriter.Write(p)
	w.count(int64(n))
	return n, err
}

func (w *logWriter) ReadFrom(r io.Reader) (n int64, err error) {
	w.note(http.StatusOK)
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err = rf.ReadFrom(r)
	} else {
		n, err = io.Copy(struct{ io.Writer }{w.ResponseWriter}, r)
	}
	w.count(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *logWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ---- values ----

// clip copies at most n bytes of s, cut between characters. Bytes that are
// no UTF-8 have no such place near and are cut at n.
func clip(s string, n int) string {
	if len(s) > n {
		cut := n
		for cut > max(n-utf8.UTFMax+1, 0) && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if utf8.RuneStart(s[cut]) {
			n = cut
		}
		s = s[:n]
	}
	return strings.Clone(s)
}

// logPath is the decoded path. A link whose "?" was encoded on its way has
// its signature in the path; that part is left out.
func logPath(p string) string {
	if i := strings.Index(p, "eri_sig"); i >= 0 {
		p = p[:i]
		for _, q := range []string{"?", "%3F", "%3f"} {
			if j := strings.Index(p, q); j >= 0 {
				p = p[:j]
			}
		}
	}
	return clip(p, maxLogPath)
}

// logRange is the Range header when it is one, so that nothing else gets
// into the log through it.
func logRange(v string) string {
	if v == "" {
		return ""
	}
	unit, spec, ok := strings.Cut(v, "=")
	if !ok || unit != "bytes" || strings.Trim(spec, "0123456789-, ") != "" {
		return "invalid"
	}
	return clip(v, maxLogRange)
}

// refererHost is the host in a Referer, without user, port, path and query,
// and "" for anything that is not a plain host.
func refererHost(v string) string {
	_, rest, ok := strings.Cut(v, "://")
	if !ok {
		return ""
	}
	if i := strings.IndexAny(rest, `/?#\`); i >= 0 {
		rest = rest[:i]
	}
	rest = rest[strings.LastIndexByte(rest, '@')+1:]
	if strings.HasPrefix(rest, "[") {
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return ""
		}
		rest = rest[1:end]
	} else {
		rest, _, _ = strings.Cut(rest, ":")
	}
	if len(rest) > maxLogHost {
		return ""
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_' || c == ':') {
			return ""
		}
	}
	return strings.Clone(strings.ToLower(rest))
}

// logAddr is addr as access_log.client_ip wants it.
func logAddr(addr netip.Addr, mode apiv1.LogClientIP) string {
	if !addr.IsValid() {
		return ""
	}
	switch mode {
	case apiv1.LogClientIPFull:
		return addr.String()
	case apiv1.LogClientIPNone:
		return ""
	}
	bits := 48
	if addr.Is4() {
		bits = 24
	}
	p, err := addr.Prefix(bits)
	if err != nil {
		return ""
	}
	return p.Addr().String()
}

// printable writes the characters that JSON leaves as they are and nobody
// sees as \u202e and the like: control characters a terminal could act on,
// and invisible ones, some of which turn the text around them (bidirectional
// controls).
func printable(s string) string {
	hidden := func(r rune) bool {
		return r >= 0x7f && (unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point))
	}
	if strings.IndexFunc(s, hidden) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case !hidden(r):
			b.WriteRune(r)
		case r > 0xffff:
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

// appendLine writes rec as one line of JSON to b.
func (rec *logRecord) appendLine(b *bytes.Buffer) error {
	l := apiv1.AccessLogLine{Time: rec.at.UTC().Truncate(time.Millisecond), ServiceID: rec.plan.service, Host: rec.host, Method: printable(rec.method),
		Path: printable(rec.path), Status: rec.status, Bytes: rec.bytes, DurationMS: math.Round(float64(rec.duration)/1e3) / 1e3,
		Cache: printable(rec.cache), Encoding: printable(rec.encoding), Protocol: printable(rec.proto), ClientIP: logAddr(rec.addr, rec.plan.clientIP),
		Range: rec.rng, RefererHost: rec.referer, UserAgent: printable(rec.agent), Rule: printable(rec.rule), Refused: rec.refused,
		RequestBytes: rec.reqBytes}
	switch rec.tls {
	case 0:
	case tls.VersionTLS12:
		l.TLS = "1.2"
	case tls.VersionTLS13:
		l.TLS = "1.3"
	default:
		l.TLS = "other"
	}
	if db := rec.countries; db != nil && rec.addr.IsValid() && db.SHA256() != "" {
		l.Country, _ = db.Country(rec.addr)
	}
	return json.NewEncoder(b).Encode(&l) // ends the line
}

// previewAccessLog warns about a size the edge cannot give.
func previewAccessLog(in *previewInput) ([]apiv1.ValidationProblem, error) {
	l := in.next.AccessLog
	if l == nil || !l.Enabled || l.MaxTotalBytes <= apiv1.MaxEdgeLogBytes {
		return nil, nil
	}
	return []apiv1.ValidationProblem{problemf(apiv1.SeverityWarning, "access_log.max_total_bytes", "edge_log_limit",
		"the access logs of all services on a server share 2 GiB; this service cannot keep more than that")}, nil
}

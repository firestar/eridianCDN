package publish

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

const (
	cusA = "cust_0000000000000000000000000a"
	cusB = "cust_0000000000000000000000000b"
)

// logRig writes lines without requests, with a clock of its own.
type logRig struct {
	t    *testing.T
	l    *AccessLogs
	snap *fakeSnap
	now  time.Time
	plan logPlan
	n    int
}

func newLogRig(t *testing.T) *logRig {
	r := &logRig{t: t, now: t0, snap: &fakeSnap{}, plan: logPlan{service: vid(apiv1.PrefixService, 1), clientIP: apiv1.LogClientIPTruncated,
		retentionDays: 7, maxBytes: 64 << 20}}
	r.l = r.open(t.TempDir())
	return r
}

func (r *logRig) open(dir string) *AccessLogs {
	l := NewAccessLogs(dir, r.snap, nil)
	l.Now = func() time.Time { return r.now }
	l.Space = func(string) (uint64, uint64, error) { return 1 << 40, 1 << 41, nil }
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	return l
}

func (r *logRig) dir() string { return filepath.Join(r.l.Dir, r.plan.service) }

// put writes n lines of about size bytes.
func (r *logRig) put(n, size int) {
	p := r.plan
	for range n {
		r.n++
		r.l.drain(&logRecord{plan: &p, at: r.now, host: "a.example.test", method: "GET", path: fmt.Sprintf("/%06d/%s", r.n, strings.Repeat("x", size)), proto: "HTTP/1.1", status: 200})
	}
}

func (r *logRig) sweep() {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	r.l.sweep()
}

func (r *logRig) compress() {
	for r.l.compressNext(context.Background()) {
	}
}

func (r *logRig) list(customer string) apiv1.AccessLogState {
	return r.l.EdgeLogList(apiv1.EdgeLogOp{ServiceID: r.plan.service, CustomerID: customer, Limit: 2000})
}

func (r *logRig) read(op apiv1.EdgeLogOp) (string, error) {
	op.ServiceID = r.plan.service
	f, n, err := r.l.EdgeLogOpen(context.Background(), op)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err == nil && int64(len(b)) != n {
		r.t.Errorf("%d bytes announced, %d read", n, len(b))
	}
	return string(b), err
}

// checkLines fails unless b is whole lines of JSON; it returns their paths.
func checkLines(t *testing.T, b string) (out []string) {
	t.Helper()
	if b != "" && !strings.HasSuffix(b, "\n") {
		t.Errorf("half a line at the end: %.100q", b[max(0, len(b)-100):])
	}
	for s := range strings.Lines(b) {
		var l apiv1.AccessLogLine
		if err := json.Unmarshal([]byte(s), &l); err != nil {
			t.Fatalf("%v: %.200q", err, s)
		}
		out = append(out, l.Path)
	}
	return out
}

func (r *logRig) diskBytes() (n int64) {
	filepath.Walk(r.l.Dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() && filepath.Base(p) != logMetaDoc {
			n += fi.Size()
		}
		return nil
	})
	return n
}

// ---- lines ----

type fixedCountry struct{ sum string }

func (c fixedCountry) Country(netip.Addr) (string, bool) { return "DE", true }
func (c fixedCountry) SHA256() string                    { return c.sum }

// logged runs requests on f's edge with logging on and returns the lines.
func withLogs(t *testing.T, e *Edge) (lines func() []apiv1.AccessLogLine, raw func() string) {
	t.Helper()
	e.Logs = NewAccessLogs(t.TempDir(), e.Snapshots, nil)
	raw = func() string {
		e.Logs.mu.Lock()
		e.Logs.load()
		e.Logs.mu.Unlock()
		for {
			select {
			case rec := <-e.Logs.q:
				e.Logs.drain(rec)
				continue
			default:
			}
			break
		}
		var b bytes.Buffer
		filepath.Walk(e.Logs.Dir, func(p string, fi os.FileInfo, err error) error {
			if err == nil && strings.HasSuffix(p, ".jsonl") {
				x, _ := os.ReadFile(p)
				b.Write(x)
			}
			return nil
		})
		return b.String()
	}
	lines = func() (out []apiv1.AccessLogLine) {
		for s := range strings.Lines(raw()) {
			var l apiv1.AccessLogLine
			if err := json.Unmarshal([]byte(s), &l); err != nil {
				t.Fatalf("%v: %q", err, s)
			}
			out = append(out, l)
		}
		return out
	}
	return lines, raw
}

func logOn(sv *apiv1.NodeService, ip apiv1.LogClientIP) {
	sv.AccessLog = &apiv1.AccessLog{Enabled: true, ClientIP: ip, RetentionDays: 7, MaxTotalBytes: 64 << 20}
}

// TestAccessLogLines: what is in a line, and what never is.
func TestAccessLogLines(t *testing.T) {
	f := newFixture(t)
	f.edge.Countries = fixedCountry{"x"}
	lines, raw := withLogs(t, f.edge)
	f.snap.update(func(s *apiv1.ClusterSnapshot) { logOn(&s.Services[0], apiv1.LogClientIPTruncated) })
	const host = "a.example.test"
	const secret = "SECRETSECRET"
	f.do("GET", host, "/docs/guide.txt?eri_exp=1&eri_sig="+secret+"&token="+secret, "Referer", "https://user:"+secret+"@Ref.example.test:8443/x/"+secret+"?eri_sig="+secret,
		"Cookie", "c="+secret, "Authorization", "Bearer "+secret, "X-Other", secret, "User-Agent", "test/1 \"q\" <b>\u0085", "Range", "bytes=1-2")
	f.do("POST", host, "/docs/guide.txt?"+secret)
	f.do("HEAD", host, "/missing")
	f.do("GET", host, "/docs?x="+secret) // a redirect with the query
	f.do("GET", host, "/a%0A%7B%22x%22:1%7D%1b[31m", "Range", "bytes="+secret, "Referer", secret)
	f.do("GET", host, "/docs/guide.txt%3Feri_exp=1&eri_sig="+secret)
	f.do("GET", "b.example.test", "/files/data.bin?"+secret) // logging off
	f.do("GET", "unknown.example.test", "/"+secret)
	got := lines()
	if strings.Contains(raw(), secret) {
		t.Errorf("a line holds a secret:\n%s", raw())
	}
	if len(got) != 6 {
		t.Fatalf("%d lines:\n%s", len(got), raw())
	}
	l := got[0]
	if l.ServiceID != id(apiv1.PrefixService, 1) || l.Host != host || l.Method != "GET" || l.Path != "/docs/guide.txt" || l.Status != 206 || l.Bytes != 2 ||
		l.Protocol != "HTTP/1.1" || l.TLS != "" || l.ClientIP != "127.0.0.0" || l.Country != "DE" || l.Range != "bytes=1-2" || l.RefererHost != "ref.example.test" ||
		l.UserAgent != `test/1 "q" <b>\u0085` || l.Refused != "" || l.Cache != "" || l.Time.IsZero() || l.DurationMS <= 0 {
		t.Errorf("line: %+v", l)
	}
	if l = got[1]; l.Status != 405 || l.Refused != "method" || l.Method != "POST" || l.Bytes == 0 {
		t.Errorf("refused method: %+v", l)
	}
	if l = got[2]; l.Status != 404 || l.Bytes != 0 || l.Method != "HEAD" {
		t.Errorf("HEAD: %+v", l)
	}
	if l = got[4]; l.Path != "/a\n{\"x\":1}\x1b[31m" || l.Range != "invalid" || l.RefererHost != "" {
		t.Errorf("hostile request: %+v", l)
	}
	if got[5].Path != "/docs/guide.txt" {
		t.Errorf("a signature in the path: %+v", got[5])
	}

	// Refusals before content: suspended, not serving. No database, no country.
	f.edge.Countries = fixedCountry{}
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].Suspended = "operator" })
	f.do("GET", host, "/")
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].Suspended, s.Node.Delivery = "", apiv1.DeliveryHeld })
	f.do("GET", host, "/")
	got = lines()
	if l = got[6]; l.Status != 403 || l.Refused != "operator" || l.Country != "" {
		t.Errorf("suspended: %+v", l)
	}
	if l = got[7]; l.Status != 503 || l.Refused != "not_serving" {
		t.Errorf("held: %+v", l)
	}
}

func TestAccessLogProxyAndAbort(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/broken" {
			w.Header().Set("Content-Length", "100")
			w.Header().Set("Cache-Control", "no-store")
			io.WriteString(w, "part")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("X-Cache", "from the origin")
		io.WriteString(w, "cached body")
	})
	sv := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL))
	logOn(&sv, apiv1.LogClientIPNone)
	p := newProxyFixture(t, "", sv)
	lines, _ := withLogs(t, p.edge)
	for range 2 {
		p.do("GET", "p.example.test", "/x")
	}
	req, _ := http.NewRequest("GET", p.srv.URL+"/broken", nil)
	req.Host = "p.example.test"
	if res, err := http.DefaultClient.Do(req); err == nil {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	got := lines()
	if len(got) < 3 || got[0].Cache != "MISS" || got[1].Cache != "HIT" || got[1].Bytes != 11 || got[0].ClientIP != "" {
		t.Fatalf("lines: %+v", got)
	}
	if l := got[2]; l.Path != "/broken" || l.Status != 200 || l.Bytes != 4 || l.Cache != "BYPASS" {
		t.Errorf("aborted answer: %+v", got[2])
	}
}

func TestAccessLogTLSAndSendfile(t *testing.T) {
	f := newFixture(t)
	lines, _ := withLogs(t, f.edge)
	f.snap.update(func(s *apiv1.ClusterSnapshot) { logOn(&s.Services[1], apiv1.LogClientIPFull) })
	w := &sendfileWriter{ResponseRecorder: httptest.NewRecorder()}
	r := httptest.NewRequest("GET", "/files/data.bin", nil)
	r.Host, r.TLS, r.Proto, r.RemoteAddr = "b.example.test", &tls.ConnectionState{Version: tls.VersionTLS13}, "HTTP/2.0", "[::ffff:192.0.2.77]:1234"
	f.edge.Handler(apiv1.ListenerHTTPS).ServeHTTP(w, r)
	if !w.sentFile() {
		t.Error("the log writer loses sendfile")
	}
	if got := lines(); len(got) != 1 || got[0].TLS != "1.3" || got[0].Protocol != "HTTP/2.0" || got[0].Bytes != 16 || got[0].ClientIP != "192.0.2.77" {
		t.Errorf("lines: %+v", got)
	}
}

func TestAccessLogValues(t *testing.T) {
	for _, c := range []struct {
		addr string
		mode apiv1.LogClientIP
		want string
	}{
		{"203.0.113.77", apiv1.LogClientIPTruncated, "203.0.113.0"}, {"203.0.113.77", apiv1.LogClientIPFull, "203.0.113.77"},
		{"2001:db8:1:2:3:4:5:6", apiv1.LogClientIPTruncated, "2001:db8:1::"}, {"203.0.113.77", apiv1.LogClientIPNone, ""},
	} {
		if got := logAddr(netip.MustParseAddr(c.addr), c.mode); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.addr, c.mode, got, c.want)
		}
	}
	for in, want := range map[string]string{"": "", "https://a.test/x?y": "a.test", "https://u:p@a.test:1/": "a.test", "https://[2001:db8::1]:8/": "2001:db8::1",
		"a.test/x": "", "https://a.test?eri_sig=1": "a.test", "https://a.test#f": "a.test", `https://a.test\x`: "a.test", "https://a b/": "", "https://": "", "https://[::1": "",
		"https://" + strings.Repeat("a", 300): "", "android-app://com.example": "com.example"} {
		if got := refererHost(in); got != want {
			t.Errorf("referer %q: %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"/a?b": "/a?b", "/a?eri_sig=x": "/a", "/a%3Feri_exp=1%26eri_sig=x": "/a", "/eri_sig=x": "/"} {
		if got := logPath(in); got != want {
			t.Errorf("path %q: %q, want %q", in, got, want)
		}
	}
	if got := clip("aé", 2); got != "a" {
		t.Errorf("clip cuts a character: %q", got)
	}
	if got := logPath("/" + strings.Repeat("é", 2000)); len(got) > maxLogPath || !strings.HasSuffix(got, "é") {
		t.Errorf("long path: %d bytes", len(got))
	}
	// What is no UTF-8 is cut too, not left out.
	if got := clip(strings.Repeat("\x80", 300), 256); len(got) != 256 {
		t.Errorf("%d of 256 continuation bytes are kept", len(got))
	}
	// Characters that hide or turn around text are shown as what they are.
	for in, want := range map[string]string{"/ü 日本 😀\\u": "/ü 日本 😀\\u", "/a\u202egnp.exe": `/a\u202egnp.exe`, "\u202a\u2066\u2069": `\u202a\u2066\u2069`,
		"a\u200b\u200fb": `a\u200b\u200fb`, "\u009b31m\u007f": `\u009b31m\u007f`, "\ufeff\u00ad\u3164": `\ufeff\u00ad\u3164`, "\U000e0041": `\U000e0041`} {
		if got := printable(in); got != want {
			t.Errorf("%+q: %q, want %q", in, got, want)
		}
	}
	// Bytes that are no UTF-8 still make a line of JSON.
	var b bytes.Buffer
	rec := &logRecord{plan: &logPlan{}, path: "/\xff\xfe\"\\\u2028", agent: "\xf0\x28"}
	if err := rec.appendLine(&b); err != nil || !json.Valid(b.Bytes()) || bytes.Count(b.Bytes(), []byte("\n")) != 1 {
		t.Errorf("%v %q", err, b.String())
	}
}

// ---- never in the way ----

// blockedFile stands for a disk that does not answer.
type blockedFile struct{ gate chan struct{} }

func (b blockedFile) Write(p []byte) (int, error) { <-b.gate; return len(p), nil }
func (b blockedFile) Close() error                { return nil }

// TestAccessLogSlowDisk: while a write hangs, requests are answered as
// before, the queue takes its number of lines and the rest is counted.
func TestAccessLogSlowDisk(t *testing.T) {
	f := newFixture(t)
	f.snap.update(func(s *apiv1.ClusterSnapshot) { logOn(&s.Services[0], apiv1.LogClientIPNone) })
	l := NewAccessLogs(t.TempDir(), f.snap, nil)
	gate := make(chan struct{})
	var opened atomic.Int32
	l.Open = func(string) (io.WriteCloser, error) { opened.Add(1); return blockedFile{gate}, nil }
	f.edge.Logs = l
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	h := f.edge.Handler(apiv1.ListenerHTTP)
	one := func() {
		r := httptest.NewRequest("GET", "/docs/guide.txt", nil)
		r.Host = "a.example.test"
		w := httptest.NewRecorder()
		if h.ServeHTTP(w, r); w.Code != 200 || w.Body.String() != "guide" {
			t.Fatalf("request: %d %s", w.Code, w.Body)
		}
	}
	one()
	for deadline := time.Now().Add(10 * time.Second); opened.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the writer did not start")
		}
	}
	const more = 500
	for range logQueueSize + more {
		one()
	}
	if d := f.edge.Report().LogDropped; d < more-1 || d > more+logBatchLines {
		t.Errorf("%d lines dropped, want about %d", d, more)
	}
	close(gate)
	cancel()
	<-done
}

// partFile writes part of what it gets and then fails, as a full disk does.
type partFile struct {
	*os.File
	left *int
	err  error
}

func (p partFile) Write(b []byte) (int, error) {
	if len(b) <= *p.left {
		*p.left -= len(b)
		return p.File.Write(b)
	}
	n, _ := p.File.Write(b[:*p.left])
	*p.left = 0
	return n, p.err
}

func TestAccessLogFullDisk(t *testing.T) {
	r := newLogRig(t)
	left := 1000
	r.l.Open = func(p string) (io.WriteCloser, error) {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		return partFile{f, &left, errors.New("no space left on device")}, err
	}
	r.put(20, 100)
	if d := r.l.dropped.Load(); d == 0 || d == 20 {
		t.Fatalf("%d dropped", d)
	}
	b, err := r.read(apiv1.EdgeLogOp{Kind: apiv1.EdgeLogRead, File: apiv1.AccessLogCurrent})
	if err != nil || len(checkLines(t, b)) != 20-int(r.l.dropped.Load()) {
		t.Fatalf("%v %q", err, b)
	}
	// Space again: the next lines follow the last whole one.
	left, r.now = 1<<20, r.now.Add(time.Minute)
	before, dropped := len(checkLines(t, b)), r.l.dropped.Load()
	r.put(3, 100)
	b, _ = r.read(apiv1.EdgeLogOp{Kind: apiv1.EdgeLogRead, File: apiv1.AccessLogCurrent})
	if n := len(checkLines(t, b)); n != before+3 || r.l.dropped.Load() != dropped {
		t.Errorf("%d lines after the disk had space, want %d", n, before+3)
	}
}

func TestAccessLogPausesOnLowSpace(t *testing.T) {
	r := newLogRig(t)
	for _, c := range []struct {
		free, total uint64
		low         bool
	}{
		{400 << 20, 1 << 40, true}, {600 << 20, 1 << 40, false}, // 512 MiB is less than 5%
		{40 << 20, 1 << 30, true}, {60 << 20, 1 << 30, false}, // 5% of 1 GiB
		{0, 0, false}, // unknown
	} {
		r.l.Space = func(string) (uint64, uint64, error) { return c.free, c.total, nil }
		r.l.checked = time.Time{}
		dropped := r.l.dropped.Load()
		r.put(1, 10)
		if got := r.l.dropped.Load() > dropped; got != c.low {
			t.Errorf("%d of %d free: dropped %v", c.free, c.total, got)
		}
		if got := r.list("").Paused != ""; got != c.low {
			t.Errorf("%d of %d free: paused %v", c.free, c.total, got)
		}
	}
}

// ---- files ----

func TestAccessLogRotation(t *testing.T) {
	r := newLogRig(t)
	r.put(1, 10)
	r.now = r.now.Add(11 * time.Hour) // 23:00
	r.put(1, 10)
	if st := r.list(""); st.Total != 1 {
		t.Fatalf("%+v", st)
	}
	r.now = r.now.Add(time.Hour) // midnight
	r.put(1, 10)
	st := r.list("")
	if st.Total != 2 || !st.Files[0].Current || st.Files[1].Name != "20261218T120000Z.jsonl" || !st.OldestAt.Equal(t0) {
		t.Fatalf("%+v", st)
	}
	r.compress()
	st = r.list("")
	if st.Files[1].Name != "20261218T120000Z.jsonl.gz" || !st.Files[1].EndedAt.Equal(t0.Add(11*time.Hour)) {
		t.Fatalf("%+v", st)
	}
	b, err := r.read(apiv1.EdgeLogOp{Kind: apiv1.EdgeLogRead, File: st.Files[1].Name})
	zr, zerr := gzip.NewReader(strings.NewReader(b))
	if err != nil || zerr != nil {
		t.Fatal(err, zerr)
	}
	plain, _ := io.ReadAll(zr)
	if n := len(checkLines(t, string(plain))); n != 2 {
		t.Errorf("%d lines in the compressed file", n)
	}
	// By size, twice within a second: names stay different.
	r.plan.maxBytes = 1 << 20 // files of 256 KiB
	r.put(600, 1000)
	st = r.list("")
	names := map[string]bool{}
	for _, f := range st.Files {
		if names[f.Name] || apiv1.ValidateAccessLogFile(f.Name) != nil || f.Size > 256<<10 {
			t.Errorf("file %+v", f)
		}
		names[f.Name] = true
	}
	if len(names) < 3 {
		t.Errorf("no rotation by size: %+v", st)
	}
	if es, _ := os.ReadDir(r.dir()); len(es) != st.Total+1 { // and service.json
		t.Errorf("%d entries, %d listed", len(es), st.Total)
	}
	if fi, _ := os.Stat(filepath.Join(r.dir(), apiv1.AccessLogCurrent)); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}

func TestAccessLogServiceLimit(t *testing.T) {
	r := newLogRig(t)
	r.plan.maxBytes = 1 << 20
	for i := range 40 {
		r.put(100, 1000)
		if i%7 == 0 {
			r.compress()
		}
		if n := r.diskBytes(); n > r.plan.maxBytes {
			t.Fatalf("%d bytes on disk, limit %d", n, r.plan.maxBytes)
		}
	}
	st := r.list("")
	if r.l.dropped.Load() != 0 || st.TotalBytes != r.diskBytes() {
		t.Errorf("dropped %d, listed %d bytes, on disk %d", r.l.dropped.Load(), st.TotalBytes, r.diskBytes())
	}
	b, _ := r.read(apiv1.EdgeLogOp{Kind: apiv1.EdgeLogTail, Lines: 1})
	if p := checkLines(t, b); len(p) != 1 || !strings.HasPrefix(p[0], "/004000/") {
		t.Errorf("the newest line is gone: %.40q", p)
	}
	// A lower limit holds with the next sweep, also without traffic.
	sv := apiv1.NodeService{ServiceID: r.plan.service}
	logOn(&sv, apiv1.LogClientIPTruncated)
	sv.AccessLog.MaxTotalBytes = apiv1.MinLogTotalBytes
	r.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services = []apiv1.NodeService{sv} })
	r.l.dirs[r.plan.service].files[0].size += 20 << 20
	r.l.dirs[r.plan.service].rotated += 20 << 20
	r.sweep()
	if n := r.l.dirs[r.plan.service].total(); n > apiv1.MinLogTotalBytes {
		t.Errorf("%d bytes after the limit went down", n)
	}
}

// TestAccessLogEdgeLimit: at 2 GiB the service that uses most loses its
// oldest file, not the one that writes.
func TestAccessLogEdgeLimit(t *testing.T) {
	r := newLogRig(t)
	quiet := r.plan
	r.put(3, 100)
	r.now = r.now.Add(24 * time.Hour)
	r.put(1, 100)
	r.plan.service = vid(apiv1.PrefixService, 2)
	r.put(3, 100)
	r.now = r.now.Add(24 * time.Hour)
	r.put(1, 100)
	big := r.l.dirs[r.plan.service]
	big.files[0].size += apiv1.MaxEdgeLogBytes // as if it were that large
	big.rotated += apiv1.MaxEdgeLogBytes
	r.plan = quiet
	r.now = r.now.Add(time.Second)
	r.put(1, 100)
	if len(big.files) != 0 || r.l.dropped.Load() != 0 || len(r.l.dirs[quiet.service].files) == 0 {
		t.Errorf("big service has %d files, %d lines dropped", len(big.files), r.l.dropped.Load())
	}
	// Nothing left to delete: lines are dropped.
	for _, d := range r.l.dirs {
		d.files, d.rotated = nil, 0
	}
	big.size = apiv1.MaxEdgeLogBytes
	r.put(1, 100)
	if r.l.dropped.Load() != 1 {
		t.Errorf("%d dropped over the limit", r.l.dropped.Load())
	}
}

// TestAccessLogRetention: files go after the retention time, also with
// logging off, the service gone and the process restarted.
func TestAccessLogRetention(t *testing.T) {
	for _, how := range []string{"on", "off", "gone", "gone, restarted"} {
		r := newLogRig(t)
		sv := apiv1.NodeService{ServiceID: r.plan.service}
		logOn(&sv, apiv1.LogClientIPTruncated)
		sv.AccessLog.RetentionDays, r.plan.retentionDays = 3, 3
		r.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services = []apiv1.NodeService{sv} })
		r.put(1, 10)
		r.sweep()
		if d := r.l.dirs[r.plan.service]; d.size == 0 {
			t.Fatalf("%s: rotated while active", how)
		}
		switch how {
		case "off":
			r.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].AccessLog = nil })
		case "gone", "gone, restarted":
			r.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services = nil })
		}
		r.sweep()
		if st := r.list(""); st.Total != 1 {
			t.Fatalf("%s: %+v", how, st)
		}
		if how == "gone, restarted" {
			os.Chtimes(filepath.Join(r.dir(), r.list("").Files[0].Name), r.now, r.now)
			r.l = r.open(r.l.Dir)
		}
		r.now = r.now.Add(71 * time.Hour)
		r.sweep()
		if st := r.list(""); st.Total != 1 {
			t.Errorf("%s: gone before its time", how)
		}
		r.now = r.now.Add(2 * time.Hour)
		r.sweep()
		if st := r.list(""); st.Total != 0 {
			t.Errorf("%s: still there: %+v", how, st)
		}
		if _, err := os.Stat(r.dir()); (how == "on") != (err == nil) {
			t.Errorf("%s: folder: %v", how, err)
		}
	}
}

// TestAccessLogOwner: a customer sees the lines written while the service
// was its own, before and after a restart, and nobody else's.
func TestAccessLogOwner(t *testing.T) {
	r := newLogRig(t)
	r.plan.customer = cusA
	r.put(2, 10)
	r.plan.customer = cusB
	r.put(1, 10)
	check := func() {
		t.Helper()
		a, b, all := r.list(cusA), r.list(cusB), r.list("")
		for _, f := range all.Files {
			if apiv1.ValidateAccessLogFile(f.Name) != nil {
				t.Errorf("the controller refuses the name %s", f.Name)
			}
		}
		if a.Total != 1 || b.Total != 1 || all.Total != 2 || a.Files[0].Current || !b.Files[0].Current {
			t.Fatalf("a %+v\nb %+v\nall %+v", a, b, all)
		}
		for _, op := range []apiv1.EdgeLogOp{{Kind: apiv1.EdgeLogRead, CustomerID: cusB, File: a.Files[0].Name}, {Kind: apiv1.EdgeLogRead, CustomerID: cusA, File: apiv1.AccessLogCurrent}} {
			if _, err := r.read(op); apiv1.CodeOf(err) != apiv1.CodeNotFound {
				t.Errorf("%s reads %s: %v", op.CustomerID, op.File, err)
			}
		}
		for customer, want := range map[string]int{cusA: 2, cusB: 1, "": 3} {
			if s, err := r.read(apiv1.EdgeLogOp{Kind: apiv1.EdgeLogTail, CustomerID: customer, Lines: 10}); err != nil || len(checkLines(t, s)) != want {
				t.Errorf("tail of %q: %v %q", customer, err, s)
			}
		}
	}
	check()
	r.compress()
	check()
	r.l = r.open(r.l.Dir)
	check()
	// Without a readable owner nobody but the operator sees the file.
	os.WriteFile(filepath.Join(r.dir(), logMetaDoc), []byte("{"), 0o600)
	r.l = r.open(r.l.Dir)
	r.put(1, 10)
	if b, all := r.list(cusB), r.list(""); b.Total != 1 || b.Files[0].StartedAt.IsZero() || all.Total != 3 {
		t.Errorf("b %+v\nall %+v", b, all)
	}
}

// TestAccessLogCrash: half a line, half a compressed file and a rotated file
// next to its finished copy are repaired at the start.
func TestAccessLogCrash(t *testing.T) {
	r := newLogRig(t)
	r.put(3, 10)
	r.now = r.now.Add(24 * time.Hour)
	r.put(2, 10)
	p := filepath.Join(r.dir(), apiv1.AccessLogCurrent)
	old := filepath.Join(r.dir(), "20261218T120000Z.jsonl")
	f, _ := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
	io.WriteString(f, `{"time":"2026-12-19T12:00:00Z","path":"`+strings.Repeat("y", 70<<10)) // longer than the buffer
	f.Close()
	os.WriteFile(old+".gz"+logTmp, []byte("half"), 0o600)
	os.WriteFile(filepath.Join(r.dir(), "notes.txt"), []byte("not ours"), 0o600)
	r.l = r.open(r.l.Dir)
	b, err := r.read(apiv1.EdgeLogOp{Kind: apiv1.EdgeLogRead, File: apiv1.AccessLogCurrent})
	if err != nil || len(checkLines(t, b)) != 2 {
		t.Fatalf("%v %d bytes", err, len(b))
	}
	if st := r.list(""); st.Total != 2 || !st.Files[0].StartedAt.Equal(r.now) {
		t.Errorf("%+v", st)
	}
	if _, err := os.Stat(old + ".gz" + logTmp); !os.IsNotExist(err) {
		t.Error("the half copy is still there")
	}
	r.put(1, 10)
	b, _ = r.read(apiv1.EdgeLogOp{Kind: apiv1.EdgeLogTail, Lines: 100})
	if n := len(checkLines(t, b)); n != 6 {
		t.Errorf("%d lines", n)
	}
	// A crash after the copy got its name.
	plain, _ := os.ReadFile(old)
	r.compress()
	os.WriteFile(old, plain, 0o600)
	r.l = r.open(r.l.Dir)
	if st := r.list(""); st.Total != 2 || st.TotalBytes != r.diskBytes()-int64(len("not ours")) {
		t.Errorf("%+v, %d bytes on disk", st, r.diskBytes())
	}
	// A crash before anything was written.
	os.WriteFile(p, []byte("no line end"), 0o600)
	r.l = r.open(r.l.Dir)
	if st := r.list(""); st.Total != 1 {
		t.Errorf("%+v", st)
	}
}

// TestAccessLogFileNames: a name is looked up, never opened as a path.
func TestAccessLogFileNames(t *testing.T) {
	r := newLogRig(t)
	r.put(1, 10)
	secret := filepath.Join(r.l.Dir, "secret.jsonl")
	os.WriteFile(secret, []byte("secret\n"), 0o600)
	os.Symlink(secret, filepath.Join(r.dir(), "20200101T000000Z.jsonl"))
	r.l = r.open(r.l.Dir)
	for _, name := range []string{"", "../secret.jsonl", secret, "20200101T000000Z.jsonl", logMetaDoc, "./current.jsonl", "current.jsonl\x00", `..\secret.jsonl`, "20200102T000000Z.jsonl"} {
		if b, err := r.read(apiv1.EdgeLogOp{Kind: apiv1.EdgeLogRead, File: name}); apiv1.CodeOf(err) != apiv1.CodeNotFound {
			t.Errorf("%q: %q %v", name, b, err)
		}
	}
	for _, name := range []string{"../secret.jsonl", logMetaDoc, "/etc/passwd", "current.jsonl/", "20200101T000000Z.jsonl/../x", "20200101T000000Z.jsonl\n", ""} {
		if apiv1.ValidateAccessLogFile(name) == nil {
			t.Errorf("%q passes the form check", name)
		}
	}
}

func TestAccessLogTail(t *testing.T) {
	r := newLogRig(t)
	if b, err := r.read(apiv1.EdgeLogOp{Kind: apiv1.EdgeLogTail, Lines: 5}); err != nil || b != "" {
		t.Errorf("nothing written: %q %v", b, err)
	}
	for range 3 {
		r.put(4, 10)
		r.now = r.now.Add(24 * time.Hour)
	}
	r.compress()
	b, err := r.read(apiv1.EdgeLogOp{Kind: apiv1.EdgeLogTail, Lines: 6})
	got := checkLines(t, b)
	if err != nil || len(got) != 6 {
		t.Fatalf("%v %q", err, got)
	}
	for i, p := range got {
		if !strings.HasPrefix(p, fmt.Sprintf("/%06d/", 7+i)) {
			t.Errorf("line %d is %.10s", i, p)
		}
	}
	out, n, full, _ := lastLines(strings.NewReader("half\na\nbb\nccc\nopen"), true, 10, 7)
	if string(out) != "bb\nccc\n" || n != 2 || !full {
		t.Errorf("%q %d %v", out, n, full)
	}
}

// TestAccessLogsRun runs the real loop with readers next to it.
func TestAccessLogsRun(t *testing.T) {
	r := newLogRig(t)
	r.plan.maxBytes = 2 << 20
	sv := apiv1.NodeService{ServiceID: r.plan.service}
	logOn(&sv, apiv1.LogClientIPTruncated)
	r.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services = []apiv1.NodeService{sv} })
	l := NewAccessLogs(t.TempDir(), r.snap, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	const total = 20000
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range total / 4 {
				l.add(&logRecord{plan: &r.plan, at: time.Now(), path: "/" + strings.Repeat("z", 300), status: 200})
				if i%50 == 0 {
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
	wg.Go(func() {
		for range 50 {
			f, _, err := l.EdgeLogOpen(ctx, apiv1.EdgeLogOp{Kind: apiv1.EdgeLogTail, ServiceID: r.plan.service, Lines: 100})
			if err != nil {
				t.Error(err)
				return
			}
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				if !json.Valid(sc.Bytes()) {
					t.Errorf("half a line: %.80q", sc.Text())
				}
			}
			f.Close()
			time.Sleep(time.Millisecond)
		}
	})
	wg.Wait()
	cancel()
	<-done
	st := l.EdgeLogList(apiv1.EdgeLogOp{ServiceID: r.plan.service, Limit: 100})
	if st.Total < 2 || st.TotalBytes > r.plan.maxBytes {
		t.Errorf("%+v", st)
	}
	t.Logf("%d of %d lines dropped", l.dropped.Load(), total)
}

func TestPreviewAccessLog(t *testing.T) {
	for size, want := range map[int64]int{apiv1.MaxEdgeLogBytes: 0, apiv1.MaxLogTotalBytes: 1} {
		sv := &apiv1.Service{EdgeFeatures: apiv1.EdgeFeatures{AccessLog: &apiv1.AccessLog{Enabled: true, MaxTotalBytes: size}}}
		if ps, err := previewAccessLog(&previewInput{next: sv}); err != nil || len(ps) != want {
			t.Errorf("%d: %+v %v", size, ps, err)
		}
	}
}

// BenchmarkAccessLog is BenchmarkEdge's share request without and with a
// log line, the writer running.
func BenchmarkAccessLog(b *testing.B) {
	dir := b.TempDir()
	os.WriteFile(filepath.Join(dir, "data.bin"), []byte("0123456789abcdef"), 0o644)
	share := id(apiv1.PrefixShare, 1)
	for _, c := range []struct{ name, path string }{{"redirect", "/files"}, {"share", "/files/data.bin"}} {
		for _, on := range []bool{false, true} {
			sv := nodeService(1, share, []string{"b.example.test"}, "/files/", apiv1.ListenerHTTP)
			if on {
				logOn(&sv, apiv1.LogClientIPTruncated)
			}
			snap := &fakeSnap{snap: apiv1.ClusterSnapshot{Revision: 1, GeneratedAt: t0, Shares: []apiv1.NodeShare{nodeShare(share, dir)},
				Node: apiv1.NodeIdentity{Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive}, Services: []apiv1.NodeService{sv}}}
			e := &Edge{Snapshots: snap, LastContact: time.Now, Shares: fakeShares{share: {dir, apiv1.MemberActive}}, Logs: NewAccessLogs(b.TempDir(), snap, nil)}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { e.Logs.Run(ctx); close(done) }()
			h := e.Handler(apiv1.ListenerHTTP)
			b.Run(fmt.Sprintf("%s/log=%v", c.name, on), func(b *testing.B) {
				r := httptest.NewRequest("GET", c.path+"?a=b", nil)
				r.Host = "b.example.test"
				r.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36")
				r.Header.Set("Referer", "https://www.example.test/page?x=1")
				w := &discard{h: http.Header{}}
				before := e.logDropped()
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					clear(w.h)
					h.ServeHTTP(w, r)
				}
				b.ReportMetric(float64(e.logDropped()-before)/float64(b.N), "dropped/op")
			})
			cancel()
			<-done
		}
	}
}

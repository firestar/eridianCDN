//go:build linux

package main

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/brotli"

	apiv1 "eridian/api/v1"
	"eridian/internal/urlsign/samples"
)

// Flow 18: protection (docs/edge-features-contract.md sections 4, 9, 10, 13
// and 16). This file has the helpers; protect_flows.go and protect_old.go
// the checks.

// ---- secrets ----

// secrets are the signatures and keys of a run. They must never appear in an
// answer (a redirect within the service excepted), nor in any file.
var secrets struct {
	mu    sync.Mutex
	l     map[string]string // value -> what it is
	leaks []string
}

func addSecret(what, v string) {
	secrets.mu.Lock()
	defer secrets.mu.Unlock()
	if secrets.l == nil {
		secrets.l = map[string]string{}
	}
	secrets.l[v] = what
}

func leak(format string, args ...any) {
	secrets.mu.Lock()
	defer secrets.mu.Unlock()
	secrets.leaks = append(secrets.leaks, fmt.Sprintf(format, args...))
}

// secretIn names the secret that s contains ("": none).
func secretIn(s string) string {
	secrets.mu.Lock()
	defer secrets.mu.Unlock()
	for v, what := range secrets.l {
		if strings.Contains(s, v) {
			return what
		}
	}
	return ""
}

// guardSecrets looks at every content answer of the run.
func guardSecrets(r *response) {
	if len(secrets.l) == 0 {
		return
	}
	if len(r.body) < 1<<20 {
		body := r.body
		if loc := r.h.Get("Location"); loc != "" {
			// net/http repeats the target as an HTML link, for the same client.
			body = strings.ReplaceAll(body, html.EscapeString(loc), "")
		}
		if what := secretIn(body); what != "" {
			leak("answer %d has a %s in its body", r.status, what)
		}
	}
	for k, vs := range r.h {
		if what := secretIn(strings.Join(vs, "\n")); what != "" && k != "Location" {
			leak("answer %d has a %s in header %s", r.status, what, k)
		}
	}
}

// ---- origin ----

var (
	originMu    sync.Mutex
	originSeen  = map[string]int{} // requests by path
	originState atomic.Value       // text in every body, changed to see refills
)

func originHits(path string) int {
	originMu.Lock()
	defer originMu.Unlock()
	return originSeen[path]
}

// originPage is the body of the origin's .html pages.
func originPage(path string) string {
	return "page " + path + " " + originState.Load().(string) + "\n" + strings.Repeat("the quick brown fox jumps over the lazy dog\n", 300)
}

// startOrigin echoes the request it got, so a wrong path, query or tenant is
// visible in the body. Below /p18/ it also writes down every request with
// all headers, and answers by name: missing* 404, *.html a long page with
// ETag and headers of its own.
func startOrigin(addr, logFile string) (stop func()) {
	ln, err := net.Listen("tcp", addr)
	must(err)
	f, err := os.Create(logFile)
	must(err)
	originState.Store("v1")
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("Cache-Control", "public, max-age=60")
		originMu.Lock()
		originSeen[r.URL.Path]++
		if strings.HasPrefix(r.URL.Path, "/p18/") {
			fmt.Fprintf(f, "%s %s Host: %s %v\n", r.Method, r.URL.RequestURI(), r.Host, r.Header)
		}
		originMu.Unlock()
		name := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		switch {
		case !strings.HasPrefix(r.URL.Path, "/p18/"):
			fmt.Fprintf(w, "origin %s\n", r.URL.RequestURI())
		case strings.HasPrefix(name, "missing"):
			h.Del("Cache-Control")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, "origin has no "+name+"\n")
		case strings.HasSuffix(name, ".html"):
			body := originPage(r.URL.Path)
			h.Set("Content-Type", "text/html; charset=utf-8")
			h.Set("Cache-Control", "public, max-age=600")
			h.Set("ETag", `"`+originState.Load().(string)+`"`)
			if strings.HasPrefix(r.URL.Path, "/p18/all/") { // 1.1.14 does not cache such an answer
				h.Set("Vary", "Origin")
			}
			h.Set("X-Frame-Options", "DENY")
			h.Set("Surrogate-Control", "max-age=9999")
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(body))
		default:
			fmt.Fprintf(w, "origin %s\n", r.URL.RequestURI())
		}
	})}
	go srv.Serve(ln)
	return func() { srv.Close(); f.Close() }
}

// ---- answers ----

// reason is the stable reason of a refusal.
func (r response) reason() string {
	var env apiv1.ErrorEnvelope
	if json.Unmarshal([]byte(r.body), &env) != nil || env.Error == nil {
		return ""
	}
	return env.Error.Details["reason"]
}

// text is the body with its Content-Encoding undone.
func (r response) text() string {
	var rd io.Reader = strings.NewReader(r.body)
	switch r.h.Get("Content-Encoding") {
	case "gzip":
		zr, err := gzip.NewReader(rd)
		if err != nil {
			return "not gzip"
		}
		rd = zr
	case "br":
		rd = brotli.NewReader(rd)
	}
	b, err := io.ReadAll(rd)
	if err != nil {
		return "broken body: " + err.Error()
	}
	return string(b)
}

type tally struct {
	n   int
	bad []string
}

func (t *tally) want(ok bool, format string, args ...any) bool {
	t.n++
	if !ok {
		t.bad = append(t.bad, fmt.Sprintf(format, args...))
	}
	return ok
}

func (t *tally) ok() bool { return t.n > 0 && len(t.bad) == 0 }

func (t *tally) String() string {
	if len(t.bad) == 0 {
		return fmt.Sprintf("%d cases", t.n)
	}
	return fmt.Sprintf("%d of %d cases wrong: %s", len(t.bad), t.n, strings.Join(t.bad[:min(len(t.bad), 4)], "; "))
}

// ---- services ----

// p18Cert covers the host names of flow 18.
func (c *cluster) p18Cert() string {
	if c.cert18.ID == "" {
		c.cert18 = c.importCert("flow18", "*.p18.flow.test", "*.sp.flow.test", "*.sf.flow.test", "*.cb.flow.test", "*.oz.flow.test")
	}
	return c.cert18.ID
}

// spec18 is a proxy service on <name>.p18.flow.test, HTTP and HTTPS, placed
// everywhere.
func (c *cluster) spec18(name string) apiv1.ServiceRequest {
	return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "p18-" + name, Domains: []string{name + ".p18.flow.test"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}, Origin: c.proxyOrigin("/p18/" + name), Targets: c.allSites(),
		Cache: &apiv1.CachePolicy{DefaultTTLSeconds: 60}, TLS: &apiv1.ServiceTLS{CertificateID: c.p18Cert(), HTTP2: true, HTTP3: true}}
}

// create stores a service; a refusal ends the flow.
func (c *cluster) create(r apiv1.ServiceRequest) *apiv1.Service {
	sv := &apiv1.Service{}
	c.owner.must("POST", "/api/v1/services", r, sv)
	c.changed()
	return sv
}

func (c *cluster) get(id string) (sv apiv1.Service, req apiv1.ServiceRequest) {
	var raw json.RawMessage
	c.owner.must("GET", "/api/v1/services/"+id, nil, &raw)
	must(json.Unmarshal(raw, &sv))
	must(json.Unmarshal(raw, &req))
	req.Schema = apiv1.SchemaServiceRequest
	return sv, req
}

// edit writes service id back as f leaves it. query is "" or "?...".
func (c *cluster) edit(id, query string, f func(*apiv1.ServiceRequest)) (int, string) {
	sv, req := c.get(id)
	f(&req)
	code, body := c.owner.call("PUT", "/api/v1/services/"+id+query, sv.Revision, req, nil)
	c.changed()
	return code, body
}

func (c *cluster) mustEdit(id, query string, f func(*apiv1.ServiceRequest)) {
	if code, body := c.edit(id, query, f); code != 200 {
		must(fmt.Errorf("edit service: %d %s", code, body))
	}
}

func (c *cluster) remove(id, query string) (int, string) {
	sv, _ := c.get(id)
	code, body := c.owner.call("DELETE", "/api/v1/services/"+id+query, sv.Revision, nil, nil)
	c.changed()
	return code, body
}

// applied waits until every given node has the current revision of service
// id. At once after a write the controller still compares with the old one,
// so the revision itself is looked at.
func (c *cluster) applied(id string, nodes []*node) {
	sv, _ := c.get(id)
	if !waitFor(40*time.Second, func() bool {
		var d apiv1.ServiceDrift
		c.owner.must("GET", "/api/v1/services/"+id+"/drift", nil, &d)
		n := 0
		for _, x := range d.Nodes {
			if x.DesiredRevision == sv.Revision && x.AppliedRevision == sv.Revision && slices.ContainsFunc(nodes, func(n *node) bool { return n.id == x.NodeID }) {
				n++
			}
		}
		return n == len(nodes)
	}) {
		must(fmt.Errorf("servers did not apply service %s", sv.Name))
	}
}

func (c *cluster) draft(serviceID string, spec apiv1.ServiceRequest) (d apiv1.ServiceDraft, pv apiv1.ServicePreview) {
	c.owner.must("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: serviceID, Spec: &spec}, &d)
	return d, c.preview(d)
}

func (c *cluster) preview(d apiv1.ServiceDraft) (pv apiv1.ServicePreview) {
	c.owner.must("GET", "/api/v1/drafts/"+d.ID+"/preview", nil, &pv)
	return pv
}

// problem finds a preview problem by its reason.
func problem(pv apiv1.ServicePreview, reason string) *apiv1.ValidationProblem {
	for i := range pv.Problems {
		if pv.Problems[i].Details["reason"] == reason {
			return &pv.Problems[i]
		}
	}
	return nil
}

func (c *cluster) release(d apiv1.ServiceDraft, st apiv1.RolloutStrategy, query string) (int, string) {
	c.changed()
	return c.owner.call("POST", "/api/v1/drafts/"+d.ID+"/rollout"+query, d.Revision, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest, Strategy: st}, nil)
}

func (c *cluster) mustRelease(d apiv1.ServiceDraft, st apiv1.RolloutStrategy) {
	if code, body := c.release(d, st, ""); code != 201 {
		must(fmt.Errorf("rollout of %s: %d %s", d.Spec.Name, code, body))
	}
}

func (c *cluster) rollout(id string) (ro apiv1.ServiceRollout) {
	c.owner.must("GET", "/api/v1/services/"+id+"/rollout", nil, &ro)
	return ro
}

func (c *cluster) act(id, action, query string) (int, string) {
	c.changed()
	return c.owner.call("POST", "/api/v1/services/"+id+"/rollout/"+action+query, c.rollout(id).Revision, nil, nil)
}

func (c *cluster) until(d time.Duration, what string, f func() bool) time.Duration {
	t0 := time.Now()
	if !waitFor(d, f) {
		must(fmt.Errorf("timed out after %s waiting for %s", d, what))
	}
	return time.Since(t0).Round(100 * time.Millisecond)
}

// staged and completed wait for a rollout of service id. A server that was
// just stopped counts as online for up to a minute and holds it that long.
func (c *cluster) staged(id string) {
	c.rolled(id, "stage", func(r apiv1.ServiceRollout) bool { return r.StageCompleteAt != nil })
}
func (c *cluster) completed(id string) {
	c.rolled(id, "rollout", func(r apiv1.ServiceRollout) bool { return r.State == apiv1.RolloutCompleted })
}

func (c *cluster) rolled(id, what string, done func(apiv1.ServiceRollout) bool) {
	var ro apiv1.ServiceRollout
	t0 := time.Now()
	if !waitFor(90*time.Second, func() bool { ro = c.rollout(id); return done(ro) }) {
		must(fmt.Errorf("the %s did not complete in 90 s: state %s, stage %d, %+v %s", what, ro.State, ro.Stage, ro.Progress, ro.Message))
	}
	if d := time.Since(t0); d > 10*time.Second {
		logf("the %s took %s, progress at the end %+v", what, d.Round(time.Second), ro.Progress)
	}
}

// canary releases first, then the rest, each on request.
func canary(first *node) apiv1.RolloutStrategy {
	return apiv1.RolloutStrategy{Manual: true, Stages: []apiv1.RolloutStage{{NodeIDs: []string{first.id}}, {Percent: 100}}}
}

// ---- signing ----

// signingKey is a key as a customer's application has it.
type signingKey struct{ id, text string }

func newKeyText() string {
	b := make([]byte, 32)
	rand.Read(b)
	text := base64.RawURLEncoding.EncodeToString(b)
	addSecret("signing key", text)
	addSecret("signing key", string(b))
	return text
}

func (c *cluster) newKey(name string) signingKey {
	k := signingKey{text: newKeyText()}
	data, _ := json.Marshal(map[string]string{"key": k.text})
	var sc apiv1.StoredCredential
	c.owner.must("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: apiv1.CredentialKindURLSigning,
		Name: name, Data: data, CredentialReauth: apiv1.CredentialReauth{Password: password}}, &sc)
	k.id = sc.ID
	return k
}

type linkOpt struct {
	query, ip string
	prefix    string // sign this folder instead of the path
	in        time.Duration
}

// link signs path for service id with the sample code customers copy
// (internal/urlsign/samples) and returns path and query.
func link(id string, k signingKey, path string, o linkOpt) string {
	if o.in == 0 {
		o.in = time.Hour
	}
	signed := path
	if o.prefix != "" {
		signed = o.prefix
	}
	u, err := samples.SignedURL("", id, k.text, signed, time.Now().Add(o.in), o.query, o.ip, o.prefix != "")
	must(err)
	noteSignature(u)
	if o.prefix != "" {
		_, q, _ := strings.Cut(u, "?")
		u = (&url.URL{Path: path}).EscapedPath() + "?" + q
	}
	return u
}

func noteSignature(u string) string {
	_, sig, ok := strings.Cut(u, "eri_sig=")
	if ok {
		sig, _, _ = strings.Cut(sig, "&")
		addSecret("signature", sig)
	}
	return u
}

// apiLink creates a link through the controller.
func (c *cluster) apiLink(cl *client, id string, r apiv1.SignedLinkRequest) (*url.URL, int, string) {
	r.Schema = apiv1.SchemaSignedLinkRequest
	if r.ExpiresInSeconds == 0 {
		r.ExpiresInSeconds = 600
	}
	var l apiv1.SignedLink
	code, body := cl.call("POST", "/api/v1/services/"+id+"/signed-links", 0, r, &l)
	if code != 201 {
		return nil, code, body
	}
	u, err := url.Parse(noteSignature(l.URL))
	must(err)
	return u, code, ""
}

// ask sends a request to edge e: proto "" is HTTP, else over TLS.
func ask(e *node, proto, host, path string, hdr ...string) response {
	addr := e.http
	if proto != "" {
		addr = e.https
	}
	return do(request{addr: addr, host: host, path: path, proto: proto, hdr: hdr})
}

// through asks lookup l for a zone URL and follows its redirect like a
// client, with proto at the edge when the redirect is to HTTPS.
func (c *cluster) through(l *node, tls bool, host, path, proto string, hdr ...string) hop {
	q := request{addr: l.http, host: host, path: path, hdr: hdr}
	if tls {
		q.addr, q.proto = l.https, "h1"
	}
	h := hop{at: time.Now(), lookup: do(q)}
	if h.lookup.status != 307 {
		return h
	}
	u, err := url.Parse(h.lookup.h.Get("Location"))
	if err != nil {
		h.edge.err = err
		return h
	}
	if h.node = c.nodeForHost(u.Hostname()); h.node == nil {
		h.edge.err = fmt.Errorf("unknown edge host %s", u.Host)
		return h
	}
	if u.Scheme != "https" {
		proto = ""
	}
	h.edge = ask(h.node, proto, u.Host, u.RequestURI(), hdr...)
	return h
}

// ---- search ----

// searchFiles looks for every secret and for extra in all files of the
// cluster, also inside compressed logs, and returns where they are.
func (c *cluster) searchFiles(extra ...string) (found []string, files int) {
	secrets.mu.Lock()
	want := map[string]string{}
	for v, what := range secrets.l {
		want[v] = what
	}
	secrets.mu.Unlock()
	for _, x := range extra {
		want[x] = "query string"
	}
	filepath.WalkDir(c.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err != nil || fi.Size() >= bigSize || fi.Mode()&fs.ModeType != 0 {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		files++
		if zr, err := gzip.NewReader(bytes.NewReader(b)); err == nil {
			if x, err := io.ReadAll(zr); err == nil {
				b = append(b, x...)
			}
		}
		rel, _ := filepath.Rel(c.dir, p)
		for v, what := range want {
			if bytes.Contains(b, []byte(v)) && !(what == "query string" && rel == "origin.log") {
				found = append(found, what+" in "+rel)
			}
		}
		return nil
	})
	slices.Sort(found)
	return slices.Compact(found), files
}

// events reads the whole audit log as text.
func (c *cluster) events() string {
	var out strings.Builder
	after := ""
	for {
		var page struct {
			Items      []json.RawMessage `json:"items"`
			NextCursor string            `json:"next_cursor"`
		}
		c.owner.must("GET", "/api/v1/events?limit=1000&after="+after, nil, &page)
		for _, x := range page.Items {
			out.Write(x)
			out.WriteByte('\n')
		}
		if page.NextCursor == "" || page.NextCursor == after {
			return out.String()
		}
		after = page.NextCursor
	}
}

var revisionRe = regexp.MustCompile(`"revision":\s*(\d+)`)

// snapshotFile is where a node keeps its applied snapshot.
func (c *cluster) snapshotFile(n *node) (path string) {
	filepath.WalkDir(n.data(c), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "snapshot.json" {
			path = p
		}
		return nil
	})
	return path
}

// edgeNames lists node names.
func nodeNames(l []*node) string {
	var out []string
	for _, n := range l {
		out = append(out, n.name)
	}
	return strings.Join(out, " ")
}

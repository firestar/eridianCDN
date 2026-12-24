package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cli"
)

// Owner credentials of tools/routefixture (its flag defaults).
const (
	ownerEmail    = "owner@route.test"
	ownerPassword = "route-fixture-password"
	smallCache    = 16 << 20 // the extra edge's edge.cache_max_bytes (the minimum)
)

// edge is one delivering node.
type edge struct{ name, addr, id string }

// lab is the running cluster under test.
type lab struct {
	rep     *report
	abs     string
	fixture *exec.Cmd
	c       *client
	p, b    *origin // primary and backup
	a1, a2  edge    // sfo-edge-01, lax-edge-01 (agent+edge, released)
	small   edge    // extra edge with a small cache, restartable
	smallMu sync.Mutex
	smallP  *exec.Cmd
	cfg     string // the extra edge's config
	seq     atomic.Int64
	hc      *http.Client
	svcs    map[string]*service
}

func (l *lab) close() {
	l.stopSmall(syscall.SIGTERM)
	if l.fixture != nil && l.fixture.Process != nil {
		l.fixture.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { l.fixture.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			l.fixture.Process.Kill()
			<-done
		}
		l.fixture = nil
	}
	for _, o := range []*origin{l.p, l.b} {
		if o != nil {
			o.stop()
		}
	}
	if !*keep && l.abs != "" {
		os.RemoveAll(l.abs)
	}
}

func (l *lab) start() {
	abs, err := filepath.Abs(*dir)
	must(err)
	must(os.RemoveAll(abs))
	must(os.MkdirAll(abs, 0o700))
	l.abs, l.svcs = abs, map[string]*service{}
	l.hc = &http.Client{Transport: &http.Transport{Proxy: nil, DisableCompression: true, MaxIdleConnsPerHost: 512},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	l.p = newOrigin("P", fmt.Sprintf("127.0.0.1:%d", *base+16))
	l.b = newOrigin("B", fmt.Sprintf("127.0.0.1:%d", *base+17))

	bin := filepath.Join(abs, "routefixture")
	if o, err := exec.Command("go", "build", "-o", bin, "./tools/routefixture").CombinedOutput(); err != nil {
		must(fmt.Errorf("build routefixture: %v %s", err, o))
	}
	logPath := filepath.Join(abs, "fixture.log")
	logf, err := os.Create(logPath)
	must(err)
	defer logf.Close()
	l.fixture = exec.Command(bin, "-publish", "-proxy", "-dir", filepath.Join(abs, "route"), "-port", fmt.Sprint(*base))
	l.fixture.Stdout, l.fixture.Stderr = logf, logf
	must(l.fixture.Start())
	log.Printf("starting routefixture (pid %d)", l.fixture.Process.Pid)
	var text string
	l.wait(90*time.Second, "routefixture ready", func() bool {
		b, _ := os.ReadFile(logPath)
		text = string(b)
		return strings.Contains(text, "logs: ")
	})
	nodeRe := regexp.MustCompile(`(?m)^\s+(\S+)\s+(SFO|LAX)\s+(\S+)\s+(127\.0\.0\.1:\d+)\s+(node_\S+)`)
	for _, m := range nodeRe.FindAllStringSubmatch(text, -1) {
		switch e := (edge{name: m[1], addr: m[4], id: m[5]}); m[1] {
		case "sfo-edge-01":
			l.a1 = e
		case "lax-edge-01":
			l.a2 = e
		}
	}
	if l.a1.id == "" || l.a2.id == "" {
		must(fmt.Errorf("edges not found in %s", logPath))
	}
	jar, _ := cookiejar.New(nil)
	l.c = &client{base: fmt.Sprintf("http://127.0.0.1:%d", *base), hc: &http.Client{Jar: jar, Timeout: time.Minute}}
	var sess apiv1.Session
	must(l.c.do("POST", "/api/v1/session", apiv1.Login{Schema: apiv1.SchemaLogin, Email: ownerEmail, Password: ownerPassword}, &sess, 0))
	l.c.csrf = sess.CSRFToken
	l.addSmall()
	log.Printf("lab ready: %s %s, %s %s, %s %s", l.a1.name, l.a1.addr, l.a2.name, l.a2.addr, l.small.name, l.small.addr)
}

// addSmall enrolls and starts the extra edge.
func (l *lab) addSmall() {
	l.small = edge{name: "flow-edge-03", addr: fmt.Sprintf("127.0.0.1:%d", *base+18)}
	l.cfg = filepath.Join(l.abs, "small.json")
	b, _ := json.MarshalIndent(map[string]any{"schema": "eridian.config/v1", "roles": []string{"edge"}, "data_dir": filepath.Join(l.abs, "small"),
		"log": map[string]string{"level": "warn"}, "controller_url": fmt.Sprintf("https://127.0.0.1:%d", *base+1), "shutdown_timeout": "5s",
		"edge": map[string]any{"listen": l.small.addr, "allow_origin_networks": []string{"127.0.0.0/8"}, "cache_max_bytes": smallCache}}, "", "  ")
	must(os.WriteFile(l.cfg, b, 0o600))
	var inv apiv1.Invitation
	must(l.c.do("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: l.small.name}, &inv, 0))
	var o bytes.Buffer
	if code := (&cli.App{Stdout: &o, Stderr: &o}).Run(context.Background(),
		[]string{"enroll", "--config", l.cfg, "--token", inv.Token, "--hostname", l.small.name}); code != 0 {
		must(fmt.Errorf("enroll: %d %s", code, o.String()))
	}
	l.small.id = regexp.MustCompile(`node_[0-9a-z]{26}`).FindString(o.String())
	fp := regexp.MustCompile(`sha256:[0-9a-f]{64}`).FindString(o.String())
	var sfo, ni apiv1.NodeIdentity
	must(l.c.do("GET", "/api/v1/nodes/"+l.a1.id, nil, &sfo, 0))
	p := "/api/v1/nodes/" + l.small.id
	must(l.c.do("GET", p, nil, &ni, 0))
	must(l.c.do("POST", p+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: fp}, &ni, ni.Revision))
	must(l.c.do("POST", p+"/assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, SiteID: sfo.SiteID, GroupIDs: []string{}}, &ni, ni.Revision))
	must(l.c.do("POST", p+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive, Reason: "flowtest"}, &ni, ni.Revision))
	l.startSmall()
}

func (l *lab) startSmall() {
	l.smallMu.Lock()
	defer l.smallMu.Unlock()
	exe, err := os.Executable()
	must(err)
	logf, err := os.OpenFile(filepath.Join(l.abs, "small.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	must(err)
	defer logf.Close()
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), nodeEnv+"="+l.cfg)
	cmd.Stdout, cmd.Stderr = logf, logf
	must(cmd.Start())
	l.smallP = cmd
}

// stopSmall ends the extra edge with sig and waits for it.
func (l *lab) stopSmall(sig syscall.Signal) {
	l.smallMu.Lock()
	defer l.smallMu.Unlock()
	if l.smallP == nil {
		return
	}
	l.smallP.Process.Signal(sig)
	l.smallP.Wait()
	l.smallP = nil
}

// wait polls cond every 100 ms; it aborts the flow after d.
func (l *lab) wait(d time.Duration, what string, cond func() bool) time.Duration {
	start := time.Now()
	for time.Since(start) < d {
		if cond() {
			return time.Since(start)
		}
		time.Sleep(100 * time.Millisecond)
	}
	panic(abort{fmt.Sprintf("timed out after %s waiting for %s", d, what)})
}

// path returns a request path no earlier check used.
func (l *lab) path(name string) string { return fmt.Sprintf("/%s-%04d", name, l.seq.Add(1)) }

// ---- controller API ----

type client struct {
	base string
	hc   *http.Client
	csrf string
}

// apiError is a refused API call.
type apiError struct {
	status int
	body   string
}

func (e *apiError) Error() string { return fmt.Sprintf("HTTP %d %s", e.status, e.body) }

// do calls the API; rev > 0 is sent as If-Match.
func (c *client) do(method, path string, body, out any, rev uint64) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.csrf != "" {
		req.Header.Set(apiv1.CSRFHeader, c.csrf)
	}
	if rev > 0 {
		req.Header.Set("If-Match", apiv1.ETag(rev))
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %w", method, path, &apiError{res.StatusCode, strings.TrimSpace(string(b))})
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// ---- services ----

type service struct {
	id, host string
	edges    []edge
}

func upstream(name string, o *origin, path string, timeout int) apiv1.OriginEndpoint {
	return apiv1.OriginEndpoint{Name: name, Kind: apiv1.EndpointUpstream, URL: pathHost(o.addr) + path, TimeoutSeconds: timeout}
}

func (l *lab) spec(name string, edges []edge, cache *apiv1.CachePolicy, eps ...apiv1.OriginEndpoint) apiv1.ServiceRequest {
	var ids []string
	for _, e := range edges {
		ids = append(ids, e.id)
	}
	return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "flow-" + name, Domains: []string{name + ".flow.test"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: eps},
		Targets: apiv1.ServiceTargets{NodeIDs: ids}, Cache: cache}
}

// service publishes spec once per lab and waits until its edges applied it.
func (l *lab) service(name string, edges []edge, cache *apiv1.CachePolicy, eps ...apiv1.OriginEndpoint) *service {
	return l.publish(l.spec(name, edges, cache, eps...), edges)
}

func (l *lab) publish(req apiv1.ServiceRequest, edges []edge) *service {
	if s := l.svcs[req.Name]; s != nil {
		return s
	}
	var sv apiv1.Service
	must(l.c.do("POST", "/api/v1/services", req, &sv, 0))
	s := &service{id: sv.ID, host: req.Domains[0], edges: edges}
	l.synced(s)
	l.svcs[req.Name] = s
	return s
}

// synced waits until every edge of s acknowledged its current revision.
//
// The drift counts alone are not enough: until the controller rebuilt its
// snapshots (about 1 s) they still compare nodes with the revision before
// the change and say in_sync, so the revision itself is compared.
func (l *lab) synced(s *service) time.Duration {
	return l.wait(30*time.Second, "edges to apply "+s.host, func() bool {
		var d apiv1.ServiceDrift
		must(l.c.do("GET", "/api/v1/services/"+s.id+"/drift", nil, &d, 0))
		n := 0
		for _, x := range d.Nodes {
			if x.DesiredRevision == d.Revision && x.AppliedRevision == d.Revision {
				n++
			}
		}
		return n == len(s.edges)
	})
}

// ---- requests ----

type answer struct {
	status int
	h      http.Header
	body   []byte
	err    error // transport or body error
	took   time.Duration
	first  time.Duration // until the headers
}

func (a answer) cache() string { return a.h.Get("X-Cache") }

func (a answer) String() string {
	s := fmt.Sprintf("%d %s", a.status, a.cache())
	if f := a.h.Get("X-Cache-Fill"); f != "" {
		s += "(" + f + ")"
	}
	if len(a.body) <= 60 {
		s += fmt.Sprintf(" %q", a.body)
	} else {
		s += fmt.Sprintf(" %d bytes", len(a.body))
	}
	if a.err != nil {
		s += " err=" + a.err.Error()
	}
	return s
}

// is reports a complete 200 with this body and X-Cache state.
func (a answer) is(xcache, body string) bool {
	return a.err == nil && a.status == 200 && a.cache() == xcache && string(a.body) == body
}

func (l *lab) send(ctx context.Context, e edge, s *service, method, path string, hdr ...string) answer {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, method, "http://"+e.addr+path, nil)
	if err != nil {
		return answer{err: err, h: http.Header{}}
	}
	req.Host = s.host
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Add(hdr[i], hdr[i+1])
	}
	res, err := l.hc.Do(req)
	if err != nil {
		return answer{err: err, h: http.Header{}, took: time.Since(start)}
	}
	a := answer{status: res.StatusCode, h: res.Header, first: time.Since(start)}
	a.body, a.err = io.ReadAll(res.Body)
	res.Body.Close()
	a.took = time.Since(start)
	return a
}

func (l *lab) do(e edge, s *service, method, path string, hdr ...string) answer {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return l.send(ctx, e, s, method, path, hdr...)
}

func (l *lab) get(e edge, s *service, path string, hdr ...string) answer {
	return l.do(e, s, "GET", path, hdr...)
}

// cached asks with HEAD, which never fills: HIT when e holds a fresh copy.
func (l *lab) cached(e edge, s *service, path string) bool {
	return l.do(e, s, "HEAD", path).cache() == "HIT"
}

// abandon starts a GET and leaves after reading n body bytes, or after d
// without an answer.
func (l *lab) abandon(e edge, s *service, path string, n int, d time.Duration) []byte {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t := time.AfterFunc(d, cancel)
	defer t.Stop()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+e.addr+path, nil)
	req.Host = s.host
	res, err := l.hc.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	buf := make([]byte, n)
	got, _ := io.ReadFull(res.Body, buf)
	return buf[:got]
}

// ---- purge ----

// purge applies req to s and waits until every edge acts on it: each edge
// first caches a marker object the purge also covers, and is done when the
// marker is gone (HEAD never refills it).
func (l *lab) purge(s *service, req apiv1.CachePurgeRequest) time.Duration {
	marker := l.path("purge-marker")
	for _, e := range s.edges {
		if a := l.get(e, s, marker); a.status != 200 {
			must(fmt.Errorf("purge marker on %s: %s", e.name, a))
		}
		if !l.cached(e, s, marker) {
			must(fmt.Errorf("purge marker not cached on %s", e.name))
		}
	}
	req.Schema = apiv1.SchemaCachePurgeRequest
	if !req.All {
		req.Paths = append(req.Paths, marker)
	}
	must(l.c.do("POST", "/api/v1/services/"+s.id+"/purges", req, nil, 0))
	return l.wait(30*time.Second, "purge to reach the edges", func() bool {
		for _, e := range s.edges {
			if l.cached(e, s, marker) {
				return false
			}
		}
		return true
	})
}

// Package e2e holds cross-role milestone tests that drive real `eridian`
// processes. See docs/milestone-18.md.
package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cli"
	"eridian/internal/config"
)

// execEnv makes the test binary act as the `eridian` executable, so every
// host below is a separate OS process even without a prebuilt binary.
const execEnv = "ERIDIAN_E2E_EXEC"

// testEnv reads ERIDIAN_<suffix>.
func testEnv(suffix string) string { return config.Env(nil, suffix) }

func TestMain(m *testing.M) {
	if testEnv("E2E_EXEC") == "1" {
		os.Exit(cli.Main(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// evidence is written to $ERIDIAN_EVIDENCE_DIR/evidence.json.
type evidence struct {
	Schema    string            `json:"schema"`
	StartedAt time.Time         `json:"started_at"`
	Platform  string            `json:"platform"`
	Binary    string            `json:"binary"`
	Version   json.RawMessage   `json:"version,omitempty"`
	Passed    bool              `json:"passed"`
	Steps     []evStep          `json:"steps"`
	Metrics   map[string]any    `json:"metrics"`
	Hosts     map[string]string `json:"hosts"` // name -> roles and listeners
}

type evStep struct {
	Name      string `json:"name"`
	At        string `json:"at"` // offset from start
	ElapsedMS int64  `json:"elapsed_ms"`
	Detail    string `json:"detail"`
}

type recorder struct {
	t     *testing.T
	ev    evidence
	start time.Time
	last  time.Time
	mu    sync.Mutex
}

func (r *recorder) step(name, format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	s := evStep{Name: name, At: now.Sub(r.start).Round(time.Millisecond).String(),
		ElapsedMS: now.Sub(r.last).Milliseconds(), Detail: fmt.Sprintf(format, args...)}
	r.last = now
	r.ev.Steps = append(r.ev.Steps, s)
	r.t.Logf("[%s] %s: %s", s.At, name, s.Detail)
}

func (r *recorder) metric(k string, v any) {
	r.mu.Lock()
	r.ev.Metrics[k] = v
	r.mu.Unlock()
}

// host is one isolated install: its own config, data directory, share
// folder, HOME and log file, run as its own process.
type host struct {
	name, cfg, data, share, logPath string
	bin                             string
	env                             []string

	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func (h *host) command(ctx context.Context, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, h.bin, args...)
	c.Env = h.env
	c.Dir = filepath.Dir(h.cfg)
	return c
}

// cli runs one eridian command on this host and waits for it.
func (h *host) cli(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var out, errb bytes.Buffer
	c := h.command(ctx, args...)
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	code := 0
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		code = ee.ExitCode()
	case err != nil:
		t.Fatalf("%s: eridian %v: %v", h.name, args, err)
	}
	return code, out.String(), errb.String()
}

func (h *host) start(t *testing.T) {
	t.Helper()
	f, err := os.OpenFile(h.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(f, "==== %s start %s ====\n", h.name, time.Now().UTC().Format(time.RFC3339Nano))
	h.cmd = h.command(context.Background(), "run", "--config", h.cfg)
	h.cmd.Stdout, h.cmd.Stderr = f, f
	if err := h.cmd.Start(); err != nil {
		f.Close()
		t.Fatalf("%s: start: %v", h.name, err)
	}
	h.done = make(chan struct{})
	go func() {
		h.err = h.cmd.Wait()
		f.Close()
		close(h.done)
	}()
}

func (h *host) running() bool {
	if h.cmd == nil {
		return false
	}
	select {
	case <-h.done:
		return false
	default:
		return true
	}
}

// stop ends the process: graceful sends SIGTERM (what systemd sends) and
// waits; otherwise SIGKILL, like a crash or power loss. Returns the exit
// code (-1 when killed by a signal).
func (h *host) stop(graceful bool) int {
	if !h.running() {
		return exitCode(h.err)
	}
	if graceful && runtime.GOOS != "windows" {
		h.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-h.done:
			return exitCode(h.err)
		case <-time.After(20 * time.Second):
		}
	}
	h.cmd.Process.Kill()
	<-h.done
	return exitCode(h.err)
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		return -2
	}
	return 0
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// api is an owner's console session against the controller API.
type api struct {
	t    *testing.T
	base string
	hc   *http.Client
	csrf string
}

// call sends body as JSON, or as is when it is []byte (file uploads).
func (a *api) call(method, path string, body any, hdr map[string]string) (int, []byte, http.Header, error) {
	var rd io.Reader
	raw, isRaw := body.([]byte)
	if isRaw {
		rd = bytes.NewReader(raw)
	} else if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.base+path, rd)
	if body != nil && !isRaw {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.csrf != "" {
		req.Header.Set(apiv1.CSRFHeader, a.csrf)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := a.hc.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b, res.Header, nil
}

func (a *api) must(want int, method, path string, body, out any, hdr map[string]string) http.Header {
	a.t.Helper()
	code, b, h, err := a.call(method, path, body, hdr)
	if err != nil {
		a.t.Fatalf("%s %s: %v", method, path, err)
	}
	if code != want {
		a.t.Fatalf("%s %s: %d %s", method, path, code, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			a.t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	return h
}

func (a *api) etag(path string) map[string]string {
	a.t.Helper()
	h := a.must(200, "GET", path, nil, nil, nil)
	return map[string]string{"If-Match": h.Get("ETag")}
}

func (a *api) health(id string) apiv1.NodeHealth {
	a.t.Helper()
	var h apiv1.NodeHealth
	a.must(200, "GET", "/api/v1/nodes/"+id+"/health", nil, &h, nil)
	return h
}

// fetchResult is one client request through a zone lookup.
type fetchResult struct {
	err          error
	lookupStatus int    // first answer (307 when redirected)
	location     string // redirect target
	status       int    // final answer
	body         []byte
	finalAddr    string // address the final answer came from
}

func (f fetchResult) String() string {
	return fmt.Sprintf("lookup=%d location=%q final=%d bytes=%d from=%s err=%v",
		f.lookupStatus, f.location, f.status, len(f.body), f.finalAddr, f.err)
}

// resolver stands in for DNS: host names map to loopback listeners. Every
// dial is recorded so the test can prove content never touched the
// controller.
type resolver struct {
	mu     sync.Mutex
	names  map[string]string
	dialed map[string]int
}

func (r *resolver) set(name, addr string) {
	r.mu.Lock()
	r.names[name] = addr
	r.mu.Unlock()
}

func (r *resolver) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	name, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	target, ok := r.names[name]
	if ok {
		r.dialed[target]++
	}
	r.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no such host %q", name)
	}
	return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, target)
}

// fetch is a plain HTTP client (Go net/http, redirect-following like a
// browser or curl -L) asking the given lookup for zoneURL.
func (r *resolver) fetch(zoneHost, lookupAddr, path string, hdr map[string]string) fetchResult {
	var res fetchResult
	var finalAddr string
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			name, _, _ := net.SplitHostPort(addr)
			if name == zoneHost {
				r.mu.Lock()
				r.dialed[lookupAddr]++
				r.mu.Unlock()
				finalAddr = lookupAddr
				return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, lookupAddr)
			}
			c, err := r.dial(ctx, network, addr)
			if err == nil {
				finalAddr = c.RemoteAddr().String()
			}
			return c, err
		},
	}
	hc := &http.Client{Transport: tr, Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) == 1 && req.Response != nil {
				res.lookupStatus = req.Response.StatusCode
				res.location = req.Response.Header.Get("Location")
			}
			if len(via) > 3 {
				return errors.New("too many redirects")
			}
			return nil
		}}
	req, _ := http.NewRequest("GET", "http://"+zoneHost+path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		res.err = err
		return res
	}
	defer resp.Body.Close()
	res.body, res.err = io.ReadAll(resp.Body)
	res.status = resp.StatusCode
	if res.lookupStatus == 0 {
		res.lookupStatus = resp.StatusCode
	}
	res.finalAddr = finalAddr
	return res
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func waitFor(t *testing.T, what string, d time.Duration, f func() (bool, string)) string {
	t.Helper()
	var last string
	for deadline := time.Now().Add(d); ; time.Sleep(250 * time.Millisecond) {
		ok, msg := f()
		last = msg
		if ok {
			return msg
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s: %s", d, what, last)
		}
	}
}

// TestInstallToDeliveryMilestone (card 18) is the install-to-delivery
// milestone on isolated installs: one controller and two nodes (agent,
// lookup and edge roles each), every one a separate `eridian` process
// with its own configuration, data directory and HOME, configured with the
// installer commands (`config example`, `configure`, `config validate`).
//
//  1. Owner setup with the bootstrap token; both nodes enroll with
//     single-use invitations, stay pending until their fingerprints are
//     approved and stay held for delivery.
//  2. Replication: a share is read_write on node A, receive_only on B; the
//     files reach B byte-identical (node to node).
//  3. Publication: a service on the share and a zone with both lookups.
//     Held edges get 503; once released a plain HTTP client asks each
//     lookup, follows the 307 to an edge and gets the source bytes
//     (whole file and a range). The controller's route test agrees.
//  4. Failover: the node selected for the request is SIGKILLed. The
//     surviving lookup stops redirecting to it and serves from the other
//     edge; the controller marks it stale.
//  5. Persistence: the controller is stopped (SIGTERM) — delivery keeps
//     working — and restarted: session, owner, bootstrap consumption,
//     nodes, approvals, delivery state, share, service and zone survive,
//     the surviving node reconnects in sync and the route test serves.
//  6. Rejoin: the killed node restarts from its own data directory without
//     re-enrolling and serves again.
//
// Set ERIDIAN_BIN to test a built or packaged binary; otherwise the test
// binary re-executes itself as `eridian`. Set ERIDIAN_EVIDENCE_DIR to keep
// evidence.json and every host's log.
func TestInstallToDeliveryMilestone(t *testing.T) {
	if testing.Short() {
		t.Skip("milestone test runs real processes for 1-3 minutes")
	}
	if runtime.GOOS == "windows" {
		t.Skip("controller is Linux-only and graceful stop needs SIGTERM; see docs/milestone-18.md platform gaps")
	}
	rec := &recorder{t: t, start: time.Now(), last: time.Now(),
		ev: evidence{Schema: "eridian.milestone_evidence/v1", StartedAt: time.Now().UTC(),
			Platform: runtime.GOOS + "/" + runtime.GOARCH, Metrics: map[string]any{}, Hosts: map[string]string{}}}

	root := t.TempDir()
	evDir := testEnv("EVIDENCE_DIR")
	bin, extraEnv := testEnv("BIN"), []string(nil)
	if bin == "" {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		bin, extraEnv = self, []string{execEnv + "=1"}
		rec.ev.Binary = "test binary re-executed as eridian (cli.Main)"
	} else {
		if bin, _ = filepath.Abs(bin); bin == "" {
			t.Fatal("bad ERIDIAN_BIN")
		}
		rec.ev.Binary = bin
	}
	newHost := func(name string) *host {
		hd := filepath.Join(root, "hosts", name)
		h := &host{name: name, bin: bin,
			cfg:     filepath.Join(hd, "etc", "eridian", "eridian.json"),
			data:    filepath.Join(hd, "var", "lib", "eridian"),
			share:   filepath.Join(hd, "srv", "web"),
			logPath: filepath.Join(root, name+".log")}
		os.MkdirAll(filepath.Dir(h.cfg), 0o755)
		os.MkdirAll(filepath.Join(hd, "home"), 0o700)
		// Only what a service manager would pass; no inherited ERIDIAN_*.
		h.env = append([]string{"HOME=" + filepath.Join(hd, "home"), "PATH=" + os.Getenv("PATH"),
			"TMPDIR=" + os.TempDir()}, extraEnv...)
		if runtime.GOOS == "windows" {
			h.env = append(h.env, "SystemRoot="+os.Getenv("SystemRoot"))
		}
		return h
	}
	ctl, nodeA, nodeB := newHost("controller"), newHost("node-a"), newHost("node-b")
	hosts := []*host{ctl, nodeA, nodeB}
	defer func() {
		for _, h := range hosts {
			h.stop(true)
		}
		rec.ev.Passed = !t.Failed()
		if evDir == "" {
			return
		}
		os.MkdirAll(evDir, 0o755)
		b, _ := json.MarshalIndent(rec.ev, "", "  ")
		os.WriteFile(filepath.Join(evDir, "evidence.json"), append(b, '\n'), 0o644)
		for _, h := range hosts {
			if b, err := os.ReadFile(h.logPath); err == nil {
				os.WriteFile(filepath.Join(evDir, h.name+".log"), b, 0o644)
			}
		}
	}()
	defer func() {
		if t.Failed() {
			for _, h := range hosts {
				b, _ := os.ReadFile(h.logPath)
				if len(b) > 12000 {
					b = b[len(b)-12000:]
				}
				t.Logf("---- %s log (tail) ----\n%s", h.name, b)
			}
		}
	}()

	if code, out, _ := ctl.cli(t, "version", "--json"); code == 0 {
		rec.ev.Version = json.RawMessage(bytes.TrimSpace([]byte(out)))
	}

	// ---- Controller install --------------------------------------------
	apiAddr, nodeListen := freePort(t), freePort(t)
	code, out, errOut := ctl.cli(t, "config", "example", "--role", "controller")
	if code != 0 {
		t.Fatalf("config example: %d %s", code, errOut)
	}
	var ctlCfg map[string]any
	if err := json.Unmarshal([]byte(out), &ctlCfg); err != nil {
		t.Fatalf("config example output: %v", err)
	}
	ctlCfg["data_dir"] = ctl.data
	ctlCfg["controller"].(map[string]any)["listen"] = apiAddr
	ctlCfg["controller"].(map[string]any)["node_listen"] = nodeListen
	b, _ := json.MarshalIndent(ctlCfg, "", "  ")
	os.WriteFile(ctl.cfg, b, 0o600)
	if code, out, errOut = ctl.cli(t, "config", "validate", "--config", ctl.cfg, "--json"); code != 0 {
		t.Fatalf("controller config validate: %d %s %s", code, out, errOut)
	}
	code, setupURL, _ := ctl.cli(t, "setup-url", "--config", ctl.cfg)
	if code != 0 || strings.TrimSpace(setupURL) != "http://"+apiAddr+"/" {
		t.Fatalf("setup-url: %d %q", code, setupURL)
	}
	rec.ev.Hosts["controller"] = fmt.Sprintf("roles=controller api=%s node_listen=%s", apiAddr, nodeListen)
	ctl.start(t)
	waitHealthz := func() {
		waitFor(t, "controller /healthz", 30*time.Second, func() (bool, string) {
			res, err := http.Get("http://" + apiAddr + "/healthz")
			if err != nil {
				return false, err.Error()
			}
			res.Body.Close()
			return res.StatusCode == 200, res.Status
		})
	}
	waitHealthz()
	rec.step("controller-installed", "config from `config example --role controller`, validated; setup-url %s; /healthz 200", strings.TrimSpace(setupURL))

	jar, _ := cookiejar.New(nil)
	a := &api{t: t, base: "http://" + apiAddr, hc: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
	var tok []byte
	waitFor(t, "bootstrap token", 10*time.Second, func() (bool, string) {
		tok, _ = os.ReadFile(filepath.Join(ctl.data, "controller", "bootstrap-token"))
		return len(bytes.TrimSpace(tok)) > 0, "no token yet"
	})
	const email, password = "owner@example.test", "correct horse battery staple"
	var sess apiv1.Session
	a.must(201, "POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(tok)),
		Email: email, DisplayName: "Owner", Password: password}, &sess, nil)
	a.csrf = sess.CSRFToken
	rec.step("owner-created", "bootstrap token from %s consumed; session %s", filepath.Join("controller", "bootstrap-token"), "issued")

	// ---- Node installs ---------------------------------------------------
	type nodeAddrs struct{ peer, lookup, edge string }
	addrs := map[*host]nodeAddrs{}
	for _, n := range []*host{nodeA, nodeB} {
		na := nodeAddrs{freePort(t), freePort(t), freePort(t)}
		addrs[n] = na
		if code, out, errOut := n.cli(t, "configure", "--config", n.cfg, "--roles", "agent,lookup,edge",
			"--controller-url", "https://"+nodeListen, "--data-dir", n.data,
			"--agent-listen", na.peer, "--lookup-listen", na.lookup, "--edge-listen", na.edge); code != 0 {
			t.Fatalf("%s configure: %d %s %s", n.name, code, out, errOut)
		}
		if code, out, errOut := n.cli(t, "config", "validate", "--config", n.cfg, "--json"); code != 0 {
			t.Fatalf("%s validate: %d %s %s", n.name, code, out, errOut)
		}
		if code, out, _ := n.cli(t, "node", "status", "--config", n.cfg, "--json"); code != 1 || !strings.Contains(out, `"enrolled": false`) {
			t.Fatalf("%s fresh node status: %d %s", n.name, code, out)
		}
		rec.ev.Hosts[n.name] = fmt.Sprintf("roles=agent,lookup,edge peer=%s lookup=%s edge=%s", na.peer, na.lookup, na.edge)
	}
	rec.step("nodes-installed", "both nodes configured with `eridian configure --roles agent,lookup,edge`, validated, `node status` = not enrolled (exit 1)")

	// ---- Enrollment ------------------------------------------------------
	var site apiv1.Site
	a.must(201, "POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "SFO"}, &site, nil)
	hostnames := map[*host]string{nodeA: "sfo-node-a", nodeB: "sfo-node-b"}
	ids := map[*host]string{}
	for _, n := range []*host{nodeA, nodeB} {
		var inv apiv1.Invitation
		a.must(201, "POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: hostnames[n]}, &inv, nil)
		code, out, errOut := n.cli(t, "enroll", "--config", n.cfg, "--token", inv.Token, "--hostname", hostnames[n])
		if code != 0 {
			t.Fatalf("%s enroll: %d %s %s", n.name, code, out, errOut)
		}
		id := regexp.MustCompile(`node_[0-9a-z]{26}`).FindString(out)
		fp := regexp.MustCompile(`sha256:[0-9a-f]{64}`).FindString(out)
		if id == "" || fp == "" {
			t.Fatalf("%s enroll output: %s", n.name, out)
		}
		ids[n] = id
		// The invitation is single use: a second install cannot reuse it.
		scratch := newHost("replay-" + n.name)
		if code, out, errOut := scratch.cli(t, "configure", "--config", scratch.cfg, "--roles", "agent",
			"--controller-url", "https://"+nodeListen, "--data-dir", scratch.data, "--agent-listen", freePort(t)); code != 0 {
			t.Fatalf("scratch configure: %d %s %s", code, out, errOut)
		}
		if code, out, _ := scratch.cli(t, "enroll", "--config", scratch.cfg, "--token", inv.Token, "--hostname", "replay"); code == 0 {
			t.Fatalf("invitation replay accepted: %s", out)
		}
		var ni apiv1.NodeIdentity
		a.must(200, "GET", "/api/v1/nodes/"+id, nil, &ni, nil)
		if ni.Membership != apiv1.MembershipPending || ni.Delivery != apiv1.DeliveryHeld || ni.Fingerprint != fp {
			t.Fatalf("%s before approval: %+v", n.name, ni)
		}
		a.must(200, "POST", "/api/v1/nodes/"+id+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: fp}, nil, a.etag("/api/v1/nodes/"+id))
		a.must(200, "POST", "/api/v1/nodes/"+id+"/assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, SiteID: site.ID, GroupIDs: []string{}},
			nil, a.etag("/api/v1/nodes/"+id))
		n.start(t)
	}
	for _, n := range []*host{nodeA, nodeB} {
		id := ids[n]
		waitFor(t, n.name+" online and in sync", 60*time.Second, func() (bool, string) {
			h := a.health(id)
			return h.Connectivity == apiv1.ConnOnline && h.InSync && h.Delivery == apiv1.DeliveryHeld, fmt.Sprintf("%+v", h)
		})
		waitFor(t, n.name+" node status ready", 30*time.Second, func() (bool, string) {
			code, out, _ := n.cli(t, "node", "status", "--config", n.cfg, "--json")
			return code == 0 && strings.Contains(out, `"ready": true`) && strings.Contains(out, `"snapshot_revision"`), out
		})
	}
	rec.step("nodes-enrolled", "invitations single use (replay rejected); nodes pending+held until fingerprint approval; both online, in sync, `node status` ready; delivery still held")

	// ---- Replication -----------------------------------------------------
	page := []byte("<!doctype html><h1>Eridian milestone 18</h1>\n")
	big := make([]byte, 6<<20+12345) // > one chunk, odd tail
	for i := range big {
		big[i] = byte((i*7919 + i/4096) % 251)
	}
	os.MkdirAll(filepath.Join(nodeA.share, "site"), 0o755)
	os.WriteFile(filepath.Join(nodeA.share, "site", "index.html"), page, 0o644)
	os.WriteFile(filepath.Join(nodeA.share, "big.bin"), big, 0o644)
	old := time.Now().Add(-time.Minute)
	os.Chtimes(filepath.Join(nodeA.share, "site", "index.html"), old, old)
	os.Chtimes(filepath.Join(nodeA.share, "big.bin"), old, old)
	os.MkdirAll(nodeB.share, 0o755)

	var sh apiv1.Share
	a.must(201, "POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web"}, &sh, nil)
	a.must(201, "PUT", "/api/v1/shares/"+sh.ID+"/members/"+ids[nodeA], apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: apiv1.ShareReadWrite, Path: nodeA.share}, nil, nil)
	a.must(201, "PUT", "/api/v1/shares/"+sh.ID+"/members/"+ids[nodeB], apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: apiv1.ShareReceiveOnly, Path: nodeB.share}, nil, nil)
	replStart := time.Now()
	waitFor(t, "replication to node-b", 120*time.Second, func() (bool, string) {
		gb, _ := os.ReadFile(filepath.Join(nodeB.share, "big.bin"))
		gp, _ := os.ReadFile(filepath.Join(nodeB.share, "site", "index.html"))
		return bytes.Equal(gb, big) && bytes.Equal(gp, page), fmt.Sprintf("big.bin %d/%d bytes", len(gb), len(big))
	})
	rec.metric("replication_seconds", time.Since(replStart).Seconds())
	rec.step("replicated", "share %s read_write on node-a, receive_only on node-b; big.bin (%d bytes, %s) and site/index.html identical on node-b in %.1fs",
		sh.ID, len(big), sum(big), time.Since(replStart).Seconds())

	// ---- Upload through the controller (contract v45) -------------------
	// The controller streams the file to the writing member (node-a, the
	// only one whose role sends changes) over its control link; node-a's
	// inventory picks it up at once and replication copies it to node-b.
	// A delete replicates the same way.
	note := []byte("uploaded through the controller\n")
	noteSum := sha256.Sum256(note)
	uploadStart := time.Now()
	var up apiv1.ShareFileUpload
	a.must(201, "PUT", "/api/v1/shares/"+sh.ID+"/files/uploads/note.txt", note, &up, nil)
	if up.MemberNodeID != ids[nodeA] || up.Size != int64(len(note)) || up.SHA256 != hex.EncodeToString(noteSum[:]) || up.Replaced {
		t.Fatalf("upload: %+v", up)
	}
	if b, _ := os.ReadFile(filepath.Join(nodeA.share, "uploads", "note.txt")); !bytes.Equal(b, note) {
		t.Fatalf("node-a copy %q", b)
	}
	waitFor(t, "uploaded file on node-b", 60*time.Second, func() (bool, string) {
		b, err := os.ReadFile(filepath.Join(nodeB.share, "uploads", "note.txt"))
		return bytes.Equal(b, note), fmt.Sprint(err)
	})
	rec.metric("upload_replication_seconds", time.Since(uploadStart).Seconds())
	// And back (contract v46): the file is listed and downloaded.
	waitFor(t, "uploaded file listed", 60*time.Second, func() (bool, string) {
		var l apiv1.ShareFileList
		a.must(200, "GET", "/api/v1/shares/"+sh.ID+"/file-list?folder=uploads", nil, &l, nil)
		return len(l.Items) == 1 && l.Items[0].Path == "uploads/note.txt" && l.Items[0].SHA256 == up.SHA256, fmt.Sprintf("%+v", l)
	})
	if st, b, h, err := a.call("GET", "/api/v1/shares/"+sh.ID+"/files/uploads/note.txt", nil, nil); err != nil || st != 200 || !bytes.Equal(b, note) ||
		h.Get(apiv1.HeaderShareFileSHA256) != up.SHA256 {
		t.Fatalf("download: %d %q %v %v", st, b, h, err)
	}
	var del apiv1.ShareFileDelete
	a.must(200, "DELETE", "/api/v1/shares/"+sh.ID+"/files/uploads/note.txt", nil, &del, nil)
	waitFor(t, "deletion on node-b", 60*time.Second, func() (bool, string) {
		_, err := os.Stat(filepath.Join(nodeB.share, "uploads", "note.txt"))
		return os.IsNotExist(err), fmt.Sprint(err)
	})
	rec.step("uploaded", "PUT /api/v1/shares/%s/files/uploads/note.txt wrote %d bytes on node-a (sha256 %s), replicated to node-b; DELETE replicated too (%.1fs)",
		sh.ID, len(note), up.SHA256, time.Since(uploadStart).Seconds())
	// ---- Publication -----------------------------------------------------
	const zoneHost, edgeDomain = "sfo.cdn.example.test", "cdn.example.test"
	var sv apiv1.Service
	a.must(201, "POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "web", Domains: []string{"www.example.test"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: sh.ID},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{site.ID}}, IndexDocument: "index.html"}, &sv, nil)
	var z apiv1.ZoneRoute
	a.must(201, "POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: site.ID,
		Hostname: zoneHost, EdgeDomain: edgeDomain, LookupNodeIDs: []string{ids[nodeA], ids[nodeB]}}, &z, nil)

	dns := &resolver{names: map[string]string{}, dialed: map[string]int{}}
	for _, n := range []*host{nodeA, nodeB} {
		dns.set(hostnames[n]+"."+edgeDomain, addrs[n].edge)
	}
	// Held edges are never selected: each lookup answers 503.
	for _, n := range []*host{nodeA, nodeB} {
		waitFor(t, n.name+" lookup answers 503 for held edges", 60*time.Second, func() (bool, string) {
			r := dns.fetch(zoneHost, addrs[n].lookup, "/site/index.html", nil)
			return r.err == nil && r.lookupStatus == 503 && r.location == "", r.String()
		})
	}
	rec.step("held-not-served", "service %s and zone %s (lookups node-a, node-b) published; both lookups answer 503 while edges are held", sv.ID, z.ID)

	for _, n := range []*host{nodeA, nodeB} {
		a.must(200, "POST", "/api/v1/nodes/"+ids[n]+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive},
			nil, a.etag("/api/v1/nodes/"+ids[n]))
	}
	edgeOf := func(loc string) *host {
		u, err := url.Parse(loc)
		if err != nil {
			return nil
		}
		for _, n := range []*host{nodeA, nodeB} {
			if u.Hostname() == hostnames[n]+"."+edgeDomain {
				return n
			}
		}
		return nil
	}
	deliverStart := time.Now()
	served := map[*host]bool{}
	for _, n := range []*host{nodeA, nodeB} {
		var r fetchResult
		waitFor(t, n.name+" lookup redirects and edge serves big.bin", 60*time.Second, func() (bool, string) {
			r = dns.fetch(zoneHost, addrs[n].lookup, "/big.bin", nil)
			return r.err == nil && r.lookupStatus == 307 && r.status == 200 && bytes.Equal(r.body, big), r.String()
		})
		e := edgeOf(r.location)
		if e == nil || r.finalAddr != addrs[e].edge {
			t.Fatalf("redirect target %q answered from %s", r.location, r.finalAddr)
		}
		served[e] = true
		rg := dns.fetch(zoneHost, addrs[n].lookup, "/big.bin", map[string]string{"Range": "bytes=1000-1999"})
		if rg.status != 206 || !bytes.Equal(rg.body, big[1000:2000]) {
			t.Fatalf("range via %s: %s", n.name, rg)
		}
		ix := dns.fetch(zoneHost, addrs[n].lookup, "/site/", nil)
		if ix.status != 200 || !bytes.Equal(ix.body, page) {
			t.Fatalf("index document via %s: %s", n.name, ix)
		}
		rec.step("delivered-via-"+n.name+"-lookup", "GET http://%s/big.bin -> 307 %s -> 200 from %s, %d bytes, %s == source; Range 1000-1999 -> 206 exact; /site/ -> index.html",
			zoneHost, r.location, r.finalAddr, len(r.body), sum(r.body))
	}
	rec.metric("first_delivery_after_release_seconds", time.Since(deliverStart).Seconds())
	routeTest := func(lookupID, path string) apiv1.RouteTest {
		var rt apiv1.RouteTest
		a.must(200, "POST", "/api/v1/zones/"+z.ID+"/test", apiv1.RouteTestRequest{Schema: apiv1.SchemaRouteTestRequest, Path: path, LookupNodeID: lookupID}, &rt, nil)
		return rt
	}
	var selected *host
	for _, n := range []*host{nodeA, nodeB} {
		rt := routeTest(ids[n], "/site/index.html")
		if rt.Outcome != apiv1.RouteTestServed || rt.Lookup.Status != 307 || rt.Edge == nil || rt.Edge.SHA256 != sum(page) || rt.Trace == nil {
			t.Fatalf("route test via %s: %+v edge %+v", n.name, rt, rt.Edge)
		}
		if n == nodeA {
			for _, m := range []*host{nodeA, nodeB} {
				if ids[m] == rt.Trace.SelectedNodeID {
					selected = m
				}
			}
		}
		rec.step("route-test-via-"+n.name, "controller route test: lookup %s 307 -> edge %s 200 %s (selected %s, strategy %s)",
			rt.Lookup.Address, rt.Edge.Address, rt.Edge.SHA256, rt.Trace.SelectedNodeID, z.Strategy)
	}
	if selected == nil {
		t.Fatal("route test selected no known node")
	}
	for addr := range dns.dialed {
		if addr == apiAddr || addr == nodeListen {
			t.Fatalf("client content traffic reached the controller at %s", addr)
		}
	}
	rec.metric("edges_seen_serving", len(served))

	// ---- Failover --------------------------------------------------------
	survivor := nodeA
	if selected == nodeA {
		survivor = nodeB
	}
	killedAt := time.Now()
	code = selected.stop(false)
	rec.step("selected-node-killed", "%s (%s) selected by the route test was SIGKILLed (exit %d); clients now use the %s lookup",
		selected.name, ids[selected], code, survivor.name)
	// Failover is complete once the surviving lookup sends every request to
	// the surviving edge: 20 consecutive good answers (~5s). Until then a
	// lookup may still redirect to the dead edge, but only until its next
	// status probe (every 5s ±10%) fails: an edge whose latest probe failed
	// is passed over at once while another edge is eligible (card 18b).
	var failures []string
	var okDuring, badDuring, streak int
	var streakStart time.Time
	waitFor(t, "stable failover to "+survivor.name, 60*time.Second, func() (bool, string) {
		r := dns.fetch(zoneHost, addrs[survivor].lookup, "/site/index.html", nil)
		ok := r.err == nil && r.lookupStatus == 307 && edgeOf(r.location) == survivor && r.status == 200 && bytes.Equal(r.body, page)
		if !ok {
			badDuring++
			okDuring += streak
			streak = 0
			if len(failures) < 40 {
				failures = append(failures, fmt.Sprintf("%.1fs %s", time.Since(killedAt).Seconds(), r))
			}
			return false, r.String()
		}
		if streak == 0 {
			streakStart = time.Now()
		}
		streak++
		return streak >= 20, r.String()
	})
	failover := streakStart.Sub(killedAt)
	final := dns.fetch(zoneHost, addrs[survivor].lookup, "/big.bin", nil)
	if final.status != 200 || !bytes.Equal(final.body, big) || edgeOf(final.location) != survivor {
		t.Fatalf("big.bin after failover: %s", final)
	}
	if failover > 8*time.Second {
		t.Errorf("failover took %s, want <= 8s (one probe interval 5.5s + probe time)", failover)
	}
	rec.metric("failover_seconds", failover.Seconds())
	rec.metric("failover_redirects_to_dead_edge", badDuring)
	rec.metric("failover_good_answers_before_stable", okDuring)
	first, last := "none", "none"
	if len(failures) > 0 {
		first, last = failures[0], failures[len(failures)-1]
	}
	rec.step("failover", "stable after %.1fs: every request via the %s lookup -> 307 %s -> identical bytes (big.bin %s); before that %d client requests failed (redirected to the dead edge) and %d were good; first failure: %s; last failure: %s",
		failover.Seconds(), survivor.name, final.location, sum(final.body), badDuring, okDuring, first, last)
	if rt := routeTest(ids[selected], "/site/index.html"); rt.Outcome != apiv1.RouteTestLookupUnreachable {
		t.Fatalf("route test through the dead lookup: %+v", rt)
	}
	if rt := routeTest(ids[survivor], "/site/index.html"); rt.Outcome != apiv1.RouteTestServed || rt.Trace.SelectedNodeID != ids[survivor] {
		t.Fatalf("route test through survivor: %+v", rt)
	}
	staleMsg := waitFor(t, "controller marks the killed node not online", 120*time.Second, func() (bool, string) {
		h := a.health(ids[selected])
		return h.Connectivity != apiv1.ConnOnline && !h.Eligible, fmt.Sprintf("connectivity=%s eligible=%v", h.Connectivity, h.Eligible)
	})
	rec.metric("controller_detects_loss_seconds", time.Since(killedAt).Seconds())
	rec.step("controller-sees-loss", "%s after %.1fs; route test via dead lookup = lookup_unreachable, via survivor = served by %s",
		staleMsg, time.Since(killedAt).Seconds(), survivor.name)

	// ---- Controller restart ---------------------------------------------
	if code := ctl.stop(true); code != 0 {
		t.Fatalf("controller SIGTERM exit %d", code)
	}
	if r := dns.fetch(zoneHost, addrs[survivor].lookup, "/big.bin", nil); r.status != 200 || !bytes.Equal(r.body, big) || edgeOf(r.location) != survivor {
		t.Fatalf("delivery with controller down: %s", r)
	}
	rec.step("controller-stopped", "SIGTERM exit 0; delivery continues without the controller: %s lookup -> %s edge, bytes identical", survivor.name, survivor.name)
	restartedAt := time.Now()
	ctl.start(t)
	waitHealthz()
	var cur apiv1.Session
	a.must(200, "GET", "/api/v1/session", nil, &cur, nil) // the browser session survived
	if code, b, _, _ := a.call("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(tok)),
		Email: "intruder@example.test", DisplayName: "X", Password: "another long password"}, nil); code == 201 {
		t.Fatalf("bootstrap accepted again after restart: %s", b)
	}
	jar2, _ := cookiejar.New(nil)
	a2 := &api{t: t, base: a.base, hc: &http.Client{Jar: jar2, Timeout: 30 * time.Second}}
	var s2 apiv1.Session
	a2.must(201, "POST", "/api/v1/session", apiv1.Login{Schema: apiv1.SchemaLogin, Email: email, Password: password}, &s2, nil)
	a2.csrf = s2.CSRFToken
	for _, n := range []*host{nodeA, nodeB} {
		var ni apiv1.NodeIdentity
		a2.must(200, "GET", "/api/v1/nodes/"+ids[n], nil, &ni, nil)
		if ni.Membership != apiv1.MembershipApproved || ni.Delivery != apiv1.DeliveryActive || ni.SiteID != site.ID {
			t.Fatalf("%s after restart: %+v", n.name, ni)
		}
	}
	var sh2 apiv1.Share
	a2.must(200, "GET", "/api/v1/shares/"+sh.ID, nil, &sh2, nil)
	var sv2 apiv1.Service
	a2.must(200, "GET", "/api/v1/services/"+sv.ID, nil, &sv2, nil)
	var z2 apiv1.ZoneRoute
	a2.must(200, "GET", "/api/v1/zones/"+z.ID, nil, &z2, nil)
	if len(z2.LookupNodeIDs) != 2 || z2.Hostname != zoneHost || sv2.Origin.ShareID != sh.ID {
		t.Fatalf("published config after restart: zone %+v service %+v", z2, sv2)
	}
	// A heartbeat received by the new controller process proves the
	// reconnect (stored health from before the restart does not).
	waitFor(t, survivor.name+" reconnects in sync", 90*time.Second, func() (bool, string) {
		h := a2.health(ids[survivor])
		return h.Connectivity == apiv1.ConnOnline && h.InSync && h.LastHeartbeatAt != nil && h.LastHeartbeatAt.After(restartedAt), fmt.Sprintf("%+v", h)
	})
	rec.metric("reconnect_after_controller_restart_seconds", time.Since(restartedAt).Seconds())
	if rt := routeTest(ids[survivor], "/site/index.html"); rt.Outcome != apiv1.RouteTestServed || rt.Edge.SHA256 != sum(page) {
		t.Fatalf("route test after controller restart: %+v", rt)
	}
	rec.step("controller-restarted", "same data dir: existing session still valid, owner login works, bootstrap stays consumed, both nodes approved/active in SFO, share %s, service %s, zone %s intact; %s reconnected in sync; route test served",
		sh.ID, sv.ID, z.ID, survivor.name)

	// ---- Rejoin ----------------------------------------------------------
	rejoinAt := time.Now()
	selected.start(t)
	waitFor(t, selected.name+" rejoins", 90*time.Second, func() (bool, string) {
		h := a2.health(ids[selected])
		return h.Connectivity == apiv1.ConnOnline && h.InSync && h.Eligible && h.AgentStartedAt != nil && h.AgentStartedAt.After(rejoinAt.Add(-time.Second)) &&
			h.LastHeartbeatAt != nil && h.LastHeartbeatAt.After(rejoinAt), fmt.Sprintf("%+v", h)
	})
	rec.metric("rejoin_seconds", time.Since(rejoinAt).Seconds())
	waitFor(t, selected.name+" lookup serves again", 60*time.Second, func() (bool, string) {
		r := dns.fetch(zoneHost, addrs[selected].lookup, "/big.bin", nil)
		return r.status == 200 && bytes.Equal(r.body, big), r.String()
	})
	rec.step("killed-node-rejoined", "%s restarted from its data dir without re-enrolling: online, in sync, eligible; its lookup serves identical bytes", selected.name)

	for _, h := range []*host{nodeA, nodeB, ctl} {
		if code := h.stop(true); code != 0 {
			t.Errorf("%s SIGTERM exit %d", h.name, code)
		}
	}
	rec.step("shutdown", "all processes exited 0 on SIGTERM")
}

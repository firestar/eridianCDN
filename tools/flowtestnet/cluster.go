//go:build linux

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/certs/acmetest"
	"eridian/internal/geoip/mmdbtest"
)

// tb lets the test CA and ACME server run outside go test.
type tb struct{}

func (tb) Helper()           {}
func (tb) Cleanup(f func())  { testServers = append(testServers, f) }
func (tb) Fatal(args ...any) { panic(fatal{fmt.Sprint(args...)}) }

// testServers closes what the test packages started.
var testServers []func()

// fatal aborts the run (setup failure); main still stops every process.
type fatal struct{ msg string }

func must(err error) {
	if err != nil {
		panic(fatal{err.Error()})
	}
}

// proc is one `eridian run` process.
type proc struct {
	name, cfg string
	bin       string   // "": the cluster's binary
	env       []string // added to the runner's environment (flow 19)
	cmd       *exec.Cmd
	done      chan struct{}
}

type node struct {
	proc
	site                    string
	peer, http, https, quic string
	edge                    bool
	extra                   bool // added by flow 18: not in edges() and lookups()
	id                      string
}

type cluster struct {
	dir, bin   string
	ports      []int // free ones
	api        string
	nodeListen string
	geoURL     string
	share      string // web-assets
	ctl        proc
	nodes      []*node
	byName     map[string]*node
	owner      *client
	sites      map[string]apiv1.Site
	ca         *acmetest.CA // signs imported certificates
	acme       *acmetest.Server
	roots      *x509.CertPool
	closers    []func()
	origin     string

	web, short, secure, media apiv1.Service
	webZone, shortZone        apiv1.ZoneRoute
	mediaZone, globalZone     apiv1.ZoneRoute
	webCert, secureCert       apiv1.Certificate
	cert18                    apiv1.Certificate // flow 18
	// lastChange is when the runner last changed cluster configuration.
	lastChange time.Time
	// dns is flow 19's lab (fake parent zone, DNS provider mock).
	dns *dnsLab
}

func (c *cluster) start(p *proc) {
	f, err := os.OpenFile(filepath.Join(c.dir, p.name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	must(err)
	bin := p.bin
	if bin == "" {
		bin = c.bin
	}
	p.cmd = exec.Command(bin, "run", "--config", p.cfg)
	if len(p.env) > 0 {
		p.cmd.Env = append(os.Environ(), p.env...)
	}
	p.cmd.Stdout, p.cmd.Stderr = f, f
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	must(p.cmd.Start())
	p.done = make(chan struct{})
	go func(cmd *exec.Cmd, done chan struct{}) { cmd.Wait(); f.Close(); close(done) }(p.cmd, p.done)
}

// kill ends the process at once (SIGKILL), like a crash.
func (p *proc) kill() {
	if p.cmd == nil {
		return
	}
	p.cmd.Process.Signal(syscall.SIGKILL)
	<-p.done
	p.cmd = nil
}

// stop asks for a graceful exit, then kills.
func (p *proc) stop() {
	if p.cmd == nil {
		return
	}
	p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
		p.cmd = nil
	case <-time.After(10 * time.Second):
		p.kill()
	}
}

func (c *cluster) stopAll() {
	for _, n := range c.nodes {
		if n.cmd != nil {
			n.cmd.Process.Signal(syscall.SIGCONT)
		}
		n.stop()
	}
	c.ctl.stop()
	for _, f := range append(c.closers, testServers...) {
		f()
	}
	c.closers, testServers = nil, nil
}

func (c *cluster) edges() []*node {
	var out []*node
	for _, n := range c.nodes {
		if n.edge && !n.extra {
			out = append(out, n)
		}
	}
	return out
}

func (c *cluster) lookups() []*node {
	var out []*node
	for _, n := range c.nodes {
		if !n.edge && !n.extra {
			out = append(out, n)
		}
	}
	return out
}

func writeJSON(path string, v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	must(os.WriteFile(path, b, 0o600))
}

const (
	ownerEmail = "owner@flow.test"
	password   = "flow-fixture-password" // fixture only
	bigSize    = 48 << 20
)

// setup starts the controller, four edges and two lookups and publishes
// the services and zones every flow uses.
func setup(dir, bin string, ports []int) *cluster {
	c := &cluster{dir: dir, bin: bin, ports: ports, byName: map[string]*node{}, sites: map[string]apiv1.Site{}}
	cur = c
	must(os.RemoveAll(dir))
	must(os.MkdirAll(dir, 0o700))
	var fixed [5]string
	for i := range fixed {
		fixed[i] = c.nextAddr()
	}
	addr := func(i int) string { return fixed[i] }
	c.nodeListen = addr(1)
	c.api, c.origin = "http://"+addr(0), "http://"+addr(4)
	stopOrigin := startOrigin(addr(4), filepath.Join(dir, "origin.log"))
	stopGeo := startGeoDB(addr(3))
	c.closers = append(c.closers, stopOrigin, stopGeo)
	c.ca = acmetest.NewCA(tb{}, "Flow test CA")
	c.acme = acmetest.NewOn(tb{}, addr(2))
	c.acme.Fetch = func(domain, path string) (string, error) {
		// The CA fetches http://<domain>/ on port 80: DNS points it at the
		// first edge.
		r := do(request{addr: c.byName["sfo-edge-01"].http, host: domain, path: path})
		if r.err != nil {
			return "", r.err
		}
		if r.status != 200 {
			return "", fmt.Errorf("HTTP %d", r.status)
		}
		return r.body, nil
	}
	c.roots = c.ca.Pool()
	c.roots.AddCert(c.acme.CA.Cert)
	roots = c.roots

	nets := []string{"127.0.0.0/8"}
	c.ctl = proc{name: "controller", cfg: filepath.Join(dir, "controller.json")}
	writeJSON(c.ctl.cfg, map[string]any{"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": filepath.Join(dir, "controller"),
		"log": map[string]string{"level": "info"}, "controller": map[string]any{"listen": addr(0), "node_listen": addr(1), "public_url": c.api,
			"allow_origin_networks": nets, "acme": map[string]any{"directory_url": c.acme.URL(), "accept_terms": true, "email": "ops@flow.test"}}})
	for _, s := range []struct {
		name, site string
		edge       bool
	}{{"sfo-edge-01", "SFO", true}, {"sfo-edge-02", "SFO", true}, {"lax-edge-01", "LAX", true}, {"fra-edge-01", "FRA", true},
		{"sfo-lookup-01", "SFO", false}, {"sfo-lookup-02", "SFO", false}} {
		c.configure(s.name, s.site, s.edge)
	}

	src := filepath.Join(dir, "sfo-edge-01-share")
	for p, body := range map[string]string{"index.html": "<h1>flow test</h1>\n", "docs/guide.txt": "guide\n", "a b/file one.txt": "spaces\n",
		"big.bin": strings.Repeat("0123456789abcde\n", bigSize/16)} {
		f := filepath.Join(src, filepath.FromSlash(p))
		must(os.MkdirAll(filepath.Dir(f), 0o755))
		must(os.WriteFile(f, []byte(body), 0o644))
		old := time.Now().Add(-time.Minute)
		must(os.Chtimes(f, old, old))
	}

	if beforeController != nil {
		beforeController(c) // flow 19: lab controller, DNS provider mock
	}
	c.start(&c.ctl)
	c.waitController()
	c.owner = newClient(c.api)
	token, err := os.ReadFile(filepath.Join(dir, "controller", "controller", auth.TokenFileName))
	must(err)
	var sess apiv1.Session
	c.owner.must("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: ownerEmail, DisplayName: "Flow Owner", Password: password}, &sess)
	c.owner.csrf = sess.CSRFToken
	var w apiv1.SetupWizard
	c.owner.must("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Flow test"}, &w)
	c.owner.mustRev("POST", "/api/v1/setup/complete", w.Revision, apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, nil)

	for _, s := range []struct {
		name     string
		lat, lon float64
	}{{"SFO", 37.62, -122.38}, {"LAX", 33.94, -118.41}, {"FRA", 50.03, 8.57}} {
		var site apiv1.Site
		c.owner.must("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: s.name, Latitude: &s.lat, Longitude: &s.lon}, &site)
		c.sites[s.name] = site
	}
	for _, n := range c.nodes {
		c.join(n)
	}

	var sh apiv1.Share
	c.owner.must("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web-assets"}, &sh)
	c.share = sh.ID
	for i, n := range c.edges() {
		role := apiv1.ShareReceiveOnly
		if i == 0 {
			role = apiv1.ShareReadWrite
		}
		c.member(sh.ID, n, role, "share")
	}
	c.geoURL = "http://" + addr(3) + "/dbip-city-lite-{year}-{month}.mmdb.gz"
	c.geoSettings(c.geoURL)

	c.webCert = c.importCert("web", webNames...)
	c.owner.must("POST", "/api/v1/certificates", apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "secure", Source: apiv1.CertificateManaged,
		Domains: []string{"secure.flow.test"}}, &c.secureCert)

	both := []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}
	httpOnly := both[:1]
	c.web = c.service(apiv1.ServiceRequest{Name: "web", Domains: []string{"www.flow.test"}, Listeners: both, IndexDocument: "index.html",
		Origin: apiv1.ServiceOrigin{ShareID: sh.ID}, TLS: &apiv1.ServiceTLS{CertificateID: c.webCert.ID, HTTP2: true, HTTP3: true}})
	c.short = c.service(apiv1.ServiceRequest{Name: "short", Domains: []string{"short.flow.test"}, Listeners: httpOnly, PolicyTTLSeconds: apiv1.MinPolicyTTL,
		Origin: c.proxyOrigin("/short"), Cache: &apiv1.CachePolicy{DefaultTTLSeconds: 60}})
	c.media = c.service(apiv1.ServiceRequest{Name: "media", Domains: []string{"media.flow.test"}, Listeners: httpOnly,
		Origin: c.proxyOrigin("/media"), Cache: &apiv1.CachePolicy{DefaultTTLSeconds: 60}})
	// http only first: the managed certificate is validated through the
	// edges that serve the domain, then https is turned on.
	c.secure = c.service(apiv1.ServiceRequest{Name: "secure", Domains: []string{"secure.flow.test"}, Listeners: httpOnly,
		Origin: c.proxyOrigin("/secure"), Cache: &apiv1.CachePolicy{DefaultTTLSeconds: 60}})
	if !waitFor(90*time.Second, func() bool {
		c.owner.must("GET", "/api/v1/certificates/"+c.secureCert.ID, nil, &c.secureCert)
		return c.secureCert.State == apiv1.CertificateActive
	}) {
		must(fmt.Errorf("managed certificate not issued: %+v", c.secureCert.Renewal))
	}
	c.owner.mustRev("PUT", "/api/v1/services/"+c.secure.ID, c.secure.Revision, apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "secure",
		Domains: c.secure.Domains, Listeners: both, Origin: c.secure.Origin, Cache: c.secure.Cache, Targets: c.secure.Targets,
		TLS: &apiv1.ServiceTLS{CertificateID: c.secureCert.ID, RedirectHTTP: true, HTTP2: true, HTTP3: true}}, &c.secure)

	c.webZone = c.zone(c.web, "sfo.cdn.flow.test", "cdn.flow.test")
	c.shortZone = c.zone(c.short, "sfo.short.flow.test", "short.flow.test")
	c.mediaZone = c.zone(c.media, "sfo.media.flow.test", "media.flow.test")
	c.owner.must("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: c.web.ID, Scope: apiv1.ZoneScopeGlobal,
		Hostname: "global.cdn.flow.test", EdgeDomain: "cdn.flow.test", LookupNodeIDs: c.lookupIDs()}, &c.globalZone)
	c.changed()
	return c
}

// nextAddr is a free address of the run's port range.
func (c *cluster) nextAddr() string {
	if len(c.ports) == 0 {
		must(errors.New("the port range is used up"))
	}
	p := c.ports[0]
	c.ports = c.ports[1:]
	return fmt.Sprintf("127.0.0.1:%d", p)
}

// configure writes the config of a new node.
func (c *cluster) configure(name, site string, edge bool) *node {
	n := &node{proc: proc{name: name, cfg: filepath.Join(c.dir, name+".json")}, site: site, edge: edge, peer: c.nextAddr(), http: c.nextAddr(), https: c.nextAddr()}
	n.quic = n.https
	cfg := map[string]any{"schema": "eridian.config/v1", "data_dir": n.data(c), "log": map[string]string{"level": "info"},
		"controller_url": "https://" + c.nodeListen, "shutdown_timeout": "5s"}
	if edge {
		cfg["roles"] = []string{"agent", "edge"}
		cfg["agent"] = map[string]any{"listen": n.peer, "scan_interval": "10s"}
		cfg["edge"] = map[string]any{"listen": n.http, "tls_listen": n.https, "quic_listen": n.quic, "allow_origin_networks": []string{"127.0.0.0/8"}}
	} else {
		cfg["roles"] = []string{"lookup"}
		cfg["lookup"] = map[string]any{"listen": n.http, "tls_listen": n.https}
	}
	writeJSON(n.cfg, cfg)
	c.nodes, c.byName[n.name] = append(c.nodes, n), n
	return n
}

func (n *node) data(c *cluster) string { return filepath.Join(c.dir, n.name) }

var idRe, fpRe = regexp.MustCompile(`node_[0-9a-z]{26}`), regexp.MustCompile(`sha256:[0-9a-f]{64}`)

// join enrolls, approves and starts a configured node.
func (c *cluster) join(n *node) {
	bin := n.bin
	if bin == "" {
		bin = c.bin
	}
	var inv apiv1.Invitation
	c.owner.must("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: n.name}, &inv)
	out, err := exec.Command(bin, "enroll", "--config", n.cfg, "--token", inv.Token, "--hostname", n.name).CombinedOutput()
	if err != nil {
		must(fmt.Errorf("enroll %s: %v %s", n.name, err, out))
	}
	n.id = idRe.FindString(string(out))
	c.nodeOp(n, "approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: fpRe.FindString(string(out))})
	c.nodeOp(n, "assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, SiteID: c.sites[n.site].ID, GroupIDs: []string{}})
	if n.edge {
		c.delivery(n, apiv1.DeliveryActive)
	}
	c.start(&n.proc)
}

// member adds n to a share, with its folder <node>-<folder>.
func (c *cluster) member(share string, n *node, role apiv1.ShareRole, folder string) {
	c.owner.must("PUT", "/api/v1/shares/"+share+"/members/"+n.id, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest, Role: role,
		Path: filepath.Join(c.dir, n.name+"-"+folder)}, nil)
}

var webNames = []string{"www.flow.test", "*.cdn.flow.test"}

func (c *cluster) changed() { c.lastChange = time.Now() }

func (c *cluster) lookupIDs() []string {
	var ids []string
	for _, n := range c.lookups() {
		ids = append(ids, n.id)
	}
	return ids
}

func (c *cluster) proxyOrigin(path string) apiv1.ServiceOrigin {
	return apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "origin", Kind: apiv1.EndpointUpstream, URL: c.origin + path}}}
}

func (c *cluster) allSites() apiv1.ServiceTargets {
	return apiv1.ServiceTargets{SiteIDs: []string{c.sites["SFO"].ID, c.sites["LAX"].ID, c.sites["FRA"].ID}}
}

func (c *cluster) service(r apiv1.ServiceRequest) apiv1.Service {
	r.Schema, r.Targets = apiv1.SchemaServiceRequest, c.allSites()
	var sv apiv1.Service
	c.owner.must("POST", "/api/v1/services", r, &sv)
	c.changed()
	return sv
}

func (c *cluster) zone(sv apiv1.Service, host, edgeDomain string) apiv1.ZoneRoute {
	var z apiv1.ZoneRoute
	c.owner.must("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: c.sites["SFO"].ID,
		Hostname: host, EdgeDomain: edgeDomain, LookupNodeIDs: c.lookupIDs(), Strategy: apiv1.StrategyWeightedRoundRobin,
		FallbackSiteID: c.sites["LAX"].ID}, &z)
	c.changed()
	return z
}

func (c *cluster) importCert(name string, dns ...string) apiv1.Certificate {
	chain, key := c.ca.Pair(tb{}, time.Now().Add(-time.Hour), 60*24*time.Hour, dns...)
	var crt apiv1.Certificate
	c.owner.must("POST", "/api/v1/certificates", apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: name, Source: apiv1.CertificateImported,
		CertificatePEM: chain, PrivateKeyPEM: key}, &crt)
	return crt
}

// nodeOp runs a node action with the node's current revision.
func (c *cluster) nodeOp(n *node, action string, body any) {
	var ni apiv1.NodeIdentity
	c.owner.must("GET", "/api/v1/nodes/"+n.id, nil, &ni)
	c.owner.mustRev("POST", "/api/v1/nodes/"+n.id+"/"+action, ni.Revision, body, nil)
	c.changed()
}

func (c *cluster) delivery(n *node, d apiv1.DeliveryState) {
	c.nodeOp(n, "delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: d, Reason: "flow test"})
}

func (c *cluster) maintenance(n *node, on bool) {
	c.nodeOp(n, "maintenance", apiv1.NodeMaintenance{Schema: apiv1.SchemaNodeMaintenance, Maintenance: on, Reason: "flow test"})
}

func (c *cluster) geoSettings(tmpl string) {
	var cur struct {
		Current apiv1.SettingsDocument `json:"current"`
	}
	c.owner.must("GET", "/api/v1/settings/cluster", nil, &cur)
	vals := map[string]json.RawMessage{}
	for k, v := range cur.Current.Values {
		vals[k] = v
	}
	vals["geoip.url_template"], _ = json.Marshal(tmpl)
	c.owner.mustRev("PUT", "/api/v1/settings/cluster", cur.Current.Revision, apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument,
		Scope: apiv1.SettingsScopeCluster, Values: vals, Note: "flow test"}, nil)
}

func (c *cluster) waitController() {
	if !waitFor(30*time.Second, func() bool {
		res, err := http.Get(c.api + "/healthz")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == 200
	}) {
		must(errors.New("controller did not become healthy"))
	}
}

// ---- API client ----

type client struct {
	base, csrf string
	bearer     string // an API credential instead of a session
	hc         *http.Client
}

func newClient(base string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{base: base, hc: &http.Client{Jar: jar, Timeout: time.Minute}}
}

// call sends one API request; rev > 0 adds If-Match.
func (c *client) call(method, path string, rev uint64, body, out any) (int, string) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if c.csrf != "" {
		req.Header.Set(apiv1.CSRFHeader, c.csrf)
	}
	if rev > 0 {
		req.Header.Set("If-Match", apiv1.ETag(rev))
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if what := secretIn(string(b)); what != "" && !strings.HasSuffix(path, "/signed-links") {
		leak("API answer %d to %s %s has a %s", res.StatusCode, method, path, what)
	}
	if out != nil && res.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			return 0, err.Error()
		}
	}
	return res.StatusCode, string(b)
}

func (c *client) mustRev(method, path string, rev uint64, body, out any) {
	if code, b := c.call(method, path, rev, body, out); code < 200 || code >= 300 {
		must(fmt.Errorf("%s %s: %d %s", method, path, code, b))
	}
}

func (c *client) must(method, path string, body, out any) { c.mustRev(method, path, 0, body, out) }

// ---- content client ----

var roots *x509.CertPool

// request is one content request sent to a fixed address, so no DNS is
// needed. sni defaults to host.
type request struct {
	addr, host, path string
	proto            string // "" http, h1, h2, h3 (over TLS)
	sni, method      string
	tr               http.RoundTripper // reuse a connection
	timeout          time.Duration
	hdr              []string // name, value, ...
	from             string   // source address, in 127.0.0.0/8
}

type response struct {
	err    error
	status int
	h      http.Header
	body   string
	proto  string
	fp     string // leaf certificate fingerprint
}

func (r response) String() string {
	if r.err != nil {
		return "error: " + r.err.Error()
	}
	b := r.body
	if len(b) > 160 {
		b = b[:160] + "..."
	}
	return fmt.Sprintf("%d %s %q", r.status, r.proto, strings.TrimSpace(b))
}

type closer interface{ CloseIdleConnections() }

func transport(proto, sni, addr string) http.RoundTripper { return transportFrom(proto, sni, addr, "") }

func transportFrom(proto, sni, addr, from string) http.RoundTripper {
	tc := &tls.Config{ServerName: sni, RootCAs: roots}
	if proto == "h3" {
		t := &http3.Transport{TLSClientConfig: tc}
		if from != "" {
			t.Dial = func(ctx context.Context, addr string, tc *tls.Config, qc *quic.Config) (*quic.Conn, error) {
				to, err := net.ResolveUDPAddr("udp4", addr)
				if err != nil {
					return nil, err
				}
				pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(from)})
				if err != nil {
					return nil, err
				}
				conn, err := quic.DialEarly(ctx, pc, to, tc, qc)
				if err != nil {
					pc.Close()
					return nil, err
				}
				context.AfterFunc(conn.Context(), func() { pc.Close() })
				return conn, nil
			}
		}
		return t
	}
	tr := &http.Transport{TLSClientConfig: tc, ForceAttemptHTTP2: proto == "h2", DisableCompression: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 3 * time.Second}
			if from != "" {
				d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(from)}
			}
			return d.DialContext(ctx, network, addr)
		}}
	if proto == "h1" {
		tc.NextProtos = []string{"http/1.1"}
	}
	return tr
}

func do(q request) response {
	scheme, method := "https", q.method
	if q.proto == "" {
		scheme = "http"
	}
	if method == "" {
		method = "GET"
	}
	req, err := http.NewRequest(method, scheme+"://"+q.addr+q.path, nil)
	if err != nil {
		return response{err: err}
	}
	req.Host = q.host
	for i := 0; i+1 < len(q.hdr); i += 2 {
		req.Header.Add(q.hdr[i], q.hdr[i+1])
	}
	return roundTrip(q, req)
}

// roundTrip sends req as it is.
func roundTrip(q request, req *http.Request) response {
	tr, sni := q.tr, q.sni
	if sni == "" {
		sni = q.host
	}
	if tr == nil {
		tr = transportFrom(q.proto, sni, q.addr, q.from)
		defer func() {
			if t, ok := tr.(*http3.Transport); ok {
				t.Close()
			} else {
				tr.(closer).CloseIdleConnections()
			}
		}()
	}
	if q.timeout == 0 {
		q.timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), q.timeout)
	defer cancel()
	res, err := tr.RoundTrip(req.WithContext(ctx))
	if err != nil {
		return response{err: err}
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	r := response{err: err, status: res.StatusCode, h: res.Header, body: string(b), proto: res.Proto}
	guardSecrets(&r)
	if res.TLS != nil && len(res.TLS.PeerCertificates) > 0 {
		s := sha256.Sum256(res.TLS.PeerCertificates[0].Raw)
		r.fp = hex.EncodeToString(s[:])
	}
	return r
}

func waitFor(d time.Duration, ok func() bool) bool {
	for deadline := time.Now().Add(d); ; time.Sleep(200 * time.Millisecond) {
		if ok() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// startGeoDB serves a tiny generated IP geolocation database.
func startGeoDB(addr string) (stop func()) {
	db, err := mmdbtest.Build(24, uint64(time.Now().Add(-48*time.Hour).Unix()),
		mmdbtest.City{Prefix: "203.0.113.0/24", Country: "DE", City: "Frankfurt", Latitude: 50.11, Longitude: 8.68},
		mmdbtest.City{Prefix: "192.0.2.0/24", Country: "US", City: "Los Angeles", Latitude: 34.05, Longitude: -118.24},
		// Addresses the runner can send from, for country rules.
		mmdbtest.City{Prefix: "127.0.1.0/24", Country: "DE"}, mmdbtest.City{Prefix: "127.0.2.0/24", Country: "FR"})
	must(err)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(db)
	must(zw.Close())
	ln, err := net.Listen("tcp", addr)
	must(err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.Write(gz.Bytes())
	})}
	go srv.Serve(ln)
	return func() { srv.Close() }
}

func logf(format string, args ...any) { log.Printf("     "+format, args...) }

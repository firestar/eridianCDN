// Package cloudtest is the shared harness of the provisioning tests and
// the cloud fixture (card PD2): a private controller with no inbound path
// at all (no node listener; the reach dialer is the only way it talks to
// nodes) and simulated cloud servers ("VMs") that run what a first-boot
// script sets up. The Installer stands in for SSH/WinRM: it checks the
// one-time credential and the pinned host identity exactly as a server
// would, verifies the copied package and starts an in-process node with a
// control listener the controller then dials to enroll it.
//
// It is for tests and fixtures only and must never be imported by
// cmd/eridian.
package cloudtest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/reach"
	"eridian/internal/store"
)

// TB is the part of testing.TB the harness needs (fixtures pass a
// logger-backed implementation).
type TB interface {
	Helper()
	Cleanup(func())
	Fatalf(format string, args ...any)
	Logf(format string, args ...any)
	TempDir() string
}

// Egress is the controller egress address of the harness.
const Egress = "198.51.100.7/32"

// Controller is a private controller for provisioning tests.
type Controller struct {
	T       TB
	Dir     string
	Store   *store.Store
	Enroll  *enroll.Service
	Reach   *reach.Service
	Dialer  *reach.Dialer
	VMs     *VMs
	Pkgs    *Packages
	CAPin   string
	Owner   apiv1.Actor
	cancel  context.CancelFunc
	stopped chan struct{}
}

// fakeControl satisfies reach.Control without a control service.
type fakeControl struct{}

func (fakeControl) ReachObserved(string) (control.ReachObservation, bool) {
	return control.ReachObservation{}, false
}

func (fakeControl) SetAssignment(context.Context, apiv1.Actor, string, uint64, apiv1.NodeAssignment) (apiv1.NodeIdentity, error) {
	return apiv1.NodeIdentity{}, nil
}

// NewController starts a store, enrollment, reach service and dialer.
// st may be nil (a new store in dir). Stop is registered as cleanup.
func NewController(t TB, dir string, st *store.Store, en *enroll.Service) *Controller {
	t.Helper()
	ctx := context.Background()
	c := &Controller{T: t, Dir: dir, stopped: make(chan struct{})}
	if st == nil {
		var err error
		if st, err = store.Open(ctx, filepath.Join(dir, store.FileName), store.Options{}); err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { st.Close() })
	}
	c.Store = st
	if en == nil {
		en = enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, "ca")})
		if err := en.Start(); err != nil {
			t.Fatalf("enroll: %v", err)
		}
	}
	c.Enroll = en
	pin, err := en.CAPin()
	if err != nil {
		t.Fatalf("ca pin: %v", err)
	}
	c.CAPin = pin
	mux := http.NewServeMux()
	en.NodeRoutes(mux)
	c.Dialer = &reach.Dialer{Cert: en.ControllerCertificate, Identify: en.IdentifyKey, Logger: Logger(t, "dialer")}
	c.Reach = reach.New(auth.Static(st), reach.Options{Enroll: en, Control: fakeControl{}, Dialer: c.Dialer,
		SyncEvery: 50 * time.Millisecond, Logger: Logger(t, "reach")})
	c.Dialer.Seen, c.Dialer.Handler = c.Reach.Seen, c.Reach.NodeHandler(mux)
	rctx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	var wg sync.WaitGroup
	for _, run := range []func(context.Context) error{c.Dialer.Run, c.Reach.Run} {
		wg.Add(1)
		go func() { defer wg.Done(); _ = run(rctx) }()
	}
	go func() { wg.Wait(); close(c.stopped) }()
	<-c.Dialer.Ready()
	c.VMs = NewVMs(t, filepath.Join(dir, "vms"), pin)
	c.Pkgs = NewPackages(t)
	c.Owner = apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	t.Cleanup(c.Stop)
	return c
}

// Stop stops the reach service, dialer and VMs.
func (c *Controller) Stop() {
	c.cancel()
	<-c.stopped
	c.VMs.Stop()
}

// Options fills the engine options PD2 needs: the VM installer, reach,
// CA pin, package store and bootstrap directories, the package server's
// client and short timeouts.
func (c *Controller) Options(o cloud.Options) cloud.Options {
	o.Installer, o.Reach, o.ControllerCA = c.VMs, reachAdapter{c.Reach}, c.Enroll.CAPin
	o.PackageDir, o.BootstrapDir = filepath.Join(c.Dir, "packages"), filepath.Join(c.Dir, "bootstrap")
	if o.HTTPClient == nil {
		o.HTTPClient = c.Pkgs.Client()
	}
	if o.ReachTimeout == 0 {
		o.ReachTimeout = 2 * time.Second
	}
	return o
}

// reachAdapter mirrors roles/controller.CloudReach (which tests outside
// that package cannot import).
type reachAdapter struct{ *reach.Service }

func (r reachAdapter) SetAddresses(ctx context.Context, actor apiv1.Actor, nodeID string, addrs []apiv1.ReachAddress) error {
	st, err := r.Status(ctx, nodeID)
	if err != nil {
		return err
	}
	_, err = r.Put(ctx, actor, apiv1.ReachScopeNode, nodeID, st.Record.Revision, apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest,
		Mode: apiv1.ReachControllerDials, Addresses: addrs})
	return err
}

// Logger logs to t.
func Logger(t TB, name string) *slog.Logger {
	return slog.New(slog.NewTextHandler(tw{t}, &slog.HandlerOptions{Level: slog.LevelInfo})).With("c", name)
}

type tw struct{ t TB }

func (w tw) Write(b []byte) (int, error) {
	w.t.Logf("%s", strings.TrimRight(string(b), "\n"))
	return len(b), nil
}

// ---- packages ----

// Packages serves package files over http on loopback.
type Packages struct {
	srv   *httptest.Server
	mu    sync.Mutex
	files map[string][]byte
	gets  int
}

// NewPackages starts the package server.
func NewPackages(t TB) *Packages {
	p := &Packages{files: map[string][]byte{}}
	p.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		b, ok := p.files[strings.TrimPrefix(r.URL.Path, "/")]
		if r.Method == http.MethodGet {
			p.gets++
		}
		p.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

// Client trusts the package server's certificate (https on loopback) and
// dials loopback only: the default egress probe and any other outside URL
// fail at once, so tests and fixtures never reach the internet.
func (p *Packages) Client() *http.Client {
	c := p.srv.Client()
	tr := c.Transport.(*http.Transport).Clone()
	var d net.Dialer
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if ip, perr := netip.ParseAddr(host); perr != nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("cloudtest: %s is not loopback; tests do not reach the internet", addr)
		}
		return d.DialContext(ctx, network, addr)
	}
	c.Transport = tr
	return c
}

// Add serves data as name and returns its URL and sha256.
func (p *Packages) Add(name string, data []byte) (url, sum string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.files[name] = data
	h := sha256.Sum256(data)
	return p.srv.URL + "/" + name, hex.EncodeToString(h[:])
}

// URL is where name would be served (it need not exist).
func (p *Packages) URL(name string) string { return p.srv.URL + "/" + name }

// Remove stops serving name.
func (p *Packages) Remove(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.files, name)
}

// Gets counts GET requests (downloads).
func (p *Packages) Gets() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gets
}

// ---- VMs ----

// VM is a simulated cloud server.
type VM struct {
	Address  string // what the provider reports
	OS       string // linux, windows
	Arch     string
	UserData string
	// What the first-boot script set up.
	AuthorizedKey ssh.PublicKey
	From          []string // sshd from= / Windows firewall scope
	Password      string
	CertPin       string
	HostKey       string // SSH host key fingerprint the server presents
	// Behaviour.
	Unreachable  bool   // nothing answers (firewall, no route)
	PresentKey   string // non-empty: the identity presented instead (MITM)
	Preinstalled bool   // Eridian is on the image
	Revoked      bool
	Installed    string // package name installed
	Fingerprint  string // node key
	Node         *Node
	// WebRedirect is the open_web port redirect the installer set up
	// (card PD5).
	WebRedirect *cloud.WebRedirect
	// v49: GeneratedHostKey is set when the first-boot data carried a
	// controller-made host key (HostKey is then its fingerprint).
	// RotateLies makes RotateHostKey report another key than the one the
	// server then presents; RotateFails makes it fail.
	GeneratedHostKey bool
	RotateLies       bool
	RotateFails      bool
	Rotations        int
	// HostFirewall is the host firewall the install reports opened (B9;
	// "": none on Linux, windows on Windows).
	HostFirewall string
}

// VMs is the Installer over simulated servers, keyed by address.
type VMs struct {
	t     TB
	dir   string
	caPin string
	mu    sync.Mutex
	vms   map[string]*VM
	// Egress is the source address the controller connects from.
	Egress   string
	installs int
}

var _ cloud.Installer = (*VMs)(nil)

// NewVMs returns an empty set.
func NewVMs(t TB, dir, caPin string) *VMs {
	return &VMs{t: t, dir: dir, caPin: caPin, vms: map[string]*VM{}, Egress: Egress}
}

var (
	keyLineRe = regexp.MustCompile(`(?m)^from="([^"]+)",[^ ]+ (ssh-ed25519 [A-Za-z0-9+/=]+)`)
	passRe    = regexp.MustCompile(`\$pass = '([^']+)'`)
	certRe    = regexp.MustCompile(`\$cer = '([A-Za-z0-9+/=]+)'`)
	srcRe     = regexp.MustCompile(`\$sources = @\(([^)]*)\)`)
	hostKeyRe = regexp.MustCompile(`(?s)<<'ERIDIAN_HOSTKEY_EOF'\n(.*?)\nERIDIAN_HOSTKEY_EOF`)
)

// Boot "runs" a first-boot script on a server at address: it reads the
// one-time credential and its allowed sources the way the script would
// install them, and gives the server an SSH host key. It returns the VM
// (tests may change its behaviour) and its console output.
func (v *VMs) Boot(address, os, userData string) (*VM, string) {
	vm := &VM{Address: address, OS: os, Arch: "amd64", UserData: userData}
	console := ""
	if os == "windows" {
		if m := passRe.FindStringSubmatch(userData); m != nil {
			vm.Password = m[1]
		}
		if m := certRe.FindStringSubmatch(userData); m != nil {
			der, _ := base64.StdEncoding.DecodeString(m[1])
			s := sha256.Sum256(der)
			vm.CertPin = "sha256:" + hex.EncodeToString(s[:])
		}
		if m := srcRe.FindStringSubmatch(userData); m != nil {
			for _, s := range strings.Split(m[1], ",") {
				vm.From = append(vm.From, strings.Trim(strings.TrimSpace(s), "'"))
			}
		}
	} else {
		if m := keyLineRe.FindStringSubmatch(userData); m != nil {
			vm.From = strings.Split(m[1], ",")
			vm.AuthorizedKey, _, _, _, _ = ssh.ParseAuthorizedKey([]byte(m[2]))
		}
		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		sp, _ := ssh.NewPublicKey(pub)
		vm.HostKey = ssh.FingerprintSHA256(sp)
		// v49: a controller-made host key replaces the image's own.
		if m := hostKeyRe.FindStringSubmatch(userData); m != nil {
			if signer, err := ssh.ParsePrivateKey([]byte(m[1])); err == nil {
				vm.HostKey, vm.GeneratedHostKey = ssh.FingerprintSHA256(signer.PublicKey()), true
			}
		}
		// Card B11: the first-boot data loads Eridian's own firewall; the
		// install then reports it as the server's host firewall.
		if strings.Contains(userData, "table inet "+cloud.HostFirewallTable+" {") {
			vm.HostFirewall = apiv1.HostFirewallEridian
		}
		console = "cloud-init: running user data\n" + cloud.HostKeysBegin + "\n" + vm.HostKey + "\n" + cloud.HostKeysEnd + "\n"
	}
	v.mu.Lock()
	v.vms[address] = vm
	v.mu.Unlock()
	return vm, console
}

// Get returns the VM at address.
func (v *VMs) Get(address string) *VM {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.vms[address]
}

// Set changes a VM under the lock.
func (v *VMs) Set(address string, fn func(vm *VM)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if vm := v.vms[address]; vm != nil {
		fn(vm)
	}
}

// Installs counts successful installs.
func (v *VMs) Installs() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.installs
}

// Stop stops every node.
func (v *VMs) Stop() {
	v.mu.Lock()
	var nodes []*Node
	for _, vm := range v.vms {
		if vm.Node != nil {
			nodes = append(nodes, vm.Node)
		}
	}
	v.mu.Unlock()
	for _, n := range nodes {
		n.Close()
	}
}

func (v *VMs) vm(addr string) (*VM, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	vm := v.vms[host]
	if vm == nil {
		return nil, fmt.Errorf("dial tcp %s: connect: connection refused", addr)
	}
	if vm.Unreachable || !slices.Contains(vm.From, v.Egress) {
		return nil, fmt.Errorf("dial tcp %s: i/o timeout", addr)
	}
	return vm, nil
}

func (vm *VM) presented() string {
	switch {
	case vm.PresentKey != "":
		return vm.PresentKey
	case vm.OS == "windows":
		return vm.CertPin
	}
	return vm.HostKey
}

// Probe implements cloud.Installer.
func (v *VMs) Probe(ctx context.Context, t cloud.InstallTarget) (string, error) {
	vm, err := v.vm(t.Address)
	if err != nil {
		return "", apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot reach "+t.Address)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return vm.presented(), nil
}

// login checks the pinned identity and the bootstrap credential.
func (v *VMs) login(t cloud.InstallTarget) (*VM, error) {
	vm, err := v.vm(t.Address)
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot reach "+t.Address)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if got := vm.presented(); got != t.HostKey {
		return nil, cloud.Permanent(&cloud.HostKeyMismatch{Got: got, Want: t.HostKey})
	}
	if vm.Revoked {
		return nil, cloud.Permanent(apiv1.NewError(apiv1.CodePermissionDenied, "authentication failed: the bootstrap user no longer exists"))
	}
	if t.User != cloud.BootstrapUser {
		return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodePermissionDenied, "authentication as %s failed", t.User))
	}
	if vm.OS == "windows" {
		if t.Password == "" || t.Password != vm.Password {
			return nil, cloud.Permanent(apiv1.NewError(apiv1.CodePermissionDenied, "winrm: Basic authentication failed"))
		}
		return vm, nil
	}
	signer, err := ssh.ParsePrivateKey(t.SSHKey)
	if err != nil || vm.AuthorizedKey == nil || string(signer.PublicKey().Marshal()) != string(vm.AuthorizedKey.Marshal()) {
		return nil, cloud.Permanent(apiv1.NewError(apiv1.CodePermissionDenied, "ssh: unable to authenticate"))
	}
	return vm, nil
}

// Install implements cloud.Installer: package check, then a node with a
// control listener pinned to the CA.
func (v *VMs) Install(ctx context.Context, req cloud.InstallRequest) (cloud.InstallResult, error) {
	vm, err := v.login(req.Target)
	if err != nil {
		return cloud.InstallResult{}, err
	}
	plat := apiv1.Platform{OS: vm.OS, Arch: vm.Arch}
	res := cloud.InstallResult{Platform: plat}
	if !vm.Preinstalled {
		format := "deb"
		if vm.OS == "windows" {
			format = "msi"
		}
		pkg, err := req.Package(ctx, plat, format)
		if err != nil {
			return res, err
		}
		f, err := os.Open(pkg.Path)
		if err != nil {
			return res, err
		}
		h := sha256.New()
		_, _ = io.Copy(h, f)
		f.Close()
		if "sha256:"+hex.EncodeToString(h.Sum(nil)) != pkg.SHA256 {
			return res, errors.New("uploaded package hash differs from the verified package; not installing")
		}
		if req.Progress != nil {
			req.Progress("installing " + pkg.Name + " with a control listener on " + req.ControlListen)
		}
		vm.Installed = pkg.Name
	}
	if v.caPin != "" && req.ControllerCA != v.caPin {
		return res, cloud.Permanent(errors.New("control listener CA pin is not the cluster's"))
	}
	v.mu.Lock()
	n := vm.Node
	v.mu.Unlock()
	if n == nil {
		n, err = StartNode(v.t, filepath.Join(v.dir, strings.NewReplacer(".", "-", ":", "-").Replace(vm.Address)), "127.0.0.1:0", req.ControllerCA, req.Name, req.Roles)
		if err != nil {
			return res, err
		}
	}
	fp, err := n.Client.EnsureKey()
	if err != nil {
		return res, err
	}
	v.mu.Lock()
	vm.Node, vm.Fingerprint, vm.WebRedirect = n, fp, req.WebRedirect
	v.installs++
	hostFW := vm.HostFirewall
	v.mu.Unlock()
	res.Fingerprint, res.ControlAddress, res.HostFirewall = fp, n.Listen, hostFW
	if res.HostFirewall == "" {
		res.HostFirewall = apiv1.HostFirewallNone
		if vm.OS == "windows" {
			res.HostFirewall = apiv1.HostFirewallWindows
		}
	}
	return res, nil
}

// Revoke implements cloud.Installer.
func (v *VMs) Revoke(ctx context.Context, t cloud.InstallTarget) error {
	vm, err := v.login(t)
	if err != nil {
		return err
	}
	v.mu.Lock()
	vm.Revoked = true
	v.mu.Unlock()
	return nil
}

var _ cloud.HostKeyRotator = (*VMs)(nil)

// RotateHostKey implements cloud.HostKeyRotator: the server makes a new
// host key and reports its fingerprint (RotateLies: a different one).
func (v *VMs) RotateHostKey(ctx context.Context, t cloud.InstallTarget) (string, error) {
	vm, err := v.login(t)
	if err != nil {
		return "", err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if vm.RotateFails {
		return "", apiv1.NewError(apiv1.CodeUnavailable, "ssh-keygen: not found")
	}
	newFP := func() string {
		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		sp, _ := ssh.NewPublicKey(pub)
		return ssh.FingerprintSHA256(sp)
	}
	vm.HostKey = newFP()
	vm.Rotations++
	if vm.RotateLies {
		return newFP(), nil
	}
	return vm.HostKey, nil
}

// ---- nodes ----

// Node is an in-process node: control listener, pool, enrollment client
// (no controller URL), reach enroller and control agent.
type Node struct {
	Client *enroll.Client
	Pool   *reach.Pool
	Agent  *control.Agent
	Listen string
	stop   context.CancelFunc
	done   chan struct{}
}

// StartNode starts a node in dir with its control listener on listen
// (port 0: any) accepting the controller with caPin.
func StartNode(t TB, dir, listen, caPin, name string, roles []apiv1.Role) (*Node, error) {
	if strings.HasSuffix(listen, ":0") {
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			return nil, err
		}
		listen = ln.Addr().String()
		ln.Close()
	}
	if len(roles) == 0 {
		roles = []apiv1.Role{apiv1.RoleAgent}
	}
	n := &Node{done: make(chan struct{}), Listen: listen, Pool: reach.NewPool()}
	n.Client = enroll.NewClient(filepath.Join(dir, enroll.IdentityDir), "", nil)
	n.Client.Reverse = n.Pool
	n.Client.PendingPoll, n.Client.MaxBackoff, n.Client.IdlePoll = 100*time.Millisecond, 200*time.Millisecond, 100*time.Millisecond
	ln := &reach.Listener{Addr: listen, ControllerCA: caPin, Identity: n.Client, Pool: n.Pool, Logger: Logger(t, "node-listener")}
	en := &reach.Enroller{Client: n.Client, Pool: n.Pool, ControllerCA: caPin, Poll: 50 * time.Millisecond, Logger: Logger(t, "node-enroller"),
		Info: func() (enroll.EnrollInfo, error) {
			return enroll.EnrollInfo{Hostname: name, Name: name, Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: roles, Version: "0.0.0-test"}, nil
		}}
	n.Agent = control.NewAgent(n.Client, filepath.Join(dir, control.Dir), "0.0.0-test", roles, nil)
	n.Agent.MaxBackoff, n.Agent.IdlePoll = 200*time.Millisecond, 100*time.Millisecond
	n.Agent.ControlListen = listen
	n.Agent.ReachMode = n.Pool.SetMode
	n.Agent.LoadReachMode()
	ctx, stop := context.WithCancel(context.Background())
	n.stop = stop
	var wg sync.WaitGroup
	for _, run := range []func(context.Context) error{ln.Run, en.Run, n.Client.Run, n.Agent.Run} {
		wg.Add(1)
		go func() { defer wg.Done(); _ = run(ctx) }()
	}
	go func() { wg.Wait(); close(n.done) }()
	select {
	case <-ln.Started():
	case <-time.After(5 * time.Second):
		stop()
		return nil, errors.New("control listener did not start")
	}
	return n, nil
}

// Close stops the node.
func (n *Node) Close() {
	n.stop()
	<-n.done
}

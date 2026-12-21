package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/enroll"
	"eridian/internal/store"
)

// ---- preinstalled agent ----

// startAcceptor runs a preinstalled node's enrollment listener that trusts
// caPin and calls back to the fixture controller.
func startAcceptor(t *testing.T, f *fixture, caPin string) (*Acceptor, string, *enroll.Client) {
	t.Helper()
	c := enroll.NewClient(filepath.Join(f.dir, "agent-node", enroll.IdentityDir), f.url, nil)
	a := &Acceptor{
		Client: c, Listen: "127.0.0.1:0", CAPin: caPin,
		Info: func() (enroll.EnrollInfo, error) {
			return nodeInfo("agent-host", apiv1.Platform{OS: "linux", Arch: "arm64"}), nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(5 * time.Second)
	for a.BoundAddr() == nil {
		if time.Now().After(deadline) {
			t.Fatal("acceptor did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	fp, err := c.EnsureKey()
	if err != nil {
		t.Fatal(err)
	}
	return a, fp, c
}

func caPin(t *testing.T, f *fixture) string {
	ca, err := f.en.CA()
	if err != nil {
		t.Fatal(err)
	}
	return ca.Pin()
}

func TestAgentTransportEnrollsPendingNodeAndNeedsApproval(t *testing.T) {
	f := newFixture(t)
	a, fp, client := startAcceptor(t, f, caPin(t, f))
	f.cfg.Targets = []config.RemoteTarget{{Name: "edge-7", Transport: apiv1.RemoteAgent, Address: a.BoundAddr().String(), HostKey: fp}}
	f.start()

	e := f.create("edge-7", "Edge 7", 0)
	if e.State != apiv1.RemoteQueued || e.Transport != apiv1.RemoteAgent || e.MaxAttempts != apiv1.DefaultRemoteAttempts {
		t.Fatalf("created: %+v", e)
	}
	e = f.waitState(e.ID, apiv1.RemoteAwaitingApproval)
	if e.Fingerprint != fp || e.HostKey != fp || e.Attempts != 1 || e.Cleanup != "done" {
		t.Fatalf("awaiting approval: %+v", e)
	}
	n := f.node(e.NodeID)
	if n.Membership != apiv1.MembershipPending || n.Delivery != apiv1.DeliveryHeld || n.Name != "Edge 7" {
		t.Fatalf("node must arrive pending and held: %+v", n)
	}
	if st, ok := client.State(); !ok || st.NodeID != n.ID {
		t.Fatalf("agent identity not stored: %+v", st)
	}
	// Approval stays an explicit operator step with the fingerprint.
	if _, err := f.en.Approve(f.ctx, f.owner, n.ID, n.Revision, e.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if e = f.waitState(e.ID, apiv1.RemoteApproved); f.node(e.NodeID).Delivery != apiv1.DeliveryHeld {
		t.Fatal("approval must keep delivery held")
	}
	if len(f.events("remote_enroll.host_verified")) == 0 || len(f.events("remote_enroll.callback")) != 1 {
		t.Fatal("missing audit events")
	}
	f.assertNoSecrets()

	// A second push to the enrolled agent is refused by the agent.
	e2 := f.create("edge-7", "", 1)
	e2 = f.waitState(e2.ID, apiv1.RemoteFailed)
	if e2.ErrorCode != apiv1.CodeAlreadyExists || f.activeInvitations() != 0 {
		t.Fatalf("re-push: %+v (active invitations %d)", e2, f.activeInvitations())
	}
}

func TestAgentPinMismatchIsPermanentAndSendsNoInvitation(t *testing.T) {
	f := newFixture(t)
	a, _, client := startAcceptor(t, f, caPin(t, f))
	wrong := "sha256:" + strings.Repeat("ab", 32)
	f.cfg.Targets = []config.RemoteTarget{{Name: "spoofed", Transport: apiv1.RemoteAgent, Address: a.BoundAddr().String(), HostKey: wrong}}
	f.start()
	e := f.create("spoofed", "", 3)
	e = f.waitState(e.ID, apiv1.RemoteFailed)
	if e.ErrorCode != apiv1.CodePermissionDenied || e.Attempts != 1 || !strings.Contains(e.Error, "pinned host_key") {
		t.Fatalf("mismatch must fail at once without retries: %+v", e)
	}
	if _, ok := client.State(); ok {
		t.Fatal("agent must not have enrolled")
	}
	if len(f.events("remote_enroll.host_key_mismatch")) != 1 || f.activeInvitations() != 0 {
		t.Fatal("mismatch must be audited and the invitation revoked")
	}
}

func TestAgentRefusesForeignControllerAndRetriesAreBounded(t *testing.T) {
	f := newFixture(t)
	// The agent trusts another cluster's CA.
	a, fp, client := startAcceptor(t, f, "sha256:"+strings.Repeat("cd", 32))
	f.cfg.Targets = []config.RemoteTarget{{Name: "other", Transport: apiv1.RemoteAgent, Address: a.BoundAddr().String(), HostKey: fp}}
	f.start()
	e := f.create("other", "", 2)
	e = f.waitState(e.ID, apiv1.RemoteFailed)
	if e.Attempts != 2 || e.ErrorCode != apiv1.CodeUnavailable {
		t.Fatalf("want two transient attempts then failure: %+v", e)
	}
	if _, ok := client.State(); ok {
		t.Fatal("agent enrolled with a controller it does not trust")
	}
	if f.activeInvitations() != 0 || len(f.invitations()) != 2 {
		t.Fatalf("each attempt needs a fresh invitation, revoked afterwards: %+v", f.invitations())
	}
	j, err := f.st.Job(f.ctx, e.JobID)
	if err != nil || j.State != store.JobSucceeded && j.State != store.JobFailed {
		t.Fatalf("job: %+v %v", j, err)
	}
}

// ---- ssh ----

type sshSetup struct {
	f   *fixture
	srv *fakeSSH
	pkg []byte
}

func newSSHSetup(t *testing.T, mutate func(*config.RemoteTarget, *config.RemoteCredential)) *sshSetup {
	f := newFixture(t)
	srv, keyPEM := newFakeSSH(t, f)
	pkg := bytes.Repeat([]byte("eridian-deb\x00"), 20000) // ~260 KB
	f.writePackage("eridian_1.0.0_amd64.deb", pkg, nil)
	cred := config.RemoteCredential{Name: "deploy-key", Kind: config.CredSSHKey, User: srv.user, KeyFile: f.secretFile("id_ed25519", keyPEM, 0o600)}
	tgt := config.RemoteTarget{Name: "sfo-07", Transport: apiv1.RemoteSSH, Address: srv.addr, HostKey: srv.hostKey,
		Credential: cred.Name, OS: "linux", Arch: "amd64", Package: "eridian_1.0.0_amd64.deb", Become: "sudo"}
	if mutate != nil {
		mutate(&tgt, &cred)
	}
	f.cfg.Credentials = []config.RemoteCredential{cred}
	f.cfg.Targets = []config.RemoteTarget{tgt}
	return &sshSetup{f: f, srv: srv, pkg: pkg}
}

func TestSSHInstallsSignedPackageAndEnrolls(t *testing.T) {
	s := newSSHSetup(t, nil)
	f := s.f
	f.start()
	e := f.create("sfo-07", "SFO 07", 0)
	e = f.waitState(e.ID, apiv1.RemoteAwaitingApproval)
	if e.HostKey != s.srv.hostKey || e.Package == nil || e.Package.Name != "eridian_1.0.0_amd64.deb" || e.Cleanup != "done" {
		t.Fatalf("enrollment: %+v", e)
	}
	n := f.node(e.NodeID)
	if n.Fingerprint != s.srv.enrolled || e.Fingerprint != n.Fingerprint || n.Membership != apiv1.MembershipPending || n.Name != "SFO 07" {
		t.Fatalf("node %+v vs host fingerprint %s", n, s.srv.enrolled)
	}
	// Card PD4: the host got a control listener and the controller's CA,
	// no controller URL or token; the controller dialed it (LAN address,
	// pinned to the key the host printed) and the node enrolled over that.
	host, _, _ := net.SplitHostPort(s.srv.addr)
	reqs := f.reach.requests()
	if len(reqs) != 1 || reqs[0].Address != net.JoinHostPort(host, "7405") || reqs[0].HostKey != s.srv.enrolled || reqs[0].Public ||
		reqs[0].Name != "SFO 07" || s.srv.control != ":7405" || e.ReachEnrollmentID == "" {
		t.Fatalf("controller-dialed enrollment: %+v control=%q enrollment=%+v", reqs, s.srv.control, e)
	}
	s.srv.mu.Lock()
	defer s.srv.mu.Unlock()
	if len(s.srv.removed) != 1 || len(s.srv.files) != 0 || len(s.srv.dirs) != 0 {
		t.Fatalf("temporary files left on host: removed=%v files=%d", s.srv.removed, len(s.srv.files))
	}
	if !strings.HasPrefix(s.srv.commands[len(s.srv.commands)-2], "sudo -n sh -s -- ") {
		t.Fatalf("install must run through sudo -n: %v", s.srv.commands)
	}
	for _, c := range s.srv.commands {
		if strings.Contains(c, "erdn1.") {
			t.Fatalf("token on a command line: %s", c)
		}
	}
	if s.srv.scripts[0] != linuxInstallScript {
		t.Fatal("install script differs")
	}
	f.assertNoSecrets()
}

func TestSSHHostKeyMismatchStopsBeforeAuthentication(t *testing.T) {
	s := newSSHSetup(t, func(tg *config.RemoteTarget, _ *config.RemoteCredential) {
		tg.HostKey = "SHA256:" + strings.Repeat("A", 43)
	})
	s.f.start()
	e := s.f.create("sfo-07", "", 3)
	e = s.f.waitState(e.ID, apiv1.RemoteFailed)
	if e.ErrorCode != apiv1.CodePermissionDenied || e.Attempts != 1 || e.HostKey != "" {
		t.Fatalf("mismatch: %+v", e)
	}
	s.srv.mu.Lock()
	defer s.srv.mu.Unlock()
	if s.srv.authed != 0 || len(s.srv.commands) != 0 {
		t.Fatalf("credentials or commands sent to an unverified host: authed=%d commands=%v", s.srv.authed, s.srv.commands)
	}
	if len(s.f.events("remote_enroll.host_key_mismatch")) != 1 {
		t.Fatal("mismatch not audited")
	}
}

func TestSSHRetriesTransientInstallFailure(t *testing.T) {
	s := newSSHSetup(t, nil)
	s.srv.failFirst = 1
	s.f.start()
	e := s.f.create("sfo-07", "", 3)
	e = s.f.waitState(e.ID, apiv1.RemoteAwaitingApproval)
	if e.Attempts != 2 {
		t.Fatalf("want success on the second attempt: %+v", e)
	}
	invs := s.f.invitations()
	used, revoked := 0, 0
	for _, inv := range invs {
		switch inv.State {
		case apiv1.InvitationUsed:
			used++
		case apiv1.InvitationRevoked:
			revoked++
		}
	}
	// The failed install never got an invitation (none goes to the host);
	// the successful attempt's controller-opened enrollment used one.
	if len(invs) != 1 || used != 1 || revoked != 0 {
		t.Fatalf("invitations: %+v", invs)
	}
	s.srv.mu.Lock()
	defer s.srv.mu.Unlock()
	if len(s.srv.removed) != 2 || len(s.srv.dirs) != 0 {
		t.Fatalf("each attempt must clean up: %v", s.srv.removed)
	}
}

func TestSSHCancelKillsInstallCleansUpAndRetryRestarts(t *testing.T) {
	s := newSSHSetup(t, nil)
	s.srv.block = make(chan struct{})
	s.f.start()
	e := s.f.create("sfo-07", "", 3)
	s.f.wait(e.ID, "install running", func(e apiv1.RemoteEnrollment) bool {
		s.srv.mu.Lock()
		defer s.srv.mu.Unlock()
		return s.srv.installs == 1
	})
	s.f.cancel(e.ID)
	e = s.f.wait(e.ID, "cleanup", func(e apiv1.RemoteEnrollment) bool { return e.State == apiv1.RemoteCanceled && e.Cleanup != "" })
	if e.Cleanup != "done" {
		t.Fatalf("cleanup: %+v", e)
	}
	waitFor(t, "remote cleanup", func() bool {
		s.srv.mu.Lock()
		defer s.srv.mu.Unlock()
		return len(s.srv.removed) == 1 && len(s.srv.dirs) == 0
	})
	if s.f.activeInvitations() != 0 {
		t.Fatal("invitation not revoked after cancel")
	}
	if j, _ := s.f.st.Job(s.f.ctx, e.JobID); j.State != store.JobCanceled {
		t.Fatalf("job state %s", j.State)
	}
	// Retry is a new run and succeeds once the host stops blocking.
	close(s.srv.block)
	e, err := s.f.svc.Retry(s.f.ctx, s.f.owner, e.ID, e.Revision)
	if err != nil {
		t.Fatal(err)
	}
	e = s.f.waitState(e.ID, apiv1.RemoteAwaitingApproval)
	if e.Attempts != 2 || e.Cleanup != "done" {
		t.Fatalf("retry: %+v", e)
	}
	if _, err := s.f.svc.Retry(s.f.ctx, s.f.owner, e.ID, e.Revision); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("retry of an enrolled run: %v", err)
	}
}

func TestRevokingEnrolledNodeRejectsEnrollment(t *testing.T) {
	s := newSSHSetup(t, nil)
	f := s.f
	f.start()
	e := f.create("sfo-07", "", 1)
	e = f.waitState(e.ID, apiv1.RemoteAwaitingApproval)
	// Awaiting approval is terminal for the run; canceling is refused…
	if _, err := f.svc.Cancel(f.ctx, f.owner, e.ID, e.Revision); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("cancel after callback: %v", err)
	}
	// …and the operator decides through node approval or revocation.
	n := f.node(e.NodeID)
	if _, err := f.en.Revoke(f.ctx, f.owner, n.ID, n.Revision); err != nil {
		t.Fatal(err)
	}
	if e = f.waitState(e.ID, apiv1.RemoteRejected); e.NodeID != n.ID {
		t.Fatalf("rejected: %+v", e)
	}
}

func TestUntrustedPackageIsNeverUploaded(t *testing.T) {
	s := newSSHSetup(t, nil)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	s.f.writePackage("eridian_1.0.0_amd64.deb", s.pkg, other) // re-sign with an untrusted key
	s.f.start()
	e := s.f.create("sfo-07", "", 3)
	e = s.f.waitState(e.ID, apiv1.RemoteFailed)
	if e.ErrorCode != apiv1.CodeFailedPrecondition || e.Attempts != 1 || !strings.Contains(e.Error, "not signed by a trusted key") {
		t.Fatalf("untrusted package: %+v", e)
	}
	s.srv.mu.Lock()
	defer s.srv.mu.Unlock()
	if s.srv.conns != 0 {
		t.Fatal("connected to the host with an unverified package")
	}
	if len(s.f.invitations()) != 0 {
		t.Fatal("issued an invitation for an unverified package")
	}
}

func TestTamperedPackageAfterSigningIsRejected(t *testing.T) {
	s := newSSHSetup(t, nil)
	path := filepath.Join(s.f.cfg.PackageDir, "eridian_1.0.0_amd64.deb")
	if err := os.WriteFile(path, append(s.pkg, 'x'), 0o644); err != nil {
		t.Fatal(err)
	}
	s.f.start()
	e := s.f.waitState(s.f.create("sfo-07", "", 2).ID, apiv1.RemoteFailed)
	if e.ErrorCode != apiv1.CodeFailedPrecondition {
		t.Fatalf("tampered package: %+v", e)
	}
}

func TestWorldReadableCredentialIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	s := newSSHSetup(t, func(_ *config.RemoteTarget, c *config.RemoteCredential) {
		if err := os.Chmod(c.KeyFile, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	s.f.start()
	e := s.f.waitState(s.f.create("sfo-07", "", 3).ID, apiv1.RemoteFailed)
	if e.Attempts != 1 || !strings.Contains(e.Error, "chmod 600") {
		t.Fatalf("world-readable key: %+v", e)
	}
	s.srv.mu.Lock()
	defer s.srv.mu.Unlock()
	if s.srv.conns != 0 {
		t.Fatal("connected with a world-readable key")
	}
}

func TestPlatformMismatchIsPermanent(t *testing.T) {
	s := newSSHSetup(t, nil)
	s.srv.uname = "Linux aarch64\n"
	s.f.start()
	e := s.f.waitState(s.f.create("sfo-07", "", 3).ID, apiv1.RemoteFailed)
	if e.Attempts != 1 || !strings.Contains(e.Error, "linux/arm64") {
		t.Fatalf("platform mismatch: %+v", e)
	}
	s.srv.mu.Lock()
	defer s.srv.mu.Unlock()
	if len(s.srv.files) != 0 || len(s.srv.removed) != 0 {
		t.Fatal("uploaded to a host with the wrong platform")
	}
}

func TestOneRunPerTargetAndUnknownTargets(t *testing.T) {
	s := newSSHSetup(t, nil)
	s.srv.block = make(chan struct{})
	defer close(s.srv.block)
	s.f.start()
	s.f.create("sfo-07", "", 1)
	_, err := s.f.svc.Create(s.f.ctx, s.f.owner, apiv1.RemoteEnrollmentRequest{Schema: apiv1.SchemaRemoteEnrollmentRequest, Target: "sfo-07"})
	if apiv1.CodeOf(err) != apiv1.CodeConflict {
		t.Fatalf("second run on the same target: %v", err)
	}
	_, err = s.f.svc.Create(s.f.ctx, s.f.owner, apiv1.RemoteEnrollmentRequest{Schema: apiv1.SchemaRemoteEnrollmentRequest, Target: "not-configured"})
	if apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("unconfigured target: %v", err)
	}
	_, err = s.f.svc.Create(s.f.ctx, apiv1.Actor{Kind: apiv1.ActorSystem, ID: "x"}, apiv1.RemoteEnrollmentRequest{Schema: apiv1.SchemaRemoteEnrollmentRequest, Target: "sfo-07"})
	if apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("non-user actor: %v", err)
	}
	ts := s.f.svc.Targets()
	if len(ts) != 1 || ts[0].Credential != "deploy-key" || ts[0].HostKey != s.srv.hostKey {
		t.Fatalf("targets: %+v", ts)
	}
	for _, tg := range ts {
		if err := tg.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestShutdownMidAttemptResumesAfterRestart(t *testing.T) {
	s := newSSHSetup(t, nil)
	s.srv.block = make(chan struct{})
	f := s.f
	svc := New(auth.Static(f.st), f.en, f.cfg, Options{Lease: time.Second, Poll: 20 * time.Millisecond, CallbackWait: 5 * time.Second})
	svc.SetReach(f.reach)
	f.svc = svc
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { _ = svc.Run(ctx); close(done) }()
	e := f.create("sfo-07", "", 3)
	waitFor(t, "install running", func() bool { s.srv.mu.Lock(); defer s.srv.mu.Unlock(); return s.srv.installs == 1 })
	cancel()
	<-done
	waitFor(t, "cleanup after shutdown", func() bool { s.srv.mu.Lock(); defer s.srv.mu.Unlock(); return len(s.srv.removed) == 1 })
	close(s.srv.block)
	f.start() // new controller process; the leased job expires and runs again
	e = f.waitState(e.ID, apiv1.RemoteAwaitingApproval)
	if e.Attempts < 2 {
		t.Fatalf("resume: %+v", e)
	}
}

// ---- winrm ----

func newWinRMSetup(t *testing.T) (*fixture, *fakeWinRM) {
	f := newFixture(t)
	w := newFakeWinRM(t, f)
	f.writePackage("Eridian-Node-1.0.0-x64.msi", bytes.Repeat([]byte("msi\x01"), 30000), nil)
	cred := config.RemoteCredential{Name: "win-admin", Kind: config.CredWinRMBasic, User: w.user,
		PasswordFile: f.secretFile("win.pass", []byte(w.pass+"\n"), 0o600)}
	f.cfg.Credentials = []config.RemoteCredential{cred}
	f.cfg.Targets = []config.RemoteTarget{{Name: "win-01", Transport: apiv1.RemoteWinRM, Address: w.addr, HostKey: w.pin,
		Credential: cred.Name, OS: "windows", Arch: "amd64", Package: "Eridian-Node-1.0.0-x64.msi", Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}}}
	return f, w
}

func TestWinRMInstallsMSIAndEnrolls(t *testing.T) {
	f, w := newWinRMSetup(t)
	f.start()
	e := f.waitState(f.create("win-01", "Win 01", 0).ID, apiv1.RemoteAwaitingApproval)
	n := f.node(e.NodeID)
	if n.Fingerprint != w.enrolled || n.Platform.OS != "windows" || e.Cleanup != "done" || e.HostKey != w.pin {
		t.Fatalf("enrollment %+v node %+v", e, n)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.removed) != 1 || len(w.files) != 0 || len(w.shells) != 0 {
		t.Fatalf("left behind: removed=%v files=%d shells=%d", w.removed, len(w.files), len(w.shells))
	}
	if !strings.Contains(w.scripts[0], "'ROLES=agent,edge'") || strings.Contains(w.scripts[0], "erdn1.") {
		t.Fatalf("install script: %s", w.scripts[0])
	}
	f.assertNoSecrets(w.pass)
}

func TestWinRMCertificateMismatchSendsNoCredentials(t *testing.T) {
	f, w := newWinRMSetup(t)
	f.cfg.Targets[0].HostKey = "sha256:" + strings.Repeat("0f", 32)
	f.start()
	e := f.waitState(f.create("win-01", "", 3).ID, apiv1.RemoteFailed)
	if e.ErrorCode != apiv1.CodePermissionDenied || e.Attempts != 1 {
		t.Fatalf("mismatch: %+v", e)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.requests != 0 {
		t.Fatalf("%d requests (with Basic credentials) reached an unverified host", w.requests)
	}
}

func TestWinRMBadPasswordIsPermanent(t *testing.T) {
	f, w := newWinRMSetup(t)
	w.pass = "something else"
	f.start()
	e := f.waitState(f.create("win-01", "", 3).ID, apiv1.RemoteFailed)
	if e.ErrorCode != apiv1.CodePermissionDenied || e.Attempts != 1 {
		t.Fatalf("bad password: %+v", e)
	}
}

// ---- card PD4: controller-dialed enrollment ----

func TestRemoteSSHTargetIsDialedOnItsPublicControlListener(t *testing.T) {
	s := newSSHSetup(t, func(tg *config.RemoteTarget, _ *config.RemoteCredential) {
		tg.Network = apiv1.RemoteElsewhere
		host, _, _ := net.SplitHostPort(tg.Address)
		tg.ControlListen = net.JoinHostPort(host, "17405")
	})
	f := s.f
	f.start()
	e := f.waitState(f.create("sfo-07", "", 1).ID, apiv1.RemoteAwaitingApproval)
	reqs := f.reach.requests()
	if len(reqs) != 1 || !reqs[0].Public || reqs[0].Address != f.cfg.Targets[0].ControlListen || s.srv.control != ":17405" {
		t.Fatalf("remote target: %+v control=%q", reqs, s.srv.control)
	}
	if f.node(e.NodeID).Fingerprint != s.srv.enrolled {
		t.Fatal("wrong node enrolled")
	}
	ts := f.svc.Targets()
	if ts[0].Network != apiv1.RemoteElsewhere || ts[0].ControlListen != f.cfg.Targets[0].ControlListen {
		t.Fatalf("target view: %+v", ts[0])
	}
}

func TestRemoteAgentEnrollsOverControlListenerWithoutDialingController(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.dir, "remote-agent")
	c := enroll.NewClient(dir, "", nil)
	fp, err := c.EnsureKey()
	if err != nil {
		t.Fatal(err)
	}
	const addr = "203.0.113.9:7405"
	f.reach.listen(addr, dir, nodeInfo("remote-agent", apiv1.Platform{OS: "linux", Arch: "amd64"}))
	f.cfg.Targets = []config.RemoteTarget{{Name: "cloud-1", Transport: apiv1.RemoteAgent, Address: addr, HostKey: fp, Network: apiv1.RemoteElsewhere}}
	f.start()
	e := f.waitState(f.create("cloud-1", "Cloud 1", 1).ID, apiv1.RemoteAwaitingApproval)
	reqs := f.reach.requests()
	if len(reqs) != 1 || reqs[0].Address != addr || reqs[0].HostKey != fp || !reqs[0].Public {
		t.Fatalf("reach request: %+v", reqs)
	}
	if e.InvitationID != "" || e.ReachEnrollmentID == "" || f.node(e.NodeID).Name != "Cloud 1" {
		t.Fatalf("no invitation may be pushed to a remote agent: %+v", e)
	}
}

func TestUnreachableControlListenerFailsAndStopsDialing(t *testing.T) {
	s := newSSHSetup(t, func(tg *config.RemoteTarget, _ *config.RemoteCredential) {
		tg.ControlListen = "127.0.0.2:1" // nothing listens there
	})
	f := s.f
	f.start()
	e := f.waitState(f.create("sfo-07", "", 1).ID, apiv1.RemoteFailed)
	if e.ErrorCode != apiv1.CodeUnavailable || !strings.Contains(e.Error, "could not enroll the server over its control listener 127.0.0.2:1") ||
		!strings.Contains(e.Error, "connection refused") {
		t.Fatalf("unreachable: %+v", e)
	}
	if re, err := f.reach.Enrollment(f.ctx, e.ReachEnrollmentID); err != nil || re.State != apiv1.ReachEnrollCancelled {
		t.Fatalf("the controller must stop dialing: %+v %v", re, err)
	}
}

func TestCancelWhileDialingStopsReachEnrollment(t *testing.T) {
	s := newSSHSetup(t, func(tg *config.RemoteTarget, _ *config.RemoteCredential) {
		tg.ControlListen = "127.0.0.2:1"
	})
	f := s.f
	f.start()
	e := f.create("sfo-07", "", 1)
	e = f.wait(e.ID, "dialing", func(e apiv1.RemoteEnrollment) bool {
		return e.State == apiv1.RemoteEnrolling && e.ReachEnrollmentID != ""
	})
	f.cancel(e.ID)
	e = f.wait(e.ID, "cleanup", func(e apiv1.RemoteEnrollment) bool { return e.State == apiv1.RemoteCanceled && e.Cleanup != "" })
	if re, _ := f.reach.Enrollment(f.ctx, e.ReachEnrollmentID); re.State != apiv1.ReachEnrollCancelled || e.Cleanup != "done" {
		t.Fatalf("cancel: %+v reach %+v", e, re)
	}
}

func TestNoReachServiceIsPermanent(t *testing.T) {
	s := newSSHSetup(t, nil)
	f := s.f
	f.start()
	f.svc.SetReach(nil)
	e := f.waitState(f.create("sfo-07", "", 3).ID, apiv1.RemoteFailed)
	if e.Attempts != 1 || e.ErrorCode != apiv1.CodeFailedPrecondition {
		t.Fatalf("%+v", e)
	}
}

func TestTargetControlAddressDefaults(t *testing.T) {
	for _, c := range []struct {
		t    config.RemoteTarget
		want string
	}{
		{config.RemoteTarget{Transport: apiv1.RemoteSSH, Address: "10.0.0.5:22"}, "10.0.0.5:7405"},
		{config.RemoteTarget{Transport: apiv1.RemoteWinRM, Address: "win.example:5986", ControlListen: "win.example:9000"}, "win.example:9000"},
		{config.RemoteTarget{Transport: apiv1.RemoteAgent, Address: "10.0.0.6:7406"}, ""},
		{config.RemoteTarget{Transport: apiv1.RemoteAgent, Address: "198.51.100.4:7405", Network: apiv1.RemoteElsewhere}, "198.51.100.4:7405"},
	} {
		if got := c.t.ControlAddress(); got != c.want {
			t.Errorf("%+v: %q, want %q", c.t, got, c.want)
		}
	}
}

// ---- helpers ----

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestPackageSignatureBindsName(t *testing.T) {
	dir := t.TempDir()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	a := filepath.Join(dir, "a.deb")
	if err := os.WriteFile(a, []byte("pkg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SignPackage(a, priv); err != nil {
		t.Fatal(err)
	}
	p, err := verifyPackage(dir, "a.deb", []ed25519.PublicKey{pub})
	if err != nil || p.Signer != KeyFingerprint(pub) || !strings.HasPrefix(p.SHA256, "sha256:") {
		t.Fatalf("%+v %v", p, err)
	}
	// Same bytes and signature under another name do not verify.
	b := filepath.Join(dir, "b.rpm")
	_ = os.WriteFile(b, []byte("pkg"), 0o644)
	sig, _ := os.ReadFile(a + SigSuffix)
	_ = os.WriteFile(b+SigSuffix, sig, 0o644)
	if _, err := verifyPackage(dir, "b.rpm", []ed25519.PublicKey{pub}); !isPermanent(err) {
		t.Fatalf("moved signature accepted: %v", err)
	}
	for _, bad := range []string{"../a.deb", ".hidden", "missing.deb"} {
		if _, err := verifyPackage(dir, bad, []ed25519.PublicKey{pub}); !isPermanent(err) {
			t.Fatalf("%s: %v", bad, err)
		}
	}
}

func TestErrorsClassify(t *testing.T) {
	if !isHostKeyMismatch(mismatchError("x")) || !isPermanent(mismatchError("x")) {
		t.Fatal("mismatch")
	}
	if !isPermanent(installError(exitUnsupported, "")) || isPermanent(installError(exitInstallFailed, "dpkg")) {
		t.Fatal("install classification")
	}
	if !isPermanent(installError(1, "sudo: a password is required")) {
		t.Fatal("sudo")
	}
	if !errors.Is(installError(exitEnrollFailed, "x"), apiv1.ErrUnavailable) {
		t.Fatal("enroll failure should retry")
	}
}

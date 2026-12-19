package enroll

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/store"
)

// clock is real time plus an adjustable offset, so the run loop can use
// short real waits while tests jump ahead for expiry and rotation.
type clock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.off)
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.off += d
	c.mu.Unlock()
}

type fixture struct {
	t     *testing.T
	ctx   context.Context
	dir   string
	clock *clock
	st    *store.Store
	svc   *Service
	url   string
	owner apiv1.Actor
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), dir: t.TempDir(), clock: &clock{}}
	st, err := store.Open(f.ctx, filepath.Join(f.dir, store.FileName), store.Options{Now: f.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	f.svc = New(auth.Static(st), Options{Now: f.clock.Now, CADir: filepath.Join(f.dir, "ca"), CertTTL: 30 * 24 * time.Hour, RotationGrace: time.Hour})
	if err := f.svc.Start(); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	f.svc.NodeRoutes(mux)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(tls.NewListener(ln, f.svc.ServerTLSConfig()))
	t.Cleanup(func() { srv.Close() })
	f.url = "https://" + ln.Addr().String()
	f.owner = apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	return f
}

func (f *fixture) invite(ttl time.Duration) apiv1.Invitation {
	f.t.Helper()
	inv, err := f.svc.CreateInvitation(f.ctx, f.owner, apiv1.InvitationRequest{
		Schema: apiv1.SchemaInvitationRequest, Label: "test", ExpiresIn: int64(ttl / time.Second)})
	if err != nil {
		f.t.Fatal(err)
	}
	if inv.Token == "" || inv.State != apiv1.InvitationActive {
		f.t.Fatalf("invitation: %+v", inv)
	}
	return inv
}

func (f *fixture) client(name string) *Client {
	c := NewClient(filepath.Join(f.dir, "nodes", name), f.url, nil)
	c.Now = f.clock.Now
	return c
}

func info(host string) EnrollInfo {
	return EnrollInfo{Hostname: host, Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Version: "0.0.0-test"}
}

func (f *fixture) enroll(c *Client, tok, host string) apiv1.Enrollment {
	f.t.Helper()
	e, err := c.Enroll(f.ctx, tok, info(host))
	if err != nil {
		f.t.Fatalf("enroll %s: %v", host, err)
	}
	return e
}

func (f *fixture) node(id string) apiv1.NodeIdentity {
	f.t.Helper()
	n, err := f.svc.GetNode(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) approve(id string) apiv1.NodeIdentity {
	f.t.Helper()
	n := f.node(id)
	n, err := f.svc.Approve(f.ctx, f.owner, id, n.Revision, n.Fingerprint)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) events(typ string) []apiv1.Event {
	f.t.Helper()
	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: typ, Limit: 1000})
	if err != nil {
		f.t.Fatal(err)
	}
	return evs
}

func wantCode(t *testing.T, err error, code apiv1.Code) {
	t.Helper()
	if apiv1.CodeOf(err) != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}

func keyFingerprint(t *testing.T, c *Client) string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	fp, err := Fingerprint(c.key.Public())
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

// TestEnrollApproveAndRotate walks the happy path over real mutual TLS:
// invitation, pending enrollment with delivery held, identity confirmation,
// certificate issue, authenticated calls and key rotation.
func TestEnrollApproveAndRotate(t *testing.T) {
	f := newFixture(t)
	inv := f.invite(time.Hour)
	c := f.client("a")

	e := f.enroll(c, inv.Token, "sfo-edge-01")
	if e.Membership != apiv1.MembershipPending || e.Delivery != apiv1.DeliveryHeld || e.Certificate != "" {
		t.Fatalf("enrollment: %+v", e)
	}
	if e.Fingerprint != keyFingerprint(t, c) {
		t.Fatal("controller recorded a different fingerprint than the node key")
	}
	n := f.node(e.NodeID)
	if n.Membership != apiv1.MembershipPending || n.Delivery != apiv1.DeliveryHeld || n.Hostname != "sfo-edge-01" || n.Name != "sfo-edge-01" || n.Revision != 1 {
		t.Fatalf("node: %+v", n)
	}
	invs, _ := f.svc.ListInvitations(f.ctx, "", 0)
	if len(invs) != 1 || invs[0].State != apiv1.InvitationUsed || invs[0].NodeID != n.ID || invs[0].Token != "" {
		t.Fatalf("invitations after use: %+v", invs)
	}

	// Pending: status works, no certificate, no authenticated access.
	if e, err := c.Refresh(f.ctx); err != nil || e.Membership != apiv1.MembershipPending || c.Certificate() != nil {
		t.Fatalf("pending refresh: %+v %v", e, err)
	}
	_, err := f.svc.AuthenticateNode(f.ctx, c.self.Leaf)
	wantCode(t, err, apiv1.CodePermissionDenied) // pending nodes get no authenticated access

	// Identity confirmation: a wrong fingerprint or a stale revision is refused.
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	wrongFP, _ := Fingerprint(other.Public())
	_, err = f.svc.Approve(f.ctx, f.owner, n.ID, n.Revision, wrongFP)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if len(f.events("node.approval_rejected")) != 1 {
		t.Fatal("approval rejection not audited")
	}
	_, err = f.svc.Approve(f.ctx, f.owner, n.ID, 0, n.Fingerprint)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	_, err = f.svc.Approve(f.ctx, f.owner, n.ID, n.Revision+1, n.Fingerprint)
	wantCode(t, err, apiv1.CodeRevisionMismatch)

	// Fingerprints are accepted in any case and with separators.
	loose := strings.ToUpper(strings.TrimPrefix(n.Fingerprint, "sha256:"))
	n, err = f.svc.Approve(f.ctx, f.owner, n.ID, n.Revision, loose)
	if err != nil {
		t.Fatal(err)
	}
	if n.Membership != apiv1.MembershipApproved || n.Delivery != apiv1.DeliveryHeld || n.Serving() {
		t.Fatalf("approval must keep delivery held: %+v", n)
	}
	_, err = f.svc.Approve(f.ctx, f.owner, n.ID, n.Revision, n.Fingerprint)
	wantCode(t, err, apiv1.CodeFailedPrecondition)

	// Approved: the next status call delivers the certificate.
	e, err = c.Refresh(f.ctx)
	if err != nil || e.Certificate == "" || c.Certificate() == nil || e.NotAfter == nil || e.RenewAfter == nil {
		t.Fatalf("approved refresh: %+v %v", e, err)
	}
	first := c.Certificate()
	if first.Subject.CommonName != n.ID || first.IsCA {
		t.Fatalf("node certificate subject %q", first.Subject.CommonName)
	}
	got, err := f.svc.AuthenticateNode(f.ctx, first)
	if err != nil || got.ID != n.ID {
		t.Fatalf("authenticate: %+v %v", got, err)
	}
	// The certificate is not a controller certificate.
	if _, err := first.Verify(x509.VerifyOptions{Roots: f.svc.ca.Pool(), DNSName: ControllerName,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, CurrentTime: f.clock.Now()}); err == nil {
		t.Fatal("node certificate must not pass as the controller")
	}
	// A further status call with the certificate issues nothing new.
	if e, err := c.Refresh(f.ctx); err != nil || e.Certificate != "" {
		t.Fatalf("certified refresh: %+v %v", e, err)
	}

	// Rotation: new key, same node ID, old certificate valid only for the grace period.
	oldFP := keyFingerprint(t, c)
	f.clock.Advance(21 * 24 * time.Hour)
	if err := c.Rotate(f.ctx); err != nil {
		t.Fatal(err)
	}
	newFP := keyFingerprint(t, c)
	n2 := f.node(n.ID)
	if newFP == oldFP || n2.Fingerprint != newFP || n2.ID != n.ID || n2.Membership != apiv1.MembershipApproved {
		t.Fatalf("after rotation: node %+v old %s new %s", n2, oldFP, newFP)
	}
	if st, _ := c.State(); st.Fingerprint != newFP {
		t.Fatalf("client state fingerprint %s", st.Fingerprint)
	}
	if _, err := f.svc.AuthenticateNode(f.ctx, c.Certificate()); err != nil {
		t.Fatalf("new certificate: %v", err)
	}
	if _, err := f.svc.AuthenticateNode(f.ctx, first); err != nil {
		t.Fatalf("old certificate inside grace: %v", err)
	}
	f.clock.Advance(2 * time.Hour)
	_, err = f.svc.AuthenticateNode(f.ctx, first)
	wantCode(t, err, apiv1.CodePermissionDenied) // superseded cert falls back to its retired key
	if len(f.events("node.certificate_rotated")) != 1 {
		t.Fatal("rotation not audited")
	}

	// Reconnect: a fresh client process loads the identity from disk and works.
	c2 := f.client("a")
	if err := c2.Load(); err != nil {
		t.Fatal(err)
	}
	if e, err := c2.Refresh(f.ctx); err != nil || e.Membership != apiv1.MembershipApproved || e.Certificate != "" {
		t.Fatalf("reloaded client: %+v %v", e, err)
	}

	// Secrets never reach the audit log.
	all, _ := f.st.Events(f.ctx, store.EventQuery{Limit: 1000})
	raw, _ := json.Marshal(all)
	secret := strings.Split(inv.Token, ".")[1]
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "PRIVATE KEY") {
		t.Fatal("audit log contains a secret")
	}
}

// TestInvitationSingleUseExpiryAndRevocation covers token misuse.
func TestInvitationSingleUseExpiryAndRevocation(t *testing.T) {
	f := newFixture(t)
	inv := f.invite(10 * time.Minute)
	f.enroll(f.client("a"), inv.Token, "node-a")

	// Single use: a second host with the same token is refused.
	_, err := f.client("b").Enroll(f.ctx, inv.Token, info("node-b"))
	wantCode(t, err, apiv1.CodePermissionDenied)

	// Expiry.
	exp := f.invite(5 * time.Minute)
	f.clock.Advance(6 * time.Minute)
	_, err = f.client("c").Enroll(f.ctx, exp.Token, info("node-c"))
	wantCode(t, err, apiv1.CodePermissionDenied)
	invs, _ := f.svc.ListInvitations(f.ctx, "", 0)
	states := map[string]apiv1.InvitationState{}
	for _, i := range invs {
		states[i.ID] = i.State
	}
	if states[exp.ID] != apiv1.InvitationExpired || states[inv.ID] != apiv1.InvitationUsed {
		t.Fatalf("states: %v", states)
	}

	// Revocation; revoking twice is a no-op; used invitations cannot be revoked.
	rev := f.invite(time.Hour)
	r1, err := f.svc.RevokeInvitation(f.ctx, f.owner, rev.ID)
	if err != nil || r1.State != apiv1.InvitationRevoked || r1.RevokedAt == nil {
		t.Fatalf("revoke: %+v %v", r1, err)
	}
	if _, err := f.svc.RevokeInvitation(f.ctx, f.owner, rev.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.RevokeInvitation(f.ctx, f.owner, inv.ID)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	_, err = f.client("d").Enroll(f.ctx, rev.Token, info("node-d"))
	wantCode(t, err, apiv1.CodePermissionDenied)

	// Unknown secret, malformed token.
	tok, _ := ParseToken(rev.Token)
	tok.Secret = strings.Repeat("A", 43)
	_, err = f.client("e").Enroll(f.ctx, tok.String(), info("node-e"))
	wantCode(t, err, apiv1.CodePermissionDenied)
	_, err = f.client("f").Enroll(f.ctx, "mrdn1.nope", info("node-f"))
	wantCode(t, err, apiv1.CodeInvalidArgument)

	reasons := map[string]bool{}
	for _, ev := range f.events("enroll.rejected") {
		var d map[string]any
		json.Unmarshal(ev.Data, &d)
		reasons[d["reason"].(string)] = true
	}
	for _, want := range []string{"used_token", "expired_token", "revoked_token", "unknown_token"} {
		if !reasons[want] {
			t.Errorf("no enroll.rejected with reason %s (have %v)", want, reasons)
		}
	}
	if nodes, _ := f.svc.ListNodes(f.ctx, "", 0, ""); len(nodes) != 1 {
		t.Fatalf("rejected enrollments created nodes: %d", len(nodes))
	}

	// Bad invitation requests.
	for _, ttl := range []int64{-1, 60, int64(apiv1.MaxInvitationTTL/time.Second) + 1} {
		_, err := f.svc.CreateInvitation(f.ctx, f.owner, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, ExpiresIn: ttl})
		wantCode(t, err, apiv1.CodeInvalidArgument)
	}
}

func errorsAs(err error, e **apiv1.Error) bool { return errors.As(err, e) }

func pemBlock(typ string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

// TestControllerPinned refuses a controller whose CA does not match the
// invitation, before the token is ever sent.
func TestControllerPinned(t *testing.T) {
	f := newFixture(t)
	inv := f.invite(time.Hour)
	tok, _ := ParseToken(inv.Token)
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tok.CAPin, _ = Fingerprint(other.Public())
	_, err := f.client("a").Enroll(f.ctx, tok.String(), info("node-a"))
	if err == nil || !strings.Contains(err.Error(), "fingerprint mismatch") {
		t.Fatalf("want pin failure, got %v", err)
	}
	if len(f.events("node.enrolled")) != 0 {
		t.Fatal("enrolled through an unpinned controller")
	}
	// The real token still works afterwards (the invitation was not consumed).
	f.enroll(f.client("b"), inv.Token, "node-b")
}

// TestReconnectAfterLostResponse: repeating an enrollment with the same key
// and token returns the same node instead of failing or duplicating it.
func TestReconnectAfterLostResponse(t *testing.T) {
	f := newFixture(t)
	inv := f.invite(time.Hour)
	c := f.client("a")
	e1 := f.enroll(c, inv.Token, "node-a")
	// Simulate a crash before the node saved the response: state lost, key kept.
	if err := os.Remove(filepath.Join(c.Dir, stateFile)); err != nil {
		t.Fatal(err)
	}
	c = f.client("a")
	// Even after the invitation's expiry the retry is recognized.
	f.clock.Advance(2 * time.Hour)
	e2 := f.enroll(c, inv.Token, "node-a")
	if e2.NodeID != e1.NodeID || e2.Fingerprint != e1.Fingerprint {
		t.Fatalf("retry produced %s, want %s", e2.NodeID, e1.NodeID)
	}
	if nodes, _ := f.svc.ListNodes(f.ctx, "", 0, ""); len(nodes) != 1 {
		t.Fatalf("%d nodes after retry", len(nodes))
	}
	// Enrolling again while enrolled is refused locally.
	_, err := c.Enroll(f.ctx, inv.Token, info("node-a"))
	wantCode(t, err, apiv1.CodeAlreadyExists)
}

// TestDuplicateIdentity: a cloned host (same key) cannot enroll as a second
// node, even with its own valid invitation.
func TestDuplicateIdentity(t *testing.T) {
	f := newFixture(t)
	a := f.client("a")
	ea := f.enroll(a, f.invite(time.Hour).Token, "node-a")

	clone := f.client("clone")
	if err := os.MkdirAll(clone.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	key, _ := os.ReadFile(filepath.Join(a.Dir, keyFile))
	os.WriteFile(filepath.Join(clone.Dir, keyFile), key, 0o600)
	inv2 := f.invite(time.Hour)
	_, err := clone.Enroll(f.ctx, inv2.Token, info("node-a-clone"))
	wantCode(t, err, apiv1.CodeAlreadyExists)
	var e *apiv1.Error
	if !errorsAs(err, &e) || e.Details["node_id"] != ea.NodeID {
		t.Fatalf("duplicate should name the existing node: %v", err)
	}
	// The second invitation stays usable for a genuinely new host.
	f.enroll(f.client("b"), inv2.Token, "node-b")
	if len(f.events("enroll.rejected")) != 1 {
		t.Fatal("duplicate identity not audited")
	}
}

// TestRevokedNode: revocation cuts certificates immediately, the node sees
// it, its key can never come back, and re-enrolling yields a new node.
func TestRevokedNode(t *testing.T) {
	f := newFixture(t)
	c := f.client("a")
	e := f.enroll(c, f.invite(time.Hour).Token, "node-a")
	n := f.approve(e.NodeID)
	if _, err := c.Refresh(f.ctx); err != nil || c.Certificate() == nil {
		t.Fatalf("certificate: %v", err)
	}
	cert := c.Certificate()

	n, err := f.svc.Revoke(f.ctx, f.owner, n.ID, n.Revision)
	if err != nil || n.Membership != apiv1.MembershipRevoked || n.Delivery != apiv1.DeliveryHeld {
		t.Fatalf("revoke: %+v %v", n, err)
	}
	_, err = f.svc.Revoke(f.ctx, f.owner, n.ID, n.Revision)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	_, err = f.svc.AuthenticateNode(f.ctx, cert)
	wantCode(t, err, apiv1.CodePermissionDenied)
	_, err = f.svc.Approve(f.ctx, f.owner, n.ID, n.Revision, n.Fingerprint)
	wantCode(t, err, apiv1.CodeFailedPrecondition)

	// The node learns it is revoked and drops its certificate.
	e, err = c.Refresh(f.ctx)
	if err != nil || e.Membership != apiv1.MembershipRevoked || e.Certificate != "" || c.Certificate() != nil {
		t.Fatalf("revoked refresh: %+v %v", e, err)
	}
	if _, err := os.Stat(filepath.Join(c.Dir, certFile)); !os.IsNotExist(err) {
		t.Fatal("revoked certificate left on disk")
	}
	// Rotation is refused.
	_, err = f.svc.Rotate(f.ctx, cert, apiv1.CertRequest{Schema: apiv1.SchemaCertRequest, CSR: csrFor(t)})
	wantCode(t, err, apiv1.CodeUnauthenticated)

	// The revoked key cannot enroll again, even with a fresh invitation.
	_, _, err = f.svc.Enroll(f.ctx, cert.PublicKey, apiv1.EnrollRequest{Schema: apiv1.SchemaEnrollRequest,
		Token: f.invite(time.Hour).Token, Hostname: "node-a", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "x"}, "192.0.2.1")
	wantCode(t, err, apiv1.CodePermissionDenied)

	// The client discards the revoked identity and enrolls as a new node.
	e2 := f.enroll(c, f.invite(time.Hour).Token, "node-a")
	if e2.NodeID == n.ID || e2.Membership != apiv1.MembershipPending || e2.Fingerprint == n.Fingerprint {
		t.Fatalf("re-enrollment: %+v", e2)
	}
	if len(f.events("node.revoked")) != 1 {
		t.Fatal("revocation not audited")
	}
}

func csrFor(t *testing.T) string {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pemBlock("CERTIFICATE REQUEST", der))
}

// TestExpiredCertificateRecovers: a node offline past its certificate's
// expiry gets a new one by proving possession of its enrolled key.
func TestExpiredCertificateRecovers(t *testing.T) {
	f := newFixture(t)
	c := f.client("a")
	e := f.enroll(c, f.invite(time.Hour).Token, "node-a")
	f.approve(e.NodeID)
	if _, err := c.Refresh(f.ctx); err != nil {
		t.Fatal(err)
	}
	old := c.Certificate()
	f.clock.Advance(31 * 24 * time.Hour)
	_, err := f.svc.AuthenticateNode(f.ctx, old)
	wantCode(t, err, apiv1.CodeUnauthenticated)
	e, err = c.Refresh(f.ctx)
	if err != nil || e.Certificate == "" || c.Certificate() == nil || c.Certificate().SerialNumber.Cmp(old.SerialNumber) == 0 {
		t.Fatalf("recovery: %+v %v", e, err)
	}
	if _, err := f.svc.AuthenticateNode(f.ctx, c.Certificate()); err != nil {
		t.Fatal(err)
	}
}

// TestRotationRecoversFromLostResponse: the controller switched keys but
// the node never saw the answer; after the grace period it adopts its
// pending key.
func TestRotationRecoversFromLostResponse(t *testing.T) {
	f := newFixture(t)
	c := f.client("a")
	e := f.enroll(c, f.invite(time.Hour).Token, "node-a")
	f.approve(e.NodeID)
	if _, err := c.Refresh(f.ctx); err != nil {
		t.Fatal(err)
	}
	// Do the rotation server-side with the client's pending key, as if the
	// response was lost.
	c.mu.Lock()
	next, err := c.nextKeyLocked()
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, next)
	if _, err := f.svc.Rotate(f.ctx, c.Certificate(), apiv1.CertRequest{Schema: apiv1.SchemaCertRequest,
		CSR: string(pemBlock("CERTIFICATE REQUEST", der))}); err != nil {
		t.Fatal(err)
	}
	// Within grace a retried rotation converges on the same key.
	if err := c.Rotate(f.ctx); err != nil {
		t.Fatal(err)
	}
	nextFP, _ := Fingerprint(next.Public())
	if keyFingerprint(t, c) != nextFP || f.node(e.NodeID).Fingerprint != nextFP {
		t.Fatal("retry did not converge on the pending key")
	}

	// Lost again, but this time past the grace period.
	c.mu.Lock()
	next, _ = c.nextKeyLocked()
	c.mu.Unlock()
	der, _ = x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, next)
	if _, err := f.svc.Rotate(f.ctx, c.Certificate(), apiv1.CertRequest{Schema: apiv1.SchemaCertRequest,
		CSR: string(pemBlock("CERTIFICATE REQUEST", der))}); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(2 * time.Hour)
	_, err = c.Refresh(f.ctx)
	wantCode(t, err, apiv1.CodePermissionDenied)
	if ok, err := c.recoverRotation(f.ctx); !ok || err != nil {
		t.Fatalf("recover: %v %v", ok, err)
	}
	nextFP, _ = Fingerprint(next.Public())
	if keyFingerprint(t, c) != nextFP || c.Certificate() == nil {
		t.Fatal("did not adopt the pending key")
	}
	if _, err := f.svc.AuthenticateNode(f.ctx, c.Certificate()); err != nil {
		t.Fatal(err)
	}
}

// TestRunLoop drives the background client: it waits while pending,
// collects the certificate after approval and notices revocation.
func TestRunLoop(t *testing.T) {
	f := newFixture(t)
	c := f.client("a")
	e := f.enroll(c, f.invite(time.Hour).Token, "node-a")
	c = f.client("a")
	c.PendingPoll, c.StatusPoll, c.MaxBackoff, c.IdlePoll = 20*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond, 20*time.Millisecond
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	defer func() { cancel(); <-done }()

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	time.Sleep(60 * time.Millisecond)
	if c.Certificate() != nil {
		t.Fatal("certificate before approval")
	}
	n := f.approve(e.NodeID)
	waitFor("certificate", func() bool { return c.Certificate() != nil })
	if _, err := f.svc.Revoke(f.ctx, f.owner, n.ID, n.Revision); err != nil {
		t.Fatal(err)
	}
	waitFor("revocation", func() bool {
		st, _ := c.State()
		return st.Membership == apiv1.MembershipRevoked && c.Certificate() == nil
	})
}

func TestCAPersistsAndRefusesPartial(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	ca1, err := LoadOrCreateCA(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	ca2, err := LoadOrCreateCA(dir, now)
	if err != nil || ca2.Pin() != ca1.Pin() {
		t.Fatalf("reload: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(dir, CAKeyFile)); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("CA key permissions: %v", fi)
	}
	os.Remove(filepath.Join(dir, CAKeyFile))
	if _, err := LoadOrCreateCA(dir, now); err == nil {
		t.Fatal("half-present CA must not be replaced")
	}
}

func TestTokenFormat(t *testing.T) {
	sec, _ := newSecret()
	pin := "sha256:" + strings.Repeat("ab", 32)
	tok := Token{Secret: sec, CAPin: pin}
	got, err := ParseToken(" " + tok.String() + "\n")
	if err != nil || got != tok {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	for _, bad := range []string{"", "mrdn1", "mrdn2." + sec + "." + strings.Repeat("ab", 32), "mrdn1." + sec + ".zz", "mrdn1.short." + strings.Repeat("ab", 32)} {
		if _, err := ParseToken(bad); err == nil {
			t.Errorf("accepted %q", bad)
		} else if strings.Contains(err.Error(), sec) {
			t.Error("error echoes the secret")
		}
	}
}

// TestEnrollThrottle: repeated failed enrollments from one address are
// blocked (even with a valid token) until the window passes; other
// addresses are unaffected.
func TestEnrollThrottle(t *testing.T) {
	f := newFixture(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := f.svc.CA()
	sec, _ := newSecret()
	req := func(tok string) apiv1.EnrollRequest {
		return apiv1.EnrollRequest{Schema: apiv1.SchemaEnrollRequest, Token: tok, Hostname: "h1",
			Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "0.0.0-test"}
	}
	bad := req(Token{Secret: sec, CAPin: ca.Pin()}.String())
	for i := 0; i < maxEnrollFailures; i++ {
		_, _, err := f.svc.Enroll(f.ctx, key.Public(), bad, "192.0.2.1")
		wantCode(t, err, apiv1.CodePermissionDenied)
	}
	good := req(f.invite(time.Hour).Token)
	_, _, err = f.svc.Enroll(f.ctx, key.Public(), good, "192.0.2.1")
	wantCode(t, err, apiv1.CodeResourceExhausted)
	var e *apiv1.Error
	if !errorsAs(err, &e) || e.Details["retry_after_seconds"] == "" {
		t.Fatalf("no retry_after_seconds: %v", err)
	}
	if n := len(f.events("enroll.rejected")); n != maxEnrollFailures {
		t.Fatalf("enroll.rejected events = %d, want %d", n, maxEnrollFailures)
	}
	f.clock.Advance(enrollFailureWindow + time.Second)
	if _, created, err := f.svc.Enroll(f.ctx, key.Public(), good, "192.0.2.1"); err != nil || !created {
		t.Fatalf("after window: created=%v err=%v", created, err)
	}
	_, _, err = f.svc.Enroll(f.ctx, key.Public(), bad, "192.0.2.2")
	wantCode(t, err, apiv1.CodePermissionDenied)
}

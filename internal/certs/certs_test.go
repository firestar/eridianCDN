package certs

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/certs/acmetest"
	"eridian/internal/store"
)

var actor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeAcks reports every edge acknowledged when edges > 0.
type fakeAcks struct{ edges int }

func (a *fakeAcks) Acknowledged(func(*apiv1.ClusterSnapshot) bool) (int, int) {
	return a.edges, a.edges
}

type fixture struct {
	t     *testing.T
	ctx   context.Context
	clk   *clock
	st    *store.Store
	svc   *Service
	ca    *acmetest.CA
	acme  *acmetest.Server
	acks  *fakeAcks
	notes int
}

var testKey = bytes.Repeat([]byte{7}, 32)

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), clk: &clock{t: time.Now().UTC()}, ca: acmetest.NewCA(t, "Local Test CA"), acks: &fakeAcks{edges: 1}}
	st, err := store.Open(f.ctx, filepath.Join(t.TempDir(), "eridian.db"), store.Options{Now: f.clk.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	f.acme = acmetest.New(t)
	// The "edge": answers challenges from the snapshot material, as
	// publish.Edge does on its HTTP listener.
	f.acme.Fetch = func(domain, path string) (string, error) {
		var d *Delivery
		if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
			var err error
			d, err = f.svc.ReadDelivery(r)
			return err
		}); err != nil {
			return "", err
		}
		_, chals := d.For([]apiv1.NodeService{{Domains: []string{domain}}})
		for _, c := range chals {
			if apiv1.ACMEChallengePath+c.Token == path {
				return c.KeyAuthorization, nil
			}
		}
		return "", errors.New("404")
	}
	f.svc = New(auth.Static(st), Options{Now: f.clk.now, Changed: func() { f.notes++ }, Key: func() ([]byte, error) { return testKey, nil },
		ACME: &ACME{DirectoryURL: f.acme.URL(), Email: "ops@example.com"}, Acks: f.acks, Propagation: 300 * time.Millisecond})
	return f
}

// service writes a service using certificate certID directly.
func (f *fixture) service(certID string, domains ...string) apiv1.Service {
	f.t.Helper()
	sv := apiv1.Service{Schema: apiv1.SchemaService, ID: apiv1.NewID(apiv1.PrefixService), Name: "svc" + strings.ReplaceAll(domains[0], ".", ""),
		Domains: domains, PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS},
		Origin: apiv1.ServiceOrigin{ShareID: apiv1.NewID(apiv1.PrefixShare)}, PolicyTTLSeconds: 3600, Revision: 1,
		TLS: &apiv1.ServiceTLS{CertificateID: certID, HTTP2: true}}
	err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		if err := CheckService(&tx.ReadTx, &sv); err != nil {
			return err
		}
		_, err := tx.Create(apiv1.ResourceService, sv.ID, mustJSON(sv), store.Change{Actor: actor})
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return sv
}

func (f *fixture) delivery(svcs ...apiv1.Service) ([]apiv1.NodeCertificate, []apiv1.NodeChallenge) {
	f.t.Helper()
	var d *Delivery
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		var err error
		d, err = f.svc.ReadDelivery(r)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	var ns []apiv1.NodeService
	for _, sv := range svcs {
		ns = append(ns, apiv1.NodeService{Domains: sv.Domains, TLS: sv.TLS})
	}
	return d.For(ns)
}

func code(err error) apiv1.Code { return apiv1.CodeOf(err) }

func importReq(chain, key string) apiv1.CertificateRequest {
	return apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "imported", Source: apiv1.CertificateImported,
		CertificatePEM: chain, PrivateKeyPEM: key}
}

// TestImportedVersionsAndRollback: imported PEM is validated before it
// becomes a version (key match, chain order, names, validity, coverage of
// the services using it); a new upload keeps the replaced version for
// rollback; keys reach edges only through the delivery and never appear
// in documents or audit events.
func TestImportedVersionsAndRollback(t *testing.T) {
	f := newFixture(t)
	now := f.clk.now()
	chain1, key1 := f.ca.Pair(t, now.Add(-time.Hour), 30*24*time.Hour, "www.example.com", "*.cdn.example.com")
	_, otherKey := f.ca.Pair(t, now.Add(-time.Hour), 30*24*time.Hour, "www.example.com")
	expChain, expKey := f.ca.Pair(t, now.Add(-48*time.Hour), 24*time.Hour, "www.example.com")
	leafOnly := chain1[:strings.Index(chain1, "-----END CERTIFICATE-----")+len("-----END CERTIFICATE-----\n")]
	caPEM := chain1[len(leafOnly):]
	for name, c := range map[string]struct {
		chain, key string
		want       apiv1.Code
	}{
		"mismatched key": {chain1, otherKey, apiv1.CodeInvalidArgument},
		"expired":        {expChain, expKey, apiv1.CodeFailedPrecondition},
		"garbage":        {"not pem", key1, apiv1.CodeInvalidArgument},
		"chain reversed": {caPEM + leafOnly, key1, apiv1.CodeInvalidArgument},
		"key as cert":    {key1, key1, apiv1.CodeInvalidArgument},
	} {
		if _, err := f.svc.CreateCertificate(f.ctx, actor, importReq(c.chain, c.key)); code(err) != c.want {
			t.Errorf("%s: got %v, want %s", name, err, c.want)
		}
	}
	c, err := f.svc.CreateCertificate(f.ctx, actor, importReq(chain1, key1))
	if err != nil {
		t.Fatal(err)
	}
	if c.State != apiv1.CertificateActive || c.Current.Version != 1 || len(c.Domains) != 2 || c.Domains[1] != "*.cdn.example.com" || c.Current.Issuer != "Local Test CA" {
		t.Fatalf("imported: %+v %+v", c, c.Current)
	}
	// Services may use it only for covered names.
	sv := f.service(c.ID, "www.example.com", "img.cdn.example.com")
	bad := apiv1.Service{ID: apiv1.NewID(apiv1.PrefixService), Domains: []string{"example.com"}, TLS: &apiv1.ServiceTLS{CertificateID: c.ID}}
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error { return CheckService(r, &bad) }); code(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("uncovered domain: %v", err)
	}
	certs, _ := f.delivery(sv)
	if len(certs) != 1 || certs[0].Version != 1 || certs[0].Fingerprint != c.Current.Fingerprint {
		t.Fatalf("delivery: %+v", certs)
	}
	if _, err := tls.X509KeyPair([]byte(certs[0].CertificatePEM), []byte(certs[0].PrivateKeyPEM)); err != nil {
		t.Fatalf("delivered pair: %v", err)
	}

	// A new version that no longer covers a service's domain is refused;
	// the current version stays.
	narrow, narrowKey := f.ca.Pair(t, now.Add(-time.Hour), 60*24*time.Hour, "www.example.com")
	if _, err := f.svc.UpdateCertificate(f.ctx, actor, c.ID, c.Revision, importReq(narrow, narrowKey)); code(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("narrowing version: %v", err)
	}
	if _, err := f.svc.UpdateCertificate(f.ctx, actor, c.ID, 0, importReq(chain1, key1)); code(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("update without If-Match: %v", err)
	}
	chain2, key2 := f.ca.Pair(t, now.Add(-time.Hour), 60*24*time.Hour, "www.example.com", "*.cdn.example.com")
	c2, err := f.svc.UpdateCertificate(f.ctx, actor, c.ID, c.Revision, importReq(chain2, key2))
	if err != nil {
		t.Fatal(err)
	}
	if c2.Current.Version != 2 || c2.Previous.Version != 1 || c2.Previous.Fingerprint != c.Current.Fingerprint {
		t.Fatalf("v2: %+v / %+v", c2.Current, c2.Previous)
	}
	if certs, _ := f.delivery(sv); certs[0].Version != 2 {
		t.Fatalf("delivery after v2: %+v", certs[0].Version)
	}
	// Safe rollback: v1 serves again, v2 kept as previous.
	c3, err := f.svc.RollbackCertificate(f.ctx, actor, c.ID, c2.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if c3.Current.Version != 1 || c3.Previous.Version != 2 {
		t.Fatalf("rollback: %+v / %+v", c3.Current, c3.Previous)
	}
	if certs, _ := f.delivery(sv); certs[0].Version != 1 || certs[0].Fingerprint != c.Current.Fingerprint {
		t.Fatalf("delivery after rollback: %+v", certs[0].Version)
	}
	if _, err := f.svc.RollbackCertificate(f.ctx, actor, c.ID, c2.Revision); code(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale rollback: %v", err)
	}
	if _, err := f.svc.RenewCertificate(f.ctx, actor, c.ID); code(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("renew imported: %v", err)
	}
	// Expired versions read as expired and cannot be rolled back to.
	f.clk.add(31 * 24 * time.Hour)
	got, _ := f.svc.GetCertificate(f.ctx, c.ID)
	if got.State != apiv1.CertificateExpired {
		t.Fatalf("expired state: %s", got.State)
	}
	if _, err := f.svc.RollbackCertificate(f.ctx, actor, c.ID, got.Revision); err != nil {
		t.Fatalf("rollback to unexpired v2: %v", err)
	}
	got, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if _, err := f.svc.RollbackCertificate(f.ctx, actor, c.ID, got.Revision); code(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("rollback to expired v1: %v", err)
	}
	// Deletion is refused while a service uses the certificate.
	if err := f.svc.DeleteCertificate(f.ctx, actor, c.ID, got.Revision); code(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("delete in use: %v", err)
	}

	// No private key in stored documents or events; sealed key is not the
	// plaintext and fails to open under another key.
	keyBody := strings.Split(key2, "\n")[1]
	err = f.st.View(f.ctx, func(r *store.ReadTx) error {
		evs, err := r.Events(store.EventQuery{Limit: 1000})
		if err != nil {
			return err
		}
		for _, e := range evs {
			if b, _ := json.Marshal(e); bytes.Contains(b, []byte(keyBody)) || bytes.Contains(b, []byte("PRIVATE KEY")) {
				t.Errorf("event %s leaks key material", e.Type)
			}
		}
		res, err := r.Get(apiv1.ResourceCertificate, c.ID)
		if err != nil {
			return err
		}
		if bytes.Contains(res.Data, []byte("PRIVATE")) {
			t.Error("certificate document holds key material")
		}
		kr, err := r.Get(apiv1.ResourceCertificateKey, keyID(c.ID, 2))
		if err != nil {
			return err
		}
		if bytes.Contains(kr.Data, []byte(keyBody)) {
			t.Error("key record holds plaintext key")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	other := New(auth.Static(f.st), Options{Key: func() ([]byte, error) { return bytes.Repeat([]byte{9}, 32), nil }})
	var d *Delivery
	f.st.View(f.ctx, func(r *store.ReadTx) error { d, err = other.ReadDelivery(r); return err })
	if certs, _ := d.For([]apiv1.NodeService{{Domains: sv.Domains, TLS: sv.TLS}}); len(certs) != 0 {
		t.Fatal("key opened with the wrong encryption key")
	}

	// A key that cannot be opened yet because the controller is still
	// starting (the CA loads after the store) is left out of this build,
	// and a rebuild is scheduled so edges get the certificate shortly after
	// instead of at the next unrelated change (1.1.6 restart outage).
	defer func(d time.Duration) { deliveryRetry = d }(deliveryRetry)
	deliveryRetry = 20 * time.Millisecond
	var calls, notes atomic.Int32
	starting := New(auth.Static(f.st), Options{Changed: func() { notes.Add(1) }, Key: func() ([]byte, error) {
		if calls.Add(1) == 1 {
			return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
		}
		return testKey, nil
	}})
	f.st.View(f.ctx, func(r *store.ReadTx) error { d, err = starting.ReadDelivery(r); return err })
	if certs, _ := d.For([]apiv1.NodeService{{Domains: sv.Domains, TLS: sv.TLS}}); len(certs) != 0 {
		t.Fatal("delivered without a key")
	}
	for end := time.Now().Add(2 * time.Second); notes.Load() == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	if notes.Load() != 1 {
		t.Fatalf("rebuilds scheduled: %d", notes.Load())
	}
	f.st.View(f.ctx, func(r *store.ReadTx) error { d, err = starting.ReadDelivery(r); return err })
	if certs, _ := d.For([]apiv1.NodeService{{Domains: sv.Domains, TLS: sv.TLS}}); len(certs) != 1 {
		t.Fatalf("rebuild after the CA loaded still lacks the certificate: %v", certs)
	}
}

// TestManagedIssueRenewalFailureRollback: a managed certificate is issued
// over ACME (HTTP-01 answered from the delivered challenges); renewal
// failures keep the active version, back off and record the error; the
// next success installs v2 with v1 kept; rollback restores v1 and holds
// automatic renewal.
func TestManagedIssueRenewalFailureRollback(t *testing.T) {
	f := newFixture(t)
	c, err := f.svc.CreateCertificate(f.ctx, actor, apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "site",
		Source: apiv1.CertificateManaged, Domains: []string{"WWW.Example.com", "static.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	if c.State != apiv1.CertificatePending || c.Domains[0] != "www.example.com" || c.Renewal == nil {
		t.Fatalf("pending: %+v", c)
	}
	sv := f.service(c.ID, "www.example.com")
	if certs, _ := f.delivery(sv); len(certs) != 0 {
		t.Fatal("pending certificate delivered")
	}
	f.svc.Pass(f.ctx)
	c, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if c.State != apiv1.CertificateActive || c.Current == nil || c.Current.Version != 1 || c.Current.Issuer != "Fake ACME CA" ||
		c.Current.RenewAfter == nil || c.Renewal.LastSuccessAt == nil || c.Renewal.Failures != 0 {
		t.Fatalf("issued: %+v %+v %+v", c.State, c.Current, c.Renewal)
	}
	if want := c.Current.NotAfter.Add(-30 * 24 * time.Hour); !c.Current.RenewAfter.Equal(want) {
		t.Fatalf("renew_after %s, want %s", c.Current.RenewAfter, want)
	}
	v1 := c.Current.Fingerprint
	certs, chals := f.delivery(sv)
	if len(certs) != 1 || certs[0].Fingerprint != v1 || len(chals) != 0 {
		t.Fatalf("after issue: %d certs, %d leftover challenges", len(certs), len(chals))
	}
	// Not due: no new order.
	orders := f.acme.Count()
	f.svc.Pass(f.ctx)
	if f.acme.Count() != orders {
		t.Fatal("renewed before renew_after")
	}

	// Renewal due, validation fails: v1 stays active, failure recorded.
	f.clk.add(61 * 24 * time.Hour)
	f.acme.Set(true, false)
	f.svc.Pass(f.ctx)
	c, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if c.State != apiv1.CertificateActive || c.Current.Fingerprint != v1 || c.Renewal.Failures != 1 ||
		!strings.Contains(c.Renewal.LastError, "domain validation failed") || c.Renewal.NextAttemptAt == nil {
		t.Fatalf("failed renewal: %+v %+v", c.State, c.Renewal)
	}
	if certs, chals := f.delivery(sv); certs[0].Fingerprint != v1 || len(chals) != 0 {
		t.Fatal("failed renewal changed delivery or left challenges")
	}
	// Backoff: no attempt before next_attempt_at; it doubles.
	orders = f.acme.Count()
	f.svc.Pass(f.ctx)
	if f.acme.Count() != orders {
		t.Fatal("retried during backoff")
	}
	f.clk.add(DefaultRetryBase + time.Second)
	f.acme.Set(false, true)
	f.svc.Pass(f.ctx)
	c, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if c.Renewal.Failures != 2 || !strings.Contains(c.Renewal.LastError, "finalize") || c.Current.Fingerprint != v1 ||
		c.Renewal.NextAttemptAt.Sub(*c.Renewal.LastAttemptAt) != 2*DefaultRetryBase {
		t.Fatalf("second failure: %+v", c.Renewal)
	}

	// Recovery: v2 installed, v1 kept as previous.
	f.clk.add(2*DefaultRetryBase + time.Second)
	f.acme.Set(false, false)
	f.svc.Pass(f.ctx)
	c, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if c.Current.Version != 2 || c.Previous == nil || c.Previous.Fingerprint != v1 || c.Renewal.Failures != 0 || c.Renewal.LastError != "" {
		t.Fatalf("renewed: %+v %+v %+v", c.Current, c.Previous, c.Renewal)
	}
	if certs, _ := f.delivery(sv); certs[0].Version != 2 {
		t.Fatal("v2 not delivered")
	}
	// Rollback to v1 holds automatic renewal (v1 is past renew_after).
	c, err = f.svc.RollbackCertificate(f.ctx, actor, c.ID, c.Revision)
	if err != nil || c.Current.Fingerprint != v1 || c.Renewal.NextAttemptAt == nil {
		t.Fatalf("rollback: %v %+v", err, c.Renewal)
	}
	orders = f.acme.Count()
	f.svc.Pass(f.ctx)
	if f.acme.Count() != orders {
		t.Fatal("renewed during rollback hold")
	}
	if certs, _ := f.delivery(sv); certs[0].Fingerprint != v1 {
		t.Fatal("rollback not delivered")
	}
	// An operator renewal overrides the hold.
	if _, err := f.svc.RenewCertificate(f.ctx, actor, c.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.Pass(f.ctx)
	c, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if c.Current.Version != 3 || c.Previous.Fingerprint != v1 || c.Renewal.Requested {
		t.Fatalf("forced renewal: %+v %+v", c.Current, c.Renewal)
	}
}

// TestManagedIssuanceFailures: without ACME configuration, or without any
// edge to answer the challenge, issuance fails visibly (state failed, no
// version) instead of hanging.
func TestManagedIssuanceFailures(t *testing.T) {
	f := newFixture(t)
	f.acks.edges = 0
	req := apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "lonely", Source: apiv1.CertificateManaged,
		Domains: []string{"lonely.example.com"}}
	c, err := f.svc.CreateCertificate(f.ctx, actor, req)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.Pass(f.ctx)
	c, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if c.State != apiv1.CertificateFailed || !strings.Contains(c.Renewal.LastError, "no online edge serves lonely.example.com") {
		t.Fatalf("no edge: %+v %+v", c.State, c.Renewal)
	}
	noACME := New(auth.Static(f.st), Options{Now: f.clk.now, Key: func() ([]byte, error) { return testKey, nil }})
	f.clk.add(time.Hour)
	noACME.Pass(f.ctx)
	c, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if !strings.Contains(c.Renewal.LastError, "ACME is not configured") || c.Renewal.Failures != 2 {
		t.Fatalf("no acme: %+v", c.Renewal)
	}
	// Wildcards cannot be ordered over HTTP-01; unclaimed checks run.
	req.Name, req.Domains = "wild", []string{"*.example.com"}
	if _, err := f.svc.CreateCertificate(f.ctx, actor, req); code(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("wildcard managed: %v", err)
	}
	req.Name, req.Domains = "LONELY", []string{"x.example.com"}
	if _, err := f.svc.CreateCertificate(f.ctx, actor, req); code(err) != apiv1.CodeAlreadyExists {
		t.Fatalf("duplicate name: %v", err)
	}
}

// TestManagedLostDomainBacksOff: when the owner no longer may use a
// domain (another customer claimed it), the issuer orders nothing, records
// the failure and backs off instead of retrying every pass.
func TestManagedLostDomainBacksOff(t *testing.T) {
	f := newFixture(t)
	c, err := f.svc.CreateCertificate(f.ctx, actor, apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "taken",
		Source: apiv1.CertificateManaged, Domains: []string{"taken.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	cu := apiv1.Customer{Schema: apiv1.SchemaCustomer, ID: apiv1.NewID(apiv1.PrefixCustomer), Name: "other", Domains: []string{"taken.example.com"}, Revision: 1}
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceCustomer, cu.ID, mustJSON(cu), store.Change{Actor: actor})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	orders := f.acme.Count()
	f.svc.Pass(f.ctx)
	c, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if f.acme.Count() != orders {
		t.Fatal("ordered a certificate for a domain the owner lost")
	}
	if c.Renewal.Failures != 1 || c.Renewal.NextAttemptAt == nil || !strings.Contains(c.Renewal.LastError, "claimed by another customer") {
		t.Fatalf("lost domain: %+v", c.Renewal)
	}
	f.svc.Pass(f.ctx)
	if c2, _ := f.svc.GetCertificate(f.ctx, c.ID); c2.Renewal.Failures != 1 {
		t.Fatalf("retried during backoff: %+v", c2.Renewal)
	}
}

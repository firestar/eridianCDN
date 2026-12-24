package certs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/hostedtest"
	"eridian/internal/auth"
	"eridian/internal/certs"
	"eridian/internal/certs/acmetest"
	"eridian/internal/store"
)

// DNS-01 through a DNS provider of kind eridian (card D4): the challenge
// records go into a hosted domain served by two real nameserver engines;
// the fake CA validates by asking one of them, as a real CA asks the
// zone's nameservers.

type hclock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *hclock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *hclock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type allAcked struct{}

func (allAcked) Acknowledged(func(*apiv1.ClusterSnapshot) bool) (int, int) { return 1, 1 }

type hostedCerts struct {
	t    *testing.T
	ctx  context.Context
	clk  *hclock
	st   *store.Store
	env  *hostedtest.Env
	acme *acmetest.Server
	dns  *acmedns.Service
	svc  *certs.Service
	prov apiv1.DNSProvider
}

var certActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}

func newHostedCerts(t *testing.T) *hostedCerts {
	t.Helper()
	h := &hostedCerts{t: t, ctx: context.Background(), clk: &hclock{t: time.Now().UTC()}}
	st, err := store.Open(h.ctx, filepath.Join(t.TempDir(), "eridian.db"), store.Options{Now: h.clk.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h.st = st
	h.env = hostedtest.New(t, st, "example.com", 2)
	h.acme = acmetest.New(t)
	h.acme.LookupTXT = h.env.LookupTXT
	h.restart()
	h.prov, err = h.dns.Create(h.ctx, hostedtest.Owner, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "hosted",
		Kind: apiv1.DNSEridian, Zones: []string{"example.com"}, PropagationSeconds: 10})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// restart builds the controller's services anew over the same store (a
// controller restart): hosted domains, DNS providers, certificates.
func (h *hostedCerts) restart() {
	h.env.Hosted = h.env.NewHosted()
	h.dns = acmedns.New(auth.Static(h.st), acmedns.Options{Dial: h.env.Dial, Poll: 20 * time.Millisecond})
	h.dns.UseHosted(h.env.Hosted)
	h.svc = certs.New(auth.Static(h.st), certs.Options{Now: h.clk.now, Key: func() ([]byte, error) { return bytes.Repeat([]byte{7}, 32), nil },
		ACME: &certs.ACME{DirectoryURL: h.acme.URL(), Email: "ops@example.com"}, Acks: allAcked{}, DNS: h.dns, Propagation: 300 * time.Millisecond})
}

func (h *hostedCerts) get(id string) apiv1.Certificate {
	h.t.Helper()
	c, err := h.svc.GetCertificate(h.ctx, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

// noChallenge fails when the hosted domain still has a challenge set.
func (h *hostedCerts) noChallenge(when string) {
	h.t.Helper()
	if rs := h.env.Set("_acme-challenge", apiv1.RecordTXT); rs != nil {
		h.t.Fatalf("%s: challenge left in the hosted domain: %+v", when, rs)
	}
}

func (h *hostedCerts) wildcard() apiv1.Certificate {
	h.t.Helper()
	c, err := h.svc.CreateCertificate(h.ctx, certActor, apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "wild",
		Source: apiv1.CertificateManaged, Domains: []string{"example.com", "*.example.com"},
		Challenges: []apiv1.CertificateChallenge{{Domain: "example.com", Type: apiv1.ChallengeDNS01, DNSProviderID: h.prov.ID},
			{Domain: "*.example.com", Type: apiv1.ChallengeDNS01, DNSProviderID: h.prov.ID}}})
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

// TestHostedDNS01WildcardIssueRenewNodeDown: a wildcard and apex
// certificate validated over DNS-01 in a hosted domain is issued and
// renewed; every attempt leaves no challenge behind and the history has
// acme entries. With one nameserver down the renewal fails with the
// server named and retries; once it is back the renewal succeeds. The
// hosted domain cannot be deleted while the certificate uses it.
func TestHostedDNS01WildcardIssueRenewNodeDown(t *testing.T) {
	h := newHostedCerts(t)
	c := h.wildcard()
	rd := h.svc.CertificateReadiness(h.ctx, c)
	if !rd.Ready || len(rd.Domains) != 2 {
		t.Fatalf("readiness %+v", rd)
	}
	h.svc.Pass(h.ctx)
	c = h.get(c.ID)
	if c.State != apiv1.CertificateActive || c.Current == nil || c.Renewal.LastError != "" {
		t.Fatalf("not issued: %+v %+v", c.State, c.Renewal)
	}
	for _, d := range []string{"example.com", "*.example.com", "a.example.com"} {
		if !apiv1.CertificateCovers(c.Current.DNSNames, d) {
			t.Fatalf("%s not covered by %v", d, c.Current.DNSNames)
		}
	}
	if h.acme.Validated("dns-01") != 2 {
		t.Fatalf("dns-01 validations %d", h.acme.Validated("dns-01"))
	}
	h.noChallenge("after issue")
	acme := 0
	for _, e := range h.env.History() {
		if e.Kind == apiv1.HistoryACME {
			acme++
		}
	}
	if acme < 2 {
		t.Fatalf("history has %d acme entries", acme)
	}

	err := h.env.Hosted.Delete(h.ctx, hostedtest.Owner, h.env.Domain.ID, h.env.Current().Revision)
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "certificate(s) "+c.ID) {
		t.Fatalf("delete of a domain a certificate uses: %v", err)
	}

	// Renewal.
	h.clk.add(61 * 24 * time.Hour)
	h.svc.Pass(h.ctx)
	c = h.get(c.ID)
	if c.Current.Version != 2 || c.Renewal.LastError != "" {
		t.Fatalf("renewal: %+v %+v", c.Current, c.Renewal)
	}
	h.noChallenge("after renewal")

	// One nameserver down: the attempt fails naming it; the certificate
	// keeps version 2 and retries later; nothing is left behind.
	h.env.Servers[1].Down()
	if _, err := h.svc.RenewCertificate(h.ctx, certActor, c.ID); err != nil {
		t.Fatal(err)
	}
	h.svc.Pass(h.ctx)
	c = h.get(c.ID)
	if c.Current.Version != 2 || c.Renewal.Failures != 1 || c.Renewal.NextAttemptAt == nil ||
		!strings.Contains(c.Renewal.LastError, "ns2.example.com") || !strings.Contains(c.Renewal.LastError, "offline") {
		t.Fatalf("renewal with a nameserver down: %+v", c.Renewal)
	}
	h.noChallenge("after the failed attempt")

	// Back up: the retry succeeds.
	h.env.Servers[1].Up()
	h.clk.add(certs.DefaultRetryBase + time.Second)
	h.svc.Pass(h.ctx)
	c = h.get(c.ID)
	if c.Current.Version != 3 || c.Renewal.Failures != 0 || c.Renewal.LastError != "" {
		t.Fatalf("retry after the nameserver came back: %+v %+v", c.Current, c.Renewal)
	}
	h.noChallenge("after the retry")
}

// TestHostedDNS01ControllerRestart: the controller stops after the
// challenge was written into the hosted domain (and served) but before
// cleanup; after the restart the issuer removes it from the hosted domain
// and issuance through the restarted services works.
func TestHostedDNS01ControllerRestart(t *testing.T) {
	h := newHostedCerts(t)
	c := h.wildcard()
	// The interrupted attempt: record kept for cleanup, value published.
	rec := map[string]any{"token": "interruptedtoken0000000", "domain": "*.example.com", "certificate_id": c.ID,
		"created_at": time.Now().UTC(), "type": apiv1.ChallengeDNS01, "dns_provider_id": h.prov.ID, "value": "left-over"}
	b, _ := json.Marshal(rec)
	if err := h.st.Update(h.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceACMEChallenge, "interruptedtoken0000000", b, store.Change{Actor: certActor})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.dns.Present(h.ctx, h.prov.ID, "*.example.com", []string{"left-over"}); err != nil {
		t.Fatal(err)
	}
	if rs := h.env.Set("_acme-challenge", apiv1.RecordTXT); rs == nil || rs.Owner != apiv1.OwnerACME || rs.OwnerRef != c.ID {
		t.Fatalf("challenge before the restart: %+v", rs)
	}

	h.restart()
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	go func() { _ = h.svc.Run(ctx); close(done) }()
	deadline := time.Now().Add(20 * time.Second)
	for h.env.Set("_acme-challenge", apiv1.RecordTXT) != nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	h.noChallenge("after the restart")
	c = h.get(c.ID)
	if c.State != apiv1.CertificateActive {
		// Run issues the pending certificate too; if it did not get to it
		// yet, a pass does.
		h.svc.Pass(h.ctx)
		c = h.get(c.ID)
	}
	if c.State != apiv1.CertificateActive || c.Current == nil {
		t.Fatalf("issuance after the restart: %+v %+v", c.State, c.Renewal)
	}
	h.noChallenge("after issuance")
}

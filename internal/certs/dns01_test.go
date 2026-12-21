package certs

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/auth"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// dnsFixture adds a DNS provider (Cloudflare mock) to the certificate
// fixture; the mock CA validates dns-01 against the mock nameserver.
func dnsFixture(t *testing.T) (*fixture, *dnstest.Server, apiv1.DNSProvider) {
	t.Helper()
	f := newFixture(t)
	dns := dnstest.New(t, "example.com")
	sec := secrets.New(auth.Static(f.st), secrets.Options{Dir: filepath.Join(t.TempDir(), "secrets")})
	ad := acmedns.New(auth.Static(f.st), acmedns.Options{Secrets: sec, Endpoints: dns.Endpoints(), Poll: 20 * time.Millisecond})
	ad.Register()
	user := apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	data, _ := json.Marshal(dns.Credential("cloudflare"))
	cred, _, err := sec.Create(f.ctx, user, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "cf", Data: data}, "password")
	if err != nil {
		t.Fatal(err)
	}
	p, err := ad.Create(f.ctx, user, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "cf", Kind: apiv1.DNSCloudflare,
		AuthRef: cred.ID, Zones: []string{"example.com"}, Nameservers: []string{dns.DNSAddr()}, PropagationSeconds: 10})
	if err != nil {
		t.Fatal(err)
	}
	f.svc.SetDNS(ad)
	f.acme.LookupTXT = func(name string) ([]string, error) { return dns.TXT(name), nil }
	return f, dns, p
}

func challengeCount(t *testing.T, f *fixture) int {
	t.Helper()
	n := 0
	_ = f.st.View(f.ctx, func(r *store.ReadTx) error {
		return listAll(r, apiv1.ResourceACMEChallenge, func(store.Resource) error { n++; return nil })
	})
	return n
}

// TestDNS01IssuanceWithWildcard issues one certificate whose apex and
// wildcard are validated over dns-01 (both values at the same
// _acme-challenge name) and whose www name uses http-01 through the
// edges. TXT records are gone afterwards; DNS-01 values never reach
// edge snapshots.
func TestDNS01IssuanceWithWildcard(t *testing.T) {
	f, dns, p := dnsFixture(t)
	dns.Lag = 100 * time.Millisecond
	ch := []apiv1.CertificateChallenge{{Domain: "*.Example.com", Type: apiv1.ChallengeDNS01, DNSProviderID: p.ID},
		{Domain: "example.com", Type: apiv1.ChallengeDNS01, DNSProviderID: p.ID}, {Domain: "www.example.com", Type: apiv1.ChallengeHTTP01}}
	req := apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "wild", Source: apiv1.CertificateManaged,
		Domains: []string{"example.com", "*.example.com", "www.example.com"}, Challenges: ch}
	c, err := f.svc.CreateCertificate(f.ctx, actor, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Challenges) != 2 || c.Challenges[0].Domain != "example.com" || c.Challenges[1].Domain != "*.example.com" {
		t.Fatalf("challenges not normalized: %+v", c.Challenges)
	}
	rd := f.svc.CertificateReadiness(f.ctx, c)
	if !rd.ACMEEnabled || !rd.Ready || len(rd.Domains) != 3 || rd.Domains[0].Challenge != apiv1.ChallengeDNS01 || rd.Domains[2].Challenge != apiv1.ChallengeHTTP01 {
		t.Fatalf("readiness %+v", rd)
	}
	// Seen during the attempt: DNS values are not in edge snapshots.
	f.acme.Fetch = func(orig func(string, string) (string, error)) func(string, string) (string, error) {
		return func(d, path string) (string, error) {
			_, chals := f.delivery(apiv1.Service{Domains: []string{"example.com", "www.example.com"}})
			for _, x := range chals {
				if x.Domain == "example.com" {
					t.Errorf("dns-01 value delivered to edges: %+v", x)
				}
			}
			if got := dns.TXT("_acme-challenge.example.com"); len(got) != 2 {
				t.Errorf("both TXT values should be published during validation, got %v", got)
			}
			return orig(d, path)
		}
	}(f.acme.Fetch)
	f.svc.Pass(f.ctx)
	c, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if c.State != apiv1.CertificateActive || c.Current == nil || c.Renewal.LastError != "" {
		t.Fatalf("not issued: %+v %+v", c, c.Renewal)
	}
	for _, d := range []string{"*.example.com", "example.com", "www.example.com", "a.example.com"} {
		if !apiv1.CertificateCovers(c.Current.DNSNames, d) {
			t.Fatalf("%s not covered by %v", d, c.Current.DNSNames)
		}
	}
	if f.acme.Validated("dns-01") != 2 || f.acme.Validated("http-01") != 1 {
		t.Fatalf("validations dns=%d http=%d", f.acme.Validated("dns-01"), f.acme.Validated("http-01"))
	}
	if n := dns.Names(); len(n) != 0 {
		t.Fatalf("TXT records left: %v", n)
	}
	if dns.Calls("cf.create") != 2 || dns.Calls("cf.delete") != 2 {
		t.Fatalf("cloudflare calls create=%d delete=%d", dns.Calls("cf.create"), dns.Calls("cf.delete"))
	}
	if n := challengeCount(t, f); n != 0 {
		t.Fatalf("%d challenge records left", n)
	}
}

// TestDNS01Validation: wildcards need dns-01, providers must exist,
// challenges belong to managed certificates and changing them retries a
// failed certificate at once.
func TestDNS01Validation(t *testing.T) {
	f, dns, p := dnsFixture(t)
	mk := func(domains []string, ch []apiv1.CertificateChallenge) error {
		_, err := f.svc.CreateCertificate(f.ctx, actor, apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "c" + apiv1.NewID(apiv1.PrefixEvent)[4:12],
			Source: apiv1.CertificateManaged, Domains: domains, Challenges: ch})
		return err
	}
	if err := mk([]string{"*.example.com"}, nil); code(err) != apiv1.CodeInvalidArgument || !strings.Contains(err.Error(), "dns-01") {
		t.Fatalf("wildcard over http-01: %v", err)
	}
	if err := mk([]string{"a.example.com"}, []apiv1.CertificateChallenge{{Domain: "b.example.com", Type: apiv1.ChallengeDNS01, DNSProviderID: p.ID}}); code(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("challenge for another domain: %v", err)
	}
	if err := mk([]string{"a.example.com"}, []apiv1.CertificateChallenge{{Domain: "a.example.com", Type: apiv1.ChallengeDNS01}}); code(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("dns-01 without provider: %v", err)
	}
	if err := mk([]string{"a.example.com"}, []apiv1.CertificateChallenge{{Domain: "a.example.com", Type: apiv1.ChallengeDNS01,
		DNSProviderID: apiv1.NewID(apiv1.PrefixDNSProvider)}}); code(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("unknown provider: %v", err)
	}

	// A domain outside the provider's zones fails at issuance with the
	// reason; switching it to http-01 retries at once.
	f.acks.edges = 1
	c, err := f.svc.CreateCertificate(f.ctx, actor, apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "other",
		Source: apiv1.CertificateManaged, Domains: []string{"cdn.example.org"},
		Challenges: []apiv1.CertificateChallenge{{Domain: "cdn.example.org", Type: apiv1.ChallengeDNS01, DNSProviderID: p.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	if rd := f.svc.CertificateReadiness(f.ctx, c); rd.Ready || rd.Domains[0].Status != apiv1.ReadyBlocking {
		t.Fatalf("readiness outside zone %+v", rd)
	}
	f.svc.Pass(f.ctx)
	c, _ = f.svc.GetCertificate(f.ctx, c.ID)
	if c.State != apiv1.CertificateFailed || !strings.Contains(c.Renewal.LastError, "none of DNS provider") || c.Renewal.NextAttemptAt == nil {
		t.Fatalf("failure %+v", c.Renewal)
	}
	c, err = f.svc.UpdateCertificate(f.ctx, actor, c.ID, c.Revision, apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "other",
		Source: apiv1.CertificateManaged, Domains: []string{"cdn.example.org"}})
	if err != nil || len(c.Challenges) != 0 || c.Renewal.NextAttemptAt != nil {
		t.Fatalf("switch to http-01: %v %+v", err, c.Renewal)
	}
	f.svc.Pass(f.ctx)
	if c, _ = f.svc.GetCertificate(f.ctx, c.ID); c.State != apiv1.CertificateActive {
		t.Fatalf("http-01 retry: %+v", c.Renewal)
	}
	_ = dns
}

// TestDNS01CleanupAfterRestart: TXT records an interrupted attempt left
// are removed when the issuer starts.
func TestDNS01CleanupAfterRestart(t *testing.T) {
	f, dns, p := dnsFixture(t)
	ad := f.svc.dns()
	if err := ad.Present(f.ctx, p.ID, "www.example.com", []string{"left-over"}); err != nil {
		t.Fatal(err)
	}
	rec := challengeRecord{Token: "leftovertoken0000000000", Domain: "www.example.com", CertificateID: apiv1.NewID(apiv1.PrefixCertificate),
		CreatedAt: time.Now(), Type: apiv1.ChallengeDNS01, DNSProviderID: p.ID, Value: "left-over"}
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceACMEChallenge, rec.Token, mustJSON(rec), store.Change{Actor: actor})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { _ = f.svc.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for (len(dns.Names()) > 0 || challengeCount(t, f) > 0) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if n := dns.Names(); len(n) != 0 || challengeCount(t, f) != 0 {
		t.Fatalf("left after restart: %v, %d records", n, challengeCount(t, f))
	}
}

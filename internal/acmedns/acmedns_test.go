package acmedns_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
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

var user = apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}

type fixture struct {
	t   *testing.T
	ctx context.Context
	st  *store.Store
	sec *secrets.Service
	svc *acmedns.Service
	dns *dnstest.Server
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), dns: dnstest.New(t, "example.com", "example.net")}
	st, err := store.Open(f.ctx, filepath.Join(t.TempDir(), "eridian.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	f.sec = secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(t.TempDir(), "secrets")})
	f.svc = acmedns.New(auth.Static(st), acmedns.Options{Secrets: f.sec, Endpoints: f.dns.Endpoints(), Poll: 20 * time.Millisecond,
		LookupNS: func(context.Context, string) ([]string, error) {
			t.Error("NS lookup with nameservers set")
			return nil, nil
		}})
	f.svc.Register()
	return f
}

func (f *fixture) credential(kind apiv1.DNSProviderKind, data map[string]string) apiv1.StoredCredential {
	f.t.Helper()
	b, _ := json.Marshal(data)
	e, chk, err := f.sec.Create(f.ctx, user, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: kind.CredentialKind(),
		Name: string(kind) + " key", Data: b}, "password")
	if err != nil {
		f.t.Fatalf("credential %s: %v (check %+v)", kind, err, chk)
	}
	return e
}

func (f *fixture) provider(kind apiv1.DNSProviderKind, ref string) apiv1.DNSProvider {
	f.t.Helper()
	req := apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "dns_" + string(kind), Kind: kind, AuthRef: ref,
		Zones: []string{"Example.COM", "example.net"}, Nameservers: []string{f.dns.DNSAddr()}, PropagationSeconds: 10}
	switch kind {
	case apiv1.DNSAzure:
		req.Settings = apiv1.DNSProviderSettings{SubscriptionID: f.dns.AzureSub, ResourceGroup: f.dns.AzureRG}
	case apiv1.DNSRFC2136:
		req.Settings = apiv1.DNSProviderSettings{Server: f.dns.TCPAddr(), TSIGKeyName: f.dns.TSIGName}
	}
	p, err := f.svc.Create(f.ctx, user, req)
	if err != nil {
		f.t.Fatalf("provider %s: %v", kind, err)
	}
	return p
}

// TestProvidersPresentPropagateCleanUp runs every provider kind against
// its mock: credential check, provider test (zones found), two values on
// one name (example.com and *.example.com share _acme-challenge), the
// propagation wait, and cleanup that keeps the other value.
func TestProvidersPresentPropagateCleanUp(t *testing.T) {
	for _, kind := range apiv1.DNSProviderKinds() {
		t.Run(string(kind), func(t *testing.T) {
			f := newFixture(t)
			f.dns.Lag = 150 * time.Millisecond
			cred := f.credential(kind, f.dns.Credential(string(kind)))
			p := f.provider(kind, cred.ID)
			if p.Zones[0] != "example.com" || p.LastTest != nil {
				t.Fatalf("provider %+v", p)
			}
			p, err := f.svc.Test(f.ctx, user, p.ID)
			if err != nil || p.LastTest == nil || !p.LastTest.OK || len(p.LastTest.Zones) != 2 {
				t.Fatalf("test: %v %+v", err, p.LastTest)
			}
			if chk := f.svc.Readiness(f.ctx, p.ID, "*.example.com"); apiv1.WorstStatus(chk) != apiv1.ReadyOK {
				t.Fatalf("readiness %+v", chk)
			}
			start := time.Now()
			if err := f.svc.Present(f.ctx, p.ID, "example.com", []string{"value-apex"}); err != nil {
				t.Fatal(err)
			}
			if time.Since(start) < f.dns.Lag {
				t.Fatalf("returned before the record was visible (%s)", time.Since(start))
			}
			if err := f.svc.Present(f.ctx, p.ID, "*.example.com", []string{"value-wild"}); err != nil {
				t.Fatal(err)
			}
			got := f.dns.TXT("_acme-challenge.example.com")
			slices.Sort(got)
			if !slices.Equal(got, []string{"value-apex", "value-wild"}) {
				t.Fatalf("TXT %v", got)
			}
			if err := f.svc.Present(f.ctx, p.ID, "www.example.net", []string{"value-net"}); err != nil {
				t.Fatal(err)
			}
			if err := f.svc.CleanUp(f.ctx, p.ID, "example.com", []string{"value-apex"}); err != nil {
				t.Fatal(err)
			}
			if got := f.dns.Records("_acme-challenge.example.com"); !slices.Equal(got, []string{"value-wild"}) {
				t.Fatalf("after cleanup of one value: %v", got)
			}
			for _, d := range [][2]string{{"*.example.com", "value-wild"}, {"www.example.net", "value-net"}} {
				if err := f.svc.CleanUp(f.ctx, p.ID, d[0], []string{d[1]}); err != nil {
					t.Fatal(err)
				}
			}
			if n := f.dns.Names(); len(n) != 0 {
				t.Fatalf("records left: %v", n)
			}
			// Cleanup of a record that is gone is not an error.
			if err := f.svc.CleanUp(f.ctx, p.ID, "example.com", []string{"value-apex"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestCloudflareAccountToken: an account-owned API token (cfat_...) is
// refused by /user/tokens/verify but works on zones; the credential check
// accepts it by listing zones, and the provider then works as usual.
func TestCloudflareAccountToken(t *testing.T) {
	f := newFixture(t)
	f.dns.CloudflareAccountToken = true
	cred := f.credential(apiv1.DNSCloudflare, f.dns.Credential("cloudflare"))
	p := f.provider(apiv1.DNSCloudflare, cred.ID)
	if p, err := f.svc.Test(f.ctx, user, p.ID); err != nil || p.LastTest == nil || !p.LastTest.OK {
		t.Fatalf("test: %v %+v", err, p.LastTest)
	}
}

// TestFailuresExplainWithoutSecrets: wrong credentials, a domain outside
// the zones, a record that never propagates and a bad TSIG key fail with
// messages that name the cause and never the secret.
func TestFailuresExplainWithoutSecrets(t *testing.T) {
	f := newFixture(t)
	// Credential checks refuse bad keys before anything is stored.
	b, _ := json.Marshal(map[string]string{"api_token": "wrong-token-value-123"})
	if _, chk, err := f.sec.Create(f.ctx, user, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: "dns.cloudflare", Name: "bad", Data: b}, "password"); err == nil || chk == nil || chk.OK || strings.Contains(chk.Error, "wrong-token") {
		t.Fatalf("bad cloudflare token stored: %v %+v", err, chk)
	}
	b, _ = json.Marshal(map[string]string{"api_token": "x", "extra": "y"})
	if _, _, err := f.sec.Create(f.ctx, user, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: "dns.cloudflare", Name: "bad2", Data: b}, "password"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("unknown field: %v", err)
	}

	// RFC 2136 with the wrong TSIG secret: NOTAUTH.
	good := f.dns.Credential("rfc2136")
	cred := f.credential(apiv1.DNSRFC2136, map[string]string{"tsig_secret": "d3Jvbmctc2VjcmV0LXdyb25nLXNlY3JldA=="})
	p := f.provider(apiv1.DNSRFC2136, cred.ID)
	p, _ = f.svc.Test(f.ctx, user, p.ID)
	if p.LastTest.OK || !strings.Contains(p.LastTest.Message, "NOTAUTH") || f.dns.Calls("rfc2136.badsig") == 0 {
		t.Fatalf("bad TSIG test: %+v", p.LastTest)
	}
	if chk := f.svc.Readiness(f.ctx, p.ID, "www.example.com"); apiv1.WorstStatus(chk) != apiv1.ReadyWarning {
		t.Fatalf("readiness after failed test %+v", chk)
	}
	if err := f.svc.Present(f.ctx, p.ID, "www.example.com", []string{"v"}); err == nil || !strings.Contains(err.Error(), "NOTAUTH") {
		t.Fatalf("present with bad key: %v", err)
	}
	_ = good

	// Domain outside the zones.
	if chk := f.svc.Readiness(f.ctx, p.ID, "www.example.org"); apiv1.WorstStatus(chk) != apiv1.ReadyBlocking || chk[0].ID != "dns_zone" {
		t.Fatalf("outside zone readiness %+v", chk)
	}
	if err := f.svc.Present(f.ctx, p.ID, "www.example.org", []string{"v"}); err == nil || !strings.Contains(err.Error(), "none of DNS provider") {
		t.Fatalf("outside zone: %v", err)
	}

	// Propagation timeout: the nameserver never shows the record.
	cf := f.provider(apiv1.DNSCloudflare, f.credential(apiv1.DNSCloudflare, f.dns.Credential("cloudflare")).ID)
	req := apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: cf.Name, Kind: cf.Kind, AuthRef: cf.AuthRef,
		Zones: cf.Zones, Nameservers: cf.Nameservers, PropagationSeconds: 10}
	if cf, err := f.svc.Update(f.ctx, user, cf.ID, cf.Revision, req); err != nil || cf.Revision != 2 {
		t.Fatalf("update: %v", err)
	}
	f.dns.Lag = time.Hour
	ctx, cancel := context.WithTimeout(f.ctx, 300*time.Millisecond)
	defer cancel()
	if err := f.svc.Present(ctx, cf.ID, "a.example.com", []string{"slow"}); err == nil {
		t.Fatal("present succeeded although the record never propagated")
	}

	// Kind mismatch and missing credential are refused.
	req.Kind = apiv1.DNSRoute53
	if _, err := f.svc.Create(f.ctx, user, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "mismatch", Kind: apiv1.DNSRoute53,
		AuthRef: cf.AuthRef, Zones: []string{"example.com"}}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("kind mismatch: %v", err)
	}
	if _, err := f.svc.Create(f.ctx, user, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "dup", Kind: apiv1.DNSCloudflare,
		AuthRef: cf.AuthRef, Zones: []string{"example.com"}, Settings: apiv1.DNSProviderSettings{Server: "ns:53"}}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("settings of another kind: %v", err)
	}
	if _, err := f.svc.Create(f.ctx, user, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: cf.Name, Kind: apiv1.DNSCloudflare,
		AuthRef: cf.AuthRef, Zones: []string{"example.com"}}); apiv1.CodeOf(err) != apiv1.CodeAlreadyExists {
		t.Fatalf("duplicate name: %v", err)
	}
}

// TestProviderInUse: a provider named by a certificate's dns-01
// challenge cannot be deleted, nor its credential.
func TestProviderInUse(t *testing.T) {
	f := newFixture(t)
	cred := f.credential(apiv1.DNSCloudflare, f.dns.Credential("cloudflare"))
	p := f.provider(apiv1.DNSCloudflare, cred.ID)
	c := apiv1.Certificate{Schema: apiv1.SchemaCertificate, ID: apiv1.NewID(apiv1.PrefixCertificate), Name: "wild", Source: apiv1.CertificateManaged,
		Domains: []string{"*.example.com"}, State: apiv1.CertificatePending, Renewal: &apiv1.CertificateRenewal{}, Revision: 1,
		Challenges: []apiv1.CertificateChallenge{{Domain: "*.example.com", Type: apiv1.ChallengeDNS01, DNSProviderID: p.ID}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceCertificate, c.ID, mustJSON(c), store.Change{Actor: user})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.svc.Get(f.ctx, p.ID); got.UsedBy != 1 {
		t.Fatalf("used_by %d", got.UsedBy)
	}
	if err := f.svc.Delete(f.ctx, user, p.ID, p.Revision); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("delete in use: %v", err)
	}
	if err := f.sec.Delete(f.ctx, user, cred.ID, cred.Revision); err == nil {
		t.Fatal("credential in use deleted")
	}
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Delete(apiv1.ResourceCertificate, c.ID, 1, store.Change{Actor: user})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Delete(f.ctx, user, p.ID, p.Revision); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

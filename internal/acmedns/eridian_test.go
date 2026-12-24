package acmedns_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/hostedtest"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// hostedFixture is a hosted domain example.com on two nameservers and a
// DNS provider service wired to it.
func hostedFixture(t *testing.T) (*hostedtest.Env, *acmedns.Service, *store.Store) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "eridian.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := acmedns.New(auth.Static(st), acmedns.Options{Poll: 20 * time.Millisecond})
	if hasEridian(svc.HostedKinds(context.Background())) {
		t.Fatal("kind eridian offered before any hosted domain exists")
	}
	env := hostedtest.New(t, st, "example.com", 2)
	svc = acmedns.New(auth.Static(st), acmedns.Options{Poll: 20 * time.Millisecond, Dial: env.Dial})
	svc.UseHosted(env.Hosted)
	return env, svc, st
}

func hasEridian(l apiv1.DNSProviderKindList) bool {
	return slices.ContainsFunc(l.Kinds, func(k apiv1.DNSProviderKindInfo) bool { return k.Kind == apiv1.DNSEridian })
}

func eridianProvider(t *testing.T, svc *acmedns.Service, zones ...string) apiv1.DNSProvider {
	t.Helper()
	p, err := svc.Create(context.Background(), hostedtest.Owner, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "hosted",
		Kind: apiv1.DNSEridian, Zones: zones, PropagationSeconds: 10})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestEridianProviderKind: kind eridian needs no credential, is offered
// once a hosted domain exists, takes only hosted domains as zones and
// tests by finding them; the hosted domain cannot be deleted while the
// provider lists it.
func TestEridianProviderKind(t *testing.T) {
	env, svc, st := hostedFixture(t)
	ctx := context.Background()
	if !hasEridian(svc.HostedKinds(ctx)) {
		t.Fatal("kind eridian not offered with a hosted domain")
	}
	mk := func(zones ...string) error {
		_, err := svc.Create(ctx, hostedtest.Owner, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "h" + apiv1.NewID(apiv1.PrefixEvent)[4:10],
			Kind: apiv1.DNSEridian, Zones: zones})
		return err
	}
	if err := mk("example.org"); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "not a hosted domain") {
		t.Fatalf("zone that is not hosted: %v", err)
	}
	if _, err := svc.Create(ctx, hostedtest.Owner, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "x", Kind: apiv1.DNSEridian,
		AuthRef: apiv1.NewID(apiv1.PrefixStoredCredential), Zones: []string{"example.com"}}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("credential on kind eridian: %v", err)
	}
	p := eridianProvider(t, svc, "example.com")
	if p.AuthRef != "" {
		t.Fatalf("auth_ref %q", p.AuthRef)
	}
	p, err := svc.Test(ctx, hostedtest.Owner, p.ID)
	if err != nil || p.LastTest == nil || !p.LastTest.OK || p.LastTest.Zones["example.com"] != env.Domain.ID {
		t.Fatalf("test: %v %+v", err, p.LastTest)
	}
	rd := svc.Readiness(ctx, p.ID, "*.example.com")
	if apiv1.WorstStatus(rd) == apiv1.ReadyBlocking || rd[0].Status != apiv1.ReadyOK || !strings.Contains(rd[0].Title, "hosted domain example.com") {
		t.Fatalf("readiness: %+v", rd)
	}
	err = env.Hosted.Delete(ctx, hostedtest.Owner, env.Domain.ID, env.Current().Revision)
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), p.ID) {
		t.Fatalf("delete of a domain a provider serves: %v", err)
	}
	_ = st
}

// TestEridianDNS01: challenge values (apex and wildcard share the name)
// are written as one set owned by acme, every nameserver answers them
// before Present returns, users cannot change the set, and CleanUp
// removes values one by one. History entries have kind acme.
func TestEridianDNS01(t *testing.T) {
	env, svc, _ := hostedFixture(t)
	ctx := context.Background()
	p := eridianProvider(t, svc, "example.com")
	start := env.Current().Serial
	if err := svc.Present(ctx, p.ID, "*.example.com", []string{"wild-value"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Present(ctx, p.ID, "example.com", []string{"apex-value"}); err != nil {
		t.Fatal(err)
	}
	rs := env.Set("_acme-challenge", apiv1.RecordTXT)
	if rs == nil || rs.Owner != apiv1.OwnerACME || rs.OwnerRef == "" || !slices.Equal(rs.Values, []string{"apex-value", "wild-value"}) || rs.TTL != apiv1.DefaultDNSTTL {
		t.Fatalf("challenge set %+v", rs)
	}
	// Present returned: every nameserver answers both values now.
	for _, sv := range env.Servers {
		got, _, err := sv.Query("_acme-challenge.example.com", dns.TypeTXT)
		slices.Sort(got)
		if err != nil || !slices.Equal(got, []string{"apex-value", "wild-value"}) {
			t.Fatalf("%s answers %v %v", sv.Name, got, err)
		}
	}
	if d := env.Current(); d.Serial <= start {
		t.Fatalf("serial did not move: %d", d.Serial)
	}
	if h := env.History(); len(h) < 2 || h[0].Kind != apiv1.HistoryACME {
		t.Fatalf("history %+v", h)
	}
	if err := env.UserSet("_acme-challenge", apiv1.RecordTXT, "mine"); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "acme") {
		t.Fatalf("user change of the acme set: %v", err)
	}
	if err := svc.CleanUp(ctx, p.ID, "*.example.com", []string{"wild-value"}); err != nil {
		t.Fatal(err)
	}
	if rs := env.Set("_acme-challenge", apiv1.RecordTXT); rs == nil || !slices.Equal(rs.Values, []string{"apex-value"}) {
		t.Fatalf("after one cleanup %+v", rs)
	}
	if err := svc.CleanUp(ctx, p.ID, "example.com", []string{"apex-value"}); err != nil {
		t.Fatal(err)
	}
	if rs := env.Set("_acme-challenge", apiv1.RecordTXT); rs != nil {
		t.Fatalf("challenge left: %+v", rs)
	}
	// A cleanup of values that are gone (retry after a crash) is a no-op.
	if err := svc.CleanUp(ctx, p.ID, "example.com", []string{"apex-value"}); err != nil {
		t.Fatal(err)
	}
	if err := env.WaitSerial(env.Current().Serial); err != nil {
		t.Fatal(err)
	}
	if got, rc, _ := env.Servers[0].Query("_acme-challenge.example.com", dns.TypeTXT); len(got) != 0 || rc != dns.RcodeNameError {
		t.Fatalf("after cleanup the nameserver answers %v rcode %d", got, rc)
	}
	// A user TXT at the challenge name blocks DNS-01 with the reason.
	if err := env.UserSet("_acme-challenge", apiv1.RecordTXT, "manual"); err != nil {
		t.Fatal(err)
	}
	if err := svc.Present(ctx, p.ID, "example.com", []string{"v"}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "user record") {
		t.Fatalf("challenge over a user record: %v", err)
	}
}

// TestEridianDNS01NameserverDown: a nameserver switched off fails at once
// with its name and the fix; an offline one is waited for until the
// propagation time, then named; after it comes back (answering from its
// disk copy, then the new serial) the challenge succeeds.
func TestEridianDNS01NameserverDown(t *testing.T) {
	env, svc, _ := hostedFixture(t)
	ctx := context.Background()
	p := eridianProvider(t, svc, "example.com")
	ns2 := env.Servers[1]

	ns2.SetEnabled(false)
	began := time.Now()
	err := svc.Present(ctx, p.ID, "example.com", []string{"v1"})
	if err == nil || !strings.Contains(err.Error(), "ns2.example.com") || !strings.Contains(err.Error(), "not serving") || time.Since(began) > 5*time.Second {
		t.Fatalf("switched-off nameserver: %v after %s", err, time.Since(began))
	}
	if rd := svc.Readiness(ctx, p.ID, "example.com"); apiv1.WorstStatus(rd) != apiv1.ReadyWarning {
		t.Fatalf("readiness with a nameserver off: %+v", rd)
	}
	if err := svc.CleanUp(ctx, p.ID, "example.com", []string{"v1"}); err != nil {
		t.Fatal(err)
	}
	ns2.SetEnabled(true)

	ns2.Down()
	began = time.Now()
	err = svc.Present(ctx, p.ID, "example.com", []string{"v2"})
	if err == nil || !strings.Contains(err.Error(), "ns2.example.com") || !strings.Contains(err.Error(), "offline") ||
		!strings.Contains(err.Error(), "retries later") || time.Since(began) < 9*time.Second {
		t.Fatalf("offline nameserver: %v after %s", err, time.Since(began))
	}
	if err := svc.CleanUp(ctx, p.ID, "example.com", []string{"v2"}); err != nil {
		t.Fatal(err)
	}

	ns2.Up()
	if err := svc.Present(ctx, p.ID, "example.com", []string{"v3"}); err != nil {
		t.Fatalf("after the nameserver came back: %v", err)
	}
	if got, _, err := ns2.Query("_acme-challenge.example.com", dns.TypeTXT); err != nil || !slices.Equal(got, []string{"v3"}) {
		t.Fatalf("ns2 answers %v %v", got, err)
	}
}

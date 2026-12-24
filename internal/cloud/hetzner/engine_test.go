package hetzner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/hetzner/hetznermock"
	"eridian/internal/config"
	"eridian/internal/store"
)

// TestProvisionThroughEngine drives the provisioning engine with the
// Hetzner adapter against the mocked API on a private controller (card
// PD2): connect (token check, write check), estimate in EUR with the USD
// rate, create with a rate limit, a lost create response and firewalls
// applied late (servers stay off until then), first boot (the mock server
// runs its user data: one-time SSH key and the controller-made host key),
// the controller pins the generated host key, installs, enrolls the
// servers over their control listener, replaces the host key and revokes
// the bootstrap key; then cancel with cleanup deleting every server and
// its primary IPs, and a project limit failing a second provision
// permanently. Nothing reaches Hetzner; nothing costs money.
func TestProvisionThroughEngine(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ctl := cloudtest.NewController(t, dir, nil, nil)
	st := ctl.Store

	m := newMock(t)
	m.OnRun = func(s hetznermock.Srv, ipv4 string) { ctl.VMs.Boot(ipv4, "linux", s.UserData) }
	credFile := filepath.Join(dir, "hz.json")
	if err := os.WriteFile(credFile, []byte(`{"api_token":"`+hetznermock.Token+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pkgURL, pkgSum := ctl.Pkgs.Add("eridian_1.0.0_amd64.deb", []byte("eridian package for linux amd64"))
	cfg := &config.Cloud{EgressAddresses: []string{cloudtest.Egress},
		Credentials: []config.CloudCredential{{Name: "hz-main", Provider: apiv1.CloudHetzner, File: credFile}},
		Packages:    []config.CloudPackage{{OS: "linux", Arch: "amd64", URL: pkgURL, SHA256: pkgSum}}}
	svc := cloud.New(auth.Static(st), ctl.Enroll, cfg, ctl.Options(cloud.Options{Providers: []cloud.Provider{m.provider()},
		Lease: 3 * time.Second, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond, Retry: 30 * time.Millisecond,
		CallTimeout: 10 * time.Second, EnrollTimeout: 20 * time.Second}))
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = svc.Run(runCtx); close(done) }()
	defer func() { stop(); <-done }()

	owner := ctl.Owner
	acc, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudHetzner, Name: "Hetzner project", CredentialRef: "hz-main"})
	if err != nil || acc.Status != apiv1.CloudConnected || !strings.Contains(acc.LastCheck.ProviderAccount, "Hetzner Cloud project") {
		t.Fatalf("connect: %+v %v", acc, err)
	}
	if len(acc.LastCheck.Unverified) == 0 {
		t.Fatalf("limits must be reported unverified: %+v", acc.LastCheck)
	}
	cur, err := svc.CloudSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cur.CurrencyRates = map[string]string{"EUR": "1.10"}
	if _, err := svc.PutCloudSettings(ctx, owner, cur.Revision, cur); err != nil {
		t.Fatal(err)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "fsn1",
		Image: "161547269", Size: "cx23", Network: Network, DiskGiB: 10, Quantity: 2, NamePrefix: "fsn-cloud", MaxAttempts: 3}
	est, err := svc.Estimate(ctx, req)
	// 2 × (3.49 + 0.50 IPv4) EUR = 7.98 EUR × 1.10 = 8.778 USD; disk included.
	if err != nil || est.NativeCurrency != "EUR" || est.MonthlyNativeMicros != 7_980_000 || est.MonthlyUSDMicros != 8_778_000 ||
		!est.DiskIncluded || est.DiskGiB != 40 || est.IncludedTrafficBytes == nil {
		t.Fatalf("estimate: %+v %v", est, err)
	}
	if est.Firewall == nil || len(est.Firewall.Entries) == 0 {
		t.Fatalf("estimate firewall plan: %+v", est.Firewall)
	}
	m.set(func(m *mockHZ) {
		m.Fail["servers.create"] = []mockFail{{Status: 429, Code: "rate_limit_exceeded", Message: "limit", RetryAfter: "1"}}
		m.Lose["servers.create"] = 1
		m.FirewallPolls = 2
		m.ActionPolls = 1
	})
	req.ConfirmMonthlyUSDMicros, req.ConfirmCurrencyRate = est.MonthlyUSDMicros, est.CurrencyRate
	p, created, err := svc.CreateProvision(ctx, owner, req)
	if err != nil || !created {
		t.Fatalf("create: %v", err)
	}
	p = waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudAwaitingApproval })
	live := m.Live()
	if len(live) != 2 {
		t.Fatalf("servers: %d (never two for one token)", len(live))
	}
	for i, sv := range p.Servers {
		if sv.State != apiv1.CloudServerEnrolled || sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld {
			t.Fatalf("server %d: %+v", i, sv)
		}
		id, _ := strconv.ParseInt(sv.InstanceID, 10, 64)
		var hs hetznermock.Srv
		for _, s := range live {
			if s.ID == id {
				hs = s
			}
		}
		if hs.ID == 0 || hs.UnfilteredStart || hs.Status != "running" || hs.Labels[TokenLabel] == "" || hs.Labels["eridian-provision"] != p.ID {
			t.Fatalf("server %d at hetzner: %+v", i, hs)
		}
		vm := ctl.VMs.Get(sv.Address)
		if vm == nil || !vm.GeneratedHostKey || sv.HostKeySource != apiv1.HostKeyGenerated || sv.HostKeyRotation != apiv1.HostKeyReplaced ||
			sv.HostKey != vm.HostKey || sv.Bootstrap != apiv1.BootstrapRevoked || !vm.Revoked {
			t.Fatalf("server %d bring-up: %+v vm %+v", i, sv, vm)
		}
	}
	for {
		cur, err := svc.GetProvision(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Cancel(ctx, owner, p.ID, cur.Revision); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	p = waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool { return p.Cleanup == "done" })
	for _, sv := range p.Servers {
		if sv.State != apiv1.CloudServerDeleted {
			t.Fatalf("server after cleanup: %+v", sv)
		}
	}
	m.Mu.Lock()
	ips := len(m.IPs)
	m.Mu.Unlock()
	if len(m.Live()) != 0 || ips != 0 {
		t.Fatalf("after cleanup: servers=%d primary ips=%d", len(m.Live()), ips)
	}

	// The project's server limit (1 server) on the second server fails
	// the provision permanently; cleanup deletes the first.
	m.set(func(m *mockHZ) { m.FirewallPolls, m.ActionPolls, m.ServerLimit = 0, 0, 1 })
	req.IdempotencyKey = "limit-run"
	q, _, err := svc.CreateProvision(ctx, owner, req)
	if err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	q = waitFor(t, svc, q.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudFailed && p.Cleanup == "done" })
	if q.ErrorCode != apiv1.CodeResourceExhausted || !strings.Contains(q.Error, "project limit") {
		t.Fatalf("limit provision: %s %s", q.ErrorCode, q.Error)
	}
	if len(m.Live()) != 0 {
		t.Fatalf("servers left after the limit failure: %d", len(m.Live()))
	}

	// No secret reached resources, jobs or events.
	var blobs []string
	evs, _ := st.Events(ctx, store.EventQuery{Limit: 1000})
	for _, ev := range evs {
		b, _ := json.Marshal(ev)
		blobs = append(blobs, string(b))
	}
	jobs, _ := st.Jobs(ctx, "", 1000)
	for _, j := range jobs {
		blobs = append(blobs, string(j.Payload), j.LastError, string(j.Result))
	}
	_ = st.View(ctx, func(r *store.ReadTx) error {
		for _, kind := range []apiv1.ResourceKind{apiv1.ResourceCloudAccount, apiv1.ResourceCloudProvision} {
			list, _ := r.List(kind, "", 1000)
			for _, res := range list {
				blobs = append(blobs, string(res.Data))
			}
		}
		return nil
	})
	for _, b := range blobs {
		for _, s := range []string{hetznermock.Token, "PRIVATE KEY", "erdn1."} {
			if strings.Contains(b, s) {
				t.Fatalf("secret %q leaked into %s", s, b)
			}
		}
	}
}

func waitFor(t *testing.T, svc *cloud.Service, id string, cond func(apiv1.CloudProvision) bool) apiv1.CloudProvision {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var p apiv1.CloudProvision
	for time.Now().Before(deadline) {
		var err error
		if p, err = svc.GetProvision(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		if cond(p) {
			return p
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, _ := json.MarshalIndent(p, "", " ")
	t.Fatalf("timed out; last: %s", b)
	return p
}

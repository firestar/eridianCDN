package ovh

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/ovh/ovhmock"
	"eridian/internal/config"
	"eridian/internal/store"
)

// TestProvisionThroughEngine drives the provisioning engine with the
// OVHcloud adapter against the mocked APIs on a private controller (card
// PD2): connect (Keystone login, role checks with free writes undone),
// estimate in EUR with the USD rate (plan disk, traffic unknown), create
// with a rate limit and a lost create answer (never two servers for one
// token), first boot (the mock server runs its user data: one-time SSH
// key; its host key is printed on the console), the controller pins the
// host key read through os-getConsoleOutput, installs, enrolls the servers
// over their control listener and revokes the bootstrap key; then cancel
// with cleanup deleting every server and its ports; a quota failing a
// second provision permanently. Nothing reaches OVHcloud; nothing costs
// money.
func TestProvisionThroughEngine(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ctl := cloudtest.NewController(t, dir, nil, nil)
	st := ctl.Store

	m := newMock(t)
	m.OnRun = func(s ovhmock.Srv) string {
		_, console := ctl.VMs.Boot(s.IPv4, "linux", s.UserData)
		return console
	}
	credFile := filepath.Join(dir, "ovh.json")
	if err := os.WriteFile(credFile, goodCred.Data, 0o600); err != nil {
		t.Fatal(err)
	}
	pkgURL, pkgSum := ctl.Pkgs.Add("eridian_1.0.0_amd64.deb", []byte("eridian package for linux amd64"))
	cfg := &config.Cloud{EgressAddresses: []string{cloudtest.Egress},
		Credentials: []config.CloudCredential{{Name: "ovh-main", Provider: apiv1.CloudOVH, File: credFile}},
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
		Provider: apiv1.CloudOVH, Name: "OVHcloud project", CredentialRef: "ovh-main"})
	if err != nil || acc.Status != apiv1.CloudConnected || !strings.Contains(acc.LastCheck.ProviderAccount, "OVHcloud Public Cloud project") {
		t.Fatalf("connect: %+v %v", acc, err)
	}
	if len(acc.LastCheck.Unverified) == 0 {
		t.Fatalf("quotas and stock must be reported unverified: %+v", acc.LastCheck)
	}
	cur, err := svc.CloudSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cur.CurrencyRates = map[string]string{"EUR": "1.10"}
	if _, err := svc.PutCloudSettings(ctx, owner, cur.Revision, cur); err != nil {
		t.Fatal(err)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "GRA11",
		Image: ubuntuImage, Size: "b3-8", Network: Network, DiskGiB: 10, Quantity: 2, NamePrefix: "gra-cloud", MaxAttempts: 3}
	est, err := svc.Estimate(ctx, req)
	// 2 × 0.0512 EUR/h × 730 h = 74.752 EUR × 1.10 = 82.2272 USD; disk included.
	if err != nil || est.NativeCurrency != "EUR" || est.MonthlyNativeMicros != 74_752_000 || est.MonthlyUSDMicros != 82_227_200 ||
		!est.DiskIncluded || est.DiskGiB != 50 || est.IncludedTrafficBytes != nil {
		t.Fatalf("estimate: %+v %v", est, err)
	}
	if est.Firewall == nil || len(est.Firewall.Entries) == 0 {
		t.Fatalf("estimate firewall plan: %+v", est.Firewall)
	}
	m.set(func(m *mockOVH) {
		m.Fail["servers.create"] = []mockFail{{Status: 429, Message: "Rate limit exceeded", RetryAfter: "1"}}
		m.Lose["servers.create"] = 1
		m.BuildPolls = 2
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
		var os ovhmock.Srv
		for _, s := range live {
			if s.ID == sv.InstanceID {
				os = s
			}
		}
		if os.ID == "" || os.UnfilteredBoot || os.Status != "ACTIVE" || os.Metadata[TokenKey] == "" || os.Metadata["eridian-provision"] != p.ID {
			t.Fatalf("server %d at ovh: %+v", i, os)
		}
		vm := ctl.VMs.Get(sv.Address)
		if vm == nil || vm.GeneratedHostKey || sv.HostKeySource != apiv1.HostKeyConsole || sv.HostKey != vm.HostKey ||
			sv.Bootstrap != apiv1.BootstrapRevoked || !vm.Revoked {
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
	ports, keys := len(m.Ports), len(m.Keypairs)
	m.Mu.Unlock()
	if len(m.Live()) != 0 || ports != 0 || keys != 0 {
		t.Fatalf("after cleanup: servers=%d ports=%d keypairs=%d", len(m.Live()), ports, keys)
	}

	// The project's instance quota (1) on the second server fails the
	// provision permanently; cleanup deletes the first.
	m.set(func(m *mockOVH) { m.BuildPolls, m.ServerLimit = 0, 1 })
	req.IdempotencyKey = "quota-run"
	q, _, err := svc.CreateProvision(ctx, owner, req)
	if err != nil {
		t.Fatal(err)
	}
	q = waitFor(t, svc, q.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudFailed && p.Cleanup == "done" })
	if q.ErrorCode != apiv1.CodeResourceExhausted || !strings.Contains(q.Error, "quota") {
		t.Fatalf("quota provision: %s %s", q.ErrorCode, q.Error)
	}
	if len(m.Live()) != 0 {
		t.Fatalf("servers left after the quota failure: %d", len(m.Live()))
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
		for _, s := range []string{ovhmock.Password, "PRIVATE KEY", "erdn1.", "gAAAAAmock", "MockAdminPass"} {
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

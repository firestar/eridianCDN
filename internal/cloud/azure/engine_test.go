package azure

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
	"eridian/internal/config"
	"eridian/internal/store"
)

// TestProvisionThroughEngine drives the provisioning engine with the Azure
// adapter against the mocked API, on a private controller nothing can
// connect to (card PD2): estimate from the Azure catalog (tiered disk
// price), create with throttling, a lost deployment answer and an expired
// token, first boot (the mock VM runs its custom data: a one-time SSH key
// for the controller's egress address), the controller dials it (Azure
// has no readable console here: the host key is trusted on first use and
// recorded), installs, enrolls the servers over their control listener
// and revokes the bootstrap key; then cancel and cleanup delete every
// resource. Nothing reaches Azure; nothing costs money.
func TestProvisionThroughEngine(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ctl := cloudtest.NewController(t, dir, nil, nil)
	st := ctl.Store

	m := newMock(t)
	m.set(func(m *mockAzure) {
		m.DeployPolls = 2
		m.OnDeploy = func(d mockDeployment) {
			ctl.VMs.Boot(m.PublicIP(d.Name+"-ip"), "linux", d.CustomData)
		}
	})
	credFile := filepath.Join(dir, "azure.json")
	if err := os.WriteFile(credFile, testCred(`,"locations":["westeurope"]`).Data, 0o600); err != nil {
		t.Fatal(err)
	}
	pkgURL, pkgSum := ctl.Pkgs.Add("eridian_1.0.0_amd64.deb", []byte("eridian package for linux amd64"))
	cfg := &config.Cloud{EgressAddresses: []string{cloudtest.Egress},
		Credentials: []config.CloudCredential{{Name: "azure-main", Provider: apiv1.CloudAzure, File: credFile}},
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
		Provider: apiv1.CloudAzure, Name: "Eridian Dev Subscription", CredentialRef: "azure-main"})
	if err != nil || acc.Status != apiv1.CloudConnected || acc.LastCheck.ProviderAccount != mockSub {
		t.Fatalf("connect: %+v %v", acc, err)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "westeurope",
		Image: ubuntuURN, Size: "Standard_D2s_v5@westeurope", Network: netWE, DiskGiB: 40, Quantity: 2, NamePrefix: "we-cloud", MaxAttempts: 3}
	// A Windows-priced size cannot be combined with a Linux image.
	bad := req
	bad.Size = "Standard_D2s_v5@westeurope.windows"
	if _, err := svc.Estimate(ctx, bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("os mismatch estimate: %v", err)
	}
	est, err := svc.Estimate(ctx, req)
	// 2 × ($70.08 VM + $3.65 public IPv4 + $10.21 P6 tier for 40 GiB) = $167.88
	if err != nil || est.ComputeUSDMicros != 73_730_000 || est.DiskUSDMicros != 10_210_000 || est.MonthlyUSDMicros != 167_880_000 {
		t.Fatalf("estimate: %+v %v", est, err)
	}
	big := req
	big.DiskGiB = 200
	if _, err := svc.Estimate(ctx, big); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("disk above the largest priced tier: %v", err)
	}
	m.set(func(m *mockAzure) {
		m.Fail["PUT deployment"] = []mockFail{{Status: 503, Code: "ServiceUnavailable", Detail: ""}}
		m.Lose["PUT deployment"] = 1
		m.Expire = 1
	})
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	p, created, err := svc.CreateProvision(ctx, owner, req)
	if err != nil || !created {
		t.Fatalf("create: %v", err)
	}
	p = waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudAwaitingApproval })
	m.Mu.Lock()
	deps := len(m.Deployments)
	m.Mu.Unlock()
	if deps != 2 {
		t.Fatalf("deployments: %d", deps)
	}
	for i, sv := range p.Servers {
		want, _ := instanceName(p.ID + "-" + string(rune('1'+i)))
		if sv.State != apiv1.CloudServerEnrolled || sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld || sv.InstanceID != want {
			t.Fatalf("server %d: %+v", i, sv)
		}
		if d := m.deployment(want); d == nil || d.Tags["eridian-provision"] != p.ID || d.Tags["eridian-account"] != acc.ID {
			t.Fatalf("deployment tags: %+v", d)
		}
		vm := ctl.VMs.Get(sv.Address)
		if vm == nil || sv.HostKeySource != apiv1.HostKeyFirstUse || sv.HostKey != vm.HostKey || sv.Bootstrap != apiv1.BootstrapRevoked || !vm.Revoked {
			t.Fatalf("server %d bring-up: %+v", i, sv)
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
	if left := m.resourceNames(); len(left) != 0 {
		t.Fatalf("left after cleanup: %v", left)
	}
	for _, sv := range p.Servers {
		if sv.State != apiv1.CloudServerDeleted {
			t.Fatalf("server after cleanup: %+v", sv)
		}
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
		for _, s := range []string{mockSecret, mockAccess, "erdn1.", "PRIVATE KEY", cloudtest.Password} {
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

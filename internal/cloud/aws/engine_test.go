package aws

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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

// TestProvisionThroughEngine drives the provisioning engine with the AWS
// adapter against the mocked API, on a private controller that nothing
// can connect to (card PD2): estimate from the AWS catalog (the firewall
// plan opens SSH and the control listener only to the controller's egress
// address), create with throttling and a lost RunInstances response,
// first boot (the mock instance runs its user data: a one-time SSH key,
// host keys on the console), the controller pins the console host key,
// installs, enrolls each server over its control listener and revokes the
// bootstrap key; then cancel and cleanup terminate every instance. Nothing
// reaches AWS; nothing costs money.
func TestProvisionThroughEngine(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ctl := cloudtest.NewController(t, dir, nil, nil)
	st := ctl.Store

	m := newMock(t)
	m.OnRun = func(inst mockInst) {
		m.setState(inst.ID, "running")
		_, console := ctl.VMs.Boot(inst.PublicIP, "linux", inst.UserData)
		m.SetConsole(inst.ID, console)
	}
	credFile := filepath.Join(dir, "aws.json")
	if err := os.WriteFile(credFile, testCred(`,"regions":["us-east-1"]`).Data, 0o600); err != nil {
		t.Fatal(err)
	}
	pkgURL, pkgSum := ctl.Pkgs.Add("eridian_1.0.0_amd64.deb", []byte("eridian package for linux amd64"))
	cfg := &config.Cloud{EgressAddresses: []string{cloudtest.Egress},
		Credentials: []config.CloudCredential{{Name: "aws-main", Provider: apiv1.CloudAWS, File: credFile}},
		// Public images need a package; the controller fetches it itself.
		Packages: []config.CloudPackage{{OS: "linux", Arch: "amd64", URL: pkgURL, SHA256: pkgSum}}}
	svc := cloud.New(auth.Static(st), ctl.Enroll, cfg, ctl.Options(cloud.Options{Providers: []cloud.Provider{m.provider()},
		Lease: 3 * time.Second, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond, Retry: 30 * time.Millisecond,
		CallTimeout: 10 * time.Second, EnrollTimeout: 20 * time.Second}))
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = svc.Run(runCtx); close(done) }()
	defer func() { stop(); <-done }()

	owner := ctl.Owner
	acc, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudAWS, Name: "AWS sandbox", CredentialRef: "aws-main"})
	if err != nil || acc.Status != apiv1.CloudConnected || acc.LastCheck.ProviderAccount != mockAccount {
		t.Fatalf("connect: %+v %v", acc, err)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "us-east-1",
		Image: amiUbuntu, Size: "t3.medium@us-east-1", Network: subnetUSE, DiskGiB: 32, Quantity: 2, NamePrefix: "use-cloud", MaxAttempts: 3}
	// A Windows-priced size cannot be combined with a Linux image.
	bad := req
	bad.Size = "t3.medium@us-east-1.windows"
	if _, err := svc.Estimate(ctx, bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("os mismatch estimate: %v", err)
	}
	est, err := svc.Estimate(ctx, req)
	// 2 × ($30.368 + 32 GiB × $0.08) = $65.856
	if err != nil || est.PerServerUSDMicros != 32_928_000 || est.MonthlyUSDMicros != 65_856_000 || len(est.Warnings) != 0 {
		t.Fatalf("estimate: %+v %v", est, err)
	}
	// The inbound firewall (cards CS7, PD2): the agent group open to the
	// internet; the controller group open to the egress address only.
	fw := est.Firewall
	if fw == nil || len(fw.Entries) != 2 || fw.Entries[0].Name != "eridian-nodes-agent" || !fw.Entries[0].Public ||
		fw.Entries[1].Name != ControlGroup || fw.Entries[1].Public || fw.Entries[1].Purpose != apiv1.FirewallPurposeController ||
		!slices.Equal(fw.Entries[1].Ports, []int{22, 7405}) || !slices.Equal(fw.Entries[1].Sources, []string{cloudtest.Egress}) {
		t.Fatalf("estimate firewall: %+v", est.Firewall)
	}
	// A private subnet without NAT is allowed but warned about: the
	// controller could not reach it without a VPN.
	iso := req
	iso.Network = subnetIso
	if w, err := svc.Estimate(ctx, iso); err != nil || !slices.ContainsFunc(w.Warnings, func(x apiv1.CloudWarning) bool { return x.Code == "network_no_egress" }) {
		t.Fatalf("no-NAT subnet warning: %+v %v", w.Warnings, err)
	}
	m.set(func(m *mockAWS) {
		m.Fail["RunInstances"] = []mockFail{{Status: 503, Code: "RequestLimitExceeded"}}
		m.Lose["RunInstances"] = 1
	})
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	p, created, err := svc.CreateProvision(ctx, owner, req)
	if err != nil || !created {
		t.Fatalf("create: %v", err)
	}
	p = waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudAwaitingApproval })
	insts := m.instances()
	if len(insts) != 2 {
		t.Fatalf("instances: %d", len(insts))
	}
	for i, sv := range p.Servers {
		if sv.State != apiv1.CloudServerEnrolled || sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld || sv.InstanceID != insts[i].ID {
			t.Fatalf("server %d: %+v", i, sv)
		}
		vm := ctl.VMs.Get(insts[i].PublicIP)
		if sv.HostKeySource != apiv1.HostKeyConsole || sv.HostKey != vm.HostKey || sv.Transport != cloud.TransportSSH ||
			sv.Bootstrap != apiv1.BootstrapRevoked || !vm.Revoked || vm.Installed != "eridian_1.0.0_amd64.deb" || sv.Fingerprint != vm.Fingerprint {
			t.Fatalf("server %d bring-up: %+v vm %+v", i, sv, vm)
		}
		if insts[i].Params.Get("ClientToken") != p.ID+"-"+string(rune('1'+i)) {
			t.Fatalf("client token %q", insts[i].Params.Get("ClientToken"))
		}
		if strings.Contains(insts[i].UserData, "erdn1.") || strings.Contains(insts[i].UserData, "http") {
			t.Fatalf("user data reaches out: %s", insts[i].UserData)
		}
	}
	if g := m.group(vpcUSE, ControlGroup); g == nil || !slices.Equal(g.Rules[22], []string{cloudtest.Egress}) || len(g.Ports) != 0 {
		t.Fatalf("control group: %+v", g)
	}
	if ctl.Pkgs.Gets() != 1 {
		t.Fatalf("package downloaded %d times, want once", ctl.Pkgs.Gets())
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
	for _, inst := range m.instances() {
		if inst.State != "terminated" {
			t.Fatalf("instance %s left %s after cleanup", inst.ID, inst.State)
		}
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
		for _, s := range []string{mockSecret, "erdn1.", "PRIVATE KEY"} {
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

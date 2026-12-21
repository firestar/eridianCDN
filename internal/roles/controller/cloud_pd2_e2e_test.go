package controller

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
	"eridian/internal/enroll"
)

// TestCloudProvisionPrivateControllerEndToEnd (card PD2): a controller
// with no node listener at all (nothing can connect to it) provisions a
// cloud server: the simulated server only lets the controller in, the
// controller installs it from its own package store, enrolls it over the
// control listener it dials, approves it (approval=auto) and then holds
// the node's control stream over connections it opened. The server never
// dialed the controller.
func TestCloudProvisionPrivateControllerEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	pin, err := en.CAPin()
	if err != nil {
		t.Fatal(err)
	}
	rc := startReachController(t, a, st, en)
	defer func() { rc.close() }()

	pkgs := cloudtest.NewPackages(t)
	vms := cloudtest.NewVMs(t, filepath.Join(dir, "vms"), pin)
	defer vms.Stop()
	url, sum := pkgs.Add("eridian_1.0.0_amd64.deb", []byte("eridian linux amd64"))
	credFile := filepath.Join(dir, "fake.json")
	if err := os.WriteFile(credFile, []byte(`{"account":"acct-1","secret":"s3cret-fake"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fp := fake.New("s3cret-fake")
	defer fp.Close()
	fp.Set(func(p *fake.Provider) {
		p.Offer.Images = append(p.Offer.Images, apiv1.CloudOption{ID: "debian-12", Name: "Debian 12", OS: "linux", Arch: "amd64"})
	})
	fp.Boot = func(_ context.Context, inst fake.Instance) {
		_, console := vms.Boot(inst.Address, inst.OS, inst.UserData)
		fp.SetHostKeys(inst.ID, cloud.ParseHostKeys(console))
		fp.SetState(inst.ID, cloud.InstanceRunning)
	}
	cl := cloud.New(auth.Static(st), en, &config.Cloud{EgressAddresses: []string{cloudtest.Egress},
		Credentials: []config.CloudCredential{{Name: "fake-main", Provider: apiv1.CloudFake, File: credFile}},
		Packages:    []config.CloudPackage{{OS: "linux", Arch: "amd64", URL: url, SHA256: sum}}},
		cloud.Options{Providers: []cloud.Provider{fp}, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond, EnrollTimeout: time.Minute,
			Installer: vms, Reach: CloudReach{rc.rs}, ControllerCA: en.CAPin, HTTPClient: pkgs.Client(), ReachTimeout: 5 * time.Second,
			PackageDir: filepath.Join(dir, "pkgstore"), BootstrapDir: filepath.Join(dir, "bootstrap")})
	cctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() { _ = cl.Run(cctx) }()

	owner := apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	acc, err := cl.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudFake, Name: "Sandbox", CredentialRef: "fake-main"})
	if err != nil {
		t.Fatal(err)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "us-west-1",
		Image: "debian-12", Size: "small", Network: "edge-net", DiskGiB: 32, Quantity: 1, NamePrefix: "fra-edge",
		Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Approval: apiv1.CloudApprovalAuto}
	est, err := cl.Estimate(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	p, _, err := cl.CreateProvision(ctx, owner, req)
	if err != nil {
		t.Fatal(err)
	}
	// approval=auto: once every server is approved the provision completes.
	until(t, "provision completed", 30*time.Second, func() bool {
		p, _ = cl.GetProvision(ctx, p.ID)
		return p.State == apiv1.CloudCompleted || p.State == apiv1.CloudFailed
	})
	sv := p.Servers[0]
	if p.State != apiv1.CloudCompleted || sv.Bootstrap != apiv1.BootstrapRevoked || sv.HostKeySource != apiv1.HostKeyConsole {
		t.Fatalf("provision: %s %s %+v", p.State, p.Error, sv)
	}
	vm := vms.Get(sv.Address)
	if vm.Installed != "eridian_1.0.0_amd64.deb" {
		t.Fatalf("installed %q", vm.Installed)
	}
	// Approved by policy; the control stream comes up over connections the
	// controller opens; the node listener is never used.
	n, err := en.GetNode(ctx, sv.NodeID)
	if err != nil || n.Membership != apiv1.MembershipApproved {
		t.Fatalf("node %+v %v", n, err)
	}
	until(t, "certificate issued", 15*time.Second, func() bool { return vm.Node.Client.Certificate() != nil })
	until(t, "control stream online", 20*time.Second, func() bool { return slices.Contains(rc.ctl.OnlineNodes(), sv.NodeID) })
	until(t, "node told it is controller_dials", 15*time.Second, func() bool {
		s, ok := vm.Node.Agent.Snapshot()
		return ok && s.Reach != nil && s.Reach.Mode == apiv1.ReachControllerDials && vm.Node.Pool.Only()
	})
	if slices.Contains(rc.ctl.NodeListenerOnline(), sv.NodeID) {
		t.Fatal("the cloud node used a node listener")
	}
	rs, err := rc.rs.Status(ctx, sv.NodeID)
	if err != nil || rs.Mode != apiv1.ReachControllerDials || len(rs.Addresses) != 3 {
		t.Fatalf("reach: %+v %v", rs, err)
	}
	for _, ad := range rs.Addresses {
		if ad.Preferred() == "" {
			t.Fatalf("address without a value: %+v", ad)
		}
	}
}

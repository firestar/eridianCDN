package ovh

import (
	"context"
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
	"eridian/internal/cloud/ovh/ovhmock"
	"eridian/internal/config"
)

// TestProvisionWithZeroGroupQuota (card B11) drives the engine against a
// project whose security group quota is 0 everywhere, as a real OVHcloud
// CA project had: the estimate shows the host firewall plan and its
// warning, the server is created with the default group unchanged and
// the rules in its first-boot data, enrolls and records
// host_firewall=eridian-nftables. A server whose rules do not load
// powers off; the engine deletes it and the provision fails.
func TestProvisionWithZeroGroupQuota(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ctl := cloudtest.NewController(t, dir, nil, nil)
	m := newMock(t)
	zeroQuota(m)
	failBoot := false
	m.OnRun = func(s ovhmock.Srv) string {
		if failBoot {
			// The rules did not load: sshd stopped, the server powers off.
			m.Mu.Lock()
			if v := m.Servers[s.ID]; v != nil {
				v.Status = "SHUTOFF"
			}
			m.Mu.Unlock()
			return "eridian host firewall FAILED: the rules did not load; this server is not used and powers off\n"
		}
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
	svc := cloud.New(auth.Static(ctl.Store), ctl.Enroll, cfg, ctl.Options(cloud.Options{Providers: []cloud.Provider{m.provider()},
		Lease: 3 * time.Second, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond, Retry: 30 * time.Millisecond,
		CallTimeout: 10 * time.Second, EnrollTimeout: 20 * time.Second}))
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = svc.Run(runCtx); close(done) }()
	defer func() { stop(); <-done }()

	owner := ctl.Owner
	acc, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudOVH, Name: "OVHcloud project", CredentialRef: "ovh-main"})
	if err != nil || acc.Status != apiv1.CloudConnected {
		t.Fatalf("connect: %+v %v", acc, err)
	}
	cur, _ := svc.CloudSettings(ctx)
	cur.CurrencyRates = map[string]string{"EUR": "1.10"}
	if _, err := svc.PutCloudSettings(ctx, owner, cur.Revision, cur); err != nil {
		t.Fatal(err)
	}
	defID, before := defaultGroup(t, m, "GRA11")
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "GRA11",
		Image: ubuntuImage, Size: "d2-2", Network: Network, DiskGiB: 25, Quantity: 1, NamePrefix: "gra-host", MaxAttempts: 1,
		Roles: []apiv1.Role{apiv1.RoleAgent}}
	est, err := svc.Estimate(ctx, req)
	if err != nil || est.Firewall == nil || !est.Firewall.HostOnly || !strings.Contains(est.Firewall.Warning, "weaker") {
		t.Fatalf("estimate: %+v %v", est.Firewall, err)
	}
	for _, e := range est.Firewall.Entries {
		if e.Kind != apiv1.CloudFirewallHost {
			t.Fatalf("estimate entry: %+v", e)
		}
	}
	req.ConfirmMonthlyUSDMicros, req.ConfirmCurrencyRate = est.MonthlyUSDMicros, est.CurrencyRate
	p, _, err := svc.CreateProvision(ctx, owner, req)
	if err != nil {
		t.Fatal(err)
	}
	if p.Firewall == nil || !p.Firewall.HostOnly {
		t.Fatalf("recorded plan: %+v", p.Firewall)
	}
	p = waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudAwaitingApproval })
	sv := p.Servers[0]
	if sv.State != apiv1.CloudServerEnrolled || sv.HostFirewall != apiv1.HostFirewallEridian || sv.Bootstrap != apiv1.BootstrapRevoked {
		t.Fatalf("server: %+v", sv)
	}
	live := m.Live()
	if len(live) != 1 || !live[0].HostFirewall || live[0].UnfilteredBoot || !slices.Equal(live[0].RequestedGroups, []string{defID}) {
		t.Fatalf("at ovh: %+v", live)
	}
	if _, after := defaultGroup(t, m, "GRA11"); !slices.Equal(before, after) {
		t.Fatal("default group changed")
	}
	onlyDefaultGroups(t, m)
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
	waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool { return p.Cleanup == "done" })
	m.Mu.Lock()
	ports, keys := len(m.Ports), len(m.Keypairs)
	m.Mu.Unlock()
	if len(m.Live()) != 0 || ports != 0 || keys != 0 {
		t.Fatalf("after cleanup: servers=%d ports=%d keypairs=%d", len(m.Live()), ports, keys)
	}

	// Rules that do not load: the server powers off, is deleted and the
	// provision fails; nothing is installed.
	failBoot = true
	req.IdempotencyKey = "host-fail"
	q, _, err := svc.CreateProvision(ctx, owner, req)
	if err != nil {
		t.Fatal(err)
	}
	q = waitFor(t, svc, q.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudFailed && p.Cleanup == "done" })
	if len(m.Live()) != 0 || q.Servers[0].State != apiv1.CloudServerDeleted {
		t.Fatalf("failed boot: live=%d %+v", len(m.Live()), q.Servers)
	}
	onlyDefaultGroups(t, m)
}

package vultr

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
	"eridian/internal/cloud/vultr/vultrmock"
	"eridian/internal/config"
	"eridian/internal/store"
)

// TestProvisionThroughEngine drives the provisioning engine with the Vultr
// adapter against the mocked API on a private controller (card PD2):
// connect (key check, write probe), estimate (USD, plan-included disk and
// traffic), create with a rate limit and a lost create answer, first
// boot from the base64 user data (controller-made host key, generated
// mode), pin, install, enroll over the control listener, host key
// replaced, bootstrap revoked and the user data cleared; then cancel
// with cleanup deleting both servers, and a sold-out plan failing
// permanently. Nothing reaches Vultr; nothing costs money.
func TestProvisionThroughEngine(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ctl := cloudtest.NewController(t, dir, nil, nil)
	st := ctl.Store

	m := newMock(t)
	m.OnActive = func(inst vultrmock.Inst) { ctl.VMs.Boot(inst.MainIP, "linux", inst.UserData) }
	credFile := filepath.Join(dir, "vultr.json")
	if err := os.WriteFile(credFile, testCred().Data, 0o600); err != nil {
		t.Fatal(err)
	}
	pkgURL, pkgSum := ctl.Pkgs.Add("eridian_1.0.0_amd64.deb", []byte("eridian package for linux amd64"))
	cfg := &config.Cloud{EgressAddresses: []string{cloudtest.Egress},
		Credentials: []config.CloudCredential{{Name: "vultr-main", Provider: apiv1.CloudVultr, File: credFile}},
		Packages:    []config.CloudPackage{{OS: "linux", Arch: "amd64", URL: pkgURL, SHA256: pkgSum}}}
	svc := cloud.New(auth.Static(st), ctl.Enroll, cfg, ctl.Options(cloud.Options{Providers: []cloud.Provider{m.provider()},
		Lease: 3 * time.Second, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond, Retry: 30 * time.Millisecond,
		CallTimeout: 10 * time.Second, EnrollTimeout: 20 * time.Second}))
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = svc.Run(runCtx); close(done) }()
	defer func() { stop(); <-done }()

	owner := ctl.Owner
	// A key refused for the controller's address blocks connecting.
	m.Set(func(s *vultrmock.Server) { s.RefuseIP = true })
	if _, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudVultr, Name: "Vultr", CredentialRef: "vultr-main"}); err == nil || !strings.Contains(err.Error(), "Access Control") {
		t.Fatalf("connect from a refused address: %v", err)
	}
	m.Set(func(s *vultrmock.Server) { s.RefuseIP = false })
	acc, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudVultr, Name: "Vultr", CredentialRef: "vultr-main"})
	if err != nil || acc.Status != apiv1.CloudConnected || acc.LastCheck.ProviderAccount != "Mock Vultr account" {
		t.Fatalf("connect: %+v %v", acc, err)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "ewr",
		Image: "2284", Size: "vc2-1c-2gb", Network: PublicNetwork, DiskGiB: 10, Quantity: 2, NamePrefix: "vultr-ewr", MaxAttempts: 3}
	est, err := svc.Estimate(ctx, req)
	// 2 × $10 (vc2-1c-2gb in ewr), disk included (55 GB), 2 TB traffic.
	if err != nil || est.PerServerUSDMicros != 10_000_000 || est.MonthlyUSDMicros != 20_000_000 || !est.DiskIncluded || est.DiskGiB != 55 ||
		est.IncludedTrafficBytes == nil || *est.IncludedTrafficBytes != 2048*GiB || est.Firewall == nil {
		b, _ := json.Marshal(est)
		t.Fatalf("estimate: %s %v", b, err)
	}
	m.Set(func(s *vultrmock.Server) {
		s.Fail["instances.create"] = []vultrmock.Fail{{Status: 429, Message: "Rate limit reached"}}
		s.Lose["instances.create"] = 1
		s.ActivateAfter = 2
	})
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	p, created, err := svc.CreateProvision(ctx, owner, req)
	if err != nil || !created {
		t.Fatalf("create: %v", err)
	}
	p = waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool {
		return p.State == apiv1.CloudAwaitingApproval && p.Servers[0].Bootstrap == apiv1.BootstrapRevoked && p.Servers[1].Bootstrap == apiv1.BootstrapRevoked
	})
	insts := m.List()
	if len(insts) != 2 || m.Created() != 2 {
		t.Fatalf("instances: %d live, %d created", len(insts), m.Created())
	}
	byID := map[string]vultrmock.Inst{}
	for _, in := range insts {
		byID[in.ID] = in
	}
	for i, sv := range p.Servers {
		in, ok := byID[sv.InstanceID]
		if !ok || sv.State != apiv1.CloudServerEnrolled || sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld {
			t.Fatalf("server %d: %+v", i, sv)
		}
		vm := ctl.VMs.Get(in.MainIP)
		if sv.HostKeySource != apiv1.HostKeyGenerated || sv.HostKeyRotation != apiv1.HostKeyReplaced || sv.HostKey != vm.HostKey || !vm.Revoked || !vm.GeneratedHostKey {
			t.Fatalf("server %d bring-up: %+v", i, sv)
		}
		if in.FirewallGroupID == "" || in.CreatedWithoutFirewall || !slices.Contains(in.Tags, "eridian-provision="+p.ID) {
			t.Fatalf("instance %d: %+v", i, in)
		}
		// Cleared after the revoke (Vultr returns user data to any key
		// holder); never through a hostname change (that reinstalls).
		deadline := time.Now().Add(10 * time.Second)
		for byIDNow(m, in.ID).UserData != clearedUserData && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if cur := byIDNow(m, in.ID); cur.UserData != clearedUserData || cur.Reinstalls != 0 {
			t.Fatalf("user data of %s not cleared: %q", in.ID, cur.UserData[:min(len(cur.UserData), 60)])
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
	if len(m.List()) != 0 {
		t.Fatalf("instances left after cleanup: %+v", m.List())
	}
	for _, sv := range p.Servers {
		if sv.State != apiv1.CloudServerDeleted {
			t.Fatalf("server after cleanup: %+v", sv)
		}
	}
	if len(m.GroupList()) != 1 {
		t.Fatalf("shared firewall group: %+v", m.GroupList())
	}

	// Sold out at create: the provision fails permanently, nothing left.
	m.Set(func(s *vultrmock.Server) { s.SoldOut["ewr/vc2-1c-2gb"] = true })
	req.IdempotencyKey = "sold-out-run"
	req.Quantity = 1
	req.ConfirmMonthlyUSDMicros = 10_000_000
	q, _, err := svc.CreateProvision(ctx, owner, req)
	if err != nil {
		// The estimate may already refuse a sold-out plan.
		if apiv1.CodeOf(err) == apiv1.CodeInvalidArgument || apiv1.CodeOf(err) == apiv1.CodeFailedPrecondition {
			t.Logf("sold-out plan refused before creating: %v", err)
			goto secrets
		}
		t.Fatal(err)
	}
	q = waitFor(t, svc, q.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudFailed && p.Cleanup == "done" })
	if !strings.Contains(q.Error, "sold out") || len(m.List()) != 0 {
		t.Fatalf("sold out provision: %s %s", q.ErrorCode, q.Error)
	}

secrets:
	// No secret reached resources, jobs, events or the adapter's log.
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
	blobs = append(blobs, m.log.String())
	for _, b := range blobs {
		for _, s := range []string{vultrmock.Key, "PRIVATE KEY", "erdn1."} {
			if strings.Contains(b, s) {
				t.Fatalf("secret %q leaked into %s", s, b[:min(len(b), 300)])
			}
		}
	}
}

func byIDNow(m *mockVultr, id string) vultrmock.Inst {
	for _, in := range m.List() {
		if in.ID == id {
			return in
		}
	}
	return vultrmock.Inst{}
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

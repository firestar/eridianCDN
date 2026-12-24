package linode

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
	"eridian/internal/cloud/linode/linodemock"
	"eridian/internal/config"
	"eridian/internal/store"
)

// TestProvisionThroughEngine drives the provisioning engine with the
// Linode adapter against linodemock, on a private controller nothing can
// connect to: connect (scopes and the free firewall write probe), estimate
// from the types (plan-sized disk, included transfer, USD), create with a
// rate limit and a lost create answer, first boot (the mock Linode runs
// its Metadata user data: one-time SSH key, the controller-made host
// key), the controller pins the generated host key before connecting,
// installs, enrolls over the control listener, replaces the host key and
// revokes the bootstrap; then cancel with cleanup deleting every server
// and its firewall; then a sold-out plan failing permanently. Nothing
// reaches Akamai; nothing costs money.
func TestProvisionThroughEngine(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ctl := cloudtest.NewController(t, dir, nil, nil)
	st := ctl.Store

	m := newMock(t)
	m.set(func(s *linodemock.Server) {
		s.OnCreate = func(l linodemock.Linode) { ctl.VMs.Boot(l.IPv4[0], "linux", l.UserData) }
	})
	credFile := filepath.Join(dir, "linode.json")
	if err := os.WriteFile(credFile, testCred().Data, 0o600); err != nil {
		t.Fatal(err)
	}
	pkgURL, pkgSum := ctl.Pkgs.Add("eridian_1.0.0_amd64.deb", []byte("eridian package for linux amd64"))
	cfg := &config.Cloud{EgressAddresses: []string{cloudtest.Egress},
		Credentials: []config.CloudCredential{{Name: "linode-main", Provider: apiv1.CloudLinode, File: credFile}},
		Packages:    []config.CloudPackage{{OS: "linux", Arch: "amd64", URL: pkgURL, SHA256: pkgSum}}}
	svc := cloud.New(auth.Static(st), ctl.Enroll, cfg, ctl.Options(cloud.Options{Providers: []cloud.Provider{m.provider()},
		Lease: 3 * time.Second, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond, Retry: 30 * time.Millisecond,
		CallTimeout: 10 * time.Second, EnrollTimeout: 20 * time.Second}))
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = svc.Run(runCtx); close(done) }()
	defer func() { stop(); <-done }()

	owner := ctl.Owner
	// A token without the firewall scope cannot connect.
	m.set(func(s *linodemock.Server) { s.Scopes = "linodes:read_write images:read_only" })
	if _, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudLinode, Name: "Linode", CredentialRef: "linode-main"}); err == nil {
		t.Fatal("connect without the firewall scope succeeded")
	}
	m.set(func(s *linodemock.Server) { s.Scopes = "*" })
	acc, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudLinode, Name: "Linode", CredentialRef: "linode-main"})
	if err != nil || acc.Status != apiv1.CloudConnected || acc.LastCheck.ProviderAccount != "eridian-test" {
		t.Fatalf("connect: %+v %v", acc, err)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "us-east",
		Image: "linode/ubuntu24.04", Size: "g6-standard-2", Network: NetworkPublic, DiskGiB: 10, Quantity: 2, NamePrefix: "lin-cloud", MaxAttempts: 3}
	est, err := svc.Estimate(ctx, req)
	// 2 × $24 (disk included: 80 GiB, no disk cost; 4000 GB transfer each).
	if err != nil || est.PerServerUSDMicros != 24_000_000 || est.MonthlyUSDMicros != 48_000_000 || est.DiskUSDMicros != 0 ||
		est.IncludedTrafficBytes == nil || *est.IncludedTrafficBytes != 4000*GB {
		b, _ := json.Marshal(est)
		t.Fatalf("estimate: %s %v", b, err)
	}
	if est.Firewall == nil || est.Firewall.Lifetime != apiv1.FirewallDeletedWithServer {
		t.Fatalf("estimate firewall: %+v", est.Firewall)
	}
	m.set(func(s *linodemock.Server) {
		s.Fail["instances.create"] = []mockFail{{Status: 429, Reason: "Too Many Requests", RetryAfter: "0"}}
		s.Lose["instances.create"] = 1
		s.RunningAfter = 2
	})
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	p, created, err := svc.CreateProvision(ctx, owner, req)
	if err != nil || !created {
		t.Fatalf("create: %v", err)
	}
	p = waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool {
		return p.State == apiv1.CloudAwaitingApproval && p.Servers[0].Bootstrap == apiv1.BootstrapRevoked && p.Servers[1].Bootstrap == apiv1.BootstrapRevoked
	})
	ls := m.LiveLinodes()
	if len(ls) != 2 || len(m.LiveFirewalls()) != 2 {
		t.Fatalf("linodes %d firewalls %d", len(ls), len(m.LiveFirewalls()))
	}
	for i, sv := range p.Servers {
		l := ls[i]
		if sv.State != apiv1.CloudServerEnrolled || sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld || sv.InstanceID != itoa(l.ID) {
			t.Fatalf("server %d: %+v", i, sv)
		}
		vm := ctl.VMs.Get(l.IPv4[0])
		if sv.HostKeySource != apiv1.HostKeyGenerated || sv.HostKeyRotation != apiv1.HostKeyReplaced || sv.HostKey != vm.HostKey ||
			!vm.GeneratedHostKey || !vm.Revoked {
			t.Fatalf("server %d bring-up: %+v vm %+v", i, sv, vm)
		}
		if fw := m.FirewallOf(l.ID); fw == nil || fw.Rules.InboundPolicy != "DROP" || fw.Label != FirewallLabel(p.ID+"-"+itoa(sv.Index)) {
			t.Fatalf("server %d firewall: %+v", i, fw)
		}
		if !strings.Contains(l.UserData, "ERIDIAN_HOSTKEY_EOF") || !strings.Contains(l.UserData, "passwd -l root") {
			t.Fatalf("server %d user data lacks the host key or the root lock", i)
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
	if len(m.LiveLinodes()) != 0 || len(m.LiveFirewalls()) != 0 {
		t.Fatalf("left after cleanup: %v %v", m.LiveLinodes(), m.LiveFirewalls())
	}
	for _, sv := range p.Servers {
		if sv.State != apiv1.CloudServerDeleted {
			t.Fatalf("server after cleanup: %+v", sv)
		}
	}
	rootPasses := []string{}
	m.Mu.Lock()
	for _, l := range m.Linodes {
		rootPasses = append(rootPasses, l.RootPass)
	}
	m.Mu.Unlock()

	// The plan sells out between the estimate and the create (the engine
	// serves the cached catalog): the provision fails permanently with the
	// sold-out text and nothing is left.
	req.IdempotencyKey, req.Size, req.Quantity = "soldout-run", "g6-nanode-1", 1
	est, err = svc.Estimate(ctx, req)
	if err != nil || est.MonthlyUSDMicros != 5_000_000 {
		t.Fatalf("nanode estimate: %+v %v", est, err)
	}
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	m.set(func(s *linodemock.Server) { s.SoldOut["us-east/g6-nanode-1"] = true })
	q, _, err := svc.CreateProvision(ctx, owner, req)
	if err != nil {
		t.Fatalf("create sold-out provision: %v", err)
	}
	{
		q = waitFor(t, svc, q.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudFailed && p.Cleanup == "done" })
		if q.ErrorCode != apiv1.CodeResourceExhausted || !strings.Contains(q.Error, "sold out") {
			t.Fatalf("sold-out provision: %s %s", q.ErrorCode, q.Error)
		}
	}
	if len(m.LiveLinodes()) != 0 || len(m.LiveFirewalls()) != 0 {
		t.Fatalf("left after sold out: %v %v", m.LiveLinodes(), m.LiveFirewalls())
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
		for _, s := range append([]string{linodemock.FixtureToken, "PRIVATE KEY"}, rootPasses...) {
			if s != "" && strings.Contains(b, s) {
				t.Fatalf("secret leaked into %.300s", b)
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

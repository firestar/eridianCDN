package cloud_test

import (
	"errors"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
)

func detail(err error, key string) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Details[key]
	}
	return ""
}

func TestConnectValidatesAccessAndStoresOnlyReference(t *testing.T) {
	f := newFixture(t)
	f.start()
	req := func(name, ref string, p apiv1.CloudProvider) apiv1.CloudAccountRequest {
		return apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: p, Name: name, CredentialRef: ref}
	}
	for name, tc := range map[string]struct {
		req  apiv1.CloudAccountRequest
		code apiv1.Code
	}{
		"unknown ref":       {req("A", "missing", apiv1.CloudFake), apiv1.CodeNotFound},
		"ref of other kind": {req("A", "aws-main", apiv1.CloudFake), apiv1.CodeInvalidArgument},
		"no adapter":        {req("A", "aws-main", apiv1.CloudAWS), apiv1.CodeFailedPrecondition},
		"rejected creds":    {req("A", "fake-wrong", apiv1.CloudFake), apiv1.CodeFailedPrecondition},
		"world readable":    {req("A", "fake-open", apiv1.CloudFake), apiv1.CodeFailedPrecondition},
		"blank name":        {req(" ", "fake-main", apiv1.CloudFake), apiv1.CodeInvalidArgument},
	} {
		if _, err := f.svc.CreateAccount(f.ctx, f.owner, tc.req); apiv1.CodeOf(err) != tc.code {
			t.Errorf("%s: got %v, want %s", name, err, tc.code)
		}
	}
	f.fp.Set(func(p *fake.Provider) { p.Missing = []string{"compute.create"} })
	if _, err := f.svc.CreateAccount(f.ctx, f.owner, req("A", "fake-main", apiv1.CloudFake)); detail(err, "reason") != "access_denied" {
		t.Fatalf("missing permission: %v", err)
	}
	if list, _ := f.svc.ListAccounts(f.ctx); len(list) != 0 {
		t.Fatalf("failed checks stored accounts: %+v", list)
	}
	f.fp.Set(func(p *fake.Provider) { p.Missing = nil })
	a := f.account("Sandbox", "fake-main")
	if a.Status != apiv1.CloudConnected || a.LastCheck == nil || !a.LastCheck.OK || a.LastCheck.ProviderAccount != "acct-0001" {
		t.Fatalf("account: %+v", a)
	}
	if _, err := f.svc.CreateAccount(f.ctx, f.owner, req("sandbox", "fake-main", apiv1.CloudFake)); apiv1.CodeOf(err) != apiv1.CodeAlreadyExists {
		t.Fatalf("duplicate name: %v", err)
	}
	// A later failing check moves the account to error and blocks
	// provisioning; a passing check restores it.
	f.fp.Set(func(p *fake.Provider) { p.ValidateErr = apiv1.NewError(apiv1.CodeUnavailable, "provider outage") })
	a, err := f.svc.CheckAccount(f.ctx, f.owner, a.ID, 0)
	if err != nil || a.Status != apiv1.CloudAccessError || a.LastCheck.OK {
		t.Fatalf("check: %+v %v", a, err)
	}
	if _, err := f.svc.Estimate(f.ctx, request(a.ID, 1)); detail(err, "reason") != "account_error" {
		t.Fatalf("estimate with failing account: %v", err)
	}
	f.fp.Set(func(p *fake.Provider) { p.ValidateErr = nil })
	if a, err = f.svc.CheckAccount(f.ctx, f.owner, a.ID, a.Revision); err != nil || a.Status != apiv1.CloudConnected {
		t.Fatalf("recheck: %+v %v", a, err)
	}
	provs := f.svc.Providers()
	if len(provs) != 2 || provs[0].Provider != apiv1.CloudAWS || provs[0].Available || !provs[1].Available || len(provs[1].CredentialRefs) != 3 {
		t.Fatalf("providers: %+v", provs)
	}
	f.assertNoSecrets()
}

func TestProvisionEnrollsServersHeldUntilApproved(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	est, err := f.svc.Estimate(f.ctx, request(a.ID, 2))
	if err != nil {
		t.Fatal(err)
	}
	// 2 × ($32 + 128 GiB × $0.08) = $84.48
	if est.PerServerUSDMicros != 42_240_000 || est.MonthlyUSDMicros != 84_480_000 || est.Currency != "USD" {
		t.Fatalf("estimate: %+v", est)
	}
	p := f.provision(request(a.ID, 2))
	if p.State != apiv1.CloudQueued || len(p.Servers) != 2 || p.Servers[1].Name != "sfo-cloud-02" || p.Estimate.MonthlyUSDMicros != est.MonthlyUSDMicros {
		t.Fatalf("created: %+v", p)
	}
	p = f.waitState(p.ID, apiv1.CloudAwaitingApproval)
	for _, sv := range p.Servers {
		if sv.State != apiv1.CloudServerEnrolled || sv.NodeID == "" || sv.Fingerprint == "" || sv.InstanceID == "" {
			t.Fatalf("server: %+v", sv)
		}
		// Enrollment is held by default: pending membership, held delivery.
		if sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld {
			t.Fatalf("server node not held: %+v", sv)
		}
		if n := f.node(sv.NodeID); n.Name != sv.Name {
			t.Fatalf("node name %q, want %q", n.Name, sv.Name)
		}
	}
	insts := f.fp.Instances()
	if len(insts) != 2 || insts[0].Request.Tags["eridian-provision"] != p.ID || insts[0].Request.DiskGiB != 128 {
		t.Fatalf("instances: %+v", insts)
	}
	got, _ := f.svc.GetAccount(f.ctx, a.ID)
	deps, _ := f.svc.Dependents(f.ctx, a.ID)
	if got.DependentServers != 2 || len(deps) != 2 || deps[0].ProvisionID != p.ID || deps[0].Schema != apiv1.SchemaCloudServer {
		t.Fatalf("dependents: %d %+v", got.DependentServers, deps)
	}
	f.approve(p.Servers[0].NodeID)
	p, _ = f.svc.GetProvision(f.ctx, p.ID)
	if p.State != apiv1.CloudAwaitingApproval || p.Servers[0].State != apiv1.CloudServerApproved || p.Servers[0].Delivery != apiv1.DeliveryHeld {
		t.Fatalf("after one approval: %+v", p)
	}
	f.approve(p.Servers[1].NodeID)
	if p, _ = f.svc.GetProvision(f.ctx, p.ID); p.State != apiv1.CloudCompleted {
		t.Fatalf("after both approvals: %s", p.State)
	}
	if f.activeInvitations() != 0 {
		t.Fatal("unused invitations remain")
	}
	if len(f.events("cloud_provision.server_enrolled")) != 2 {
		t.Fatal("enrollment events missing")
	}
	f.assertNoSecrets()
}

func TestCostReviewRequiresCurrentEstimate(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 3)
	if _, _, err := f.svc.CreateProvision(f.ctx, f.owner, req); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("unconfirmed: %v", err)
	}
	est, _ := f.svc.Estimate(f.ctx, req)
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	f.fp.SetPrice("small", 40_000_000) // price changed after review
	_, _, err := f.svc.CreateProvision(f.ctx, f.owner, req)
	if detail(err, "reason") != "cost_changed" || detail(err, "monthly_usd_micros") != "150720000" {
		t.Fatalf("stale confirmation: %v", err)
	}
	for field, mut := range map[string]func(*apiv1.CloudProvisionRequest){
		"region":   func(r *apiv1.CloudProvisionRequest) { r.Region = "mars-1" },
		"image":    func(r *apiv1.CloudProvisionRequest) { r.Region, r.Image = "eu-central-1", "ubuntu-24.04-arm" },
		"network":  func(r *apiv1.CloudProvisionRequest) { r.Region, r.Network = "eu-central-1", "sfo-only" },
		"size":     func(r *apiv1.CloudProvisionRequest) { r.Size = "huge" },
		"disk_gib": func(r *apiv1.CloudProvisionRequest) { r.DiskGiB = 8 },
	} {
		r := request(a.ID, 1)
		mut(&r)
		if _, err := f.svc.Estimate(f.ctx, r); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || err.(*apiv1.Error).Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}
	arch := request(a.ID, 1)
	arch.Image = "ubuntu-24.04-arm" // arm64 image on an amd64 size
	if _, err := f.svc.Estimate(f.ctx, arch); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("arch mismatch: %v", err)
	}
	if n := len(f.fp.Instances()); n != 0 {
		t.Fatalf("%d instances created without a confirmed estimate", n)
	}
}

func TestIdempotencyKeyReturnsSameProvision(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 1)
	req.IdempotencyKey = "console-7f3a"
	first := f.provision(req)
	est, _ := f.svc.Estimate(f.ctx, req)
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	again, created, err := f.svc.CreateProvision(f.ctx, f.owner, req)
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("replay: %v created=%v id=%s want %s", err, created, again.ID, first.ID)
	}
	other := req
	other.Quantity = 2
	if _, _, err := f.svc.CreateProvision(f.ctx, f.owner, other); apiv1.CodeOf(err) != apiv1.CodeConflict {
		t.Fatalf("reused key, different request: %v", err)
	}
	// Another user's key space is separate.
	bob := apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	if p, created, err := f.svc.CreateProvision(f.ctx, bob, req); err != nil || !created || p.ID == first.ID {
		t.Fatalf("other user: %v %v", err, created)
	}
	f.waitState(first.ID, apiv1.CloudAwaitingApproval)
	list, _ := f.svc.ListProvisions(f.ctx, a.ID, "", 0)
	if len(list) != 2 {
		t.Fatalf("provisions: %d", len(list))
	}
}

func TestDisconnectBlocksProvisioningAndTracksDependents(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.waitState(f.provision(request(a.ID, 1)).ID, apiv1.CloudAwaitingApproval)
	a, _ = f.svc.GetAccount(f.ctx, a.ID)
	if err := f.svc.DeleteAccount(f.ctx, f.owner, a.ID, a.Revision); detail(err, "reason") != "account_in_use" {
		t.Fatalf("delete with dependents: %v", err)
	}
	a, err := f.svc.Disconnect(f.ctx, f.owner, a.ID, a.Revision)
	if err != nil || a.Status != apiv1.CloudDisconnected || a.DisconnectedAt == nil || a.DependentServers != 1 {
		t.Fatalf("disconnect: %+v %v", a, err)
	}
	if evs := f.events("cloud_account.disconnected"); len(evs) != 1 {
		t.Fatal("disconnect not audited")
	}
	req := request(a.ID, 1)
	req.ConfirmMonthlyUSDMicros = p.Estimate.MonthlyUSDMicros
	if _, _, err := f.svc.CreateProvision(f.ctx, f.owner, req); detail(err, "reason") != "account_disconnected" {
		t.Fatalf("provision through disconnected account: %v", err)
	}
	// Existing servers stay managed.
	if p2, _ := f.svc.GetProvision(f.ctx, p.ID); p2.Servers[0].State != apiv1.CloudServerEnrolled {
		t.Fatalf("existing server changed: %+v", p2.Servers[0])
	}
	// Reconnect needs a passing check.
	f.fp.Set(func(p *fake.Provider) { p.ValidateErr = apiv1.NewError(apiv1.CodeUnavailable, "outage") })
	if _, err := f.svc.Reconnect(f.ctx, f.owner, a.ID, a.Revision); detail(err, "reason") != "access_denied" {
		t.Fatalf("reconnect failing check: %v", err)
	}
	f.fp.Set(func(p *fake.Provider) { p.ValidateErr = nil })
	a, _ = f.svc.GetAccount(f.ctx, a.ID)
	if a.Status != apiv1.CloudDisconnected {
		t.Fatalf("failed reconnect changed status: %s", a.Status)
	}
	if a, err = f.svc.Reconnect(f.ctx, f.owner, a.ID, a.Revision); err != nil || a.Status != apiv1.CloudConnected {
		t.Fatalf("reconnect: %+v %v", a, err)
	}
	// Remove the server, then the account can go.
	p = f.cancel(p.ID)
	f.waitCleanup(p.ID, "done")
	a, _ = f.svc.GetAccount(f.ctx, a.ID)
	if a.DependentServers != 0 || f.fp.Live() != 0 {
		t.Fatalf("after cleanup: dependents %d live %d", a.DependentServers, f.fp.Live())
	}
	if err := f.svc.DeleteAccount(f.ctx, f.owner, a.ID, a.Revision); err != nil {
		t.Fatal(err)
	}
}

func TestDisconnectMidRunStopsBeforeNextServer(t *testing.T) {
	f := newFixture(t)
	f.fp.Boot = nil // servers never enroll on their own
	block := make(chan struct{})
	f.fp.BlockCreate = block
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.provision(request(a.ID, 2))
	f.wait(p.ID, "first create in flight", func(p apiv1.CloudProvision) bool { return p.Servers[0].State == apiv1.CloudServerCreating })
	a, _ = f.svc.GetAccount(f.ctx, a.ID)
	if _, err := f.svc.Disconnect(f.ctx, f.owner, a.ID, a.Revision); err != nil {
		t.Fatal(err)
	}
	close(block)
	p = f.waitState(p.ID, apiv1.CloudFailed)
	if p.ErrorCode != apiv1.CodeFailedPrecondition || p.Servers[1].State != apiv1.CloudServerPending {
		t.Fatalf("failed: %+v", p)
	}
	p = f.waitCleanup(p.ID, "done")
	if p.Servers[0].State != apiv1.CloudServerDeleted || f.fp.Live() != 0 || len(f.fp.Instances()) != 1 {
		t.Fatalf("cleanup: %+v live %d", p.Servers, f.fp.Live())
	}
	if f.activeInvitations() != 0 {
		t.Fatal("invitation of the deleted server still usable")
	}
	// Retry is blocked while the account is disconnected.
	if _, err := f.svc.Retry(f.ctx, f.owner, p.ID, p.Revision); detail(err, "reason") != "account_disconnected" {
		t.Fatalf("retry through disconnected account: %v", err)
	}
}

func TestTransientCreateFailuresAreRetried(t *testing.T) {
	f := newFixture(t)
	f.fp.CreateFailures = 2
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.waitState(f.provision(request(a.ID, 1)).ID, apiv1.CloudAwaitingApproval)
	if p.Attempts != 3 || len(f.fp.Instances()) != 1 {
		t.Fatalf("attempts %d, instances %d", p.Attempts, len(f.fp.Instances()))
	}
	// Each attempt issued a fresh invitation and withdrew the previous one.
	if f.activeInvitations() != 0 {
		t.Fatal("stale invitations remain")
	}
}

func TestLostCreateResponseDoesNotDuplicateInstance(t *testing.T) {
	f := newFixture(t)
	f.fp.CreateLost = 1
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.waitState(f.provision(request(a.ID, 1)).ID, apiv1.CloudAwaitingApproval)
	if n := len(f.fp.Instances()); n != 1 || p.Servers[0].InstanceID != f.fp.Instances()[0].ID {
		t.Fatalf("instances %d, server %+v", n, p.Servers[0])
	}
	// The retry found the instance by its token and kept its invitation.
	if p.Attempts != 2 || p.Servers[0].NodeID == "" {
		t.Fatalf("provision: %+v", p)
	}
}

func TestQuotaErrorFailsPermanentlyCleansUpAndRetryRecreates(t *testing.T) {
	f := newFixture(t)
	f.fp.Boot = nil
	f.fp.QuotaAfter = 1
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.waitState(f.provision(request(a.ID, 3)).ID, apiv1.CloudFailed)
	if p.ErrorCode != apiv1.CodeResourceExhausted || p.Attempts != 1 {
		t.Fatalf("failed: %+v", p)
	}
	p = f.waitCleanup(p.ID, "done")
	if f.fp.Live() != 0 || p.Servers[0].State != apiv1.CloudServerDeleted || p.Servers[1].State != apiv1.CloudServerDeleted {
		t.Fatalf("cleanup: live %d servers %+v", f.fp.Live(), p.Servers)
	}
	if len(f.events("cloud_provision.failed")) != 1 {
		t.Fatal("failure not audited")
	}
	f.fp.Set(func(fp *fake.Provider) { fp.QuotaAfter, fp.Boot = 0, f.boot })
	p, err := f.svc.Retry(f.ctx, f.owner, p.ID, p.Revision)
	if err != nil || p.State != apiv1.CloudQueued {
		t.Fatalf("retry: %+v %v", p, err)
	}
	p = f.waitState(p.ID, apiv1.CloudAwaitingApproval)
	if f.fp.Live() != 3 {
		t.Fatalf("live after retry: %d", f.fp.Live())
	}
	if _, err := f.svc.Retry(f.ctx, f.owner, p.ID, p.Revision); detail(err, "reason") != "not_retryable" {
		t.Fatalf("retry of awaiting approval: %v", err)
	}
}

func TestServerThatNeverEnrollsTimesOutAndIsDeleted(t *testing.T) {
	f := newFixture(t)
	f.fp.Boot = nil
	f.opts.EnrollTimeout = 300 * time.Millisecond
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.waitState(f.provision(request(a.ID, 1)).ID, apiv1.CloudFailed)
	if p.ErrorCode != apiv1.CodeUnavailable {
		t.Fatalf("failed: %+v", p)
	}
	p = f.waitCleanup(p.ID, "done")
	if f.fp.Live() != 0 || f.activeInvitations() != 0 {
		t.Fatalf("leftovers: live %d invitations %d", f.fp.Live(), f.activeInvitations())
	}
}

func TestInstanceDyingBeforeEnrollFailsServer(t *testing.T) {
	f := newFixture(t)
	f.fp.Boot = nil
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.provision(request(a.ID, 1))
	p = f.wait(p.ID, "booting", func(p apiv1.CloudProvision) bool { return p.Servers[0].State == apiv1.CloudServerBooting })
	f.fp.SetState(p.Servers[0].InstanceID, cloud.InstanceFailed)
	p = f.waitState(p.ID, apiv1.CloudFailed)
	f.waitCleanup(p.ID, "done")
	if f.fp.Live() != 0 {
		t.Fatal("dead instance not deleted")
	}
}

func TestCancelDuringCreateAndAfterEnrollCleansUp(t *testing.T) {
	f := newFixture(t)
	block := make(chan struct{})
	f.fp.BlockCreate = block
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.provision(request(a.ID, 1))
	f.wait(p.ID, "create in flight", func(p apiv1.CloudProvision) bool { return p.Servers[0].State == apiv1.CloudServerCreating })
	p = f.cancel(p.ID)
	if p.State != apiv1.CloudCanceled || p.Servers[0].State != apiv1.CloudServerDeleting {
		t.Fatalf("canceled: %+v", p)
	}
	p = f.waitCleanup(p.ID, "done")
	if len(f.fp.Instances()) != 0 || f.activeInvitations() != 0 || p.Servers[0].State != apiv1.CloudServerDeleted {
		t.Fatalf("after cancel: %+v instances %d", p.Servers, len(f.fp.Instances()))
	}
	if _, err := f.svc.Cancel(f.ctx, f.owner, p.ID, p.Revision); detail(err, "reason") != "terminal" {
		t.Fatalf("second cancel: %v", err)
	}
	f.fp.Set(func(fp *fake.Provider) { fp.BlockCreate = nil })

	// Cancel after enrollment: the approved server is kept, the pending
	// node is revoked and its instance deleted.
	q := f.waitState(f.provision(request(a.ID, 2)).ID, apiv1.CloudAwaitingApproval)
	f.approve(q.Servers[0].NodeID)
	q = f.cancel(q.ID)
	q = f.waitCleanup(q.ID, "done")
	if q.Servers[0].State != apiv1.CloudServerApproved || q.Servers[1].State != apiv1.CloudServerDeleted {
		t.Fatalf("servers: %+v", q.Servers)
	}
	if n := f.node(q.Servers[1].NodeID); n.Membership != apiv1.MembershipRevoked {
		t.Fatalf("pending node of canceled server: %s", n.Membership)
	}
	if f.fp.Live() != 1 {
		t.Fatalf("live: %d", f.fp.Live())
	}
	f.assertNoSecrets()
}

func TestCleanupRetriesFailedDeletes(t *testing.T) {
	f := newFixture(t)
	f.fp.DeleteFailures = 2
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.waitState(f.provision(request(a.ID, 1)).ID, apiv1.CloudAwaitingApproval)
	p = f.cancel(p.ID)
	p = f.waitCleanup(p.ID, "done")
	if _, del := f.fp.Calls(); del != 3 || f.fp.Live() != 0 {
		t.Fatalf("delete calls %d live %d", del, f.fp.Live())
	}
	if p.Servers[0].Error != "" {
		t.Fatalf("error kept after success: %+v", p.Servers[0])
	}
}

func TestRemoveServerRequiresNodeOutOfService(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.waitState(f.provision(request(a.ID, 2)).ID, apiv1.CloudAwaitingApproval)
	f.approve(p.Servers[0].NodeID)
	p, _ = f.svc.GetProvision(f.ctx, p.ID)
	if _, err := f.svc.RemoveServer(f.ctx, f.owner, p.ID, 1, p.Revision); detail(err, "reason") != "node_in_use" {
		t.Fatalf("remove approved: %v", err)
	}
	if _, err := f.svc.RemoveServer(f.ctx, f.owner, p.ID, 9, p.Revision); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("remove unknown index: %v", err)
	}
	// Pending server: removal revokes the node and deletes the instance.
	p, err := f.svc.RemoveServer(f.ctx, f.owner, p.ID, 2, p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	p = f.waitCleanup(p.ID, "done")
	if p.Servers[1].State != apiv1.CloudServerDeleted || f.node(p.Servers[1].NodeID).Membership != apiv1.MembershipRevoked {
		t.Fatalf("removed: %+v", p.Servers[1])
	}
	// The approved node, once revoked (or decommissioned), can go too.
	n := f.node(p.Servers[0].NodeID)
	if _, err := f.en.Revoke(f.ctx, f.owner, n.ID, n.Revision); err != nil {
		t.Fatal(err)
	}
	p, _ = f.svc.GetProvision(f.ctx, p.ID)
	if p.Servers[0].State != apiv1.CloudServerRejected {
		t.Fatalf("revoked server state: %s", p.Servers[0].State)
	}
	if p, err = f.svc.RemoveServer(f.ctx, f.owner, p.ID, 1, p.Revision); err != nil {
		t.Fatal(err)
	}
	f.waitCleanup(p.ID, "done")
	if f.fp.Live() != 0 || len(f.events("cloud_provision.server_deleted")) != 2 {
		t.Fatalf("live %d", f.fp.Live())
	}
}

// TestRemovingEveryServerEndsAwaitingApproval (B8 follow-up, seen on a
// real Vultr run): once the last server of a provision waiting for
// approval is removed nothing is left to approve, so the provision is
// canceled (terminal, retryable) instead of staying awaiting_approval.
// With an approved server left it reads completed.
func TestRemovingEveryServerEndsAwaitingApproval(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.waitState(f.provision(request(a.ID, 2)).ID, apiv1.CloudAwaitingApproval)
	p, err := f.svc.RemoveServer(f.ctx, f.owner, p.ID, 1, p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	p = f.waitCleanup(p.ID, "done")
	if p.State != apiv1.CloudAwaitingApproval || p.Servers[0].State != apiv1.CloudServerDeleted {
		t.Fatalf("one of two removed: %s %+v", p.State, p.Servers)
	}
	if p, err = f.svc.RemoveServer(f.ctx, f.owner, p.ID, 2, p.Revision); err != nil {
		t.Fatal(err)
	}
	p = f.waitCleanup(p.ID, "done")
	if p.State != apiv1.CloudCanceled || p.Step != "every server removed" || !p.State.Terminal() {
		t.Fatalf("every server removed: %s %q %+v", p.State, p.Step, p.Servers)
	}
	if f.fp.Live() != 0 || len(f.events("cloud_provision.canceled")) != 1 {
		t.Fatalf("live %d canceled events %d", f.fp.Live(), len(f.events("cloud_provision.canceled")))
	}
	// Canceled provisions can be retried: both servers are created again.
	if _, err := f.svc.Retry(f.ctx, f.owner, p.ID, p.Revision); err != nil {
		t.Fatalf("retry: %v", err)
	}
	p = f.waitState(p.ID, apiv1.CloudAwaitingApproval)
	if p.Servers[0].Generation != 1 || p.Servers[1].Generation != 1 || f.fp.Live() != 2 {
		t.Fatalf("after retry: %+v live %d", p.Servers, f.fp.Live())
	}

	// One approved, the other removed: completed, not canceled.
	q := f.waitState(f.provision(request(a.ID, 2)).ID, apiv1.CloudAwaitingApproval)
	f.approve(q.Servers[0].NodeID)
	q, _ = f.svc.GetProvision(f.ctx, q.ID)
	if q, err = f.svc.RemoveServer(f.ctx, f.owner, q.ID, 2, q.Revision); err != nil {
		t.Fatal(err)
	}
	q = f.waitCleanup(q.ID, "done")
	if q.State != apiv1.CloudCompleted {
		t.Fatalf("approved one kept: %s %+v", q.State, q.Servers)
	}
}

func TestRestartResumesInterruptedProvision(t *testing.T) {
	f := newFixture(t)
	block := make(chan struct{})
	f.fp.BlockCreate = block
	f.opts.Lease = time.Second
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.provision(request(a.ID, 1))
	f.wait(p.ID, "create in flight", func(p apiv1.CloudProvision) bool { return p.Servers[0].State == apiv1.CloudServerCreating })
	f.stop() // controller shutdown mid-create
	p, _ = f.svc.GetProvision(f.ctx, p.ID)
	if p.State != apiv1.CloudQueued {
		t.Fatalf("after shutdown: %s %s", p.State, p.Step)
	}
	close(block)
	f.start() // a new controller process; the lease expires and it resumes
	p = f.waitState(p.ID, apiv1.CloudAwaitingApproval)
	if len(f.fp.Instances()) != 1 || f.activeInvitations() != 0 {
		t.Fatalf("instances %d invitations %d", len(f.fp.Instances()), f.activeInvitations())
	}
}

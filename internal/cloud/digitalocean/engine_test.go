package digitalocean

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
	"eridian/internal/cloud/digitalocean/digitaloceanmock"
	"eridian/internal/config"
	"eridian/internal/store"
)

// TestProvisionThroughEngine drives the provisioning engine with the
// DigitalOcean adapter against the mocked API on a private controller
// nothing can connect to: connect (scope check), estimate from the size
// list (USD, plan disk and transfer included), create with a rate limit and
// a lost create answer, first boot (the mock Droplet runs its user data: a
// one-time SSH key and the controller-made host key), the controller pins
// the generated host key before connecting, installs, enrolls the servers
// over their control listener, replaces the host key and revokes the
// bootstrap; then cancel with cleanup deleting every Droplet, and a droplet
// limit failing a provision permanently. Nothing reaches DigitalOcean;
// nothing costs money.
func TestProvisionThroughEngine(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ctl := cloudtest.NewController(t, dir, nil, nil)
	st := ctl.Store

	m := newMock(t)
	m.OnCreate = func(d digitaloceanmock.Droplet) { ctl.VMs.Boot(d.IPv4, "linux", d.UserData) }
	credFile := filepath.Join(dir, "do.json")
	if err := os.WriteFile(credFile, testCred().Data, 0o600); err != nil {
		t.Fatal(err)
	}
	pkgURL, pkgSum := ctl.Pkgs.Add("eridian_1.0.0_amd64.deb", []byte("eridian package for linux amd64"))
	cfg := &config.Cloud{EgressAddresses: []string{cloudtest.Egress},
		Credentials: []config.CloudCredential{{Name: "do-main", Provider: apiv1.CloudDigitalOcean, File: credFile}},
		Packages:    []config.CloudPackage{{OS: "linux", Arch: "amd64", URL: pkgURL, SHA256: pkgSum}}}
	svc := cloud.New(auth.Static(st), ctl.Enroll, cfg, ctl.Options(cloud.Options{Providers: []cloud.Provider{m.provider()},
		Lease: 3 * time.Second, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond, Retry: 30 * time.Millisecond,
		CallTimeout: 10 * time.Second, EnrollTimeout: 20 * time.Second}))
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = svc.Run(runCtx); close(done) }()
	defer func() { stop(); <-done }()

	owner := ctl.Owner
	// A missing scope blocks connecting.
	m.Set(func(s *digitaloceanmock.Server) { s.Denied["firewall:read"] = true })
	if _, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudDigitalOcean, Name: "DO team", CredentialRef: "do-main"}); err == nil {
		t.Fatal("connect with a missing scope succeeded")
	}
	m.Set(func(s *digitaloceanmock.Server) { delete(s.Denied, "firewall:read") })
	acc, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudDigitalOcean, Name: "DO team", CredentialRef: "do-main"})
	if err != nil || acc.Status != apiv1.CloudConnected || !strings.HasPrefix(acc.LastCheck.ProviderAccount, "team ") {
		t.Fatalf("connect: %+v %v", acc, err)
	}
	if len(acc.LastCheck.Unverified) == 0 {
		t.Fatalf("write scopes reported as passed: %+v", acc.LastCheck)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "nyc3",
		Image: "ubuntu-24-04-x64", Size: "s-2vcpu-4gb", Network: DefaultNetwork, DiskGiB: 10, Quantity: 2, NamePrefix: "do-cloud", MaxAttempts: 3}
	est, err := svc.Estimate(ctx, req)
	// 2 × $24 (80 GB disk and 4 TB transfer included).
	if err != nil || est.PerServerUSDMicros != 24_000_000 || est.MonthlyUSDMicros != 48_000_000 || est.DiskUSDMicros != 0 {
		t.Fatalf("estimate: %+v %v", est, err)
	}
	if est.IncludedTrafficBytes == nil || *est.IncludedTrafficBytes != 4000*GiB || est.DiskGiB != 80 {
		t.Fatalf("estimate included: %+v", est)
	}
	m.Set(func(s *digitaloceanmock.Server) {
		s.Fail["droplets.create"] = []digitaloceanmock.Fail{{Status: 429, ID: "too_many_requests", Message: "API Rate limit exceeded."}}
		s.Lose["droplets.create"] = 1
		s.ActivePolls = 2
	})
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	p, created, err := svc.CreateProvision(ctx, owner, req)
	if err != nil || !created {
		t.Fatalf("create: %v", err)
	}
	p = waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudAwaitingApproval })
	p = waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool {
		return !slices.ContainsFunc(p.Servers, func(s apiv1.CloudServer) bool { return s.Bootstrap == apiv1.BootstrapActive })
	})
	live := m.Live()
	if len(live) != 2 {
		t.Fatalf("droplets: %d", len(live))
	}
	for _, sv := range p.Servers {
		vm := ctl.VMs.Get(sv.Address)
		if sv.State != apiv1.CloudServerEnrolled || sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld || vm == nil {
			t.Fatalf("server: %+v", sv)
		}
		if sv.HostKeySource != apiv1.HostKeyGenerated || !vm.GeneratedHostKey || sv.HostKeyRotation != apiv1.HostKeyReplaced ||
			sv.HostKey != vm.HostKey || sv.Bootstrap != apiv1.BootstrapRevoked || !vm.Revoked {
			t.Fatalf("server bring-up: %+v (vm %+v)", sv, vm)
		}
		if !slices.ContainsFunc(live, func(d digitaloceanmock.Droplet) bool {
			return d.IPv4 == sv.Address && slices.Contains(d.Tags, "eridian-provision:"+tagValue(p.ID)) && slices.Contains(d.Tags, NodeTag)
		}) {
			t.Fatalf("no droplet for %+v", sv)
		}
	}
	if p.Firewall == nil || len(p.Firewall.Entries) == 0 || p.Firewall.Entries[0].Kind != apiv1.CloudFirewallObject {
		t.Fatalf("recorded firewall plan: %+v", p.Firewall)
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
	if n := len(m.Live()); n != 0 {
		t.Fatalf("%d droplets left after cleanup", n)
	}
	for _, sv := range p.Servers {
		if sv.State != apiv1.CloudServerDeleted {
			t.Fatalf("server after cleanup: %+v", sv)
		}
	}
	if len(m.FirewallList()) == 0 {
		t.Fatal("shared firewalls deleted with the servers")
	}

	// The droplet limit fails the provision permanently and cleanup
	// deletes the first server.
	m.Set(func(s *digitaloceanmock.Server) { s.DropletLimit = 1 })
	req.IdempotencyKey = "limit-run"
	q, _, err := svc.CreateProvision(ctx, owner, req)
	if err != nil {
		t.Fatal(err)
	}
	q = waitFor(t, svc, q.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudFailed && p.Cleanup == "done" })
	if q.ErrorCode != apiv1.CodeResourceExhausted || !strings.Contains(q.Error, "droplet limit") {
		t.Fatalf("limit provision: %s %s", q.ErrorCode, q.Error)
	}
	if n := len(m.Live()); n != 0 {
		t.Fatalf("%d droplets left after the limit failure", n)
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
		for _, s := range []string{digitaloceanmock.Token[7:], "PRIVATE KEY", "ERIDIAN_KEY_EOF"} {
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

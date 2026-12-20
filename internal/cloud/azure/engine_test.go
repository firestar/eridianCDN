package azure

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/config"
	"eridian/internal/enroll"
	"eridian/internal/store"
)

// tokenFromUserData extracts the invitation token the Linux bootstrap
// writes to its private token file.
func tokenFromUserData(ud string) string {
	_, rest, ok := strings.Cut(ud, "<<'ERIDIAN_TOKEN_EOF'\n")
	if !ok {
		return ""
	}
	tok, _, _ := strings.Cut(rest, "\n")
	return tok
}

// TestProvisionThroughEngine drives the provisioning engine with the Azure
// adapter against the mocked API: estimate from the Azure catalog (tiered
// disk price), create with throttling, a lost deployment answer and an
// expired token, first boot (the mock "VM" enrolls with the token from its
// custom data once its deployment succeeds), servers held for approval,
// then cancel and cleanup delete every resource. Nothing reaches Azure;
// nothing costs money.
func TestProvisionThroughEngine(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, "ca")})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	en.NodeRoutes(mux)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(tls.NewListener(ln, en.ServerTLSConfig()))
	defer srv.Close()
	callback := "https://" + ln.Addr().String()

	m := newMock(t)
	bootCtx, stopBoot := context.WithCancel(ctx)
	defer stopBoot()
	m.set(func(m *mockAzure) {
		m.DeployPolls = 2
		m.OnDeploy = func(d mockDeployment) {
			tok := tokenFromUserData(d.CustomData)
			if !strings.Contains(d.CustomData, "url='"+callback+"'") || !strings.HasPrefix(tok, "erdn1.") {
				t.Errorf("bad custom data for %s", d.Name)
				return
			}
			c := enroll.NewClient(filepath.Join(dir, "nodes", d.Name), callback, nil)
			if _, err := c.Enroll(bootCtx, tok, enroll.EnrollInfo{Hostname: d.Name, Name: d.Tags["eridian-server"],
				Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "0.0.0-test"}); err != nil && bootCtx.Err() == nil {
				t.Errorf("enroll %s: %v", d.Name, err)
			}
		}
	})
	credFile := filepath.Join(dir, "azure.json")
	if err := os.WriteFile(credFile, testCred(`,"locations":["westeurope"]`).Data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Cloud{CallbackURL: callback, Credentials: []config.CloudCredential{{Name: "azure-main", Provider: apiv1.CloudAzure, File: credFile}},
		// Public images need a first-boot package (fixture URL, never fetched).
		Packages: []config.CloudPackage{{OS: "linux", Arch: "amd64", URL: "https://pkg.example.test/eridian_amd64.deb", SHA256: strings.Repeat("ab", 32)}}}
	svc := cloud.New(auth.Static(st), en, cfg, cloud.Options{Providers: []cloud.Provider{m.provider()},
		Lease: 3 * time.Second, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond, Retry: 30 * time.Millisecond,
		CallTimeout: 10 * time.Second, EnrollTimeout: 20 * time.Second})
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = svc.Run(runCtx); close(done) }()
	defer func() { stop(); <-done }()

	owner := apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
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
		for _, s := range []string{mockSecret, mockAccess, "erdn1."} {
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

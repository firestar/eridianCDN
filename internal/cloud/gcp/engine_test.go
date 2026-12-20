package gcp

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

// tokenFromScript extracts the invitation token the Linux first-boot
// script writes to its private token file.
func tokenFromScript(s string) string {
	_, rest, ok := strings.Cut(s, "<<'ERIDIAN_TOKEN_EOF'\n")
	if !ok {
		return ""
	}
	tok, _, _ := strings.Cut(rest, "\n")
	return tok
}

// TestProvisionThroughEngine drives the provisioning engine with the GCP
// adapter against the mocked APIs: connect (permission check), estimate
// from the Compute Engine catalog and billing prices, create with a rate
// limit, a lost insert response and slow operations, first boot (the mock
// "instance" enrolls with the token from its startup script), servers held
// for approval, then a quota failure and cancel with cleanup deleting every
// instance. Nothing reaches Google; nothing costs money.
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
	m.OnInsert = func(inst mockInst) {
		tok := tokenFromScript(inst.Script)
		if !strings.Contains(inst.Script, "url='"+callback+"'") || !strings.HasPrefix(tok, "erdn1.") {
			t.Errorf("bad startup script for %s", inst.Name)
			return
		}
		c := enroll.NewClient(filepath.Join(dir, "nodes", inst.Name), callback, nil)
		if _, err := c.Enroll(bootCtx, tok, enroll.EnrollInfo{Hostname: inst.Name, Name: inst.Body.Labels["eridian-server"],
			Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "0.0.0-test"}); err != nil && bootCtx.Err() == nil {
			t.Errorf("enroll %s: %v", inst.Name, err)
		}
	}
	credFile := filepath.Join(dir, "gcp.json")
	if err := os.WriteFile(credFile, testCredJSON(map[string]any{"zones": []string{"us-central1-a"},
		"machine_types": []string{"e2-medium", "n2-standard-2"}}), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Cloud{CallbackURL: callback, Credentials: []config.CloudCredential{{Name: "gcp-main", Provider: apiv1.CloudGCP, File: credFile}},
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
	// Missing permissions block connecting.
	m.set(func(m *mockGCP) { m.Denied["compute.instances.create"] = true })
	if _, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudGCP, Name: "GCP sandbox", CredentialRef: "gcp-main"}); err == nil {
		t.Fatal("connect with a missing permission succeeded")
	}
	m.set(func(m *mockGCP) { delete(m.Denied, "compute.instances.create") })
	acc, err := svc.CreateAccount(ctx, owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudGCP, Name: "GCP sandbox", CredentialRef: "gcp-main"})
	if err != nil || acc.Status != apiv1.CloudConnected || acc.LastCheck.ProviderAccount != mockProject {
		t.Fatalf("connect: %+v %v", acc, err)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "us-central1-a",
		Image: imgUbuntu, Size: "n2-standard-2@us-central1-a", Network: netUSC, DiskGiB: 20, Quantity: 2, NamePrefix: "usc-cloud", MaxAttempts: 3}
	// A Windows-priced size cannot be combined with a Linux image, nor an
	// arm64 image with an x86 size.
	bad := req
	bad.Size = "n2-standard-2@us-central1-a.windows"
	if _, err := svc.Estimate(ctx, bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("os mismatch estimate: %v", err)
	}
	bad = req
	bad.Image = imgArm
	if _, err := svc.Estimate(ctx, bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("arch mismatch estimate: %v", err)
	}
	est, err := svc.Estimate(ctx, req)
	// 2 × ($70.89614 + 20 GiB × $0.10) = $145.79228
	if err != nil || est.PerServerUSDMicros != 72_896_140 || est.MonthlyUSDMicros != 145_792_280 {
		t.Fatalf("estimate: %+v %v", est, err)
	}
	m.set(func(m *mockGCP) {
		m.Fail["instances.insert"] = []mockFail{{Status: 429, Reason: "rateLimitExceeded"}}
		m.Lose["instances.insert"] = 1
		m.OpPolls = 2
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
		if sv.State != apiv1.CloudServerEnrolled || sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld || sv.InstanceID != insts[i].Name {
			t.Fatalf("server %d: %+v", i, sv)
		}
		if insts[i].Name != instanceName(p.ID+"-"+string(rune('1'+i))) || insts[i].Body.Labels["eridian-provision"] != p.ID {
			t.Fatalf("instance %d: %s %v", i, insts[i].Name, insts[i].Body.Labels)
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
	for _, inst := range m.instances() {
		if inst.Status != "DELETED" {
			t.Fatalf("instance %s left %s after cleanup", inst.Name, inst.Status)
		}
	}
	for _, sv := range p.Servers {
		if sv.State != apiv1.CloudServerDeleted {
			t.Fatalf("server after cleanup: %+v", sv)
		}
	}

	// Quota exceeded on the second server fails the provision permanently
	// and cleanup deletes the first.
	m.set(func(m *mockGCP) { m.OpFail["insert"] = []string{"", "QUOTA_EXCEEDED"}; m.OpPolls = 0 })
	req.IdempotencyKey = "quota-run"
	q, _, err := svc.CreateProvision(ctx, owner, req)
	if err != nil {
		t.Fatal(err)
	}
	q = waitFor(t, svc, q.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudFailed && p.Cleanup == "done" })
	if q.ErrorCode != apiv1.CodeResourceExhausted || !strings.Contains(q.Error, "QUOTA_EXCEEDED") {
		t.Fatalf("quota provision: %s %s", q.ErrorCode, q.Error)
	}
	for _, inst := range m.instances() {
		if inst.Status != "DELETED" {
			t.Fatalf("instance %s left %s after quota failure", inst.Name, inst.Status)
		}
	}

	// No secret reached resources, jobs or events.
	_, keyPEM := mockKey()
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
		for _, s := range []string{keyPEM[60:100], "erdn1.", "ya29."} {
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

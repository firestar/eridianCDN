package aws

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

// TestProvisionThroughEngine drives the provisioning engine with the AWS
// adapter against the mocked API: estimate from the AWS catalog, create
// with throttling and a lost RunInstances response, first boot (the mock
// "instance" enrolls with the token from its user data), servers held for
// approval, then cancel and cleanup terminate every instance. Nothing
// reaches AWS; nothing costs money.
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
	m.OnRun = func(inst mockInst) {
		m.setState(inst.ID, "running")
		tok := tokenFromUserData(inst.UserData)
		if !strings.Contains(inst.UserData, "url='"+callback+"'") || !strings.HasPrefix(tok, "erdn1.") {
			t.Errorf("bad user data for %s", inst.ID)
			return
		}
		c := enroll.NewClient(filepath.Join(dir, "nodes", inst.ID), callback, nil)
		if _, err := c.Enroll(bootCtx, tok, enroll.EnrollInfo{Hostname: inst.ID, Name: inst.Params.Get("TagSpecification.1.Tag.1.Value"),
			Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "0.0.0-test"}); err != nil && bootCtx.Err() == nil {
			t.Errorf("enroll %s: %v", inst.ID, err)
		}
	}
	credFile := filepath.Join(dir, "aws.json")
	if err := os.WriteFile(credFile, testCred(`,"regions":["us-east-1"]`).Data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Cloud{CallbackURL: callback, Credentials: []config.CloudCredential{{Name: "aws-main", Provider: apiv1.CloudAWS, File: credFile}},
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
	if err != nil || est.PerServerUSDMicros != 32_928_000 || est.MonthlyUSDMicros != 65_856_000 {
		t.Fatalf("estimate: %+v %v", est, err)
	}
	// The inbound firewall (card CS7): default role agent -> the managed
	// agent group, created in the subnet's VPC, open to the internet.
	if fw := est.Firewall; fw == nil || len(fw.Entries) != 1 || fw.Entries[0].Name != "eridian-nodes-agent" ||
		fw.Entries[0].Action != apiv1.CloudFirewallCreate || !fw.Entries[0].Public || !slices.Equal(fw.Entries[0].Ports, []int{7401}) {
		t.Fatalf("estimate firewall: %+v", est.Firewall)
	}
	// A private subnet without NAT is allowed but warned about.
	iso := req
	iso.Network = subnetIso
	if w, err := svc.Estimate(ctx, iso); err != nil || !slices.ContainsFunc(w.Warnings, func(x apiv1.CloudWarning) bool { return x.Code == "network_no_egress" }) {
		t.Fatalf("no-NAT subnet warning: %+v %v", w.Warnings, err)
	}
	if slices.ContainsFunc(est.Warnings, func(x apiv1.CloudWarning) bool { return x.Code == "network_no_egress" }) {
		t.Fatal("public subnet warned")
	}
	// The catalog v2 region list and region catalog come from the adapter.
	regions, err := svc.RegionList(ctx, acc.ID)
	if err != nil || len(regions.Regions) != 1 || regions.Regions[0].ID != "us-east-1" || !regions.Regions[0].Available {
		t.Fatalf("region list: %+v %v", regions, err)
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
	if p.Firewall == nil || p.Firewall.Entries[0].Name != "eridian-nodes-agent" || p.Estimate.Firewall != nil {
		t.Fatalf("recorded firewall: %+v (estimate %+v)", p.Firewall, p.Estimate.Firewall)
	}
	p = waitFor(t, svc, p.ID, func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudAwaitingApproval })
	if p.Firewall == nil || m.group(vpcUSE, p.Firewall.Entries[0].Name) == nil {
		t.Fatalf("stored firewall / planned group not created: %+v", p.Firewall)
	}
	insts := m.instances()
	if len(insts) != 2 {
		t.Fatalf("instances: %d", len(insts))
	}
	for i, sv := range p.Servers {
		if sv.State != apiv1.CloudServerEnrolled || sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld || sv.InstanceID != insts[i].ID {
			t.Fatalf("server %d: %+v", i, sv)
		}
		if insts[i].Params.Get("ClientToken") != p.ID+"-"+string(rune('1'+i)) {
			t.Fatalf("client token %q", insts[i].Params.Get("ClientToken"))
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
		for _, s := range []string{mockSecret, "erdn1."} {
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

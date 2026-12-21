package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
)

// TestCloudProvisioningThroughControllerRoutes drives accounts, cost
// review, idempotent create, cancel and dependency-aware delete through the
// operator API with a fake provider (no real cloud calls).
func TestCloudProvisioningThroughControllerRoutes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(dir, "fake.json")
	if err := os.WriteFile(credFile, []byte(`{"account":"acct-1","secret":"s3cret-fake"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fp := fake.New("s3cret-fake")
	defer fp.Close()
	// Card PD2: a private controller (no node listener) that dials the
	// simulated servers; their first boot only lets it in.
	ctl := cloudtest.NewController(t, dir, st, en)
	fp.Boot = func(_ context.Context, inst fake.Instance) {
		ctl.VMs.Boot(inst.Address, inst.OS, inst.UserData)
		fp.SetState(inst.ID, cloud.InstanceRunning)
	}
	cl := cloud.New(auth.Static(st), en, &config.Cloud{EgressAddresses: []string{cloudtest.Egress},
		Credentials: []config.CloudCredential{{Name: "fake-main", Provider: apiv1.CloudFake, File: credFile}}},
		ctl.Options(cloud.Options{Providers: []cloud.Provider{fp}, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond, EnrollTimeout: time.Minute}))
	cctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() { _ = cl.Run(cctx) }()

	health := httpapi.NewHealth(apiv1.RoleController)
	api := httptest.NewServer(Handler(health, a, func(mux *http.ServeMux) { en.Routes(mux, a); cl.Routes(mux, a) }))
	defer api.Close()

	anon := &apiCall{t: t, base: api.URL}
	anon.do("GET", "/api/v1/cloud-accounts", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	if r.status != 201 {
		t.Fatalf("setup: %d %s", r.status, r.body)
	}
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	var provs apiv1.Page[apiv1.CloudProviderInfo]
	r = owner.do("GET", "/api/v1/cloud-providers", nil, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &provs) != nil || len(provs.Items) != 1 || !provs.Items[0].Available {
		t.Fatalf("providers: %d %s", r.status, r.body)
	}

	accReq := apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: apiv1.CloudFake, Name: "Sandbox", CredentialRef: "fake-main"}
	(&apiCall{t: t, base: api.URL, cookie: owner.cookie}).do("POST", "/api/v1/cloud-accounts", accReq, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	r = owner.do("POST", "/api/v1/cloud-accounts", accReq, nil)
	var acc apiv1.CloudAccount
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaCloudAccount, &acc) != nil || acc.Status != apiv1.CloudConnected {
		t.Fatalf("connect: %d %s", r.status, r.body)
	}

	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "us-west-1",
		Image: "ubuntu-24.04", Size: "small", Network: "edge-net", DiskGiB: 64, Quantity: 2, IdempotencyKey: "ui-1"}
	var est apiv1.CloudEstimate
	r = owner.do("POST", "/api/v1/cloud-provisions/estimate", req, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &est) != nil || est.MonthlyUSDMicros != 2*(32_000_000+64*80_000) {
		t.Fatalf("estimate: %d %s", r.status, r.body)
	}
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros + 1
	owner.do("POST", "/api/v1/cloud-provisions", req, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	r = owner.do("POST", "/api/v1/cloud-provisions", req, nil)
	var p apiv1.CloudProvision
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaCloudProvision, &p) != nil || r.res.Header.Get("ETag") == "" {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	r = owner.do("POST", "/api/v1/cloud-provisions", req, nil)
	var again apiv1.CloudProvision
	if r.status != 200 || json.Unmarshal([]byte(r.body), &again) != nil || again.ID != p.ID {
		t.Fatalf("replay: %d %s", r.status, r.body)
	}

	// Wait until both instances exist, then the account has dependents.
	deadline := time.Now().Add(15 * time.Second)
	for fp.Live() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("instances not created")
		}
		time.Sleep(20 * time.Millisecond)
	}
	r = owner.do("GET", "/api/v1/cloud-accounts/"+acc.ID, nil, nil)
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaCloudAccount, &acc) != nil || acc.ActiveProvisions != 1 {
		t.Fatalf("account: %d %s", r.status, r.body)
	}
	owner.do("DELETE", "/api/v1/cloud-accounts/"+acc.ID, nil, map[string]string{"If-Match": apiv1.ETag(acc.Revision)}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)

	owner.do("POST", "/api/v1/cloud-provisions/"+p.ID+"/cancel", nil, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	for {
		r = owner.do("GET", "/api/v1/cloud-provisions/"+p.ID, nil, nil)
		_ = json.Unmarshal([]byte(r.body), &p)
		r = owner.do("POST", "/api/v1/cloud-provisions/"+p.ID+"/cancel", nil, map[string]string{"If-Match": r.res.Header.Get("ETag")})
		if r.status == 412 {
			continue // lost a race with a worker write
		}
		if r.status != 200 {
			t.Fatalf("cancel: %d %s", r.status, r.body)
		}
		break
	}
	for p.Cleanup != "done" {
		if time.Now().After(deadline) {
			t.Fatalf("cleanup: %+v", p)
		}
		time.Sleep(20 * time.Millisecond)
		r = owner.do("GET", "/api/v1/cloud-provisions/"+p.ID, nil, nil)
		_ = json.Unmarshal([]byte(r.body), &p)
	}
	var deps apiv1.Page[apiv1.CloudServer]
	r = owner.do("GET", "/api/v1/cloud-accounts/"+acc.ID+"/dependents", nil, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &deps) != nil || len(deps.Items) != 0 || fp.Live() != 0 {
		t.Fatalf("dependents: %d %s live %d", r.status, r.body, fp.Live())
	}
	var list apiv1.Page[apiv1.CloudProvision]
	r = owner.do("GET", "/api/v1/cloud-provisions?account_id="+acc.ID, nil, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &list) != nil || len(list.Items) != 1 || list.Items[0].State != apiv1.CloudCanceled {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	r = owner.do("POST", "/api/v1/cloud-accounts/"+acc.ID+"/disconnect", nil, map[string]string{"If-Match": apiv1.ETag(acc.Revision)})
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaCloudAccount, &acc) != nil || acc.Status != apiv1.CloudDisconnected {
		t.Fatalf("disconnect: %d %s", r.status, r.body)
	}
	owner.do("POST", "/api/v1/cloud-provisions/estimate", req, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	r = owner.do("DELETE", "/api/v1/cloud-accounts/"+acc.ID, nil, map[string]string{"If-Match": apiv1.ETag(acc.Revision)})
	if r.status != 204 {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
}

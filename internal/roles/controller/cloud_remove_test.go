package controller

import (
	"context"
	"encoding/json"
	"fmt"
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

// TestRemovingServersThroughRoutesSettlesProvision (B9): the console and
// MCP remove servers with POST /api/v1/cloud-provisions/{id}/servers/
// {index}/remove. Removing one of two servers waiting for approval keeps
// the provision waiting; removing the last one ends it canceled ("every
// server removed"), retryable, instead of awaiting_approval with every
// server deleted.
func TestRemovingServersThroughRoutesSettlesProvision(t *testing.T) {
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
	ctl := cloudtest.NewController(t, dir, st, en)
	fp.Boot = func(_ context.Context, inst fake.Instance) {
		_, console := ctl.VMs.Boot(inst.Address, inst.OS, inst.UserData)
		ctl.VMs.Set(inst.Address, func(vm *cloudtest.VM) { vm.Preinstalled = true }) // no package feed here
		if keys := cloud.ParseHostKeys(console); len(keys) > 0 {
			fp.SetHostKeys(inst.ID, keys)
		}
		fp.SetState(inst.ID, cloud.InstanceRunning)
	}
	cl := cloud.New(auth.Static(st), en, &config.Cloud{EgressAddresses: []string{cloudtest.Egress},
		Credentials: []config.CloudCredential{{Name: "fake-main", Provider: apiv1.CloudFake, File: credFile}}},
		ctl.Options(cloud.Options{Providers: []cloud.Provider{fp}, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond,
			Retry: 30 * time.Millisecond, EnrollTimeout: time.Minute}))
	cctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() { _ = cl.Run(cctx) }()

	health := httpapi.NewHealth(apiv1.RoleController)
	api := httptest.NewServer(Handler(health, a, func(mux *http.ServeMux) { en.Routes(mux, a); cl.Routes(mux, a) }))
	defer api.Close()
	anon := &apiCall{t: t, base: api.URL}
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

	r = owner.do("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudFake, Name: "Sandbox", CredentialRef: "fake-main"}, nil)
	var acc apiv1.CloudAccount
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaCloudAccount, &acc) != nil {
		t.Fatalf("connect: %d %s", r.status, r.body)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "us-west-1",
		Image: "ubuntu-24.04", Size: "small", Network: "edge-net", DiskGiB: 64, Quantity: 2, IdempotencyKey: "b9-remove"}
	var est apiv1.CloudEstimate
	r = owner.do("POST", "/api/v1/cloud-provisions/estimate", req, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &est) != nil {
		t.Fatalf("estimate: %d %s", r.status, r.body)
	}
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	r = owner.do("POST", "/api/v1/cloud-provisions", req, nil)
	var p apiv1.CloudProvision
	if r.status != 201 || json.Unmarshal([]byte(r.body), &p) != nil {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	get := func() (apiv1.CloudProvision, string) {
		r := owner.do("GET", "/api/v1/cloud-provisions/"+p.ID, nil, nil)
		var q apiv1.CloudProvision
		if r.status != 200 || json.Unmarshal([]byte(r.body), &q) != nil {
			t.Fatalf("get: %d %s", r.status, r.body)
		}
		return q, r.res.Header.Get("ETag")
	}
	waitFor := func(what string, cond func(apiv1.CloudProvision) bool) apiv1.CloudProvision {
		deadline := time.Now().Add(30 * time.Second)
		for {
			q, _ := get()
			if cond(q) {
				return q
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s %q %s %+v", what, q.State, q.Step, q.Error, q.Servers)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	remove := func(index int) {
		for {
			_, etag := get()
			r := owner.do("POST", fmt.Sprintf("/api/v1/cloud-provisions/%s/servers/%d/remove", p.ID, index), nil, map[string]string{"If-Match": etag})
			if r.status == 412 {
				continue // lost a race with a worker write
			}
			if r.status != 200 {
				t.Fatalf("remove %d: %d %s", index, r.status, r.body)
			}
			return
		}
	}
	waitFor("awaiting approval", func(q apiv1.CloudProvision) bool { return q.State == apiv1.CloudAwaitingApproval })
	remove(1)
	q := waitFor("first removed", func(q apiv1.CloudProvision) bool {
		return q.Cleanup == "done" && q.Servers[0].State == apiv1.CloudServerDeleted
	})
	if q.State != apiv1.CloudAwaitingApproval {
		t.Fatalf("one of two removed: %s", q.State)
	}
	remove(2)
	q = waitFor("every server removed", func(q apiv1.CloudProvision) bool {
		return q.Cleanup == "done" && q.Servers[1].State == apiv1.CloudServerDeleted
	})
	if q.State != apiv1.CloudCanceled || q.Step != "every server removed" || fp.Live() != 0 {
		t.Fatalf("every server removed: %s %q live %d", q.State, q.Step, fp.Live())
	}
	// The list (the console's provisions table) shows the same state.
	var list apiv1.Page[apiv1.CloudProvision]
	r = owner.do("GET", "/api/v1/cloud-provisions?account_id="+acc.ID, nil, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &list) != nil || len(list.Items) != 1 || list.Items[0].State != apiv1.CloudCanceled {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	_, etag := get()
	if r = owner.do("POST", "/api/v1/cloud-provisions/"+p.ID+"/retry", nil, map[string]string{"If-Match": etag}); r.status != 200 {
		t.Fatalf("retry: %d %s", r.status, r.body)
	}
}

package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

const (
	imgUbuntu  = "ubuntu-os-cloud:ubuntu-2404-noble-amd64-v20241115"
	imgArm     = "ubuntu-os-cloud:ubuntu-2404-noble-arm64-v20241115"
	imgWindows = "windows-cloud:windows-server-2022-dc-v20241112"
	netUSC     = "us-central1:default"
	testToken  = "cprv_0123456789abcdefghjkmnpqrs-1"
	bootToken  = "erdn1.fixture-invitation-token-0001"
)

func linuxRequest(token string) cloud.CreateRequest {
	return cloud.CreateRequest{Token: token, Name: "use-cloud-1", Region: "us-central1-a", Image: imgUbuntu,
		Size: "n2-standard-2@us-central1-a", Network: netUSC, DiskGiB: 20,
		Tags: map[string]string{"eridian-provision": "cprv_0123456789abcdefghjkmnpqrs", "eridian-server": "use-cloud-1",
			"eridian-account": "cacct_0123456789abcdefghjkmnpqrs"},
		Bootstrap: cloud.Bootstrap{CallbackURL: "https://ctl.example.test:7404", Token: bootToken, NodeName: "use-cloud-1",
			Roles: []apiv1.Role{apiv1.RoleAgent}}}
}

var testTypes = map[string]any{"machine_types": []string{"e2-medium", "n2-standard-2", "t2a-standard-2"}}

func permanentCode(t *testing.T, err error, want apiv1.Code) {
	t.Helper()
	if apiv1.CodeOf(err) != want || !cloud.IsPermanent(err) {
		t.Fatalf("want permanent %s, got %v (permanent=%v)", want, err, cloud.IsPermanent(err))
	}
}

func TestCredentialParsing(t *testing.T) {
	_, keyPEM := mockKey()
	cases := map[string]string{
		"not json":     `nope`,
		"wrong type":   `{"type":"authorized_user","project_id":"eridian-test-1"}`,
		"no email":     `{"type":"service_account","project_id":"eridian-test-1","private_key":"x"}`,
		"bad project":  `{"type":"service_account","project_id":"X","client_email":"a@b.iam.gserviceaccount.com","private_key":"x"}`,
		"bad key":      `{"type":"service_account","project_id":"eridian-test-1","client_email":"a@b.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"}`,
		"bad zone":     string(testCredJSON(map[string]any{"zones": []string{"us-central1"}})),
		"bad mt":       string(testCredJSON(map[string]any{"machine_types": []string{"E2 medium"}})),
		"project over": string(testCredJSON(map[string]any{"project": "Bad_Project"})),
	}
	p := New(Options{})
	for name, data := range cases {
		_, err := p.Catalog(context.Background(), cloud.Credential{Ref: "gcp-x", Data: []byte(data)})
		permanentCode(t, err, apiv1.CodeFailedPrecondition)
		if strings.Contains(err.Error(), "PRIVATE KEY") || strings.Contains(err.Error(), keyPEM[40:80]) {
			t.Fatalf("%s: error leaks key material: %v", name, err)
		}
	}
	a, err := parseCredential(testCred(map[string]any{"project": "other-project-2"}))
	if err != nil || a.project != "other-project-2" || len(a.MachineTypes) != len(DefaultMachineTypes) || a.PrivateKey != "" {
		t.Fatalf("project override: %+v %v", a, err)
	}
}

func TestValidate(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	// A rate-limited token endpoint is retried.
	m.set(func(m *mockGCP) { m.Fail["token"] = []mockFail{{Status: 503, Reason: "temporarily_unavailable"}} })
	acc, err := p.Validate(ctx, testCred(nil))
	if err != nil || acc.ProviderAccount != mockProject || len(acc.Missing) != 0 {
		t.Fatalf("validate: %+v %v", acc, err)
	}
	if m.count("token") != 2 || m.count("testIamPermissions") != 1 || m.count("projects.get") != 1 || m.count("skus") != 1 {
		t.Fatalf("calls: %v", m.Calls)
	}
	// Missing permissions and disabled APIs are reported, not errors.
	m.set(func(m *mockGCP) {
		m.Denied["compute.instances.create"] = true
		m.Denied["compute.subnetworks.use"] = true
		m.Disabled["billing"] = true
	})
	acc, err = p.Validate(ctx, testCred(nil))
	want := []string{"compute.subnetworks.use", "compute.instances.create", "service:cloudbilling.googleapis.com"}
	if err != nil || strings.Join(acc.Missing, ",") != strings.Join(want, ",") {
		t.Fatalf("missing: %+v %v", acc, err)
	}
	m.set(func(m *mockGCP) { m.Disabled["compute"] = true })
	acc, _ = p.Validate(ctx, testCred(nil))
	if !strings.Contains(strings.Join(acc.Missing, ","), "service:compute.googleapis.com") {
		t.Fatalf("compute disabled: %+v", acc)
	}
	// A key Google does not accept fails permanently without echoing it.
	m2 := newMock(t)
	other := testCred(nil)
	var c map[string]any
	_ = json.Unmarshal(other.Data, &c)
	c["client_email"] = "someone-else@eridian-test-1.iam.gserviceaccount.com"
	other.Data, _ = json.Marshal(c)
	_, err = m2.provider().Validate(ctx, other)
	permanentCode(t, err, apiv1.CodePermissionDenied)
	if !strings.Contains(err.Error(), "invalid_grant") || strings.Contains(err.Error(), "eyJ") {
		t.Fatalf("auth error: %v", err)
	}
}

func TestCatalog(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	cat, err := p.Catalog(ctx, testCred(testTypes))
	if err != nil {
		t.Fatal(err)
	}
	var zones []string
	for _, r := range cat.Regions {
		zones = append(zones, r.ID+"="+r.Name)
	}
	if strings.Join(zones, ",") != "europe-west4-a=europe-west4-a · Netherlands,us-central1-a=us-central1-a · Iowa,us-central1-b=us-central1-b · Iowa" {
		t.Fatalf("zones: %v", zones)
	}
	if !strings.Contains(m.LastFilter, `(name = "e2-medium") OR (name = "n2-standard-2") OR (name = "t2a-standard-2")`) {
		t.Fatalf("filter %q", m.LastFilter)
	}
	sizes := map[string]apiv1.CloudSize{}
	for _, s := range cat.Sizes {
		sizes[s.ID] = s
		if len(s.Regions) != 1 || !strings.HasSuffix(strings.TrimSuffix(s.ID, ".windows"), "@"+s.Regions[0]) {
			t.Fatalf("size regions: %+v", s)
		}
	}
	want := map[string]int64{
		// (1 billed shared vCPU × 0.02181159 + 4 GiB × 0.00292353) × 730, rounded up
		"e2-medium@us-central1-a": 24_459_169,
		"e2-medium@us-central1-b": 24_459_169,
		// (2 × 0.031611 + 8 × 0.004237) × 730
		"n2-standard-2@us-central1-a": 70_896_140,
		"n2-standard-2@us-central1-b": 70_896_140,
		// + 2 vCPU × 0.046 Windows license × 730
		"n2-standard-2@us-central1-a.windows": 138_056_140,
		"n2-standard-2@us-central1-b.windows": 138_056_140,
		// (2 × 0.0348 + 8 × 0.00466) × 730
		"n2-standard-2@europe-west4-a":         78_022_400,
		"n2-standard-2@europe-west4-a.windows": 145_182_400,
		// (2 × 0.024 ... ) EMEA E2: (0.024 + 4 × 0.0032) × 730
		"e2-medium@europe-west4-a": 26_864_000,
		// Arm, one zone only, no Windows
		"t2a-standard-2@us-central1-a": 60_006_000,
	}
	if len(sizes) != len(want) {
		t.Fatalf("sizes: %d %v", len(sizes), cat.Sizes)
	}
	for id, price := range want {
		if sizes[id].MonthlyUSDMicros != price {
			t.Fatalf("%s: %+v want %d", id, sizes[id], price)
		}
	}
	if s := sizes["t2a-standard-2@us-central1-a"]; s.Arch != "arm64" || s.OS != "linux" || s.VCPU != 2 || s.MemoryMiB != 8192 {
		t.Fatalf("t2a: %+v", s)
	}
	if s := sizes["e2-medium@us-central1-a"]; !strings.Contains(s.Name, "(shared)") {
		t.Fatalf("shared label: %+v", s)
	}
	if cat.Disk.Type != "pd-balanced" || cat.Disk.MinGiB != 10 || cat.Disk.MaxGiB != 65536 || cat.Disk.MonthlyUSDMicrosPerGiB != 110_000 {
		t.Fatalf("disk: %+v", cat.Disk)
	}
	var nets []string
	for _, n := range cat.Networks {
		nets = append(nets, n.ID+"@"+strings.Join(n.Regions, "+"))
	}
	if strings.Join(nets, ",") != "europe-west4:edge-eu@europe-west4-a,us-central1:default@us-central1-a+us-central1-b" {
		t.Fatalf("networks: %v", nets)
	}
	var imgs []string
	for _, im := range cat.Images {
		imgs = append(imgs, im.ID+"/"+im.OS+"/"+im.Arch)
		if len(im.Regions) != 0 {
			t.Fatalf("images are global: %+v", im)
		}
	}
	if strings.Join(imgs, ",") != imgUbuntu+"/linux/amd64,"+imgArm+"/linux/arm64,"+imgWindows+"/windows/amd64,"+mockProject+":eridian-agent-v3/linux/amd64" {
		t.Fatalf("images: %v", imgs)
	}
	// Cached: no further API calls.
	before := m.count("skus")
	if _, err := p.Catalog(ctx, testCred(testTypes)); err != nil || m.count("skus") != before || m.count("zones.list") != 1 {
		t.Fatalf("cache: %v %v", err, m.Calls)
	}
	// SKUs are paged (3 per page in the mock).
	if before != (len(mockSKUs)+2)/3 {
		t.Fatalf("sku pages: %d", before)
	}

	// Listed zones: only those, which must be UP; the disk price is that
	// of the listed regions.
	one := testCred(map[string]any{"machine_types": []string{"n2-standard-2"}, "zones": []string{"us-central1-a"}})
	cat, err = p.Catalog(ctx, one)
	if err != nil || len(cat.Regions) != 1 || len(cat.Sizes) != 2 || cat.Disk.MonthlyUSDMicrosPerGiB != 100_000 {
		t.Fatalf("one zone: %+v %v", cat, err)
	}
	_, err = p.Catalog(ctx, testCred(map[string]any{"zones": []string{"us-east1-b"}}))
	permanentCode(t, err, apiv1.CodeFailedPrecondition)

	// Billing denied: no prices, no catalog.
	m3 := newMock(t)
	m3.set(func(m *mockGCP) { m.Disabled["billing"] = true })
	_, err = m3.provider().Catalog(ctx, testCred(nil))
	permanentCode(t, err, apiv1.CodePermissionDenied)
}

func TestCreateRequestShape(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, testCred(nil), linuxRequest(testToken))
	if err != nil {
		t.Fatal(err)
	}
	if inst.ID != "cprv-0123456789abcdefghjkmnpqrs-1" || inst.State != cloud.InstanceRunning || !strings.HasPrefix(inst.Address, "203.0.113.") {
		t.Fatalf("instance: %+v", inst)
	}
	insts := m.instances()
	if len(insts) != 1 {
		t.Fatalf("instances: %d", len(insts))
	}
	b := insts[0].Body
	d := b.Disks[0]
	if b.MachineType != "zones/us-central1-a/machineTypes/n2-standard-2" || !d.Boot || !d.AutoDelete ||
		d.InitializeParams.DiskSizeGb != "20" || d.InitializeParams.DiskType != "zones/us-central1-a/diskTypes/pd-balanced" ||
		d.InitializeParams.SourceImage != "projects/ubuntu-os-cloud/global/images/ubuntu-2404-noble-amd64-v20241115" ||
		b.NetworkInterfaces[0].Subnetwork != "regions/us-central1/subnetworks/default" ||
		len(b.NetworkInterfaces[0].AccessConfigs) != 1 || b.NetworkInterfaces[0].AccessConfigs[0].Type != "ONE_TO_ONE_NAT" {
		t.Fatalf("body: %+v", b)
	}
	wantLabels := map[string]string{"eridian-token": "cprv_0123456789abcdefghjkmnpqrs-1", "eridian-provision": "cprv_0123456789abcdefghjkmnpqrs",
		"eridian-server": "use-cloud-1", "eridian-account": "cacct_0123456789abcdefghjkmnpqrs", "eridian-name": "use-cloud-1"}
	for k, v := range wantLabels {
		if b.Labels[k] != v || d.InitializeParams.Labels[k] != v {
			t.Fatalf("label %s: %v / %v", k, b.Labels, d.InitializeParams.Labels)
		}
	}
	if _, ok := insts[0].Raw["serviceAccounts"]; ok {
		t.Fatal("instances must not get a service account")
	}
	if len(b.Metadata.Items) != 1 || b.Metadata.Items[0].Key != "startup-script" {
		t.Fatalf("metadata: %+v", b.Metadata)
	}
	s := insts[0].Script
	if !strings.HasPrefix(s, "#!/bin/sh\n# eridian:gce-startup") || !strings.Contains(s, "marker=/var/lib/eridian-bootstrap.done") ||
		!strings.Contains(s, "# eridian:cloud-bootstrap") || !strings.Contains(s, "<<'ERIDIAN_TOKEN_EOF'\n"+bootToken+"\n") ||
		!strings.HasSuffix(s, "exit \"$status\"\n") {
		t.Fatalf("startup script:\n%s", s)
	}
	for _, l := range b.Labels {
		if strings.Contains(l, "erdn1") {
			t.Fatal("bootstrap token in labels")
		}
	}

	// Windows image + Windows-priced size, no external IP.
	win := linuxRequest("cprv_0123456789abcdefghjkmnpqrs-2")
	win.Image, win.Size, win.DiskGiB = imgWindows, "n2-standard-2@us-central1-a.windows", 64
	if _, err := p.Create(ctx, testCred(map[string]any{"no_external_ip": true}), win); err != nil {
		t.Fatal(err)
	}
	w := m.instances()[1]
	if w.Body.Metadata.Items[0].Key != "windows-startup-script-ps1" || len(w.Body.NetworkInterfaces[0].AccessConfigs) != 0 ||
		!strings.Contains(w.Script, "$s = @'\n# eridian:cloud-bootstrap") || !strings.Contains(w.Script, "\n'@\n") ||
		!strings.Contains(w.Script, `C:\ProgramData\Eridian-bootstrap.done`) || strings.Contains(w.Script, "<powershell>") {
		t.Fatalf("windows: %+v\n%s", w.Body, w.Script)
	}

	// Rejected before any insert.
	inserts := m.count("instances.insert")
	bad := []struct {
		field string
		mod   func(r *cloud.CreateRequest)
	}{
		{"size", func(r *cloud.CreateRequest) { r.Size = "n2-standard-2@us-central1-a.windows" }}, // Linux image
		{"size", func(r *cloud.CreateRequest) { r.Size = "n2-standard-2@us-central1-b" }},         // other zone
		{"disk_gib", func(r *cloud.CreateRequest) {
			r.Image, r.Size, r.DiskGiB = imgWindows, "n2-standard-2@us-central1-a.windows", 20
		}},
		{"network", func(r *cloud.CreateRequest) { r.Network = "europe-west4:edge-eu" }},
		{"image", func(r *cloud.CreateRequest) { r.Image = "projects/ubuntu-os-cloud/global/images/x" }},
		{"image", func(r *cloud.CreateRequest) { r.Image = "ubuntu-os-cloud:no-such-image" }},
		{"region", func(r *cloud.CreateRequest) { r.Region = "us-central1" }},
	}
	for _, c := range bad {
		r := linuxRequest("cprv_0123456789abcdefghjkmnpqrs-9")
		c.mod(&r)
		_, err := p.Create(ctx, testCred(nil), r)
		permanentCode(t, err, apiv1.CodeInvalidArgument)
		var ae *apiv1.Error
		if !errors.As(err, &ae) || ae.Field != c.field {
			t.Fatalf("field: want %s, got %v", c.field, err)
		}
	}
	if m.count("instances.insert") != inserts {
		t.Fatal("invalid requests reached instances.insert")
	}
}

func TestCreateRetriesAndIdempotency(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	m.set(func(m *mockGCP) {
		m.Fail["instances.insert"] = []mockFail{{Status: 503, Reason: "backendError"}, {Status: 403, Reason: "rateLimitExceeded"}}
		m.Lose["instances.insert"] = 1
		m.OpPolls = 3
	})
	inst, err := p.Create(ctx, testCred(nil), linuxRequest(testToken))
	// The lost insert's operation was never waited on: the instance found
	// by name is still provisioning.
	if err != nil || inst.State != cloud.InstancePending {
		t.Fatalf("create: %+v %v", inst, err)
	}
	// 2 injected failures, the lost answer, then alreadyExists → existing.
	if n := m.count("instances.insert"); n != 4 {
		t.Fatalf("inserts: %d", n)
	}
	if len(m.instances()) != 1 {
		t.Fatalf("duplicate instances: %d", len(m.instances()))
	}
	// A later retry with the same token returns the same instance.
	again, err := p.Create(ctx, testCred(nil), linuxRequest(testToken))
	if err != nil || again.ID != inst.ID || len(m.instances()) != 1 {
		t.Fatalf("retry: %+v %v", again, err)
	}
	// An instance with the same name Eridian did not create is not adopted.
	m.set(func(m *mockGCP) {
		m.Insts["us-central1-a/"+inst.ID].Body.Labels = map[string]string{"owner": "someone"}
	})
	_, err = p.Create(ctx, testCred(nil), linuxRequest(testToken))
	permanentCode(t, err, apiv1.CodeFailedPrecondition)
	// The token is cached across calls.
	if m.count("token") != 1 {
		t.Fatalf("tokens minted: %d", m.count("token"))
	}
	// An expired/revoked access token is refreshed once.
	m.set(func(m *mockGCP) { m.Tokens = map[string]bool{} })
	if _, err := p.Get(ctx, testCred(nil), "us-central1-a", inst.ID); err != nil || m.count("token") != 2 {
		t.Fatalf("refresh: %v %d", err, m.count("token"))
	}
}

func TestQuotaAndCapacityErrors(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	// Synchronous quota rejection.
	m.set(func(m *mockGCP) { m.Fail["instances.insert"] = []mockFail{{Status: 403, Reason: "quotaExceeded"}} })
	_, err := p.Create(ctx, testCred(nil), linuxRequest(testToken))
	permanentCode(t, err, apiv1.CodeResourceExhausted)
	if m.count("instances.insert") != 1 {
		t.Fatal("quota errors must not be retried in-call")
	}
	// Quota exceeded reported by the zone operation: the instance is gone.
	m.set(func(m *mockGCP) { m.OpFail["insert"] = []string{"QUOTA_EXCEEDED"} })
	_, err = p.Create(ctx, testCred(nil), linuxRequest(testToken))
	permanentCode(t, err, apiv1.CodeResourceExhausted)
	if !strings.Contains(err.Error(), "Quota 'CPUS' exceeded") {
		t.Fatalf("message: %v", err)
	}
	if got, _ := p.Find(ctx, testCred(nil), "us-central1-a", testToken); got != nil {
		t.Fatalf("failed instance still found: %+v", got)
	}
	// Zone out of capacity: transient for the engine.
	m.set(func(m *mockGCP) { m.OpFail["insert"] = []string{"ZONE_RESOURCE_POOL_EXHAUSTED"} })
	_, err = p.Create(ctx, testCred(nil), linuxRequest(testToken))
	if apiv1.CodeOf(err) != apiv1.CodeUnavailable || cloud.IsPermanent(err) {
		t.Fatalf("capacity: %v", err)
	}
	// After quota is raised the same token creates the instance.
	inst, err := p.Create(ctx, testCred(nil), linuxRequest(testToken))
	if err != nil || inst.State != cloud.InstanceRunning {
		t.Fatalf("after quota: %+v %v", inst, err)
	}
}

func TestFindGetDelete(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	cred := testCred(nil)
	if got, err := p.Find(ctx, cred, "us-central1-a", testToken); err != nil || got != nil {
		t.Fatalf("find before create: %+v %v", got, err)
	}
	inst, err := p.Create(ctx, cred, linuxRequest(testToken))
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.Find(ctx, cred, "us-central1-a", testToken)
	if err != nil || got == nil || got.ID != inst.ID {
		t.Fatalf("find: %+v %v", got, err)
	}
	for status, want := range map[string]cloud.InstanceState{"STAGING": cloud.InstancePending, "RUNNING": cloud.InstanceRunning,
		"REPAIRING": cloud.InstancePending, "STOPPED": cloud.InstanceTerminated, "TERMINATED": cloud.InstanceTerminated,
		"SUSPENDED": cloud.InstanceTerminated} {
		m.setStatus("us-central1-a", inst.ID, status)
		if g, err := p.Get(ctx, cred, "us-central1-a", inst.ID); err != nil || g == nil || g.State != want {
			t.Fatalf("%s: %+v %v", status, g, err)
		}
	}
	m.setStatus("us-central1-a", inst.ID, "STOPPED")
	// A stopped instance is still found (cleanup must delete it).
	if g, _ := p.Find(ctx, cred, "us-central1-a", testToken); g == nil || g.State != cloud.InstanceTerminated {
		t.Fatalf("find stopped: %+v", g)
	}
	// Deletion still running past OpTimeout: retryable.
	slow := New(Options{Endpoint: m.endpoint, Backoff: time.Millisecond, OpPoll: time.Millisecond, OpTimeout: 30 * time.Millisecond, HTTPClient: m.srv.Client()})
	m.set(func(m *mockGCP) { m.OpPolls = 1 << 30 })
	err = slow.Delete(ctx, cred, "us-central1-a", inst.ID)
	if apiv1.CodeOf(err) != apiv1.CodeUnavailable || cloud.IsPermanent(err) {
		t.Fatalf("slow delete: %v", err)
	}
	m.set(func(m *mockGCP) { m.OpPolls = 0 })
	// The engine retries: the next delete waits the (new) operation out.
	m.set(func(m *mockGCP) { m.Insts["us-central1-a/"+inst.ID].Status = "RUNNING" })
	if err := p.Delete(ctx, cred, "us-central1-a", inst.ID); err != nil {
		t.Fatal(err)
	}
	if m.instances()[0].Status != "DELETED" {
		t.Fatalf("not deleted: %+v", m.instances()[0])
	}
	if err := p.Delete(ctx, cred, "us-central1-a", inst.ID); err != nil {
		t.Fatalf("delete again: %v", err)
	}
	if g, err := p.Get(ctx, cred, "us-central1-a", inst.ID); err != nil || g != nil {
		t.Fatalf("get deleted: %+v %v", g, err)
	}
	if g, err := p.Find(ctx, cred, "us-central1-a", testToken); err != nil || g != nil {
		t.Fatalf("find deleted: %+v %v", g, err)
	}
	if err := p.Delete(ctx, cred, "us-central1-a", "Bad_Name"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad id: %v", err)
	}
	// Delete failures that are not transient surface as such.
	m.set(func(m *mockGCP) {
		m.Fail["instances.delete"] = []mockFail{{Status: 403, Reason: "insufficientPermissions"}}
	})
	permanentCode(t, p.Delete(ctx, cred, "us-central1-a", inst.ID), apiv1.CodePermissionDenied)
}

func TestErrorClassification(t *testing.T) {
	cases := []struct {
		err       error
		code      apiv1.Code
		permanent bool
	}{
		{&apiError{Service: "compute", Status: 403, Reason: "quotaExceeded"}, apiv1.CodeResourceExhausted, true},
		{&apiError{Service: "compute", Status: 403, Reason: "QUOTA_EXCEEDED"}, apiv1.CodeResourceExhausted, true},
		{&apiError{Service: "compute", Status: 429, Reason: "quotaExceeded"}, apiv1.CodeResourceExhausted, true},
		{&apiError{Service: "compute", Status: 403, Reason: "rateLimitExceeded"}, apiv1.CodeUnavailable, false},
		{&apiError{Service: "compute", Status: 429, Reason: "RATE_LIMIT_EXCEEDED"}, apiv1.CodeUnavailable, false},
		{&apiError{Service: "compute", Status: 503}, apiv1.CodeUnavailable, false},
		{&apiError{Service: "compute", Reason: "ZONE_RESOURCE_POOL_EXHAUSTED"}, apiv1.CodeUnavailable, false},
		{&apiError{Service: "compute", Status: 403, Reason: "insufficientPermissions"}, apiv1.CodePermissionDenied, true},
		{&apiError{Service: "compute", Status: 403, Reason: "SERVICE_DISABLED"}, apiv1.CodePermissionDenied, true},
		{&apiError{Service: "compute", Status: 401, Reason: "authError"}, apiv1.CodePermissionDenied, true},
		{&apiError{Service: "oauth2", Status: 400, Reason: "invalid_grant"}, apiv1.CodePermissionDenied, true},
		{&apiError{Service: "compute", Status: 404, Reason: "notFound"}, apiv1.CodeInvalidArgument, true},
		{&apiError{Service: "compute", Status: 400, Reason: "invalid"}, apiv1.CodeInvalidArgument, true},
		{&apiError{Service: "compute", Status: 412, Reason: "conditionNotMet"}, apiv1.CodeUnavailable, false},
		{context.DeadlineExceeded, apiv1.CodeDeadlineExceeded, false},
		{errors.New("dial tcp: connection refused"), apiv1.CodeUnavailable, false},
	}
	for _, c := range cases {
		got := classify(c.err)
		if apiv1.CodeOf(got) != c.code || cloud.IsPermanent(got) != c.permanent {
			t.Errorf("%v: got %v (permanent=%v), want %s permanent=%v", c.err, got, cloud.IsPermanent(got), c.code, c.permanent)
		}
	}
	if !errors.Is(classify(context.Canceled), context.Canceled) {
		t.Error("cancel must stay a cancel")
	}
}

func TestNamesAndLabels(t *testing.T) {
	for in, want := range map[string]string{
		"cprv_0123456789abcdefghjkmnpqrs-1":    "cprv-0123456789abcdefghjkmnpqrs-1",
		"cprv_0123456789abcdefghjkmnpqrs-2-g3": "cprv-0123456789abcdefghjkmnpqrs-2-g3",
		"1-abc":                                "m-1-abc",
	} {
		if got := instanceName(in); got != want {
			t.Errorf("instanceName(%q) = %q, want %q", in, got, want)
		}
	}
	long := instanceName(strings.Repeat("x", 80))
	if len(long) > 63 || !nameRe.MatchString(long) || long == instanceName(strings.Repeat("x", 81)) {
		t.Errorf("long name %q", long)
	}
	if instanceName("___") != "" {
		t.Error("empty name")
	}
	if got := labelValue("Use Cloud/1"); got != "use_cloud_1" {
		t.Errorf("label value %q", got)
	}
	if got := labelKey("1abc"); got != "m-1abc" {
		t.Errorf("label key %q", got)
	}
	if len(labelValue(strings.Repeat("a", 100))) != 63 {
		t.Error("label length")
	}
}

func TestStartupScriptsRejectBadBootstrap(t *testing.T) {
	b := linuxRequest(testToken).Bootstrap
	b.CallbackURL = "http://insecure.example"
	if _, err := linuxStartup(b); !cloud.IsPermanent(err) {
		t.Fatalf("linux: %v", err)
	}
	if _, err := windowsStartup(b); !cloud.IsPermanent(err) {
		t.Fatalf("windows: %v", err)
	}
}

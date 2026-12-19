package aws

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/cloud"
)

const testInvite = "mrdn1.c2VjcmV0LWludml0ZS10b2tlbg.0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testCred(extra string) cloud.Credential {
	return cloud.Credential{Ref: "aws-test", Data: []byte(`{"access_key_id":"` + mockAccessKey + `","secret_access_key":"` + mockSecret + `"` + extra + `}`)}
}

func linuxRequest(token string) cloud.CreateRequest {
	return cloud.CreateRequest{Token: token, Name: "use-cloud-01", Region: "us-east-1", Image: amiUbuntu,
		Size: "t3.medium@us-east-1", Network: subnetUSE, DiskGiB: 32,
		Tags:      map[string]string{"meridian-provision": "cprv_test", "meridian-server": "use-cloud-01", "meridian-account": "cacct_test"},
		Bootstrap: cloud.Bootstrap{CallbackURL: "https://ctl.example.internal:7404", Token: testInvite, NodeName: "use-cloud-01", Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}}}
}

// AWS SigV4 test suite "get-vanilla".
func TestSigV4Vector(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://example.amazonaws.com/", nil)
	now, _ := time.Parse(amzDate, "20150830T123600Z")
	sign(req, nil, keys{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}, "us-east-1", "service", now)
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("authorization:\n got %s\nwant %s", got, want)
	}
}

func TestValidate(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	ctx := context.Background()
	acc, err := p.Validate(ctx, testCred(`,"regions":["us-east-1"]`))
	if err != nil || acc.ProviderAccount != mockAccount || len(acc.Missing) != 0 {
		t.Fatalf("validate: %+v %v", acc, err)
	}
	if len(m.instances()) != 0 {
		t.Fatal("validate launched an instance")
	}
	m.set(func(m *mockAWS) {
		m.denied["RunInstances"], m.denied["TerminateInstances"], m.denied["GetProducts"] = true, true, true
	})
	acc, err = p.Validate(ctx, testCred(""))
	if err != nil || !slices.Equal(acc.Missing, []string{"ec2:RunInstances", "ec2:TerminateInstances", "pricing:GetProducts"}) {
		t.Fatalf("missing: %+v %v", acc, err)
	}
	bad := cloud.Credential{Ref: "aws-bad", Data: []byte(`{"access_key_id":"` + mockAccessKey + `","secret_access_key":"wrong-secret-wrong-secret"}`)}
	_, err = p.Validate(ctx, bad)
	if !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodePermissionDenied || strings.Contains(err.Error(), "wrong-secret") {
		t.Fatalf("bad secret: %v", err)
	}
	for _, data := range []string{`not json`, `{"access_key_id":"x","secret_access_key":"y"}`, `{"access_key_id":"` + mockAccessKey + `","secret_access_key":"` + mockSecret + `","regions":["Moon"]}`} {
		_, err := p.Validate(ctx, cloud.Credential{Ref: "aws-x", Data: []byte(data)})
		if !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || strings.Contains(err.Error(), mockSecret) {
			t.Fatalf("credential %q: %v", data, err)
		}
	}
}

func TestCatalog(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	ctx := context.Background()
	cred := testCred(`,"regions":["us-east-1","eu-central-1"],"instance_types":["t3.medium","t4g.medium","m7i.large","z9.nope"]`)
	c, err := p.Catalog(ctx, cred)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Regions) != 2 || c.Regions[0].ID != "eu-central-1" || c.Regions[1].Name != "US East (N. Virginia)" {
		t.Fatalf("regions: %+v", c.Regions)
	}
	imgs := map[string]apiv1.CloudOption{}
	for _, im := range c.Images {
		imgs[im.ID] = im
	}
	if _, old := imgs[amiOld]; old || len(imgs) != 5 {
		t.Fatalf("images: %+v", c.Images)
	}
	if u := imgs[amiUbuntu]; u.OS != "linux" || u.Arch != "amd64" || !slices.Equal(u.Regions, []string{"us-east-1"}) || !strings.HasPrefix(u.Name, "Ubuntu 24.04 LTS · amd64") {
		t.Fatalf("ubuntu: %+v", u)
	}
	if w := imgs[amiWindows]; w.OS != "windows" || w.Arch != "amd64" {
		t.Fatalf("windows: %+v", w)
	}
	if a := imgs[amiArm]; a.Arch != "arm64" {
		t.Fatalf("arm: %+v", a)
	}
	if s := imgs[amiSelf]; s.OS != "linux" || !strings.Contains(s.Name, "meridian-node-1.2.0") {
		t.Fatalf("own image: %+v", s)
	}
	sizes := map[string]apiv1.CloudSize{}
	for _, s := range c.Sizes {
		sizes[s.ID] = s
	}
	want := map[string]int64{
		"t3.medium@us-east-1":            30_368_000, // $0.0416/h × 730
		"t3.medium@us-east-1.windows":    43_800_000,
		"t4g.medium@us-east-1":           24_528_000,
		"m7i.large@us-east-1":            73_584_000,
		"m7i.large@us-east-1.windows":    140_744_000,
		"t3.medium@eu-central-1":         35_040_000,
		"t3.medium@eu-central-1.windows": 48_472_000,
		"m7i.large@eu-central-1":         84_607_000,
	}
	if len(sizes) != len(want) {
		t.Fatalf("sizes: %+v", c.Sizes)
	}
	for id, micros := range want {
		if s := sizes[id]; s.MonthlyUSDMicros != micros || len(s.Regions) != 1 {
			t.Fatalf("size %s: %+v, want %d", id, s, micros)
		}
	}
	if s := sizes["t4g.medium@us-east-1"]; s.Arch != "arm64" || s.OS != "linux" || s.VCPU != 2 || s.MemoryMiB != 4096 || s.Name != "t4g.medium · 2 vCPU · 4 GiB" {
		t.Fatalf("t4g: %+v", s)
	}
	if s := sizes["t3.medium@us-east-1.windows"]; s.OS != "windows" || !strings.HasSuffix(s.Name, "Windows") {
		t.Fatalf("windows size: %+v", s)
	}
	if len(c.Networks) != 4 || c.Networks[0].Regions[0] == "" || !strings.Contains(c.Networks[0].Name+c.Networks[1].Name+c.Networks[2].Name+c.Networks[3].Name, "edge-a ("+subnetUSE+")") {
		t.Fatalf("networks: %+v", c.Networks)
	}
	// gp3: the higher of $0.08 and $0.0952 per GiB-month.
	if c.Disk.Type != "gp3" || c.Disk.MonthlyUSDMicrosPerGiB != 95_200 || c.Disk.MinGiB != 16 {
		t.Fatalf("disk: %+v", c.Disk)
	}
	if m.sigErrors != 0 {
		t.Fatalf("%d requests failed signature checks", m.sigErrors)
	}
	// Cached: a second read makes no calls.
	before := m.count("DescribeImages") + m.count("GetProducts")
	if _, err := p.Catalog(ctx, cred); err != nil || m.count("DescribeImages")+m.count("GetProducts") != before {
		t.Fatalf("catalog not cached: %v", err)
	}
	// Every enabled region when the credential lists none; a region the
	// account has not enabled is refused.
	c, err = m.provider().Catalog(ctx, testCred(""))
	if err != nil || len(c.Regions) != 3 {
		t.Fatalf("all regions: %+v %v", c.Regions, err)
	}
	_, err = m.provider().Catalog(ctx, testCred(`,"regions":["ap-south-2"]`))
	if !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("disabled region: %v", err)
	}
	m.set(func(m *mockAWS) { m.denied["GetProducts"] = true })
	_, err = m.provider().Catalog(ctx, cred)
	if !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("pricing denied: %v", err)
	}
}

func TestCreateRequestShape(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	ctx := context.Background()
	req := linuxRequest("cprv_test-1")
	inst, err := p.Create(ctx, testCred(""), req)
	if err != nil || inst.State != cloud.InstancePending || inst.ID == "" || inst.Address == "" {
		t.Fatalf("create: %+v %v", inst, err)
	}
	got := m.instances()
	if len(got) != 1 {
		t.Fatalf("instances: %d", len(got))
	}
	f := got[0].Params
	for k, v := range map[string]string{
		"ClientToken": "cprv_test-1", "ImageId": amiUbuntu, "InstanceType": "t3.medium", "SubnetId": subnetUSE,
		"MinCount": "1", "MaxCount": "1", "BlockDeviceMapping.1.DeviceName": "/dev/sda1",
		"BlockDeviceMapping.1.Ebs.VolumeSize": "32", "BlockDeviceMapping.1.Ebs.VolumeType": "gp3",
		"BlockDeviceMapping.1.Ebs.DeleteOnTermination": "true", "BlockDeviceMapping.1.Ebs.Encrypted": "true",
		"MetadataOptions.HttpTokens": "required", "TagSpecification.1.ResourceType": "instance",
		"TagSpecification.2.ResourceType": "volume",
	} {
		if f.Get(k) != v {
			t.Fatalf("%s = %q, want %q", k, f.Get(k), v)
		}
	}
	tags := map[string]string{}
	for i := 1; f.Get("TagSpecification.1.Tag."+strconv.Itoa(i)+".Key") != ""; i++ {
		tags[f.Get("TagSpecification.1.Tag."+strconv.Itoa(i)+".Key")] = f.Get("TagSpecification.1.Tag." + strconv.Itoa(i) + ".Value")
	}
	if tags["Name"] != "use-cloud-01" || tags["meridian-provision"] != "cprv_test" || tags["meridian-token"] != "cprv_test-1" || len(tags) != 5 {
		t.Fatalf("tags: %+v", tags)
	}
	for k, vs := range f {
		if k != "UserData" && strings.Contains(strings.Join(vs, " "), "mrdn1.") {
			t.Fatalf("invitation token outside user data in %s", k)
		}
	}
	ud := got[0].UserData
	if !strings.HasPrefix(ud, "#!/bin/sh\n") || strings.Count(ud, testInvite) != 1 || !strings.Contains(ud, "url='https://ctl.example.internal:7404'") || !strings.Contains(ud, "roles='agent,edge'") {
		t.Fatalf("user data:\n%s", ud)
	}

	// Windows: license-included size, PowerShell user data, 30 GiB root.
	w := linuxRequest("cprv_test-2")
	w.Image, w.Size, w.DiskGiB = amiWindows, "t3.medium@us-east-1.windows", 40
	if _, err := p.Create(ctx, testCred(""), w); err != nil {
		t.Fatal(err)
	}
	if ud := m.instances()[1].UserData; !strings.HasPrefix(ud, "<powershell>\n") || strings.Count(ud, testInvite) != 1 {
		t.Fatalf("windows user data:\n%s", ud)
	}

	bad := map[string]func(r *cloud.CreateRequest){
		"linux size, windows image": func(r *cloud.CreateRequest) { r.Image = amiWindows; r.DiskGiB = 40 },
		"disk below image root": func(r *cloud.CreateRequest) {
			r.Image, r.Size, r.DiskGiB = amiWindows, "t3.medium@us-east-1.windows", 20
		},
		"size of another region": func(r *cloud.CreateRequest) { r.Size = "t3.medium@eu-central-1" },
		"not a subnet":           func(r *cloud.CreateRequest) { r.Network = "edge-net" },
		"unknown image":          func(r *cloud.CreateRequest) { r.Image = "ami-0fff00000000000f1" },
		"no callback url":        func(r *cloud.CreateRequest) { r.Bootstrap.CallbackURL = "" },
	}
	for name, mut := range bad {
		r := linuxRequest("cprv_bad-" + strings.ReplaceAll(name, " ", "-")[:8])
		mut(&r)
		if _, err := p.Create(ctx, testCred(""), r); !cloud.IsPermanent(err) {
			t.Fatalf("%s: want permanent error, got %v", name, err)
		}
	}
	if len(m.instances()) != 2 {
		t.Fatalf("invalid requests launched instances: %d", len(m.instances()))
	}
}

func TestCreateRetriesAndIdempotency(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	ctx := context.Background()
	// Throttled twice, then the response is lost after launching: the
	// retries reuse the ClientToken, so exactly one instance exists.
	m.set(func(m *mockAWS) {
		m.fail["RunInstances"] = []mockFail{{503, "RequestLimitExceeded"}, {500, "InternalError"}}
		m.lose["RunInstances"] = 1
	})
	inst, err := p.Create(ctx, testCred(""), linuxRequest("cprv_retry-1"))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(m.instances()); n != 1 || m.count("RunInstances") != 4 || m.instances()[0].ID != inst.ID {
		t.Fatalf("instances %d, RunInstances calls %d", n, m.count("RunInstances"))
	}
	// The engine retrying the same token gets the same instance.
	again, err := p.Create(ctx, testCred(""), linuxRequest("cprv_retry-1"))
	if err != nil || again.ID != inst.ID || len(m.instances()) != 1 {
		t.Fatalf("idempotent create: %+v %v", again, err)
	}
	// A retry with a new bootstrap (new invitation) keeps the instance
	// the token already launched instead of failing or launching another.
	r := linuxRequest("cprv_retry-1")
	r.Bootstrap.Token = strings.Replace(testInvite, "c2Vj", "b3Ro", 1)
	if again, err = p.Create(ctx, testCred(""), r); err != nil || again.ID != inst.ID || len(m.instances()) != 1 {
		t.Fatalf("mismatched retry: %+v %v", again, err)
	}
	// Throttling past the attempt budget is transient for the engine.
	m.set(func(m *mockAWS) {
		m.fail["RunInstances"] = []mockFail{{503, "RequestLimitExceeded"}, {503, "RequestLimitExceeded"}, {503, "RequestLimitExceeded"}, {503, "RequestLimitExceeded"}}
	})
	if _, err = p.Create(ctx, testCred(""), linuxRequest("cprv_retry-2")); err == nil || cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Fatalf("throttled: %v", err)
	}
	// Quota errors are permanent and not retried.
	calls := m.count("RunInstances")
	m.set(func(m *mockAWS) { m.fail["RunInstances"] = []mockFail{{400, "VcpuLimitExceeded"}} })
	if _, err = p.Create(ctx, testCred(""), linuxRequest("cprv_retry-3")); !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodeResourceExhausted || m.count("RunInstances") != calls+1 {
		t.Fatalf("quota: %v (%d calls)", err, m.count("RunInstances")-calls)
	}
	if len(m.instances()) != 1 {
		t.Fatalf("failed creates launched instances: %d", len(m.instances()))
	}
}

func TestFindGetDelete(t *testing.T) {
	m := newMock(t)
	now := time.Now()
	p := New(Options{Endpoint: m.endpoint, Backoff: time.Millisecond, HTTPClient: m.srv.Client(), Now: func() time.Time { return now }})
	ctx := context.Background()
	cred := testCred("")
	if inst, err := p.Find(ctx, cred, "us-east-1", "cprv_find-1"); err != nil || inst != nil {
		t.Fatalf("find before create: %+v %v", inst, err)
	}
	inst, err := p.Create(ctx, cred, linuxRequest("cprv_find-1"))
	if err != nil {
		t.Fatal(err)
	}
	found, err := p.Find(ctx, cred, "us-east-1", "cprv_find-1")
	if err != nil || found == nil || found.ID != inst.ID {
		t.Fatalf("find: %+v %v", found, err)
	}
	if found, _ := p.Find(ctx, cred, "eu-central-1", "cprv_find-1"); found != nil {
		t.Fatal("found in another region")
	}
	// EC2 is eventually consistent: a just-launched instance missing
	// from DescribeInstances is still pending, not gone.
	m.set(func(m *mockAWS) { m.hide = 1 })
	if got, err := p.Get(ctx, cred, "us-east-1", inst.ID); err != nil || got == nil || got.State != cloud.InstancePending {
		t.Fatalf("get while invisible: %+v %v", got, err)
	}
	m.setState(inst.ID, "running")
	if got, err := p.Get(ctx, cred, "us-east-1", inst.ID); err != nil || got.State != cloud.InstanceRunning {
		t.Fatalf("get running: %+v %v", got, err)
	}
	m.set(func(m *mockAWS) {
		m.insts[inst.ID].State, m.insts[inst.ID].Reason = "terminated", "Server.InsufficientInstanceCapacity"
	})
	if got, _ := p.Get(ctx, cred, "us-east-1", inst.ID); got.State != cloud.InstanceFailed {
		t.Fatalf("capacity failure: %+v", got)
	}
	m.set(func(m *mockAWS) { m.insts[inst.ID].State, m.insts[inst.ID].Reason = "running", "" })
	// Cleanup: throttled once, retried, terminated; deleting again or an
	// unknown instance succeeds.
	m.set(func(m *mockAWS) { m.fail["TerminateInstances"] = []mockFail{{503, "RequestLimitExceeded"}} })
	if err := p.Delete(ctx, cred, "us-east-1", inst.ID); err != nil {
		t.Fatal(err)
	}
	if m.instances()[0].State != "terminated" || m.count("TerminateInstances") != 2 {
		t.Fatalf("delete: state %s, calls %d", m.instances()[0].State, m.count("TerminateInstances"))
	}
	if err := p.Delete(ctx, cred, "us-east-1", inst.ID); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, cred, "us-east-1", "i-0123456789abcdef0"); err != nil {
		t.Fatalf("delete unknown: %v", err)
	}
	if got, _ := p.Find(ctx, cred, "us-east-1", "cprv_find-1"); got != nil {
		t.Fatalf("terminated instance still found: %+v", got)
	}
	if got, _ := p.Get(ctx, cred, "us-east-1", inst.ID); got == nil || got.State != cloud.InstanceTerminated {
		t.Fatalf("get terminated: %+v", got)
	}
	// Long after launch, an instance DescribeInstances does not know is gone.
	now = now.Add(time.Hour)
	if got, err := p.Get(ctx, cred, "us-east-1", "i-0123456789abcdef0"); err != nil || got != nil {
		t.Fatalf("get unknown: %+v %v", got, err)
	}
	if err := p.Delete(ctx, cred, "us-east-1", "not-an-id"); !cloud.IsPermanent(err) {
		t.Fatalf("bad id: %v", err)
	}
}

func TestErrorClassification(t *testing.T) {
	cases := []struct {
		err       error
		code      apiv1.Code
		permanent bool
	}{
		{&apiError{Service: "ec2", Status: 401, Code: "AuthFailure", Message: "secret string to sign"}, apiv1.CodePermissionDenied, true},
		{&apiError{Service: "ec2", Status: 400, Code: "InstanceLimitExceeded"}, apiv1.CodeResourceExhausted, true},
		{&apiError{Service: "ec2", Status: 400, Code: "InvalidAMIID.NotFound"}, apiv1.CodeInvalidArgument, true},
		{&apiError{Service: "ec2", Status: 503, Code: "RequestLimitExceeded"}, apiv1.CodeUnavailable, false},
		{&apiError{Service: "ec2", Status: 500, Code: "InsufficientInstanceCapacity"}, apiv1.CodeUnavailable, false},
		{&apiError{Service: "ec2", Status: 400, Code: "SomethingNew"}, apiv1.CodeUnavailable, false},
		{context.DeadlineExceeded, apiv1.CodeDeadlineExceeded, false},
	}
	for _, c := range cases {
		err := classify(c.err)
		if apiv1.CodeOf(err) != c.code || cloud.IsPermanent(err) != c.permanent || strings.Contains(err.Error(), "string to sign") {
			t.Fatalf("%v: got %v (permanent %v)", c.err, err, cloud.IsPermanent(err))
		}
	}
	if v, ok := usdMicros("0.0416000000", 730); !ok || v != 30_368_000 {
		t.Fatalf("usdMicros: %d", v)
	}
	if v, _ := usdMicros("0.0000001", 1); v != 1 {
		t.Fatalf("round up: %d", v)
	}
	if _, ok := parseSize("t3.medium"); ok {
		t.Fatal("size without region parsed")
	}
	if s, ok := parseSize("m7i.large@eu-central-1.windows"); !ok || s.Type != "m7i.large" || s.Region != "eu-central-1" || s.OS != "windows" || s.id() != "m7i.large@eu-central-1.windows" {
		t.Fatalf("parseSize: %+v", s)
	}
}

package aws

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
)

// testEgress is the controller egress address of the tests.
const testEgress = cloudtest.Egress

func testCred(extra string) cloud.Credential {
	return cloud.Credential{Ref: "aws-test", Data: []byte(`{"access_key_id":"` + mockAccessKey + `","secret_access_key":"` + mockSecret + `"` + extra + `}`)}
}

func linuxRequest(token string) cloud.CreateRequest {
	return cloud.CreateRequest{Token: token, Name: "use-cloud-01", Region: "us-east-1", Image: amiUbuntu,
		Size: "t3.medium@us-east-1", Network: subnetUSE, DiskGiB: 32,
		Tags:      map[string]string{"eridian-provision": "cprv_test", "eridian-server": "use-cloud-01", "eridian-account": "cacct_test"},
		Bootstrap: cloudtest.Bootstrap("use-cloud-01", apiv1.RoleAgent, apiv1.RoleEdge), Control: cloudtest.Control}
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

// TestValidate: the account reached, missing permissions, bad keys.
func TestValidate(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	ctx := context.Background()
	acc, err := p.Validate(ctx, testCred(`,"regions":["us-east-1"]`))
	if err != nil || acc.ProviderAccount != mockAccount || len(acc.Missing) != 0 || len(acc.Unverified) != 0 {
		t.Fatalf("validate: %+v %v", acc, err)
	}
	if len(m.instances()) != 0 || m.group(vpcUSE, "eridian-access-check") != nil {
		t.Fatal("validate created something")
	}
	// Clear denials are missing; with RunInstances denied the tag
	// permission cannot be told apart and is unverified, not passed.
	m.set(func(m *mockAWS) {
		m.Denied["RunInstances"], m.Denied["TerminateInstances"], m.Denied["GetProducts"] = true, true, true
	})
	acc, err = p.Validate(ctx, testCred(""))
	if err != nil || !slices.Equal(acc.Missing, []string{"ec2:RunInstances", "ec2:TerminateInstances", "pricing:GetProducts"}) ||
		!slices.Equal(acc.Unverified, []string{"ec2:CreateTags"}) {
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

func TestValidateProbeShapes(t *testing.T) {
	ctx := context.Background()
	// The RunInstances probe uses the first real subnet, its VPC's default
	// security group, tags and a gp3 encrypted disk of the SSM Ubuntu
	// image; CreateSecurityGroup the subnet's VPC.
	m := newMock(t)
	if _, err := m.provider().Validate(ctx, testCred("")); err != nil {
		t.Fatal(err)
	}
	defaultSG := m.group(vpcUSE, "default").ID
	var run, sg url.Values
	var dry []url.Values
	m.set(func(m *mockAWS) { dry = slices.Clone(m.DryRuns) })
	for _, f := range dry {
		switch f.Get("Action") {
		case "RunInstances":
			if run == nil {
				run = f
			}
		case "CreateSecurityGroup":
			sg = f
		}
	}
	for k, v := range map[string]string{"ImageId": amiUbuntu, "NetworkInterface.1.SubnetId": subnetUSE, "NetworkInterface.1.SecurityGroupId.1": defaultSG,
		"BlockDeviceMapping.1.DeviceName": "/dev/sda1", "BlockDeviceMapping.1.Ebs.VolumeType": "gp3", "BlockDeviceMapping.1.Ebs.Encrypted": "true",
		"TagSpecification.1.ResourceType": "instance", "TagSpecification.2.ResourceType": "volume"} {
		if run.Get(k) != v {
			t.Fatalf("RunInstances probe %s = %q, want %q", k, run.Get(k), v)
		}
	}
	if sg.Get("VpcId") != vpcUSE {
		t.Fatalf("CreateSecurityGroup probe: %v", sg)
	}
	// CreateTags allowed only with ec2:CreateAction=RunInstances: tag-on-
	// create works, so nothing is flagged.
	m.set(func(m *mockAWS) { m.TagsOnlyOnRun = true })
	if acc, err := m.provider().Validate(ctx, testCred("")); err != nil || len(acc.Missing) != 0 || len(acc.Unverified) != 0 {
		t.Fatalf("tag on create: %+v %v", acc, err)
	}
	// Tags refused while launching is allowed: CreateTags missing only.
	m.set(func(m *mockAWS) { m.Denied["CreateTags"] = true })
	if acc, err := m.provider().Validate(ctx, testCred("")); err != nil || !slices.Equal(acc.Missing, []string{"ec2:CreateTags"}) || len(acc.Unverified) != 0 {
		t.Fatalf("tags denied: %+v %v", acc, err)
	}
	m.set(func(m *mockAWS) { m.Denied["CreateTags"] = false })
	// Inconclusive answers are unverified, never passed.
	m.set(func(m *mockAWS) {
		m.DryAnswer["TerminateInstances"] = "InvalidInstanceID.NotFound"
		m.DryAnswer["DescribeRouteTables"] = "RequestLimitExceeded"
	})
	acc, err := m.provider().Validate(ctx, testCred(""))
	if err != nil || len(acc.Missing) != 0 || !slices.Equal(acc.Unverified, []string{"ec2:DescribeRouteTables", "ec2:TerminateInstances"}) {
		t.Fatalf("inconclusive: %+v %v", acc, err)
	}
	// An account without a default VPC (no subnet in the home region):
	// RunInstances and CreateSecurityGroup answer VPCIdNotSpecified,
	// Authorize an unknown group: unverified, not missing, not passed.
	m2 := newMock(t)
	acc, err = m2.provider().Validate(ctx, testCred(`,"regions":["us-west-2"]`))
	if err != nil || len(acc.Missing) != 0 ||
		!slices.Equal(acc.Unverified, []string{"ec2:CreateSecurityGroup", "ec2:AuthorizeSecurityGroupIngress", "ec2:RevokeSecurityGroupIngress", "ec2:RunInstances", "ec2:CreateTags"}) {
		t.Fatalf("no default VPC: %+v %v", acc, err)
	}
	// SSM denied: missing, and the RunInstances probe still finds a real
	// image through DescribeImages.
	m3 := newMock(t)
	m3.set(func(m *mockAWS) { m.Denied["GetParameters"] = true })
	acc, err = m3.provider().Validate(ctx, testCred(""))
	if err != nil || !slices.Equal(acc.Missing, []string{"ssm:GetParameters"}) || len(acc.Unverified) != 0 {
		t.Fatalf("ssm denied: %+v %v", acc, err)
	}
}

// TestRegionPatternMatchesConsole: the console's AWS region check is the
// adapter's RegionPattern.
func TestRegionPatternMatchesConsole(t *testing.T) {
	b, err := os.ReadFile("../../../web/src/cloud/credentials.ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "/"+RegionPattern+"/") {
		t.Fatalf("web/src/cloud/credentials.ts does not use the AWS region pattern /%s/", RegionPattern)
	}
}

func groupIDs(f map[string][]string) []string {
	var out []string
	for i := 1; ; i++ {
		v := f["NetworkInterface.1.SecurityGroupId."+strconv.Itoa(i)]
		if len(v) == 0 {
			return out
		}
		out = append(out, v[0])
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
		"ClientToken": "cprv_test-1", "ImageId": amiUbuntu, "InstanceType": "t3.medium", "NetworkInterface.1.SubnetId": subnetUSE,
		"NetworkInterface.1.DeviceIndex": "0", "NetworkInterface.1.AssociatePublicIpAddress": "true",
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
	// Managed groups of the roles (agent 7401, edge 7403), created in the
	// subnet's VPC, tagged, and passed to RunInstances.
	agent, edge := m.group(vpcUSE, "eridian-nodes-agent"), m.group(vpcUSE, "eridian-nodes-edge")
	if agent == nil || edge == nil || m.group(vpcUSE, "eridian-nodes-lookup") != nil {
		t.Fatal("managed security groups not created per role")
	}
	if !slices.Equal(agent.Ports, []int{7401}) || !slices.Equal(edge.Ports, []int{7403}) || agent.Tags["eridian-managed"] != "security-group" || edge.Tags["eridian-role"] != "edge" {
		t.Fatalf("groups: %+v %+v", agent, edge)
	}
	// Card PD2: the controller access group opens SSH and the control
	// listener to the egress address only.
	ctl := m.group(vpcUSE, ControlGroup)
	if ctl == nil || len(ctl.Ports) != 0 || !slices.Equal(ctl.Rules[22], []string{testEgress}) || !slices.Equal(ctl.Rules[7405], []string{testEgress}) || len(ctl.Rules[5986]) != 0 {
		t.Fatalf("control group: %+v", ctl)
	}
	if ids := groupIDs(f); !slices.Equal(ids, []string{agent.ID, edge.ID, ctl.ID}) {
		t.Fatalf("security groups %v, want %s %s", ids, agent.ID, edge.ID)
	}
	tags := map[string]string{}
	for i := 1; f.Get("TagSpecification.1.Tag."+strconv.Itoa(i)+".Key") != ""; i++ {
		tags[f.Get("TagSpecification.1.Tag."+strconv.Itoa(i)+".Key")] = f.Get("TagSpecification.1.Tag." + strconv.Itoa(i) + ".Value")
	}
	if tags["Name"] != "use-cloud-01" || tags["eridian-provision"] != "cprv_test" || tags["eridian-token"] != "cprv_test-1" || len(tags) != 5 {
		t.Fatalf("tags: %+v", tags)
	}
	for k, vs := range f {
		if k != "UserData" && (strings.Contains(strings.Join(vs, " "), "PRIVATE KEY") || strings.Contains(strings.Join(vs, " "), cloudtest.Password)) {
			t.Fatalf("invitation token outside user data in %s", k)
		}
	}
	ud := got[0].UserData
	if !strings.HasPrefix(ud, "#!/bin/sh\n") || !strings.Contains(ud, `from="`+testEgress+`"`) || strings.Contains(ud, "https://") ||
		strings.Contains(ud, "erdn1.") || !strings.Contains(ud, req.Bootstrap.SSHAuthorizedKey) {
		t.Fatalf("user data:\n%s", ud)
	}

	// Windows: license-included size, PowerShell user data, 30 GiB root,
	// private NAT subnet (no public address), lookup role: the existing
	// groups are reused, only the lookup group is new.
	creates := m.count("CreateSecurityGroup")
	w := linuxRequest("cprv_test-2")
	w.Image, w.Size, w.DiskGiB, w.Network = amiWindows, "t3.medium@us-east-1.windows", 40, subnetNAT
	w.Bootstrap.Roles = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleLookup}
	if _, err := p.Create(ctx, testCred(""), w); err != nil {
		t.Fatal(err)
	}
	wi := m.instances()[1]
	if ud := wi.UserData; !strings.HasPrefix(ud, "<powershell>\n") || strings.Count(ud, cloudtest.Password) != 1 || !strings.Contains(ud, "-LocalPort 5986") {
		t.Fatalf("windows user data:\n%s", ud)
	}
	lookup := m.group(vpcUSE, "eridian-nodes-lookup")
	if lookup == nil || m.count("CreateSecurityGroup") != creates+1 || !slices.Equal(groupIDs(wi.Params), []string{agent.ID, lookup.ID, ctl.ID}) ||
		!slices.Equal(m.group(vpcUSE, ControlGroup).Rules[5986], []string{testEgress}) ||
		wi.Params.Get("NetworkInterface.1.AssociatePublicIpAddress") != "false" {
		t.Fatalf("reuse / private subnet: %v %v", groupIDs(wi.Params), wi.Params.Get("NetworkInterface.1.AssociatePublicIpAddress"))
	}

	bad := map[string]func(r *cloud.CreateRequest){
		"linux size, windows image": func(r *cloud.CreateRequest) { r.Image = amiWindows; r.DiskGiB = 40 },
		"disk below image root": func(r *cloud.CreateRequest) {
			r.Image, r.Size, r.DiskGiB = amiWindows, "t3.medium@us-east-1.windows", 20
		},
		"size of another region":   func(r *cloud.CreateRequest) { r.Size = "t3.medium@eu-central-1" },
		"not a subnet":             func(r *cloud.CreateRequest) { r.Network = "edge-net" },
		"unknown subnet":           func(r *cloud.CreateRequest) { r.Network = "subnet-0fff0000ff" },
		"unknown image":            func(r *cloud.CreateRequest) { r.Image = "ami-0fff00000000000f1" },
		"no egress address":        func(r *cloud.CreateRequest) { r.Control.Sources, r.Bootstrap.Sources = nil, nil },
		"marketplace unsubscribed": func(r *cloud.CreateRequest) { r.Image = amiMarket },
	}
	for name, mut := range bad {
		r := linuxRequest("cprv_bad-" + strings.ReplaceAll(name, " ", "-")[:8])
		mut(&r)
		_, err := p.Create(ctx, testCred(""), r)
		if !cloud.IsPermanent(err) {
			t.Fatalf("%s: want permanent error, got %v", name, err)
		}
		if name == "marketplace unsubscribed" && (apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || !strings.Contains(err.Error(), "AWS Marketplace") || !strings.Contains(err.Error(), "subscribe")) {
			t.Fatalf("marketplace: %v", err)
		}
	}
	if len(m.instances()) != 2 {
		t.Fatalf("invalid requests launched instances: %d", len(m.instances()))
	}
}

func TestSecurityGroupsIdempotent(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	// An operator narrowed the agent group's source: its rule stays (any
	// rule for the port counts); a pre-existing edge group without the
	// port gets it.
	m.set(func(m *mockAWS) {
		m.addGroup("us-east-1", vpcUSE, "eridian-nodes-agent", []int{7401})
		m.addGroup("us-east-1", vpcUSE, "eridian-nodes-edge", nil)
	})
	p := m.provider()
	if _, err := p.Create(ctx, testCred(""), linuxRequest("cprv_sg-1")); err != nil {
		t.Fatal(err)
	}
	// The role groups need one rule (edge); the new control group two.
	if m.count("CreateSecurityGroup") != 1 || m.count("AuthorizeSecurityGroupIngress") != 3 || !slices.Equal(m.group(vpcUSE, "eridian-nodes-edge").Ports, []int{7403}) {
		t.Fatalf("reuse: creates %d, authorizes %d", m.count("CreateSecurityGroup"), m.count("AuthorizeSecurityGroupIngress"))
	}
	// A concurrent launch created the group between describe and create:
	// InvalidGroup.Duplicate, then the existing group is used.
	m2 := newMock(t)
	var lookupID string
	m2.set(func(m *mockAWS) {
		lookupID = m.addGroup("us-east-1", vpcUSE, "eridian-nodes-lookup", []int{7402}).ID
		m.HideSG = 1
	})
	r := linuxRequest("cprv_sg-2")
	r.Bootstrap.Roles = []apiv1.Role{apiv1.RoleLookup}
	if _, err := m2.provider().Create(ctx, testCred(""), r); err != nil {
		t.Fatal(err)
	}
	// Card PD3 gap 2: lookup-only also gets the agent (peer 7401) group.
	if ids := groupIDs(m2.instances()[0].Params); len(ids) != 3 || ids[1] != lookupID || m2.count("CreateSecurityGroup") != 3 {
		t.Fatalf("duplicate race: %v", ids)
	}
	// CreateTags allowed only for RunInstances: the group is created
	// untagged, the launch with tags is refused naming the actions.
	m3 := newMock(t)
	m3.set(func(m *mockAWS) { m.Denied["CreateTags"] = true })
	_, err := m3.provider().Create(ctx, testCred(""), linuxRequest("cprv_sg-3"))
	if g := m3.group(vpcUSE, "eridian-nodes-agent"); g == nil || len(g.Tags) != 0 {
		t.Fatalf("untagged fallback: %+v", g)
	}
	if apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !strings.Contains(err.Error(), "ec2:RunInstances") {
		t.Fatalf("tags denied at launch: %v", err)
	}
	// Errors name the denied API action.
	for action, perm := range map[string]string{"CreateSecurityGroup": "ec2:CreateSecurityGroup", "AuthorizeSecurityGroupIngress": "ec2:AuthorizeSecurityGroupIngress",
		"DescribeSecurityGroups": "ec2:DescribeSecurityGroups", "RunInstances": "ec2:RunInstances", "DescribeSubnets": "ec2:DescribeSubnets"} {
		m4 := newMock(t)
		m4.set(func(m *mockAWS) { m.Denied[action] = true })
		_, err := m4.provider().Create(ctx, testCred(""), linuxRequest("cprv_deny-1"))
		var ae *apiv1.Error
		if !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !strings.Contains(err.Error(), perm) ||
			!errors.As(err, &ae) || !strings.HasPrefix(ae.Details["action"], perm) {
			t.Fatalf("%s denied: %v", action, err)
		}
	}
}

func TestCreateRetriesAndIdempotency(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	ctx := context.Background()
	// Throttled twice, then the response is lost after launching: the
	// retries reuse the ClientToken, so exactly one instance exists.
	m.set(func(m *mockAWS) {
		m.Fail["RunInstances"] = []mockFail{{Status: 503, Code: "RequestLimitExceeded"}, {Status: 500, Code: "InternalError"}}
		m.Lose["RunInstances"] = 1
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
	r.Bootstrap.NodeName = "use-cloud-01-again"
	if again, err = p.Create(ctx, testCred(""), r); err != nil || again.ID != inst.ID || len(m.instances()) != 1 {
		t.Fatalf("mismatched retry: %+v %v", again, err)
	}
	// Throttling past the attempt budget is transient for the engine.
	m.set(func(m *mockAWS) {
		m.Fail["RunInstances"] = []mockFail{{Status: 503, Code: "RequestLimitExceeded"}, {Status: 503, Code: "RequestLimitExceeded"}, {Status: 503, Code: "RequestLimitExceeded"}, {Status: 503, Code: "RequestLimitExceeded"}}
	})
	if _, err = p.Create(ctx, testCred(""), linuxRequest("cprv_retry-2")); err == nil || cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Fatalf("throttled: %v", err)
	}
	// Quota errors are permanent and not retried.
	calls := m.count("RunInstances")
	m.set(func(m *mockAWS) { m.Fail["RunInstances"] = []mockFail{{Status: 400, Code: "VcpuLimitExceeded"}} })
	if _, err = p.Create(ctx, testCred(""), linuxRequest("cprv_retry-3")); !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodeResourceExhausted || m.count("RunInstances") != calls+1 {
		t.Fatalf("quota: %v (%d calls)", err, m.count("RunInstances")-calls)
	}
	if len(m.instances()) != 1 || m.count("CreateSecurityGroup") != 3 {
		t.Fatalf("failed creates launched instances: %d (groups created %d)", len(m.instances()), m.count("CreateSecurityGroup"))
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
	m.set(func(m *mockAWS) { m.Hide = 1 })
	if got, err := p.Get(ctx, cred, "us-east-1", inst.ID); err != nil || got == nil || got.State != cloud.InstancePending {
		t.Fatalf("get while invisible: %+v %v", got, err)
	}
	m.setState(inst.ID, "running")
	if got, err := p.Get(ctx, cred, "us-east-1", inst.ID); err != nil || got.State != cloud.InstanceRunning {
		t.Fatalf("get running: %+v %v", got, err)
	}
	m.set(func(m *mockAWS) {
		m.Insts[inst.ID].State, m.Insts[inst.ID].Reason = "terminated", "Server.InsufficientInstanceCapacity"
	})
	if got, _ := p.Get(ctx, cred, "us-east-1", inst.ID); got.State != cloud.InstanceFailed {
		t.Fatalf("capacity failure: %+v", got)
	}
	m.set(func(m *mockAWS) { m.Insts[inst.ID].State, m.Insts[inst.ID].Reason = "running", "" })
	// Cleanup: throttled once, retried, terminated; deleting again or an
	// unknown instance succeeds. The shared security groups stay.
	m.set(func(m *mockAWS) {
		m.Fail["TerminateInstances"] = []mockFail{{Status: 503, Code: "RequestLimitExceeded"}}
	})
	if err := p.Delete(ctx, cred, "us-east-1", inst.ID); err != nil {
		t.Fatal(err)
	}
	if m.instances()[0].State != "terminated" || m.count("TerminateInstances") != 2 {
		t.Fatalf("delete: state %s, calls %d", m.instances()[0].State, m.count("TerminateInstances"))
	}
	if m.group(vpcUSE, "eridian-nodes-agent") == nil || m.group(vpcUSE, "default") == nil {
		t.Fatal("delete removed a security group")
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
	m.set(func(m *mockAWS) { m.Denied["TerminateInstances"] = true })
	if err := p.Delete(ctx, cred, "us-east-1", inst.ID); apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !strings.Contains(err.Error(), "ec2:TerminateInstances") {
		t.Fatalf("terminate denied: %v", err)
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
	err := inRegion("eu-south-2", "ec2:DescribeImages", &apiError{Service: "ec2", Status: 403, Code: "UnauthorizedOperation", Message: "Encoded authorization failure message: xyz"})
	if !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !strings.HasPrefix(err.Error(), "permission_denied: eu-south-2: ") ||
		!strings.Contains(err.Error(), "ec2:DescribeImages") || strings.Contains(err.Error(), "xyz") {
		t.Fatalf("inRegion: %v", err)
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

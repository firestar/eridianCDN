package azure

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

const sizesExtra = `,"vm_sizes":["Standard_B2s","Standard_D2s_v5","Standard_D2ps_v5","Standard_D4s_v5","Standard_F2s_v2","Standard_D2_v5"]`

func bootstrap() cloud.Bootstrap {
	return cloud.Bootstrap{CallbackURL: "https://ctl.example.internal:7404", Token: "erdn1.mock-invitation-token-0001",
		NodeName: "we-cloud-1", Roles: []apiv1.Role{apiv1.RoleAgent}}
}

func createReq(token string) cloud.CreateRequest {
	return cloud.CreateRequest{Token: token, Name: "we-cloud-1", Region: "westeurope", Image: ubuntuURN,
		Size: "Standard_D2s_v5@westeurope", Network: netWE, DiskGiB: 40,
		Tags:      map[string]string{"eridian-provision": "cprv_test", "eridian-server": "we-cloud-1", "eridian-account": "cacct_test"},
		Bootstrap: bootstrap()}
}

const token1 = "cprv_0000000000000000000000000g-1"

func TestParseCredential(t *testing.T) {
	ok := testCred("")
	c, err := parseCredential(ok)
	if err != nil || c.DiskSKU != DiskPremium || !c.publicIP() || len(c.VMSizes) != 0 || len(c.legacySizes()) != len(DefaultVMSizes) {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	// DefaultVMSizes is no limit: without vm_sizes every size is allowed.
	if !c.allowsSize("Standard_NC4as_T4_v3") {
		t.Fatal("empty vm_sizes limits sizes")
	}
	// An uppercase tenant domain is accepted and lowercased.
	up := cloud.Credential{Ref: "x", Data: []byte(strings.Replace(string(ok.Data), mockTenant, "Contoso.OnMicrosoft.COM", 1))}
	if c, err := parseCredential(up); err != nil || c.TenantID != "contoso.onmicrosoft.com" {
		t.Fatalf("uppercase tenant: %+v %v", c, err)
	}
	for _, extra := range []string{
		`,"subscription_id":"not-a-guid"`, `,"locations":["West Europe"]`, `,"vm_sizes":["D2s"]`,
		`,"disk_sku":"UltraSSD_LRS"`, `,"ssh_public_key":"not a key"`,
		// Azure location names have no hyphens (west-europe is a typo of westeurope).
		`,"locations":["west-europe"]`,
	} {
		if _, err := parseCredential(testCred(extra)); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) {
			t.Fatalf("%s: %v", extra, err)
		}
	}
	for _, data := range []string{`[]`, `{"tenant_id":"` + mockTenant + `","client_id":"x","client_secret":"` + mockSecret + `","resource_group":"rg"}`,
		`{"tenant_id":"` + mockTenant + `","client_id":"` + mockClient + `","client_secret":"` + mockSecret + `","resource_group":"bad/rg"}`} {
		_, err := parseCredential(cloud.Credential{Ref: "x", Data: []byte(data)})
		if err == nil || strings.Contains(err.Error(), mockSecret) {
			t.Fatalf("%s: %v", data, err)
		}
	}
}

func TestValidate(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	acc, err := p.Validate(ctx, testCred(""))
	if err != nil || acc.ProviderAccount != mockSub || len(acc.Missing) != 0 {
		t.Fatalf("validate: %+v %v", acc, err)
	}
	if m.count("PUT deployment") != 0 || len(m.resourceNames()) != 0 {
		t.Fatal("validate created something")
	}
	// Denied actions are reported, not fatal.
	m.set(func(m *mockAzure) {
		m.Denied = []string{"Microsoft.Compute/virtualMachines/delete", "Microsoft.Network/virtualNetworks/subnets/*"}
	})
	acc, err = m.provider().Validate(ctx, testCred(""))
	if err != nil || len(acc.Missing) != 2 || !strings.Contains(acc.Missing[0], "virtualMachines/delete") || !strings.Contains(acc.Missing[1], "subnets/join") {
		t.Fatalf("missing: %+v %v", acc, err)
	}
	m.set(func(m *mockAzure) { m.Denied = nil })
	// A wrong secret is permanent and Entra ID's description is dropped.
	bad := cloud.Credential{Ref: "bad", Data: []byte(strings.Replace(string(testCred("").Data), mockSecret, "wrong-secret-value-123", 1))}
	_, err = m.provider().Validate(ctx, bad)
	if apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !cloud.IsPermanent(err) || strings.Contains(err.Error(), "wrong-secret") || strings.Contains(err.Error(), "AADSTS") {
		t.Fatalf("bad secret: %v", err)
	}
	// Missing resource group.
	_, err = m.provider().Validate(ctx, cloud.Credential{Ref: "x", Data: []byte(strings.Replace(string(testCred("").Data), mockRG, "other-rg", 1))})
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "other-rg") {
		t.Fatalf("missing rg: %v", err)
	}
	// Subscription selection: explicit, unknown, ambiguous.
	if acc, err := m.provider().Validate(ctx, testCred(`,"subscription_id":"`+mockSub+`"`)); err != nil || acc.ProviderAccount != mockSub {
		t.Fatalf("explicit subscription: %+v %v", acc, err)
	}
	if _, err := m.provider().Validate(ctx, testCred(`,"subscription_id":"`+mockSub2+`"`)); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("unknown subscription: %v", err)
	}
	m.set(func(m *mockAzure) { m.Subs = []string{mockSub, mockSub2} })
	if _, err := m.provider().Validate(ctx, testCred("")); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "subscription_id") {
		t.Fatalf("ambiguous subscription: %v", err)
	}
}

func TestCatalog(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	c, err := p.Catalog(ctx, testCred(sizesExtra))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Regions) != 2 || c.Regions[0] != (apiv1.CloudRegion{ID: "eastus", Name: "East US"}) || c.Regions[1].ID != "westeurope" {
		t.Fatalf("regions: %+v", c.Regions)
	}
	images := map[string][]string{}
	for _, im := range c.Images {
		images[im.Regions[0]] = append(images[im.Regions[0]], im.ID+"/"+im.OS+"/"+im.Arch)
	}
	if strings.Join(images["westeurope"], " ") != ubuntuURN+"/linux/amd64 "+armURN+"/linux/arm64 "+windowsURN+"/windows/amd64 image:golden:eridian-ubuntu-v3/linux/amd64" ||
		strings.Join(images["eastus"], " ") != ubuntuURN+"/linux/amd64 "+windowsURN+"/windows/amd64" {
		t.Fatalf("images: %v", images)
	}
	prices := map[string]int64{}
	for _, s := range c.Sizes {
		prices[s.ID] = s.MonthlyUSDMicros
		if s.OS == "windows" && s.Arch != "amd64" {
			t.Fatalf("windows arm size %s", s.ID)
		}
	}
	// list price × 730 h, rounded up, + Standard static IPv4 ($3.65).
	want := map[string]int64{
		"Standard_B2s@westeurope": 36_938_000, "Standard_B2s@westeurope.windows": 49_202_000,
		"Standard_D2s_v5@westeurope": 73_730_000, "Standard_D2s_v5@westeurope.windows": 140_890_000,
		"Standard_D2ps_v5@westeurope": 59_860_000,
		"Standard_B2s@eastus":         36_938_000, "Standard_B2s@eastus.windows": 49_202_000,
		"Standard_D2s_v5@eastus": 79_570_000, "Standard_D2s_v5@eastus.windows": 140_890_000,
		"Standard_D2ps_v5@eastus": 59_860_000,
	}
	if len(prices) != len(want) {
		t.Fatalf("sizes: %v", prices)
	}
	for id, v := range want {
		if prices[id] != v {
			t.Fatalf("size %s: %d, want %d (all %v)", id, prices[id], v, prices)
		}
	}
	if len(c.Networks) != 2 || c.Networks[1].ID != "net-us:vnet-us:default" || c.Networks[0].ID != netWE || c.Networks[0].Regions[0] != "westeurope" {
		t.Fatalf("networks: %+v", c.Networks)
	}
	// Tiers at the highest location price; the largest priced tier caps
	// the size; per-GiB is the worst tier rate.
	d := c.Disk
	if d.Type != DiskPremium || d.MinGiB != 30 || d.MaxGiB != 128 || d.MonthlyUSDMicrosPerGiB != 181_563 || len(d.Tiers) != 3 ||
		d.Tiers[0] != (apiv1.CloudDiskTier{Name: "P4", MaxGiB: 32, MonthlyUSDMicros: 5_810_000}) ||
		d.Tiers[1] != (apiv1.CloudDiskTier{Name: "P6", MaxGiB: 64, MonthlyUSDMicros: 10_210_000}) ||
		d.Tiers[2] != (apiv1.CloudDiskTier{Name: "P10", MaxGiB: 128, MonthlyUSDMicros: 19_710_000}) {
		t.Fatalf("disk: %+v", d)
	}
	if v, ok := d.MonthlyUSDMicros(40); !ok || v != 10_210_000 {
		t.Fatalf("40 GiB disk: %d %v", v, ok)
	}
	// Cached: a second read sends nothing.
	before := m.count("prices")
	if _, err := p.Catalog(ctx, testCred(sizesExtra)); err != nil || m.count("prices") != before {
		t.Fatalf("cache: %v %d→%d", err, before, m.count("prices"))
	}
	// Standard SSD without public IPs, one location.
	c, err = m.provider().Catalog(ctx, testCred(sizesExtra+`,"disk_sku":"StandardSSD_LRS","public_ip":false,"locations":["westeurope"]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Regions) != 1 || c.Disk.Type != DiskStandardSSD || len(c.Disk.Tiers) != 2 || c.Disk.Tiers[0].Name != "E4" || c.Disk.Tiers[1].MonthlyUSDMicros != 9_600_000 {
		t.Fatalf("standard ssd: %+v %+v", c.Regions, c.Disk)
	}
	found := false
	for _, s := range c.Sizes {
		if s.ID == "Standard_D2s_v5@westeurope" {
			found = s.MonthlyUSDMicros == 70_080_000 && !strings.Contains(s.Name, "public")
		}
		if s.ID == "Standard_D2_v5@westeurope" {
			t.Fatal("non-premium size missing price was offered") // no list price in the mock
		}
	}
	if !found {
		t.Fatalf("sizes without public IP: %+v", c.Sizes)
	}
	// Unknown listed location.
	if _, err := m.provider().Catalog(ctx, testCred(`,"locations":["mars"]`)); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("unknown location: %v", err)
	}
}

// template returns the deployment's resources by type.
func template(t *testing.T, d *mockDeployment) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, x := range d.Body["properties"].(map[string]any)["template"].(map[string]any)["resources"].([]any) {
		r := x.(map[string]any)
		out[r["type"].(string)] = r
	}
	return out
}

func TestCreateFollowDelete(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.set(func(m *mockAzure) { m.DeployPolls = 2; m.OpPolls = 2 })
	p := m.provider()
	cred := testCred("")
	inst, err := p.Create(ctx, cred, createReq(token1))
	name := "mrd-cprv-0000000000000000000000000g-1"
	if err != nil || inst.ID != name || inst.State != cloud.InstancePending {
		t.Fatalf("create: %+v %v", inst, err)
	}
	d := m.deployment(name)
	if d == nil || d.Tags["eridian-token"] != token1 || d.Tags["eridian-provision"] != "cprv_test" {
		t.Fatalf("deployment: %+v", d)
	}
	res := template(t, d)
	vm := res["Microsoft.Compute/virtualMachines"]["properties"].(map[string]any)
	os := vm["osProfile"].(map[string]any)
	disk := vm["storageProfile"].(map[string]any)["osDisk"].(map[string]any)
	if vm["hardwareProfile"].(map[string]any)["vmSize"] != "Standard_D2s_v5" || os["customData"] != "[base64(parameters('customData'))]" ||
		os["adminUsername"] != AdminUsername || os["computerName"] != "we-cloud-1" ||
		disk["diskSizeGB"] != float64(40) || disk["deleteOption"] != "Delete" || disk["managedDisk"].(map[string]any)["storageAccountType"] != DiskPremium {
		t.Fatalf("vm: %+v", vm)
	}
	if res["Microsoft.Network/publicIPAddresses"] == nil || res["Microsoft.Network/networkInterfaces"] == nil || res["Microsoft.Compute/virtualMachines/extensions"] != nil {
		t.Fatalf("resources: %v", res)
	}
	ssh := os["linuxConfiguration"].(map[string]any)["ssh"].(map[string]any)["publicKeys"].([]any)[0].(map[string]any)
	if !strings.HasPrefix(ssh["keyData"].(string), "ssh-ed25519 ") {
		t.Fatalf("ssh key: %v", ssh)
	}
	subnet := res["Microsoft.Network/networkInterfaces"]["properties"].(map[string]any)["ipConfigurations"].([]any)[0].(map[string]any)["properties"].(map[string]any)["subnet"].(map[string]any)["id"]
	if subnet != "/subscriptions/"+mockSub+"/resourceGroups/net/providers/Microsoft.Network/virtualNetworks/vnet-edge/subnets/edge" {
		t.Fatalf("subnet: %v", subnet)
	}
	// The token sits only in the secure custom data parameter.
	b, _ := json.Marshal(d.Body["properties"].(map[string]any)["template"])
	if !strings.HasPrefix(d.CustomData, "#!/bin/sh") || !strings.Contains(d.CustomData, "erdn1.mock-invitation-token-0001") || strings.Contains(string(b), "erdn1.") {
		t.Fatalf("custom data placement")
	}
	// Asynchronous: pending while the deployment runs, then running.
	g, err := p.Get(ctx, cred, "westeurope", name)
	if err != nil || g.State != cloud.InstancePending {
		t.Fatalf("get while running: %+v %v", g, err)
	}
	for g.State == cloud.InstancePending {
		if g, err = p.Get(ctx, cred, "westeurope", name); err != nil {
			t.Fatal(err)
		}
	}
	if g.State != cloud.InstanceRunning || g.Address != "20.50.0.7" {
		t.Fatalf("get: %+v", g)
	}
	// Find by token; a retry (new invitation) keeps the existing server.
	if f, err := p.Find(ctx, cred, "westeurope", token1); err != nil || f == nil || f.ID != name {
		t.Fatalf("find: %+v %v", f, err)
	}
	if f, err := p.Find(ctx, cred, "westeurope", "cprv_0000000000000000000000000g-2"); err != nil || f != nil {
		t.Fatalf("find other: %+v %v", f, err)
	}
	retry := createReq(token1)
	retry.Bootstrap.Token = "erdn1.mock-invitation-token-0002"
	if again, err := p.Create(ctx, cred, retry); err != nil || again.ID != name || m.count("PUT deployment") != 1 {
		t.Fatalf("idempotent create: %+v %v (%d PUTs)", again, err, m.count("PUT deployment"))
	}
	// Delete waits for the asynchronous deletes and removes everything.
	if err := p.Delete(ctx, cred, "westeurope", name); err != nil {
		t.Fatal(err)
	}
	if left := m.resourceNames(); len(left) != 0 {
		t.Fatalf("left after delete: %v", left)
	}
	if err := p.Delete(ctx, cred, "westeurope", name); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if g, err := p.Get(ctx, cred, "westeurope", name); err != nil || g != nil {
		t.Fatalf("get after delete: %+v %v", g, err)
	}
	if err := p.Delete(ctx, cred, "westeurope", "i-0123456789abcdef0"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("foreign id: %v", err)
	}
}

func TestCreateRetriesAndLostResponse(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.set(func(m *mockAzure) {
		m.Fail["PUT deployment"] = []mockFail{{Status: 429, Code: "TooManyRequests", Detail: ""}}
		m.Lose["PUT deployment"] = 1
		m.Expire = 1
	})
	p := m.provider()
	inst, err := p.Create(ctx, testCred(""), createReq(token1))
	if err != nil || inst.State != cloud.InstancePending {
		t.Fatalf("create: %+v %v", inst, err)
	}
	// 429, lost answer, then 409 DeploymentActive: one deployment.
	if m.count("PUT deployment") != 3 || len(m.Deployments) != 1 {
		t.Fatalf("PUTs %d, deployments %d", m.count("PUT deployment"), len(m.Deployments))
	}
	m.Mu.Lock()
	logins := m.Logins
	m.Mu.Unlock()
	if logins != 2 {
		t.Fatalf("expired token was not refreshed: %d sign-ins", logins)
	}
}

func TestFailedDeploymentRollback(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.set(func(m *mockAzure) { m.DeployFail = []string{"AllocationFailed"} })
	p := m.provider()
	cred := testCred("")
	name := "mrd-cprv-0000000000000000000000000g-1"
	if _, err := p.Create(ctx, cred, createReq(token1)); err != nil {
		t.Fatal(err)
	}
	var g *cloud.Instance
	for g == nil || g.State == cloud.InstancePending {
		var err error
		if g, err = p.Get(ctx, cred, "westeurope", name); err != nil {
			t.Fatal(err)
		}
	}
	if g.State != cloud.InstanceFailed {
		t.Fatalf("failed deployment: %+v", g)
	}
	// The failure left a public IP, NIC and security group; Find still
	// reports the server so cleanup can delete it.
	if left := m.resourceNames(); strings.Join(left, " ") != "deployments/"+name+" networkinterfaces/"+name+"-nic networksecuritygroups/"+name+"-nsg publicipaddresses/"+name+"-ip" {
		t.Fatalf("partial: %v", left)
	}
	if f, err := p.Find(ctx, cred, "westeurope", token1); err != nil || f == nil || f.State != cloud.InstanceFailed {
		t.Fatalf("find failed: %+v %v", f, err)
	}
	// Create with the same token rolls the partial server back and
	// deploys again.
	if _, err := p.Create(ctx, cred, createReq(token1)); err != nil {
		t.Fatal(err)
	}
	if m.count("DELETE networkinterfaces") != 1 || m.count("DELETE publicipaddresses") != 1 || m.count("DELETE networksecuritygroups") != 1 || m.count("PUT deployment") != 2 {
		t.Fatalf("rollback: nic %d ip %d nsg %d puts %d", m.count("DELETE networkinterfaces"), m.count("DELETE publicipaddresses"), m.count("DELETE networksecuritygroups"), m.count("PUT deployment"))
	}
	for g.State != cloud.InstanceRunning {
		var err error
		if g, err = p.Get(ctx, cred, "westeurope", name); err != nil || g.State == cloud.InstanceFailed {
			t.Fatalf("redeploy: %+v %v", g, err)
		}
	}
	if err := p.Delete(ctx, cred, "westeurope", name); err != nil || len(m.resourceNames()) != 0 {
		t.Fatalf("delete: %v %v", err, m.resourceNames())
	}
}

func TestRejectedDeploymentRollsBack(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	name := "mrd-cprv-0000000000000000000000000g-1"
	m.set(func(m *mockAzure) {
		// A NIC left by an earlier crashed attempt.
		m.Resources[m.resPath("microsoft.network/networkinterfaces", name+"-nic")] = map[string]any{"name": name + "-nic"}
		m.Fail["PUT deployment"] = []mockFail{{Status: 400, Code: "InvalidTemplateDeployment", Detail: "QuotaExceeded"}}
	})
	p := m.provider()
	_, err := p.Create(ctx, testCred(""), createReq(token1))
	if apiv1.CodeOf(err) != apiv1.CodeResourceExhausted || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), "QuotaExceeded") {
		t.Fatalf("quota: %v", err)
	}
	if left := m.resourceNames(); len(left) != 0 {
		t.Fatalf("left after rejected create: %v", left)
	}
}

func TestDeleteCancelsRunningDeployment(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.set(func(m *mockAzure) { m.DeployPolls = 1000 })
	p := m.provider()
	cred := testCred("")
	inst, err := p.Create(ctx, cred, createReq(token1))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, cred, "westeurope", inst.ID); err != nil {
		t.Fatal(err)
	}
	if m.count("POST cancel") != 1 || len(m.resourceNames()) != 0 {
		t.Fatalf("cancel %d, left %v", m.count("POST cancel"), m.resourceNames())
	}
}

func TestDeleteRetriesAndFailures(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	cred := testCred("")
	inst, _ := p.Create(ctx, cred, createReq(token1))
	for g, _ := p.Get(ctx, cred, "westeurope", inst.ID); g.State != cloud.InstanceRunning; g, _ = p.Get(ctx, cred, "westeurope", inst.ID) {
	}
	m.set(func(m *mockAzure) {
		m.Fail["DELETE virtualmachines"] = []mockFail{{Status: 429, Code: "TooManyRequests", Detail: ""}, {Status: 500, Code: "InternalServerError", Detail: ""}}
	})
	if err := p.Delete(ctx, cred, "westeurope", inst.ID); err != nil || len(m.resourceNames()) != 0 {
		t.Fatalf("delete with throttling: %v %v", err, m.resourceNames())
	}
	// A failed asynchronous delete surfaces as retryable.
	inst, _ = p.Create(ctx, cred, createReq("cprv_0000000000000000000000000g-2"))
	for g, _ := p.Get(ctx, cred, "westeurope", inst.ID); g.State != cloud.InstanceRunning; g, _ = p.Get(ctx, cred, "westeurope", inst.ID) {
	}
	m.set(func(m *mockAzure) { m.OpPolls = 0 })
	m.set(func(m *mockAzure) {
		m.Fail["DELETE virtualmachines"] = []mockFail{{Status: 409, Code: "OperationNotAllowed", Detail: ""}}
	})
	if err := p.Delete(ctx, cred, "westeurope", inst.ID); err == nil || !cloud.IsPermanent(err) {
		t.Fatalf("conflicting delete: %v", err)
	}
}

func TestCreateValidation(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	cred := testCred("")
	cases := map[string]func(r *cloud.CreateRequest){
		"size":    func(r *cloud.CreateRequest) { r.Size = "Standard_D2s_v5@eastus" },
		"image":   func(r *cloud.CreateRequest) { r.Image = "ami-0123456789abcdef0" },
		"network": func(r *cloud.CreateRequest) { r.Network = "subnet-0123456789abcdef0" },
		"region":  func(r *cloud.CreateRequest) { r.Region = "West Europe" },
		"os":      func(r *cloud.CreateRequest) { r.Size = "Standard_D2s_v5@westeurope.windows" },
		"disk":    func(r *cloud.CreateRequest) { r.DiskGiB = 20 },
		"vnet":    func(r *cloud.CreateRequest) { r.Network = "net-us:vnet-us:default" },
		"subnet":  func(r *cloud.CreateRequest) { r.Network = "net:vnet-edge:missing" },
		"offer": func(r *cloud.CreateRequest) {
			r.Image = "Canonical:ubuntu-24_04-lts:server-arm64:latest"
			r.Region = "eastus"
			r.Size = "Standard_D2ps_v5@eastus"
		},
	}
	for name, mod := range cases {
		r := createReq(token1)
		mod(&r)
		if _, err := p.Create(ctx, cred, r); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || !cloud.IsPermanent(err) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if m.count("PUT deployment") != 0 {
		t.Fatal("invalid request deployed")
	}
	// Managed image: its location and size floor apply.
	r := createReq(token1)
	r.Image, r.DiskGiB = "image:golden:eridian-ubuntu-v3", 32
	if _, err := p.Create(ctx, cred, r); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("managed image disk floor: %v", err)
	}
	r.DiskGiB = 40
	if _, err := p.Create(ctx, cred, r); err != nil {
		t.Fatal(err)
	}
	ref := template(t, m.deployment("mrd-cprv-0000000000000000000000000g-1"))["Microsoft.Compute/virtualMachines"]["properties"].(map[string]any)["storageProfile"].(map[string]any)["imageReference"]
	if ref.(map[string]any)["id"] != "/subscriptions/"+mockSub+"/resourceGroups/golden/providers/Microsoft.Compute/images/eridian-ubuntu-v3" {
		t.Fatalf("image reference: %v", ref)
	}
}

func TestCreateWindows(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	r := createReq(token1)
	r.Image, r.Size, r.DiskGiB = windowsURN, "Standard_D2s_v5@westeurope.windows", 64
	if _, err := p.Create(ctx, testCred(""), r); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("windows disk floor: %v", err)
	}
	r.DiskGiB = 128
	if _, err := p.Create(ctx, testCred(""), r); err != nil {
		t.Fatal(err)
	}
	d := m.deployment("mrd-cprv-0000000000000000000000000g-1")
	res := template(t, d)
	ext := res["Microsoft.Compute/virtualMachines/extensions"]
	if ext == nil {
		t.Fatal("no bootstrap extension")
	}
	cmd := ext["properties"].(map[string]any)["protectedSettings"].(map[string]any)["commandToExecute"].(string)
	if !strings.Contains(cmd, `C:\AzureData\CustomData.bin`) || strings.Contains(cmd, "erdn1.") {
		t.Fatalf("command: %s", cmd)
	}
	os := res["Microsoft.Compute/virtualMachines"]["properties"].(map[string]any)["osProfile"].(map[string]any)
	cn := os["computerName"].(string)
	if os["adminPassword"] != "[parameters('adminPassword')]" || len(d.Password) < 20 || len(cn) > 15 || !strings.HasPrefix(cn, "mrd") {
		t.Fatalf("windows profile: %v", os)
	}
	params := d.Body["properties"].(map[string]any)["template"].(map[string]any)["parameters"].(map[string]any)
	if params["adminPassword"].(map[string]any)["type"] != "secureString" || params["customData"].(map[string]any)["type"] != "secureString" {
		t.Fatalf("parameters: %v", params)
	}
	if strings.Contains(d.CustomData, "<powershell>") || !strings.Contains(d.CustomData, "eridian:cloud-bootstrap") {
		t.Fatalf("windows custom data")
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		err       *apiError
		code      apiv1.Code
		permanent bool
	}{
		{&apiError{Service: "arm", Status: 403, Code: "AuthorizationFailed"}, apiv1.CodePermissionDenied, true},
		{&apiError{Service: "arm", Status: 409, Code: "OperationNotAllowed", Message: "exceeding approved Total Regional Cores quota"}, apiv1.CodeResourceExhausted, true},
		{&apiError{Service: "arm", Status: 409, Code: "OperationNotAllowed", Message: "cannot resize"}, apiv1.CodeInvalidArgument, true},
		{&apiError{Service: "arm", Code: "AllocationFailed"}, apiv1.CodeUnavailable, false},
		{&apiError{Service: "arm", Status: 429, Code: "TooManyRequests"}, apiv1.CodeUnavailable, false},
		{&apiError{Service: "arm", Status: 400, Code: "SkuNotAvailable"}, apiv1.CodeInvalidArgument, true},
		{&apiError{Service: "arm", Status: 404, Code: "SubscriptionNotFound"}, apiv1.CodeFailedPrecondition, true},
		{&apiError{Service: "login", Status: 400, Code: "invalid_request", Message: "AADSTS90002 secret"}, apiv1.CodePermissionDenied, true},
		{&apiError{Service: "arm", Status: 409, Code: "SomethingNew"}, apiv1.CodeUnavailable, false},
	}
	for _, c := range cases {
		err := classify(c.err)
		if apiv1.CodeOf(err) != c.code || cloud.IsPermanent(err) != c.permanent {
			t.Fatalf("%+v: %v (permanent %v)", c.err, err, cloud.IsPermanent(err))
		}
	}
	if strings.Contains(classify(cases[7].err).Error(), "AADSTS") {
		t.Fatal("login description leaked")
	}
}

func TestGlobMatch(t *testing.T) {
	perms := []permission{{Actions: []string{"Microsoft.Compute/*", "microsoft.network/virtualNetworks/*/read"}, NotActions: []string{"Microsoft.Compute/*/delete"}}}
	for action, want := range map[string]bool{
		"Microsoft.Compute/virtualMachines/write":               true,
		"Microsoft.Compute/virtualMachines/delete":              false,
		"Microsoft.Network/virtualNetworks/subnets/read":        true,
		"Microsoft.Network/virtualNetworks/subnets/join/action": false,
		"Microsoft.Resources/deployments/write":                 false,
	} {
		if allowed(perms, action) != want {
			t.Fatalf("%s: want %v", action, want)
		}
	}
}

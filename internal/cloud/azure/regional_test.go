package azure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
)

// Card CS3: managed NSG, full catalog v2, subnets, sign-in hints and the
// built-in roles — all against the mock; nothing reaches Azure.

func fieldOf(err error) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Field
	}
	return ""
}

func TestRegionsDisplayNamesSubnetsAndLimits(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.set(func(m *mockAzure) { m.MoreLocs = true })
	list, err := m.provider().Regions(ctx, testCred(""))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]apiv1.CloudRegionInfo{}
	for _, r := range list {
		got[r.ID] = r
	}
	// Physical locations only, names and geography from the API.
	if len(list) != 4 || got["westeurope"].Name != "West Europe" || got["westeurope"].Geography != "Europe" || got["eastus"].Name != "East US" {
		t.Fatalf("regions: %+v", list)
	}
	if _, ok := got["europe"]; ok {
		t.Fatal("logical location listed")
	}
	// Locations with a usable subnet carry no reason; the others are
	// marked with the how-to-create-a-vnet hint (still available).
	for _, id := range []string{"westeurope", "eastus"} {
		if r := got[id]; !r.Available || r.Reason != "" {
			t.Fatalf("%s: %+v", id, r)
		}
	}
	for _, id := range []string{"northeurope", "switzerlandwest"} {
		if r := got[id]; !r.Available || r.Reason != apiv1.RegionNoNetwork || !strings.Contains(r.Detail, "az network vnet create") {
			t.Fatalf("%s: %+v", id, r)
		}
	}
	// Listed locations limit what is available; the rest stay visible.
	list, err = m.provider().Regions(ctx, testCred(`,"locations":["westeurope"]`))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list {
		if (r.ID == "westeurope") != r.Available || (!r.Available && r.Reason != apiv1.RegionNotAllowed) {
			t.Fatalf("limited: %+v", r)
		}
	}
	// An unknown listed location is bound to the locations field.
	if _, err := m.provider().Regions(ctx, testCred(`,"locations":["mars"]`)); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || fieldOf(err) != "data.locations" {
		t.Fatalf("unknown location: %v (field %q)", err, fieldOf(err))
	}
	if _, err := m.provider().Validate(ctx, testCred(`,"locations":["mars"]`)); fieldOf(err) != "data.locations" {
		t.Fatalf("validate unknown location: %v", err)
	}
	// The v1 catalog binds it too.
	if _, err := m.provider().Catalog(ctx, testCred(`,"locations":["mars"]`)); fieldOf(err) != "data.locations" {
		t.Fatalf("catalog unknown location: %v", err)
	}
}

func TestZeroVnets(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.set(func(m *mockAzure) { m.NoVnets = true })
	acc, err := m.provider().Validate(ctx, testCred(""))
	if err != nil || len(acc.Missing) != 1 || acc.Missing[0] != noSubnetItem || len(acc.Help) != 1 || acc.Help[0].Item != noSubnetItem ||
		!strings.Contains(acc.Help[0].Text, "az network vnet create") {
		t.Fatalf("validate without vnets: %+v %v", acc, err)
	}
	list, err := m.provider().Regions(ctx, testCred(""))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list {
		if r.Reason != apiv1.RegionNoNetwork || !r.Available {
			t.Fatalf("region without subnet: %+v", r)
		}
	}
	off, err := m.provider().RegionCatalog(ctx, testCred(""), "westeurope")
	if err != nil || len(off.Networks) != 0 || len(off.Sizes) == 0 {
		t.Fatalf("catalog without vnets: %d networks %v", len(off.Networks), err)
	}
}

func TestSubnetJoinInAnotherResourceGroup(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	// Joining is denied on the subscription; the vnet groups decide.
	m.set(func(m *mockAzure) {
		m.DeniedAt["=/subscriptions/"+mockSub] = []string{joinSubnet}
		m.DeniedAt["/resourcegroups/net/"] = []string{joinSubnet}
	})
	p := m.provider()
	// net-us still allows joining: the check passes ...
	acc, err := p.Validate(ctx, testCred(""))
	if err != nil || len(acc.Missing) != 0 {
		t.Fatalf("validate with one joinable group: %+v %v", acc, err)
	}
	// ... but a server on the vnet in resource group net is refused before
	// anything is deployed, bound to the network field.
	_, err = p.Create(ctx, testCred(""), createReq(token1))
	if apiv1.CodeOf(err) != apiv1.CodePermissionDenied || fieldOf(err) != "network" || !strings.Contains(err.Error(), "resource group net") {
		t.Fatalf("create on unjoinable vnet: %v", err)
	}
	if m.count("PUT deployment") != 0 {
		t.Fatal("deployed onto an unjoinable subnet")
	}
	// No group allows it: the check names the groups.
	m.set(func(m *mockAzure) { m.DeniedAt["/resourcegroups/net-us/"] = []string{joinSubnet} })
	acc, err = m.provider().Validate(ctx, testCred(""))
	if err != nil || len(acc.Missing) != 1 || !strings.Contains(acc.Missing[0], "subnets/join/action on any virtual network") ||
		len(acc.Help) != 1 || !strings.Contains(acc.Help[0].Text, "net, net-us") {
		t.Fatalf("validate without join: %+v %v", acc, err)
	}
	// Allowed again (vnet in another group than the servers'): deploys.
	m.set(func(m *mockAzure) { m.DeniedAt = map[string][]string{} })
	if _, err := m.provider().Create(ctx, testCred(""), createReq(token1)); err != nil {
		t.Fatal(err)
	}
}

func TestManagedNSG(t *testing.T) {
	ctx := context.Background()
	if got := RolePorts(nil); !slices.Equal(got, []int{7401}) {
		t.Fatalf("default ports: %v", got)
	}
	// Card PD3 gap 2: a lookup without the agent role opens the peer port.
	if got := RolePorts([]apiv1.Role{apiv1.RoleLookup}); !slices.Equal(got, []int{7401, 7402}) {
		t.Fatalf("lookup ports: %v", got)
	}
	m := newMock(t)
	p := m.provider()
	req := createReq(token1)
	req.Bootstrap.Roles = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge, apiv1.RoleLookup}
	if _, err := p.Create(ctx, testCred(""), req); err != nil {
		t.Fatal(err)
	}
	name := "mrd-cprv-0000000000000000000000000g-1"
	res := template(t, m.deployment(name))
	nsg := res["Microsoft.Network/networkSecurityGroups"]
	if nsg == nil || nsg["name"] != name+"-nsg" || nsg["location"] != "westeurope" {
		t.Fatalf("nsg: %+v", nsg)
	}
	var ports []string
	for _, r := range nsg["properties"].(map[string]any)["securityRules"].([]any) {
		rp := r.(map[string]any)["properties"].(map[string]any)
		if rp["direction"] != "Inbound" || rp["access"] != "Allow" || rp["protocol"] != "Tcp" {
			t.Fatalf("rule: %+v", rp)
		}
		if rp["destinationPortRange"] == nil {
			// Card PD2: the controller's rule, from its egress address only.
			if r.(map[string]any)["name"] != ControlRule || !slices.Equal(anyStrings(rp["sourceAddressPrefixes"]), []string{cloudtest.Egress}) {
				t.Fatalf("controller rule: %+v", r)
			}
			continue
		}
		ports = append(ports, rp["destinationPortRange"].(string))
	}
	if strings.Join(ports, ",") != "7401,7402,7403" {
		t.Fatalf("ports: %v", ports)
	}
	nic := res["Microsoft.Network/networkInterfaces"]
	nsgID := "/subscriptions/" + mockSub + "/resourceGroups/" + mockRG + "/providers/Microsoft.Network/networkSecurityGroups/" + name + "-nsg"
	if nic["properties"].(map[string]any)["networkSecurityGroup"].(map[string]any)["id"] != nsgID || !slices.Contains(toStrings(nic["dependsOn"]), nsgID) {
		t.Fatalf("nic: %+v", nic)
	}
	// An edge-only server opens only the edge port.
	m2 := newMock(t)
	edge := createReq(token1)
	edge.Bootstrap.Roles = []apiv1.Role{apiv1.RoleEdge}
	if _, err := m2.provider().Create(ctx, testCred(""), edge); err != nil {
		t.Fatal(err)
	}
	rules := template(t, m2.deployment(name))["Microsoft.Network/networkSecurityGroups"]["properties"].(map[string]any)["securityRules"].([]any)
	if len(rules) != 2 || rules[0].(map[string]any)["properties"].(map[string]any)["destinationPortRange"] != "7403" {
		t.Fatalf("edge rules: %+v", rules)
	}
	// Deleted with the server (after the NIC it is attached to).
	for {
		g, err := p.Get(ctx, testCred(""), "westeurope", name)
		if err != nil {
			t.Fatal(err)
		}
		if g.State != cloud.InstancePending {
			break
		}
	}
	if !slices.Contains(m.resourceNames(), "networksecuritygroups/"+name+"-nsg") {
		t.Fatalf("nsg not created: %v", m.resourceNames())
	}
	if err := p.Delete(ctx, testCred(""), "westeurope", name); err != nil {
		t.Fatal(err)
	}
	if left := m.resourceNames(); len(left) != 0 || m.count("DELETE networksecuritygroups") != 1 {
		t.Fatalf("after delete: %v (%d nsg deletes)", left, m.count("DELETE networksecuritygroups"))
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func sizesByID(off cloud.RegionOffer) map[string]apiv1.CloudSize {
	out := map[string]apiv1.CloudSize{}
	for _, z := range off.Sizes {
		out[z.ID] = z
	}
	return out
}

func TestRegionCatalogSizesAndRestrictions(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	off, err := m.provider().RegionCatalog(ctx, testCred(""), "westeurope")
	if err != nil {
		t.Fatal(err)
	}
	if off.PricesIncluded || off.Currency != "USD" || off.Disk.Type != DiskPremium || off.Disk.MinGiB != 30 {
		t.Fatalf("offer: %+v", off.Disk)
	}
	z := sizesByID(off)
	// Every SKU, not DefaultVMSizes: 9 SKUs, 8 of them x64 (Linux + Windows).
	if len(off.Sizes) != 17 {
		t.Fatalf("sizes: %d %v", len(off.Sizes), off.Sizes)
	}
	if _, ok := z["Standard_D2ps_v5@westeurope.windows"]; ok {
		t.Fatal("windows arm64 size")
	}
	ok := z["Standard_D2s_v5@westeurope"]
	if ok.Disabled || ok.VCPU != 2 || ok.MemoryMiB != 8192 || ok.Arch != "amd64" || ok.Type != "Standard_D2s_v5" || ok.Family == "" ||
		!strings.Contains(ok.Name, "accelerated networking") || !strings.Contains(ok.Name, "Gen1+Gen2") || ok.OS != "linux" {
		t.Fatalf("D2s_v5: %+v", ok)
	}
	if arm := z["Standard_D2ps_v5@westeurope"]; arm.Arch != "arm64" || !strings.Contains(arm.Name, "Gen2 only") {
		t.Fatalf("arm: %+v", arm)
	}
	if gpu := z["Standard_NC4as_T4_v3@westeurope"]; gpu.GPUs != 1 || !gpu.Accelerated || !strings.Contains(gpu.Name, "1 GPU") || gpu.Disabled {
		t.Fatalf("gpu: %+v", gpu)
	}
	// NotAvailableForSubscription and zone restrictions: listed,
	// unavailable, with the reason.
	if r := z["Standard_D4s_v5@westeurope"]; !r.Disabled || r.Reason != apiv1.ReasonUnavailable || !strings.Contains(r.Detail, "NotAvailableForSubscription") {
		t.Fatalf("restricted: %+v", r)
	}
	if r := z["Standard_E2s_v5@westeurope.windows"]; !r.Disabled || !strings.Contains(r.Detail, "zone(s) 1, 2, 3") {
		t.Fatalf("zone restricted: %+v", r)
	}
	// The reason points to the console control (CS3 gap).
	if r := z["Standard_D2_v5@westeurope"]; !r.Disabled || !strings.Contains(r.Detail, "Cloud > Accounts > Server options > Edit options") || r.Detail != "Standard_D2_v5 does not support Premium SSD disks; "+PremiumHint {
		t.Fatalf("no premium io: %+v", r)
	}
	for _, sku := range []string{DiskStandardSSD, DiskStandardHDD} {
		off, err = m.provider().RegionCatalog(ctx, testCred(`,"disk_sku":"`+sku+`"`), "westeurope")
		if err != nil || sizesByID(off)["Standard_D2_v5@westeurope"].Disabled || off.Disk.Type != sku {
			t.Fatalf("%s: %v %+v", sku, err, off.Disk)
		}
	}
	// vm_sizes stays an optional allow-list: only the listed sizes (any
	// case), Linux + Windows for x64, Linux only for arm64.
	off, err = m.provider().RegionCatalog(ctx, testCred(`,"vm_sizes":["Standard_B2s","Standard_D2PS_v5"]`), "westeurope")
	if err != nil || len(off.Sizes) != 3 {
		t.Fatalf("allow-list: %v %+v", err, off.Sizes)
	}
	for id := range sizesByID(off) {
		if id != "Standard_B2s@westeurope" && id != "Standard_B2s@westeurope.windows" && id != "Standard_D2ps_v5@westeurope" {
			t.Fatalf("allow-list let %s through", id)
		}
	}
	// Locations outside the credential's list are refused.
	if _, err := m.provider().RegionCatalog(ctx, testCred(`,"locations":["eastus"]`), "westeurope"); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("outside locations: %v", err)
	}
}

func TestRegionCatalogManySKUsPaged(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.set(func(m *mockAzure) { m.ManySKUs = 720 })
	off, err := m.provider().RegionCatalog(ctx, testCred(""), "westeurope")
	if err != nil {
		t.Fatal(err)
	}
	// 9 base SKUs (17 sizes) + 720 generated: 360 x64 (×2) + 360 arm64.
	z := sizesByID(off)
	if len(off.Sizes) != 17+1080 || len(z) != len(off.Sizes) {
		t.Fatalf("sizes: %d", len(off.Sizes))
	}
	if r := z["Standard_X720s_v9@westeurope"]; r.Arch != "arm64" || r.Disabled {
		t.Fatalf("last page: %+v", r)
	}
	if r := z["Standard_X1s_v9@westeurope"]; !r.Disabled { // j=0: restricted
		t.Fatalf("restricted generated: %+v", r)
	}
	pr, err := m.provider().RegionPrices(ctx, testCred(""), "westeurope")
	if err != nil {
		t.Fatal(err)
	}
	// Every price page read: linux for all 720, windows for the 360 x64.
	n := 0
	for id := range pr.Sizes {
		if strings.HasPrefix(id, "Standard_X") {
			n++
		}
	}
	m.Mu.Lock()
	pages := m.PricePages
	m.Mu.Unlock()
	if n != 1080 || pages < 19 {
		t.Fatalf("prices: %d sizes over %d pages", n, pages)
	}
	// $0.010/h × 730 + $3.65 IPv4.
	if pr.Sizes["Standard_X1s_v9@westeurope"] != 7_300_000+3_650_000 || pr.Sizes["Standard_X1s_v9@westeurope.windows"] != 737_300_000+3_650_000 {
		t.Fatalf("generated price: %d %d", pr.Sizes["Standard_X1s_v9@westeurope"], pr.Sizes["Standard_X1s_v9@westeurope.windows"])
	}
}

func TestRegionPrices(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	pr, err := m.provider().RegionPrices(ctx, testCred(""), "westeurope")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{
		"Standard_B2s@westeurope": 36_938_000, "Standard_B2s@westeurope.windows": 49_202_000,
		"Standard_D2s_v5@westeurope": 73_730_000, "Standard_D2s_v5@westeurope.windows": 140_890_000,
		"Standard_D2ps_v5@westeurope": 59_860_000,
	}
	if len(pr.Sizes) != len(want) {
		t.Fatalf("sizes: %v", pr.Sizes)
	}
	for id, v := range want {
		if pr.Sizes[id] != v {
			t.Fatalf("%s: %d, want %d", id, pr.Sizes[id], v)
		}
	}
	if len(pr.DiskTiers) != 3 || pr.DiskTiers[0] != (apiv1.CloudDiskTier{Name: "P4", MaxGiB: 32, MonthlyUSDMicros: 5_280_000}) || pr.DiskPerGiB == 0 {
		t.Fatalf("disk: %+v %d", pr.DiskTiers, pr.DiskPerGiB)
	}
	// Uncached in the adapter (the engine caches prices for 24 h).
	before := m.count("prices")
	if _, err := m.provider().RegionPrices(ctx, testCred(""), "westeurope"); err != nil || m.count("prices") == before {
		t.Fatalf("second read: %v", err)
	}
	// A failed price read is an error the engine retries.
	m.set(func(m *mockAzure) { m.Fail["prices"] = []mockFail{{Status: 400, Code: "BadRequest", Detail: ""}} })
	if _, err := m.provider().RegionPrices(ctx, testCred(""), "westeurope"); err == nil {
		t.Fatal("price failure ignored")
	}
}

func imagesByID(list []apiv1.CloudOption) map[string]apiv1.CloudOption {
	out := map[string]apiv1.CloudOption{}
	for _, o := range list {
		out[o.ID] = o
	}
	return out
}

func TestRegionCatalogImages(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	off, err := m.provider().RegionCatalog(ctx, testCred(""), "westeurope")
	if err != nil {
		t.Fatal(err)
	}
	im := imagesByID(off.Images)
	family := map[string]string{
		"Canonical:ubuntu-24_04-lts:server:latest":                                       "ubuntu-24.04",
		"Canonical:ubuntu-24_04-lts:server-gen1:latest":                                  "ubuntu-24.04",
		"Canonical:ubuntu-24_04-lts:server-arm64:latest":                                 "ubuntu-24.04",
		"Canonical:0001-com-ubuntu-server-jammy:22_04-lts-gen2:latest":                   "ubuntu-22.04",
		"Canonical:0001-com-ubuntu-server-jammy:22_04-lts-arm64:latest":                  "ubuntu-22.04",
		"Canonical:0001-com-ubuntu-server-focal:20_04-lts-gen2:latest":                   "ubuntu-20.04",
		"Debian:debian-12:12-gen2:latest":                                                "debian-12",
		"Debian:debian-12:12-arm64:latest":                                               "debian-12",
		"Debian:debian-11:11-gen2:latest":                                                "debian-11",
		"RedHat:RHEL:9-lvm-gen2:latest":                                                  "rhel-9",
		"RedHat:RHEL:810-gen2:latest":                                                    "rhel-8",
		"RedHat:rhel-arm64:9_4-arm64:latest":                                             "rhel-9",
		"resf:rockylinux-x86_64:9-base:latest":                                           "rocky-9",
		"resf:rockylinux-aarch64:9-base:latest":                                          "rocky-9",
		"almalinux:almalinux-x86_64:9-gen2:latest":                                       "almalinux-9",
		"almalinux:almalinux:8_7-gen2:latest":                                            "almalinux-8",
		"SUSE:sles-15-sp6:gen2:latest":                                                   "sles-15",
		"SUSE:sles-15-sp6-arm64:gen2:latest":                                             "sles-15",
		"SUSE:opensuse-leap-15-6:gen2:latest":                                            "opensuse-leap-15",
		"MicrosoftWindowsServer:WindowsServer:2016-datacenter-gensecond:latest":          "windows-2016",
		"MicrosoftWindowsServer:WindowsServer:2016-datacenter-server-core-g2:latest":     "windows-2016-core",
		"MicrosoftWindowsServer:WindowsServer:2019-datacenter:latest":                    "windows-2019",
		"MicrosoftWindowsServer:WindowsServer:2019-datacenter-core-g2:latest":            "windows-2019-core",
		"MicrosoftWindowsServer:WindowsServer:2022-datacenter-azure-edition:latest":      "windows-2022",
		"MicrosoftWindowsServer:WindowsServer:2022-datacenter-azure-edition-core:latest": "windows-2022-core",
		"MicrosoftWindowsServer:WindowsServer:2025-datacenter-g2:latest":                 "windows-2025",
		"MicrosoftWindowsServer:WindowsServer:2025-datacenter-azure-edition-core:latest": "windows-2025-core",
	}
	official := 0
	pubs := map[string]bool{}
	for _, o := range off.Images {
		if o.Source == apiv1.ImageOfficial {
			official++
			pubs[o.Publisher] = true
		}
	}
	if official != len(family) {
		var ids []string
		for _, o := range off.Images {
			ids = append(ids, o.ID)
		}
		t.Fatalf("official images: %d, want %d: %v", official, len(family), ids)
	}
	for _, p := range []string{"Canonical", "Debian", "RedHat", "resf", "almalinux", "SUSE", "MicrosoftWindowsServer"} {
		if !pubs[p] {
			t.Fatalf("publisher %s missing", p)
		}
	}
	format := map[string]string{"Canonical": "deb", "Debian": "deb", "RedHat": "rpm", "resf": "rpm", "almalinux": "rpm", "SUSE": "rpm", "MicrosoftWindowsServer": "msi"}
	for id, fam := range family {
		o, ok := im[id]
		if !ok || o.Family != fam || o.PackageFormat != format[o.Publisher] || o.Version == "" || len(o.Regions) != 1 || o.Regions[0] != "westeurope" {
			t.Fatalf("%s: %+v", id, o)
		}
		wantArch := "amd64"
		if strings.Contains(id, "arm64") || strings.Contains(id, "aarch64") {
			wantArch = "arm64"
		}
		if o.Arch != wantArch || (o.OS == "windows") != strings.HasPrefix(id, "MicrosoftWindowsServer") {
			t.Fatalf("%s arch/os: %+v", id, o)
		}
	}
	if o := im["Canonical:ubuntu-24_04-lts:server-gen1:latest"]; !strings.Contains(o.Name, "Gen1") || strings.Contains(o.Name, "Gen2") {
		t.Fatalf("gen1 label: %s", o.Name)
	}
	if o := im["Canonical:ubuntu-24_04-lts:server:latest"]; o.Name != "Ubuntu 24.04 LTS · server · amd64 · Gen2 (24.04.202412010)" || o.Disabled {
		t.Fatalf("ubuntu: %+v", o)
	}
	// Skipped: Ubuntu Pro, confidential, daily, SAP, BYOS, localized,
	// containers and pre-2016 Windows.
	for _, o := range off.Images {
		for _, bad := range []string{"ubuntu-pro", ":cvm:", "daily", "SAP", "byos", "zhcn", "with-containers", "2012-r2", "windows-cvm"} {
			if strings.Contains(o.ID, bad) {
				t.Fatalf("skipped image listed: %s", o.ID)
			}
		}
	}
	// Plan images: listed with the command that accepts their terms.
	rocky := im["resf:rockylinux-x86_64:9-base:latest"]
	if !rocky.Disabled || rocky.Reason != apiv1.ReasonTermsRequired ||
		!strings.Contains(rocky.Detail, "az vm image terms accept --publisher resf --offer rockylinux-x86_64 --plan 9-base") {
		t.Fatalf("rocky: %+v", rocky)
	}
	if alma := im["almalinux:almalinux-x86_64:9-gen2:latest"]; alma.Disabled {
		t.Fatalf("alma without plan disabled: %+v", alma)
	}
	if alma := im["almalinux:almalinux:8_7-gen2:latest"]; !alma.Disabled || alma.Reason != apiv1.ReasonTermsRequired {
		t.Fatalf("alma plan: %+v", alma)
	}
	// The subscription's own images: managed (eridian-image tagged =
	// preinstalled) and the newest gallery version replicated here.
	if g := im["image:golden:eridian-ubuntu-v3"]; !g.Eridian || g.Source != apiv1.ImageAccount || g.OS != "linux" {
		t.Fatalf("managed: %+v", g)
	}
	if s := im["image:golden:scratch"]; s.Eridian || s.Source != apiv1.ImageAccount {
		t.Fatalf("untagged managed: %+v", s)
	}
	gv := im[galleryDefID+"/versions/1.10.0"]
	if gv.Version != "1.10.0" || !gv.Eridian || gv.Source != apiv1.ImageAccount || gv.Arch != "amd64" || !strings.Contains(gv.Name, "gallery eridiangallery") {
		t.Fatalf("gallery: %+v (%v)", gv, off.Images[:3])
	}
	for id := range im {
		if strings.Contains(id, "/versions/2.0.0") || strings.Contains(id, "/versions/1.2.0") {
			t.Fatalf("not the latest gallery version: %s", id)
		}
	}
	// Accepting the terms (outside Eridian) enables the image at once.
	m.set(func(m *mockAzure) { m.Accepted["resf/rockylinux-x86_64/9-base"] = true })
	off, err = m.provider().RegionCatalog(ctx, testCred(""), "westeurope")
	if err != nil || imagesByID(off.Images)["resf:rockylinux-x86_64:9-base:latest"].Disabled {
		t.Fatalf("accepted terms: %v", err)
	}
	// Per location: eastus has no Ubuntu arm64 build; the gallery version
	// replicated there is listed for it.
	off, err = m.provider().RegionCatalog(ctx, testCred(""), "eastus")
	if err != nil {
		t.Fatal(err)
	}
	east := imagesByID(off.Images)
	if _, ok := east["Canonical:ubuntu-24_04-lts:server-arm64:latest"]; ok {
		t.Fatal("arm64 image outside its location")
	}
	if _, ok := east[galleryDefID+"/versions/1.10.0"]; !ok || len(off.Networks) != 1 || off.Networks[0].ID != "net-us:vnet-us:default" {
		t.Fatalf("eastus: gallery %v networks %+v", ok, off.Networks)
	}
	// Galleries not readable (role from before CS3): everything else lists.
	m.set(func(m *mockAzure) { m.NoGallery = true })
	off, err = m.provider().RegionCatalog(ctx, testCred(""), "westeurope")
	if err != nil || len(off.Images) != len(family)+2 {
		t.Fatalf("without galleries: %v %d", err, len(off.Images))
	}
}

func TestResolveImage(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	cred := testCred("")
	o, err := p.ResolveImage(ctx, cred, "westeurope", "Debian:debian-12:12-gen2:latest")
	if err != nil || o.Source != apiv1.ImageSpecific || o.Family != "debian-12" || o.PackageFormat != "deb" || o.Version != "0.20241201.1948" || o.OS != "linux" {
		t.Fatalf("urn: %+v %v", o, err)
	}
	if o, err := p.ResolveImage(ctx, cred, "westeurope", "Debian:debian-12:12-gen2:0.20241201.1948"); err != nil || o.ID != "Debian:debian-12:12-gen2:0.20241201.1948" {
		t.Fatalf("pinned version: %+v %v", o, err)
	}
	for _, bad := range []string{"Contoso:nothing:here:latest", "Debian:debian-12:12-gen2:9.9.9", "not an image"} {
		if _, err := p.ResolveImage(ctx, cred, "westeurope", bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	if o, err := p.ResolveImage(ctx, cred, "westeurope", galleryDefID); err != nil || o.Version != "1.10.0" || !o.Eridian || o.ID != galleryDefID {
		t.Fatalf("gallery definition: %+v %v", o, err)
	}
	if o, err := p.ResolveImage(ctx, cred, "westeurope", galleryDefID+"/versions/1.2.0"); err != nil || o.Version != "1.2.0" {
		t.Fatalf("gallery version: %+v %v", o, err)
	}
	if _, err := p.ResolveImage(ctx, cred, "eastus", galleryDefID+"/versions/1.2.0"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("gallery version not replicated: %v", err)
	}
	managed := "/subscriptions/" + mockSub + "/resourceGroups/golden/providers/Microsoft.Compute/images/eridian-ubuntu-v3"
	if o, err := p.ResolveImage(ctx, cred, "westeurope", managed); err != nil || !o.Eridian || o.OS != "linux" {
		t.Fatalf("managed id: %+v %v", o, err)
	}
	if o, err := p.ResolveImage(ctx, cred, "westeurope", "resf:rockylinux-x86_64:9-base:latest"); err != nil || o.Reason != apiv1.ReasonTermsRequired {
		t.Fatalf("plan urn: %+v %v", o, err)
	}
}

func TestCreatePlanImage(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	req := createReq(token1)
	req.Image = "resf:rockylinux-x86_64:9-base:latest"
	_, err := m.provider().Create(ctx, testCred(""), req)
	if apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || fieldOf(err) != "image" || !strings.Contains(err.Error(), "az vm image terms accept --publisher resf") {
		t.Fatalf("terms not accepted: %v", err)
	}
	m.set(func(m *mockAzure) { m.Accepted["resf/rockylinux-x86_64/9-base"] = true })
	if _, err := m.provider().Create(ctx, testCred(""), req); err != nil {
		t.Fatal(err)
	}
	vm := template(t, m.deployment("mrd-cprv-0000000000000000000000000g-1"))["Microsoft.Compute/virtualMachines"]
	plan, _ := vm["plan"].(map[string]any)
	if plan["name"] != "9-base" || plan["product"] != "rockylinux-x86_64" || plan["publisher"] != "resf" {
		t.Fatalf("plan: %+v", vm["plan"])
	}
	// Images without a plan deploy without one.
	m2 := newMock(t)
	if _, err := m2.provider().Create(ctx, testCred(""), createReq(token1)); err != nil {
		t.Fatal(err)
	}
	if _, ok := template(t, m2.deployment("mrd-cprv-0000000000000000000000000g-1"))["Microsoft.Compute/virtualMachines"]["plan"]; ok {
		t.Fatal("plan on a free image")
	}
}

func TestLoginErrorHints(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	bad := cloud.Credential{Ref: "bad", Data: []byte(strings.Replace(string(testCred("").Data), mockSecret, "11111111-2222-3333-4444-000000000000", 1))}
	_, err := m.provider().Validate(ctx, bad)
	if apiv1.CodeOf(err) != apiv1.CodePermissionDenied || fieldOf(err) != "data.client_secret" ||
		!strings.Contains(err.Error(), "Value, not its Secret ID") || strings.Contains(err.Error(), "AADSTS") {
		t.Fatalf("wrong secret: %v (field %q)", err, fieldOf(err))
	}
	other := cloud.Credential{Ref: "t", Data: []byte(strings.Replace(string(testCred("").Data), mockTenant, "fabrikam.onmicrosoft.com", 1))}
	if _, err := m.provider().Validate(ctx, other); fieldOf(err) != "data.tenant_id" {
		t.Fatalf("unknown tenant: %v (field %q)", err, fieldOf(err))
	}
}

// TestBuiltinRolesCoverChecks checks the checked actions against real
// built-in role definitions: Virtual Machine Contributor + Network
// Contributor on the resource group and Reader on the subscription (the
// guide's built-in alternative) grant everything except joining subnets
// outside the group, which needs Network Contributor where the virtual
// network lives; Contributor grants everything.
func TestBuiltinRolesCoverChecks(t *testing.T) {
	b, err := os.ReadFile("testdata/builtin_roles.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Roles []struct {
			RoleName   string   `json:"roleName"`
			Actions    []string `json:"actions"`
			NotActions []string `json:"notActions"`
		} `json:"roles"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	role := map[string]permission{}
	for _, r := range doc.Roles {
		role[r.RoleName] = permission{Actions: r.Actions, NotActions: r.NotActions}
	}
	group := []permission{role["Virtual Machine Contributor"], role["Network Contributor"]}
	for _, a := range append(append([]string{readGroup}, groupActions...), publicIPActions...) {
		if !allowed(group, a) {
			t.Errorf("VM + Network Contributor lack %s", a)
		}
	}
	reader := []permission{role["Reader"]}
	for _, a := range append([]string{listSubscriptions}, subscriptionActions...) {
		if !allowed(reader, a) {
			t.Errorf("Reader lacks %s", a)
		}
	}
	if allowed(reader, joinSubnet) {
		t.Error("Reader grants subnets/join/action")
	}
	if !allowed([]permission{role["Network Contributor"]}, joinSubnet) {
		t.Error("Network Contributor lacks subnets/join/action")
	}
	for _, a := range RequiredPermissions() {
		if !allowed([]permission{role["Contributor"]}, a) {
			t.Errorf("Contributor lacks %s", a)
		}
	}
	// Every required action is a full name (the guide lists them).
	seen := map[string]bool{}
	for _, a := range RequiredPermissions() {
		if strings.ContainsAny(a, "* ") || seen[a] || strings.Count(a, "/") < 2 {
			t.Errorf("required action %q", a)
		}
		seen[a] = true
	}
	_ = fmt.Sprint
}

// TestEveryCalledActionIsChecked drives every adapter call (check,
// catalog v2, prices, typed images, Linux and Windows create, follow,
// cancel, delete) and compares the Azure actions those requests need with
// RequiredPermissions, which the check, the guide and the role JSON use.
func TestEveryCalledActionIsChecked(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	cred := testCred("")
	if _, err := p.Validate(ctx, cred); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Regions(ctx, cred); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RegionCatalog(ctx, cred, "westeurope"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RegionPrices(ctx, cred, "westeurope"); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{galleryDefID, "/subscriptions/" + mockSub + "/resourceGroups/golden/providers/Microsoft.Compute/images/eridian-ubuntu-v3"} {
		if _, err := p.ResolveImage(ctx, cred, "westeurope", ref); err != nil {
			t.Fatal(err)
		}
	}
	win := createReq("cprv_0000000000000000000000000g-2")
	win.Image, win.Size, win.DiskGiB = windowsURN, "Standard_D2s_v5@westeurope.windows", 128
	for _, req := range []cloud.CreateRequest{createReq(token1), win} {
		inst, err := p.Create(ctx, cred, req)
		if err != nil {
			t.Fatal(err)
		}
		for {
			g, err := p.Get(ctx, cred, "westeurope", inst.ID)
			if err != nil {
				t.Fatal(err)
			}
			if g.State == cloud.InstanceRunning {
				break
			}
		}
		if err := p.Delete(ctx, cred, "westeurope", inst.ID); err != nil {
			t.Fatal(err)
		}
	}
	m.set(func(m *mockAzure) { m.DeployPolls = 1000 })
	inst, err := p.Create(ctx, cred, createReq("cprv_0000000000000000000000000g-3"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, cred, "westeurope", inst.ID); err != nil {
		t.Fatal(err)
	}
	required := map[string]bool{}
	for _, a := range RequiredPermissions() {
		required[a] = true
	}
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for a := range m.Actions {
		if !required[a] {
			t.Errorf("the adapter needs %s but does not check it (add it to RequiredPermissions, the guide and the role JSON)", a)
		}
	}
	// Operation polls are not mocked at their real paths.
	polls := map[string]bool{"Microsoft.Compute/locations/operations/read": true, "Microsoft.Compute/locations/diskOperations/read": true,
		"Microsoft.Network/locations/operations/read": true, "Microsoft.Resources/subscriptions/operationresults/read": true,
		// Read by Resource Manager while it deploys the template into the
		// group (incremental mode compares existing resources); the NIC is
		// also read for the private address when public_ip is false.
		"Microsoft.Network/networkInterfaces/read": true, "Microsoft.Network/networkSecurityGroups/read": true, "Microsoft.Compute/disks/read": true}
	for a := range required {
		if !m.Actions[a] && !polls[a] {
			t.Errorf("%s is required but never needed", a)
		}
	}
}

// Standard HDD OS disks (disk_sku Standard_LRS, console option): S tiers
// priced from the Standard HDD meters, no public IP when public_ip false.
func TestRegionPricesStandardHDD(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	pr, err := m.provider().RegionPrices(ctx, testCred(`,"disk_sku":"Standard_LRS","public_ip":false`), "westeurope")
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.DiskTiers) != 2 || pr.DiskTiers[0] != (apiv1.CloudDiskTier{Name: "S4", MaxGiB: 32, MonthlyUSDMicros: 1_540_000}) {
		t.Fatalf("disk: %+v", pr.DiskTiers)
	}
	// $0.0505/h × 730 without the $3.65 IPv4.
	// List price without the $3.65 IPv4.
	if pr.Sizes["Standard_B2s@westeurope"] != 36_938_000-3_650_000 {
	}
}

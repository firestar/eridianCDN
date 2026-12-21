package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
)

func fieldOf(err error) string {
	var ae *apiv1.Error
	if errors.As(err, &ae) {
		return ae.Field
	}
	return ""
}

// TestFirewallCreateAndReuse: the role ports get one managed rule each per
// network, created once and then reused; the instance carries the tags;
// operator rules are never touched.
func TestFirewallCreateAndReuse(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := linuxRequest(testToken)
	req.Bootstrap.Roles = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
	if _, err := p.Create(ctx, testCred(nil), req); err != nil {
		t.Fatal(err)
	}
	b := m.instances()[0].Body
	if b.Tags == nil || strings.Join(b.Tags.Items, ",") != "eridian-node,eridian-agent,eridian-edge,eridian-control" {
		t.Fatalf("tags in insert body: %+v", b.Tags)
	}
	if _, ok := m.instances()[0].Raw["tags"]; !ok {
		t.Fatal("insert body has no tags field")
	}
	m.Mu.Lock()
	peer, edge, user := m.Firewalls["eridian-peer-default"], m.Firewalls["eridian-edge-default"], m.Firewalls["allow-https-edge"]
	_, lookup := m.Firewalls["eridian-lookup-default"]
	m.Mu.Unlock()
	if lookup {
		t.Fatal("lookup rule created for a server without the lookup role")
	}
	for _, c := range []struct {
		fw        mockFirewall
		port, tag string
	}{{peer, "7401", "eridian-agent"}, {edge, "7403", "eridian-edge"}} {
		if c.fw.Direction != "INGRESS" || c.fw.Network != "projects/"+mockProject+"/global/networks/default" ||
			len(c.fw.Allowed) != 1 || c.fw.Allowed[0].IPProtocol != "tcp" || !slices.Equal(c.fw.Allowed[0].Ports, []string{c.port}) ||
			!slices.Equal(c.fw.TargetTags, []string{c.tag}) || !slices.Equal(c.fw.SourceRanges, []string{"0.0.0.0/0"}) ||
			!strings.HasPrefix(c.fw.Description, firewallMarker) {
			t.Fatalf("rule %+v (want tcp:%s -> %s)", c.fw, c.port, c.tag)
		}
	}
	if user.Priority != 900 || user.Allowed[0].Ports[0] != "443" {
		t.Fatalf("operator rule changed: %+v", user)
	}
	// Card PD2: the controller's access rule, from its egress address only.
	m.Mu.Lock()
	ctl := m.Firewalls["eridian-control-default"]
	m.Mu.Unlock()
	if !slices.Equal(ctl.SourceRanges, []string{cloudtest.Egress}) || !slices.Equal(ctl.TargetTags, []string{ControlTag}) ||
		!slices.Equal(ctl.Allowed[0].Ports, []string{"22", "5986", "7405"}) {
		t.Fatalf("control rule: %+v", ctl)
	}
	if m.count("firewalls.insert") != 3 || m.count("subnetworks.get") != 1 {
		t.Fatalf("calls: %v", m.Calls)
	}
	// The next server in the batch: rules are remembered, no API calls.
	if _, err := p.Create(ctx, testCred(nil), func() cloud.CreateRequest {
		r := linuxRequest("cprv_0123456789abcdefghjkmnpqrs-2")
		r.Bootstrap.Roles = req.Bootstrap.Roles
		return r
	}()); err != nil {
		t.Fatal(err)
	}
	if m.count("firewalls.insert") != 3 || m.count("firewalls.get") != 3 {
		t.Fatalf("second create: %v", m.Calls)
	}
	// Another controller (fresh adapter): existing rules are found and
	// reused, never re-created or changed.
	p2 := m.provider()
	r3 := linuxRequest("cprv_0123456789abcdefghjkmnpqrs-3")
	r3.Bootstrap.Roles = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleLookup, apiv1.RoleEdge}
	if _, err := p2.Create(ctx, testCred(nil), r3); err != nil {
		t.Fatal(err)
	}
	if m.count("firewalls.insert") != 4 || m.count("firewalls.get") != 7 {
		t.Fatalf("reuse: %v", m.Calls)
	}
	m.Mu.Lock()
	if m.Firewalls["eridian-lookup-default"].Allowed[0].Ports[0] != "7402" {
		t.Fatalf("lookup rule: %+v", m.Firewalls["eridian-lookup-default"])
	}
	m.Mu.Unlock()
	// The controller's egress address changed: the control rule (Eridian's
	// own) follows it; role rules stay as they are.
	r4 := linuxRequest("cprv_0123456789abcdefghjkmnpqrs-4")
	r4.Control.Sources = []string{"203.0.113.200/32"}
	r4.Bootstrap.Sources = r4.Control.Sources
	if _, err := m.provider().Create(ctx, testCred(nil), r4); err != nil {
		t.Fatal(err)
	}
	m.Mu.Lock()
	moved := m.Firewalls["eridian-control-default"]
	m.Mu.Unlock()
	if m.count("firewalls.patch") != 1 || !slices.Equal(moved.SourceRanges, []string{"203.0.113.200/32"}) {
		t.Fatalf("egress change: %d patches, rule %+v", m.count("firewalls.patch"), moved)
	}

	// A rule created concurrently (alreadyExists) counts as present.
	m2 := newMock(t)
	m2.set(func(m *mockGCP) { m.Fail["firewalls.insert"] = []mockFail{{Status: 409, Reason: "alreadyExists"}} })
	if _, err := m2.provider().Create(ctx, testCred(nil), linuxRequest(testToken)); err != nil {
		t.Fatalf("alreadyExists: %v", err)
	}
	// Missing firewall permissions fail before any instance exists.
	m3 := newMock(t)
	m3.set(func(m *mockGCP) { m.Fail["firewalls.insert"] = []mockFail{{Status: 403, Reason: "forbidden"}} })
	_, err := m3.provider().Create(ctx, testCred(nil), linuxRequest(testToken))
	permanentCode(t, err, apiv1.CodePermissionDenied)
	if m3.count("instances.insert") != 0 {
		t.Fatal("instance created without its firewall rule")
	}
	// Shared VPC: the host project's firewall is left alone.
	m4 := newMock(t)
	sv := linuxRequest(testToken)
	sv.Network = "us-central1:shared-sub"
	if _, err := m4.provider().Create(ctx, testCred(nil), sv); err != nil {
		t.Fatal(err)
	}
	if m4.count("firewalls.get")+m4.count("firewalls.insert") != 0 {
		t.Fatalf("shared VPC: %v", m4.Calls)
	// No roles: the node and control tags, only the control rule.
	m5 := newMock(t)
	nr := linuxRequest(testToken)
	nr.Bootstrap.Roles = nil
	if _, err := m5.provider().Create(ctx, testCred(nil), nr); err != nil {
		t.Fatal(err)
	}
	if got := m5.instances()[0].Body.Tags.Items; !slices.Equal(got, []string{NodeTag, ControlTag}) || m5.count("firewalls.insert") != 1 {
		t.Fatalf("no roles: %v %v", got, m5.Calls)
	}
	}
	// Long network names stay within 63 characters, stably.
	long := strings.Repeat("n", 60)
	if n := firewallName(long, "lookup"); len(n) > 63 || !nameRe.MatchString(n) || n != firewallName(long, "lookup") || n == firewallName(long, "edge") {
		t.Fatalf("long name %q", n)
	}
}

func TestValidateOnePass(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	// Resource Manager and Billing disabled, Compute denied: every
	// problem in one pass, each with an enable command.
	m.set(func(m *mockGCP) {
		m.Disabled["crm"] = true
		m.Disabled["billing"] = true
		m.Fail["projects.get"] = []mockFail{{Status: 403, Reason: "forbidden"}}
	})
	acc, err := p.Validate(ctx, testCred(nil))
	want := "service:cloudresourcemanager.googleapis.com,compute.projects.get,service:cloudbilling.googleapis.com"
	if err != nil || strings.Join(acc.Missing, ",") != want {
		t.Fatalf("missing: %+v %v", acc, err)
	}
	if m.count("testIamPermissions") != 1 || m.count("projects.get") != 1 || m.count("skus") != 1 {
		t.Fatalf("probes: %v", m.Calls)
	}
	help := map[string]apiv1.CloudAccessHelp{}
	for _, h := range acc.Help {
		help[h.Item] = h
	}
	crm := help["service:cloudresourcemanager.googleapis.com"]
	if !strings.Contains(crm.Text, "gcloud services enable cloudresourcemanager.googleapis.com --project "+mockProject) ||
		!strings.HasPrefix(crm.URL, "https://console.cloud.google.com/apis/library/cloudresourcemanager.googleapis.com?project=") {
		t.Fatalf("crm help: %+v", crm)
	}
	if h := help["compute.projects.get"]; !strings.Contains(h.Text, "custom role") {
		t.Fatalf("iam help: %+v", acc.Help)
	}
	// Project override: APIs are named for both projects.
	ov := &account{Credential: Credential{ProjectID: mockProject}, project: "other-proj-2"}
	h := missingHelp(ov, []string{"service:compute.googleapis.com"})
	if len(h) != 1 || !strings.Contains(h[0].Text, "gcloud services enable compute.googleapis.com --project other-proj-2") ||
		!strings.Contains(h[0].Text, "--project "+mockProject) {
		t.Fatalf("override help: %+v", h)
	}
	// Billing not linked.
	m2 := newMock(t)
	m2.set(func(m *mockGCP) { m.Fail["projects.get"] = []mockFail{{Status: 403, Reason: "BILLING_DISABLED"}} })
	acc, _ = m2.provider().Validate(ctx, testCred(nil))
	if !slices.Contains(acc.Missing, "billing:"+mockProject) || !strings.Contains(acc.Help[0].Text, "gcloud billing projects link") {
		t.Fatalf("billing: %+v", acc)
	}
}

func TestZonesCheckedAtValidate(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	// A region typed as a zone fails on its shape, bound to the field.
	_, err := p.Validate(ctx, testCred(map[string]any{"zones": []string{"us-central1"}}))
	permanentCode(t, err, apiv1.CodeFailedPrecondition)
	if fieldOf(err) != "data.zones" || !strings.Contains(err.Error(), "us-central1-a") {
		t.Fatalf("region as zone: %v (field %q)", err, fieldOf(err))
	}
	cases := map[string]string{
		"us-central1-q": "is not a zone of project " + mockProject,
		"us-east1-b":    "is down",
		"us-central1-z": "is deprecated",
	}
	for z, msg := range cases {
		_, err := p.Validate(ctx, testCred(map[string]any{"zones": []string{"us-central1-a", z}}))
		permanentCode(t, err, apiv1.CodeFailedPrecondition)
		if fieldOf(err) != "data.zones" || !strings.Contains(err.Error(), z+" "+msg) {
			t.Fatalf("%s: %v (field %q)", z, err, fieldOf(err))
		}
	}
	if acc, err := p.Validate(ctx, testCred(map[string]any{"zones": []string{"us-central1-a", "europe-west4-a"}})); err != nil || len(acc.Missing) != 0 {
		t.Fatalf("known zones: %+v %v", acc, err)
	}
	// The region list applies the same check.
	_, err = p.Regions(ctx, testCred(map[string]any{"zones": []string{"us-central1-q"}}))
	if fieldOf(err) != "data.zones" {
		t.Fatalf("regions unknown zone: %v", err)
	}
}

func TestRegionsAreEveryZone(t *testing.T) {
	m := newMock(t)
	list, err := m.provider().Regions(context.Background(), testCred(nil))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range list {
		got = append(got, fmt.Sprintf("%s=%s|%s|%v|%s", r.ID, r.Name, r.Geography, r.Available, r.Reason))
	}
	want := []string{
		"europe-west4-a=europe-west4-a · Netherlands|Europe|true|",
		"us-central1-a=us-central1-a · Iowa|North America|true|",
		"us-central1-b=us-central1-b · Iowa|North America|true|",
		"us-central1-z=us-central1-z · Iowa|North America|false|restricted",
		"us-east1-b=us-east1-b · South Carolina|North America|false|restricted",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("regions:\n%s", strings.Join(got, "\n"))
	}
}

func TestRegionCatalogEveryImageProject(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.set(func(m *mockGCP) { m.ImagePage = 2 }) // images.list paged
	p := m.provider()
	o, err := p.RegionCatalog(ctx, testCred(nil), "us-central1-a")
	if err != nil {
		t.Fatal(err)
	}
	if o.PricesIncluded || o.Disk.Type != "pd-balanced" {
		t.Fatalf("offer: %+v", o.Disk)
	}
	imgs := map[string]apiv1.CloudOption{}
	projects := map[string]bool{}
	for _, im := range o.Images {
		imgs[im.ID] = im
		proj, _, _ := strings.Cut(im.ID, ":")
		projects[proj] = true
		if (im.PackageFormat == "" && im.Source == apiv1.ImageOfficial) || im.OS == "" || im.Arch == "" || im.Source == "" {
			t.Errorf("incomplete image %+v", im)
		}
	}
	for _, pr := range PublicImageProjects() {
		if !projects[pr] {
			t.Errorf("no image from %s", pr)
		}
	}
	type want struct{ family, format, arch, os, source string }
	wants := map[string]want{
		"ubuntu-os-cloud:ubuntu-2404-noble-amd64-v20241115":             {"ubuntu-24.04", "deb", "amd64", "linux", "official"},
		"ubuntu-os-cloud:ubuntu-2404-noble-arm64-v20241115":             {"ubuntu-24.04", "deb", "arm64", "linux", "official"},
		"ubuntu-os-cloud:ubuntu-2204-jammy-v20241112":                   {"ubuntu-22.04", "deb", "amd64", "linux", "official"},
		"ubuntu-os-cloud:ubuntu-minimal-2404-noble-amd64-v20241112":     {"ubuntu-24.04", "deb", "amd64", "linux", "official"},
		"ubuntu-os-pro-cloud:ubuntu-pro-2404-noble-amd64-v20241112":     {"ubuntu-24.04", "deb", "amd64", "linux", "official"},
		"debian-cloud:debian-12-bookworm-v20241112":                     {"debian-12", "deb", "amd64", "linux", "official"},
		"debian-cloud:debian-12-bookworm-arm64-v20241112":               {"debian-12", "deb", "arm64", "linux", "official"},
		"rhel-cloud:rhel-9-v20241112":                                   {"rhel-9", "rpm", "amd64", "linux", "official"},
		"rhel-cloud:rhel-9-arm64-v20241112":                             {"rhel-9", "rpm", "arm64", "linux", "official"},
		"rocky-linux-cloud:rocky-linux-9-v20241112":                     {"rocky-9", "rpm", "amd64", "linux", "official"},
		"rocky-linux-cloud:rocky-linux-9-optimized-gcp-arm64-v20241112": {"rocky-9", "rpm", "arm64", "linux", "official"},
		"almalinux-cloud:almalinux-9-v20241112":                         {"almalinux-9", "rpm", "amd64", "linux", "official"},
		"suse-cloud:sles-15-sp6-v20241112":                              {"sles-15", "rpm", "amd64", "linux", "official"},
		"opensuse-cloud:opensuse-leap-15-6-v20241112":                   {"opensuse-leap-15", "rpm", "amd64", "linux", "official"},
		"windows-cloud:windows-server-2016-dc-v20241112":                {"windows-2016", "msi", "amd64", "windows", "official"},
		"windows-cloud:windows-server-2016-dc-core-v20241112":           {"windows-2016-core", "msi", "amd64", "windows", "official"},
		"windows-cloud:windows-server-2019-dc-v20241112":                {"windows-2019", "msi", "amd64", "windows", "official"},
		"windows-cloud:windows-server-2019-dc-core-v20241112":           {"windows-2019-core", "msi", "amd64", "windows", "official"},
		"windows-cloud:windows-server-2022-dc-v20241112":                {"windows-2022", "msi", "amd64", "windows", "official"},
		"windows-cloud:windows-server-2022-dc-core-v20241112":           {"windows-2022-core", "msi", "amd64", "windows", "official"},
		"windows-cloud:windows-server-2025-dc-v20241112":                {"windows-2025", "msi", "amd64", "windows", "official"},
		"windows-cloud:windows-server-2025-dc-core-v20241112":           {"windows-2025-core", "msi", "amd64", "windows", "official"},
		mockProject + ":eridian-agent-v3":                               {"", "", "amd64", "linux", "account"},
		mockProject + ":scratch-image":                                  {"", "", "amd64", "linux", "account"},
		mockProject + ":golden-debian":                                  {"", "deb", "amd64", "linux", "account"},
	}
	for id, w := range wants {
		im, ok := imgs[id]
		if !ok {
			t.Errorf("missing image %s", id)
			continue
		}
		if im.Family != w.family || im.PackageFormat != w.format || im.Arch != w.arch || im.OS != w.os || im.Source != w.source || len(im.Regions) != 0 {
			t.Errorf("%s: %+v want %+v", id, im, w)
		}
	}
	if len(imgs) != len(wants) {
		t.Errorf("images: got %d want %d", len(imgs), len(wants))
	}
	// Excluded: older image of a family, deprecated families, non-LTS
	// Ubuntu, unsupported Windows, obsolete own image.
	for _, id := range []string{"ubuntu-os-cloud:ubuntu-2404-noble-amd64-v20240901", "ubuntu-os-cloud:ubuntu-1804-bionic-v20230601",
		"ubuntu-os-cloud:ubuntu-2410-oracular-amd64-v20241112", "debian-cloud:debian-10-buster-v20240611",
		"windows-cloud:windows-server-2012-r2-dc-v20230414", mockProject + ":eridian-agent-v2"} {
		if _, ok := imgs[id]; ok {
			t.Errorf("%s offered", id)
		}
	}
	if !imgs[mockProject+":eridian-agent-v3"].Eridian || imgs[mockProject+":scratch-image"].Eridian {
		t.Error("eridian-image label")
	}
	if n := imgs["ubuntu-os-pro-cloud:ubuntu-pro-2404-noble-amd64-v20241112"].Name; n != "Ubuntu 24.04 LTS · amd64 (ubuntu-pro-2404-lts-amd64)" {
		t.Errorf("name %q", n)
	}
	if imgs["debian-cloud:debian-12-bookworm-v20241112"].Publisher != "Debian" || imgs["debian-cloud:debian-12-bookworm-v20241112"].Version != "2024-11-12" {
		t.Errorf("publisher/version %+v", imgs["debian-cloud:debian-12-bookworm-v20241112"])
	}
	if m.count("images.list") <= len(PublicImageProjects())+1 {
		t.Errorf("images.list not paged: %d", m.count("images.list"))
	}
	// Networks: the region's subnetworks (special purpose excluded), labelled.
	if len(o.Networks) != 1 || o.Networks[0].ID != netUSC || !strings.Contains(o.Networks[0].Name, "network default") ||
		!slices.Equal(o.Networks[0].Regions, []string{"us-central1-a"}) {
		t.Fatalf("networks: %+v", o.Networks)
	}
	// Public images are listed once for every zone (cached CatalogTTL).
	before := m.count("images.list")
	if _, err := p.RegionCatalog(ctx, testCred(nil), "us-central1-b"); err != nil {
		t.Fatal(err)
	}
	if got := m.count("images.list") - before; got != 2 { // the project's own images only (4 images, 2 per page)
		t.Fatalf("second zone listed images %d times", got)
	}
	// Unknown zone.
	_, err = p.RegionCatalog(ctx, testCred(nil), "us-central1-q")
	permanentCode(t, err, apiv1.CodeNotFound)
}

func TestResolveTypedImage(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	ok := map[string]string{
		"ubuntu-os-cloud:ubuntu-2204-jammy-v20241112":                                                                   "ubuntu-2204-jammy-v20241112",
		"projects/debian-cloud/global/images/debian-12-bookworm-v20241112":                                              "debian-12-bookworm-v20241112",
		"https://www.googleapis.com/compute/v1/projects/rhel-cloud/global/images/rhel-9-v20241112":                      "rhel-9-v20241112",
		"https://compute.googleapis.com/compute/v1/projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64": "ubuntu-2404-noble-amd64-v20241115",
		"projects/windows-cloud/global/images/family/windows-2025-core":                                                 "windows-server-2025-dc-core-v20241112",
		"global/images/scratch-image":                                                                                   "scratch-image",
		"global/images/family/golden":                                                                                   "golden-debian",
		// A deprecated image can still be named explicitly.
		"debian-cloud:debian-10-buster-v20240611": "debian-10-buster-v20240611",
	}
	for ref, name := range ok {
		im, err := p.ResolveImage(ctx, testCred(nil), "us-central1-a", ref)
		if err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
		// scratch-image has no OS hint: format unknown (any Linux package fits).
		if im.ID != ref || im.Source != apiv1.ImageSpecific || !strings.Contains(im.Name, name) || (im.PackageFormat == "") != (name == "scratch-image") {
			t.Fatalf("%s: %+v", ref, im)
		}
	}
	bad := []string{
		"ubuntu-os-cloud:no-such-image",
		"projects/" + mockPrivateProject + "/global/images/secret",
		"projects/debian-cloud/global/images/family/debian-10", // only deprecated images
		"not an image", "projects/x/global/images/y", "https://example.com/compute/v1/projects/debian-cloud/global/images/x/y",
	}
	for _, ref := range bad {
		_, err := p.ResolveImage(ctx, testCred(nil), "us-central1-a", ref)
		permanentCode(t, err, apiv1.CodeInvalidArgument)
		if fieldOf(err) != "image" {
			t.Fatalf("%s: field %q", ref, fieldOf(err))
		}
	}
	// Create accepts the typed reference and boots the resolved image.
	req := linuxRequest(testToken)
	req.Image = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64"
	if _, err := p.Create(ctx, testCred(nil), req); err != nil {
		t.Fatal(err)
	}
	if src := m.instances()[0].Body.Disks[0].InitializeParams.SourceImage; src != "projects/ubuntu-os-cloud/global/images/ubuntu-2404-noble-amd64-v20241115" {
		t.Fatalf("source image %s", src)
	}
}

func TestRegionCatalogEveryMachineType(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	const extra = 1200
	m.set(func(m *mockGCP) {
		m.TypePage = 100
		for i := range extra {
			m.ExtraTypes["us-central1-a"] = append(m.ExtraTypes["us-central1-a"], map[string]any{
				"name": fmt.Sprintf("n2-custom%04d-%d", i, i%64+1), "guestCpus": i%64 + 1, "memoryMb": (i%64 + 1) * 4096, "architecture": "X86_64"})
		}
	})
	p := m.provider()
	o, err := p.RegionCatalog(ctx, testCred(nil), "us-central1-a")
	if err != nil {
		t.Fatal(err)
	}
	sizes := map[string]apiv1.CloudSize{}
	for _, z := range o.Sizes {
		sizes[z.ID] = z
	}
	// 9 fixture types (one obsolete): 13 sizes; every extra type in Linux and Windows.
	if len(sizes) != 13+2*extra {
		t.Fatalf("sizes: %d", len(sizes))
	}
	if n := m.count("machineTypes.list"); n != (extra+9+99)/100 {
		t.Fatalf("pages: %d", n)
	}
	if _, ok := sizes["n1-old-1@us-central1-a"]; ok {
		t.Fatal("obsolete type offered")
	}
	g := sizes["g2-standard-4@us-central1-a"]
	if g.GPUs != 1 || g.GPUModel != "NVIDIA L4" || !g.Accelerated || g.Type != "g2-standard-4" || g.Family != "g2" ||
		g.Name != "g2-standard-4 · G2 accelerator-optimized · 4 vCPU · 16 GiB · 1× NVIDIA L4" {
		t.Fatalf("gpu size: %+v", g)
	}
	if a := sizes["a2-highgpu-1g@us-central1-a.windows"]; a.GPUModel != "NVIDIA A100" || a.OS != "windows" || !strings.HasSuffix(a.Name, "· Windows") {
		t.Fatalf("a2: %+v", a)
	}
	if c := sizes["c4a-standard-1@us-central1-a"]; c.Arch != "arm64" || !c.Disabled || c.Reason != apiv1.ReasonUnavailable {
		t.Fatalf("c4a (Arm from the API, Hyperdisk only): %+v", c)
	}
	for _, id := range []string{"c4a-standard-1@us-central1-a.windows", "t2a-standard-2@us-central1-a.windows", "e2-medium@us-central1-a.windows"} {
		if _, ok := sizes[id]; ok {
			t.Fatalf("%s offered (Arm or shared core)", id)
		}
	}
	if s := sizes["e2-medium@us-central1-a"]; !strings.Contains(s.Name, "(shared)") || s.Disabled {
		t.Fatalf("shared: %+v", s)
	}

	// Prices: one SKU download for every zone; GPU types include the GPU,
	// a GPU without a list price leaves the type unpriced.
	pr, err := p.RegionPrices(ctx, testCred(nil), "us-central1-a")
	if err != nil {
		t.Fatal(err)
	}
	skus := m.count("skus")
	if _, err := p.RegionPrices(ctx, testCred(nil), "us-central1-b"); err != nil || m.count("skus") != skus {
		t.Fatalf("price book reused: %v %d->%d", err, skus, m.count("skus"))
	}
	wantPrice := map[string]int64{
		"g2-standard-4@us-central1-a":         513_920_000, // (4×0.024 + 16×0.003 + 1×0.56) × 730
		"g2-standard-4@us-central1-a.windows": 648_240_000, // + 4 × 0.046 × 730
		"n2-standard-2@us-central1-a":         70_896_140,
		"e2-medium@us-central1-a":             24_459_169,
		"t2a-standard-2@us-central1-a":        60_006_000,
	}
	for id, w := range wantPrice {
		if pr.Sizes[id] != w {
			t.Errorf("%s: %d want %d", id, pr.Sizes[id], w)
		}
	}
	for _, id := range []string{"a2-highgpu-1g@us-central1-a", "c4-standard-2@us-central1-a"} {
		if _, ok := pr.Sizes[id]; ok {
			t.Errorf("%s priced without a list price", id)
		}
	}
	if pr.DiskPerGiB != 100_000 {
		t.Errorf("disk %d", pr.DiskPerGiB)
	}

	// machine_types stays an optional allow-list.
	o, err = p.RegionCatalog(ctx, testCred(map[string]any{"machine_types": []string{"g2-standard-4"}}), "us-central1-a")
	if err != nil || len(o.Sizes) != 2 {
		t.Fatalf("allow-list: %d %v", len(o.Sizes), err)
	}
}

func TestSKUFamilies(t *testing.T) {
	pb := newPriceBook()
	for _, d := range []struct{ desc, group, unit, price string }{
		{"Compute optimized Core running in Americas", "CPU", "h", "0.03398"},
		{"Memory-optimized Instance Ram running in Americas", "RAM", "GiBy.h", "0.0058"},
		{"Nvidia H100 80GB GPU running in Americas", "GPU", "h", "9.8"},
		{"Nvidia Tesla A100 GPU running in Americas", "GPU", "h", "2.9"},
	} {
		var s sku
		raw := mockSKU(d.desc, "Compute", d.group, "OnDemand", americas, d.unit, d.price)
		b, _ := json.Marshal(raw)
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		pb.add(s)
	}
	if pb.core["c2"]["us-central1"] == nil || pb.ram["m1"]["us-central1"] == nil {
		t.Fatalf("aliases: %v %v", pb.core, pb.ram)
	}
	if pb.gpu[gpuKey("nvidia-h100-80gb")]["us-central1"] == nil || pb.gpu[gpuKey("nvidia-tesla-a100")]["us-central1"] == nil {
		t.Fatalf("gpu keys: %v", pb.gpu)
	}
	if gpuKey("nvidia-h100-mega-80gb") != gpuKey("Nvidia H100 80GB Mega GPU") {
		t.Fatal("gpu key order")
	}
}

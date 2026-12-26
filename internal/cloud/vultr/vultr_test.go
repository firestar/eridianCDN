package vultr

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/vultr/vultrmock"
)

func reasonOf(err error) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Details["reason"]
	}
	return ""
}

func createReq(token string, roles ...apiv1.Role) cloud.CreateRequest {
	if len(roles) == 0 {
		roles = []apiv1.Role{apiv1.RoleAgent}
	}
	return cloud.CreateRequest{Token: token, Name: "vultr-ewr-" + strings.ReplaceAll(token, "_", "-"), Region: "ewr", Image: "2284",
		Size: "vc2-1c-2gb", Network: PublicNetwork, DiskGiB: 10, Tags: map[string]string{"eridian-provision": "cp_1", "eridian-server": "s1"},
		Bootstrap: cloudtest.Bootstrap("node-1", roles...), Control: cloudtest.Control}
}

func TestCredential(t *testing.T) {
	p := newMock(t).provider()
	for _, data := range []string{`not json`, `{"api_token":"` + vultrmock.Key + `","extra":1}`, `{"api_token":"short"}`, `{"api_token":"lowercase0000000000000000000000000ab"}`} {
		_, err := p.Validate(context.Background(), cloud.Credential{Ref: "v", Data: []byte(data)})
		if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) {
			t.Errorf("%s: %v", data, err)
		}
		if strings.Contains(err.Error(), "lowercase000") || strings.Contains(err.Error(), "short") && strings.Contains(data, "short") && strings.Contains(err.Error(), `"short"`) {
			t.Errorf("value in error: %v", err)
		}
	}
	var e *apiv1.Error
	_, err := p.Validate(context.Background(), cloud.Credential{Ref: "v", Data: []byte(`{"api_token":"short"}`)})
	if !errors.As(err, &e) || e.Field != "data.api_token" {
		t.Fatalf("field: %v", err)
	}
}

func TestValidate(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	acc, err := p.Validate(ctx, testCred())
	if err != nil || len(acc.Missing) != 0 || acc.ProviderAccount != "Mock Vultr account" {
		t.Fatalf("validate: %+v %v", acc, err)
	}
	if !slices.Contains(acc.Unverified, unverifiedCreate) {
		t.Fatalf("deploying must be reported unverified: %v", acc.Unverified)
	}
	// The write probe made a free firewall group and removed it again.
	if m.Count("firewalls.create") != 1 || m.Count("firewalls.delete") != 1 || len(m.GroupList()) != 0 || m.Count("instances.create") != 0 {
		t.Fatalf("write probe: groups %v creates %d", m.GroupList(), m.Count("instances.create"))
	}
	// A user without the provisioning and firewall ACLs.
	m.Set(func(s *vultrmock.Server) { s.ACLs = []string{"subscriptions_view", "subscriptions"} })
	acc, err = p.Validate(ctx, testCred())
	if err != nil || !slices.Equal(acc.Missing, []string{"acl:provisioning", "acl:firewall"}) || len(acc.Help) != 2 {
		t.Fatalf("missing ACLs: %+v %v", acc, err)
	}
	m.Set(func(s *vultrmock.Server) { s.ACLs = nil })
	if acc, err = p.Validate(ctx, testCred()); err != nil || len(acc.Missing) != 0 || len(acc.Unverified) != 2 {
		t.Fatalf("no ACL list: %+v %v", acc, err)
	}
	// Firewall write refused.
	m.Set(func(s *vultrmock.Server) {
		s.Fail["firewalls.create"] = []vultrmock.Fail{{Status: 403, Message: "Unauthorized"}}
	})
	if acc, err = p.Validate(ctx, testCred()); err != nil || !slices.Contains(acc.Missing, "acl:firewall") {
		t.Fatalf("firewall denied: %+v %v", acc, err)
	}
	// Key refused because of the caller's address.
	m.Set(func(s *vultrmock.Server) { s.RefuseIP = true })
	_, err = p.Validate(ctx, testCred())
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) || reasonOf(err) != ReasonIPNotAllowed ||
		!strings.Contains(err.Error(), "Access Control") {
		t.Fatalf("ip refused: %v", err)
	}
	// Bad key.
	m.Set(func(s *vultrmock.Server) { s.RefuseIP = false })
	bad := cloud.Credential{Ref: "v", Data: []byte(`{"api_token":"WRONGKEY` + strings.Repeat("0", 26) + `AB"}`)}
	_, err = p.Validate(ctx, bad)
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) || reasonOf(err) != ReasonBadKey {
		t.Fatalf("bad key: %v", err)
	}
	if strings.Contains(err.Error(), "WRONGKEY") || strings.Contains(m.log.String(), vultrmock.Key) || strings.Contains(m.log.String(), "WRONGKEY") {
		t.Fatalf("key leaked: %v / %s", err, m.log.String())
	}
}

func TestRegionCatalog(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	regs, err := p.Regions(ctx, testCred())
	if err != nil || len(regs) != 33 || regs[0].ID != "ams" || regs[0].Name != "Amsterdam (NL)" || regs[0].Geography != "Europe" {
		t.Fatalf("regions: %d %+v %v", len(regs), regs[:1], err)
	}
	m.Set(func(s *vultrmock.Server) { s.SoldOut["sao/vc2-1c-2gb"] = true })
	o, err := p.RegionCatalog(ctx, testCred(), "sao")
	if err != nil || !o.PricesIncluded || o.Currency != "USD" || len(o.Sizes) == 0 {
		t.Fatalf("catalog: %v", err)
	}
	sizes := map[string]apiv1.CloudSize{}
	for _, z := range o.Sizes {
		sizes[z.ID] = z
		if strings.HasSuffix(z.ID, "-free") || strings.HasSuffix(z.ID, "-v6") || strings.HasPrefix(z.ID, "vcg-") || strings.HasPrefix(z.ID, "vx1-") {
			t.Errorf("offered %s", z.ID)
		}
		if z.Arch != "amd64" || z.IncludedDiskGiB <= 0 || z.IncludedTrafficBytes == nil || z.MonthlyUSDMicros <= 0 {
			t.Errorf("size %+v", z)
		}
	}
	// location_cost: vc2-1c-1gb is $5 but $7.50 in São Paulo; 1 TB traffic.
	z := sizes["vc2-1c-1gb"]
	if z.MonthlyUSDMicros != 7_500_000 || z.IncludedDiskGiB != 25 || *z.IncludedTrafficBytes != 1024*GiB || z.MemoryMiB != 1024 || z.VCPU != 1 {
		t.Fatalf("vc2-1c-1gb in sao: %+v", z)
	}
	if s := sizes["vc2-1c-2gb"]; !s.Disabled || s.Reason != apiv1.ReasonUnavailable || !strings.Contains(s.Detail, "sold out") {
		t.Fatalf("sold out plan: %+v", s)
	}
	if o.Disk.MaxGiB < 25 {
		t.Fatalf("disk %+v", o.Disk)
	}
	ewr, err := p.RegionCatalog(ctx, testCred(), "ewr")
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range ewr.Sizes {
		if z.ID == "vc2-1c-1gb" && z.MonthlyUSDMicros != 5_000_000 {
			t.Fatalf("base price: %+v", z)
		}
	}
	images := map[string]apiv1.CloudOption{}
	for _, im := range o.Images {
		images[im.Name] = im
		if strings.Contains(im.Name, "Windows") || strings.Contains(im.Name, "BSD") || im.OS != "linux" {
			t.Errorf("image %+v", im)
		}
	}
	for name, want := range map[string][2]string{"Ubuntu 24.04 LTS x64": {"ubuntu-24.04", "deb"}, "Debian 12 x64 (bookworm)": {"debian-12", "deb"},
		"Rocky Linux 9 x64": {"rocky-9", "rpm"}, "AlmaLinux 9 x64": {"almalinux-9", "rpm"}, "CentOS 9 Stream x64": {"", "rpm"}, "Ubuntu 26.04 LTS x64": {"", "deb"}} {
		im, ok := images[name]
		if !ok || im.Family != want[0] || im.PackageFormat != want[1] || im.Disabled || im.Source != apiv1.ImageOfficial {
			t.Errorf("%s: %+v", name, im)
		}
	}
	if im := images["Alpine Linux 3.22 x64"]; !im.Disabled || im.Reason != apiv1.ReasonNoPackage {
		t.Errorf("alpine: %+v", im)
	}
	if im, err := p.ResolveImage(ctx, testCred(), "ewr", "2284"); err != nil || im.Family != "ubuntu-24.04" {
		t.Fatalf("resolve: %+v %v", im, err)
	}
	for _, ref := range []string{"501", "abc", "99999"} { // Windows, not a number, unknown
		if _, err := p.ResolveImage(ctx, testCred(), "ewr", ref); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
			t.Errorf("resolve %s: %v", ref, err)
		}
	}
	if pr, err := p.RegionPrices(ctx, testCred(), "sao"); err != nil || pr.Sizes["vc2-1c-1gb"] != 7_500_000 {
		t.Fatalf("prices: %v %v", pr.Sizes["vc2-1c-1gb"], err)
	}
	c, err := p.Catalog(ctx, testCred())
	if err != nil || len(c.Regions) != 33 || len(c.Images) == 0 {
		t.Fatalf("v1 catalog: %v", err)
	}
	ids := map[string]bool{}
	for _, z := range c.Sizes {
		if ids[z.ID] {
			t.Fatalf("duplicate v1 size %s", z.ID)
		}
		ids[z.ID] = true
	}
	if !ids["vc2-1c-1gb@sao"] {
		t.Fatalf("v1 catalog has no regional price entry for sao")
	}
}

func TestCreateFirewallAttachedAtCreate(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := createReq("cp_1-1", apiv1.RoleAgent, apiv1.RoleEdge)
	req.Web = true
	inst, err := p.Create(ctx, testCred(), req)
	if err != nil || inst.State != cloud.InstancePending || inst.Address != "" {
		t.Fatalf("create: %+v %v", inst, err)
	}
	list := m.List()
	if len(list) != 1 {
		t.Fatalf("instances %d", len(list))
	}
	in := list[0]
	if in.FirewallGroupID == "" || in.CreatedWithoutFirewall || !in.EnableIPv6 || in.Backups != "disabled" || in.Plan != "vc2-1c-2gb" || in.OSID != 2284 {
		t.Fatalf("instance %+v", in)
	}
	if !slices.Contains(in.Tags, "eridian-token=cp_1-1") || !slices.Contains(in.Tags, "eridian-provision=cp_1") {
		t.Fatalf("tags %v", in.Tags)
	}
	if !strings.Contains(in.UserData, cloud.BootstrapUser) || strings.Contains(m.log.String(), in.UserData[:40]) {
		t.Fatalf("user data not delivered or logged")
	}
	groups := m.GroupList()
	if len(groups) != 1 || groups[0].ID != in.FirewallGroupID || groups[0].Description != "eridian-nodes agent+edge web" {
		t.Fatalf("groups %+v", groups)
	}
	got := ruleSet(groups[0].Rules)
	want := []string{
		"v4 tcp 22 198.51.100.7/32", "v4 tcp 7405 198.51.100.7/32",
		"v4 tcp 7401 0.0.0.0/0", "v6 tcp 7401 ::/0", "v4 tcp 7403 0.0.0.0/0", "v6 tcp 7403 ::/0",
		"v4 tcp 80 0.0.0.0/0", "v6 tcp 80 ::/0", "v4 tcp 443 0.0.0.0/0", "v6 tcp 443 ::/0"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("rules\n got %v\nwant %v", got, want)
	}
	// A server without the edge role gets no 80/443 even with open_web,
	// and its own group.
	req2 := createReq("cp_1-2", apiv1.RoleAgent)
	req2.Web = true
	if _, err := p.Create(ctx, testCred(), req2); err != nil {
		t.Fatal(err)
	}
	g2 := m.GroupList()[1]
	if g2.Description != "eridian-nodes agent" || slices.ContainsFunc(g2.Rules, func(r vultrmock.Rule) bool { return r.Port == "80" || r.Port == "53" }) {
		t.Fatalf("agent group %+v", g2)
	}
	// The controller's egress changes (IPv4 and IPv6): the shared group
	// follows; an operator's rule in it stays.
	m.Set(func(s *vultrmock.Server) {
		g := s.Groups[g2.ID]
		g.Rules = append(g.Rules, vultrmock.Rule{ID: 999, Action: "accept", IPType: "v4", Protocol: "tcp", Port: "9100", Subnet: "192.0.2.0", SubnetSize: 24, Notes: "monitoring"})
	})
	p2 := m.provider() // a restarted controller: no cache
	req3 := createReq("cp_1-3", apiv1.RoleAgent)
	req3.Control = cloud.ControlAccess{Sources: []string{"203.0.113.9/32", "2001:db8:1::/48"}, ControlPort: apiv1.DefaultNodeControlPort}
	if _, err := p2.Create(ctx, testCred(), req3); err != nil {
		t.Fatal(err)
	}
	if n := len(m.GroupList()); n != 2 {
		t.Fatalf("groups %d (one per need, shared)", n)
	}
	got = ruleSet(m.GroupList()[1].Rules)
	want = []string{"v4 tcp 22 203.0.113.9/32", "v4 tcp 7405 203.0.113.9/32", "v6 tcp 22 2001:db8:1::/48", "v6 tcp 7405 2001:db8:1::/48",
		"v4 tcp 7401 0.0.0.0/0", "v6 tcp 7401 ::/0", "v4 tcp 9100 192.0.2.0/24"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("after egress change\n got %v\nwant %v", got, want)
	}
	// No egress address: nothing is created.
	req4 := createReq("cp_1-4")
	req4.Control = cloud.ControlAccess{}
	if _, err := p.Create(ctx, testCred(), req4); !cloud.IsPermanent(err) || m.Created() != 3 {
		t.Fatalf("no egress: %v", err)
	}
}

func ruleSet(rules []vultrmock.Rule) []string {
	var out []string
	for _, r := range rules {
		out = append(out, fmt.Sprintf("%s %s %s %s/%d", r.IPType, r.Protocol, r.Port, r.Subnet, r.SubnetSize))
	}
	slices.Sort(out)
	return out
}

func TestCreateIdempotentByToken(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := createReq("cp_2-1")
	a, err := p.Create(ctx, testCred(), req)
	if err != nil {
		t.Fatal(err)
	}
	// A retry returns the same server.
	b, err := p.Create(ctx, testCred(), req)
	if err != nil || b.ID != a.ID || m.Created() != 1 {
		t.Fatalf("retry: %v %v created %d", b, err, m.Created())
	}
	if f, err := p.Find(ctx, testCred(), "ewr", "cp_2-1"); err != nil || f == nil || f.ID != a.ID {
		t.Fatalf("find: %v %v", f, err)
	}
	if f, err := p.Find(ctx, testCred(), "ams", "cp_2-1"); err != nil || f != nil {
		t.Fatalf("find in another region: %v %v", f, err)
	}
	// A lost create answer: the instance exists, the caller gets it.
	m.Set(func(s *vultrmock.Server) { s.Lose["instances.create"] = 1 })
	c, err := p.Create(ctx, testCred(), createReq("cp_2-2"))
	if err != nil || c.ID == "" || m.Created() != 2 {
		t.Fatalf("lost answer: %+v %v created %d", c, err, m.Created())
	}
	// A lost answer while the list does not show the new server yet: a
	// retryable error, and the retry finds it (no second server).
	m.Set(func(s *vultrmock.Server) { s.Lose["instances.create"] = 1; s.ListLag = 1 })
	_, err = p.Create(ctx, testCred(), createReq("cp_2-3"))
	if err == nil || cloud.IsPermanent(err) {
		t.Fatalf("lost answer, list behind: %v", err)
	}
	m.Set(func(s *vultrmock.Server) { s.ListLag = 0 })
	d, err := p.Create(ctx, testCred(), createReq("cp_2-3"))
	if err != nil || m.Created() != 3 || d.ID != m.List()[2].ID {
		t.Fatalf("retry after lost answer: %v created %d", err, m.Created())
	}
	// Concurrent calls with one token make one server.
	var wg sync.WaitGroup
	ids := make([]string, 8)
	errs := make([]error, 8)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			in, err := p.Create(ctx, testCred(), createReq("cp_2-4"))
			ids[i], errs[i] = in.ID, err
		}(i)
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("concurrent %d: %s %v", i, ids[i], errs[i])
		}
	}
	if m.Created() != 4 {
		t.Fatalf("concurrent creates made %d servers", m.Created()-3)
	}
	// Another controller process created a server for the token which the
	// list did not show yet: the second one is deleted, the oldest kept.
	other := m.provider()
	// Hidden from two list calls: the other process's own check after its
	// create, and this process's lookup before creating.
	m.Set(func(s *vultrmock.Server) { s.ListLag = 2 })
	first, err := other.Create(ctx, testCred(), createReq("cp_2-5"))
	m.Set(func(s *vultrmock.Server) { s.ListLag = 0 })
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.Create(ctx, testCred(), createReq("cp_2-5"))
	if err != nil || got.ID != first.ID {
		t.Fatalf("duplicate kept: %v %v (first %s)", got, err, first.ID)
	}
	live := 0
	for _, in := range m.List() {
		if slices.Contains(in.Tags, "eridian-token=cp_2-5") {
			live++
		}
	}
	if live != 1 || m.Created() != 6 || m.Count("instances.delete") != 1 {
		t.Fatalf("one token, %d servers (created %d)", live, m.Created())
	}
}

func TestCreateErrors(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	// Sold out: refused before anything is created.
	m.Set(func(s *vultrmock.Server) { s.SoldOut["ewr/vc2-1c-2gb"] = true })
	_, err := p.Create(ctx, testCred(), createReq("cp_3-1"))
	if apiv1.CodeOf(err) != apiv1.CodeUnavailable || !cloud.IsPermanent(err) || reasonOf(err) != ReasonSoldOut || m.Count("instances.create") != 0 {
		t.Fatalf("sold out: %v", err)
	}
	// Sold out between the check and the create (Vultr's answer).
	m.Set(func(s *vultrmock.Server) {
		delete(s.SoldOut, "ewr/vc2-1c-2gb")
		s.Fail["instances.create"] = []vultrmock.Fail{{Status: 400, Message: "Plan is not available in the selected location."}}
	})
	if _, err = p.Create(ctx, testCred(), createReq("cp_3-1")); !cloud.IsPermanent(err) || reasonOf(err) != ReasonSoldOut {
		t.Fatalf("sold out at create: %v", err)
	}
	// Account limit.
	m.Set(func(s *vultrmock.Server) { s.InstanceLimit = 1 })
	if _, err = p.Create(ctx, testCred(), createReq("cp_3-2")); err != nil {
		t.Fatal(err)
	}
	_, err = p.Create(ctx, testCred(), createReq("cp_3-3"))
	if apiv1.CodeOf(err) != apiv1.CodeResourceExhausted || !cloud.IsPermanent(err) || reasonOf(err) != ReasonLimit || !strings.Contains(err.Error(), "maximum number") {
		t.Fatalf("limit: %v", err)
	}
	m.Set(func(s *vultrmock.Server) { s.InstanceLimit = 0 })
	// Rate limited once: retried (POST too: 429 means nothing was done).
	m.Set(func(s *vultrmock.Server) {
		s.Fail["instances.create"] = []vultrmock.Fail{{Status: 429, Message: "Rate limit reached"}}
	})
	if _, err = p.Create(ctx, testCred(), createReq("cp_3-4")); err != nil {
		t.Fatalf("rate limit once: %v", err)
	}
	// Rate limited throughout: retryable.
	m.Set(func(s *vultrmock.Server) {
		for i := 0; i < 10; i++ {
			s.Fail["instances.list"] = append(s.Fail["instances.list"], vultrmock.Fail{Status: 429, Message: "Rate limit reached"})
		}
	})
	_, err = p.Create(ctx, testCred(), createReq("cp_3-5"))
	if apiv1.CodeOf(err) != apiv1.CodeResourceExhausted || cloud.IsPermanent(err) || reasonOf(err) != ReasonRateLimited {
		t.Fatalf("rate limited: %v", err)
	}
	m.Set(func(s *vultrmock.Server) { s.Fail["instances.list"] = nil })
	// Server errors are retryable; bad input is permanent.
	m.Set(func(s *vultrmock.Server) {
		s.Fail["instances.create"] = []vultrmock.Fail{{Status: 500, Message: "Internal error"}}
	})
	if _, err = p.Create(ctx, testCred(), createReq("cp_3-6")); err == nil || cloud.IsPermanent(err) {
		t.Fatalf("500: %v", err)
	}
	for _, mut := range []func(r *cloud.CreateRequest){
		func(r *cloud.CreateRequest) { r.Size = "vc2-1c-0.5gb-free" },
		func(r *cloud.CreateRequest) { r.Size = "vc2-1c-0.5gb-v6" },
		func(r *cloud.CreateRequest) { r.Size = "vx1-c-2c-4g" },
		func(r *cloud.CreateRequest) { r.Image = "501" },
		func(r *cloud.CreateRequest) { r.Network = "vpc-1" },
		func(r *cloud.CreateRequest) { r.Region = "EWR!" },
	} {
		r := createReq("cp_3-7")
		mut(&r)
		if _, err := p.Create(ctx, testCred(), r); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || !cloud.IsPermanent(err) {
			t.Errorf("%+v: %v", r.Size+" "+r.Image+" "+r.Network, err)
		}
	}
	if strings.Contains(m.log.String(), vultrmock.Key) {
		t.Fatal("key in log")
	}
}

func TestGetDeleteClear(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	in, err := p.Create(ctx, testCred(), createReq("cp_4-1"))
	if err != nil {
		t.Fatal(err)
	}
	g, err := p.Get(ctx, testCred(), "ewr", in.ID)
	if err != nil || g == nil || g.State != cloud.InstanceRunning || g.Address == "" || !g.Public {
		t.Fatalf("get: %+v %v", g, err)
	}
	if err := p.ClearBootstrap(ctx, testCred(), "ewr", in.ID); err != nil {
		t.Fatal(err)
	}
	cur := m.List()[0]
	if cur.UserData != clearedUserData || cur.Reinstalls != 0 || strings.Contains(cur.UserData, "ssh-ed25519") {
		t.Fatalf("user data after clear: %+v", cur)
	}
	m.Set(func(s *vultrmock.Server) { s.Instances[in.ID].Power = "stopped" })
	if g, _ = p.Get(ctx, testCred(), "ewr", in.ID); g.State != cloud.InstanceTerminated {
		t.Fatalf("stopped: %+v", g)
	}
	if err := p.Delete(ctx, testCred(), "ewr", in.ID); err != nil {
		t.Fatal(err)
	}
	if len(m.List()) != 0 {
		t.Fatal("not deleted")
	}
	// Deleting a missing server succeeds; getting it is nil.
	if err := p.Delete(ctx, testCred(), "ewr", in.ID); err != nil {
		t.Fatalf("delete missing: %v", err)
	}
	if g, err := p.Get(ctx, testCred(), "ewr", in.ID); g != nil || err != nil {
		t.Fatalf("get missing: %v %v", g, err)
	}
	if err := p.ClearBootstrap(ctx, testCred(), "ewr", in.ID); err != nil {
		t.Fatalf("clear missing: %v", err)
	}
	// The shared firewall group is kept.
	if len(m.GroupList()) != 1 {
		t.Fatal("firewall group removed with the server")
	}
	// The group deleted by hand: the cached ID is dropped after the
	// refused create, and the next create makes the group again.
	m.Set(func(s *vultrmock.Server) {
		for id := range s.Groups {
			delete(s.Groups, id)
		}
	})
	if _, err := p.Create(ctx, testCred(), createReq("cp_4-2")); err == nil {
		t.Fatal("create with a vanished group succeeded")
	}
	if _, err := p.Create(ctx, testCred(), createReq("cp_4-2")); err != nil || len(m.GroupList()) != 1 {
		t.Fatalf("create after group removed by hand: %v (groups %d)", err, len(m.GroupList()))
	}
	if err := p.Delete(ctx, testCred(), "ewr", "../x"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad id: %v", err)
	}
}

// TestSetupIsNotAHalt (card B8, real Vultr): a new instance reports
// active, power_status stopped, server_status installingbooting while
// Vultr sets it up. That is pending, not terminated (the engine used to
// fail the server as "stopped before the controller could install it"),
// and a delete then answers 409 "Server is currently locked", which is
// retried, not permanent.
func TestSetupIsNotAHalt(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.Set(func(s *vultrmock.Server) { s.SetupGets = 2 })
	p := m.provider()
	in, err := p.Create(ctx, testCred(), createReq("cp_5-1"))
	if err != nil {
		t.Fatal(err)
	}
	g, err := p.Get(ctx, testCred(), "ewr", in.ID)
	if err != nil || g == nil || g.State != cloud.InstancePending {
		t.Fatalf("during setup: %+v %v", g, err)
	}
	err = p.Delete(ctx, testCred(), "ewr", in.ID)
	if apiv1.CodeOf(err) != apiv1.CodeUnavailable || cloud.IsPermanent(err) || len(m.List()) != 1 {
		t.Fatalf("delete while locked: %v (permanent %v)", err, cloud.IsPermanent(err))
	}
	err = nil
	for i := 0; i < 6 && err == nil && g.State == cloud.InstancePending; i++ {
		g, err = p.Get(ctx, testCred(), "ewr", in.ID)
	}
	if err != nil || g.State != cloud.InstanceRunning || g.Address == "" {
		t.Fatalf("after setup: %+v %v", g, err)
	}
	if err := p.Delete(ctx, testCred(), "ewr", in.ID); err != nil || len(m.List()) != 0 {
		t.Fatalf("delete after setup: %v", err)
	}
}

func TestNameserverFirewall(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	in, err := p.Create(ctx, testCred(), createReq("cp_5-1", apiv1.RoleAgent, apiv1.RoleLookup))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Get(ctx, testCred(), "ewr", in.ID); err != nil { // activate: address
		t.Fatal(err)
	}
	srv := cloud.NameserverServer{Region: "ewr", InstanceID: in.ID, Network: PublicNetwork, Token: "cp_5-1", Name: "node-1", OS: "linux"}
	before := m.List()[0].FirewallGroupID
	acc, err := p.NameserverFirewall(ctx, testCred(), srv, true)
	if err != nil || len(acc.Entries) != 2 || acc.Address == "" || acc.AddressFixed || acc.AddressLost != "replaced" {
		t.Fatalf("open: %+v %v", acc, err)
	}
	after := m.List()[0].FirewallGroupID
	var dns vultrmock.Group
	for _, g := range m.GroupList() {
		if g.ID == after {
			dns = g
		}
	}
	if after == before || dns.Description != "eridian-nodes agent+lookup dns" {
		t.Fatalf("moved to %q", dns.Description)
	}
	got := ruleSet(dns.Rules)
	for _, w := range []string{"v4 udp 53 0.0.0.0/0", "v6 udp 53 ::/0", "v4 tcp 53 0.0.0.0/0", "v6 tcp 53 ::/0", "v4 tcp 22 198.51.100.7/32", "v4 tcp 7402 0.0.0.0/0"} {
		if !slices.Contains(got, w) {
			t.Fatalf("dns group lacks %s: %v", w, got)
		}
	}
	// Idempotent.
	if acc, err = p.NameserverFirewall(ctx, testCred(), srv, true); err != nil || len(acc.Entries) != 2 || m.List()[0].FirewallGroupChanges != 1 {
		t.Fatalf("open again: %+v %v", acc, err)
	}
	// Close: back to the group without 53.
	if acc, err = p.NameserverFirewall(ctx, testCred(), srv, false); err != nil || len(acc.Entries) != 0 || m.List()[0].FirewallGroupID != before {
		t.Fatalf("close: %+v %v", acc, err)
	}
	// A reserved IP makes the address fixed.
	m.Set(func(s *vultrmock.Server) {
		s.Reserved = append(s.Reserved, vultrmock.ReservedIP{Subnet: s.Instances[in.ID].MainIP, InstanceID: in.ID, Region: "ewr"})
	})
	if acc, err = p.NameserverFirewall(ctx, testCred(), srv, true); err != nil || !acc.AddressFixed {
		t.Fatalf("reserved: %+v %v", acc, err)
	}
	// A server in an operator's group is left alone.
	own := m.AddGroup("my rules")
	m.Set(func(s *vultrmock.Server) { s.Instances[in.ID].FirewallGroupID = own })
	if acc, err = p.NameserverFirewall(ctx, testCred(), srv, true); err != nil || acc.Note == "" || len(acc.Entries) != 0 || m.List()[0].FirewallGroupID != own {
		t.Fatalf("operator group: %+v %v", acc, err)
	}
}

func TestFirewallPlan(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := cloud.FirewallRequest{Region: "ewr", Network: PublicNetwork, Roles: []apiv1.Role{apiv1.RoleEdge}, Control: cloudtest.Control, Web: true, Nameserver: true}
	plan, err := p.FirewallPlan(ctx, testCred(), req)
	if err != nil || plan.Validate() != nil || plan.Lifetime != apiv1.FirewallKept {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	purposes := map[string]int{}
	for _, e := range plan.Entries {
		purposes[e.Purpose]++
		if e.Kind != apiv1.CloudFirewallObject || e.Action != apiv1.CloudFirewallCreate {
			t.Errorf("entry %+v", e)
		}
		if e.Purpose == apiv1.FirewallPurposeController && (e.Public || !slices.Equal(e.Sources, []string{cloudtest.Egress}) || !slices.Equal(e.Ports, []int{22, 7405})) {
			t.Errorf("controller entry %+v", e)
		}
		if e.Purpose == apiv1.FirewallPurposeWeb && (!e.Public || !slices.Contains(e.Sources, apiv1.AnyIPv6)) {
			t.Errorf("web entry %+v", e)
		}
	}
	// controller, edge port, web, udp 53, tcp 53
	if purposes[apiv1.FirewallPurposeController] != 1 || purposes[apiv1.FirewallPurposeWeb] != 1 || purposes[apiv1.FirewallPurposeRole] != 3 {
		t.Fatalf("purposes %v", purposes)
	}
	if m.Count("firewalls.create") != 0 || m.Count("rules.create") != 0 {
		t.Fatal("planning changed something")
	}
	r := createReq("cp_6-1", apiv1.RoleEdge)
	r.Web = true
	if _, err := p.Create(ctx, testCred(), r); err != nil {
		t.Fatal(err)
	}
	plan, _ = p.FirewallPlan(ctx, testCred(), req)
	for _, e := range plan.Entries {
		if e.Protocol == apiv1.FirewallUDP || e.Ports[0] == 53 {
			continue // the dns twin does not exist yet
		}
		if e.Action != apiv1.CloudFirewallReuse {
			t.Errorf("after create: %+v", e)
		}
	}
	m.Set(func(s *vultrmock.Server) {
		s.Fail["firewalls.list"] = []vultrmock.Fail{{Status: 500, Message: "x"}, {Status: 500, Message: "x"}, {Status: 500, Message: "x"}, {Status: 500, Message: "x"}, {Status: 500, Message: "x"}}
	})
	plan, err = p.FirewallPlan(ctx, testCred(), req)
	if err != nil || plan.Note == "" || plan.Entries[0].Action != apiv1.CloudFirewallUnknown {
		t.Fatalf("plan on failure: %+v %v", plan, err)
	}
}

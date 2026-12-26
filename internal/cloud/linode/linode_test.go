package linode

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/linode/linodemock"
)

var ctx = context.Background()

const egress4, egress6 = "203.0.113.7/32", "2001:db8:1::7/128"

func createReq(token string) cloud.CreateRequest {
	return cloud.CreateRequest{Token: token, Name: "lin-cloud-1", Region: "us-east", Image: "linode/ubuntu24.04", Size: "g6-standard-2",
		Network: NetworkPublic, DiskGiB: 80, Tags: map[string]string{"eridian-provision": "cp_test"},
		Bootstrap: cloud.Bootstrap{NodeName: "lin-cloud-1", Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Sources: []string{egress4, egress6},
			SSHUser: cloud.BootstrapUser, SSHAuthorizedKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeFixtureKeyOnly0000000000000000000000 eridian"},
		Control: cloud.ControlAccess{Sources: []string{egress4, egress6}}, Web: true}
}

func code(err error) apiv1.Code { return apiv1.CodeOf(err) }

// ---- Validate ----

func TestValidate(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	acc, err := p.Validate(ctx, testCred())
	if err != nil || len(acc.Missing) != 0 || acc.ProviderAccount != "eridian-test" {
		t.Fatalf("validate: %+v %v", acc, err)
	}
	if len(acc.Unverified) != 1 || !strings.Contains(acc.Unverified[0], "linode creation (not tried") {
		t.Fatalf("unverified: %v", acc.Unverified)
	}
	// The write probe made a firewall and deleted it.
	if m.Count("firewalls.create") != 1 || m.Count("firewalls.delete") != 1 || len(m.LiveFirewalls()) != 0 || len(m.LiveLinodes()) != 0 {
		t.Fatalf("probe: create %d delete %d live %v", m.Count("firewalls.create"), m.Count("firewalls.delete"), m.LiveFirewalls())
	}

	// A token without the firewall scope.
	// Card B8: the probe leaves no tag in the account (Linode keeps tags).
	if tags := m.TagLabels(); len(tags) != 0 {
		t.Fatalf("validate left tags: %v", tags)
	}
	m.set(func(s *linodemock.Server) { s.Scopes = "linodes:read_write images:read_only" })
	acc, err = p.Validate(ctx, testCred())
	if err != nil || !slices.Equal(acc.Missing, []string{"token scope " + ScopeFirewalls}) || len(acc.Help) != 1 {
		t.Fatalf("missing scope: %+v %v", acc, err)
	}
	// read_write grants read_only; comma separated works too.
	m.set(func(s *linodemock.Server) { s.Scopes = "linodes:read_write,firewall:read_write,images:read_write" })
	if acc, err = p.Validate(ctx, testCred()); err != nil || len(acc.Missing) != 0 {
		t.Fatalf("read_write scopes: %+v %v", acc, err)
	}
	// No scopes header: unverified, never passed.
	m.set(func(s *linodemock.Server) { s.Scopes, s.NoScopesHeader = "*", true })
	acc, err = p.Validate(ctx, testCred())
	if err != nil || len(acc.Missing) != 0 || len(acc.Unverified) != 4 || !strings.HasPrefix(acc.Unverified[0], "token scope ") {
		t.Fatalf("no header: %+v %v", acc, err)
	}
	// Restricted user without grants.
	m.set(func(s *linodemock.Server) { s.NoScopesHeader, s.Restricted = false, true })
	acc, err = p.Validate(ctx, testCred())
	if err != nil || !slices.Equal(acc.Missing, []string{"user grant add_linodes", "user grant add_firewalls"}) {
		t.Fatalf("restricted: %+v %v", acc, err)
	}
	m.set(func(s *linodemock.Server) { s.Grants = map[string]bool{"add_linodes": true, "add_firewalls": true} })
	if acc, err = p.Validate(ctx, testCred()); err != nil || len(acc.Missing) != 0 {
		t.Fatalf("granted: %+v %v", acc, err)
	}
	m.set(func(s *linodemock.Server) { s.GrantsFail = true })
	acc, err = p.Validate(ctx, testCred())
	if err != nil || len(acc.Missing) != 0 || !slices.Contains(acc.Unverified, "user grant add_linodes") {
		t.Fatalf("grants unreadable: %+v %v", acc, err)
	}
	// A refused write fails the check.
	m.set(func(s *linodemock.Server) {
		s.Restricted = false
		s.Fail["firewalls.create"] = []mockFail{{Status: 403, Reason: "Unauthorized"}}
	})
	if _, err = p.Validate(ctx, testCred()); code(err) != apiv1.CodePermissionDenied || !cloud.IsPermanent(err) {
		t.Fatalf("refused write: %v", err)
	}
}

func TestValidateBadTokenAndCredential(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	other := strings.Repeat("ab", 32)
	_, err := p.Validate(ctx, credFor(other))
	if code(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), "token was rejected") {
		t.Fatalf("bad token: %v", err)
	}
	if strings.Contains(err.Error(), other) || strings.Contains(err.Error(), linodemock.FixtureToken) {
		t.Fatalf("token in error: %v", err)
	}
	for _, data := range []string{`{"api_token":"short"}`, `{"api_token":"` + linodemock.FixtureToken + `","x":1}`, `nope`} {
		_, err := p.Validate(ctx, cloud.Credential{Ref: "l", Data: []byte(data)})
		if code(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) || strings.Contains(err.Error(), "short") {
			t.Fatalf("credential %s: %v", data, err)
		}
	}
	// Missing scope on a call: permission_denied with the scopes to add.
	m.set(func(s *linodemock.Server) { s.Scopes = "linodes:read_only" })
	_, err = p.Create(ctx, testCred(), createReq("cp_scope-1"))
	if code(err) != apiv1.CodePermissionDenied || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), ScopeLinodes) {
		t.Fatalf("missing scope create: %v", err)
	}
}

// ---- catalog ----

func TestRegions(t *testing.T) {
	m := newMock(t)
	regs, err := m.provider().Regions(ctx, testCred())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]apiv1.CloudRegionInfo{}
	for _, r := range regs {
		got[r.ID] = r
	}
	for _, id := range []string{"us-east", "eu-central", "br-gru"} {
		if !got[id].Available {
			t.Errorf("%s not available: %+v", id, got[id])
		}
	}
	if r := got["us-mia"]; r.Available || r.Reason != apiv1.RegionRestricted || !strings.Contains(r.Detail, "Metadata") {
		t.Errorf("us-mia: %+v", r)
	}
	if _, ok := got["us-den-edge-1"]; ok {
		t.Error("distributed site listed")
	}
	if got["eu-central"].Geography != "Europe" || got["us-east"].Name != "Newark, NJ" {
		t.Errorf("names: %+v", got)
	}
}

func TestRegionCatalog(t *testing.T) {
	m := newMock(t)
	m.set(func(s *linodemock.Server) { s.SoldOut["us-east/g6-dedicated-2"] = true })
	p := m.provider()
	o, err := p.RegionCatalog(ctx, testCred(), "br-gru")
	if err != nil {
		t.Fatal(err)
	}
	if !o.PricesIncluded || o.Currency != "USD" || len(o.Networks) != 1 || o.Networks[0].ID != NetworkPublic {
		t.Fatalf("offer: %+v", o)
	}
	sizes := map[string]apiv1.CloudSize{}
	for _, z := range o.Sizes {
		sizes[z.ID] = z
	}
	n := sizes["g6-nanode-1"]
	if n.MonthlyUSDMicros != 7_000_000 || n.IncludedDiskGiB != 25 || n.IncludedTrafficBytes == nil || *n.IncludedTrafficBytes != 1000*GB ||
		n.Arch != "amd64" || n.MemoryMiB != 1024 || n.VCPU != 1 || n.PriceState != apiv1.PriceKnown {
		t.Fatalf("nanode in br-gru (region price): %+v", n)
	}
	if sizes["g6-dedicated-2"].MonthlyUSDMicros != 36_000_000 {
		t.Fatalf("base price: %+v", sizes["g6-dedicated-2"])
	}
	if _, ok := sizes["g1-gpu-rtx6000-1"]; ok {
		t.Fatal("GPU plan offered in a region without GPU Linodes")
	}
	if o.Disk.MinGiB != 25 || o.Disk.MaxGiB != 80 {
		t.Fatalf("disk: %+v", o.Disk)
	}
	images := map[string]apiv1.CloudOption{}
	for _, im := range o.Images {
		images[im.ID] = im
	}
	if u := images["linode/ubuntu24.04"]; u.Family != "ubuntu-24.04" || u.PackageFormat != "deb" || u.Disabled || u.Source != apiv1.ImageOfficial || u.OS != "linux" {
		t.Fatalf("ubuntu: %+v", u)
	}
	if r := images["linode/rocky9"]; r.Family != "rocky-9" || r.PackageFormat != "rpm" {
		t.Fatalf("rocky: %+v", r)
	}
	if d := images["linode/debian12"]; d.Family != "debian-12" || d.PackageFormat != "deb" {
		t.Fatalf("debian: %+v", d)
	}
	if a := images["linode/alpine3.21"]; !a.Disabled || a.Reason != apiv1.ReasonNoPackage {
		t.Fatalf("alpine: %+v", a)
	}
	if s := images["linode/slackware15.0"]; !s.Disabled || s.Reason != apiv1.ReasonUnsupported {
		t.Fatalf("slackware (no cloud-init): %+v", s)
	}
	if _, ok := images["private/7001"]; ok {
		t.Fatal("private image listed outside its region")
	}

	o, err = p.RegionCatalog(ctx, testCred(), "us-east")
	if err != nil {
		t.Fatal(err)
	}
	var gpu, dedicated *apiv1.CloudSize
	for i := range o.Sizes {
		switch o.Sizes[i].ID {
		case "g1-gpu-rtx6000-1":
			gpu = &o.Sizes[i]
		case "g6-dedicated-2":
			dedicated = &o.Sizes[i]
		}
	}
	if gpu == nil || gpu.GPUs != 1 || !gpu.Accelerated || gpu.IncludedDiskGiB != 640 {
		t.Fatalf("gpu: %+v", gpu)
	}
	if dedicated == nil || !dedicated.Disabled || dedicated.Reason != apiv1.ReasonUnavailable {
		t.Fatalf("sold out: %+v", dedicated)
	}
	var priv *apiv1.CloudOption
	for i := range o.Images {
		if o.Images[i].ID == "private/7001" {
			priv = &o.Images[i]
		}
	}
	if priv == nil || !priv.Eridian || priv.Source != apiv1.ImageAccount || priv.PackageFormat != "deb" {
		t.Fatalf("private image: %+v", priv)
	}

	if _, err := p.RegionCatalog(ctx, testCred(), "us-mia"); code(err) != apiv1.CodeNotFound {
		t.Fatalf("region without Metadata: %v", err)
	}
	if _, err := p.RegionCatalog(ctx, testCred(), "xx-nowhere"); code(err) != apiv1.CodeNotFound {
		t.Fatalf("unknown region: %v", err)
	}
	pr, err := p.RegionPrices(ctx, testCred(), "us-east")
	if err != nil || pr.Sizes["g6-nanode-1"] != 5_000_000 {
		t.Fatalf("prices: %+v %v", pr, err)
	}
	cat, err := p.Catalog(ctx, testCred())
	if err != nil || len(cat.Regions) != 3 || cat.Currency != "USD" {
		t.Fatalf("v1 catalog: %+v %v", cat.Regions, err)
	}
}

func TestResolveImage(t *testing.T) {
	p := newMock(t).provider()
	im, err := p.ResolveImage(ctx, testCred(), "us-east", "private/7001")
	if err != nil || im.ID != "private/7001" || !im.Eridian {
		t.Fatalf("private: %+v %v", im, err)
	}
	for ref, want := range map[string]apiv1.Code{"private/9": apiv1.CodeInvalidArgument, "ubuntu": apiv1.CodeInvalidArgument,
		"linode/slackware15.0": apiv1.CodeInvalidArgument} {
		if _, err := p.ResolveImage(ctx, testCred(), "us-east", ref); code(err) != want {
			t.Errorf("%s: %v", ref, err)
		}
	}
	if _, err := p.ResolveImage(ctx, testCred(), "eu-central", "private/7001"); code(err) != apiv1.CodeInvalidArgument {
		t.Errorf("private outside its region: %v", err)
	}
}

// ---- create ----

func TestCreateFirewallAttachedAtCreate(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, testCred(), createReq("cp_a-1"))
	if err != nil {
		t.Fatal(err)
	}
	ls := m.LiveLinodes()
	if len(ls) != 1 || inst.ID != strconv.Itoa(ls[0].ID) || inst.Address != ls[0].IPv4[0] || !inst.Public || inst.OS != "linux" {
		t.Fatalf("instance %+v linodes %+v", inst, ls)
	}
	l := ls[0]
	fws := m.LiveFirewalls()
	if len(fws) != 1 || fws[0].Label != FirewallLabel("cp_a-1") || l.FirewallID != fws[0].ID || !slices.Contains(fws[0].Devices, l.ID) {
		t.Fatalf("firewall %+v linode fw %d", fws, l.FirewallID)
	}
	if !slices.Contains(fws[0].Tags, linodeTag(l.ID)) || !slices.Contains(l.Tags, TokenTag("cp_a-1")) || !slices.Contains(l.Tags, "eridian-provision=cp_test") {
		t.Fatalf("tags fw %v linode %v", fws[0].Tags, l.Tags)
	}
	r := fws[0].Rules
	if r.InboundPolicy != "DROP" || r.OutboundPolicy != "ACCEPT" {
		t.Fatalf("policies %+v", r)
	}
	byLabel := map[string]linodemock.Rule{}
	for _, x := range r.Inbound {
		byLabel[x.Label] = x
	}
	ctl := byLabel[RuleControl]
	if ctl.Ports != "22, 7405" || !slices.Equal(ctl.Addresses.IPv4, []string{egress4}) || !slices.Equal(ctl.Addresses.IPv6, []string{egress6}) {
		t.Fatalf("control rule: %+v", ctl)
	}
	for _, lbl := range []string{"eridian-peer", "eridian-edge", RuleWeb} {
		x := byLabel[lbl]
		if !slices.Equal(x.Addresses.IPv4, []string{"0.0.0.0/0"}) || !slices.Equal(x.Addresses.IPv6, []string{"::/0"}) {
			t.Fatalf("%s: %+v", lbl, x)
		}
	}
	if _, ok := byLabel["eridian-lookup"]; ok {
		t.Fatal("lookup port opened for agent+edge")
	}
	if _, ok := byLabel[RuleDNSUDP]; ok {
		t.Fatal("port 53 opened at create")
	}
	if !ValidLabel(l.Label) || !strings.HasPrefix(l.Label, "lin-cloud-1-") || l.InterfaceGeneration != GenerationLegacy {
		t.Fatalf("label %q gen %q", l.Label, l.InterfaceGeneration)
	}
	// User data: the bootstrap script with root locked; the root password
	// is random, valid and appears nowhere else.
	if !strings.HasPrefix(l.UserData, "#!/bin/sh\n") || !strings.Contains(l.UserData, "passwd -l root") || !strings.Contains(l.UserData, "eridian:cloud-bootstrap") {
		t.Fatalf("user data: %.200s", l.UserData)
	}
	if len(l.RootPass) != 40 || strings.Contains(l.UserData, l.RootPass) || strings.ContainsAny(l.RootPass, `\"`) {
		t.Fatalf("root password %d", len(l.RootPass))
	}
	// Without the egress address nothing is created.
	req := createReq("cp_a-2")
	req.Control.Sources = nil
	if _, err := p.Create(ctx, testCred(), req); code(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) {
		t.Fatalf("no egress: %v", err)
	}
	for _, bad := range []func(r *cloud.CreateRequest){
		func(r *cloud.CreateRequest) { r.Network = "vpc-1" },
		func(r *cloud.CreateRequest) { r.Image = "linode/alpine3.21" },
		func(r *cloud.CreateRequest) { r.Image = "linode/slackware15.0" },
		func(r *cloud.CreateRequest) { r.Region = "us-mia" },
	} {
		req := createReq("cp_bad-1")
		bad(&req)
		if _, err := p.Create(ctx, testCred(), req); err == nil || !cloud.IsPermanent(err) {
			t.Fatalf("bad request %+v: %v", req, err)
		}
	}
	if len(m.LiveLinodes()) != 1 {
		t.Fatalf("linodes: %d", len(m.LiveLinodes()))
	}
}

func TestCreateIdempotent(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	// A lost create answer: the server exists, the answer is a 502.
	m.set(func(s *linodemock.Server) { s.Lose["instances.create"] = 1 })
	a, err := p.Create(ctx, testCred(), createReq("cp_i-1"))
	if err != nil {
		t.Fatalf("lost answer: %v", err)
	}
	// A retry returns the same server.
	b, err := p.Create(ctx, testCred(), createReq("cp_i-1"))
	if err != nil || b.ID != a.ID || len(m.LiveLinodes()) != 1 || m.Count("instances.create") != 1 {
		t.Fatalf("retry: %+v %v (%d creates)", b, err, m.Count("instances.create"))
	}
	if f, err := p.Find(ctx, testCred(), "us-east", "cp_i-1"); err != nil || f == nil || f.ID != a.ID {
		t.Fatalf("find: %+v %v", f, err)
	}
	if f, err := p.Find(ctx, testCred(), "us-east", "cp_none-1"); err != nil || f != nil {
		t.Fatalf("find none: %+v %v", f, err)
	}

	// Concurrent calls in one controller: one server.
	m.set(func(s *linodemock.Server) { s.CreateDelay = 30 * time.Millisecond })
	var wg sync.WaitGroup
	ids := make([]string, 6)
	errs := make([]error, 6)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inst, err := p.Create(ctx, testCred(), createReq("cp_c-1"))
			ids[i], errs[i] = inst.ID, err
		}()
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("concurrent %d: %s %v (first %s)", i, ids[i], errs[i], ids[0])
		}
	}
	if n := countToken(m, "cp_c-1"); n != 1 {
		t.Fatalf("concurrent: %d servers", n)
	}

	// Two controller processes (two adapters) at once, labels not unique
	// at the API: both end with the oldest server, the other is deleted.
	m.set(func(s *linodemock.Server) { s.UniqueLabels = false; s.CreateDelay = 50 * time.Millisecond })
	q := m.provider()
	var x, y cloud.Instance
	var xe, ye error
	wg.Add(2)
	go func() { defer wg.Done(); x, xe = p.Create(ctx, testCred(), createReq("cp_d-1")) }()
	go func() { defer wg.Done(); y, ye = q.Create(ctx, testCred(), createReq("cp_d-1")) }()
	wg.Wait()
	if xe != nil || ye != nil || x.ID != y.ID || countToken(m, "cp_d-1") != 1 {
		t.Fatalf("two processes: %s %v / %s %v, %d servers", x.ID, xe, y.ID, ye, countToken(m, "cp_d-1"))
	}
	if n := firewallsFor(m, "cp_d-1"); n != 1 {
		t.Fatalf("two processes: %d firewalls", n)
	}

	// Two processes with unique labels at the API: the loser's create is
	// refused and it returns the winner's server.
	m.set(func(s *linodemock.Server) { s.UniqueLabels = true })
	wg.Add(2)
	go func() { defer wg.Done(); x, xe = p.Create(ctx, testCred(), createReq("cp_e-1")) }()
	go func() { defer wg.Done(); y, ye = q.Create(ctx, testCred(), createReq("cp_e-1")) }()
	wg.Wait()
	if xe != nil || ye != nil || x.ID != y.ID || countToken(m, "cp_e-1") != 1 {
		t.Fatalf("unique labels: %s %v / %s %v", x.ID, xe, y.ID, ye)
	}
}

func countToken(m *mockLinode, token string) int {
	n := 0
	for _, l := range m.LiveLinodes() {
		if slices.Contains(l.Tags, TokenTag(token)) {
			n++
		}
	}
	return n
}

func firewallsFor(m *mockLinode, token string) int {
	n := 0
	for _, f := range m.LiveFirewalls() {
		if f.Label == FirewallLabel(token) {
			n++
		}
	}
	return n
}

func TestCreateLinodeInterfaces(t *testing.T) {
	m := newMock(t)
	m.set(func(s *linodemock.Server) { s.Generation = "linode_only" })
	p := m.provider()
	inst, err := p.Create(ctx, testCred(), createReq("cp_g-1"))
	if err != nil {
		t.Fatal(err)
	}
	l := m.LiveLinodes()[0]
	fw := m.FirewallOf(l.ID)
	if l.InterfaceGeneration != GenerationLinode || fw == nil || fw.Label != FirewallLabel("cp_g-1") || inst.ID != strconv.Itoa(l.ID) {
		t.Fatalf("linode interfaces: %+v fw %+v", l, fw)
	}
	// The generation is remembered: the next create sends it first.
	before := m.Count("instances.create")
	if _, err := p.Create(ctx, testCred(), createReq("cp_g-2")); err != nil || m.Count("instances.create") != before+1 {
		t.Fatalf("second: %v (%d creates)", err, m.Count("instances.create")-before)
	}
}

func TestCreateErrors(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	check := func(name string, err error, want apiv1.Code, permanent bool, text string) {
		t.Helper()
		if code(err) != want || cloud.IsPermanent(err) != permanent || !strings.Contains(err.Error(), text) {
			t.Fatalf("%s: %v (code %s permanent %v)", name, err, code(err), cloud.IsPermanent(err))
		}
		if strings.Contains(err.Error(), linodemock.FixtureToken) {
			t.Fatalf("%s: token in error", name)
		}
		for _, l := range m.LiveLinodes() {
			if strings.Contains(err.Error(), l.RootPass) {
				t.Fatalf("%s: root password in error", name)
			}
		}
	}
	m.set(func(s *linodemock.Server) { s.SoldOut["us-east/g6-standard-2"] = true })
	_, err := p.Create(ctx, testCred(), createReq("cp_s-1"))
	check("sold out", err, apiv1.CodeResourceExhausted, true, "sold out")
	if firewallsFor(m, "cp_s-1") != 0 {
		t.Fatal("firewall of a failed create kept")
	}
	m.set(func(s *linodemock.Server) { s.SoldOut = map[string]bool{}; s.LinodeLimit = 1 })
	if _, err := p.Create(ctx, testCred(), createReq("cp_l-1")); err != nil {
		t.Fatal(err)
	}
	_, err = p.Create(ctx, testCred(), createReq("cp_l-2"))
	check("account limit", err, apiv1.CodeResourceExhausted, true, "account limit")
	// Rate limited: retried after Retry-After (POST too: 429 is answered
	// before anything is done).
	m.set(func(s *linodemock.Server) {
		s.LinodeLimit = 0
		s.Fail["instances.create"] = []mockFail{{Status: 429, Reason: "Too Many Requests", RetryAfter: "1"}}
	})
	if _, err := p.Create(ctx, testCred(), createReq("cp_r-1")); err != nil {
		t.Fatalf("rate limit retried: %v", err)
	}
	m.set(func(s *linodemock.Server) {
		s.Fail["instances.create"] = []mockFail{{Status: 429, Reason: "Too Many Requests"}, {Status: 429}, {Status: 429}, {Status: 429}, {Status: 429}}
	})
	_, err = p.Create(ctx, testCred(), createReq("cp_r-2"))
	check("rate limit exhausted", err, apiv1.CodeResourceExhausted, false, "rate limited")
	m.set(func(s *linodemock.Server) { s.Fail = map[string][]linodemock.Fail{} })
	_, err = p.Create(ctx, credFor(strings.Repeat("cd", 32)), createReq("cp_t-1"))
	check("bad token", err, apiv1.CodeFailedPrecondition, true, "token was rejected")
	m.set(func(s *linodemock.Server) { s.Restricted = true })
	_, err = p.Create(ctx, testCred(), createReq("cp_u-1"))
	check("restricted user", err, apiv1.CodePermissionDenied, true, "add_firewalls")
	// 5xx without a created server: retryable, nothing left behind.
	m.set(func(s *linodemock.Server) {
		s.Restricted = false
		s.Fail["instances.create"] = []mockFail{{Status: 503, Reason: "Service Unavailable"}}
	})
	_, err = p.Create(ctx, testCred(), createReq("cp_5-1"))
	if err == nil || cloud.IsPermanent(err) {
		t.Fatalf("503: %v", err)
	}
	if countToken(m, "cp_5-1") != 0 {
		t.Fatal("server after 503")
	}
}

func TestCreateAttachesForgottenFirewall(t *testing.T) {
	m := newMock(t)
	m.set(func(s *linodemock.Server) { s.DropFirewall = true })
	p := m.provider()
	inst, err := p.Create(ctx, testCred(), createReq("cp_f-1"))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := strconv.Atoi(inst.ID)
	if fw := m.FirewallOf(id); fw == nil || m.Count("firewalls.attach") != 1 {
		t.Fatalf("firewall not attached: %+v", fw)
	}
	// Attaching fails: the server is deleted, never left unfiltered.
	m.set(func(s *linodemock.Server) {
		s.Fail["firewalls.attach"] = []mockFail{{Status: 400, Reason: "cannot attach"}}
	})
	if _, err := p.Create(ctx, testCred(), createReq("cp_f-2")); err == nil {
		t.Fatal("unfiltered server accepted")
	}
	if countToken(m, "cp_f-2") != 0 {
		t.Fatal("unfiltered server left running")
	}
}

// ---- get / delete ----

func TestGetDelete(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, testCred(), createReq("cp_x-1"))
	if err != nil {
		t.Fatal(err)
	}
	g, err := p.Get(ctx, testCred(), "us-east", inst.ID)
	if err != nil || g == nil || g.State != cloud.InstanceRunning {
		// one read: provisioning; the next is running
		g, err = p.Get(ctx, testCred(), "us-east", inst.ID)
	}
	if err != nil || g == nil || g.State != cloud.InstanceRunning || g.Address == "" {
		t.Fatalf("get: %+v %v", g, err)
	}
	if err := p.Delete(ctx, testCred(), "us-east", inst.ID); err != nil {
		t.Fatal(err)
	}
	if len(m.LiveLinodes()) != 0 || len(m.LiveFirewalls()) != 0 {
		t.Fatalf("left: %v %v", m.LiveLinodes(), m.LiveFirewalls())
	}
	// Card B8: the server's own tags go too; only shared ones stay.
	for _, tg := range m.TagLabels() {
		if !sharedTag(tg) {
			t.Fatalf("tag %q left after delete (all: %v)", tg, m.TagLabels())
		}
	}
	if g, err := p.Get(ctx, testCred(), "us-east", inst.ID); err != nil || g != nil {
		t.Fatalf("get deleted: %+v %v", g, err)
	}
	// Deleting a missing server succeeds.
	if err := p.Delete(ctx, testCred(), "us-east", inst.ID); err != nil {
		t.Fatalf("delete missing: %v", err)
	}
	if err := p.Delete(ctx, testCred(), "us-east", "abc"); code(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad id: %v", err)
	}
	// A firewall delete that failed is finished by the retry.
	inst, err = p.Create(ctx, testCred(), createReq("cp_x-2"))
	if err != nil {
		t.Fatal(err)
	}
	m.set(func(s *linodemock.Server) {
		s.Fail["firewalls.delete"] = []mockFail{{Status: 400, Reason: "try again"}}
	})
	if err := p.Delete(ctx, testCred(), "us-east", inst.ID); err == nil {
		t.Fatal("firewall delete failure hidden")
	}
	if err := p.Delete(ctx, testCred(), "us-east", inst.ID); err != nil || len(m.LiveFirewalls()) != 0 {
		t.Fatalf("retry: %v %v", err, m.LiveFirewalls())
	}
	// Delete removes only what was created for that server.
	a, _ := p.Create(ctx, testCred(), createReq("cp_y-1"))
	b, _ := p.Create(ctx, testCred(), createReq("cp_y-2"))
	if err := p.Delete(ctx, testCred(), "us-east", a.ID); err != nil {
		t.Fatal(err)
	}
	bid, _ := strconv.Atoi(b.ID)
	if fw := m.FirewallOf(bid); fw == nil || len(m.LiveLinodes()) != 1 {
		t.Fatalf("other server's firewall gone: %+v", fw)
		if !slices.Contains(m.TagLabels(), "eridian-provision=cp_test") {
			t.Fatalf("provision tag of the other server removed: %v", m.TagLabels())
		}
	}
}

// ---- firewall plan and nameserver ----

func TestFirewallPlan(t *testing.T) {
	p := newMock(t).provider()
	plan, err := p.FirewallPlan(ctx, testCred(), cloud.FirewallRequest{Region: "us-east", Network: NetworkPublic,
		Roles: []apiv1.Role{apiv1.RoleLookup}, Control: cloud.ControlAccess{Sources: []string{egress4, egress6}}, Web: true, Nameserver: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Validate(); err != nil || plan.Lifetime != apiv1.FirewallDeletedWithServer {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	var rules []string
	for _, e := range plan.Entries {
		rules = append(rules, e.Rule+"/"+e.Protocol)
		if e.Kind != apiv1.CloudFirewallObject || e.Action != apiv1.CloudFirewallCreate {
			t.Fatalf("entry %+v", e)
		}
		if e.Purpose == apiv1.FirewallPurposeController && (e.Public || !slices.Equal(e.Sources, []string{egress4, egress6})) {
			t.Fatalf("controller entry %+v", e)
		}
	}
	// A lookup gets the peer and lookup ports; web needs the edge role.
	want := []string{"eridian-control/tcp", "eridian-peer/tcp", "eridian-lookup/tcp", "eridian-dns-udp/udp", "eridian-dns-tcp/tcp"}
	if !slices.Equal(rules, want) {
		t.Fatalf("rules %v", rules)
	}
	if _, err := p.FirewallPlan(ctx, testCred(), cloud.FirewallRequest{OS: "windows"}); err == nil {
		t.Fatal("windows plan")
	}
}

func TestControlRulesSplit(t *testing.T) {
	var src []string
	for i := 0; i < 300; i++ {
		src = append(src, fmt.Sprintf("198.18.%d.%d/32", i/250, i%250))
	}
	src = append(src, "2001:db8::1")
	rs := controlRules(cloud.ControlAccess{Sources: src})
	if len(rs) != 2 || rs[1].Label != "eridian-control-2" || len(rs[0].Addresses.IPv4) != 255 || !slices.Equal(rs[1].Addresses.IPv6, []string{"2001:db8::1/128"}) {
		t.Fatalf("split: %d rules", len(rs))
	}
}

func TestNameserverFirewall(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, testCred(), createReq("cp_n-1"))
	if err != nil {
		t.Fatal(err)
	}
	srv := cloud.NameserverServer{Region: "us-east", InstanceID: inst.ID, Network: NetworkPublic, Token: "cp_n-1", Name: "lin-cloud-1"}
	acc, err := p.NameserverFirewall(ctx, testCred(), srv, true)
	if err != nil || acc.Address != inst.Address || acc.AddressFixed || acc.AddressLost != "replaced" || len(acc.Entries) != 2 {
		t.Fatalf("open: %+v %v", acc, err)
	}
	id, _ := strconv.Atoi(inst.ID)
	dns := func() []linodemock.Rule {
		var out []linodemock.Rule
		for _, r := range m.FirewallOf(id).Rules.Inbound {
			if strings.HasPrefix(r.Label, "eridian-dns-") {
				out = append(out, r)
			}
		}
		return out
	}
	if d := dns(); len(d) != 2 || d[0].Protocol != "UDP" || d[1].Protocol != "TCP" || d[0].Ports != "53" ||
		!slices.Equal(d[0].Addresses.IPv6, []string{"::/0"}) || !slices.Equal(d[1].Addresses.IPv4, []string{"0.0.0.0/0"}) {
		t.Fatalf("dns rules: %+v", d)
	}
	// Idempotent: no second rules write.
	before := m.Count("firewalls.rules")
	if _, err := p.NameserverFirewall(ctx, testCred(), srv, true); err != nil || m.Count("firewalls.rules") != before {
		t.Fatalf("repeat open: %v", err)
	}
	// A create retry (egress unchanged) keeps port 53 open.
	if _, err := p.Create(ctx, testCred(), createReq("cp_n-1")); err != nil || len(dns()) != 2 {
		t.Fatalf("create retry closed 53: %v", err)
	}
	m.set(func(s *linodemock.Server) { s.ReservedIPs[id] = true })
	srv.Token = "" // found by the server tag
	acc, err = p.NameserverFirewall(ctx, testCred(), srv, false)
	if err != nil || !acc.AddressFixed || len(acc.Entries) != 0 || len(dns()) != 0 {
		t.Fatalf("close: %+v %v %v", acc, err, dns())
	}
	if _, err := p.NameserverFirewall(ctx, testCred(), cloud.NameserverServer{InstanceID: "999999"}, true); code(err) != apiv1.CodeNotFound {
		t.Fatalf("missing firewall: %v", err)
	}
}

// The controller's egress change reaches an existing server's firewall
// on the next create call for it.
func TestEgressChangeSyncsRules(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	if _, err := p.Create(ctx, testCred(), createReq("cp_z-1")); err != nil {
		t.Fatal(err)
	}
	req := createReq("cp_z-1")
	req.Control.Sources = []string{"198.51.100.200/32"}
	if _, err := p.Create(ctx, testCred(), req); err != nil {
		t.Fatal(err)
	}
	fw := m.LiveFirewalls()[0]
	b, _ := json.Marshal(fw.Rules.Inbound[0])
	if fw.Rules.Inbound[0].Label != RuleControl || !slices.Equal(fw.Rules.Inbound[0].Addresses.IPv4, []string{"198.51.100.200/32"}) {
		t.Fatalf("control rule %s", b)
	}
}

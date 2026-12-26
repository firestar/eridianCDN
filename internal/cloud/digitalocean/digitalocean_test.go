package digitalocean

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/digitalocean/digitaloceanmock"
)

const egress = "198.51.100.7/32"

func bootstrap(t *testing.T, roles ...apiv1.Role) cloud.Bootstrap {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := ssh.NewPublicKey(pub)
	return cloud.Bootstrap{NodeName: "do-1", Roles: roles, Sources: []string{egress}, SSHUser: cloud.BootstrapUser,
		SSHAuthorizedKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))}
}

func createReq(t *testing.T, token string, roles ...apiv1.Role) cloud.CreateRequest {
	return cloud.CreateRequest{Token: token, Name: "do-" + token, Region: "nyc3", Image: "ubuntu-24-04-x64", Size: "s-2vcpu-4gb",
		Network: DefaultNetwork, DiskGiB: 80, Tags: map[string]string{"eridian-provision": "cprv_test", "eridian-server": "do-" + token},
		Bootstrap: bootstrap(t, roles...), Control: cloud.ControlAccess{Sources: []string{egress}, ControlPort: 7405}}
}

func code(err error) apiv1.Code { return apiv1.CodeOf(err) }

func reasonOf(err error) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Details["reason"]
	}
	return ""
}

func noToken(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), digitaloceanmock.Token[7:]) {
		t.Fatalf("token leaked into error: %v", err)
	}
}

func TestCredentialErrors(t *testing.T) {
	p := New(Options{})
	for _, data := range []string{`not json`, `{"api_token":"short"}`, `{"api_token":"` + digitaloceanmock.Token + `","extra":1}`, `{}`} {
		_, err := p.Validate(context.Background(), cloud.Credential{Ref: "do-x", Data: []byte(data)})
		var e *apiv1.Error
		if !errors.As(err, &e) || e.Field != "data.api_token" || !cloud.IsPermanent(err) {
			t.Fatalf("%s: %v", data, err)
		}
		noToken(t, err)
	}
}

func TestValidate(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	acc, err := p.Validate(ctx, testCred())
	if err != nil || len(acc.Missing) != 0 || !strings.HasPrefix(acc.ProviderAccount, "team ") {
		t.Fatalf("validate: %+v %v", acc, err)
	}
	// Write scopes probed without creating anything are unverified, never passed.
	want := []string{"droplet:create", "droplet:delete", "firewall:create", "firewall:update", "ssh_key:create", "tag:delete"}
	got := slices.Clone(acc.Unverified)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("unverified %v, want %v", got, want)
	}
	if len(m.Live()) != 0 || len(m.FirewallList()) != 0 || len(m.Keys) != 0 {
		t.Fatal("validate created something")
	}
	// A denied scope is missing, with help.
	m.Set(func(s *digitaloceanmock.Server) { s.Denied["droplet:create"], s.Denied["sizes:read"] = true, true })
	acc, err = p.Validate(ctx, testCred())
	if err != nil || !slices.Contains(acc.Missing, "droplet:create") || !slices.Contains(acc.Missing, "sizes:read") || len(acc.Help) != 2 {
		t.Fatalf("denied: %+v %v", acc, err)
	}
	// A rejected token is a permanent, clear failure without the token.
	m.Set(func(s *digitaloceanmock.Server) { s.Tokens = map[string]bool{} })
	_, err = p.Validate(ctx, testCred())
	if code(err) != apiv1.CodeFailedPrecondition || reasonOf(err) != ReasonTokenRejected || !cloud.IsPermanent(err) {
		t.Fatalf("bad token: %v", err)
	}
	noToken(t, err)
	// A locked account cannot create Droplets.
	m.Set(func(s *digitaloceanmock.Server) {
		s.Tokens = map[string]bool{digitaloceanmock.Token: true}
		s.AccountStatus = "locked"
	})
	if _, err = p.Validate(ctx, testCred()); code(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("locked: %v", err)
	}
}

func TestCatalog(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.PageSize = 2 // exercise paging
	p := m.provider()
	regions, err := p.Regions(ctx, testCred())
	if err != nil || len(regions) != 3 {
		t.Fatalf("regions: %+v %v", regions, err)
	}
	for _, r := range regions {
		if r.ID == "sfo2" && (r.Available || r.Reason != apiv1.RegionRestricted) || r.ID == "ams3" && (!r.Available || r.Geography != "Europe") {
			t.Fatalf("region %+v", r)
		}
	}
	o, err := p.RegionCatalog(ctx, testCred(), "nyc3")
	if err != nil || !o.PricesIncluded || o.Currency != "USD" {
		t.Fatalf("offer: %+v %v", o, err)
	}
	sizes := map[string]apiv1.CloudSize{}
	for _, z := range o.Sizes {
		sizes[z.ID] = z
	}
	z := sizes["s-2vcpu-4gb"]
	if z.MonthlyUSDMicros != 24_000_000 || z.IncludedDiskGiB != 80 || z.IncludedTrafficBytes == nil ||
		*z.IncludedTrafficBytes != 4000*GiB || z.Arch != "amd64" || z.Disabled || z.MemoryMiB != 4096 {
		t.Fatalf("size %+v", z)
	}
	if g := sizes["gpu-h100x1-80gb"]; g.GPUs != 1 || !g.Accelerated || g.MonthlyUSDMicros != 2_522_160_000 {
		t.Fatalf("gpu %+v", g)
	}
	if s := sizes["s-1vcpu-512mb-10gb"]; !s.Disabled || *s.IncludedTrafficBytes != 500*GiB {
		t.Fatalf("unavailable size %+v", s)
	}
	ams, err := p.RegionCatalog(ctx, testCred(), "ams3")
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range ams.Sizes {
		if z.ID == "g-2vcpu-8gb" && (!z.Disabled || z.Reason != apiv1.ReasonUnavailable) {
			t.Fatalf("sold-out size in ams3: %+v", z)
		}
	}
	imgs := map[string]apiv1.CloudOption{}
	for _, im := range o.Images {
		imgs[im.ID] = im
	}
	if u := imgs["ubuntu-24-04-x64"]; u.Family != "ubuntu-24.04" || u.PackageFormat != "deb" || u.Disabled || u.Source != apiv1.ImageOfficial {
		t.Fatalf("ubuntu %+v", u)
	}
	if r := imgs["rockylinux-9-x64"]; r.Family != "rocky-9" || r.PackageFormat != "rpm" {
		t.Fatalf("rocky %+v", r)
	}
	if f := imgs["fedora-41-x64"]; !f.Disabled || f.Reason != apiv1.ReasonUnsupported {
		t.Fatalf("fedora %+v", f)
	}
	snap := imgs[strconv.Itoa(digitaloceanmock.SnapshotID)]
	if snap.Source != apiv1.ImageAccount || !snap.Eridian || snap.PackageFormat != "deb" {
		t.Fatalf("snapshot %+v", snap)
	}
	if len(o.Networks) != 2 || o.Networks[0].ID != DefaultNetwork || o.Networks[1].ID != digitaloceanmock.VPCPrivateNYC3 {
		t.Fatalf("networks %+v", o.Networks)
	}
	if _, err := p.RegionCatalog(ctx, testCred(), "xyz9"); code(err) != apiv1.CodeNotFound {
		t.Fatalf("unknown region: %v", err)
	}
	if im, err := p.ResolveImage(ctx, testCred(), "nyc3", "debian-12-x64"); err != nil || im.Family != "debian-12" || im.Source != apiv1.ImageSpecific {
		t.Fatalf("resolve: %+v %v", im, err)
	}
	if _, err := p.ResolveImage(ctx, testCred(), "ams3", strconv.Itoa(digitaloceanmock.SnapshotID)); code(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("snapshot outside its region: %v", err)
	}
	c, err := p.Catalog(ctx, testCred())
	if err != nil || len(c.Regions) != 2 || c.Currency != "USD" {
		t.Fatalf("v1 catalog: %+v %v", c, err)
	}
}

// The firewalls and their tags exist before the Droplet is created, and the
// Droplet's create request carries the tags; the rules cover IPv4 and IPv6.
func TestCreateFirewallBeforeDroplet(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	var atCreate []digitaloceanmock.Firewall
	m.OnCreate = func(digitaloceanmock.Droplet) { atCreate = m.FirewallList() }
	inst, err := p.Create(ctx, testCred(), func() cloud.CreateRequest {
		r := createReq(t, "cprv_a-1", apiv1.RoleAgent, apiv1.RoleEdge)
		r.Web = true
		return r
	}())
	if err != nil || inst.State != cloud.InstancePending {
		t.Fatalf("create: %+v %v", inst, err)
	}
	names := map[string]digitaloceanmock.Firewall{}
	for _, f := range atCreate {
		names[f.Name] = f
	}
	for _, n := range []string{ControlFirewall, "eridian-peer", "eridian-edge", WebFirewall} {
		if _, ok := names[n]; !ok {
			t.Fatalf("firewall %s missing when the Droplet was created (have %v)", n, atCreate)
		}
	}
	if _, ok := names["eridian-lookup"]; ok {
		t.Fatal("lookup firewall made for servers without the lookup role")
	}
	ctl := names[ControlFirewall]
	if !slices.Equal(ctl.Tags, []string{NodeTag}) || len(ctl.Outbound) != 3 {
		t.Fatalf("control firewall %+v", ctl)
	}
	for _, r := range ctl.Inbound {
		if !slices.Equal(r.Sources.Addresses, []string{egress}) || (r.Ports != "22" && r.Ports != "7405") {
			t.Fatalf("control rule %+v", r)
		}
	}
	for _, r := range names["eridian-peer"].Inbound {
		if !slices.Equal(r.Sources.Addresses, []string{apiv1.AnyIPv4, apiv1.AnyIPv6}) || r.Ports != "7401" {
			t.Fatalf("peer rule %+v", r)
		}
	}
	d := m.Live()[0]
	for _, tag := range []string{NodeTag, "eridian-agent", "eridian-edge", WebTag, tokenTag("cprv_a-1"), "eridian-provision:cprv_test"} {
		if !slices.Contains(d.Tags, tag) {
			t.Fatalf("droplet tags %v lack %s", d.Tags, tag)
		}
	}
	if len(d.SSHKeys) != 1 || !d.IPv6 || !strings.HasPrefix(d.UserData, "#!/bin/sh") || d.Name != "do-cprv-a-1" {
		t.Fatalf("droplet %+v", d)
	}
	if len(m.Keys) != 1 || m.Keys[0].Name != LockoutKeyName {
		t.Fatalf("no-password key %+v", m.Keys)
	}
	// Running: the address is the public IPv4.
	got, err := p.Get(ctx, testCred(), "nyc3", inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = p.Get(ctx, testCred(), "nyc3", inst.ID)
	if got.State != cloud.InstanceRunning || got.Address != d.IPv4 || !got.Public {
		t.Fatalf("get %+v", got)
	}
	// A second server reuses firewalls and the key.
	if _, err := p.Create(ctx, testCred(), createReq(t, "cprv_a-2", apiv1.RoleAgent)); err != nil {
		t.Fatal(err)
	}
	if n := m.Count("firewalls.create"); n != 4 || len(m.Keys) != 1 || m.Count("keys.create") != 1 {
		t.Fatalf("firewalls created %d, keys %d", n, len(m.Keys))
	}
}

func TestCreateIdempotent(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	// A lost create answer: the Droplet exists and is found, not made twice.
	m.Lose["droplets.create"] = 1
	first, err := p.Create(ctx, testCred(), createReq(t, "tok-1"))
	if err != nil {
		t.Fatalf("lost answer: %v", err)
	}
	again, err := p.Create(ctx, testCred(), createReq(t, "tok-1"))
	if err != nil || again.ID != first.ID || len(m.Live()) != 1 || m.Count("droplets.create") != 1 {
		t.Fatalf("retry: %+v %v (live %d)", again, err, len(m.Live()))
	}
	found, err := p.Find(ctx, testCred(), "nyc3", "tok-1")
	if err != nil || found == nil || found.ID != first.ID {
		t.Fatalf("find: %+v %v", found, err)
	}
	if f, err := p.Find(ctx, testCred(), "ams3", "tok-1"); err != nil || f != nil {
		t.Fatalf("find in another region: %+v %v", f, err)
	}
	// A rate limit before creating is retried (429 is safe to retry).
	m.Fail["droplets.create"] = []mockFail{{Status: 429, ID: "too_many_requests", Message: "API Rate limit exceeded."}}
	if _, err := p.Create(ctx, testCred(), createReq(t, "tok-2")); err != nil || len(m.Live()) != 2 {
		t.Fatalf("after 429: %v", err)
	}
	// Concurrent calls for one token make one Droplet.
	var wg sync.WaitGroup
	ids := make([]string, 8)
	errs := make([]error, 8)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inst, err := p.Create(ctx, testCred(), createReq(t, "tok-3"))
			ids[i], errs[i] = inst.ID, err
		}()
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("concurrent %d: %s %v (first %s)", i, ids[i], errs[i], ids[0])
		}
	}
	if len(m.Live()) != 3 {
		t.Fatalf("live droplets %d, want 3", len(m.Live()))
	}
	// Two adapters (a second controller): duplicates are removed, the
	// oldest kept.
	q := m.provider()
	m.Lose["droplets.list"] = 0
	r := createReq(t, "tok-4")
	a1, err := p.Create(ctx, testCred(), r)
	if err != nil {
		t.Fatal(err)
	}
	m.Set(func(s *digitaloceanmock.Server) {
		// A second Droplet with the same token, as a racing controller would make.
		d := *s.Droplets[mustAtoi(a1.ID)]
		d.ID = mustAtoi(a1.ID) + 1000
		d.Tags = slices.Clone(d.Tags)
		s.Droplets[d.ID] = &d
		s.Order = append(s.Order, d.ID)
	})
	a2, err := q.Create(ctx, testCred(), r)
	if err != nil || a2.ID != a1.ID {
		t.Fatalf("second controller: %+v %v", a2, err)
	}
	n := 0
	for _, d := range m.Live() {
		if slices.Contains(d.Tags, tokenTag("tok-4")) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d droplets for one token", n)
	}
}

// Concurrent Creates for different tokens on a fresh team make each
// firewall and the no-password key once: a second eridian-control would
// not follow egress changes and keep old addresses open.
func TestConcurrentCreatesShareFirewalls(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = p.Create(ctx, testCred(), createReq(t, "par-"+strconv.Itoa(i), apiv1.RoleAgent))
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if n := m.Count("firewalls.create"); n != 2 || m.Count("keys.create") != 1 || len(m.Live()) != 6 {
		t.Fatalf("firewalls created %d, keys %d, live %d", n, m.Count("keys.create"), len(m.Live()))
	}
}

func mustAtoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func TestErrors(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	m.DropletLimit = 0
	_, err := p.Create(ctx, testCred(), createReq(t, "lim"))
	if code(err) != apiv1.CodeResourceExhausted || reasonOf(err) != ReasonDropletLimit || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), "droplet limit") {
		t.Fatalf("droplet limit: %v", err)
	}
	m.DropletLimit = 25
	m.SoldOut["nyc3/s-2vcpu-4gb"] = true
	_, err = p.Create(ctx, testCred(), createReq(t, "sold"))
	if code(err) != apiv1.CodeResourceExhausted || reasonOf(err) != ReasonSizeSoldOut || !cloud.IsPermanent(err) {
		t.Fatalf("sold out: %v", err)
	}
	delete(m.SoldOut, "nyc3/s-2vcpu-4gb")
	m.Set(func(s *digitaloceanmock.Server) { s.Denied["tag:create"] = true })
	_, err = p.Create(ctx, testCred(), createReq(t, "scope"))
	if code(err) != apiv1.CodePermissionDenied || reasonOf(err) != ReasonMissingScope || !cloud.IsPermanent(err) {
		t.Fatalf("missing scope: %v", err)
	}
	m.Set(func(s *digitaloceanmock.Server) { delete(s.Denied, "tag:create") })
	// A rate limit that outlasts the retries stays retryable.
	m.Fail["droplets.list"] = fails(5, 429, "too_many_requests", "API Rate limit exceeded.")
	_, err = p.Create(ctx, testCred(), createReq(t, "rate"))
	if code(err) != apiv1.CodeResourceExhausted || reasonOf(err) != ReasonRateLimited || cloud.IsPermanent(err) {
		t.Fatalf("rate limit: %v", err)
	}
	// Server errors are retryable.
	m.Fail["droplets.list"] = fails(5, 503, "service_unavailable", "x")
	if _, err = p.Find(ctx, testCred(), "nyc3", "x"); err == nil || cloud.IsPermanent(err) {
		t.Fatalf("5xx: %v", err)
	}
	// Bad requests.
	bad := createReq(t, "bad")
	bad.Network = "vpc-1"
	if _, err := p.Create(ctx, testCred(), bad); code(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad network: %v", err)
	}
	bad = createReq(t, "bad")
	bad.Image = "fedora-41-x64"
	if _, err := p.Create(ctx, testCred(), bad); code(err) != apiv1.CodeInvalidArgument || reasonOf(err) != apiv1.ReasonUnsupported {
		t.Fatalf("unsupported image: %v", err)
	}
	bad = createReq(t, "bad")
	bad.Control.Sources = nil
	if _, err := p.Create(ctx, testCred(), bad); code(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("no egress: %v", err)
	}
	if _, err := p.FirewallPlan(ctx, testCred(), cloud.FirewallRequest{Region: "nyc3", OS: "windows"}); code(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("windows plan: %v", err)
	}
	// A Windows (or unknown) custom image is refused.
	m.Set(func(s *digitaloceanmock.Server) {
		s.ImagesData = append(s.ImagesData, map[string]any{"id": 9100, "distribution": "Unknown OS", "name": "win2022", "public": false,
			"type": "custom", "status": "available", "min_disk_size": 40, "regions": []any{"nyc3"}, "tags": []any{}})
	})
	bad = createReq(t, "bad")
	bad.Image = "9100"
	if _, err := p.Create(ctx, testCred(), bad); code(err) != apiv1.CodeInvalidArgument || reasonOf(err) != apiv1.ReasonUnsupported {
		t.Fatalf("unknown OS image: %v", err)
	}
	if len(m.Live()) != 0 {
		t.Fatalf("failed creates left droplets: %+v", m.Live())
	}
}

func TestDelete(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, testCred(), createReq(t, "del-1"))
	if err != nil {
		t.Fatal(err)
	}
	inst2, err := p.Create(ctx, testCred(), createReq(t, "del-2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, testCred(), "nyc3", inst.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Get(ctx, testCred(), "nyc3", inst.ID); err != nil || got != nil {
		t.Fatalf("after delete: %+v %v", got, err)
	}
	m.Mu.Lock()
	tokenTagLeft, nodeTag := m.Tags[tokenTag("del-1")], m.Tags[NodeTag]
	m.Mu.Unlock()
	if tokenTagLeft || !nodeTag || len(m.FirewallList()) == 0 || len(m.Live()) != 1 {
		t.Fatalf("delete removed too little or too much: token tag %v node tag %v firewalls %d live %d",
			tokenTagLeft, nodeTag, len(m.FirewallList()), len(m.Live()))
	}
	// Card B8 (real DigitalOcean keeps tags after their last Droplet): the
	// server's own label tag goes with it; the provision tag stays while
	// another Droplet of the provision carries it, then goes too.
	serverTag1 := tagValue("eridian-server") + ":" + tagValue("do-del-1")
	provTag := tagValue("eridian-provision") + ":" + tagValue("cprv_test")
	m.Mu.Lock()
	serverLeft, provKept := m.Tags[serverTag1], m.Tags[provTag]
	m.Mu.Unlock()
	if serverLeft || !provKept {
		t.Fatalf("label tags after first delete: server tag left %v, provision tag kept %v", serverLeft, provKept)
	}
	if err := p.Delete(ctx, testCred(), "nyc3", inst2.ID); err != nil {
		t.Fatal(err)
	}
	m.Mu.Lock()
	var left []string
	for tg := range m.Tags {
		if ownLabelTag(tg) || strings.HasPrefix(tg, TokenTagPrefix) {
			left = append(left, tg)
		}
	}
	nodeTag = m.Tags[NodeTag]
	m.Mu.Unlock()
	if len(left) != 0 || !nodeTag {
		t.Fatalf("per-server tags left after the last delete: %v (shared node tag kept %v)", left, nodeTag)
	}
	// Deleting a missing Droplet succeeds.
	if err := p.Delete(ctx, testCred(), "nyc3", inst.ID); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, testCred(), "nyc3", "123456789"); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, testCred(), "nyc3", "x;y"); code(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad id: %v", err)
	}
}

func TestFirewallPlan(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := cloud.FirewallRequest{Region: "nyc3", Network: DefaultNetwork, Roles: []apiv1.Role{apiv1.RoleLookup}, Nameserver: true,
		Control: cloud.ControlAccess{Sources: []string{egress}}}
	plan, err := p.FirewallPlan(ctx, testCred(), req)
	if err != nil || plan.Lifetime != apiv1.FirewallKept || plan.Validate() != nil {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	got := map[string]int{}
	for _, e := range plan.Entries {
		got[e.Name+"/"+e.Protocol]++
		if e.Action != apiv1.CloudFirewallCreate || e.Kind != apiv1.CloudFirewallObject {
			t.Fatalf("entry %+v", e)
		}
		if e.Name == "eridian-peer" && (!e.Public || !slices.Equal(e.Roles, []apiv1.Role{apiv1.RoleLookup})) {
			t.Fatalf("peer entry for a lookup %+v", e)
		}
		if e.Name == ControlFirewall && (e.Public || !slices.Equal(e.Ports, []int{22, 7405})) {
			t.Fatalf("control entry %+v", e)
		}
	}
	for _, k := range []string{"eridian-control/tcp", "eridian-peer/tcp", "eridian-lookup/tcp", "eridian-dns/udp", "eridian-dns/tcp"} {
		if got[k] != 1 {
			t.Fatalf("plan entries %v lack %s", got, k)
		}
	}
	if m.Count("firewalls.create")+m.Count("tags.create") != 0 {
		t.Fatal("planning changed something")
	}
	// After a create, the firewalls are reused; a new egress address
	// updates the controller access firewall.
	if _, err := p.Create(ctx, testCred(), createReq(t, "fw-1", apiv1.RoleLookup)); err != nil {
		t.Fatal(err)
	}
	plan, _ = p.FirewallPlan(ctx, testCred(), req)
	for _, e := range plan.Entries {
		if e.Name != DNSFirewall && e.Action != apiv1.CloudFirewallReuse {
			t.Fatalf("after create: %+v", e)
		}
	}
	req.Control.Sources = []string{"192.0.2.9/32", "2001:db8:1::9/128"}
	plan, _ = p.FirewallPlan(ctx, testCred(), req)
	for _, e := range plan.Entries {
		if e.Name == ControlFirewall && (e.Action != apiv1.CloudFirewallCreate || !strings.Contains(e.Note, "updates")) {
			t.Fatalf("egress change: %+v", e)
		}
	}
	r := createReq(t, "fw-2", apiv1.RoleLookup)
	r.Control.Sources = req.Control.Sources
	r.Bootstrap.Sources = req.Control.Sources
	p2 := m.provider() // nothing remembered
	if _, err := p2.Create(ctx, testCred(), r); err != nil {
		t.Fatal(err)
	}
	f, _ := m.FirewallByName(ControlFirewall)
	for _, rule := range f.Inbound {
		if !slices.Equal(rule.Sources.Addresses, req.Control.Sources) {
			t.Fatalf("control firewall not updated: %+v", f)
		}
	}
	if len(f.Outbound) != 3 || m.Count("firewalls.update") != 1 {
		t.Fatalf("update: %+v (%d updates)", f, m.Count("firewalls.update"))
	}
	// Listing denied: unknown entries with a note, no failure.
	m.Set(func(s *digitaloceanmock.Server) { s.Denied["firewall:read"] = true })
	plan, err = p.FirewallPlan(ctx, testCred(), req)
	if err != nil || !strings.Contains(plan.Note, "could not list") || plan.Entries[0].Action != apiv1.CloudFirewallUnknown {
		t.Fatalf("denied plan: %+v %v", plan, err)
	}
}

func TestNameserverFirewall(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, testCred(), createReq(t, "ns-1"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = p.Get(ctx, testCred(), "nyc3", inst.ID)
	srv := cloud.NameserverServer{Region: "nyc3", InstanceID: inst.ID, Network: DefaultNetwork, Token: "ns-1", Name: "ns-1"}
	acc, err := p.NameserverFirewall(ctx, testCred(), srv, true)
	if err != nil || acc.AddressFixed || acc.AddressLost == "" || acc.Address == "" || len(acc.Entries) != 2 {
		t.Fatalf("open: %+v %v", acc, err)
	}
	if !slices.Contains(m.TagsOf(mustAtoi(inst.ID)), DNSTag) {
		t.Fatal("droplet not tagged eridian-dns")
	}
	f, ok := m.FirewallByName(DNSFirewall)
	if !ok || len(f.Inbound) != 2 || !slices.Equal(f.Tags, []string{DNSTag}) {
		t.Fatalf("dns firewall %+v", f)
	}
	for _, r := range f.Inbound {
		if r.Ports != "53" || !slices.Equal(r.Sources.Addresses, []string{apiv1.AnyIPv4, apiv1.AnyIPv6}) {
			t.Fatalf("dns rule %+v", r)
		}
	}
	// Opening again changes nothing; a reserved IP makes the address fixed.
	m.Set(func(s *digitaloceanmock.Server) {
		s.Reserved = []digitaloceanmock.ReservedIP{{IP: "192.0.2.53", Region: "nyc3", DropletID: mustAtoi(inst.ID)}}
	})
	acc, err = p.NameserverFirewall(ctx, testCred(), srv, true)
	if err != nil || !acc.AddressFixed || acc.Address != "192.0.2.53" || m.Count("tags.assign") != 1 {
		t.Fatalf("reserved: %+v %v (assign %d)", acc, err, m.Count("tags.assign"))
	}
	// Closing removes the tag; the firewall stays for other servers.
	acc, err = p.NameserverFirewall(ctx, testCred(), srv, false)
	if err != nil || len(acc.Entries) != 0 || slices.Contains(m.TagsOf(mustAtoi(inst.ID)), DNSTag) {
		t.Fatalf("close: %+v %v", acc, err)
	}
	if _, err := p.NameserverFirewall(ctx, testCred(), srv, false); err != nil || m.Count("tags.unassign") != 1 {
		t.Fatalf("close again: %v", err)
	}
	// Without reserved_ip:read the answer says it cannot tell.
	m.Set(func(s *digitaloceanmock.Server) { s.Denied["reserved_ip:read"] = true })
	acc, err = p.NameserverFirewall(ctx, testCred(), srv, true)
	if err != nil || acc.AddressFixed || !strings.Contains(acc.Note, "reserved_ip:read") {
		t.Fatalf("no reserved_ip:read: %+v %v", acc, err)
	}
	// Without droplet:update tagging fails permanently, naming the scope problem.
	m.Set(func(s *digitaloceanmock.Server) { s.Denied["droplet:update"] = true })
	if _, err := p.NameserverFirewall(ctx, testCred(), srv, false); code(err) != apiv1.CodePermissionDenied {
		t.Fatalf("no droplet:update: %v", err)
	}
}

// User data and the token never reach logs or errors; the request log of
// the mock is not inspected here (restapi has its own redaction tests).
func TestNoSecretInErrors(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	m.Fail["droplets.create"] = fails(1, 422, "unprocessable_entity", "bad token "+digitaloceanmock.Token)
	_, err := p.Create(ctx, testCred(), createReq(t, "s-1"))
	if err == nil {
		t.Fatal("no error")
	}
	noToken(t, err)
	b, _ := json.Marshal(err)
	if strings.Contains(string(b), digitaloceanmock.Token) {
		t.Fatal("token in encoded error")
	}
}

func fails(n, status int, id, msg string) []mockFail {
	out := make([]mockFail, n)
	for i := range out {
		out[i] = mockFail{Status: status, ID: id, Message: msg}
	}
	return out
}

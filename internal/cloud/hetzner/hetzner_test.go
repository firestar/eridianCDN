package hetzner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/hetzner/hetznermock"
)

const egress = "198.51.100.7/32"
const egress6 = "2001:db8:ffff::7/128"

func bootstrap(t *testing.T) cloud.Bootstrap {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := ssh.NewPublicKey(pub)
	return cloud.Bootstrap{NodeName: "hz-1", Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Sources: []string{egress},
		SSHUser: "eridian-boot", SSHAuthorizedKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))}
}

func createReq(t *testing.T, token string) cloud.CreateRequest {
	return cloud.CreateRequest{Token: token, Name: "hz-1", Region: "fsn1", Image: "161547269", Size: "cx23", Network: Network, DiskGiB: 40,
		Tags:      map[string]string{"eridian-provision": "cprv_test", "eridian-server": "hz-1", "eridian-account": "cacc_test"},
		Bootstrap: bootstrap(t), Control: cloud.ControlAccess{Sources: []string{egress, egress6}, ControlPort: 7405}, Web: true}
}

func noSecret(t *testing.T, err error) {
	t.Helper()
	if err != nil && (strings.Contains(err.Error(), hetznermock.Token) || strings.Contains(err.Error(), hetznermock.ReadOnlyToken)) {
		t.Fatalf("token in error: %v", err)
	}
}

func TestCredentialShape(t *testing.T) {
	p := New(Options{})
	for _, data := range []string{`not json`, `{"api_token":""}`, `{"api_token":"short"}`, `{"api_token":"` + strings.Repeat("x", 63) + `!"}`} {
		_, err := p.Validate(context.Background(), cloud.Credential{Ref: "hz", Data: []byte(data)})
		var e *apiv1.Error
		if !errors.As(err, &e) || e.Field != "data.api_token" || !cloud.IsPermanent(err) || apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
			t.Fatalf("%s: %v", data, err)
		}
		if strings.Contains(err.Error(), "short") || strings.Contains(err.Error(), "xxxx") {
			t.Fatalf("credential value in error: %v", err)
		}
	}
}

func TestValidate(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	acc, err := p.Validate(ctx, goodCred)
	if err != nil || len(acc.Missing) != 0 || !strings.Contains(acc.ProviderAccount, "EUR") {
		t.Fatalf("validate: %+v %v", acc, err)
	}
	if len(acc.Unverified) < 2 || !strings.Contains(strings.Join(acc.Unverified, " "), "limits") {
		t.Fatalf("limits and stock must be reported unverified: %v", acc.Unverified)
	}
	// The write check made one free SSH key and nothing billable; again,
	// it rewrites the key's labels instead of creating another.
	if _, err := p.Validate(ctx, goodCred); err != nil {
		t.Fatal(err)
	}
	if m.Count("ssh_keys.create") != 1 || m.Count("ssh_keys.update") != 1 || m.Count("servers.create") != 0 ||
		m.Count("firewalls.create") != 0 || len(m.Keys) != 1 {
		t.Fatalf("validate wrote more than the SSH key: keys=%d create=%d update=%d", len(m.Keys), m.Count("ssh_keys.create"), m.Count("ssh_keys.update"))
	}
	// A read-only token: Read & Write missing, with help.
	acc, err = m.provider().Validate(ctx, testCred(hetznermock.ReadOnlyToken))
	if err != nil || !slices.Contains(acc.Missing, PermissionReadWrite) || len(acc.Help) != 1 {
		t.Fatalf("read-only: %+v %v", acc, err)
	}
	// A token the API rejects: permanent, names what to do, no token.
	bad := testCred(strings.Repeat("Z", 64))
	_, err = p.Validate(ctx, bad)
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), "Read & Write") {
		t.Fatalf("bad token: %v", err)
	}
	if strings.Contains(err.Error(), strings.Repeat("Z", 64)) {
		t.Fatalf("token in error: %v", err)
	}
}

func TestCatalog(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	regions, err := p.Regions(ctx, goodCred)
	if err != nil || len(regions) != 6 {
		t.Fatalf("regions: %v %v", regions, err)
	}
	geo := map[string]string{}
	for _, r := range regions {
		geo[r.ID] = r.Geography
	}
	if geo["fsn1"] != "Europe" || geo["ash"] != "North America" || geo["sin"] != "Asia Pacific" {
		t.Fatalf("geography: %v", geo)
	}
	o, err := p.RegionCatalog(ctx, goodCred, "fsn1")
	if err != nil {
		t.Fatal(err)
	}
	if o.Currency != "EUR" || !o.PricesIncluded || len(o.Networks) != 1 || o.Networks[0].ID != Network {
		t.Fatalf("offer: %+v", o)
	}
	sizes := map[string]apiv1.CloudSize{}
	for _, z := range o.Sizes {
		sizes[z.ID] = z
	}
	cx := sizes["cx23"]
	// 3.49 server + 0.50 primary IPv4 + 0.00 IPv6, net.
	if cx.MonthlyNativeMicros != 3_990_000 || cx.IncludedDiskGiB != 40 || cx.IncludedTrafficBytes == nil || *cx.IncludedTrafficBytes != 20<<40 ||
		cx.Arch != "amd64" || cx.VCPU != 2 || cx.MemoryMiB != 4096 || cx.OS != "linux" || cx.Disabled {
		t.Fatalf("cx23: %+v", cx)
	}
	if sizes["cax11"].Arch != "arm64" || sizes["ccx13"].Family != "ccx" {
		t.Fatalf("arm/family: %+v %+v", sizes["cax11"], sizes["ccx13"])
	}
	if _, ok := sizes["cx11"]; ok {
		t.Fatal("a type past its unavailable_after date is offered")
	}
	// Prices differ by location; sold out is listed disabled.
	n, _ := p.RegionCatalog(ctx, goodCred, "nbg1")
	ash, _ := p.RegionCatalog(ctx, goodCred, "ash")
	for _, z := range n.Sizes {
		if z.ID == "cpx22" && (!z.Disabled || z.Reason != apiv1.ReasonUnavailable || !strings.Contains(z.Detail, "sold out")) {
			t.Fatalf("sold out cpx22 in nbg1: %+v", z)
		}
	}
	for _, z := range ash.Sizes {
		if z.ID == "cpx22" && (z.MonthlyNativeMicros != 8_490_000 || *z.IncludedTrafficBytes != 1<<40) {
			t.Fatalf("cpx22 in ash: %+v", z)
		}
	}
	imgs := map[string]apiv1.CloudOption{}
	for _, im := range o.Images {
		imgs[im.ID] = im
	}
	if u := imgs["161547269"]; u.Family != "ubuntu-24.04" || u.PackageFormat != "deb" || u.Arch != "amd64" || u.Source != apiv1.ImageOfficial {
		t.Fatalf("ubuntu: %+v", u)
	}
	if u := imgs["161547270"]; u.Arch != "arm64" {
		t.Fatalf("ubuntu arm: %+v", u)
	}
	if r := imgs["120000001"]; r.Family != "rocky-9" || r.PackageFormat != "rpm" {
		t.Fatalf("rocky: %+v", r)
	}
	if f := imgs["120000002"]; f.Family != "" || f.PackageFormat != "rpm" || f.Disabled {
		t.Fatalf("fedora: %+v", f)
	}
	if s := imgs["130000001"]; !s.Eridian || s.Source != apiv1.ImageAccount {
		t.Fatalf("snapshot: %+v", s)
	}
	// The currency is the project owner's, never assumed.
	m.set(func(m *mockHZ) { m.Currency = "USD" })
	if o, _ := p.RegionCatalog(ctx, goodCred, "fsn1"); o.Currency != "USD" {
		t.Fatalf("currency: %s", o.Currency)
	}
	if _, err := p.RegionCatalog(ctx, goodCred, "mars1"); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("unknown location: %v", err)
	}
	// Typed images.
	if _, err := p.ResolveImage(ctx, goodCred, "fsn1", "ubuntu-24.04"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("ambiguous name: %v", err)
	}
	if im, err := p.ResolveImage(ctx, goodCred, "fsn1", "ubuntu-24.04:arm64"); err != nil || im.ID != "161547270" || im.Source != apiv1.ImageSpecific {
		t.Fatalf("name:arch: %+v %v", im, err)
	}
	if _, err := p.ResolveImage(ctx, goodCred, "fsn1", "999"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("unknown id: %v", err)
	}
	// v1 catalog: native prices only, USD left to the engine.
	c, err := p.Catalog(ctx, goodCred)
	if err != nil || c.Currency != "USD" || c.NativeCurrency != "USD" || len(c.Regions) != 6 || len(c.Sizes) == 0 {
		t.Fatalf("v1: %+v %v", c.Regions, err)
	}
}

func TestDecimalMicros(t *testing.T) {
	for in, want := range map[string]int64{"4.5900000000": 4_590_000, "0.0000005": 1, "0.0000004": 0, "12": 12_000_000, "0.1234565": 123_457} {
		if got, ok := decimalMicros(in); !ok || got != want {
			t.Errorf("%s: %d %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "x", "-1"} {
		if _, ok := decimalMicros(in); ok {
			t.Errorf("%q accepted", in)
		}
	}
}

// The server is created powered off with its firewalls and powered on
// only once every firewall is applied: never reachable unfiltered.
func TestCreateHeldUntilFirewallsApplied(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.FirewallPolls = 2
	p := m.provider()
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_held-1"))
	if err != nil {
		t.Fatal(err)
	}
	if inst.State != cloud.InstancePending || !inst.Public || !strings.HasPrefix(inst.Address, "203.0.113.") {
		t.Fatalf("instance: %+v", inst)
	}
	live := m.Live()
	if len(live) != 1 || live[0].StartAfterCreate || live[0].Status != "off" || live[0].Labels[HeldLabel] == "" {
		t.Fatalf("server not held off: %+v", live)
	}
	for i := 0; i < 5 && inst.State != cloud.InstanceRunning; i++ {
		got, err := p.Get(ctx, goodCred, "fsn1", inst.ID)
		if err != nil {
			t.Fatal(err)
		}
		inst = *got
	}
	live = m.Live()
	if inst.State != cloud.InstanceRunning || live[0].UnfilteredStart || live[0].Labels[HeldLabel] != "" {
		t.Fatalf("after firewalls applied: %+v %+v", inst, live[0])
	}
	sv := live[0]
	names := m.FirewallNames(sv.ID)
	if !slices.Equal(names, []string{ControlFirewall, "eridian-roles-agent-edge", WebFirewall}) {
		t.Fatalf("firewalls: %v", names)
	}
	ctl, _ := m.FirewallByName(ControlFirewall)
	for _, r := range ctl.Rules {
		if r.Direction != "in" || r.Protocol != "tcp" || !slices.Equal(r.SourceIPs, []string{egress, egress6}) {
			t.Fatalf("control rule: %+v", r)
		}
	}
	if len(ctl.Rules) != 2 || ctl.Rules[0].Port != "22" || ctl.Rules[1].Port != "7405" || ctl.Labels[ManagedLabel] != "true" {
		t.Fatalf("control firewall: %+v", ctl)
	}
	roles, _ := m.FirewallByName("eridian-roles-agent-edge")
	if len(roles.Rules) != 2 || roles.Rules[0].Port != "7401" || roles.Rules[1].Port != "7403" ||
		!slices.Equal(roles.Rules[0].SourceIPs, AnySources) {
		t.Fatalf("roles firewall: %+v", roles)
	}
	web, _ := m.FirewallByName(WebFirewall)
	if len(web.Rules) != 2 || web.Rules[0].Port != "80" || web.Rules[1].Port != "443" || !slices.Equal(web.Rules[1].SourceIPs, AnySources) {
		t.Fatalf("web firewall: %+v", web)
	}
	if len(sv.SSHKeys) != 1 || !strings.HasPrefix(sv.UserData, "#!/bin/sh") || sv.Labels[TokenLabel] != "cprv_held-1" ||
		sv.Labels["eridian-provision"] != "cprv_test" || sv.Name != "cprv-held-1" {
		t.Fatalf("server: keys=%v labels=%v name=%s", sv.SSHKeys, sv.Labels, sv.Name)
	}
	// A lookup-only server also gets the peer port; no web without an edge.
	req := createReq(t, "cprv_held-2")
	req.Bootstrap.Roles, req.Web = []apiv1.Role{apiv1.RoleLookup}, true
	inst2, err := p.Create(ctx, goodCred, req)
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := strconv.ParseInt(inst2.ID, 10, 64)
	if names := m.FirewallNames(id2); !slices.Equal(names, []string{ControlFirewall, "eridian-roles-agent-lookup"}) {
		t.Fatalf("lookup firewalls: %v", names)
	}
	// No controller egress: refused before anything is created.
	req = createReq(t, "cprv_held-3")
	req.Control.Sources = nil
	if _, err := p.Create(ctx, goodCred, req); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) {
		t.Fatalf("no egress: %v", err)
	}
}

// A power-on refused as locked keeps the server held and off; a later Get
// powers it on (the held label is not cleared before the server starts).
func TestHeldServerLockedPowerOnStaysHeld(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.set(func(m *mockHZ) {
		for i := 0; i < 10; i++ {
			m.Fail["servers.poweron"] = append(m.Fail["servers.poweron"], mockFail{Status: 423, Code: "locked", Message: "server is locked"})
		}
	})
	p := m.provider()
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_locked-1"))
	if err != nil {
		t.Fatal(err)
	}
	if live := m.Live(); inst.State != cloud.InstancePending || live[0].Status != "off" || live[0].Labels[HeldLabel] == "" {
		t.Fatalf("locked power-on: %+v %+v", inst, live[0])
	}
	for i := 0; i < 12 && inst.State != cloud.InstanceRunning; i++ {
		got, err := p.Get(ctx, goodCred, "fsn1", inst.ID)
		if err != nil {
			t.Fatal(err)
		}
		inst = *got
	}
	if live := m.Live(); inst.State != cloud.InstanceRunning || live[0].Labels[HeldLabel] != "" {
		t.Fatalf("after the lock cleared: %+v %+v", inst, live[0])
	}
}

// A held server whose firewalls were removed is never started.
func TestHeldServerWithoutFirewallStaysOff(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.FirewallPolls = 5
	p := m.provider()
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_nofw-1"))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := strconv.ParseInt(inst.ID, 10, 64)
	m.set(func(m *mockHZ) { m.Servers[id].Firewalls = nil })
	if _, err := p.Get(ctx, goodCred, "fsn1", inst.ID); !cloud.IsPermanent(err) || !strings.Contains(err.Error(), "no firewall") {
		t.Fatalf("held server without firewall: %v", err)
	}
	if m.Live()[0].Status != "off" || m.Count("servers.poweron") != 0 {
		t.Fatal("powered on without a firewall")
	}
}

// Never two servers for one token: a lost create response, a retry and
// concurrent calls all end with one server.
func TestCreateIdempotent(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	m.set(func(m *mockHZ) { m.Lose["servers.create"] = 1 })
	// B7: the lost answer is recovered in the same call (lookup by token).
	first, err := p.Create(ctx, goodCred, createReq(t, "cprv_lost-1"))
	if err != nil || first.ID == "" {
		t.Fatalf("lost response not recovered: %+v %v", first, err)
	}
	if len(m.Live()) != 1 {
		t.Fatal("the lost create did not create the server")
	}
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_lost-1"))
	if err != nil || len(m.Live()) != 1 || m.Count("servers.create") != 1 {
		t.Fatalf("retry after a lost response: %v servers=%d creates=%d", err, len(m.Live()), m.Count("servers.create"))
	}
	if f, err := p.Find(ctx, goodCred, "fsn1", "cprv_lost-1"); err != nil || f == nil || f.ID != inst.ID {
		t.Fatalf("find: %+v %v", f, err)
	}
	if f, err := p.Find(ctx, goodCred, "fsn1", "cprv_other-1"); err != nil || f != nil {
		t.Fatalf("find other: %+v %v", f, err)
	}
	// Concurrent calls with one token.
	var wg sync.WaitGroup
	ids := make([]string, 8)
	errs := make([]error, 8)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			in, err := p.Create(ctx, goodCred, createReq(t, "cprv_race-1"))
			ids[i], errs[i] = in.ID, err
		}(i)
	}
	wg.Wait()
	count := 0
	for _, s := range m.Live() {
		if s.Labels[TokenLabel] == "cprv_race-1" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%d servers for one token", count)
	}
	for i := range ids {
		if errs[i] == nil && ids[i] != ids[0] && ids[0] != "" {
			t.Fatalf("different servers returned: %v", ids)
		}
		if errs[i] != nil && cloud.IsPermanent(errs[i]) {
			t.Fatalf("concurrent call failed permanently: %v", errs[i])
		}
	}
	// The name taken by a server Eridian did not create: permanent.
	m.set(func(m *mockHZ) {
		m.Servers[9999] = &hetznermock.Srv{ID: 9999, Name: serverName("cprv_taken-1"), Status: "running", Labels: map[string]string{}}
	})
	if _, err := p.Create(ctx, goodCred, createReq(t, "cprv_taken-1")); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) {
		t.Fatalf("foreign name: %v", err)
	}
}

func TestCreateErrors(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		setup func(m *mockHZ)
		req   func(r *cloud.CreateRequest)
		code  apiv1.Code
		perm  bool
		text  string
	}{
		{"project limit", func(m *mockHZ) {
			m.Fail["servers.create"] = []mockFail{{Status: 403, Code: "resource_limit_exceeded", Message: "server limit exceeded"}}
		}, nil, apiv1.CodeResourceExhausted, true, "project limit"},
		{"sold out", nil, func(r *cloud.CreateRequest) { r.Region, r.Size = "nbg1", "cpx22" }, apiv1.CodeResourceExhausted, true, "sold out"},
		{"sold out at action", func(m *mockHZ) { m.ActionFail["create_server"] = "resource_unavailable" }, nil, apiv1.CodeResourceExhausted, true, "resource_unavailable"},
		{"read-only", nil, nil, apiv1.CodePermissionDenied, true, "Read & Write"},
		{"rate limit exhausted", func(m *mockHZ) {
			for i := 0; i < 6; i++ {
				m.Fail["servers.create"] = append(m.Fail["servers.create"], mockFail{Status: 429, Code: "rate_limit_exceeded", Message: "limit", RetryAfter: "1"})
			}
		}, nil, apiv1.CodeResourceExhausted, false, "rate limit"},
		{"maintenance", func(m *mockHZ) {
			m.Fail["servers.create"] = []mockFail{{Status: 403, Code: "maintenance", Message: "maintenance"}}
		}, nil, apiv1.CodeUnavailable, false, "maintenance"},
		{"bad input", nil, func(r *cloud.CreateRequest) { r.Size = "zz99" }, apiv1.CodeInvalidArgument, true, "invalid_input"},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := newMock(t)
			if c.setup != nil {
				m.set(c.setup)
			}
			p := m.provider()
			cred := goodCred
			if c.name == "read-only" {
				cred = testCred(hetznermock.ReadOnlyToken)
			}
			req := createReq(t, fmt.Sprintf("cprv_err-%d", i))
			if c.req != nil {
				c.req(&req)
			}
			_, err := p.Create(ctx, cred, req)
			noSecret(t, err)
			if apiv1.CodeOf(err) != c.code || cloud.IsPermanent(err) != c.perm || !strings.Contains(err.Error(), c.text) {
				t.Fatalf("got %v (code %s permanent %v)", err, apiv1.CodeOf(err), cloud.IsPermanent(err))
			}
		})
	}
	// A 429 with Retry-After is retried (also for POST) and then succeeds.
	m := newMock(t)
	m.set(func(m *mockHZ) {
		m.Fail["servers.create"] = []mockFail{{Status: 429, Code: "rate_limit_exceeded", Message: "limit", RetryAfter: "1"}}
	})
	if _, err := m.provider().Create(ctx, goodCred, createReq(t, "cprv_429-1")); err != nil || len(m.Live()) != 1 {
		t.Fatalf("429 then success: %v", err)
	}
}

func TestDelete(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_del-1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, goodCred, "fsn1", inst.ID); err != nil {
		t.Fatal(err)
	}
	if len(m.Live()) != 0 || len(m.IPs) != 0 {
		t.Fatalf("left behind: servers=%d ips=%d", len(m.Live()), len(m.IPs))
	}
	// Deleting a missing server succeeds; firewalls are kept (shared).
	if err := p.Delete(ctx, goodCred, "fsn1", inst.ID); err != nil {
		t.Fatalf("delete missing: %v", err)
	}
	if _, ok := m.FirewallByName(ControlFirewall); !ok {
		t.Fatal("shared firewall deleted")
	}
	// Leftover auto-delete IPs are removed; an operator's fixed IP is kept.
	m.set(func(m *mockHZ) { m.KeepIPsOnDelete = true })
	inst, err = p.Create(ctx, goodCred, createReq(t, "cprv_del-2"))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := strconv.ParseInt(inst.ID, 10, 64)
	var fixed int64
	m.set(func(m *mockHZ) { fixed = m.Servers[id].IPv4; m.IPs[fixed].AutoDelete = false })
	m.set(func(m *mockHZ) { m.ActionPolls = 2 })
	if err := p.Delete(ctx, goodCred, "fsn1", inst.ID); err != nil {
		t.Fatal(err)
	}
	if len(m.Live()) != 0 || len(m.IPs) != 1 || m.IPs[fixed] == nil {
		t.Fatalf("after delete: servers=%d ips=%v", len(m.Live()), m.IPs)
	}
	if err := p.Delete(ctx, goodCred, "fsn1", "abc"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad id: %v", err)
	}
}

// The control firewall follows the controller's egress; a firewall with
// that name Eridian did not create is used as it is.
func TestControlFirewallFollowsEgress(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	if _, err := p.Create(ctx, goodCred, createReq(t, "cprv_fw-1")); err != nil {
		t.Fatal(err)
	}
	req := createReq(t, "cprv_fw-2")
	req.Control.Sources = []string{"192.0.2.9/32"}
	if _, err := p.Create(ctx, goodCred, req); err != nil {
		t.Fatal(err)
	}
	ctl, _ := m.FirewallByName(ControlFirewall)
	if m.Count("firewalls.set_rules") != 1 || !slices.Equal(ctl.Rules[0].SourceIPs, []string{"192.0.2.9/32"}) {
		t.Fatalf("control firewall not updated: %+v", ctl.Rules)
	}
	// Someone else's eridian-control is never changed.
	m2 := newMock(t)
	m2.set(func(m *mockHZ) {
		m.FWs[1] = &hetznermock.Firewall{ID: 1, Name: ControlFirewall, Labels: map[string]string{},
			Rules: []hetznermock.Rule{{Direction: "in", Protocol: "tcp", Port: "22", SourceIPs: []string{"10.0.0.0/8"}}}}
	})
	if _, err := m2.provider().Create(ctx, goodCred, createReq(t, "cprv_fw-3")); err != nil {
		t.Fatal(err)
	}
	if m2.Count("firewalls.set_rules") != 0 || m2.FWs[1].Rules[0].SourceIPs[0] != "10.0.0.0/8" {
		t.Fatal("foreign firewall changed")
	}
}

func TestFirewallPlan(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	req := cloud.FirewallRequest{Region: "fsn1", Network: Network, Roles: []apiv1.Role{apiv1.RoleEdge}, OS: "linux",
		Control: cloud.ControlAccess{Sources: []string{egress}, ControlPort: 7405}, Web: true, Nameserver: true}
	plan, err := p.FirewallPlan(ctx, goodCred, req)
	if err != nil || plan.Lifetime != apiv1.FirewallKept {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	got := map[string]apiv1.CloudFirewallEntry{}
	for _, e := range plan.Entries {
		got[e.Name+"/"+e.Protocol] = e
		if e.Kind != apiv1.CloudFirewallObject || e.Action != apiv1.CloudFirewallCreate {
			t.Fatalf("entry: %+v", e)
		}
	}
	if c := got[ControlFirewall+"/tcp"]; !slices.Equal(c.Ports, []int{22, 7405}) || c.Public || c.Purpose != apiv1.FirewallPurposeController {
		t.Fatalf("control: %+v", c)
	}
	if e := got["eridian-roles-edge/tcp"]; !slices.Equal(e.Ports, []int{7403}) || !e.Public || !slices.Equal(e.Sources, AnySources) {
		t.Fatalf("edge: %+v", e)
	}
	if w := got[WebFirewall+"/tcp"]; !slices.Equal(w.Ports, []int{80, 443}) || !w.Public {
		t.Fatalf("web: %+v", w)
	}
	if d, u := got[DNSFirewall+"/tcp"], got[DNSFirewall+"/udp"]; !slices.Equal(d.Ports, []int{53}) || !slices.Equal(u.Ports, []int{53}) || !u.Public {
		t.Fatalf("dns: %+v %+v", d, u)
	}
	if m.Count("firewalls.create") != 0 {
		t.Fatal("planning created a firewall")
	}
	// After a create the firewalls are reused.
	cr := createReq(t, "cprv_plan-1")
	cr.Bootstrap.Roles = []apiv1.Role{apiv1.RoleEdge}
	if _, err := p.Create(ctx, goodCred, cr); err != nil {
		t.Fatal(err)
	}
	plan, _ = p.FirewallPlan(ctx, goodCred, req)
	for _, e := range plan.Entries {
		if e.Name != DNSFirewall && e.Action != apiv1.CloudFirewallReuse {
			t.Fatalf("after create: %+v", e)
		}
	}
}

func TestNameserverFirewall(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_ns-1"))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := strconv.ParseInt(inst.ID, 10, 64)
	srv := cloud.NameserverServer{Region: "fsn1", InstanceID: inst.ID, Network: Network, Name: "hz-1", OS: "linux"}
	// Closing a server that never had it changes nothing.
	if _, err := p.NameserverFirewall(ctx, goodCred, srv, false); err != nil || m.Count("firewalls.remove_from_resources") != 0 {
		t.Fatalf("close never opened: %v", err)
	}
	for i := 0; i < 2; i++ {
		acc, err := p.NameserverFirewall(ctx, goodCred, srv, true)
		if err != nil || len(acc.Entries) != 2 || acc.Address == "" || acc.AddressFixed || acc.AddressLost != "replaced" {
			t.Fatalf("open %d: %+v %v", i, acc, err)
		}
	}
	if !slices.Contains(m.FirewallNames(id), DNSFirewall) || m.Count("firewalls.apply_to_resources") != 1 {
		t.Fatalf("dns firewall not applied once: %v", m.FirewallNames(id))
	}
	dns, _ := m.FirewallByName(DNSFirewall)
	if len(dns.Rules) != 2 || dns.Rules[0].Protocol != "udp" || dns.Rules[1].Protocol != "tcp" || !slices.Equal(dns.Rules[0].SourceIPs, AnySources) {
		t.Fatalf("dns rules: %+v", dns.Rules)
	}
	if acc, err := p.NameserverFirewall(ctx, goodCred, srv, false); err != nil || len(acc.Entries) != 0 || slices.Contains(m.FirewallNames(id), DNSFirewall) {
		t.Fatalf("close: %+v %v", acc, err)
	}
	// A primary IPv4 with auto_delete off is a fixed address.
	m.set(func(m *mockHZ) { m.IPs[m.Servers[id].IPv4].AutoDelete = false })
	if acc, err := p.NameserverFirewall(ctx, goodCred, srv, true); err != nil || !acc.AddressFixed || acc.AddressLost != "" {
		t.Fatalf("fixed: %+v %v", acc, err)
	}
	srv.InstanceID = "424242"
	if _, err := p.NameserverFirewall(ctx, goodCred, srv, true); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("missing server: %v", err)
	}
}

// The call log never carries the token (the mock logs paths only) and the
// adapter's errors never do either (checked across the tests with
// noSecret); here: a 401 on every path.
func TestNoTokenInLogsOrErrors(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	_, err := p.Create(context.Background(), testCred(strings.Repeat("Q", 64)), createReq(t, "cprv_tok-1"))
	if err == nil || strings.Contains(err.Error(), strings.Repeat("Q", 64)) {
		t.Fatalf("err: %v", err)
	}
	for _, c := range m.Redacted() {
		if strings.Contains(c.Path, "QQQQ") {
			t.Fatalf("token in call log: %+v", c)
		}
	}
}

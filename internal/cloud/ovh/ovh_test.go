package ovh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/ovh/ovhmock"
)

const (
	ubuntuImage  = "a0000000-0000-4000-8000-000000000001"
	windowsImage = "a0000000-0000-4000-8000-000000000004"
)

var egress = []string{"203.0.113.7/32", "2001:db8::7/128"}

func testBootstrap(t *testing.T) cloud.Bootstrap {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := ssh.NewPublicKey(pub)
	return cloud.Bootstrap{NodeName: "gra-1", Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Sources: egress,
		SSHUser: "eridian-bootstrap", SSHAuthorizedKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))}
}

func createReq(t *testing.T, token string) cloud.CreateRequest {
	return cloud.CreateRequest{Token: token, Name: "gra-1", Region: "GRA11", Image: ubuntuImage, Size: "b3-8", Network: Network,
		Tags: map[string]string{"eridian-provision": "cprv_1"}, Bootstrap: testBootstrap(t),
		Control: cloud.ControlAccess{Sources: egress, ControlPort: 7405}, Web: true}
}

func TestCredentialShape(t *testing.T) {
	p := New(Options{})
	for _, c := range []struct{ data, field string }{
		{`not json`, "data.user_name"},
		{`{"user_name":"bob","password":"` + ovhmock.Password + `","project_id":"` + ovhmock.ProjectID + `"}`, "data.user_name"},
		{`{"user_name":"user-abcdef","password":"short","project_id":"` + ovhmock.ProjectID + `"}`, "data.password"},
		{`{"user_name":"user-abcdef","password":"` + ovhmock.Password + `","project_id":"xyz"}`, "data.project_id"},
		{`{"user_name":"user-abcdef","password":"` + ovhmock.Password + `","project_id":"` + ovhmock.ProjectID + `","auth_url":"https://auth.cloud.ovh.net.evil.com/v3"}`, "data.auth_url"},
		{`{"user_name":"user-abcdef","password":"` + ovhmock.Password + `","project_id":"` + ovhmock.ProjectID + `","subsidiary":"XX"}`, "data.subsidiary"},
		{`{"user_name":"user-abcdef","password":"` + ovhmock.Password + `","project_id":"` + ovhmock.ProjectID + `","auth_url":"https://auth.cloud.ovh.us/v3","subsidiary":"FR"}`, "data.subsidiary"},
	} {
		_, err := p.account(cloud.Credential{Ref: "x", Data: []byte(c.data)})
		var ae *apiv1.Error
		if err == nil || !cloud.IsPermanent(err) || !errorsAs(err, &ae) || ae.Field != c.field || strings.Contains(err.Error(), ovhmock.Password) {
			t.Errorf("%s: %v (field %v)", c.data, err, ae)
		}
	}
	a, err := p.account(credFor(ovhmock.User, "ie"))
	if err != nil || a.sec.Subsidiary != "IE" {
		t.Fatalf("lower-case subsidiary: %+v %v", a, err)
	}
	us, err := p.account(cloud.Credential{Data: []byte(`{"user_name":"user-abcdef","password":"` + ovhmock.Password + `","project_id":"` +
		ovhmock.ProjectID + `","auth_url":"https://auth.cloud.ovh.us/v3"}`)})
	if sub, ok := us.sec.SubsidiaryOrDefault(); err != nil || !ok || sub.ID != "US" || sub.PriceHost != apiv1.OVHAPIUS {
		t.Fatalf("US default: %+v %v", sub, err)
	}
	eu, _ := p.account(credFor(ovhmock.User, ""))
	if _, ok := eu.sec.SubsidiaryOrDefault(); ok {
		t.Fatal("no subsidiary must be guessed for OVHcloud Europe users")
	}
}

func errorsAs(err error, target **apiv1.Error) bool {
	for e := err; e != nil; {
		if ae, ok := e.(*apiv1.Error); ok {
			*target = ae
			return true
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		e = u.Unwrap()
	}
	return false
}

func TestEndpointAllowList(t *testing.T) {
	p := New(Options{})
	for raw, want := range map[string]bool{
		"https://compute.gra11.cloud.ovh.net/v2.1":       true,
		"https://network.compute.gra11.cloud.ovh.net/":   true,
		"https://compute.us-east-va-1.cloud.ovh.us/v2.1": true,
		"https://image.compute.bhs5.cloud.ovh.ca":        true,
		"https://x.ovh.net:443/v2":                       true,
		"http://compute.gra11.cloud.ovh.net/v2.1":        false,
		"https://compute.gra11.cloud.ovh.net:8443/v2.1":  false,
		"https://evil.example.com/v2.1":                  false,
		"https://ovh.net.evil.com/v2.1":                  false,
		"https://xovh.net/v2.1":                          false,
		"https://user:pw@compute.gra11.cloud.ovh.net/":   false,
		"https://compute.gra11.cloud.ovh.net/?x=1":       false,
		"https://ovh.com/":                               false,
		"http://127.0.0.1:8080/compute":                  false,
	} {
		if got := p.allowedEndpoint(raw); got != want {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
	if !New(Options{AllowLoopback: true}).allowedEndpoint("http://127.0.0.1:8080/compute") {
		t.Error("loopback must be allowed for mocks")
	}
}

func TestValidate(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	acc, err := p.Validate(ctx, goodCred)
	if err != nil || len(acc.Missing) != 0 || !strings.Contains(acc.ProviderAccount, ovhmock.ProjectID) || !strings.Contains(acc.ProviderAccount, "IE") {
		t.Fatalf("good: %+v %v", acc, err)
	}
	if len(acc.Unverified) < 3 || !slices.ContainsFunc(acc.Unverified, func(s string) bool { return strings.Contains(s, "sbg5") || strings.Contains(s, "SBG5") }) {
		t.Fatalf("unverified (quota, stock, server create, foreign endpoint): %q", acc.Unverified)
	}
	m.Mu.Lock()
	for _, g := range m.Groups {
		if strings.HasPrefix(g.Name, "eridian-access-check") {
			t.Errorf("access check group left: %s", g.Name)
		}
	}
	for n := range m.Keypairs {
		t.Errorf("keypair left: %s", n)
	}
	m.Mu.Unlock()

	acc, err = p.Validate(ctx, credFor(ovhmock.NoSecurityUser, "IE"))
	if err != nil || !slices.Equal(acc.Missing, []string{RoleNetworkSecurity}) || len(acc.Help) != 1 {
		t.Fatalf("no security role: %+v %v", acc, err)
	}
	acc, err = p.Validate(ctx, credFor(ovhmock.ReadOnlyUser, "IE"))
	if err != nil || !slices.Contains(acc.Missing, RoleCompute) || !slices.Contains(acc.Missing, RoleNetworkSecurity) {
		t.Fatalf("read only: %+v %v", acc, err)
	}
	acc, err = p.Validate(ctx, credFor(ovhmock.User, ""))
	if err != nil || !slices.ContainsFunc(acc.Unverified, func(s string) bool { return strings.Contains(s, "subsidiary") }) {
		t.Fatalf("no subsidiary: %+v %v", acc, err)
	}
	bad := cloud.Credential{Ref: "bad", Data: []byte(`{"user_name":"` + ovhmock.User + `","password":"WrongPassword9","project_id":"` + ovhmock.ProjectID + `"}`)}
	_, err = p.Validate(ctx, bad)
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), "refused the login") ||
		strings.Contains(err.Error(), "WrongPassword9") {
		t.Fatalf("bad login: %v", err)
	}
}

func TestRegionsAndNetworkChecks(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	regions, err := p.Regions(ctx, goodCred)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]apiv1.CloudRegionInfo{}
	for _, r := range regions {
		got[r.ID] = r
	}
	if !got["GRA11"].Available || got["GRA11"].Geography != "Europe" || !strings.Contains(got["GRA11"].Name, "Gravelines") ||
		!got["EU-WEST-PAR"].Available || !strings.Contains(got["EU-WEST-PAR"].Name, "3-AZ") {
		t.Fatalf("regions: %+v", regions)
	}
	if lz := got["EU-WEST-LZ-BRU-A"]; lz.Available || lz.Reason != apiv1.RegionRestricted || !strings.Contains(lz.Detail, "security groups") {
		t.Fatalf("local zone: %+v", lz)
	}
	// A region without security groups is listed unavailable, so the
	// console does not preselect it (B6 follow-up).
	if b := got["BHS5"]; b.Available || b.Reason != apiv1.RegionRestricted || !strings.HasPrefix(b.Detail, "the network service has no security groups") {
		t.Fatalf("BHS5: %+v", b)
	}
	if _, ok := got["SBG5"]; ok {
		t.Fatal("a region whose endpoints are not OVHcloud hosts must not be offered")
	}
	for _, r := range []string{"BHS5", "EU-WEST-LZ-BRU-A"} {
		if _, err := p.RegionCatalog(ctx, goodCred, r); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !cloud.IsPermanent(err) {
			t.Fatalf("%s: %v", r, err)
		}
	}
	m.set(func(m *mockOVH) { m.Regions[0].PortSecurityOff = true })
	if _, err := New(Options{AuthURL: ovhmock.AuthURL(m.srv.URL), AllowLoopback: true, PriceBaseURL: ovhmock.PriceBaseURL(m.srv.URL),
		HTTPClient: m.srv.Client()}).RegionCatalog(ctx, goodCred, "GRA11"); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "port_security_enabled") {
		t.Fatalf("port security off: %v", err)
	}
	for r, k := range map[string]string{"GRA11": kind1AZ, "SBG5": kind1AZ, "US-EAST-VA-1": kind1AZ, "EU-WEST-PAR": kind3AZ,
		"EU-WEST-LZ-BRU-A": kindLocal, "US-EAST-LZ-DAL-A": kindLocal, "CA-EAST-TOR": kindUnknown} {
		if regionKind(r) != k {
			t.Errorf("kind of %s: %q", r, regionKind(r))
		}
	}
}

func sizeOf(o cloud.RegionOffer, id string) (apiv1.CloudSize, bool) {
	for _, z := range o.Sizes {
		if z.ID == id {
			return z, true
		}
	}
	return apiv1.CloudSize{}, false
}

func TestCatalogAndPrices(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	o, err := p.RegionCatalog(ctx, goodCred, "GRA11")
	if err != nil {
		t.Fatal(err)
	}
	if o.Currency != "EUR" || !o.PricesIncluded || o.Disk.Type != "plan" || len(o.Networks) != 1 || o.Networks[0].ID != Network {
		t.Fatalf("offer: %+v", o)
	}
	want := map[string]int64{"b3-8": 37_376_000, "b3-16": 74_752_000, "d2-2": 7_227_000, "r3-16": 32_850_000, "l4-90": 547_500_000}
	for id, micros := range want {
		z, ok := sizeOf(o, id)
		if !ok || z.MonthlyNativeMicros != micros || z.PriceState != apiv1.PriceKnown || z.IncludedDiskGiB == 0 || z.IncludedTrafficBytes != nil || z.OS != "linux" {
			t.Errorf("%s: %+v", id, z)
		}
	}
	if z, _ := sizeOf(o, "l4-90"); z.GPUs != 1 || !z.Accelerated || z.GPUModel != "L4" {
		t.Errorf("gpu: %+v", z)
	}
	if z, ok := sizeOf(o, "c3-4"); !ok || z.PriceState != apiv1.PriceUnavailable || z.MonthlyNativeMicros != 0 || !strings.Contains(z.Detail, "several") {
		t.Errorf("ambiguous price must be unavailable, never zero: %+v", z)
	}
	for _, id := range []string{"win-b2-7", "s1-2", "b3-32"} {
		if _, ok := sizeOf(o, id); ok {
			t.Errorf("%s must not be offered (Windows, disabled, private)", id)
		}
	}
	par, err := p.RegionCatalog(ctx, goodCred, "EU-WEST-PAR")
	if err != nil {
		t.Fatal(err)
	}
	if z, _ := sizeOf(par, "b3-8"); z.MonthlyNativeMicros != 40_880_000 {
		t.Errorf("3-AZ plan: %+v", z)
	}
	if z, _ := sizeOf(par, "r3-16"); z.PriceState != apiv1.PriceUnavailable {
		t.Errorf("monthly-only plan must not be used: %+v", z)
	}
	if n := m.Count("prices.get"); n != 1 {
		t.Errorf("price catalog fetched %d times (cached per subsidiary)", n)
	}
	images := map[string]apiv1.CloudOption{}
	for _, im := range o.Images {
		images[im.Name] = im
	}
	if im := images["Ubuntu 24.04"]; im.Family != "ubuntu-24.04" || im.PackageFormat != "deb" || im.Source != apiv1.ImageOfficial || im.Disabled {
		t.Errorf("ubuntu: %+v", im)
	}
	if im := images["Debian 12"]; im.Family != "debian-12" || im.PackageFormat != "deb" {
		t.Errorf("debian (from the name): %+v", im)
	}
	if im := images["Rocky Linux 9"]; im.Family != "rocky-9" || im.PackageFormat != "rpm" {
		t.Errorf("rocky: %+v", im)
	}
	if im := images["OPNsense 24"]; !im.Disabled || im.Reason != apiv1.ReasonUnsupported {
		t.Errorf("unknown OS: %+v", im)
	}
	if im := images["eridian-node 1.4.0"]; !im.Eridian || im.Source != apiv1.ImageAccount {
		t.Errorf("eridian image: %+v", im)
	}
	if _, ok := images["Windows Server 2022 Standard (Desktop)"]; ok || len(o.Images) != 5 {
		t.Errorf("images (Windows skipped, both Glance pages read): %d", len(o.Images))
	}

	for sub, cur := range map[string]string{"GB": "GBP", "CA": "CAD"} {
		o, err := p.RegionCatalog(ctx, credFor(ovhmock.User, sub), "GRA11")
		if z, _ := sizeOf(o, "b3-8"); err != nil || o.Currency != cur || z.PriceState != apiv1.PriceKnown {
			t.Errorf("%s: %s %+v %v", sub, o.Currency, z, err)
		}
	}
	o, err = p.RegionCatalog(ctx, credFor(ovhmock.User, ""), "GRA11")
	if z, _ := sizeOf(o, "b3-8"); err != nil || z.PriceState != apiv1.PriceUnavailable || !strings.Contains(z.Detail, "subsidiary") {
		t.Errorf("no subsidiary: %+v %v", z, err)
	}
	if _, err := p.ResolveImage(ctx, goodCred, "GRA11", windowsImage); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Errorf("windows image: %v", err)
	}
	if im, err := p.ResolveImage(ctx, goodCred, "GRA11", ubuntuImage); err != nil || im.Source != apiv1.ImageSpecific {
		t.Errorf("resolve: %+v %v", im, err)
	}
}

func TestHourlyPlanRules(t *testing.T) {
	for name, c := range map[string]struct {
		body    string
		ok, amb bool
		hourly  int64
	}{
		"hour":          {`{"planCode":"x.consumption","product":"publiccloud-instance","pricings":[{"type":"consumption","capacities":["consumption"],"commitment":0,"interval":1,"intervalUnit":"hour","price":123}]}`, true, false, 123},
		"none PT1H":     {`{"planCode":"x.consumption","product":"publiccloud-instance","pricings":[{"type":"consumption","capacities":["consumption"],"intervalUnit":"none","price":7}],"blobs":{"commercial":{"price":{"interval":"PT1H"}}}}`, true, false, 7},
		"none no blob":  {`{"planCode":"x.consumption","product":"publiccloud-instance","pricings":[{"type":"consumption","capacities":["consumption"],"intervalUnit":"none","price":7}]}`, false, false, 0},
		"month":         {`{"planCode":"x.consumption","product":"publiccloud-instance","pricings":[{"type":"consumption","capacities":["consumption"],"interval":1,"intervalUnit":"month","price":7}]}`, false, false, 0},
		"commitment":    {`{"planCode":"x.consumption","product":"publiccloud-instance","pricings":[{"type":"consumption","capacities":["consumption"],"commitment":12,"interval":1,"intervalUnit":"hour","price":7}]}`, false, false, 0},
		"zero":          {`{"planCode":"x.consumption","product":"publiccloud-instance","pricings":[{"type":"consumption","capacities":["consumption"],"interval":1,"intervalUnit":"hour","price":0}]}`, true, true, 0},
		"two prices":    {`{"planCode":"x.consumption","product":"publiccloud-instance","pricings":[{"type":"consumption","capacities":["consumption"],"interval":1,"intervalUnit":"hour","price":1},{"type":"consumption","capacities":["consumption"],"interval":1,"intervalUnit":"hour","price":2}]}`, true, true, 0},
		"same twice ok": {`{"planCode":"x.consumption","product":"publiccloud-instance","pricings":[{"type":"consumption","capacities":["consumption"],"interval":1,"intervalUnit":"hour","price":5},{"type":"consumption","capacities":["consumption"],"interval":1,"intervalUnit":"hour","price":5}]}`, true, false, 5},
	} {
		pl, err := reduceCatalog(strings.NewReader(`{"locale":{"currencyCode":"EUR","subsidiary":"FR"},"plans":[{"a":[1,{"b":[]}]}],"addons":[` + c.body + `]}`))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		pp, ok := pl.Plans["x.consumption"]
		if ok != c.ok || pp.Ambiguous != c.amb || pp.Hourly != c.hourly {
			t.Errorf("%s: %+v %v", name, pp, ok)
		}
	}
	if _, err := reduceCatalog(strings.NewReader(`{"addons":[]}`)); err == nil {
		t.Error("a catalog without a currency must be refused")
	}
	if monthlyMicros(5120000) != 37_376_000 || monthlyMicros(1) != 8 {
		t.Errorf("monthly: %d %d", monthlyMicros(5120000), monthlyMicros(1))
	}
}

func TestCreateIdempotent(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	// Lost create answer: the server is found, not created twice.
	m.set(func(m *mockOVH) { m.Lose["servers.create"] = 1 })
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_lost-1"))
	if err != nil {
		t.Fatalf("lost answer: %v", err)
	}
	again, err := p.Create(ctx, goodCred, createReq(t, "cprv_lost-1"))
	if err != nil || again.ID != inst.ID || len(m.Live()) != 1 {
		t.Fatalf("retry: %+v %v (servers %d)", again, err, len(m.Live()))
	}
	found, err := p.Find(ctx, goodCred, "GRA11", "cprv_lost-1")
	if err != nil || found == nil || found.ID != inst.ID {
		t.Fatalf("find: %+v %v", found, err)
	}
	// 8 concurrent creates of one token and of a second token.
	var wg sync.WaitGroup
	ids := make([]string, 16)
	errs := make([]error, 16)
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in, err := p.Create(ctx, goodCred, createReq(t, fmt.Sprintf("cprv_conc-%d", i%2)))
			ids[i], errs[i] = in.ID, err
		}()
	}
	wg.Wait()
	for i := range 16 {
		if errs[i] != nil || ids[i] != ids[i%2] {
			t.Fatalf("concurrent %d: %s %v", i, ids[i], errs[i])
		}
	}
	if n := len(m.Live()); n != 3 {
		t.Fatalf("servers: %d (never two for one token)", n)
	}
	// A second process (another adapter) on the same token finds the server.
	if in, err := m.provider().Create(ctx, goodCred, createReq(t, "cprv_conc-0")); err != nil || in.ID != ids[0] {
		t.Fatalf("other process: %+v %v", in, err)
	}
	m.Mu.Lock()
	locks := len(m.Keypairs)
	m.Mu.Unlock()
	if locks != 0 {
		t.Fatalf("create locks left: %d", locks)
	}
	// Another process holds the lock (fresh): retryable, nothing created.
	other := m.provider()
	m.set(func(m *mockOVH) {
		m.Keypairs[lockName("cprv_busy-1")] = &ovhmock.Keypair{Name: lockName("cprv_busy-1"), PublicKey: other.lockKey("cprv_busy-1"),
			CreatedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000000")}
	})
	_, err = p.Create(ctx, goodCred, createReq(t, "cprv_busy-1"))
	if err == nil || cloud.IsPermanent(err) || !strings.Contains(err.Error(), "in progress") || len(m.Live()) != 3 {
		t.Fatalf("busy: %v", err)
	}
	// A stale lock (its process died) is taken over.
	m.set(func(m *mockOVH) {
		m.Keypairs[lockName("cprv_busy-1")].CreatedAt = time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000000")
	})
	if _, err := p.Create(ctx, goodCred, createReq(t, "cprv_busy-1")); err != nil || len(m.Live()) != 4 {
		t.Fatalf("stale lock: %v", err)
	}
	// Server without the token's metadata but with the name is not taken.
	m.set(func(m *mockOVH) {
		for _, s := range m.Servers {
			if s.Metadata[TokenKey] == "cprv_lost-1" {
				s.Metadata[TokenKey] = "someone-else"
			}
		}
	})
	if in, err := p.Find(ctx, goodCred, "GRA11", "cprv_lost-1"); err != nil || in != nil {
		t.Fatalf("foreign server with the same name: %+v %v", in, err)
	}
}

// A create whose answer is lost while the server is not listed (Nova may
// still be handling it) is not sent again by this process until
// LostCreateWait has passed.
func TestCreateLostAnswerNotListedWaits(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	var mu sync.Mutex
	clock := time.Now()
	p.opts.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	m.set(func(m *mockOVH) {
		m.Fail["servers.create"] = []ovhmock.Fail{{Status: 503, Kind: "serviceUnavailable", Message: "gateway timeout"}}
	})
	if _, err := p.Create(ctx, goodCred, createReq(t, "cprv_slow-1")); err == nil || cloud.IsPermanent(err) || !strings.Contains(err.Error(), "was lost") {
		t.Fatalf("lost answer: %v", err)
	}
	_, err := p.Create(ctx, goodCred, createReq(t, "cprv_slow-1"))
	if err == nil || cloud.IsPermanent(err) || !strings.Contains(err.Error(), "waiting before sending another create") || len(m.Live()) != 0 {
		t.Fatalf("retry within the wait: %v (servers %d)", err, len(m.Live()))
	}
	mu.Lock()
	clock = clock.Add(p.opts.LostCreateWait + time.Second)
	mu.Unlock()
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_slow-1"))
	if err != nil || inst.ID == "" || len(m.Live()) != 1 {
		t.Fatalf("after the wait: %+v %v (servers %d)", inst, err, len(m.Live()))
	}
}
func TestCreateGroupsAndFiltering(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.BuildPolls = 1
	p := m.provider()
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_sg-1"))
	if err != nil {
		t.Fatal(err)
	}
	var got *cloud.Instance
	for range 10 {
		if got, err = p.Get(ctx, goodCred, "GRA11", inst.ID); err != nil {
			t.Fatal(err)
		}
		if got.State == cloud.InstanceRunning {
			break
		}
	}
	if got.State != cloud.InstanceRunning || !got.Public || !strings.HasPrefix(got.Address, "51.75.") {
		t.Fatalf("running: %+v", got)
	}
	srv := m.Live()[0]
	if srv.UnfilteredBoot || len(srv.RequestedGroups) != 3 || !strings.Contains(srv.UserData, "eridian:cloud-bootstrap") ||
		srv.Metadata[TokenKey] != "cprv_sg-1" || srv.Metadata["eridian-provision"] != "cprv_1" {
		t.Fatalf("server: %+v", srv)
	}
	ctl := m.GroupNamed("GRA11", ControlGroup)
	if len(ctl) != 1 || !strings.HasPrefix(ctl[0].Description, ManagedMarker) {
		t.Fatalf("control group: %+v", ctl)
	}
	var ingress []string
	for _, r := range ctl[0].Rules {
		if r.Direction == "ingress" {
			ingress = append(ingress, fmt.Sprintf("%s/%s/%d/%s", r.Ethertype, r.Protocol, *r.PortMin, r.Prefix))
		}
	}
	slices.Sort(ingress)
	if !slices.Equal(ingress, []string{"IPv4/tcp/22/203.0.113.7/32", "IPv4/tcp/7405/203.0.113.7/32", "IPv6/tcp/22/2001:db8::7/128", "IPv6/tcp/7405/2001:db8::7/128"}) {
		t.Fatalf("control rules: %q", ingress)
	}
	web := m.GroupNamed("GRA11", WebGroup)
	if len(web) != 1 || len(web[0].Rules) != 6 { // 2 egress + 80/443 × IPv4/IPv6
		t.Fatalf("web group: %+v", web)
	}
	if len(m.GroupNamed("GRA11", "eridian-roles-agent-edge")) != 1 {
		t.Fatal("roles group missing")
	}
	// The controller's egress changes: the control group follows.
	req := createReq(t, "cprv_sg-2")
	req.Control.Sources = []string{"198.51.100.9/32"}
	if _, err := New(p.opts).Create(ctx, goodCred, req); err != nil {
		t.Fatal(err)
	}
	ctl = m.GroupNamed("GRA11", ControlGroup)
	n := 0
	for _, r := range ctl[0].Rules {
		if r.Direction == "ingress" {
			n++
			if r.Prefix != "198.51.100.9/32" {
				t.Fatalf("stale control rule: %+v", r)
			}
		}
	}
	if n != 2 || len(m.GroupNamed("GRA11", ControlGroup)) != 1 {
		t.Fatalf("control rules after egress change: %d", n)
	}

	// Nova attaching "default" instead (never expected): the server is
	// stopped and refused.
	m.set(func(m *mockOVH) { m.IgnoreGroups, m.BuildPolls = true, 0 })
	_, err = New(p.opts).Create(ctx, goodCred, createReq(t, "cprv_sg-3"))
	if err == nil || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), "default security group") {
		t.Fatalf("unfiltered: %v", err)
	}
	for _, s := range m.Live() {
		if s.Metadata[TokenKey] == "cprv_sg-3" && s.Status != "SHUTOFF" {
			t.Fatalf("unfiltered server not stopped: %+v", s)
		}
	}
}

func TestCreateErrors(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	// 429 with Retry-After: retried, then created.
	m.set(func(m *mockOVH) {
		m.Fail["servers.create"] = []mockFail{{Status: 429, Message: "Rate limit exceeded", RetryAfter: "1"}}
	})
	if _, err := p.Create(ctx, goodCred, createReq(t, "cprv_e-1")); err != nil {
		t.Fatalf("429: %v", err)
	}
	// Quota.
	m.set(func(m *mockOVH) { m.ServerLimit = 1 })
	_, err := p.Create(ctx, goodCred, createReq(t, "cprv_e-2"))
	if apiv1.CodeOf(err) != apiv1.CodeResourceExhausted || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("quota: %v", err)
	}
	m.set(func(m *mockOVH) { m.ServerLimit = 0; m.SoldOut["f0000000-0000-4000-8000-000000000002"] = true })
	// Sold out: the failed server is deleted, the error is permanent.
	req := createReq(t, "cprv_e-3")
	req.Size = "b3-16"
	_, err = p.Create(ctx, goodCred, req)
	if apiv1.CodeOf(err) != apiv1.CodeResourceExhausted || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), "sold out") || len(m.Live()) != 1 {
		t.Fatalf("sold out: %v (servers %d)", err, len(m.Live()))
	}
	// Windows image, Local Zone, region without security groups, Windows flavor.
	for name, mut := range map[string]func(r *cloud.CreateRequest){
		"windows image":  func(r *cloud.CreateRequest) { r.Image = windowsImage },
		"windows flavor": func(r *cloud.CreateRequest) { r.Size = "win-b2-7" },
		"local zone":     func(r *cloud.CreateRequest) { r.Region = "EU-WEST-LZ-BRU-A" },
		"no sg region":   func(r *cloud.CreateRequest) { r.Region = "BHS5" },
		"no egress":      func(r *cloud.CreateRequest) { r.Control.Sources = nil },
	} {
		r := createReq(t, "cprv_bad-"+strings.ReplaceAll(name, " ", "-"))
		mut(&r)
		if _, err := p.Create(ctx, goodCred, r); err == nil || !cloud.IsPermanent(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Missing role (a fresh project: the groups must be created).
	_, err = newMock(t).provider().Create(ctx, credFor(ovhmock.NoSecurityUser, "IE"), createReq(t, "cprv_e-4"))
	if apiv1.CodeOf(err) != apiv1.CodePermissionDenied || !cloud.IsPermanent(err) || !strings.Contains(err.Error(), RoleNetworkSecurity) {
		t.Fatalf("missing role: %v", err)
	}
	// Token expired: logged in again transparently.
	m.ExpireTokens()
	if _, err := p.Find(ctx, goodCred, "GRA11", "cprv_e-1"); err != nil {
		t.Fatalf("relogin: %v", err)
	}
	if len(m.Live()) != 1 {
		t.Fatalf("servers: %d", len(m.Live()))
	}
}

func TestDelete(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	m.LeavePorts, m.DeletePolls = true, 2
	p := m.provider()
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_d-1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, goodCred, "GRA11", inst.ID); err != nil {
		t.Fatal(err)
	}
	m.Mu.Lock()
	ports, keys := len(m.Ports), len(m.Keypairs)
	m.Mu.Unlock()
	if len(m.Live()) != 0 || ports != 0 || keys != 0 {
		t.Fatalf("after delete: servers %d ports %d keypairs %d", len(m.Live()), ports, keys)
	}
	if len(m.GroupNamed("GRA11", ControlGroup)) != 1 {
		t.Fatal("managed groups are kept")
	}
	if err := p.Delete(ctx, goodCred, "GRA11", inst.ID); err != nil {
		t.Fatalf("missing server: %v", err)
	}
	if err := p.Delete(ctx, goodCred, "GRA11", "not-an-id"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad id: %v", err)
	}
}

func TestFirewallPlanAndNameserver(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	freq := cloud.FirewallRequest{Region: "GRA11", Network: Network, Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge},
		Control: cloud.ControlAccess{Sources: egress}, Web: true, Nameserver: true}
	plan, err := p.FirewallPlan(ctx, goodCred, freq)
	if err != nil || plan.Lifetime != apiv1.FirewallKept {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	seen := map[string]apiv1.CloudFirewallEntry{}
	for _, e := range plan.Entries {
		if e.Kind != apiv1.CloudFirewallSecurityGroup || e.Action != apiv1.CloudFirewallCreate {
			t.Errorf("entry: %+v", e)
		}
		seen[e.Name+"/"+e.Protocol] = e
	}
	if c := seen[ControlGroup+"/tcp"]; c.Public || !slices.Equal(c.Ports, []int{22, 7405}) || !slices.Equal(c.Sources, egress) {
		t.Errorf("control: %+v", c)
	}
	if w := seen[WebGroup+"/tcp"]; !w.Public || !slices.Equal(w.Sources, AnySources) {
		t.Errorf("web: %+v", w)
	}
	if d := seen[DNSGroup+"/udp"]; !d.Public || !slices.Equal(d.Ports, []int{53}) {
		t.Errorf("dns: %+v", d)
	}
	if m.Count("sg.create") != 0 {
		t.Fatal("planning must not create anything")
	}
	if _, err := p.FirewallPlan(ctx, goodCred, cloud.FirewallRequest{Region: "EU-WEST-LZ-BRU-A", Roles: freq.Roles}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("local zone plan: %v", err)
	}

	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_ns-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Get(ctx, goodCred, "GRA11", inst.ID); err != nil {
		t.Fatal(err)
	}
	srv := cloud.NameserverServer{Region: "GRA11", InstanceID: inst.ID, Network: Network, Name: "gra-1"}
	acc, err := p.NameserverFirewall(ctx, cred(goodCred), srv, true)
	if err != nil || len(acc.Entries) != 2 || acc.AddressFixed || acc.AddressLost != "replaced" || acc.Address == "" {
		t.Fatalf("open: %+v %v", acc, err)
	}
	dns := m.GroupNamed("GRA11", DNSGroup)
	if len(dns) != 1 || len(dns[0].Rules) != 6 {
		t.Fatalf("dns group: %+v", dns)
	}
	if !portHas(m, inst.ID, dns[0].ID) {
		t.Fatal("dns group not on the port")
	}
	if _, err := p.NameserverFirewall(ctx, goodCred, srv, true); err != nil || !portHas(m, inst.ID, dns[0].ID) {
		t.Fatalf("open twice: %v", err)
	}
	acc, err = p.NameserverFirewall(ctx, goodCred, srv, false)
	if err != nil || len(acc.Entries) != 0 || portHas(m, inst.ID, dns[0].ID) {
		t.Fatalf("close: %+v %v", acc, err)
	}
}

func cred(c cloud.Credential) cloud.Credential { return c }

func portHas(m *mockOVH, server, group string) bool {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for _, pt := range m.Ports {
		if pt.DeviceID == server {
			return slices.Contains(pt.Groups, group)
		}
	}
	return false
}

func TestHostKeysFromConsole(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	fp := func() string {
		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		sp, _ := ssh.NewPublicKey(pub)
		return ssh.FingerprintSHA256(sp)
	}
	k1, k2 := fp(), fp()
	m.OnRun = func(s ovhmock.Srv) string {
		return "boot\n" + cloud.HostKeysBegin + "\r\n" + k1 + "\r\n" + k2 + "\n" + cloud.HostKeysEnd + "\n"
	}
	p := m.provider()
	inst, err := p.Create(ctx, goodCred, createReq(t, "cprv_hk-1"))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := p.HostKeys(ctx, goodCred, "GRA11", inst.ID)
	if err != nil || !slices.Equal(keys, []string{k1, k2}) {
		t.Fatalf("keys: %q %v", keys, err)
	}
	m.set(func(m *mockOVH) { m.ConsoleHidden = true })
	if keys, err := p.HostKeys(ctx, goodCred, "GRA11", inst.ID); err != nil || keys != nil {
		t.Fatalf("not printed yet: %q %v", keys, err)
	}
}

func TestNoSecretInLogsOrErrors(t *testing.T) {
	ctx := context.Background()
	m := newMock(t)
	p := m.provider()
	var errs []string
	if _, err := p.Validate(ctx, goodCred); err != nil {
		errs = append(errs, err.Error())
	}
	if _, err := p.Create(ctx, goodCred, createReq(t, "cprv_s-1")); err != nil {
		errs = append(errs, err.Error())
	}
	m.set(func(m *mockOVH) {
		m.Fail["servers.create"] = []mockFail{{Status: 400, Message: "bad " + ovhmock.Password}}
	})
	if _, err := p.Create(ctx, goodCred, createReq(t, "cprv_s-2")); err != nil {
		errs = append(errs, err.Error())
	}
	bad := cloud.Credential{Ref: "bad", Data: []byte(`{"user_name":"` + ovhmock.User + `","password":"WrongPassword9","project_id":"` + ovhmock.ProjectID + `"}`)}
	if _, err := p.Validate(ctx, bad); err != nil {
		errs = append(errs, err.Error())
	}
	m.Mu.Lock()
	var toks []string
	for tok := range m.Tokens {
		toks = append(toks, tok)
	}
	m.Mu.Unlock()
	all := strings.Join(errs, "\n") + "\n" + m.log.String()
	for _, s := range append(toks, ovhmock.Password, "WrongPassword9", "PRIVATE KEY", "MockAdminPass", "eridian:cloud-bootstrap") {
		if strings.Contains(all, s) {
			t.Fatalf("secret %q in errors or logs:\n%s", s, all)
		}
	}
	if len(errs) < 2 {
		t.Fatalf("expected errors: %q", errs)
	}
}

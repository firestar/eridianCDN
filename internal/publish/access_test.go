package publish

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"

	apiv1 "eridian/api/v1"
)

// fakeCountries is a country database by address; sum "" means not loaded.
type fakeCountries struct {
	mu    sync.Mutex
	sum   string
	codes map[string]string
	asked int
}

func (c *fakeCountries) Country(a netip.Addr) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	return c.codes[a.String()], c.sum != ""
}

func (c *fakeCountries) SHA256() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sum
}

func (c *fakeCountries) load(sum string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sum = sum
}

const (
	addrDE = "192.0.2.1"
	addrFR = "198.51.100.1"
	addrXX = "203.0.113.200" // in no database
)

func testCountries() *fakeCountries {
	return &fakeCountries{sum: "loaded", codes: map[string]string{addrDE: "DE", addrFR: "FR", "2001:db8:1::1": "DE"}}
}

// TestAccessOrder is contract section 10.1.
func TestAccessOrder(t *testing.T) {
	list := func(l ...string) []string { return l }
	for name, c := range map[string]struct {
		rules apiv1.AccessRules
		want  map[string]string // address -> reason ("" allowed)
	}{
		"deny list": {apiv1.AccessRules{DenyIPs: list("192.0.2.0/24", "2001:db8:1::/48")},
			map[string]string{addrDE: reasonAddressDenied, addrFR: "", "2001:db8:1::1": reasonAddressDenied, "2001:db8:2::1": ""}},
		"allow list alone": {apiv1.AccessRules{AllowIPs: list("192.0.2.1")},
			map[string]string{addrDE: "", "192.0.2.2": reasonAddressDenied, "2001:db8:1::1": reasonAddressDenied}},
		"deny before allow": {apiv1.AccessRules{DenyIPs: list("192.0.2.1"), AllowIPs: list("192.0.2.0/24")},
			map[string]string{addrDE: reasonAddressDenied, "192.0.2.2": "", addrFR: reasonAddressDenied}},
		"allowed countries": {apiv1.AccessRules{AllowCountries: list("DE"), UnknownCountry: apiv1.UnknownCountryDeny},
			map[string]string{addrDE: "", addrFR: reasonCountryDenied, addrXX: reasonCountryDenied, "2001:db8:1::1": ""}},
		"allowed countries and unknown": {apiv1.AccessRules{AllowCountries: list("DE"), UnknownCountry: apiv1.UnknownCountryAllow},
			map[string]string{addrDE: "", addrFR: reasonCountryDenied, addrXX: ""}},
		"denied countries": {apiv1.AccessRules{DenyCountries: list("DE"), UnknownCountry: apiv1.UnknownCountryAllow},
			map[string]string{addrDE: reasonCountryDenied, addrFR: "", addrXX: ""}},
		"denied countries and unknown": {apiv1.AccessRules{DenyCountries: list("DE"), UnknownCountry: apiv1.UnknownCountryDeny},
			map[string]string{addrDE: reasonCountryDenied, addrFR: "", addrXX: reasonCountryDenied}},
		"addresses are exceptions to countries": {apiv1.AccessRules{AllowIPs: list(addrFR, addrXX), DenyIPs: list(addrDE), AllowCountries: list("DE"), UnknownCountry: apiv1.UnknownCountryDeny},
			map[string]string{addrFR: "", addrXX: "", addrDE: reasonAddressDenied, "2001:db8:1::1": "", "198.51.100.2": reasonCountryDenied}},
	} {
		set, err := compileAccess(&apiv1.NodeService{EdgeFeatures: apiv1.EdgeFeatures{Access: &c.rules}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for a, want := range c.want {
			if d := set.decide(netip.MustParseAddr(a), testCountries()); d.reason != want || d.noDB {
				t.Errorf("%s: %s got %+v, want %q", name, a, d, want)
			}
		}
		if d := set.decide(netip.Addr{}, testCountries()); d.reason != reasonAddressDenied {
			t.Errorf("%s: an unknown address got %+v", name, d)
		}
	}

	// The database is asked only when it decides, and without one there is
	// no decision.
	set, _ := compileAccess(&apiv1.NodeService{EdgeFeatures: apiv1.EdgeFeatures{Access: &apiv1.AccessRules{DenyIPs: list(addrDE), AllowIPs: list(addrFR),
		DenyCountries: list("US"), UnknownCountry: apiv1.UnknownCountryAllow}}})
	db := testCountries()
	set.decide(netip.MustParseAddr(addrDE), db)
	set.decide(netip.MustParseAddr(addrFR), db)
	if db.asked != 0 {
		t.Errorf("asked the database %d times for listed addresses", db.asked)
	}
	db.load("")
	if d := set.decide(netip.MustParseAddr(addrXX), db); !d.noDB {
		t.Errorf("without a database: %+v", d)
	}
	if d := set.decide(netip.MustParseAddr(addrXX), nil); !d.noDB {
		t.Errorf("without any database: %+v", d)
	}
}

func TestClientAddr(t *testing.T) {
	for remote, want := range map[string]string{
		"192.0.2.1:1234": "192.0.2.1", "[::ffff:192.0.2.1]:1234": "192.0.2.1", "[2001:db8::1]:443": "2001:db8::1", "[fe80::1%eth0]:443": "fe80::1",
		"": "invalid IP", "@": "invalid IP", "/run/x.sock": "invalid IP",
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", "10.0.0.1")
		if got := (&reqState{}).clientAddr(r).String(); got != want {
			t.Errorf("%q: %s, want %s", remote, got, want)
		}
	}
}

// from sends a request that came from address remote through f's edge.
func (f *fixture) from(remote, method, host, path string, hdr ...string) resp {
	f.t.Helper()
	r := httptest.NewRequest(method, path, nil)
	r.Host, r.RemoteAddr = host, netip.AddrPortFrom(netip.MustParseAddr(remote), 40000).String()
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	f.edge.Handler(apiv1.ListenerHTTP).ServeHTTP(w, r)
	b, _ := io.ReadAll(w.Body)
	return resp{w.Code, string(b), w.Header()}
}

func refused(r resp, reason string) bool {
	return r.code == http.StatusForbidden && strings.Contains(r.body, `"reason":"`+reason+`"`) && r.h.Get("Cache-Control") == "no-store"
}

func TestEdgeAccessRules(t *testing.T) {
	f := newFixture(t)
	const host, path = "b.example.test", "/files/data.bin"
	set := func(a apiv1.AccessRules) {
		f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[1].Access = &a })
	}
	set(apiv1.AccessRules{DenyIPs: []string{"192.0.2.0/24", "fe80::/16"}})
	for _, a := range []string{addrDE, "::ffff:192.0.2.1", "fe80::1%eth0"} {
		if r := f.from(a, "GET", host, path); !refused(r, reasonAddressDenied) || strings.Contains(r.body, "data.bin") {
			t.Errorf("%s: %d %s", a, r.code, r.body)
		}
	}
	// A header changes nothing, neither to get in nor to lock others out.
	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "True-Client-IP"} {
		if r := f.from(addrDE, "GET", host, path, h, addrFR); !refused(r, reasonAddressDenied) {
			t.Errorf("%s lets a denied address in: %d", h, r.code)
		}
		if r := f.from(addrFR, "GET", host, path, h, addrDE); r.code != 200 {
			t.Errorf("%s locks an address out: %d", h, r.code)
		}
	}
	if r := f.from(addrDE, "GET", "a.example.test", "/"); r.code != 200 {
		t.Errorf("another service: %d", r.code)
	}
	// Steps after it are not reached: the prefix redirect.
	if r := f.from(addrDE, "GET", host, "/files"); !refused(r, reasonAddressDenied) {
		t.Errorf("redirect for a denied address: %d", r.code)
	}

	// Refused requests are no usage of the customer.
	usage := func() (n uint64) {
		for _, u := range f.edge.Usage() {
			if u.ServiceID == id(apiv1.PrefixService, 2) {
				n = u.Requests
			}
		}
		return n
	}
	before := usage()
	f.from(addrDE, "GET", host, path)
	if usage() != before {
		t.Error("a refused request counts as usage")
	}
	f.from(addrFR, "GET", host, path)
	if usage() != before+1 {
		t.Errorf("a served request counts %d", usage()-before)
	}

	// Everybody denied: certificates still renew.
	set(apiv1.AccessRules{DenyIPs: []string{"0.0.0.0/1", "128.0.0.0/1", "::/1", "8000::/1"}})
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Challenges = []apiv1.NodeChallenge{{Domain: host, Token: "tok", KeyAuthorization: "tok.thumb"}}
	})
	if r := f.from(addrFR, "GET", host, apiv1.ACMEChallengePath+"tok"); r.code != 200 || r.body != "tok.thumb" {
		t.Errorf("ACME challenge under a full deny list: %d %s", r.code, r.body)
	}
	if r := f.from(addrFR, "GET", host, path); !refused(r, reasonAddressDenied) {
		t.Errorf("full deny list: %d", r.code)
	}
}

func TestEdgeCountryRules(t *testing.T) {
	f := newFixture(t)
	const host, path = "b.example.test", "/files/data.bin"
	svc := id(apiv1.PrefixService, 2)
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[1].Access = &apiv1.AccessRules{DenyCountries: []string{"FR"}, UnknownCountry: apiv1.UnknownCountryAllow}
	})
	missing := func(when string) {
		t.Helper()
		// Not 403: another server may have it. Also for an address that
		// would be allowed.
		if r := f.from(addrDE, "GET", host, path); r.code != 503 || !strings.Contains(r.body, "country database") || r.h.Get("Retry-After") == "" {
			t.Errorf("%s: %d %s", when, r.code, r.body)
		}
		if ok, why := f.edge.ServiceStatus(svc); ok || why != noCountryDB {
			t.Errorf("%s: status %v %q", when, ok, why)
		}
		if f.edge.Report().GeoIPSHA256 != "" {
			t.Errorf("%s: a database is reported", when)
		}
	}
	missing("no database service")
	db := testCountries()
	db.load("")
	f.edge.Countries = db
	missing("before it is loaded")
	sum := strings.Repeat("a", 64)
	db.load(sum)
	if r := f.from(addrFR, "GET", host, path); !refused(r, reasonCountryDenied) {
		t.Errorf("denied country: %d %s", r.code, r.body)
	}
	for _, a := range []string{addrDE, addrXX, "::ffff:" + addrDE} {
		if r := f.from(a, "GET", host, path); r.code != 200 {
			t.Errorf("%s: %d %s", a, r.code, r.body)
		}
	}
	if ok, why := f.edge.ServiceStatus(svc); !ok || f.edge.Report().GeoIPSHA256 != sum {
		t.Errorf("status %v %q, report %+v", ok, why, f.edge.Report())
	}
	// The database goes away between the gate and the check: no decision
	// from "unknown", which this service allows.
	f.edge.Countries = &vanishing{}
	if r := f.from(addrFR, "GET", host, path); r.code != 503 {
		t.Errorf("database lost during a request: %d %s", r.code, r.body)
	}
}

type vanishing struct{}

func (*vanishing) Country(netip.Addr) (string, bool) { return "", false }
func (*vanishing) SHA256() string                    { return "x" }

// ---- controller ----

func reasons(pv apiv1.ServicePreview) []string {
	var out []string
	for _, p := range pv.Problems {
		out = append(out, string(p.Severity)+" "+p.Details["reason"])
	}
	return out
}

func TestPreviewAccess(t *testing.T) {
	f := newEdgeFixture(t, 2, map[int][]apiv1.EdgeFeature{1: apiv1.EdgeFeatureList, 2: apiv1.EdgeFeatureList})
	var mu sync.Mutex
	sums := map[string]string{}
	f.pub.opts.EdgeReports = func(id string) (apiv1.EdgeReport, bool) {
		mu.Lock()
		defer mu.Unlock()
		return apiv1.EdgeReport{Features: apiv1.EdgeFeatureList, GeoIPSHA256: sums[id]}, true
	}
	load := func(node int, sum string) { mu.Lock(); sums[f.nodes[node]] = sum; mu.Unlock() }
	spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	spec.RateLimit = &apiv1.RateLimit{Requests: 10, WindowSeconds: 1}
	if got := reasons(f.preview(f.draft("", spec))); !slices.Equal(got, []string{"warning client_address"}) {
		t.Errorf("rate limit: %v", got)
	}
	spec.Access = &apiv1.AccessRules{DenyIPs: []string{addrDE}}
	if got := reasons(f.preview(f.draft("", spec))); !slices.Equal(got, []string{"warning client_address"}) {
		t.Errorf("both: %v", got)
	}

	// Country rules: an error until every server has the database.
	spec.Access.AllowCountries = []string{"DE"}
	d := f.draft("", spec)
	pv := f.preview(d)
	if p := find(pv, "country_database_loading"); p == nil || pv.Valid || !strings.Contains(p.Message, "controller itself has not") {
		t.Errorf("no database anywhere: %+v", p)
	}
	f.put(apiv1.ResourceGeoIP, apiv1.GeoIPRecordID, apiv1.GeoIPRecord{SHA256: strings.Repeat("a", 64), Size: 125_000_000})
	load(0, "x")
	pv = f.preview(d)
	if p := find(pv, "country_database_loading"); p == nil || pv.Valid || p.Message != "1 server is still loading the country database: nn" {
		t.Errorf("one server: %+v", p)
	}
	if p := find(pv, "country_database_traffic"); p == nil || p.Severity != apiv1.SeverityWarning || p.Details["attribution"] != apiv1.GeoIPAttribution ||
		p.Details["total_bytes"] != "250000000" || !strings.Contains(p.Message, "2 servers") || !strings.Contains(p.Message, "250 MB") {
		t.Errorf("traffic: %+v", p)
	}
	_, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{})
	wantRefusal(t, err, "access.allow_countries", "country_database_loading")
	load(1, "x")
	if pv = f.preview(d); !pv.Valid {
		t.Errorf("all loaded: %+v", pv.Problems)
	}

	// Adding country rules with a direct write needs the database, too.
	plain := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	sv, err := f.pub.CreateService(f.ctx, f.owner, plain)
	if err != nil {
		t.Fatal(err)
	}
	load(1, "")
	ruled := plain
	ruled.Access = &apiv1.AccessRules{AllowCountries: []string{"DE"}}
	_, err = f.pub.UpdateService(f.ctx, f.owner, sv.ID, sv.Revision, ruled)
	wantRefusal(t, err, "access.allow_countries", "country_database_loading")
	if err == nil || !strings.Contains(err.Error(), "as a draft") {
		t.Errorf("the refusal does not say what to do: %v", err)
	}
	load(1, "x")
	if sv, err = f.pub.UpdateService(f.ctx, f.owner, sv.ID, sv.Revision, ruled); err != nil {
		t.Fatal(err)
	}
	// A server that has the rules and lost its database refuses requests
	// already. That must not stop other changes, such as one more address.
	load(1, "")
	ruled.Access = &apiv1.AccessRules{AllowCountries: []string{"DE"}, DenyIPs: []string{addrDE}}
	pv = f.preview(f.draft(sv.ID, ruled))
	if p := find(pv, "country_database_missing"); p == nil || p.Severity != apiv1.SeverityWarning || !pv.Valid {
		t.Errorf("lost database: %+v", pv.Problems)
	}
	if _, err = f.pub.UpdateService(f.ctx, f.owner, sv.ID, sv.Revision, ruled); err != nil {
		t.Errorf("edit while a server has no database: %v", err)
	}
}

// TestPreviewOldLookups: lookups before v47 are named when a service of
// theirs gets protection, because they still show which files exist.
func TestPreviewOldLookups(t *testing.T) {
	f := newEdgeFixture(t, 1, map[int][]apiv1.EdgeFeature{1: apiv1.EdgeFeatureList})
	share := vid(apiv1.PrefixShare, 1)
	f.put(apiv1.ResourceShare, share, apiv1.Share{Schema: apiv1.SchemaShare, ID: share, Name: "media", Policy: apiv1.DefaultSharePolicy()})
	f.put(apiv1.ResourceShareMember, apiv1.ShareMemberID(f.nodes[0], share), apiv1.ShareMember{Schema: apiv1.SchemaShareMember, ShareID: share,
		NodeID: f.nodes[0], Role: apiv1.ShareReadWrite, Path: "/srv/media", OS: "linux"})
	var lookups []string
	for i, name := range []string{"old", "new", "silent", "elsewhere"} {
		n := vid(apiv1.PrefixNode, 5+i)
		f.put(apiv1.ResourceNode, n, apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: n, Name: name + "-lookup", Roles: []apiv1.Role{apiv1.RoleLookup},
			SiteID: vid(apiv1.PrefixSite, 1), Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}})
		lookups = append(lookups, n)
	}
	f.pub.opts.LookupReports = func(id string) (apiv1.LookupReport, bool) {
		if id == lookups[1] {
			return apiv1.LookupReport{Features: []apiv1.EdgeFeature{apiv1.LookupEdgeDecides}}, true
		}
		return apiv1.LookupReport{}, id != lookups[2]
	}
	plain := proxyRequest("media", []string{"www.example.test"}, f.nodes)
	plain.Origin = apiv1.ServiceOrigin{ShareID: share}
	sv, err := f.pub.CreateService(f.ctx, f.owner, plain)
	if err != nil {
		t.Fatal(err)
	}
	zone := vid(apiv1.PrefixZone, 1)
	f.put(apiv1.ResourceZone, zone, apiv1.ZoneRoute{Schema: apiv1.SchemaZoneRoute, ID: zone, ServiceID: sv.ID, SiteID: vid(apiv1.PrefixSite, 1),
		Hostname: "cdn.example.test", EdgeDomain: "edge.example.test", LookupNodeIDs: lookups[:3], Strategy: apiv1.StrategyLeastUtilization, Revision: 1})
	preview := func(edit func(r *apiv1.ServiceRequest)) *apiv1.ValidationProblem {
		t.Helper()
		r := plain
		edit(&r)
		return find(f.preview(f.draft(sv.ID, r)), "lookup_unsupported")
	}
	p := preview(func(r *apiv1.ServiceRequest) { r.EdgeFeatures = ipRules })
	if p == nil || p.Severity != apiv1.SeverityWarning || p.Field != "access.deny_ips" || !strings.HasPrefix(p.Message, "1 lookup ") || !strings.Contains(p.Message, "old-lookup;") {
		t.Errorf("protection: %+v", p)
	}
	p = preview(func(r *apiv1.ServiceRequest) {
		r.Rules = []apiv1.PathRule{{Name: "r", Match: apiv1.PathMatch{Kind: apiv1.PathMatchExact, Path: "/a"}, Redirect: &apiv1.PathRedirect{To: "/b"}}}
	})
	if p == nil || p.Field != "rules" {
		t.Errorf("redirect rule: %+v", p)
	}
	if p = preview(func(r *apiv1.ServiceRequest) { r.RateLimit = &apiv1.RateLimit{Requests: 1, WindowSeconds: 1} }); p != nil {
		t.Errorf("a rate limit concerns no lookup: %+v", p)
	}
}

package control

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/auth"
	"eridian/internal/dnsrecords"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// TestSiteDNSFollowsOffline (contract v51 section 5.2): an edge going
// offline is a control event. CheckLiveness marks it offline and persists
// node.offline; the next rebuild reads the new event and calls Rebuilt,
// which kicks the site DNS pass (as roles/controller wires it), so the
// edge leaves the site's A set within a control tick, not at the next
// timed pass (Interval is an hour here). Its next heartbeat persists
// node.online and the same path adds it back.
func TestSiteDNSFollowsOffline(t *testing.T) {
	f := newFixture(t)
	var zdns atomic.Pointer[dnsrecords.Service]
	var rebuilt atomic.Int64
	f.stop()
	f.tune = func(o *Options) {
		o.Rebuilt = func() {
			rebuilt.Add(1)
			if z := zdns.Load(); z != nil {
				z.Kick()
			}
		}
	}
	f.startController("127.0.0.1:0")
	ctx := f.ctx

	// DNS provider (mock) for example.com.
	mock := dnstest.New(t, "example.com")
	sec := secrets.New(auth.Static(f.st), secrets.Options{Dir: filepath.Join(f.dir, "secrets")})
	dnsp := acmedns.New(auth.Static(f.st), acmedns.Options{Secrets: sec, Endpoints: mock.Endpoints(), Poll: 20 * time.Millisecond})
	dnsp.Register()
	b, _ := json.Marshal(mock.Credential("cloudflare"))
	cred, _, err := sec.Create(ctx, f.owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "cf", Data: b}, "password")
	if err != nil {
		t.Fatal(err)
	}
	prov, err := dnsp.Create(ctx, f.owner, apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "cf", Kind: apiv1.DNSCloudflare,
		AuthRef: cred.ID, Zones: []string{"example.com"}})
	if err != nil {
		t.Fatal(err)
	}

	// One site, two edges (stored directly, delivery active), a site
	// service on shop.example.com with delivery.dns.
	site := apiv1.NewID(apiv1.PrefixSite)
	reachRecs := map[string]apiv1.NodeReach{}
	mk := func(name, public string) apiv1.NodeIdentity {
		n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: name + ".internal",
			Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
			Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, SiteID: site, Membership: apiv1.MembershipApproved,
			Delivery: apiv1.DeliveryActive, Version: "test", EnrolledAt: time.Now().UTC()}
		reachRecs[n.ID] = apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: n.ID,
			Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleEdgeHTTPS, Public: public + ":443"}}}
		return n
	}
	e1, e2 := mk("sfo-edge-01", "203.0.113.11"), mk("sfo-edge-02", "203.0.113.12")
	req := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "shop", Domains: []string{"shop.example.com"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTPS},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "app", Kind: apiv1.EndpointUpstream,
			URL: "https://app.internal"}}},
		Targets:  apiv1.ServiceTargets{SiteIDs: []string{site}},
		Delivery: &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, DNS: &apiv1.ZoneDNS{ProviderID: prov.ID, Families: apiv1.DNSFamiliesIPv4}}}
	sv := req.Service(apiv1.NewID(apiv1.PrefixService), 1)
	if err := sv.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Update(ctx, func(tx *store.Tx) error {
		for _, v := range []struct {
			kind apiv1.ResourceKind
			id   string
			doc  any
		}{{apiv1.ResourceSite, site, apiv1.Site{Schema: apiv1.SchemaSite, ID: site, Name: "sfo"}},
			{apiv1.ResourceNode, e1.ID, e1}, {apiv1.ResourceNode, e2.ID, e2}, {apiv1.ResourceService, sv.ID, sv}} {
			b, _ := json.Marshal(v.doc)
			if _, err := tx.Create(v.kind, v.id, b, store.Change{Actor: f.owner}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Both edges heartbeat: online.
	beat := func(n apiv1.NodeIdentity, seq uint64) {
		t.Helper()
		if _, err := f.svc.Exchange(ctx, n, heartbeat(n, "boot-"+n.Name, seq, 0)); err != nil {
			t.Fatalf("heartbeat %s: %v", n.Name, err)
		}
	}
	beat(e1, 1)
	beat(e2, 1)
	if !f.svc.Live(e1.ID) || !f.svc.Live(e2.ID) {
		t.Fatal("edges not live after heartbeats")
	}

	z := dnsrecords.New(auth.Static(f.st), dnsrecords.Options{DNS: dnsp, Live: f.svc.Live, Interval: time.Hour,
		Reach: func(*store.ReadTx) (map[string]apiv1.NodeReach, error) { return reachRecs, nil },
		EdgeReports: func(string) (apiv1.EdgeReport, bool) {
			return apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureSite}}, true
		}})
	zdns.Store(z)
	zctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { z.Run(zctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	wantA := func(what string, want ...string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			got := mock.Address("shop.example.com", "A")
			if slices.Equal(got, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: shop.example.com A = %v, want %v", what, got, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	wantA("first pass", "203.0.113.11", "203.0.113.12")

	// e1 stops heartbeating; e2 keeps going. Past OfflineAfter the control
	// tick marks e1 offline; a rebuild then kicks site DNS.
	before := rebuilt.Load()
	f.clock.Advance(6 * time.Minute)
	beat(e2, 2)
	began := time.Now()
	wantA("e1 offline", "203.0.113.12")
	if f.svc.Live(e1.ID) || !f.svc.Live(e2.ID) {
		t.Fatalf("live e1 %t e2 %t", f.svc.Live(e1.ID), f.svc.Live(e2.ID))
	}
	if rebuilt.Load() == before {
		t.Fatal("no rebuild after node.offline")
	}
	if len(f.events("node.offline")) == 0 {
		t.Fatal("node.offline not recorded")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("site DNS followed the offline edge after %s", took)
	}

	// e1 comes back: node.online, rebuild, kick, A has it again.
	before = rebuilt.Load()
	beat(e1, 2)
	wantA("e1 back online", "203.0.113.11", "203.0.113.12")
	if rebuilt.Load() == before {
		t.Fatal("no rebuild after node.online")
	}
}

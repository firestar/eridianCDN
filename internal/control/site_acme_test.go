package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/certs"
	"eridian/internal/publish"
	"eridian/internal/routing"
	"eridian/internal/store"
)

// TestSiteDomainDirectAndACME (contract v51 sections 5.1, 5.3): a site
// service listening on https only is delivered to every edge of its site
// with the HTTP-01 challenge of its domain; on a node running lookup and
// edge, the plain HTTP listener answers the challenge, and no request for
// the site's domain on either listener reaches the lookup (no 307): the
// edge handler answers it (503 on this build, which cannot serve sites
// yet, never a redirect). Live reports the offline rule.
func TestSiteDomainDirectAndACME(t *testing.T) {
	f := newFixture(t)
	ctx := f.ctx
	crt := certs.New(auth.Static(f.st), certs.Options{})
	svc := New(auth.Static(f.st), Options{TLS: func(r *store.ReadTx) (*certs.Delivery, error) { return crt.ReadDelivery(r) }})
	site, svcID := apiv1.NewID(apiv1.PrefixSite), apiv1.NewID(apiv1.PrefixService)
	mk := func(name string, roles ...apiv1.Role) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: name,
			Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: roles, SiteID: site,
			Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, Version: "test", EnrolledAt: time.Now().UTC()}
	}
	both, edge := mk("sfo-01", apiv1.RoleAgent, apiv1.RoleLookup, apiv1.RoleEdge), mk("sfo-edge", apiv1.RoleAgent, apiv1.RoleEdge)
	const domain, token, answer = "shop.mysite.com", "tok_0123456789abcdefABCDEF", "tok_0123456789abcdefABCDEF.thumb"
	req := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "shop", Domains: []string{domain},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTPS},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "app", Kind: apiv1.EndpointUpstream,
			URL: "https://app.internal"}}},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{site}}, Delivery: &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite}}
	sv := req.Service(svcID, 1)
	if err := f.st.Update(ctx, func(tx *store.Tx) error {
		put := func(kind apiv1.ResourceKind, id string, v any) {
			b, _ := json.Marshal(v)
			if _, err := tx.Create(kind, id, b, store.Change{Actor: f.owner}); err != nil {
				t.Fatal(err)
			}
		}
		put(apiv1.ResourceSite, site, apiv1.Site{Schema: apiv1.SchemaSite, ID: site, Name: "sfo"})
		put(apiv1.ResourceNode, both.ID, both)
		put(apiv1.ResourceNode, edge.ID, edge)
		put(apiv1.ResourceService, svcID, sv)
		put(apiv1.ResourceACMEChallenge, token, map[string]any{"token": token, "domain": domain, "key_authorization": answer,
			"certificate_id": apiv1.NewID(apiv1.PrefixCertificate), "created_at": time.Now().UTC()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var s apiv1.ClusterSnapshot
	for _, n := range []apiv1.NodeIdentity{both, edge} {
		snap, ok := svc.Snapshot(n.ID)
		if !ok || snap.Validate() != nil {
			t.Fatalf("snapshot of %s: %v %v", n.Name, ok, snap.Validate())
		}
		if !slices.ContainsFunc(snap.Services, func(ns apiv1.NodeService) bool { return ns.ServiceID == svcID && ns.Delivery.Site() }) {
			t.Fatalf("%s lacks the site: %+v", n.Name, snap.Services)
		}
		if len(snap.Challenges) != 1 || snap.Challenges[0].Domain != domain {
			t.Fatalf("%s challenges %+v", n.Name, snap.Challenges)
		}
		if len(snap.Routes) != 0 {
			t.Fatalf("%s routes a site: %+v", n.Name, snap.Routes)
		}
		if n.ID == both.ID {
			s = snap
		}
	}
	// The wire form survives a round trip (guarded_services).
	b, _ := json.Marshal(s)
	var back apiv1.ClusterSnapshot
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	colo := &routing.Colocated{}
	colo.Set(&routing.Lookup{Snapshots: nodeSnap{back}})
	e := &publish.Edge{Snapshots: nodeSnap{back}}
	get := func(kind apiv1.ListenerKind, method, path string) (int, string, string) {
		w := httptest.NewRecorder()
		colo.Wrap(kind, e.Handler(kind)).ServeHTTP(w, httptest.NewRequest(method, "http://"+domain+path, nil))
		return w.Code, w.Body.String(), w.Header().Get("Location")
	}
	if code, body, _ := get(apiv1.ListenerHTTP, http.MethodGet, apiv1.ACMEChallengePath+token); code != 200 || body != answer {
		t.Errorf("challenge on the HTTP listener of an https-only site: %d %q", code, body)
	}
	for _, kind := range []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS} {
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			code, body, loc := get(kind, m, "/account")
			if code == http.StatusTemporaryRedirect || loc != "" || strings.Contains(body, "lookup is starting") {
				t.Errorf("%s %s went to the lookup: %d %s %q", kind, m, code, body, loc)
			}
		}
	}

	// The offline rule: online and stale are live, offline and failing not.
	for _, c := range []struct {
		conn   apiv1.Connectivity
		status apiv1.NodeStatus
		live   bool
	}{{apiv1.ConnOnline, apiv1.StatusOK, true}, {apiv1.ConnStale, apiv1.StatusOK, true}, {apiv1.ConnOffline, apiv1.StatusOK, false},
		{apiv1.ConnOnline, apiv1.StatusFailing, false}, {apiv1.ConnUnknown, apiv1.StatusOK, false}} {
		svc.mu.Lock()
		if svc.nodes[edge.ID] == nil {
			svc.nodes[edge.ID] = &nodeState{id: edge.ID, wake: make(chan struct{})}
		}
		svc.nodes[edge.ID].conn, svc.nodes[edge.ID].status = c.conn, c.status
		svc.mu.Unlock()
		if svc.Live(edge.ID) != c.live {
			t.Errorf("%s/%s: live %t", c.conn, c.status, !c.live)
		}
	}
	if svc.Live(apiv1.NewID(apiv1.PrefixNode)) {
		t.Error("unknown node is live")
	}
}

// TestSiteACMEWithRedirectHTTP (contract v51 section 5.3): a site on both
// listeners with tls.redirect_http still answers the HTTP-01 challenge on
// the HTTP listener (200 with the key authorization, never the 308 to
// https); other paths on the HTTP listener never reach the lookup.
func TestSiteACMEWithRedirectHTTP(t *testing.T) {
	f := newFixture(t)
	ctx := f.ctx
	crt := certs.New(auth.Static(f.st), certs.Options{})
	svc := New(auth.Static(f.st), Options{TLS: func(r *store.ReadTx) (*certs.Delivery, error) { return crt.ReadDelivery(r) }})
	site, svcID := apiv1.NewID(apiv1.PrefixSite), apiv1.NewID(apiv1.PrefixService)
	n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: "sfo-01", Hostname: "sfo-01",
		Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleLookup, apiv1.RoleEdge}, SiteID: site,
		Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, Version: "test", EnrolledAt: time.Now().UTC()}
	const domain, token, answer = "shop.mysite.com", "tok_redirect0123456789abcdef", "tok_redirect0123456789abcdef.thumb"
	req := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "shop", Domains: []string{domain},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}, TLS: &apiv1.ServiceTLS{RedirectHTTP: true},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "app", Kind: apiv1.EndpointUpstream,
			URL: "https://app.internal"}}},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{site}}, Delivery: &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite}}
	sv := req.Service(svcID, 1)
	if err := sv.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Update(ctx, func(tx *store.Tx) error {
		put := func(kind apiv1.ResourceKind, id string, v any) {
			b, _ := json.Marshal(v)
			if _, err := tx.Create(kind, id, b, store.Change{Actor: f.owner}); err != nil {
				t.Fatal(err)
			}
		}
		put(apiv1.ResourceSite, site, apiv1.Site{Schema: apiv1.SchemaSite, ID: site, Name: "sfo"})
		put(apiv1.ResourceNode, n.ID, n)
		put(apiv1.ResourceService, svcID, sv)
		put(apiv1.ResourceACMEChallenge, token, map[string]any{"token": token, "domain": domain, "key_authorization": answer,
			"certificate_id": apiv1.NewID(apiv1.PrefixCertificate), "created_at": time.Now().UTC()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	snap, ok := svc.Snapshot(n.ID)
	if !ok || snap.Validate() != nil || len(snap.Challenges) != 1 {
		t.Fatalf("snapshot: %v %v %+v", ok, snap.Validate(), snap.Challenges)
	}
	if i := slices.IndexFunc(snap.Services, func(ns apiv1.NodeService) bool { return ns.ServiceID == svcID }); i < 0 ||
		snap.Services[i].TLS == nil || !snap.Services[i].TLS.RedirectHTTP {
		t.Fatalf("site with redirect_http not delivered: %+v", snap.Services)
	}
	b, _ := json.Marshal(snap)
	var back apiv1.ClusterSnapshot
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	colo := &routing.Colocated{}
	colo.Set(&routing.Lookup{Snapshots: nodeSnap{back}})
	e := &publish.Edge{Snapshots: nodeSnap{back}}
	get := func(kind apiv1.ListenerKind, method, path string) (int, string, string) {
		w := httptest.NewRecorder()
		colo.Wrap(kind, e.Handler(kind)).ServeHTTP(w, httptest.NewRequest(method, "http://"+domain+path, nil))
		return w.Code, w.Body.String(), w.Header().Get("Location")
	}
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		code, body, loc := get(apiv1.ListenerHTTP, m, apiv1.ACMEChallengePath+token)
		if code != http.StatusOK || loc != "" || (m == http.MethodGet && body != answer) {
			t.Errorf("%s challenge with redirect_http: %d %q location %q", m, code, body, loc)
		}
	}
	// An unknown token is not answered by the challenge, nor sent to the lookup.
	if code, _, loc := get(apiv1.ListenerHTTP, http.MethodGet, apiv1.ACMEChallengePath+"tok_unknown0123456789abcdef"); code == http.StatusOK ||
		code == http.StatusTemporaryRedirect || strings.Contains(loc, "lookup") {
		t.Errorf("unknown token: %d %q", code, loc)
	}
	for _, kind := range []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS} {
		code, body, loc := get(kind, http.MethodGet, "/account")
		if code == http.StatusTemporaryRedirect || strings.Contains(body, "lookup is starting") || (loc != "" && !strings.HasPrefix(loc, "https://"+domain)) {
			t.Errorf("%s /account went to the lookup: %d %s %q", kind, code, body, loc)
		}
	}
}
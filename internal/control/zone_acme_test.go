package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

// nodeSnap is a node's applied snapshot.
type nodeSnap struct{ s apiv1.ClusterSnapshot }

func (n nodeSnap) Snapshot() (apiv1.ClusterSnapshot, bool) { return n.s, true }
func (n nodeSnap) Changed() <-chan struct{}                { return nil }

// TestZoneHostnameACMEChallenge: a node running lookup and edge gets the
// pending HTTP-01 challenge of its zone hostname, although no service
// publishes that name, and answers it on the plain HTTP listener; every
// other zone request still goes to the lookup, and the challenge reaches
// no node that could not answer it.
func TestZoneHostnameACMEChallenge(t *testing.T) {
	f := newFixture(t)
	ctx := f.ctx
	crt := certs.New(auth.Static(f.st), certs.Options{})
	svc := New(auth.Static(f.st), Options{TLS: func(r *store.ReadTx) (*certs.Delivery, error) { return crt.ReadDelivery(r) }})
	site, share, svcID := apiv1.NewID(apiv1.PrefixSite), apiv1.NewID(apiv1.PrefixShare), apiv1.NewID(apiv1.PrefixService)
	mk := func(name string, roles ...apiv1.Role) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: name,
			Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: roles, SiteID: site,
			Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, Version: "test", EnrolledAt: time.Now().UTC()}
	}
	both, only := mk("sfo-01", apiv1.RoleAgent, apiv1.RoleLookup, apiv1.RoleEdge), mk("sfo-lookup", apiv1.RoleLookup)
	edge := mk("sfo-edge", apiv1.RoleAgent, apiv1.RoleEdge)
	const zone, token, answer = "sfo.cdn.mysite.com", "tok_0123456789abcdefABCDEF", "tok_0123456789abcdefABCDEF.thumb"
	if err := f.st.Update(ctx, func(tx *store.Tx) error {
		put := func(kind apiv1.ResourceKind, id string, v any) {
			b, _ := json.Marshal(v)
			if _, err := tx.Create(kind, id, b, store.Change{Actor: f.owner}); err != nil {
				t.Fatal(err)
			}
		}
		put(apiv1.ResourceSite, site, apiv1.Site{Schema: apiv1.SchemaSite, ID: site, Name: "sfo"})
		put(apiv1.ResourceShare, share, apiv1.Share{Schema: apiv1.SchemaShare, ID: share, Name: "web", Policy: apiv1.DefaultSharePolicy()})
		for _, n := range []apiv1.NodeIdentity{both, only, edge} {
			put(apiv1.ResourceNode, n.ID, n)
		}
		put(apiv1.ResourceService, svcID, apiv1.Service{Schema: apiv1.SchemaService, ID: svcID, Name: "web", Domains: []string{"www.mysite.com"},
			PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: share},
			Targets: apiv1.ServiceTargets{SiteIDs: []string{site}}, PolicyTTLSeconds: 3600, Revision: 1})
		put(apiv1.ResourceACMEChallenge, token, map[string]any{"token": token, "domain": zone, "key_authorization": answer,
			"certificate_id": apiv1.NewID(apiv1.PrefixCertificate), "created_at": time.Now().UTC()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := routing.New(auth.Static(f.st), routing.Options{}).CreateRoute(ctx, f.owner, apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest,
		ServiceID: svcID, SiteID: site, Hostname: zone, EdgeDomain: "cdn.mysite.com", LookupNodeIDs: []string{both.ID, only.ID}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	snap := func(id string) apiv1.ClusterSnapshot {
		s, ok := svc.Snapshot(id)
		if !ok || s.Validate() != nil {
			t.Fatalf("snapshot of %s: %v %v", id, ok, s.Validate())
		}
		return s
	}
	for _, n := range []apiv1.NodeIdentity{only, edge} {
		if c := snap(n.ID).Challenges; len(c) != 0 {
			t.Errorf("%s got a challenge it cannot answer: %+v", n.Name, c)
		}
	}
	s := snap(both.ID)
	if len(s.Challenges) != 1 || s.Challenges[0].Domain != zone {
		t.Errorf("edge+lookup node's challenges: %+v", s.Challenges)
		s.Challenges = []apiv1.NodeChallenge{{Domain: zone, Token: token, KeyAuthorization: answer}} // see the routing half too
	}

	// Readiness: only online servers count, lookup-only ones cannot answer.
	rdy := certs.New(auth.Static(f.st), certs.Options{Acks: svc})
	check := func(id string) apiv1.CertificateCheck {
		for _, c := range rdy.Readiness(ctx, []string{zone}, nil).Domains[0].Checks {
			if c.ID == id {
				return c
			}
		}
		return apiv1.CertificateCheck{}
	}
	online := func(id string, conn apiv1.Connectivity) {
		svc.mu.Lock()
		svc.nodes[id].conn = conn
		svc.mu.Unlock()
	}
	online(only.ID, apiv1.ConnOnline)
	if c := check("edges"); c.Status != apiv1.ReadyBlocking || !strings.Contains(c.Title, "without the edge role") || !strings.Contains(c.Fix, "DNS-01") {
		t.Errorf("lookup-only readiness: %+v", c)
	}
	online(both.ID, apiv1.ConnOnline)
	if c := check("edges"); c.Status != apiv1.ReadyOK {
		t.Errorf("edge+lookup readiness: %+v", c)
	}
	if c := check("lookups"); c.Status != apiv1.ReadyWarning {
		t.Errorf("mixed zone readiness: %+v", c)
	}
	online(only.ID, apiv1.ConnOffline)
	if c := check("lookups"); c.ID != "" {
		t.Errorf("warning without a lookup-only server: %+v", c)
	}

	colo := &routing.Colocated{}
	colo.Set(&routing.Lookup{Snapshots: nodeSnap{s}})
	e := &publish.Edge{Snapshots: nodeSnap{s}}
	get := func(kind apiv1.ListenerKind, method, path string) (int, string) {
		w := httptest.NewRecorder()
		colo.Wrap(kind, e.Handler(kind)).ServeHTTP(w, httptest.NewRequest(method, "http://"+zone+path, nil))
		return w.Code, w.Body.String()
	}
	if code, body := get(apiv1.ListenerHTTP, http.MethodGet, apiv1.ACMEChallengePath+token); code != 200 || body != answer {
		t.Errorf("challenge on the HTTP listener: %d %q", code, body)
	}
	// The lookup has not started: its own 503 shows who answered.
	for _, c := range []struct {
		kind         apiv1.ListenerKind
		method, path string
	}{
		{apiv1.ListenerHTTP, "GET", "/a.png"}, {apiv1.ListenerHTTP, "GET", "/"}, {apiv1.ListenerHTTP, "GET", apiv1.ACMEChallengePath + "unknown"},
		{apiv1.ListenerHTTP, "POST", apiv1.ACMEChallengePath + token}, {apiv1.ListenerHTTPS, "GET", apiv1.ACMEChallengePath + token},
	} {
		if code, body := get(c.kind, c.method, c.path); code != http.StatusServiceUnavailable || !strings.Contains(body, "lookup is starting") {
			t.Errorf("%s %s %s left the lookup: %d %s", c.kind, c.method, c.path, code, body)
		}
	}
}

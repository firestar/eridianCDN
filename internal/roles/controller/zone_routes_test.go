package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
	"meridian/internal/routing"
	"meridian/internal/store"
)

// TestZoneRouteAPI drives /api/v1/zones (card 13) through the controller
// handler: session required, create with normalization, list filtered by
// service, If-Match updates, validation errors with field paths, delete.
func TestZoneRouteAPI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	site, share, svc := apiv1.NewID(apiv1.PrefixSite), apiv1.NewID(apiv1.PrefixShare), apiv1.NewID(apiv1.PrefixService)
	lk := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: "sfo-lookup-01", Hostname: "sfo-lookup-01",
		Fingerprint: "sha256:" + strings.Repeat("cd", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleLookup}, SiteID: site, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryHeld,
		Version: "test", EnrolledAt: time.Now().UTC()}
	err := st.Update(ctx, func(tx *store.Tx) error {
		put := func(kind apiv1.ResourceKind, id string, v any) error {
			b, _ := json.Marshal(v)
			_, err := tx.Create(kind, id, b, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
			return err
		}
		if err := put(apiv1.ResourceSite, site, apiv1.Site{Schema: apiv1.SchemaSite, ID: site, Name: "sfo"}); err != nil {
			return err
		}
		if err := put(apiv1.ResourceNode, lk.ID, lk); err != nil {
			return err
		}
		if err := put(apiv1.ResourceShare, share, apiv1.Share{Schema: apiv1.SchemaShare, ID: share, Name: "test", Policy: apiv1.DefaultSharePolicy()}); err != nil {
			return err
		}
		return put(apiv1.ResourceService, svc, apiv1.Service{Schema: apiv1.SchemaService, ID: svc, Name: "sfo-test",
			Domains: []string{"sfo.cdn.mysite.com"}, PathPrefix: "/share/test/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
			Origin: apiv1.ServiceOrigin{ShareID: share}, Targets: apiv1.ServiceTargets{SiteIDs: []string{site}}, PolicyTTLSeconds: 3600, Revision: 1})
	})
	if err != nil {
		t.Fatal(err)
	}
	zr := routing.New(auth.Static(st), routing.Options{})
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) { zr.Routes(mux, a) }))
	defer api.Close()

	anon := &apiCall{t: t, base: api.URL}
	anon.do("GET", "/api/v1/zones", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	req := apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: svc, SiteID: site, Hostname: "SFO.cdn.mysite.com",
		EdgeDomain: "cdn.mysite.com", LookupNodeIDs: []string{lk.ID}}
	bad := req
	bad.Strategy = "random"
	if r := owner.do("POST", "/api/v1/zones", bad, nil); r.status != 400 || !strings.Contains(r.body, `"field":"strategy"`) {
		t.Fatalf("bad strategy: %d %s", r.status, r.body)
	}
	r = owner.do("POST", "/api/v1/zones", req, nil)
	if r.status != 201 || r.res.Header.Get("ETag") == "" {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	var z apiv1.ZoneRoute
	if err := apiv1.Decode([]byte(r.body), apiv1.SchemaZoneRoute, &z); err != nil {
		t.Fatal(err)
	}
	if z.Hostname != "sfo.cdn.mysite.com" || z.Strategy != apiv1.StrategyLeastUtilization {
		t.Fatalf("created %+v", z)
	}
	var page apiv1.Page[apiv1.ZoneRoute]
	r = owner.do("GET", "/api/v1/zones?service_id="+svc, nil, nil)
	if json.Unmarshal([]byte(r.body), &page); len(page.Items) != 1 {
		t.Fatalf("list: %s", r.body)
	}
	r = owner.do("GET", "/api/v1/zones?service_id="+apiv1.NewID(apiv1.PrefixService), nil, nil)
	if json.Unmarshal([]byte(r.body), &page); len(page.Items) != 0 {
		t.Fatalf("filtered list: %s", r.body)
	}
	req.Strategy = apiv1.StrategyWeightedRoundRobin
	owner.do("PUT", "/api/v1/zones/"+z.ID, req, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	r = owner.do("PUT", "/api/v1/zones/"+z.ID, req, map[string]string{"If-Match": apiv1.ETag(z.Revision)})
	if r.status != 200 || !strings.Contains(r.body, `"weighted_round_robin"`) || r.res.Header.Get("ETag") != apiv1.ETag(2) {
		t.Fatalf("update: %d %s", r.status, r.body)
	}
	owner.do("DELETE", "/api/v1/zones/"+z.ID, nil, map[string]string{"If-Match": apiv1.ETag(1)}).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	if r := owner.do("DELETE", "/api/v1/zones/"+z.ID, nil, map[string]string{"If-Match": apiv1.ETag(2)}); r.status != 204 {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	owner.do("GET", "/api/v1/zones/"+z.ID, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
}

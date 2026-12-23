package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/publish"
	"eridian/internal/store"
	"eridian/internal/tenancy"
)

// TestEdgeCheckRoute: the check needs service.read and the customer scope of
// the service and the draft, names no other customer's service, and writes
// nothing.
func TestEdgeCheckRoute(t *testing.T) {
	ctx := context.Background()
	a, st := testAuth(t, t.TempDir())
	ten := tenancy.New(auth.Static(st), tenancy.Options{})
	pub := publish.New(auth.Static(st), publish.Options{Tenancy: ten})
	srv := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		pub.Routes(mux, a)
		pub.RolloutRoutes(mux, a)
		ten.Routes(mux, a)
	}))
	defer srv.Close()
	anon := &apiCall{t: t, base: srv.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	decode := func(r reply, schema string, v any) {
		t.Helper()
		if (r.status != 200 && r.status != 201) || apiv1.Decode([]byte(r.body), schema, v) != nil {
			t.Fatalf("%s: %d %s", schema, r.status, r.body)
		}
	}
	var custA, custB apiv1.Customer
	decode(owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "Alpha", Email: "ops@alpha.test",
		Domains: []string{"shared.test", "alpha.test"}}, nil), apiv1.SchemaCustomer, &custA)
	decode(owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "Beta", Email: "ops@beta.test"}, nil), apiv1.SchemaCustomer, &custB)
	var svcA apiv1.Service
	reqA := proxyReq("alpha", "cdn.shared.test", "https://origin.alpha.test", custA.ID, nil)
	reqA.PathPrefix = "/"
	reqB := proxyReq("beta-hidden", "cdn.shared.test", "https://origin.beta.test", custB.ID, nil)
	reqB.PathPrefix = "/beta/"
	decode(owner.do("POST", "/api/v1/services", reqA, nil), apiv1.SchemaService, &svcA)
	// Stored before the domain was claimed: a write would be refused now.
	svcB := reqB.Service(apiv1.NewID(apiv1.PrefixService), 1)
	if err := st.Update(ctx, func(tx *store.Tx) error {
		b, _ := json.Marshal(svcB)
		_, err := tx.Create(apiv1.ResourceService, svcB.ID, b, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "fixture"}, Summary: "fixture"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	draft := func(id string, spec apiv1.ServiceRequest) (d apiv1.ServiceDraft) {
		t.Helper()
		decode(owner.do("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: id, Spec: &spec}, nil), apiv1.SchemaServiceDraft, &d)
		return d
	}
	dA, dB := draft(svcA.ID, reqA), draft(svcB.ID, reqB)
	reqNew := proxyReq("new", "new.alpha.test", "https://origin.alpha.test", custA.ID, nil)
	reqNew.PathPrefix = "/"
	dNew := draft("", reqNew)
	stolen := reqA
	stolen.CustomerID = custB.ID
	dMoved := draft(svcA.ID, stolen)

	var inv apiv1.TeamInvitation
	decode(owner.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "op@alpha.test", DisplayName: "Alpha Op", Role: apiv1.UserViewer, Scope: apiv1.ScopeCustomers, CustomerIDs: []string{custA.ID}}, nil), apiv1.SchemaTeamInvitation, &inv)
	r = anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept, Token: inv.Token, Password: "another horse battery"}, nil)
	if r.status != 201 {
		t.Fatalf("accept: %d %s", r.status, r.body)
	}
	scoped := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	check := func(c *apiCall, id, draft, url string) reply {
		return c.do("POST", "/api/v1/services/"+id+"/edge-check", apiv1.EdgeCheckRequest{Schema: apiv1.SchemaEdgeCheckRequest, DraftID: draft, URL: url}, nil)
	}
	const url = "http://cdn.shared.test/a"
	if r = check(anon, svcA.ID, "", url); r.status != 401 && r.status != 403 {
		t.Errorf("anonymous: %d", r.status)
	}
	seq := func() (n uint64) {
		t.Helper()
		if err := st.View(ctx, func(r *store.ReadTx) error {
			var err error
			n, err = r.LastSeq()
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := seq()
	var c apiv1.EdgeCheck
	decode(check(scoped, svcA.ID, "", url), apiv1.SchemaEdgeCheck, &c)
	if c.Status != 200 || c.ServiceID != svcA.ID {
		t.Errorf("own service: %+v", c)
	}
	decode(check(scoped, svcA.ID, dA.ID, url), apiv1.SchemaEdgeCheck, &c)
	decode(check(scoped, dNew.ServiceID, dNew.ID, "http://new.alpha.test/a"), apiv1.SchemaEdgeCheck, &c)
	if c.Status != 200 || c.Revision != 1 {
		t.Errorf("draft of a new service: %+v", c)
	}
	r = check(scoped, svcA.ID, "", "http://cdn.shared.test/beta/a")
	if !strings.Contains(r.body, "other_service") || strings.Contains(r.body, "beta-hidden") || strings.Contains(r.body, svcB.ID) || strings.Contains(r.body, custB.ID) {
		t.Errorf("another customer's service: %s", r.body)
	}
	if r = check(owner, svcA.ID, "", "http://cdn.shared.test/beta/a"); !strings.Contains(r.body, "beta-hidden") {
		t.Errorf("the owner is not told which service: %s", r.body)
	}
	if n := seq(); n != before {
		t.Errorf("%d events written", n-before)
	}
	check(scoped, svcB.ID, "", url).expectErr(t, 404, apiv1.CodeNotFound)
	check(scoped, svcB.ID, dB.ID, url).expectErr(t, 404, apiv1.CodeNotFound)
	check(scoped, svcA.ID, dB.ID, url).expectErr(t, 404, apiv1.CodeNotFound)
	check(scoped, svcA.ID, dMoved.ID, url).expectErr(t, 404, apiv1.CodeNotFound)
	check(scoped, dNew.ServiceID, "", url).expectErr(t, 404, apiv1.CodeNotFound)
	check(owner, svcA.ID, dB.ID, url).expectErr(t, 400, apiv1.CodeInvalidArgument)
	r = check(owner, svcA.ID, "", "http://cdn.shared.test/%zz?eri_sig=topsecret")
	if r.expectErr(t, 400, apiv1.CodeInvalidArgument); strings.Contains(r.body, "topsecret") {
		t.Errorf("error repeats the URL: %s", r.body)
	}
}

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
	"eridian/internal/tenancy"
)

// TestRolloutCustomerScope: a customer-scoped operator sees and changes
// drafts, previews, rollouts and drift of its customers' services only;
// everything else is not found, and drafts cannot be assigned elsewhere.
func TestRolloutCustomerScope(t *testing.T) {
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
	decode(owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "Alpha",
		Email: "ops@alpha.test", Domains: []string{"alpha.test"}}, nil), apiv1.SchemaCustomer, &custA)
	decode(owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "Beta",
		Email: "ops@beta.test", Domains: []string{"beta.test"}}, nil), apiv1.SchemaCustomer, &custB)
	var svcA, svcB apiv1.Service
	decode(owner.do("POST", "/api/v1/services", proxyReq("alpha", "cdn.alpha.test", "https://origin.alpha.test", custA.ID, nil), nil), apiv1.SchemaService, &svcA)
	decode(owner.do("POST", "/api/v1/services", proxyReq("beta", "cdn.beta.test", "https://origin.beta.test", custB.ID, nil), nil), apiv1.SchemaService, &svcB)
	draftOf := func(c *apiCall, svc string, spec *apiv1.ServiceRequest) reply {
		return c.do("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: svc, Spec: spec}, nil)
	}
	var dB apiv1.ServiceDraft
	decode(draftOf(owner, svcB.ID, nil), apiv1.SchemaServiceDraft, &dB)
	if dB.Spec.CustomerID != custB.ID || dB.BaseRevision != 1 {
		t.Fatalf("default draft spec: %+v", dB)
	}

	var inv apiv1.TeamInvitation
	decode(owner.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "op@alpha.test", DisplayName: "Alpha Op", Role: apiv1.UserOperator, Scope: apiv1.ScopeCustomers,
		CustomerIDs: []string{custA.ID}}, nil), apiv1.SchemaTeamInvitation, &inv)
	r = anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
		Token: inv.Token, Password: "another horse battery"}, nil)
	if r.status != 201 {
		t.Fatalf("accept: %d %s", r.status, r.body)
	}
	scoped := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	// Beta's draft, service rollout and drift are not found.
	scoped.do("GET", "/api/v1/drafts/"+dB.ID, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	scoped.do("GET", "/api/v1/drafts/"+dB.ID+"/preview", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	scoped.do("POST", "/api/v1/drafts/"+dB.ID+"/rollout", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest},
		map[string]string{"If-Match": apiv1.ETag(1)}).expectErr(t, 404, apiv1.CodeNotFound)
	scoped.do("DELETE", "/api/v1/drafts/"+dB.ID, nil, map[string]string{"If-Match": apiv1.ETag(1)}).expectErr(t, 404, apiv1.CodeNotFound)
	scoped.do("GET", "/api/v1/services/"+svcB.ID+"/rollout", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	scoped.do("GET", "/api/v1/services/"+svcB.ID+"/drift", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	scoped.do("POST", "/api/v1/services/"+svcB.ID+"/rollout/rollback", nil, map[string]string{"If-Match": apiv1.ETag(1)}).
		expectErr(t, 404, apiv1.CodeNotFound)
	draftOf(scoped, svcB.ID, nil).expectErr(t, 404, apiv1.CodeNotFound)
	// Nor can a draft hand Alpha's service to Beta, or create one for Beta.
	steal := proxyReq("alpha", "cdn.alpha.test", "https://origin.alpha.test", custB.ID, nil)
	draftOf(scoped, svcA.ID, &steal).expectErr(t, 403, apiv1.CodePermissionDenied)
	draftOf(scoped, "", &steal).expectErr(t, 403, apiv1.CodePermissionDenied)

	// A domain Beta claims is refused without naming Beta, on a write and
	// in a preview; an infrastructure user is told.
	taken := proxyReq("intruder", "new.beta.test", "https://origin.alpha.test", custA.ID, nil)
	r = scoped.do("POST", "/api/v1/services", taken, nil)
	r.expectErr(t, 422, apiv1.CodeFailedPrecondition)
	var dT apiv1.ServiceDraft
	decode(draftOf(scoped, "", &taken), apiv1.SchemaServiceDraft, &dT)
	pr := scoped.do("GET", "/api/v1/drafts/"+dT.ID+"/preview", nil, nil)
	if pr.status != 200 || !strings.Contains(pr.body, "claimed by another customer") || strings.Contains(r.body+pr.body, custB.ID) {
		t.Fatalf("a claimed domain names its customer: %s %s", r.body, pr.body)
	}
	if r = owner.do("GET", "/api/v1/drafts/"+dT.ID+"/preview", nil, nil); !strings.Contains(r.body, custB.ID) {
		t.Fatalf("the owner is not told who claims the domain: %s", r.body)
	}
	if r = scoped.do("DELETE", "/api/v1/drafts/"+dT.ID, nil, map[string]string{"If-Match": apiv1.ETag(1)}); r.status != 204 {
		t.Fatalf("delete draft: %d %s", r.status, r.body)
	}

	// Alpha: draft, list (Beta's hidden), preview and roll out.
	var dA apiv1.ServiceDraft
	spec := proxyReq("alpha", "cdn.alpha.test", "https://origin2.alpha.test", custA.ID, nil)
	decode(draftOf(scoped, svcA.ID, &spec), apiv1.SchemaServiceDraft, &dA)
	var page apiv1.Page[apiv1.ServiceDraft]
	r = scoped.do("GET", "/api/v1/drafts", nil, nil)
	if json.Unmarshal([]byte(r.body), &page) != nil || len(page.Items) != 1 || page.Items[0].ID != dA.ID {
		t.Fatalf("scoped drafts: %s", r.body)
	}
	r = owner.do("GET", "/api/v1/drafts?service_id="+svcB.ID, nil, nil)
	if json.Unmarshal([]byte(r.body), &page) != nil || len(page.Items) != 1 || page.Items[0].ID != dB.ID {
		t.Fatalf("owner drafts by service: %s", r.body)
	}
	var pv apiv1.ServicePreview
	decode(scoped.do("GET", "/api/v1/drafts/"+dA.ID+"/preview", nil, nil), apiv1.SchemaServicePreview, &pv)
	if !pv.Valid || len(pv.Changes) != 1 || pv.Changes[0] != "origin" {
		t.Fatalf("preview: %+v", pv)
	}
	var ro apiv1.ServiceRollout
	decode(scoped.do("POST", "/api/v1/drafts/"+dA.ID+"/rollout", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest},
		map[string]string{"If-Match": apiv1.ETag(dA.Revision)}), apiv1.SchemaServiceRollout, &ro)
	decode(scoped.do("GET", "/api/v1/services/"+svcA.ID+"/rollout", nil, nil), apiv1.SchemaServiceRollout, &ro)
	if ro.ToRevision != 2 || ro.State != apiv1.RolloutRunning {
		t.Fatalf("scoped rollout: %+v", ro)
	}
	decode(scoped.do("POST", "/api/v1/services/"+svcA.ID+"/rollout/rollback", nil, map[string]string{"If-Match": apiv1.ETag(ro.Revision)}),
		apiv1.SchemaServiceRollout, &ro)
	if ro.State != apiv1.RolloutRolledBack || ro.RollbackRevision != 3 {
		t.Fatalf("scoped rollback: %+v", ro)
	}
	scoped.do("POST", "/api/v1/services/"+svcA.ID+"/rollout/explode", nil, map[string]string{"If-Match": apiv1.ETag(ro.Revision)}).
		expectErr(t, 404, apiv1.CodeNotFound)
}

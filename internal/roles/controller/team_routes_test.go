package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
	"meridian/internal/publish"
	"meridian/internal/shares"
	"meridian/internal/store"
	"meridian/internal/tenancy"
)

// TestTeamAccessAPI drives card 20 through the real controller routes:
// invitations, role and customer scopes on the customer and service APIs,
// infrastructure-only routes, live access changes and last-owner
// protection. UI authorization is tested separately in web/src.
func TestTeamAccessAPI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	ten := tenancy.New(auth.Static(st), tenancy.Options{})
	sh := shares.New(auth.Static(st), shares.Options{})
	pub := publish.New(auth.Static(st), publish.Options{Tenancy: ten})
	srv := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		sh.Routes(mux, a)
		pub.Routes(mux, a)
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
	ownerSess := decodeSession(t, r.body)
	owner := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: ownerSess.CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: ownerSess.User.ID}
	if !slices.Contains(ownerSess.Permissions, "team.manage") || !slices.Contains(ownerSess.Permissions, "cluster.edit") {
		t.Fatalf("owner permissions: %v", ownerSess.Permissions)
	}

	// Two customers with a share and a service each.
	mkShare := func(name string) apiv1.Share {
		s, err := sh.CreateShare(ctx, ownerActor, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	alphaShare, betaShare := mkShare("alpha"), mkShare("beta")
	decode := func(r reply, schema string, v any) {
		t.Helper()
		if (r.status != 200 && r.status != 201) || apiv1.Decode([]byte(r.body), schema, v) != nil {
			t.Fatalf("%s: %d %s", schema, r.status, r.body)
		}
	}
	custReq := func(name, domain, shareID string) apiv1.CustomerRequest {
		return apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: name, Email: "ops@" + domain,
			Domains: []string{domain}, ShareIDs: []string{shareID}}
	}
	var custA, custB apiv1.Customer
	decode(owner.do("POST", "/api/v1/customers", custReq("Alpha Co", "alpha.test", alphaShare.ID), nil), apiv1.SchemaCustomer, &custA)
	decode(owner.do("POST", "/api/v1/customers", custReq("Beta Co", "beta.test", betaShare.ID), nil), apiv1.SchemaCustomer, &custB)
	svcReq := func(name, domain, shareID, cust string) apiv1.ServiceRequest {
		return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: name, Domains: []string{domain},
			Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: shareID}, CustomerID: cust}
	}
	var svcA, svcB apiv1.Service
	decode(owner.do("POST", "/api/v1/services", svcReq("alpha_site", "cdn.alpha.test", alphaShare.ID, custA.ID), nil), apiv1.SchemaService, &svcA)
	decode(owner.do("POST", "/api/v1/services", svcReq("beta_site", "cdn.beta.test", betaShare.ID, custB.ID), nil), apiv1.SchemaService, &svcB)

	// ---- invitations ----
	invite := func(req apiv1.TeamInvitationRequest) apiv1.TeamInvitation {
		t.Helper()
		req.Schema = apiv1.SchemaTeamInvitationRequest
		var inv apiv1.TeamInvitation
		decode(owner.do("POST", "/api/v1/team/invitations", req, nil), apiv1.SchemaTeamInvitation, &inv)
		if inv.Token == "" || inv.State != apiv1.TeamInvitePending {
			t.Fatalf("invitation: %+v", inv)
		}
		return inv
	}
	accept := func(tok, password string) (*apiCall, apiv1.Session) {
		t.Helper()
		r := anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
			Token: tok, Password: password}, nil)
		if r.status != 201 {
			t.Fatalf("accept: %d %s", r.status, r.body)
		}
		s := decodeSession(t, r.body)
		return &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: s.CSRFToken}, s
	}
	opInv := invite(apiv1.TeamInvitationRequest{Email: "Scoped.Op@example.com", DisplayName: "Scoped Op", Role: apiv1.UserOperator,
		Scope: apiv1.ScopeCustomers, CustomerIDs: []string{custA.ID}})
	if opInv.Email != "scoped.op@example.com" {
		t.Fatalf("email not normalized: %s", opInv.Email)
	}
	// Bad grants, duplicates and unknown customers are refused.
	owner.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "x@example.com", Role: apiv1.UserOwner, Scope: apiv1.ScopeCustomers, CustomerIDs: []string{custA.ID}}, nil).
		expectErr(t, 400, apiv1.CodeInvalidArgument)
	owner.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "scoped.op@example.com", Role: apiv1.UserViewer}, nil).expectErr(t, 409, apiv1.CodeConflict)
	owner.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "owner@example.com", Role: apiv1.UserViewer}, nil).expectErr(t, 409, apiv1.CodeConflict)
	owner.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "y@example.com", Role: apiv1.UserViewer, Scope: apiv1.ScopeCustomers, CustomerIDs: []string{apiv1.NewID(apiv1.PrefixCustomer)}}, nil).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)

	// Lists never show tokens; lookup is public and shows the grant.
	if r := owner.do("GET", "/api/v1/team/invitations", nil, nil); r.status != 200 || strings.Contains(r.body, opInv.Token) {
		t.Fatalf("list invitations: %d %s", r.status, r.body)
	}
	var looked apiv1.TeamInvitation
	decode(anon.do("POST", "/api/v1/team/invitations/lookup", apiv1.TeamInvitationToken{Schema: apiv1.SchemaTeamInvitationToken, Token: opInv.Token}, nil),
		apiv1.SchemaTeamInvitation, &looked)
	if looked.Email != opInv.Email || looked.Token != "" || looked.Scope != apiv1.ScopeCustomers {
		t.Fatalf("lookup: %+v", looked)
	}
	anon.do("POST", "/api/v1/team/invitations/lookup", apiv1.TeamInvitationToken{Schema: apiv1.SchemaTeamInvitationToken, Token: "nope"}, nil).
		expectErr(t, 403, apiv1.CodePermissionDenied)

	op, opSess := accept(opInv.Token, "operator password 1")
	if opSess.User.Scope != apiv1.ScopeCustomers || !slices.Equal(opSess.User.CustomerIDs, []string{custA.ID}) ||
		opSess.User.DisplayName != "Scoped Op" {
		t.Fatalf("accepted user: %+v", opSess.User)
	}
	for _, p := range []string{"customer.read", "customer.edit", "service.read", "service.edit"} {
		if !slices.Contains(opSess.Permissions, p) {
			t.Errorf("scoped operator lacks %s: %v", p, opSess.Permissions)
		}
	}
	for _, p := range []string{"cluster.read", "audit.read", "team.read", "customer.manage"} {
		if slices.Contains(opSess.Permissions, p) {
			t.Errorf("scoped operator holds %s", p)
		}
	}
	// Single use.
	anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
		Token: opInv.Token, Password: "operator password 1"}, nil).expectErr(t, 403, apiv1.CodePermissionDenied)

	// A revoked invitation cannot be used.
	revInv := invite(apiv1.TeamInvitationRequest{Email: "late@example.com", Role: apiv1.UserViewer})
	if r := owner.do("DELETE", "/api/v1/team/invitations/"+revInv.ID, nil, nil); r.status != 204 {
		t.Fatalf("revoke invitation: %d %s", r.status, r.body)
	}
	anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
		Token: revInv.Token, Password: "viewer password 12"}, nil).expectErr(t, 403, apiv1.CodePermissionDenied)

	viewer, viewerSess := accept(invite(apiv1.TeamInvitationRequest{Email: "viewer@example.com", Role: apiv1.UserViewer}).Token, "viewer password 12")

	// ---- customer scope ----
	var custPage apiv1.Page[apiv1.Customer]
	if r := op.do("GET", "/api/v1/customers", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &custPage) != nil ||
		len(custPage.Items) != 1 || custPage.Items[0].ID != custA.ID {
		t.Fatalf("scoped customer list: %d %s", r.status, r.body)
	}
	op.do("GET", "/api/v1/customers/"+custB.ID, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	op.do("GET", "/api/v1/customers/"+custB.ID+"/usage", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	if r := op.do("GET", "/api/v1/customers/"+custA.ID, nil, nil); r.status != 200 {
		t.Fatalf("own customer: %d %s", r.status, r.body)
	}
	op.do("POST", "/api/v1/customers", custReq("Gamma", "gamma.test", betaShare.ID), nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	op.do("DELETE", "/api/v1/customers/"+custA.ID, nil, map[string]string{"If-Match": apiv1.ETag(custA.Revision)}).
		expectErr(t, 403, apiv1.CodePermissionDenied)
	rename := custReq("Alpha Renamed", "alpha.test", alphaShare.ID)
	if r := op.do("PUT", "/api/v1/customers/"+custA.ID, rename, map[string]string{"If-Match": apiv1.ETag(custA.Revision)}); r.status != 200 {
		t.Fatalf("scoped rename: %d %s", r.status, r.body)
	} else {
		decode(r, apiv1.SchemaCustomer, &custA)
	}
	widen := custReq("Alpha Renamed", "alpha.test", alphaShare.ID)
	widen.ShareIDs = append(widen.ShareIDs, betaShare.ID)
	op.do("PUT", "/api/v1/customers/"+custA.ID, widen, map[string]string{"If-Match": apiv1.ETag(custA.Revision)}).
		expectErr(t, 403, apiv1.CodePermissionDenied)
	op.do("PUT", "/api/v1/customers/"+custB.ID, custReq("Mine now", "beta.test", betaShare.ID),
		map[string]string{"If-Match": apiv1.ETag(custB.Revision)}).expectErr(t, 404, apiv1.CodeNotFound)

	// ---- service scope ----
	var svcPage apiv1.Page[apiv1.Service]
	if r := op.do("GET", "/api/v1/services", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &svcPage) != nil ||
		len(svcPage.Items) != 1 || svcPage.Items[0].ID != svcA.ID {
		t.Fatalf("scoped service list: %d %s", r.status, r.body)
	}
	op.do("GET", "/api/v1/services/"+svcB.ID, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	op.do("GET", "/api/v1/services/"+svcB.ID+"/targets", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	op.do("DELETE", "/api/v1/services/"+svcB.ID, nil, map[string]string{"If-Match": apiv1.ETag(svcB.Revision)}).
		expectErr(t, 404, apiv1.CodeNotFound)
	op.do("POST", "/api/v1/services", svcReq("steal", "www.beta.test", betaShare.ID, custB.ID), nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	op.do("POST", "/api/v1/services", svcReq("unowned", "www.other.test", alphaShare.ID, ""), nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	// Moving its own service to another customer is refused too.
	op.do("PUT", "/api/v1/services/"+svcA.ID, svcReq("alpha_site", "cdn.beta.test", betaShare.ID, custB.ID),
		map[string]string{"If-Match": apiv1.ETag(svcA.Revision)}).expectErr(t, 403, apiv1.CodePermissionDenied)
	var svcA2 apiv1.Service
	decode(op.do("POST", "/api/v1/services", svcReq("alpha_www", "www.alpha.test", alphaShare.ID, custA.ID), nil), apiv1.SchemaService, &svcA2)

	// ---- infrastructure-only routes ----
	for _, path := range []string{"/api/v1/shares", "/api/v1/events", "/api/v1/users", "/api/v1/team/invitations"} {
		op.do("GET", path, nil, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	}
	var eff apiv1.EffectivePermissions
	decode(op.do("GET", "/api/v1/me/permissions", nil, nil), apiv1.SchemaEffectivePermissions, &eff)
	if eff.Scope != apiv1.ScopeCustomers || !slices.Contains(eff.Denied, "cluster.read") || len(eff.Granted) != 4 {
		t.Fatalf("effective permissions: %+v", eff)
	}

	// Viewer (infrastructure scope): reads everything, changes nothing.
	for _, path := range []string{"/api/v1/shares", "/api/v1/events", "/api/v1/users", "/api/v1/customers/" + custB.ID, "/api/v1/services/" + svcB.ID} {
		if r := viewer.do("GET", path, nil, nil); r.status != 200 {
			t.Errorf("viewer GET %s: %d %s", path, r.status, r.body)
		}
	}
	viewer.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "z@example.com", Role: apiv1.UserOwner}, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	viewer.do("POST", "/api/v1/services", svcReq("v", "v.alpha.test", alphaShare.ID, custA.ID), nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	op.do("PUT", "/api/v1/users/"+viewerSess.User.ID, apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate, DisplayName: "x",
		Role: apiv1.UserOwner, Status: apiv1.UserActive}, map[string]string{"If-Match": `"1"`}).expectErr(t, 403, apiv1.CodePermissionDenied)

	// ---- live access changes ----
	getUser := func(id string) (apiv1.User, string) {
		t.Helper()
		r := owner.do("GET", "/api/v1/users/"+id, nil, nil)
		var u apiv1.User
		decode(r, apiv1.SchemaUser, &u)
		return u, r.res.Header.Get("ETag")
	}
	update := func(id string, upd apiv1.UserUpdate) reply {
		t.Helper()
		_, etag := getUser(id)
		upd.Schema = apiv1.SchemaUserUpdate
		return owner.do("PUT", "/api/v1/users/"+id, upd, map[string]string{"If-Match": etag})
	}
	// CSRF and If-Match are required.
	(&apiCall{t: t, base: srv.URL, cookie: owner.cookie}).do("PUT", "/api/v1/users/"+opSess.User.ID, apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate,
		DisplayName: "Op", Role: apiv1.UserOperator, Status: apiv1.UserActive}, map[string]string{"If-Match": `"1"`}).expectErr(t, 403, apiv1.CodePermissionDenied)
	owner.do("PUT", "/api/v1/users/"+opSess.User.ID, apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate,
		DisplayName: "Op", Role: apiv1.UserOperator, Status: apiv1.UserActive}, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	// Re-scope to customer B: the live session follows at once.
	if r := update(opSess.User.ID, apiv1.UserUpdate{DisplayName: "Scoped Op", Role: apiv1.UserOperator, Scope: apiv1.ScopeCustomers,
		CustomerIDs: []string{custB.ID}, Status: apiv1.UserActive}); r.status != 200 {
		t.Fatalf("rescope: %d %s", r.status, r.body)
	}
	op.do("GET", "/api/v1/customers/"+custA.ID, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	if r := op.do("GET", "/api/v1/customers/"+custB.ID, nil, nil); r.status != 200 {
		t.Fatalf("after rescope: %d %s", r.status, r.body)
	}
	// Disable: sessions end.
	if r := update(opSess.User.ID, apiv1.UserUpdate{DisplayName: "Scoped Op", Role: apiv1.UserOperator, Scope: apiv1.ScopeCustomers,
		CustomerIDs: []string{custB.ID}, Status: apiv1.UserDisabled}); r.status != 200 {
		t.Fatalf("disable: %d %s", r.status, r.body)
	}
	op.do("GET", "/api/v1/session", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	anon.do("POST", "/api/v1/session", apiv1.Login{Schema: apiv1.SchemaLogin, Email: "scoped.op@example.com", Password: "operator password 1"}, nil).
		expectErr(t, 401, apiv1.CodeUnauthenticated)

	// ---- last-owner protection ----
	ownerID := ownerSess.User.ID
	update(ownerID, apiv1.UserUpdate{DisplayName: "Owner", Role: apiv1.UserOperator, Status: apiv1.UserActive}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)
	update(ownerID, apiv1.UserUpdate{DisplayName: "Owner", Role: apiv1.UserOwner, Status: apiv1.UserDisabled}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)
	_, etag := getUser(ownerID)
	owner.do("DELETE", "/api/v1/users/"+ownerID, nil, map[string]string{"If-Match": etag}).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	// With a second owner the first may step down.
	if r := update(viewerSess.User.ID, apiv1.UserUpdate{DisplayName: "Second Owner", Role: apiv1.UserOwner, Status: apiv1.UserActive}); r.status != 200 {
		t.Fatalf("promote: %d %s", r.status, r.body)
	}
	if r := update(ownerID, apiv1.UserUpdate{DisplayName: "Owner", Role: apiv1.UserViewer, Status: apiv1.UserActive}); r.status != 200 {
		t.Fatalf("step down: %d %s", r.status, r.body)
	}
	// Now the former owner lost team.manage on its live session.
	owner.do("GET", "/api/v1/users/"+ownerID+"/sessions", nil, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	viewer.do("PUT", "/api/v1/users/"+viewerSess.User.ID, apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate, DisplayName: "Second Owner",
		Role: apiv1.UserViewer, Status: apiv1.UserActive}, map[string]string{"If-Match": `"2"`}).expectErr(t, 422, apiv1.CodeFailedPrecondition)

	// Audit: invitations and denials recorded, no secrets.
	evs, err := st.Events(ctx, store.EventQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, ev := range evs {
		seen[ev.Type]++
		for _, secret := range []string{opInv.Token, "operator password 1", "viewer password 12"} {
			if strings.Contains(string(ev.Data), secret) {
				t.Fatalf("event %s leaks a secret", ev.Type)
			}
		}
	}
	for _, typ := range []string{"team.invitation_created", "team.invitation_accepted", "team.invitation_revoked",
		"team.invitation_rejected", "access.denied", "user.updated", "session.revoked"} {
		if seen[typ] == 0 {
			t.Errorf("no %s event: %v", typ, seen)
		}
	}
}

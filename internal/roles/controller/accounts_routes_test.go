package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/tenancy"
)

// TestAccountsViewAPI covers the endpoints the Accounts and My account
// views add (card 21): permission previews that change nothing, member and
// personal access history, and newest-first audit paging.
func TestAccountsViewAPI(t *testing.T) {
	ctx := context.Background()
	a, st := testAuth(t, t.TempDir())
	ten := tenancy.New(auth.Static(st), tenancy.Options{})
	srv := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) { ten.Routes(mux, a) }))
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
	decode := func(r reply, schema string, v any) {
		t.Helper()
		if (r.status != 200 && r.status != 201) || apiv1.Decode([]byte(r.body), schema, v) != nil {
			t.Fatalf("%s: %d %s", schema, r.status, r.body)
		}
	}
	var cust apiv1.Customer
	decode(owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "Alpha Co",
		Email: "ops@alpha.test", Domains: []string{"alpha.test"}}, nil), apiv1.SchemaCustomer, &cust)

	// ---- invitation preview: nothing stored ----
	var eff apiv1.EffectivePermissions
	decode(owner.do("POST", "/api/v1/team/invitations/preview", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "scoped@example.com", Role: apiv1.UserOperator, Scope: apiv1.ScopeCustomers, CustomerIDs: []string{cust.ID}}, nil),
		apiv1.SchemaEffectivePermissions, &eff)
	// customer.read, customer.edit, service.read, service.edit and, since
	// contract v47, service_log.read (logs of its own services).
	if eff.Scope != apiv1.ScopeCustomers || len(eff.Granted) != 5 || !slices.Contains(eff.Denied, "cluster.read") {
		t.Fatalf("invitation preview: %+v", eff)
	}
	owner.do("POST", "/api/v1/team/invitations/preview", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "x@example.com", Role: apiv1.UserViewer, Scope: apiv1.ScopeCustomers, CustomerIDs: []string{apiv1.NewID(apiv1.PrefixCustomer)}}, nil).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)
	var invs apiv1.Page[apiv1.TeamInvitation]
	if json.Unmarshal([]byte(owner.do("GET", "/api/v1/team/invitations", nil, nil).body), &invs); len(invs.Items) != 0 {
		t.Fatalf("preview stored an invitation: %+v", invs.Items)
	}

	// Scoped member joins.
	var inv apiv1.TeamInvitation
	decode(owner.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "scoped@example.com", Role: apiv1.UserOperator, Scope: apiv1.ScopeCustomers, CustomerIDs: []string{cust.ID}}, nil),
		apiv1.SchemaTeamInvitation, &inv)
	r = anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
		Token: inv.Token, Password: "scoped password 1"}, nil)
	scopedSess := decodeSession(t, r.body)
	scoped := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: scopedSess.CSRFToken}
	scopedID := scopedSess.User.ID

	// ---- member preview: same checks as the write, nothing changes ----
	getETag := func(id string) string {
		return owner.do("GET", "/api/v1/users/"+id, nil, nil).res.Header.Get("ETag")
	}
	before := getETag(scopedID)
	decode(owner.do("POST", "/api/v1/users/"+scopedID+"/permissions/preview", apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate,
		DisplayName: "Scoped", Role: apiv1.UserViewer, Status: apiv1.UserActive}, nil), apiv1.SchemaEffectivePermissions, &eff)
	if eff.UserID != scopedID || eff.Scope != apiv1.ScopeInfrastructure || !slices.ContainsFunc(eff.Granted, func(g apiv1.PermissionGrant) bool {
		return g.Permission == "cluster.read"
	}) || slices.ContainsFunc(eff.Granted, func(g apiv1.PermissionGrant) bool { return g.Permission == "cluster.edit" }) {
		t.Fatalf("member preview: %+v", eff)
	}
	decode(owner.do("POST", "/api/v1/users/"+scopedID+"/permissions/preview", apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate,
		DisplayName: "Scoped", Role: apiv1.UserOperator, Scope: apiv1.ScopeCustomers, CustomerIDs: []string{cust.ID}, Status: apiv1.UserDisabled}, nil),
		apiv1.SchemaEffectivePermissions, &eff)
	if len(eff.Granted) != 0 || eff.Status != apiv1.UserDisabled {
		t.Fatalf("disabled preview grants: %+v", eff)
	}
	if after := getETag(scopedID); after != before {
		t.Fatalf("preview changed the member: %s -> %s", before, after)
	}
	if r := scoped.do("GET", "/api/v1/customers/"+cust.ID, nil, nil); r.status != 200 {
		t.Fatalf("preview affected the live session: %d %s", r.status, r.body)
	}
	// Demoting the only owner is refused in the preview too.
	owner.do("POST", "/api/v1/users/"+ownerSess.User.ID+"/permissions/preview", apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate,
		DisplayName: "Owner", Role: apiv1.UserViewer, Status: apiv1.UserActive}, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	// Scoped members cannot preview or read others' history.
	scoped.do("POST", "/api/v1/users/"+scopedID+"/permissions/preview", apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate,
		DisplayName: "Scoped", Role: apiv1.UserOwner, Status: apiv1.UserActive}, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	scoped.do("POST", "/api/v1/team/invitations/preview", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "y@example.com", Role: apiv1.UserViewer}, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	scoped.do("GET", "/api/v1/users/"+ownerSess.User.ID+"/activity", nil, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	owner.do("GET", "/api/v1/users/"+apiv1.NewID(apiv1.PrefixUser)+"/activity", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)

	// ---- access history ----
	// An out-of-scope probe by the scoped member lands in its history.
	other := apiv1.NewID(apiv1.PrefixCustomer)
	scoped.do("GET", "/api/v1/customers/"+other, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	page := func(c *apiCall, path string) apiv1.Page[apiv1.Event] {
		t.Helper()
		r := c.do("GET", path, nil, nil)
		var p apiv1.Page[apiv1.Event]
		if r.status != 200 || json.Unmarshal([]byte(r.body), &p) != nil {
			t.Fatalf("GET %s: %d %s", path, r.status, r.body)
		}
		return p
	}
	mine := page(scoped, "/api/v1/me/activity")
	if len(mine.Items) == 0 || mine.Items[0].Type != "access.denied" {
		t.Fatalf("own activity newest first: %+v", mine.Items)
	}
	types := map[string]bool{}
	for i, ev := range mine.Items {
		types[ev.Type] = true
		if ev.Actor.ID != scopedID && ev.Subject.ID != scopedID {
			t.Fatalf("foreign event in own activity: %+v", ev)
		}
		if i > 0 && ev.Seq >= mine.Items[i-1].Seq {
			t.Fatalf("activity not newest first: %d after %d", ev.Seq, mine.Items[i-1].Seq)
		}
	}
	for _, typ := range []string{"access.denied", "session.created", "team.invitation_accepted"} {
		if !types[typ] {
			t.Errorf("own activity lacks %s: %v", typ, types)
		}
	}
	// The owner's history shows the owner's actions, not the member's denial.
	for _, ev := range page(owner, "/api/v1/me/activity?limit=1000").Items {
		if ev.Type == "access.denied" {
			t.Fatalf("member denial in owner's activity: %+v", ev)
		}
	}
	// Owners read the member's history; it pages backwards with before.
	all := page(owner, "/api/v1/users/"+scopedID+"/activity?limit=1000")
	if len(all.Items) != len(mine.Items) || all.NextCursor != "" {
		t.Fatalf("member activity: %d vs own %d (cursor %q)", len(all.Items), len(mine.Items), all.NextCursor)
	}
	first := page(owner, "/api/v1/users/"+scopedID+"/activity?limit=1")
	if len(first.Items) != 1 || first.NextCursor != strconv.FormatUint(first.Items[0].Seq, 10) {
		t.Fatalf("first page: %+v", first)
	}
	rest := page(owner, "/api/v1/users/"+scopedID+"/activity?limit=1000&before="+first.NextCursor)
	if len(rest.Items) != len(all.Items)-1 || rest.Items[0].Seq >= first.Items[0].Seq {
		t.Fatalf("second page: %d items", len(rest.Items))
	}
	// The audit log takes the same filter and order.
	audit := page(owner, "/api/v1/events?user="+scopedID+"&order=desc&limit=1000")
	if len(audit.Items) != len(all.Items) || audit.Items[0].Seq != all.Items[0].Seq {
		t.Fatalf("events?user: %d vs %d", len(audit.Items), len(all.Items))
	}
	asc := page(owner, "/api/v1/events?limit=2")
	if len(asc.Items) != 2 || asc.Items[0].Seq > asc.Items[1].Seq {
		t.Fatalf("default order changed: %+v", asc.Items)
	}
	owner.do("GET", "/api/v1/events?order=sideways", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	owner.do("GET", "/api/v1/me/activity?before=x", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
}

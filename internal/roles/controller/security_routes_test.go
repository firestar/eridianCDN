package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
	"meridian/internal/publish"
	"meridian/internal/store"
	"meridian/internal/tenancy"
)

// Card 41 security regressions: tenant boundaries around origin
// credentials and suspension, and invitation lifetime bound to the
// inviter's authority.

type secFixture struct {
	t            *testing.T
	st           *store.Store
	anon, owner  *apiCall
	custA, custB apiv1.Customer
	// creds is the publish credential registry (controller.origin_credentials).
	creds map[string][]string
}

func (f *secFixture) decode(r reply, schema string, v any) {
	f.t.Helper()
	if (r.status != 200 && r.status != 201) || apiv1.Decode([]byte(r.body), schema, v) != nil {
		f.t.Fatalf("%s: %d %s", schema, r.status, r.body)
	}
}

// invite creates an invitation as c and accepts it, returning the new
// member's session.
func (f *secFixture) invite(c *apiCall, req apiv1.TeamInvitationRequest) (*apiCall, apiv1.Session) {
	f.t.Helper()
	req.Schema = apiv1.SchemaTeamInvitationRequest
	var inv apiv1.TeamInvitation
	f.decode(c.do("POST", "/api/v1/team/invitations", req, nil), apiv1.SchemaTeamInvitation, &inv)
	r := f.anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
		Token: inv.Token, Password: "another horse battery"}, nil)
	if r.status != 201 {
		f.t.Fatalf("accept: %d %s", r.status, r.body)
	}
	sess := decodeSession(f.t, r.body)
	return &apiCall{t: f.t, base: f.anon.base, cookie: sessionCookie(f.t, r.res), csrf: sess.CSRFToken}, sess
}

func newSecFixture(t *testing.T) *secFixture {
	t.Helper()
	ctx := context.Background()
	a, st := testAuth(t, t.TempDir())
	ten := tenancy.New(auth.Static(st), tenancy.Options{})
	creds := map[string][]string{}
	pub := publish.New(auth.Static(st), publish.Options{Tenancy: ten, OriginCredentials: creds})
	srv := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		pub.Routes(mux, a)
		pub.RolloutRoutes(mux, a)
		ten.Routes(mux, a)
	}))
	t.Cleanup(srv.Close)
	f := &secFixture{t: t, st: st, anon: &apiCall{t: t, base: srv.URL}, creds: creds}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := f.anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	f.owner = &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	f.decode(f.owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "Alpha",
		Email: "ops@alpha.test", Domains: []string{"alpha.test"}}, nil), apiv1.SchemaCustomer, &f.custA)
	f.decode(f.owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "Beta",
		Email: "ops@beta.test", Domains: []string{"beta.test"}}, nil), apiv1.SchemaCustomer, &f.custB)
	return f
}

func (f *secFixture) scopedOperator() *apiCall {
	c, _ := f.invite(f.owner, apiv1.TeamInvitationRequest{Email: "op@alpha.test", Role: apiv1.UserOperator,
		Scope: apiv1.ScopeCustomers, CustomerIDs: []string{f.custA.ID}})
	return c
}

func bucketReq(name, domain, cust, bucket, cred string) apiv1.ServiceRequest {
	req := proxyReq(name, domain, "https://origin."+domain, cust, nil)
	req.Origin.Endpoints = append(req.Origin.Endpoints, apiv1.OriginEndpoint{Name: "archive", Kind: apiv1.EndpointObject,
		URL: "https://s3.eu-west-1.amazonaws.com", Bucket: bucket, Region: "eu-west-1", CredentialRef: cred})
	return req
}

// TestScopedOriginCredentials: origin credentials are edge-wide secrets
// bound to customers by controller.origin_credentials (card 26b). A
// service may use only its customer's credentials, whoever writes it;
// unbound (operator) credentials stay for unowned services. Refusals are
// failed_precondition on the endpoint's credential_ref and audited.
func TestScopedOriginCredentials(t *testing.T) {
	f := newSecFixture(t)
	f.creds["alpha-ro"] = []string{f.custA.ID}
	f.creds["beta-ro"] = []string{f.custB.ID}
	f.creds["shared-ro"] = []string{f.custA.ID, f.custB.ID}
	var svcA, svcB apiv1.Service
	f.decode(f.owner.do("POST", "/api/v1/services", bucketReq("alpha", "cdn.alpha.test", f.custA.ID, "alpha-media", "alpha-ro"), nil),
		apiv1.SchemaService, &svcA)
	f.decode(f.owner.do("POST", "/api/v1/services", bucketReq("beta", "cdn.beta.test", f.custB.ID, "beta-private", "beta-ro"), nil),
		apiv1.SchemaService, &svcB)
	scoped := f.scopedOperator()
	put := func(c *apiCall, req apiv1.ServiceRequest) reply {
		var cur apiv1.Service
		f.decode(f.owner.do("GET", "/api/v1/services/"+svcA.ID, nil, nil), apiv1.SchemaService, &cur)
		return c.do("PUT", "/api/v1/services/"+svcA.ID, req, map[string]string{"If-Match": apiv1.ETag(cur.Revision)})
	}
	unbound := func(r reply, status int, code apiv1.Code) {
		t.Helper()
		r.expectErr(t, status, code)
		if code == apiv1.CodeFailedPrecondition && !strings.Contains(r.body, `"field":"origin.endpoints[1].credential_ref"`) {
			t.Fatalf("refusal field: %s", r.body)
		}
	}

	// Customer-A operator: Beta's credential (or an unknown/operator one)
	// is refused on create, update and drafts.
	unbound(scoped.do("POST", "/api/v1/services", bucketReq("img", "img.alpha.test", f.custA.ID, "beta-private", "beta-ro"), nil),
		403, apiv1.CodePermissionDenied)
	unbound(put(scoped, bucketReq("alpha", "cdn.alpha.test", f.custA.ID, "beta-private", "beta-ro")), 403, apiv1.CodePermissionDenied)
	unbound(put(scoped, bucketReq("alpha", "cdn.alpha.test", f.custA.ID, "ops-bucket", "ops-root")), 403, apiv1.CodePermissionDenied)
	steal := bucketReq("alpha", "cdn.alpha.test", f.custA.ID, "beta-private", "beta-ro")
	scoped.do("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: svcA.ID, Spec: &steal}, nil).
		expectErr(t, 403, apiv1.CodePermissionDenied)
	// Even infrastructure scope cannot put Beta's key on Alpha's service,
	// or a customer's key on an unowned one.
	unbound(put(f.owner, steal), 422, apiv1.CodeFailedPrecondition)
	unbound(f.owner.do("POST", "/api/v1/services", bucketReq("img", "img.alpha.test", f.custA.ID, "ops-bucket", "ops-root"), nil),
		422, apiv1.CodeFailedPrecondition)
	unbound(f.owner.do("POST", "/api/v1/services", bucketReq("open", "cdn.open.test", "", "beta-private", "beta-ro"), nil),
		422, apiv1.CodeFailedPrecondition)
	var d apiv1.ServiceDraft
	f.decode(f.owner.do("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: svcA.ID, Spec: &steal}, nil),
		apiv1.SchemaServiceDraft, &d)
	unbound(f.owner.do("POST", "/api/v1/drafts/"+d.ID+"/rollout", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest},
		map[string]string{"If-Match": apiv1.ETag(d.Revision)}), 422, apiv1.CodeFailedPrecondition)

	// Own credentials are accepted: new service, rename/retime, shared key.
	if r := scoped.do("POST", "/api/v1/services", bucketReq("img", "img.alpha.test", f.custA.ID, "alpha-media", "alpha-ro"), nil); r.status != 201 {
		t.Fatalf("scoped own credential: %d %s", r.status, r.body)
	}
	keep := bucketReq("alpha-renamed", "cdn.alpha.test", f.custA.ID, "alpha-media", "shared-ro")
	keep.Origin.Endpoints[1].Name, keep.Origin.Endpoints[1].TimeoutSeconds = "bucket", 5
	if r := put(scoped, keep); r.status != 200 {
		t.Fatalf("scoped shared credential: %d %s", r.status, r.body)
	}
	// Dropping the credential endpoint is always allowed.
	plain := proxyReq("alpha", "cdn.alpha.test", "https://origin.cdn.alpha.test", f.custA.ID, nil)
	if r := put(scoped, plain); r.status != 200 {
		t.Fatalf("scoped drop credential: %d %s", r.status, r.body)
	}
	// Operator without customer: unbound operator credentials as before.
	if r := f.owner.do("POST", "/api/v1/services", bucketReq("open", "cdn.open.test", "", "ops-bucket", "ops-root"), nil); r.status != 201 {
		t.Fatalf("unowned operator credential: %d %s", r.status, r.body)
	}

	// Denials and refusals are audited.
	ctx := context.Background()
	evs, err := f.st.Events(ctx, store.EventQuery{Type: "access.denied", Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) < 4 {
		t.Fatalf("access.denied events: %d", len(evs))
	}
	evs, err = f.st.Events(ctx, store.EventQuery{Type: "service.credential_refused", Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 3 || !strings.Contains(string(evs[0].Data), `"credential_ref":"`) {
		t.Fatalf("service.credential_refused events: %d", len(evs))
	}
}

// TestScopedSuspension: a customer-scoped member may suspend its own
// customer but may not lift or reword a suspension; operators can.
func TestScopedSuspension(t *testing.T) {
	f := newSecFixture(t)
	scoped := f.scopedOperator()
	suspend := func(c *apiCall, on bool, why string) reply {
		var cur apiv1.Customer
		f.decode(f.owner.do("GET", "/api/v1/customers/"+f.custA.ID, nil, nil), apiv1.SchemaCustomer, &cur)
		return c.do("POST", "/api/v1/customers/"+f.custA.ID+"/suspension",
			apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension, Suspended: on, Reason: why},
			map[string]string{"If-Match": apiv1.ETag(cur.Revision)})
	}
	if r := suspend(f.owner, true, "unpaid invoice"); r.status != 200 {
		t.Fatalf("owner suspend: %d %s", r.status, r.body)
	}
	suspend(scoped, false, "").expectErr(t, 403, apiv1.CodePermissionDenied)
	suspend(scoped, true, "fixed").expectErr(t, 403, apiv1.CodePermissionDenied)
	// Beta stays out of reach entirely.
	scoped.do("POST", "/api/v1/customers/"+f.custB.ID+"/suspension",
		apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension, Suspended: true, Reason: "x"},
		map[string]string{"If-Match": apiv1.ETag(f.custB.Revision)}).expectErr(t, 404, apiv1.CodeNotFound)
	// A stale or future If-Match is refused before anything is decided.
	var cur apiv1.Customer
	f.decode(f.owner.do("GET", "/api/v1/customers/"+f.custA.ID, nil, nil), apiv1.SchemaCustomer, &cur)
	if !cur.Suspended {
		t.Fatal("suspension lifted by scoped member")
	}
	scoped.do("POST", "/api/v1/customers/"+f.custA.ID+"/suspension",
		apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension, Suspended: true, Reason: "unpaid invoice"},
		map[string]string{"If-Match": apiv1.ETag(cur.Revision + 1)}).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	if r := suspend(f.owner, false, ""); r.status != 200 {
		t.Fatalf("owner resume: %d %s", r.status, r.body)
	}
	// Suspending its own customer is allowed; lifting it again is not.
	if r := suspend(scoped, true, "maintenance"); r.status != 200 {
		t.Fatalf("scoped suspend: %d %s", r.status, r.body)
	}
	suspend(scoped, false, "").expectErr(t, 403, apiv1.CodePermissionDenied)
}

// TestInvitationNeedsActiveInviter: invitations stop working once their
// creator is disabled, removed or loses team.manage, so revoking a
// compromised owner also revokes what it handed out.
func TestInvitationNeedsActiveInviter(t *testing.T) {
	f := newSecFixture(t)
	second, secondSess := f.invite(f.owner, apiv1.TeamInvitationRequest{Email: "second@example.com", Role: apiv1.UserOwner})
	var pending apiv1.TeamInvitation
	f.decode(second.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "late@example.com", Role: apiv1.UserOperator}, nil), apiv1.SchemaTeamInvitation, &pending)
	lookup := func() reply {
		return f.anon.do("POST", "/api/v1/team/invitations/lookup", apiv1.TeamInvitationToken{Schema: apiv1.SchemaTeamInvitationToken, Token: pending.Token}, nil)
	}
	if r := lookup(); r.status != 200 {
		t.Fatalf("lookup while inviter active: %d %s", r.status, r.body)
	}
	// Disable the inviter.
	r := f.owner.do("GET", "/api/v1/users/"+secondSess.User.ID, nil, nil)
	if r.status != 200 {
		t.Fatalf("get user: %d %s", r.status, r.body)
	}
	if r := f.owner.do("PUT", "/api/v1/users/"+secondSess.User.ID, apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate, DisplayName: "Second",
		Role: apiv1.UserOwner, Status: apiv1.UserDisabled}, map[string]string{"If-Match": r.res.Header.Get("ETag")}); r.status != 200 {
		t.Fatalf("disable inviter: %d %s", r.status, r.body)
	}
	lookup().expectErr(t, 403, apiv1.CodePermissionDenied)
	f.anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
		Token: pending.Token, Password: "late horse battery"}, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	evs, err := f.st.Events(context.Background(), store.EventQuery{Type: "team.invitation_rejected", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs {
		found = found || strings.Contains(string(ev.Data), "inviter_inactive")
	}
	if !found {
		t.Fatal("rejection not audited with reason inviter_inactive")
	}
	// Invitations by active owners keep working.
	if _, sess := f.invite(f.owner, apiv1.TeamInvitationRequest{Email: "fresh@example.com", Role: apiv1.UserViewer}); sess.User.Role != apiv1.UserViewer {
		t.Fatalf("fresh invite: %+v", sess.User)
	}
}

// TestEventRedactsNodeInvitationTokens: node invitation tokens are
// redacted from audit data even under innocent keys and inside commands.
func TestEventRedactsNodeInvitationTokens(t *testing.T) {
	data := `{"hint":"run it","cmd":"meridian join --token mrdn1.c2VjcmV0.0123abcd","list":["mrdn1.x.y"]}`
	out, changed, err := store.Redact([]byte(data))
	if err != nil || !changed || strings.Contains(string(out), "mrdn1.") || !strings.Contains(string(out), "run it") {
		t.Fatalf("redact: %s %v %v", out, changed, err)
	}
}

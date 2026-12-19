package controller

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/enroll"
	"meridian/internal/httpapi"
)

// TestEnrollmentThroughControllerRoutes drives the operator API and the
// mutual-TLS node listener together: invitation, enrollment, pending list,
// fingerprint-confirmed approval with If-Match, certificate pickup, and
// revocation.
func TestEnrollmentThroughControllerRoutes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	health := httpapi.NewHealth(apiv1.RoleController)
	api := httptest.NewServer(Handler(health, a, func(mux *http.ServeMux) { en.Routes(mux, a) }))
	defer api.Close()

	nodeHealth := httpapi.NewHealth(apiv1.RoleController)
	nodes := &httpapi.Server{Label: "controller.nodes", Addr: "127.0.0.1:0", Handler: NodeHandler(nodeHealth, en), TLSConfig: en.ServerTLSConfig()}
	nctx, stop := context.WithCancel(ctx)
	ndone := make(chan error, 1)
	go func() { ndone <- nodes.Run(nctx) }()
	defer func() { stop(); <-ndone }()
	var addr net.Addr
	for addr == nil {
		time.Sleep(time.Millisecond)
		addr = nodes.BoundAddr()
	}

	anon := &apiCall{t: t, base: api.URL}
	anon.do("GET", "/api/v1/nodes", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	anon.do("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest}, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)

	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	if r.status != 201 {
		t.Fatalf("setup: %d %s", r.status, r.body)
	}
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	// Invitation: CSRF required, token shown once.
	noCSRF := &apiCall{t: t, base: api.URL, cookie: owner.cookie}
	noCSRF.do("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest}, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	r = owner.do("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: "sfo", ExpiresIn: 600}, nil)
	var inv apiv1.Invitation
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaInvitation, &inv) != nil || inv.Token == "" {
		t.Fatalf("invitation: %d %s", r.status, r.body)
	}
	r = owner.do("GET", "/api/v1/invitations", nil, nil)
	if r.status != 200 || strings.Contains(r.body, inv.Token) || !strings.Contains(r.body, inv.ID) {
		t.Fatalf("invitation list leaks token or misses invitation: %s", r.body)
	}

	// The agent enrolls through the node listener.
	c := enroll.NewClient(filepath.Join(dir, "node", enroll.IdentityDir), "https://"+addr.String(), nil)
	e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: "sfo-edge-01", Platform: apiv1.Platform{OS: "windows", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleEdge}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}

	var pageNodes apiv1.Page[apiv1.NodeIdentity]
	r = owner.do("GET", "/api/v1/nodes?membership=pending", nil, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &pageNodes) != nil || len(pageNodes.Items) != 1 || pageNodes.Items[0].ID != e.NodeID {
		t.Fatalf("pending nodes: %d %s", r.status, r.body)
	}
	r = owner.do("GET", "/api/v1/nodes?membership=approved", nil, nil)
	if json.Unmarshal([]byte(r.body), &pageNodes) != nil || len(pageNodes.Items) != 0 {
		t.Fatalf("approved nodes before approval: %s", r.body)
	}
	owner.do("GET", "/api/v1/nodes?membership=bogus", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)

	r = owner.do("GET", "/api/v1/nodes/"+e.NodeID, nil, nil)
	etag := r.res.Header.Get("ETag")
	if r.status != 200 || etag != apiv1.ETag(1) {
		t.Fatalf("node: %d %s etag %q", r.status, r.body, etag)
	}

	// Approval needs If-Match and the right fingerprint.
	approve := apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: e.Fingerprint}
	owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/approve", approve, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/approve", approve, map[string]string{"If-Match": apiv1.ETag(7)}).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	bad := approve
	bad.Fingerprint = "sha256:" + strings.Repeat("0", 64)
	owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/approve", bad, map[string]string{"If-Match": etag}).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	r = owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/approve", approve, map[string]string{"If-Match": etag})
	var n apiv1.NodeIdentity
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaNode, &n) != nil || n.Membership != apiv1.MembershipApproved || n.Delivery != apiv1.DeliveryHeld {
		t.Fatalf("approve: %d %s", r.status, r.body)
	}

	// The node collects its certificate and is accepted by RequireNode.
	if _, err := c.Refresh(ctx); err != nil || c.Certificate() == nil {
		t.Fatalf("certificate: %v", err)
	}
	if _, err := en.AuthenticateNode(ctx, c.Certificate()); err != nil {
		t.Fatal(err)
	}

	// Revoke.
	r = owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/revoke", nil, map[string]string{"If-Match": r.res.Header.Get("ETag")})
	if r.status != 200 || !strings.Contains(r.body, `"membership":"revoked"`) {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	if _, err := en.AuthenticateNode(ctx, c.Certificate()); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("revoked node authenticated: %v", err)
	}

	// Used invitations cannot be revoked; the audit log records the story.
	owner.do("DELETE", "/api/v1/invitations/"+inv.ID, nil, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	r = owner.do("GET", "/api/v1/events?limit=1000", nil, nil)
	for _, typ := range []string{"invitation.created", "node.enrolled", "invitation.used", "node.approved", "node.certificate_issued", "node.revoked"} {
		if !strings.Contains(r.body, `"type":"`+typ+`"`) {
			t.Errorf("audit log missing %s", typ)
		}
	}
	if strings.Contains(r.body, strings.Split(inv.Token, ".")[1]) {
		t.Fatal("audit log contains the invitation secret")
	}
}

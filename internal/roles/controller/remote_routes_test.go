package controller

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/config"
	"meridian/internal/enroll"
	"meridian/internal/enroll/remote"
	"meridian/internal/httpapi"
)

// TestRemoteEnrollmentThroughControllerRoutes drives Meridian-initiated
// enrollment of a preinstalled agent through the operator API: configured
// targets only, CSRF, If-Match, callback, fingerprint-confirmed approval.
func TestRemoteEnrollmentThroughControllerRoutes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	nodeHealth := httpapi.NewHealth(apiv1.RoleController)
	nodes := &httpapi.Server{Label: "controller.nodes", Addr: "127.0.0.1:0", Handler: NodeHandler(nodeHealth, en), TLSConfig: en.ServerTLSConfig()}
	nctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() { _ = nodes.Run(nctx) }()
	for nodes.BoundAddr() == nil {
		time.Sleep(time.Millisecond)
	}
	ca, _ := en.CA()

	// A preinstalled agent waiting for a push from this cluster.
	ec := enroll.NewClient(filepath.Join(dir, "node", enroll.IdentityDir), "https://"+nodes.BoundAddr().String(), nil)
	acc := &remote.Acceptor{Client: ec, Listen: "127.0.0.1:0", CAPin: ca.Pin(), Info: func() (enroll.EnrollInfo, error) {
		return enroll.EnrollInfo{Hostname: "edge-pre-1", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{apiv1.RoleEdge}, Version: "test"}, nil
	}}
	go func() { _ = acc.Run(nctx) }()
	var accAddr net.Addr
	for accAddr == nil {
		time.Sleep(time.Millisecond)
		accAddr = acc.BoundAddr()
	}
	fp, err := ec.EnsureKey()
	if err != nil {
		t.Fatal(err)
	}
	rem := remote.New(auth.Static(st), en, &config.RemoteEnroll{Targets: []config.RemoteTarget{
		{Name: "edge-pre-1", Transport: apiv1.RemoteAgent, Address: accAddr.String(), HostKey: fp},
	}}, remote.Options{Poll: 20 * time.Millisecond})
	go func() { _ = rem.Run(nctx) }()

	health := httpapi.NewHealth(apiv1.RoleController)
	api := httptest.NewServer(Handler(health, a, func(mux *http.ServeMux) { en.Routes(mux, a); rem.Routes(mux, a) }))
	defer api.Close()

	anon := &apiCall{t: t, base: api.URL}
	anon.do("GET", "/api/v1/remote-targets", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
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

	var targets apiv1.Page[apiv1.RemoteTarget]
	r = owner.do("GET", "/api/v1/remote-targets", nil, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &targets) != nil || len(targets.Items) != 1 || targets.Items[0].HostKey != fp {
		t.Fatalf("targets: %d %s", r.status, r.body)
	}

	req := apiv1.RemoteEnrollmentRequest{Schema: apiv1.SchemaRemoteEnrollmentRequest, Target: "edge-pre-1", Name: "Edge pre 1"}
	(&apiCall{t: t, base: api.URL, cookie: owner.cookie}).do("POST", "/api/v1/remote-enrollments", req, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	owner.do("POST", "/api/v1/remote-enrollments", apiv1.RemoteEnrollmentRequest{Schema: apiv1.SchemaRemoteEnrollmentRequest, Target: "10.0.0.1"}, nil).
		expectErr(t, 404, apiv1.CodeNotFound)
	r = owner.do("POST", "/api/v1/remote-enrollments", req, nil)
	var e apiv1.RemoteEnrollment
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaRemoteEnrollment, &e) != nil || r.res.Header.Get("ETag") == "" {
		t.Fatalf("create: %d %s", r.status, r.body)
	}

	deadline := time.Now().Add(15 * time.Second)
	for e.State != apiv1.RemoteAwaitingApproval {
		if time.Now().After(deadline) {
			t.Fatalf("not enrolled: %+v", e)
		}
		time.Sleep(20 * time.Millisecond)
		r = owner.do("GET", "/api/v1/remote-enrollments/"+e.ID, nil, nil)
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaRemoteEnrollment, &e) != nil {
			t.Fatalf("get: %d %s", r.status, r.body)
		}
	}
	if e.Fingerprint != fp {
		t.Fatalf("fingerprint %s, pinned %s", e.Fingerprint, fp)
	}
	owner.do("POST", "/api/v1/remote-enrollments/"+e.ID+"/cancel", nil, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("POST", "/api/v1/remote-enrollments/"+e.ID+"/cancel", nil, map[string]string{"If-Match": apiv1.ETag(e.Revision)}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)

	// Callback approval: the operator confirms the fingerprint.
	n, err := en.GetNode(ctx, e.NodeID)
	if err != nil || n.Membership != apiv1.MembershipPending {
		t.Fatalf("node: %+v %v", n, err)
	}
	r = owner.do("POST", "/api/v1/nodes/"+n.ID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: e.Fingerprint},
		map[string]string{"If-Match": apiv1.ETag(n.Revision)})
	if r.status != 200 {
		t.Fatalf("approve: %d %s", r.status, r.body)
	}
	var list apiv1.Page[apiv1.RemoteEnrollment]
	r = owner.do("GET", "/api/v1/remote-enrollments", nil, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &list) != nil || len(list.Items) != 1 || list.Items[0].State != apiv1.RemoteApproved {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
}

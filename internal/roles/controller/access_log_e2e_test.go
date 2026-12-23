package controller

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/enroll"
	"eridian/internal/publish"
	"eridian/internal/store"
	"eridian/internal/tenancy"
)

// TestAccessLogsOverControllerDialedLink (contract v47, section 12): an edge
// the controller can only reach by dialing it writes the access log of a
// customer's service; it is listed, downloaded and tailed through the API.
// A customer's operator reads the logs of its own services only, also after
// a service changed hands; viewers and default credentials read none; reads
// are audited; offline and unknown servers are named as such.
func TestAccessLogsOverControllerDialedLink(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("enrolls a linux node")
	}
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	pin, err := en.CAPin()
	if err != nil {
		t.Fatal(err)
	}
	ten := tenancy.New(auth.Static(st), tenancy.Options{})
	rc := startReachControllerWith(t, a, st, en, func(rc *reachController, mux *http.ServeMux) {
		rc.pub.LogRoutes(mux, a, rc.ctl)
		ten.Routes(mux, a)
	})
	defer func() { rc.close() }()
	anon := &apiCall{t: t, base: rc.api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: rc.api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	decode := func(r reply, schema string, v any) {
		t.Helper()
		if r.status/100 != 2 || apiv1.Decode([]byte(r.body), schema, v) != nil {
			t.Fatalf("%s: %d %s", schema, r.status, r.body)
		}
	}

	// ---- one edge the controller dials ----
	listen := freeTCP(t)
	ndir := filepath.Join(dir, "node")
	if err := os.MkdirAll(ndir, 0o700); err != nil {
		t.Fatal(err)
	}
	var edge *publish.Edge
	node := startReachNodeWith(t, ndir, listen, pin, "", func(n *reachNode) []func(context.Context) error {
		loop := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
		proxy := &publish.Proxy{Dir: filepath.Join(ndir, "cache"), Snapshots: n.ag, Allow: loop}
		edge = &publish.Edge{Snapshots: n.ag, Proxy: proxy, LastContact: func() time.Time { return n.ag.Status().LastContact },
			Logs: publish.NewAccessLogs(filepath.Join(ndir, "logs"), n.ag, nil)}
		n.ag.EdgeReport, n.ag.EdgeLogs = edge.Report, edge.Logs
		return []func(context.Context) error{edge.Logs.Run, proxy.Run}
	})
	defer func() { node.close() }()
	edgeSrv := httptest.NewServer(edge.Handler(apiv1.ListenerHTTP))
	defer edgeSrv.Close()
	r = owner.do("POST", "/api/v1/reach/enrollments", apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: listen, Name: "edge-private"}, nil)
	var re apiv1.ReachEnrollment
	decode(r, apiv1.SchemaReachEnrollment, &re)
	until(t, "enrolled", 15*time.Second, func() bool {
		r := owner.do("GET", "/api/v1/reach/enrollments/"+re.ID, nil, nil)
		return r.status == 200 && json.Unmarshal([]byte(r.body), &re) == nil && re.State == apiv1.ReachEnrollEnrolled
	})
	nodeID := re.NodeID
	until(t, "node saved its enrollment", 10*time.Second, func() bool { _, ok := node.c.State(); return ok })
	ni, _ := en.GetNode(ctx, nodeID)
	if r := owner.do("POST", "/api/v1/nodes/"+nodeID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: ni.Fingerprint},
		map[string]string{"If-Match": apiv1.ETag(ni.Revision)}); r.status != 200 {
		t.Fatalf("approve: %d %s", r.status, r.body)
	}
	ni, _ = en.GetNode(ctx, nodeID)
	if r := owner.do("POST", "/api/v1/nodes/"+nodeID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive},
		map[string]string{"If-Match": apiv1.ETag(ni.Revision)}); r.status != 200 {
		t.Fatalf("delivery: %d %s", r.status, r.body)
	}
	until(t, "edge reports access logs", 15*time.Second, func() bool { return rc.ctl.EdgeLogReady(nodeID) == nil })

	// ---- customers, their operators and a service ----
	customer := func(name string) (c apiv1.Customer) {
		decode(owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: name, Email: "ops@" + name + ".test",
			Domains: []string{name + ".test"}}, nil), apiv1.SchemaCustomer, &c)
		return c
	}
	user := func(email string, role apiv1.UserRole, customers ...string) *apiCall {
		t.Helper()
		req := apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest, Email: email, DisplayName: "U", Role: role}
		if len(customers) > 0 {
			req.Scope, req.CustomerIDs = apiv1.ScopeCustomers, customers
		}
		var inv apiv1.TeamInvitation
		decode(owner.do("POST", "/api/v1/team/invitations", req, nil), apiv1.SchemaTeamInvitation, &inv)
		r := anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept, Token: inv.Token,
			Password: "another horse battery"}, nil)
		if r.status != 201 {
			t.Fatalf("accept: %d %s", r.status, r.body)
		}
		return &apiCall{t: t, base: rc.api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	}
	alpha, beta := customer("alpha"), customer("beta")
	opA, opB := user("a@alpha.test", apiv1.UserOperator, alpha.ID), user("b@beta.test", apiv1.UserOperator, beta.ID)
	viewer := user("v@example.com", apiv1.UserViewer)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	defer up.Close()
	req := proxyReq("logged", "cdn.alpha.test", up.URL, alpha.ID, nil)
	req.PathPrefix = "/"
	req.Targets = apiv1.ServiceTargets{NodeIDs: []string{nodeID}}
	req.AccessLog = &apiv1.AccessLog{Enabled: true}
	// The test's origin is on 127.0.0.1, which the controller refuses by
	// address, and customers own only their domains.
	req.Origin.Endpoints[0].URL = strings.Replace(up.URL, "127.0.0.1", "localhost", 1)
	var svc apiv1.Service
	decode(owner.do("POST", "/api/v1/services", req, nil), apiv1.SchemaService, &svc)
	if l := svc.AccessLog; l == nil || l.ClientIP != apiv1.LogClientIPTruncated || l.RetentionDays != 7 {
		t.Fatalf("stored: %+v", svc.AccessLog)
	}
	visit := func(path string) int {
		rq, _ := http.NewRequest("GET", edgeSrv.URL+path, nil)
		rq.Host = "cdn.alpha.test"
		res, err := http.DefaultClient.Do(rq)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode
	}
	until(t, "service served", 15*time.Second, func() bool { return visit("/of-alpha?token=SECRET") == 200 })

	logs := "/api/v1/services/" + svc.ID + "/access-log"
	list := func(c *apiCall, q string) (l apiv1.AccessLogList) {
		t.Helper()
		decode(c.do("GET", logs+q, nil, nil), apiv1.SchemaAccessLogList, &l)
		return l
	}
	tail := func(c *apiCall) reply { return c.do("GET", logs+"/content?tail=1000&node_id="+nodeID, nil, nil) }
	until(t, "a line written", 10*time.Second, func() bool {
		l := list(owner, "")
		return len(l.Nodes) == 1 && l.Nodes[0].State == apiv1.AccessLogNodeOK && l.Nodes[0].Log.Total == 1
	})
	l := list(opA, "")
	if !l.Enabled || l.Nodes[0].NodeID != nodeID || l.Nodes[0].Log.Total != 1 || !l.Nodes[0].Log.Files[0].Current || l.Nodes[0].Log.OldestAt == nil {
		t.Fatalf("list: %+v", l)
	}
	r = opA.do("GET", logs+"/content?file=current.jsonl&node_id="+nodeID, nil, nil)
	h := r.res.Header
	if r.status != 200 || !strings.Contains(r.body, `"path":"/of-alpha"`) || strings.Contains(r.body, "SECRET") || h.Get("Content-Type") != "application/x-ndjson" ||
		h.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") || h.Get(apiv1.HeaderAccessLogNode) != nodeID ||
		r.res.ContentLength != int64(len(r.body)) {
		t.Fatalf("download: %d %v %s", r.status, h, r.body)
	}
	if r = tail(opA); r.status != 200 || !strings.HasSuffix(r.body, "}\n") {
		t.Fatalf("tail: %d %s", r.status, r.body)
	}

	// ---- who may not ----
	for _, p := range []string{"", "/content?tail=1&node_id=" + nodeID} {
		opB.do("GET", logs+p, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
		viewer.do("GET", logs+p, nil, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
		anon.do("GET", logs+p, nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	}
	bearer := func(perms ...string) reply {
		t.Helper()
		var s apiv1.APICredentialSecret
		r := owner.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
			Name: "c " + strings.Join(perms, " "), Permissions: perms, Password: "correct horse battery"}, nil)
		if r.status != 201 || json.Unmarshal([]byte(r.body), &s) != nil {
			t.Fatalf("credential: %d %s", r.status, r.body)
		}
		return anon.do("GET", logs, nil, map[string]string{"Authorization": "Bearer " + s.Token})
	}
	bearer().expectErr(t, 403, apiv1.CodePermissionDenied)
	bearer("service.read", "service.edit").expectErr(t, 403, apiv1.CodePermissionDenied)
	if r := bearer("service_log.read"); r.status != 200 {
		t.Errorf("granted credential: %d %s", r.status, r.body)
	}

	// ---- wrong requests ----
	for q, want := range map[string]int{"file=../../x&node_id=" + nodeID: 400, "file=%2Fetc%2Fpasswd&node_id=" + nodeID: 400, "file=service.json&node_id=" + nodeID: 400,
		"file=20200101T000000Z.jsonl.gz&node_id=" + nodeID: 404, "tail=0&node_id=" + nodeID: 400, "tail=1001&node_id=" + nodeID: 400, "tail=&node_id=" + nodeID: 400,
		"node_id=" + nodeID: 400, "tail=1&file=current.jsonl&node_id=" + nodeID: 400, "tail=1": 400, "tail=1&node_id=x": 400,
		"tail=1&node_id=" + apiv1.NewID(apiv1.PrefixNode): 404} {
		if r := opA.do("GET", logs+"/content?"+q, nil, nil); r.status != want {
			t.Errorf("%s: %d %s", q, r.status, r.body)
		}
	}

	// ---- the service changes hands ----
	req.CustomerID, req.Domains = beta.ID, []string{"cdn.beta.test"}
	if r = owner.do("PUT", "/api/v1/services/"+svc.ID, req, map[string]string{"If-Match": apiv1.ETag(svc.Revision)}); r.status != 200 {
		t.Fatalf("move: %d %s", r.status, r.body)
	}
	opA.do("GET", logs, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	tail(opA).expectErr(t, 404, apiv1.CodeNotFound)
	if r = tail(opB); r.status != 200 || r.body != "" {
		t.Errorf("the new owner reads the old one's visitors: %d %s", r.status, r.body)
	}
	until(t, "a line for the new owner", 15*time.Second, func() bool {
		rq, _ := http.NewRequest("GET", edgeSrv.URL+"/of-beta", nil)
		rq.Host = "cdn.beta.test"
		if res, err := http.DefaultClient.Do(rq); err == nil {
			res.Body.Close()
		}
		return strings.Contains(tail(opB).body, "/of-beta")
	})
	if b := tail(opB).body; strings.Contains(b, "of-alpha") {
		t.Errorf("the new owner reads the old one's visitors: %s", b)
	}
	for _, f := range list(opB, "").Nodes[0].Log.Files {
		if strings.Contains(f.Name, alpha.ID) {
			t.Errorf("the new owner sees %s", f.Name)
		}
	}
	if b := tail(owner).body; !strings.Contains(b, "of-alpha") || !strings.Contains(b, "of-beta") {
		t.Errorf("the operator misses lines: %s", b)
	}

	// The rotated file of the first owner: listed and sent, and that
	// owner's again when the service comes back.
	files := func(c *apiCall) []apiv1.AccessLogFile { return list(c, "").Nodes[0].Log.Files }
	i := slices.IndexFunc(files(owner), func(f apiv1.AccessLogFile) bool { return strings.Contains(f.Name, alpha.ID) })
	if i < 0 {
		t.Fatalf("no file of the first owner: %+v", files(owner))
	}
	until(t, "the file compressed and sent", 15*time.Second, func() bool {
		fs := files(owner)
		name := fs[slices.IndexFunc(fs, func(f apiv1.AccessLogFile) bool { return strings.Contains(f.Name, alpha.ID) })].Name
		if strings.HasSuffix(name, ".jsonl") {
			return false
		}
		opB.do("GET", logs+"/content?file="+name+"&node_id="+nodeID, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
		r := owner.do("GET", logs+"/content?file="+name+"&node_id="+nodeID, nil, nil)
		zr, err := gzip.NewReader(strings.NewReader(r.body))
		if r.status != 200 || err != nil {
			t.Fatalf("%s: %d %v", name, r.status, err)
		}
		b, err := io.ReadAll(zr)
		return err == nil && bytes.Contains(b, []byte("/of-alpha")) && r.res.Header.Get("Content-Type") == "application/gzip"
	})
	req.CustomerID, req.Domains = alpha.ID, []string{"cdn.alpha.test"}
	if r = owner.do("PUT", "/api/v1/services/"+svc.ID, req, map[string]string{"If-Match": apiv1.ETag(svc.Revision + 1)}); r.status != 200 {
		t.Fatalf("move back: %d %s", r.status, r.body)
	}
	if b := tail(opA).body; !strings.Contains(b, "of-alpha") || strings.Contains(b, "of-beta") {
		t.Errorf("after the move back: %s", b)
	}

	// ---- audit ----
	evs, err := st.Events(ctx, store.EventQuery{Type: "service.access_log_read", Limit: 1000})
	if err != nil || len(evs) < 3 {
		t.Fatalf("%d events, %v", len(evs), err)
	}
	if e := evs[0]; e.Subject.ID != svc.ID || !bytes.Contains(e.Data, []byte(`"file":"current.jsonl"`)) || !bytes.Contains(e.Data, []byte(nodeID)) || e.Actor.Kind != apiv1.ActorUser {
		t.Errorf("event %+v %s", e, e.Data)
	}

	// ---- offline ----
	node.close()
	until(t, "listed as offline", 20*time.Second, func() bool {
		l := list(opA, "")
		return slices.ContainsFunc(l.Nodes, func(n apiv1.AccessLogNode) bool {
			return n.NodeID == nodeID && n.State == apiv1.AccessLogNodeOffline && n.Log == nil && n.Message != ""
		})
	})
	tail(opA).expectErr(t, 503, apiv1.CodeUnavailable)
}

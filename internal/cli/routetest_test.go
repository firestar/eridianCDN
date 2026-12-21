package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestRouteTestEndToEnd (card 17) runs a controller, an agent+edge node
// and a lookup-only node as `eridian run` processes, publishes a share
// through the API, assigns the lookup to a zone and runs a route test:
// the controller reaches the lookup at the listener address it reported,
// gets the signed trace (selected edge, reasons), follows the 307 to the
// edge's own listener and reports the bytes the edge served.
func TestRouteTestEndToEnd(t *testing.T) {
	apiAddr, nodeAddr, peerAddr, edgeAddr, lookupAddr := freePort(t), freePort(t), freePort(t), freePort(t), freePort(t)
	dir := t.TempDir()
	shareDir := filepath.Join(dir, "share")
	os.MkdirAll(filepath.Join(shareDir, "site"), 0o755)
	page := []byte("<h1>hello from the edge</h1>")
	os.WriteFile(filepath.Join(shareDir, "site", "index.html"), page, 0o644)
	old := time.Now().Add(-time.Minute)
	os.Chtimes(filepath.Join(shareDir, "site", "index.html"), old, old)

	write := func(name, body string) string {
		p := filepath.Join(dir, name+".json")
		os.WriteFile(p, []byte(body), 0o600)
		return p
	}
	ctlCfg := write("ctl", fmt.Sprintf(`{"schema":"eridian.config/v1","roles":["controller"],"data_dir":%q,
		"shutdown_timeout":"5s","controller":{"listen":%q,"node_listen":%q}}`, filepath.Join(dir, "controller"), apiAddr, nodeAddr))
	edgeCfg := write("edge", fmt.Sprintf(`{"schema":"eridian.config/v1","roles":["agent","edge"],"data_dir":%q,
		"shutdown_timeout":"5s","controller_url":"https://%s","agent":{"listen":%q,"scan_interval":"10s"},"edge":{"listen":%q}}`,
		filepath.Join(dir, "edge"), nodeAddr, peerAddr, edgeAddr))
	lookupCfg := write("lookup", fmt.Sprintf(`{"schema":"eridian.config/v1","roles":["lookup"],"data_dir":%q,
		"shutdown_timeout":"5s","controller_url":"https://%s","lookup":{"listen":%q}}`, filepath.Join(dir, "lookup"), nodeAddr, lookupAddr))

	type proc struct {
		stop func() int
		log  *syncBuffer
	}
	start := func(cfg string) proc {
		var out, errb syncBuffer
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() { done <- (&App{Stdout: &out, Stderr: &errb}).Run(ctx, []string{"run", "--config", cfg}) }()
		return proc{stop: func() int { cancel(); return <-done }, log: &errb}
	}
	ctl := start(ctlCfg)
	var procs []proc
	defer func() {
		for _, p := range procs {
			p.stop()
		}
		ctl.stop()
		if t.Failed() {
			t.Logf("controller log:\n%s", ctl.log.String())
			for i, p := range procs {
				t.Logf("node %d log:\n%s", i, p.log.String())
			}
		}
	}()
	var h apiv1.Health
	waitJSON(t, "http://"+apiAddr+"/healthz", http.StatusOK, &h)

	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}
	var csrf string
	call := func(method, path string, body any, hdr map[string]string) (int, []byte, http.Header) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, "http://"+apiAddr+path, rd)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if csrf != "" {
			req.Header.Set(apiv1.CSRFHeader, csrf)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b, res.Header
	}
	must := func(want int, method, path string, body, out any, hdr map[string]string) http.Header {
		t.Helper()
		code, b, h := call(method, path, body, hdr)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, b)
		}
		if out != nil {
			if err := json.Unmarshal(b, out); err != nil {
				t.Fatal(err)
			}
		}
		return h
	}
	var tok []byte
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if tok, _ = os.ReadFile(filepath.Join(dir, "controller", "controller", "bootstrap-token")); len(tok) > 0 || time.Now().After(deadline) {
			break
		}
	}
	var sess apiv1.Session
	must(201, "POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(tok)),
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, &sess, nil)
	csrf = sess.CSRFToken

	var site apiv1.Site
	must(201, "POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "SFO"}, &site, nil)
	enroll := func(cfg, host string) string {
		t.Helper()
		var inv apiv1.Invitation
		must(201, "POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: host}, &inv, nil)
		code, out, errOut := run(t, "enroll", "--config", cfg, "--token", inv.Token, "--hostname", host)
		if code != ExitOK {
			t.Fatalf("enroll %s: %d %s %s", host, code, out, errOut)
		}
		id := regexp.MustCompile(`node_[0-9a-z]{26}`).FindString(out)
		fp := regexp.MustCompile(`sha256:[0-9a-f]{64}`).FindString(out)
		hdr := must(200, "GET", "/api/v1/nodes/"+id, nil, nil, nil)
		hdr = must(200, "POST", "/api/v1/nodes/"+id+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: fp}, nil,
			map[string]string{"If-Match": hdr.Get("ETag")})
		must(200, "POST", "/api/v1/nodes/"+id+"/assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, SiteID: site.ID, GroupIDs: []string{}},
			nil, map[string]string{"If-Match": hdr.Get("ETag")})
		return id
	}
	edgeID, lookupID := enroll(edgeCfg, "sfo-edge-01"), enroll(lookupCfg, "sfo-lookup-01")
	procs = append(procs, start(edgeCfg), start(lookupCfg))

	var sh apiv1.Share
	must(201, "POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web"}, &sh, nil)
	must(201, "PUT", "/api/v1/shares/"+sh.ID+"/members/"+edgeID, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: apiv1.ShareReadWrite, Path: shareDir}, nil, nil)
	var sv apiv1.Service
	must(201, "POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "web", Domains: []string{"www.example.test"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: sh.ID},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{site.ID}}, IndexDocument: "index.html"}, &sv, nil)
	var z apiv1.ZoneRoute
	must(201, "POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: site.ID,
		Hostname: "sfo.cdn.example.test", EdgeDomain: "cdn.example.test", LookupNodeIDs: []string{lookupID}}, &z, nil)

	test := func(path string) apiv1.RouteTest {
		t.Helper()
		var rt apiv1.RouteTest
		must(200, "POST", "/api/v1/zones/"+z.ID+"/test", apiv1.RouteTestRequest{Schema: apiv1.SchemaRouteTestRequest, Path: path}, &rt, nil)
		return rt
	}
	// The edge is still held: the lookup answers without a redirect and
	// says why.
	var rt apiv1.RouteTest
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		rt = test("/site/index.html")
		if rt.Trace != nil && len(rt.Trace.Candidates) == 1 && rt.Trace.Candidates[0].Reason == apiv1.RejectHeld {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("held edge never reported: %+v %+v", rt, rt.Trace)
		}
	}
	if rt.Outcome != apiv1.RouteTestRejected || rt.Lookup.Status != 503 || rt.Lookup.NodeID != lookupID || rt.Lookup.Address != lookupAddr || rt.Edge != nil {
		t.Fatalf("held: %+v", rt)
	}
	// Release delivery: the route test follows the redirect to the edge.
	hdr := must(200, "GET", "/api/v1/nodes/"+edgeID, nil, nil, nil)
	must(200, "POST", "/api/v1/nodes/"+edgeID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive},
		nil, map[string]string{"If-Match": hdr.Get("ETag")})
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if rt = test("/site/index.html?v=1"); rt.Outcome == apiv1.RouteTestServed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never served: %+v trace %+v edge %+v", rt, rt.Trace, rt.Edge)
		}
	}
	sum := sha256.Sum256(page)
	if rt.Lookup.Status != 307 || rt.Lookup.Headers["Location"] != "http://sfo-edge-01.cdn.example.test/site/index.html?v=1" ||
		rt.Trace == nil || rt.Trace.SelectedNodeID != edgeID || rt.Trace.Key != "site/index.html" {
		t.Fatalf("lookup hop: %+v trace %+v", rt.Lookup, rt.Trace)
	}
	if e := rt.Edge; e == nil || e.NodeID != edgeID || e.Address != edgeAddr || e.Status != 200 || e.BodyBytes != int64(len(page)) ||
		e.SHA256 != "sha256:"+hex.EncodeToString(sum[:]) || e.Preview != string(page) {
		t.Fatalf("edge hop: %+v", rt.Edge)
	}
	// HEAD and a missing file.
	var head apiv1.RouteTest
	must(200, "POST", "/api/v1/zones/"+z.ID+"/test", apiv1.RouteTestRequest{Schema: apiv1.SchemaRouteTestRequest, Path: "/site/", Method: "HEAD"}, &head, nil)
	if head.Outcome != apiv1.RouteTestServed || head.Edge.Status != 200 || head.Edge.BodyBytes != 0 {
		t.Fatalf("HEAD directory: %+v edge %+v", head, head.Edge)
	}
	if rt = test("/nope.txt"); rt.Outcome != apiv1.RouteTestRejected || rt.Lookup.Status != 404 || rt.Trace.Candidates[0].Reason != apiv1.RejectFileNotHeld {
		t.Fatalf("missing: %+v %+v", rt, rt.Trace)
	}
	// Nothing about edges leaks to an untraced client.
	req, _ := http.NewRequest("GET", "http://"+lookupAddr+"/site/index.html", nil)
	req.Host = "sfo.cdn.example.test"
	req.Header.Set(apiv1.TraceHeader, "mrt1.forged.sig")
	res, err := (&http.Transport{}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 307 || bytes.Contains(b, []byte(apiv1.SchemaRouteTrace)) {
		t.Fatalf("forged trace: %d %s", res.StatusCode, b)
	}

	// Card 29: failure simulations apply to the traced request only.
	simulate := func(path string, sim *apiv1.RouteSimulation, traceOnly bool) apiv1.RouteTest {
		t.Helper()
		var rt apiv1.RouteTest
		must(200, "POST", "/api/v1/zones/"+z.ID+"/test", apiv1.RouteTestRequest{Schema: apiv1.SchemaRouteTestRequest, Path: path,
			Simulate: sim, TraceOnly: traceOnly}, &rt, nil)
		return rt
	}
	rt = simulate("/site/index.html", &apiv1.RouteSimulation{Scenario: apiv1.SimEdgeOffline}, false)
	if rt.Outcome != apiv1.RouteTestRejected || rt.Lookup.Status != 503 || rt.BaselineNodeID != edgeID || rt.Simulation == nil ||
		len(rt.Simulation.NodeIDs) != 1 || rt.Simulation.NodeIDs[0] != edgeID || rt.Trace == nil || !rt.Trace.Simulated ||
		!rt.Trace.Candidates[0].Simulated || rt.Trace.Candidates[0].Reason != apiv1.RejectHealthExpired || rt.Edge != nil {
		t.Fatalf("simulated offline: %+v trace %+v", rt, rt.Trace)
	}
	if rt = simulate("/site/index.html", &apiv1.RouteSimulation{Scenario: apiv1.SimEdgeStale}, false); rt.Lookup.Status != 503 ||
		rt.Trace.Candidates[0].Reason != apiv1.RejectIndexExpired {
		t.Fatalf("simulated stale: %+v trace %+v", rt, rt.Trace)
	}
	// One lookup only: losing it leaves clients without an answer.
	if rt = simulate("/site/index.html", &apiv1.RouteSimulation{Scenario: apiv1.SimLookupOffline}, false); rt.Outcome != apiv1.RouteTestLookupUnreachable ||
		len(rt.SkippedLookups) != 1 || rt.SkippedLookups[0] != lookupID {
		t.Fatalf("simulated lookup down: %+v", rt)
	}
	// Card PG2: combined failure sets in one signed simulation.
	combined := func(s apiv1.RouteSimulation) apiv1.RouteTest {
		s.Scenario = apiv1.SimCombined
		return simulate("/site/index.html", &s, true)
	}
	if rt = combined(apiv1.RouteSimulation{DownSiteIDs: []string{site.ID}}); rt.Outcome != apiv1.RouteTestRejected || rt.Lookup.Status != 503 ||
		rt.Trace == nil || !rt.Trace.Simulated || rt.Trace.SimVersion != apiv1.RouteSimVersion || !rt.Trace.Candidates[0].Simulated ||
		rt.Simulation == nil || len(rt.Simulation.DownSiteIDs) != 1 {
		t.Fatalf("combined site down: %+v trace %+v", rt, rt.Trace)
	}
	// A site the zone does not consult changes nothing.
	if rt = combined(apiv1.RouteSimulation{DownSiteIDs: []string{apiv1.NewID(apiv1.PrefixSite)}}); rt.Outcome != apiv1.RouteTestServed ||
		rt.Trace.SelectedNodeID != edgeID || rt.Trace.SimVersion != apiv1.RouteSimVersion {
		t.Fatalf("combined other site: %+v trace %+v", rt, rt.Trace)
	}
	if rt = combined(apiv1.RouteSimulation{OfflineEdgeIDs: []string{edgeID}, StaleEdgeIDs: []string{edgeID}}); rt.Lookup.Status != 503 {
		t.Fatalf("combined offline+stale: %+v", rt)
	}
	if rt = combined(apiv1.RouteSimulation{OfflineLookupIDs: []string{lookupID}, DownSiteIDs: []string{site.ID}}); rt.Outcome != apiv1.RouteTestLookupUnreachable ||
		len(rt.SkippedLookups) != 1 || rt.BaselineNodeID != lookupID {
		t.Fatalf("combined lookup down: %+v", rt)
	}
	must(400, "POST", "/api/v1/zones/"+z.ID+"/test", apiv1.RouteTestRequest{Schema: apiv1.SchemaRouteTestRequest, Path: "/site/index.html",
		Simulate: &apiv1.RouteSimulation{Scenario: apiv1.SimCombined, OfflineLookupIDs: []string{edgeID}}}, nil, nil)
	// Trace only: no edge hop.
	if rt = simulate("/site/index.html", nil, true); rt.Outcome != apiv1.RouteTestServed || rt.Edge != nil || rt.Trace.SelectedNodeID != edgeID {
		t.Fatalf("trace only: %+v", rt)
	}
	// Production is untouched: an untraced client still gets the edge.
	req, _ = http.NewRequest("GET", "http://"+lookupAddr+"/site/index.html", nil)
	req.Host = "sfo.cdn.example.test"
	if res, err = (&http.Transport{}).RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 307 || res.Header.Get("Location") != "http://sfo-edge-01.cdn.example.test/site/index.html" {
		t.Fatalf("production answer after simulations: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	// File choices come from the lookup's replica index.
	var files apiv1.RouteFiles
	must(200, "GET", "/api/v1/zones/"+z.ID+"/files?dir=/site/", nil, &files, nil)
	found := false
	for _, e := range files.Entries {
		found = found || (e.Path == "/site/index.html" && e.Edges == 1 && !e.Dir)
	}
	if !found || files.LookupNodeID != lookupID || files.Dir != "/site/" {
		t.Fatalf("files: %+v", files)
	}
	must(200, "GET", "/api/v1/zones/"+z.ID+"/files?dir=/", nil, &files, nil)
	if len(files.Entries) == 0 || files.Entries[0].Path != "/site/" || !files.Entries[0].Dir {
		t.Fatalf("root files: %+v", files)
	}
	must(400, "GET", "/api/v1/zones/"+z.ID+"/files?dir=site", nil, nil, nil)

	// Card PG1: route previews replay a burst through the lookup's real
	// selection, per strategy, with drains for the preview only.
	var pv apiv1.RoutePreview
	must(200, "POST", "/api/v1/zones/"+z.ID+"/route-preview", apiv1.RoutePreviewRequest{Schema: apiv1.SchemaRoutePreviewRequest,
		Strategies: []apiv1.RoutingStrategy{apiv1.StrategyLeastConnections, apiv1.StrategyConsistentHash},
		Paths:      []string{"/site/index.html", "/site/index.html", "/nope.txt"}}, &pv, nil)
	if pv.ZoneID != z.ID || pv.LookupNodeID != lookupID || pv.LookupName != "sfo-lookup-01" || pv.RouteStrategy != apiv1.StrategyLeastUtilization || len(pv.Runs) != 2 {
		t.Fatalf("preview: %+v", pv)
	}
	for _, r := range pv.Runs {
		if len(r.Steps) != 3 || r.Steps[0].SelectedNodeID != edgeID || r.Steps[1].SelectedNodeID != edgeID || r.Steps[2].Status != 404 ||
			r.Unrouted != 1 || len(r.Totals) != 1 || r.Totals[0].Requests != 2 || r.Steps[0].Candidates[0].Metrics == nil {
			t.Fatalf("preview run %s: %+v", r.Strategy, r)
		}
	}
	must(200, "POST", "/api/v1/zones/"+z.ID+"/route-preview", apiv1.RoutePreviewRequest{Schema: apiv1.SchemaRoutePreviewRequest,
		Paths: []string{"/site/index.html"}, DrainedNodeIDs: []string{edgeID}}, &pv, nil)
	if st := pv.Runs[0].Steps[0]; pv.Runs[0].Strategy != apiv1.StrategyLeastUtilization || st.Status != 503 || !st.Candidates[0].Drained {
		t.Fatalf("drained preview: %+v", pv)
	}
	must(400, "POST", "/api/v1/zones/"+z.ID+"/route-preview", apiv1.RoutePreviewRequest{Schema: apiv1.SchemaRoutePreviewRequest,
		Paths: []string{"/a"}, DrainedNodeIDs: []string{lookupID}}, nil, nil)
	must(400, "POST", "/api/v1/zones/"+z.ID+"/route-preview", apiv1.RoutePreviewRequest{Schema: apiv1.SchemaRoutePreviewRequest}, nil, nil)
	// The drain stayed in the preview: clients still get the edge.
	req, _ = http.NewRequest("GET", "http://"+lookupAddr+"/site/index.html", nil)
	req.Host = "sfo.cdn.example.test"
	if res, err = (&http.Transport{}).RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 307 {
		t.Fatalf("production answer after previews: %d", res.StatusCode)
	}

	// Card PD3 gap: route tests and previews may name the client's
	// network. With the site internal-only, a public client is refused
	// (internal_only, 404) and an internal one served; without a choice
	// the controller's own (loopback) address counts as internal.
	shdr := must(200, "GET", "/api/v1/sites/"+site.ID, nil, nil, nil)
	must(200, "PUT", "/api/v1/sites/"+site.ID, apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "SFO", Exposure: apiv1.ExposureInternal},
		nil, map[string]string{"If-Match": shdr.Get("ETag")})
	netTest := func(cn apiv1.ClientNetwork) apiv1.RouteTest {
		t.Helper()
		var rt apiv1.RouteTest
		must(200, "POST", "/api/v1/zones/"+z.ID+"/test", apiv1.RouteTestRequest{Schema: apiv1.SchemaRouteTestRequest, Path: "/site/index.html",
			ClientNetwork: cn}, &rt, nil)
		return rt
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		rt = netTest(apiv1.ClientNetworkPublic)
		if rt.Trace != nil && len(rt.Trace.Candidates) == 1 && rt.Trace.Candidates[0].Reason == apiv1.RejectInternalOnly {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("internal-only edge never refused to a public client: %+v trace %+v", rt, rt.Trace)
		}
	}
	if rt.Outcome != apiv1.RouteTestRejected || rt.Lookup.Status != 404 || rt.Edge != nil ||
		rt.ClientNetwork != apiv1.ClientNetworkPublic || rt.Trace.ClientNetwork != apiv1.ClientNetworkPublic {
		t.Fatalf("public client: %+v trace %+v", rt, rt.Trace)
	}
	if rt = netTest(apiv1.ClientNetworkInternal); rt.Outcome != apiv1.RouteTestServed || rt.ClientNetwork != apiv1.ClientNetworkInternal ||
		rt.Trace.SelectedNodeID != edgeID {
		t.Fatalf("internal client: %+v trace %+v", rt, rt.Trace)
	}
	if rt = netTest(""); rt.Outcome != apiv1.RouteTestServed || rt.ClientNetwork != apiv1.ClientNetworkInternal {
		t.Fatalf("default client network: %+v", rt)
	}
	must(400, "POST", "/api/v1/zones/"+z.ID+"/test", apiv1.RouteTestRequest{Schema: apiv1.SchemaRouteTestRequest, Path: "/site/index.html",
		ClientNetwork: "dmz"}, nil, nil)
	var pubPv, intPv apiv1.RoutePreview
	must(200, "POST", "/api/v1/zones/"+z.ID+"/route-preview", apiv1.RoutePreviewRequest{Schema: apiv1.SchemaRoutePreviewRequest,
		Paths: []string{"/site/index.html"}, ClientNetwork: apiv1.ClientNetworkPublic}, &pubPv, nil)
	if st := pubPv.Runs[0].Steps[0]; pubPv.ClientNetwork != apiv1.ClientNetworkPublic || st.Status != 404 || st.SelectedNodeID != "" ||
		st.Candidates[0].Reason != apiv1.RejectInternalOnly {
		t.Fatalf("public preview: %+v", pubPv)
	}
	must(200, "POST", "/api/v1/zones/"+z.ID+"/route-preview", apiv1.RoutePreviewRequest{Schema: apiv1.SchemaRoutePreviewRequest,
		Paths: []string{"/site/index.html"}, ClientNetwork: apiv1.ClientNetworkInternal}, &intPv, nil)
	if st := intPv.Runs[0].Steps[0]; intPv.ClientNetwork != apiv1.ClientNetworkInternal || st.SelectedNodeID != edgeID {
		t.Fatalf("internal preview: %+v", intPv)
	}
}

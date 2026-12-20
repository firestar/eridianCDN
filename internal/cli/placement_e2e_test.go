package cli

import (
	"bytes"
	"context"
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

// TestSelectiveAndFullReplicationWithoutPublishing (card 25) runs a
// controller and three agents as `eridian run` processes. One send-only
// source holds eight files; two receive-only members join a share placed
// with one copy per site, so every file lands on exactly one receiver.
// Switching the same share to full replication through the API then puts
// every file on both. Throughout, no service exists and every node stays
// held: replication never publishes content.
func TestSelectiveAndFullReplicationWithoutPublishing(t *testing.T) {
	if testing.Short() {
		t.Skip("multi-process replication test")
	}
	apiAddr, nodeAddr := freePort(t), freePort(t)
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src-share")
	os.MkdirAll(srcDir, 0o755)
	old := time.Now().Add(-time.Minute)
	files := map[string][]byte{}
	for i := range 8 {
		name := fmt.Sprintf("f%02d.bin", i)
		files[name] = bytes.Repeat([]byte(name), 4096+i*512)
		os.WriteFile(filepath.Join(srcDir, name), files[name], 0o644)
		os.Chtimes(filepath.Join(srcDir, name), old, old)
	}

	os.WriteFile(filepath.Join(dir, "ctl.json"), []byte(fmt.Sprintf(`{"schema":"eridian.config/v1","roles":["controller"],"data_dir":%q,
		"shutdown_timeout":"5s","controller":{"listen":%q,"node_listen":%q}}`, filepath.Join(dir, "controller"), apiAddr, nodeAddr)), 0o600)
	agentCfg := func(name string) string {
		p := filepath.Join(dir, name+".json")
		os.WriteFile(p, []byte(fmt.Sprintf(`{"schema":"eridian.config/v1","roles":["agent"],"data_dir":%q,
			"shutdown_timeout":"5s","controller_url":"https://%s","agent":{"listen":%q,"scan_interval":"10s","transfer":{"min_free_bytes":1}}}`,
			filepath.Join(dir, name), nodeAddr, freePort(t))), 0o600)
		return p
	}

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
	ctl := start(filepath.Join(dir, "ctl.json"))
	var procs []proc
	defer func() {
		for _, p := range procs {
			p.stop()
		}
		ctl.stop()
		if t.Failed() {
			t.Logf("controller log:\n%s", ctl.log.String())
			for i, p := range procs {
				t.Logf("agent %d log:\n%s", i, p.log.String())
			}
		}
	}()
	var h apiv1.Health
	waitJSON(t, "http://"+apiAddr+"/healthz", http.StatusOK, &h)

	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}
	var csrf string
	call := func(method, path string, body any, hdr map[string]string, out any) (int, http.Header) {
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
		if res.StatusCode >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, b)
		}
		if out != nil {
			if err := json.Unmarshal(b, out); err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
		}
		return res.StatusCode, res.Header
	}
	var tok []byte
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if tok, _ = os.ReadFile(filepath.Join(dir, "controller", "controller", "bootstrap-token")); len(tok) > 0 || time.Now().After(deadline) {
			break
		}
	}
	var sess apiv1.Session
	call("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(tok)),
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil, &sess)
	csrf = sess.CSRFToken

	enroll := func(cfg, host string) string {
		t.Helper()
		var inv apiv1.Invitation
		call("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: host}, nil, &inv)
		code, out, errOut := run(t, "enroll", "--config", cfg, "--token", inv.Token, "--hostname", host)
		if code != ExitOK {
			t.Fatalf("enroll %s: %d %s %s", host, code, out, errOut)
		}
		id := regexp.MustCompile(`node_[0-9a-z]{26}`).FindString(out)
		fp := regexp.MustCompile(`sha256:[0-9a-f]{64}`).FindString(out)
		_, hdr := call("GET", "/api/v1/nodes/"+id, nil, nil, nil)
		call("POST", "/api/v1/nodes/"+id+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: fp},
			map[string]string{"If-Match": hdr.Get("ETag")}, nil)
		return id
	}
	srcCfg, aCfg, bCfg := agentCfg("src"), agentCfg("recv-a"), agentCfg("recv-b")
	srcID, aID, bID := enroll(srcCfg, "src-01"), enroll(aCfg, "recv-a"), enroll(bCfg, "recv-b")
	procs = append(procs, start(srcCfg), start(aCfg), start(bCfg))

	pol := apiv1.DefaultSharePolicy()
	pol.Placement = &apiv1.SharePlacement{Copies: 1}
	var sh apiv1.Share
	call("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "media", Policy: &pol}, nil, &sh)
	recvDirs := map[string]string{aID: filepath.Join(dir, "recv-a-share"), bID: filepath.Join(dir, "recv-b-share")}
	var res apiv1.ShareAssignmentResult
	call("POST", "/api/v1/shares/"+sh.ID+"/assignments", apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment, Assign: []apiv1.ShareAssignmentItem{
		{NodeID: srcID, Role: apiv1.ShareSendOnly, Path: srcDir},
		{NodeID: aID, Role: apiv1.ShareReceiveOnly, Path: recvDirs[aID]},
		{NodeID: bID, Role: apiv1.ShareReceiveOnly, Path: recvDirs[bID]},
	}}, nil, &res)

	// holders counts, per file, the receivers holding a verified copy.
	holders := func() map[string]int {
		out := map[string]int{}
		for _, d := range recvDirs {
			for name, want := range files {
				if got, err := os.ReadFile(filepath.Join(d, name)); err == nil && bytes.Equal(got, want) {
					out[name]++
				}
			}
		}
		return out
	}
	notPublished := func(stage string) {
		t.Helper()
		var svc apiv1.Page[json.RawMessage]
		call("GET", "/api/v1/services", nil, nil, &svc)
		if len(svc.Items) != 0 {
			t.Errorf("%s: %d services exist, want none", stage, len(svc.Items))
		}
		for _, id := range []string{srcID, aID, bID} {
			var n apiv1.NodeIdentity
			call("GET", "/api/v1/nodes/"+id, nil, nil, &n)
			if n.Delivery != apiv1.DeliveryHeld {
				t.Errorf("%s: node %s delivery %q, want held", stage, n.Name, n.Delivery)
			}
		}
	}
	placementOf := func() apiv1.SharePlacementStatus {
		var st apiv1.SharePlacementStatus
		call("GET", "/api/v1/shares/"+sh.ID+"/placement", nil, nil, &st)
		return st
	}

	// Selective: every file on exactly one receiver.
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		hs := holders()
		done := len(hs) == len(files)
		for _, n := range hs {
			if n != 1 {
				done = false
			}
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("hashed placement never settled to one copy per file: %v", hs)
		}
	}
	// Give stray transfers a moment, then check again: still one copy each.
	time.Sleep(2 * time.Second)
	for name, n := range holders() {
		if n != 1 {
			t.Errorf("hashed: %s held by %d receivers, want 1", name, n)
		}
	}
	if st := placementOf(); st.Mode != apiv1.PlacementHashed || st.Placement.Copies != 1 || len(st.Zones) != 1 || st.Zones[0].EffectiveCopies != 1 {
		t.Errorf("hashed placement status: mode %q copies %d zones %+v", st.Mode, st.Placement.Copies, st.Zones)
	}
	notPublished("hashed")

	// PG6 what-if on the live cluster: real reported bytes, two
	// hypothetical servers in a new site, copies 0..3 compared. The plan
	// with no servers added equals the plan endpoint; nothing changes.
	var lon apiv1.Site
	call("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "LON"}, nil, &lon)
	var w, w0 apiv1.PlacementWhatIf
	var plan apiv1.SharePlacementStatus
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(250 * time.Millisecond) {
		call("POST", "/api/v1/shares/"+sh.ID+"/placement/whatif", apiv1.PlacementWhatIfRequest{Schema: apiv1.SchemaPlacementWhatIfRequest,
			Placement: &apiv1.SharePlacement{Copies: 1}, ExtraServers: []apiv1.PlacementExtraServers{{SiteID: lon.ID, Count: 2}},
			CompareCopies: []int{0, 1, 2, 3}}, nil, &w)
		if w.Plan.LogicalBytes > 0 || time.Now().After(deadline) {
			break
		}
	}
	call("POST", "/api/v1/shares/"+sh.ID+"/placement/whatif", apiv1.PlacementWhatIfRequest{Schema: apiv1.SchemaPlacementWhatIfRequest,
		Placement: &apiv1.SharePlacement{Copies: 1}}, nil, &w0)
	call("POST", "/api/v1/shares/"+sh.ID+"/placement/plan", apiv1.PlacementPlanRequest{Schema: apiv1.SchemaPlacementPlanRequest,
		Placement: &apiv1.SharePlacement{Copies: 1}}, nil, &plan)
	if w.Schema != apiv1.SchemaPlacementWhatIf || w.HypotheticalServers != 2 || len(w.Scenarios) != 4 || len(w.Plan.Zones) != 2 || w.Plan.LogicalBytes == 0 {
		t.Fatalf("what-if %+v", w)
	}
	if lb := w.Plan.LogicalBytes; w.Plan.FullBytes != lb*4 || w.Plan.PlannedBytes != lb*2 || w.Scenarios[2].PlannedBytes != lb*4 || w.Scenarios[2].Holders != 4 {
		t.Errorf("what-if bytes: logical %d full %d planned %d two copies %+v", lb, w.Plan.FullBytes, w.Plan.PlannedBytes, w.Scenarios[2])
	}
	if w.Scenarios[3].InsufficientZones != 2 {
		t.Errorf("3 copies over 2+2 servers: %d insufficient zones", w.Scenarios[3].InsufficientZones)
	}
	if w0.Plan.PlannedBytes != plan.PlannedBytes || w0.Plan.FullBytes != plan.FullBytes || len(w0.Plan.Zones) != len(plan.Zones) {
		t.Errorf("what-if without servers %+v differs from plan %+v", w0.Plan, plan)
	}
	if st := placementOf(); st.Placement.Copies != 1 || st.Mode != apiv1.PlacementHashed {
		t.Errorf("what-if changed the policy: %+v", st.Placement)
	}

	// Full: switch the share's policy; both receivers get every file.
	var cur apiv1.Share
	_, hdr := call("GET", "/api/v1/shares/"+sh.ID, nil, nil, &cur)
	full := cur.Policy
	full.Placement = nil
	call("PUT", "/api/v1/shares/"+sh.ID, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: cur.Name, Policy: &full},
		map[string]string{"If-Match": hdr.Get("ETag")}, &cur)
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		hs := holders()
		done := len(hs) == len(files)
		for _, n := range hs {
			if n != 2 {
				done = false
			}
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("full replication never reached both receivers: %v", hs)
		}
	}
	if st := placementOf(); st.Mode != apiv1.PlacementFull {
		t.Errorf("full placement status: mode %q", st.Mode)
	}
	notPublished("full")
	for i, p := range procs {
		if code := p.stop(); code != ExitOK {
			t.Errorf("agent %d exit %d", i, code)
		}
	}
	procs = nil
}

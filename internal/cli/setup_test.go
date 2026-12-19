package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// TestSingleHostSetupThroughRun runs one real `meridian run` process with
// controller and agent roles: the owner is created, the wizard enrolls the
// in-process agent (single-host), the owner approves its fingerprint, and
// `meridian node status` reports the node ready once the running agent
// collected its certificate. A second join is refused, and after finish
// and a restart every wizard write stays refused.
func TestSingleHostSetupThroughRun(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the agent's approval poll")
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	addr, nodeAddr := freePort(t), freePort(t)
	p := filepath.Join(t.TempDir(), "meridian.json")
	os.WriteFile(p, []byte(fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["controller","agent"],"data_dir":%q,
		"shutdown_timeout":"5s","controller":{"listen":%q,"node_listen":%q},"agent":{}}`, dataDir, addr, nodeAddr)), 0o600)
	base := "http://" + addr

	start := func() (stop func()) {
		var stderr syncBuffer
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() { done <- (&App{Stdout: io.Discard, Stderr: &stderr}).Run(ctx, []string{"run", "--config", p}) }()
		var h apiv1.Health
		waitJSON(t, base+"/healthz", http.StatusOK, &h)
		return func() {
			cancel()
			if code := <-done; code != ExitOK {
				t.Fatalf("exit %d\n%s", code, stderr.String())
			}
		}
	}
	var cookie *http.Cookie
	var csrf string
	call := func(method, path string, body any, rev uint64, out any) int {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, base+path, rd)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
			req.Header.Set(apiv1.CSRFHeader, csrf)
		}
		if rev > 0 {
			req.Header.Set("If-Match", apiv1.ETag(rev))
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if out != nil && res.StatusCode < 300 {
			if err := json.Unmarshal(b, out); err != nil {
				t.Fatalf("%s %s: %v %s", method, path, err, b)
			}
		}
		if res.StatusCode >= 300 && out != nil {
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, b)
		}
		for _, c := range res.Cookies() {
			if c.Name == "meridian_session" {
				cookie = c
			}
		}
		return res.StatusCode
	}

	stop := start()
	var token []byte
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var err error
		if token, err = os.ReadFile(filepath.Join(dataDir, "controller", "bootstrap-token")); err == nil || time.Now().After(deadline) {
			break
		}
	}
	var sess apiv1.Session
	call("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: "owner@example.com", DisplayName: "Owner", Password: "single host password"}, 0, &sess)
	csrf = sess.CSRFToken

	var w apiv1.SetupWizard
	call("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Solo"}, 0, &w)
	if !w.LocalNode.Available {
		t.Fatalf("single-host unavailable: %+v", w.LocalNode)
	}
	var j apiv1.SetupJoin
	call("POST", "/api/v1/setup/join", apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupSingleHost}, w.Revision, &j)
	n := j.Wizard.Node
	if n == nil || n.Membership != apiv1.MembershipPending || j.Token != "" {
		t.Fatalf("join: %+v", j)
	}
	if code := call("POST", "/api/v1/setup/join", apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupSingleHost}, j.Wizard.Revision, nil); code != 422 {
		t.Fatalf("second join: %d", code)
	}
	// The CLI on the same host sees the pending identity and the same key.
	code, out, _ := run(t, "node", "status", "--config", p, "--json")
	var ns NodeStatus
	if code != ExitError || json.Unmarshal([]byte(out), &ns) != nil || ns.NodeID != n.ID || ns.Fingerprint != n.Fingerprint || ns.Ready {
		t.Fatalf("pending status: %d %s", code, out)
	}
	call("POST", "/api/v1/nodes/"+n.ID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: n.Fingerprint}, n.Revision, &apiv1.NodeIdentity{})
	// The running agent polls every 15s while pending.
	for deadline := time.Now().Add(40 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		code, out, _ = run(t, "node", "status", "--config", p, "--json")
		if code == ExitOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("node never became ready: %s", out)
		}
	}
	call("GET", "/api/v1/setup/wizard", nil, 0, &w)
	call("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, w.Revision, &w)
	if !w.Completed || !w.Cluster.Setup.SkippedServers {
		t.Fatalf("complete: %+v", w)
	}
	stop()

	stop = start()
	defer stop()
	// /healthz answers before the controller finishes opening its store (503
	// "controller is starting"); slower hosts such as Windows hit that window.
	for deadline := time.Now().Add(20 * time.Second); call("GET", "/api/v1/setup/wizard", nil, 0, nil) == http.StatusServiceUnavailable; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("controller still starting after restart")
		}
	}
	call("GET", "/api/v1/setup/wizard", nil, 0, &w)
	if !w.Completed || w.Node == nil || w.Node.Membership != apiv1.MembershipApproved {
		t.Fatalf("after restart: %+v", w)
	}
	if code := call("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Again"}, w.Revision, nil); code != 422 {
		t.Fatalf("rename after restart: %d", code)
	}
}

func TestNodeStatusUnenrolled(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "meridian.json")
	os.WriteFile(p, []byte(fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":%q,
		"controller_url":"https://ctl.example.invalid:7404","agent":{}}`, filepath.Join(dir, "data"))), 0o600)
	code, out, _ := run(t, "node", "status", "--config", p)
	if code != ExitError || !strings.Contains(out, "Enrolled:     no") || !strings.Contains(out, "meridian enroll --token") {
		t.Fatalf("unenrolled: %d %q", code, out)
	}
	if code, _, _ := run(t, "node"); code != ExitUsage {
		t.Fatalf("bare node: %d", code)
	}
}

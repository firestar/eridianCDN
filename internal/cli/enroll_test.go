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

	apiv1 "meridian/api/v1"
)

func TestEnrollUsageErrors(t *testing.T) {
	dir := t.TempDir()
	ctl := filepath.Join(dir, "ctl.json")
	os.WriteFile(ctl, []byte(fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":%q,"controller":{"listen":"127.0.0.1:0"}}`, filepath.Join(dir, "c"))), 0o600)
	if code, _, errOut := run(t, "enroll", "--config", ctl, "--token", "x"); code != ExitConfig || !strings.Contains(errOut, "no node role") {
		t.Fatalf("controller-only: %d %q", code, errOut)
	}
	agent := filepath.Join(dir, "agent.json")
	os.WriteFile(agent, []byte(fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":%q,"controller_url":"https://127.0.0.1:1","agent":{}}`, filepath.Join(dir, "a"))), 0o600)
	t.Setenv(EnvEnrollToken, "")
	if code, _, errOut := run(t, "enroll", "--config", agent); code != ExitUsage || !strings.Contains(errOut, "token is required") {
		t.Fatalf("no token: %d %q", code, errOut)
	}
	if code, _, errOut := run(t, "enroll", "--config", agent, "--token", "not-a-token"); code != ExitError || !strings.Contains(errOut, "malformed invitation token") {
		t.Fatalf("bad token: %d %q", code, errOut)
	}
}

// TestEnrollEndToEnd runs a controller process, enrolls a separate agent
// with `meridian enroll`, approves it through the API, then starts the agent
// with `meridian run` and waits for it to collect its certificate.
func TestEnrollEndToEnd(t *testing.T) {
	apiAddr, nodeAddr := freePort(t), freePort(t)
	dir := t.TempDir()
	ctlData, agentData := filepath.Join(dir, "controller"), filepath.Join(dir, "agent")
	ctlCfg := filepath.Join(dir, "ctl.json")
	os.WriteFile(ctlCfg, []byte(fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":%q,
		"shutdown_timeout":"5s","controller":{"listen":%q,"node_listen":%q}}`, ctlData, apiAddr, nodeAddr)), 0o600)
	agentCfg := filepath.Join(dir, "agent.json")
	os.WriteFile(agentCfg, []byte(fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":%q,
		"shutdown_timeout":"5s","controller_url":"https://%s","agent":{}}`, agentData, nodeAddr)), 0o600)

	start := func(cfg string) (stop func() int, log *syncBuffer) {
		var out, errb syncBuffer
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() { done <- (&App{Stdout: &out, Stderr: &errb}).Run(ctx, []string{"run", "--config", cfg}) }()
		return func() int { cancel(); return <-done }, &errb
	}
	stopCtl, ctlLog := start(ctlCfg)
	defer func() {
		if t.Failed() {
			t.Logf("controller log:\n%s", ctlLog.String())
		}
	}()
	var h apiv1.Health
	waitJSON(t, "http://"+apiAddr+"/healthz", http.StatusOK, &h)

	// Owner setup with the bootstrap token from the data dir.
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
	var tok []byte
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if tok, _ = os.ReadFile(filepath.Join(ctlData, "controller", "bootstrap-token")); len(tok) > 0 || time.Now().After(deadline) {
			break
		}
	}
	code, body, _ := call("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(tok)),
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	var sess apiv1.Session
	if code != 201 || json.Unmarshal(body, &sess) != nil {
		t.Fatalf("setup: %d %s", code, body)
	}
	csrf = sess.CSRFToken

	code, body, _ = call("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: "e2e"}, nil)
	var inv apiv1.Invitation
	if code != 201 || json.Unmarshal(body, &inv) != nil {
		t.Fatalf("invitation: %d %s", code, body)
	}

	// Token via a file keeps it out of argv.
	tokFile := filepath.Join(dir, "token")
	os.WriteFile(tokFile, []byte(inv.Token+"\n"), 0o600)
	code, out, errOut := run(t, "enroll", "--config", agentCfg, "--token-file", tokFile, "--hostname", "e2e-agent", "--name", "E2E agent")
	if code != ExitOK {
		t.Fatalf("enroll: %d\n%s\n%s", code, out, errOut)
	}
	nodeID := regexp.MustCompile(`node_[0-9a-z]{26}`).FindString(out)
	fp := regexp.MustCompile(`sha256:[0-9a-f]{64}`).FindString(out)
	if nodeID == "" || fp == "" || !strings.Contains(out, "pending") || !strings.Contains(out, "held") {
		t.Fatalf("enroll output: %s", out)
	}
	// Re-running without --force is refused; the token is single use anyway.
	if code, _, errOut := run(t, "enroll", "--config", agentCfg, "--token", inv.Token); code != ExitError || !strings.Contains(errOut, "already enrolled") {
		t.Fatalf("second enroll: %d %s", code, errOut)
	}

	code, body, hdr := call("GET", "/api/v1/nodes/"+nodeID, nil, nil)
	var n apiv1.NodeIdentity
	if code != 200 || json.Unmarshal(body, &n) != nil || n.Name != "E2E agent" || n.Fingerprint != fp || n.Membership != apiv1.MembershipPending {
		t.Fatalf("node: %d %s", code, body)
	}
	code, body, _ = call("POST", "/api/v1/nodes/"+nodeID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: fp},
		map[string]string{"If-Match": hdr.Get("ETag")})
	if code != 200 {
		t.Fatalf("approve: %d %s", code, body)
	}

	stopAgent, agentLog := start(agentCfg)
	certPath := filepath.Join(agentData, "node", "identity", "node.crt")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(certPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent never received its certificate\n%s", agentLog.String())
		}
	}
	if code := stopAgent(); code != ExitOK {
		t.Fatalf("agent exit %d\n%s", code, agentLog.String())
	}
	if code := stopCtl(); code != ExitOK {
		t.Fatalf("controller exit %d", code)
	}
	if !strings.Contains(agentLog.String(), "node certificate issued") {
		t.Fatalf("agent log: %s", agentLog.String())
	}
}

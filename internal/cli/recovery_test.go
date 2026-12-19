package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

func TestBackupUsageErrors(t *testing.T) {
	if code, _, errOut := run(t, "backup"); code != ExitUsage || !strings.Contains(errOut, "want create") {
		t.Fatalf("backup: %d %q", code, errOut)
	}
	if code, _, errOut := run(t, "backup", "create", "--config", "x.json"); code != ExitUsage || !strings.Contains(errOut, "--out is required") {
		t.Fatalf("create: %d %q", code, errOut)
	}
	if code, _, _ := run(t, "backup", "verify"); code != ExitUsage {
		t.Fatalf("verify: %d", code)
	}
	if code, _, _ := run(t, "upgrade"); code != ExitUsage {
		t.Fatalf("upgrade: %d", code)
	}
	if code, _, errOut := run(t, "backup", "verify", "--in", filepath.Join(t.TempDir(), "missing.mbak")); code != ExitError || !strings.Contains(errOut, "open backup") {
		t.Fatalf("verify missing: %d %q", code, errOut)
	}
}

// TestControllerReplacementDrill: a running controller is backed up online,
// the host is "lost", a replacement controller is restored from the archive
// on a fresh data directory, and the enrolled agent reconnects to it without
// re-enrolling. Users sign in again with the same password; sessions from
// the backup are revoked. A controller started without the backup (new CA)
// is rejected by the agent, which is why the CA key is in the backup.
func TestControllerReplacementDrill(t *testing.T) {
	apiAddr, nodeAddr := freePort(t), freePort(t)
	dir := t.TempDir()
	writeCfg := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0o600)
		return p
	}
	ctlCfg := func(name, data string) string {
		return writeCfg(name, fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":%q,
			"shutdown_timeout":"5s","controller":{"listen":%q,"node_listen":%q}}`, data, apiAddr, nodeAddr))
	}
	dataA, dataB, dataC := filepath.Join(dir, "host-a"), filepath.Join(dir, "host-b"), filepath.Join(dir, "host-c")
	cfgA, cfgB, cfgC := ctlCfg("a.json", dataA), ctlCfg("b.json", dataB), ctlCfg("c.json", dataC)
	agentData := filepath.Join(dir, "agent")
	agentCfg := writeCfg("agent.json", fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":%q,
		"shutdown_timeout":"5s","controller_url":"https://%s","agent":{}}`, agentData, nodeAddr))
	passFile := writeCfg("pass", "drill passphrase 123\n")
	archive := filepath.Join(dir, "ctl"+".mbak")

	start := func(cfg string) (stop func(), log *syncBuffer) {
		var errb syncBuffer
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() { done <- (&App{Stdout: io.Discard, Stderr: &errb}).Run(ctx, []string{"run", "--config", cfg}) }()
		return func() {
			cancel()
			if code := <-done; code != ExitOK {
				t.Fatalf("%s exit %d\n%s", cfg, code, errb.String())
			}
		}, &errb
	}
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
	waitFor := func(what string, d time.Duration, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(d); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	agentState := func() (st struct {
		Membership string    `json:"membership"`
		UpdatedAt  time.Time `json:"updated_at"`
	}) {
		b, _ := os.ReadFile(filepath.Join(agentData, "node", "identity", "state.json"))
		json.Unmarshal(b, &st)
		return st
	}

	// Host A: owner, invitation, enrolled and approved agent.
	stopA, logA := start(cfgA)
	defer func() {
		if t.Failed() {
			t.Logf("controller A log:\n%s", logA.String())
		}
	}()
	var h apiv1.Health
	waitJSON(t, "http://"+apiAddr+"/healthz", http.StatusOK, &h)
	var tok []byte
	waitFor("bootstrap token", 5*time.Second, func() bool {
		tok, _ = os.ReadFile(filepath.Join(dataA, "controller", "bootstrap-token"))
		return len(tok) > 0
	})
	const password = "replacement drill password"
	code, body, _ := call("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(tok)),
		Email: "owner@example.com", DisplayName: "Owner", Password: password}, nil)
	var sess apiv1.Session
	if code != 201 || json.Unmarshal(body, &sess) != nil {
		t.Fatalf("setup: %d %s", code, body)
	}
	csrf = sess.CSRFToken
	code, body, _ = call("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: "drill"}, nil)
	var inv apiv1.Invitation
	if code != 201 || json.Unmarshal(body, &inv) != nil {
		t.Fatalf("invitation: %d %s", code, body)
	}
	code, out, errOut := run(t, "enroll", "--config", agentCfg, "--token", inv.Token, "--hostname", "drill-agent")
	if code != ExitOK {
		t.Fatalf("enroll: %d %s %s", code, out, errOut)
	}
	nodeID := regexp.MustCompile(`node_[0-9a-z]{26}`).FindString(out)
	fp := regexp.MustCompile(`sha256:[0-9a-f]{64}`).FindString(out)
	_, _, hdr := call("GET", "/api/v1/nodes/"+nodeID, nil, nil)
	if code, body, _ := call("POST", "/api/v1/nodes/"+nodeID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: fp},
		map[string]string{"If-Match": hdr.Get("ETag")}); code != 200 {
		t.Fatalf("approve: %d %s", code, body)
	}
	stopAgent, agentLog := start(agentCfg)
	waitFor("agent certificate", 10*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(agentData, "node", "identity", "node.crt"))
		return err == nil
	})
	stopAgent()

	// Online backup while controller A runs.
	if code, out, errOut := run(t, "backup", "create", "--config", cfgA, "--out", archive, "--passphrase-file", passFile); code != ExitOK || !strings.Contains(out, "encrypted") {
		t.Fatalf("backup create: %d %s %s", code, out, errOut)
	}
	if code, out, errOut := run(t, "upgrade", "check", "--config", cfgA, "--json"); code != ExitOK || !strings.Contains(out, `"in_use": true`) {
		t.Fatalf("upgrade check while running: %d %s %s", code, out, errOut)
	}
	stopA()
	oldCookies := jar.Cookies(mustURL(t, "http://"+apiAddr+"/"))

	// Negative control: a controller without the backup has a new CA; the
	// agent refuses it (pinned CA) and stays unable to refresh.
	stopC, _ := start(cfgC)
	waitJSON(t, "http://"+apiAddr+"/healthz", http.StatusOK, &h)
	stopAgent, agentLog = start(agentCfg)
	waitFor("agent to reject the unknown controller", 10*time.Second, func() bool {
		return strings.Contains(agentLog.String(), "enrollment check failed")
	})
	stopAgent()
	stopC()

	// Host B: verify, check, restore, start.
	if code, out, errOut := run(t, "backup", "verify", "--in", archive, "--passphrase-file", passFile); code != ExitOK || !strings.Contains(out, "decrypts and matches") {
		t.Fatalf("verify: %d %s %s", code, out, errOut)
	}
	if code, out, _ := run(t, "upgrade", "check", "--config", cfgB); code != ExitOK || !strings.Contains(out, "Compatible") {
		t.Fatalf("upgrade check on fresh host: %d %s", code, out)
	}
	if code, _, errOut := run(t, "backup", "restore", "--config", cfgB, "--in", archive); code != ExitUsage || !strings.Contains(errOut, "passphrase is required") {
		t.Fatalf("restore without passphrase: %d %s", code, errOut)
	}
	code, out, errOut = run(t, "backup", "restore", "--config", cfgB, "--in", archive, "--passphrase-file", passFile)
	if code != ExitOK || !strings.Contains(out, "Restored controller state") || !strings.Contains(out, "rejoin automatically") {
		t.Fatalf("restore: %d %s %s", code, out, errOut)
	}
	restoredAt := time.Now()
	stopB, logB := start(cfgB)
	defer func() {
		if t.Failed() {
			t.Logf("controller B log:\n%s", logB.String())
		}
	}()
	waitJSON(t, "http://"+apiAddr+"/healthz", http.StatusOK, &h)

	// The agent reconnects to the replacement without re-enrolling.
	stopAgent, agentLog = start(agentCfg)
	waitFor("agent refresh against the restored controller", 10*time.Second, func() bool {
		return agentState().UpdatedAt.After(restoredAt)
	})
	stopAgent()
	if st := agentState(); st.Membership != string(apiv1.MembershipApproved) || strings.Contains(agentLog.String(), "enrollment check failed") {
		t.Fatalf("agent after restore: %+v\n%s", st, agentLog.String())
	}

	// Sessions from the backup are revoked; the password still works.
	csrf = ""
	jar, _ = cookiejar.New(nil)
	jar.SetCookies(mustURL(t, "http://"+apiAddr+"/"), oldCookies)
	hc.Jar = jar
	if code, _, _ := call("GET", "/api/v1/session", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("backup session still valid: %d", code)
	}
	if code, body, _ := call("POST", "/api/v1/session", apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@example.com", Password: password}, nil); code != 201 {
		t.Fatalf("login on replacement: %d %s", code, body)
	}
	if code, body, _ := call("GET", "/api/v1/nodes/"+nodeID, nil, nil); code != 200 || !strings.Contains(string(body), `"approved"`) {
		t.Fatalf("node on replacement: %d %s", code, body)
	}
	stopB()

	// Agent data survives (as after a package uninstall that keeps data):
	// the upgrade check sees the enrolled identity.
	if code, out, _ := run(t, "upgrade", "check", "--config", agentCfg, "--json"); code != ExitOK || !strings.Contains(out, `"enrolled": true`) {
		t.Fatalf("agent upgrade check: %d %s", code, out)
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

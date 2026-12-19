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

// TestReplicationEndToEnd runs a controller and two enrolled agents as
// `meridian run` processes, places one share on both through the API
// (source read_write with a peer listener, receiver receive_only without
// one) and waits for a file written on the source to appear, verified,
// on the receiver. Content never passes the controller.
func TestReplicationEndToEnd(t *testing.T) {
	apiAddr, nodeAddr, peerAddr := freePort(t), freePort(t), freePort(t)
	dir := t.TempDir()
	srcDir, dstDir := filepath.Join(dir, "src-share"), filepath.Join(dir, "dst-share")
	os.MkdirAll(srcDir, 0o755)
	payload := bytes.Repeat([]byte("meridian replication "), 300_000) // ~6 MiB, two chunks
	os.MkdirAll(filepath.Join(srcDir, "site"), 0o755)
	os.WriteFile(filepath.Join(srcDir, "site", "index.html"), []byte("<h1>hello</h1>"), 0o644)
	os.WriteFile(filepath.Join(srcDir, "big.bin"), payload, 0o644)
	old := time.Now().Add(-time.Minute) // settled for the inventory
	os.Chtimes(filepath.Join(srcDir, "site", "index.html"), old, old)
	os.Chtimes(filepath.Join(srcDir, "big.bin"), old, old)

	ctlCfg := filepath.Join(dir, "ctl.json")
	os.WriteFile(ctlCfg, []byte(fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":%q,
		"shutdown_timeout":"5s","controller":{"listen":%q,"node_listen":%q}}`, filepath.Join(dir, "controller"), apiAddr, nodeAddr)), 0o600)
	agentCfg := func(name, agent string) string {
		p := filepath.Join(dir, name+".json")
		os.WriteFile(p, []byte(fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":%q,
			"shutdown_timeout":"5s","controller_url":"https://%s","agent":%s}`, filepath.Join(dir, name), nodeAddr, agent)), 0o600)
		return p
	}
	srcCfg := agentCfg("src", fmt.Sprintf(`{"listen":%q,"scan_interval":"10s"}`, peerAddr))
	dstCfg := agentCfg("dst", `{"scan_interval":"10s"}`)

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
				t.Logf("agent %d log:\n%s", i, p.log.String())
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
	var tok []byte
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if tok, _ = os.ReadFile(filepath.Join(dir, "controller", "controller", "bootstrap-token")); len(tok) > 0 || time.Now().After(deadline) {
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

	enroll := func(cfg, host string) string {
		t.Helper()
		code, body, _ := call("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: host}, nil)
		var inv apiv1.Invitation
		if code != 201 || json.Unmarshal(body, &inv) != nil {
			t.Fatalf("invitation: %d %s", code, body)
		}
		code, out, errOut := run(t, "enroll", "--config", cfg, "--token", inv.Token, "--hostname", host)
		if code != ExitOK {
			t.Fatalf("enroll %s: %d %s %s", host, code, out, errOut)
		}
		id := regexp.MustCompile(`node_[0-9a-z]{26}`).FindString(out)
		fp := regexp.MustCompile(`sha256:[0-9a-f]{64}`).FindString(out)
		_, _, hdr := call("GET", "/api/v1/nodes/"+id, nil, nil)
		if code, body, _ := call("POST", "/api/v1/nodes/"+id+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: fp},
			map[string]string{"If-Match": hdr.Get("ETag")}); code != 200 {
			t.Fatalf("approve: %d %s", code, body)
		}
		return id
	}
	srcID, dstID := enroll(srcCfg, "src-01"), enroll(dstCfg, "dst-01")
	procs = append(procs, start(srcCfg), start(dstCfg))

	code, body, _ = call("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web"}, nil)
	var sh apiv1.Share
	if code != 201 || json.Unmarshal(body, &sh) != nil {
		t.Fatalf("share: %d %s", code, body)
	}
	for _, m := range []struct {
		node string
		role apiv1.ShareRole
		path string
	}{{srcID, apiv1.ShareReadWrite, srcDir}, {dstID, apiv1.ShareReceiveOnly, dstDir}} {
		if code, body, _ := call("PUT", "/api/v1/shares/"+sh.ID+"/members/"+m.node,
			apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest, Role: m.role, Path: m.path}, nil); code != 201 {
			t.Fatalf("member %s: %d %s", m.node, code, body)
		}
	}

	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		a, _ := os.ReadFile(filepath.Join(dstDir, "big.bin"))
		b, _ := os.ReadFile(filepath.Join(dstDir, "site", "index.html"))
		if bytes.Equal(a, payload) && string(b) == "<h1>hello</h1>" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("files never replicated")
		}
	}
	// The source's peer address reached the controller; the receiver
	// keeps no staging leftovers.
	_, body, _ = call("GET", "/api/v1/nodes/"+srcID, nil, nil)
	var n apiv1.NodeIdentity
	if json.Unmarshal(body, &n) != nil || n.PeerAddress != peerAddr {
		t.Errorf("source peer address %q, want %q", n.PeerAddress, peerAddr)
	}
	if ents, _ := os.ReadDir(filepath.Join(dstDir, ".meridian-partial-staging")); len(ents) != 0 {
		t.Errorf("staging leftovers: %v", ents)
	}
	// /healthz on the peer listener still answers plain HTTP.
	waitJSON(t, "http://"+peerAddr+"/healthz", http.StatusOK, &h)
	for i, p := range procs {
		if code := p.stop(); code != ExitOK {
			t.Errorf("agent %d exit %d", i, code)
		}
	}
	procs = nil
}

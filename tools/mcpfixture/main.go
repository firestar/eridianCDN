// Command mcpfixture starts an isolated controller with the remote MCP
// endpoint enabled, for browser testing card MCP5 (OAuth consent page and
// connected clients on My account). It uses only real API paths. Nothing
// leaves 127.0.0.1; the issuer is a loopback http public_url (allowed only
// for local testing).
//
//	go run ./tools/mcpfixture -dir .fixture/mcp
//
// It prints the console URL, the accounts, and a consent URL for a
// dynamically registered "Fixture agent" whose loopback callback
// (127.0.0.1:7592) exchanges the code like a real client and shows the
// result. The owner already has one connected client.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cli"
)

var (
	dir      = flag.String("dir", ".fixture/mcp", "fixture directory (wiped first)")
	listen   = flag.String("listen", "127.0.0.1:7590", "console/API listener")
	nodeAddr = flag.String("node-listen", "127.0.0.1:7594", "node listener")
	callback = flag.String("callback", "127.0.0.1:7592", "fixture client's loopback redirect listener")
	console  = flag.String("console", "", "console base URL to print in the consent link (e.g. a Vite dev server); default the controller")
)

const password = "mcp-fixture-password" // fixture only

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime)
	abs, err := filepath.Abs(*dir)
	must(err)
	must(os.RemoveAll(abs))
	must(os.MkdirAll(abs, 0o700))
	data := filepath.Join(abs, "data")
	api := "http://" + *listen
	cfg := map[string]any{
		"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": data,
		"log": map[string]string{"level": "warn"},
		"controller": map[string]any{"listen": *listen, "node_listen": *nodeAddr, "public_url": api,
			"mcp": map[string]any{"enabled": true}},
	}
	cfgPath := filepath.Join(abs, "controller.json")
	b, _ := json.MarshalIndent(cfg, "", "  ")
	must(os.WriteFile(cfgPath, b, 0o600))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan int, 1)
	go func() {
		done <- (&cli.App{Stdout: os.Stdout, Stderr: os.Stderr}).Run(ctx, []string{"run", "--config", cfgPath})
	}()
	waitHealthy(api)

	owner := newClient(api)
	token, err := os.ReadFile(filepath.Join(data, "controller", auth.TokenFileName))
	must(err)
	var sess apiv1.Session
	owner.mustDo("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: "owner@mcp.test", DisplayName: "MCP Owner", Password: password}, &sess)
	owner.csrf = sess.CSRFToken
	var w apiv1.SetupWizard
	owner.mustDo("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "MCP fixture"}, &w)
	owner.hdr = map[string]string{"If-Match": apiv1.ETag(w.Revision)}
	owner.mustDo("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, &w)
	owner.hdr = nil
	var inv apiv1.TeamInvitation
	owner.mustDo("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "viewer@mcp.test", Role: apiv1.UserViewer}, &inv)
	viewer := newClient(api)
	var vs apiv1.Session
	viewer.mustDo("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
		Token: inv.Token, Password: password}, &vs)

	redirect := "http://" + *callback + "/callback"
	var reg struct {
		ClientID string `json:"client_id"`
	}
	anon := newClient(api)
	anon.mustDo("POST", "/oauth/register", map[string]any{"redirect_uris": []string{redirect}, "client_name": "Fixture agent",
		"token_endpoint_auth_method": "none"}, &reg)

	// The owner connects one client up front (My account list).
	v1, c1 := pkce()
	areq := apiv1.OAuthAuthorizationRequest{Schema: apiv1.SchemaOAuthAuthorizationRequest, ResponseType: "code", ClientID: reg.ClientID,
		RedirectURI: redirect, Scope: "cluster.read service.read", State: "pre", CodeChallenge: c1, CodeChallengeMethod: "S256", Resource: api + "/mcp"}
	var res apiv1.OAuthAuthorizationResult
	owner.mustDo("POST", "/api/v1/oauth/authorization", apiv1.OAuthAuthorizationDecision{Schema: apiv1.SchemaOAuthAuthorizationDecision,
		Request: areq, Approve: true}, &res)
	to, _ := url.Parse(res.RedirectTo)
	exchange(api, reg.ClientID, redirect, to.Query().Get("code"), v1)

	verifier, challenge := pkce()
	hs := &http.Server{Addr: *callback, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if e := q.Get("error"); e != "" {
			fmt.Fprintf(w, "<!doctype html><title>Fixture agent</title><h1>Not connected</h1><p id=result>error=%s: %s (state=%s, iss=%s)</p>",
				html.EscapeString(e), html.EscapeString(q.Get("error_description")), html.EscapeString(q.Get("state")), html.EscapeString(q.Get("iss")))
			return
		}
		scope, err := exchange(api, reg.ClientID, redirect, q.Get("code"), verifier)
		if err != nil {
			fmt.Fprintf(w, "<!doctype html><title>Fixture agent</title><h1>Exchange failed</h1><p id=result>%s</p>", html.EscapeString(err.Error()))
			return
		}
		fmt.Fprintf(w, "<!doctype html><title>Fixture agent</title><h1>Connected</h1><p id=result>scope=%s (state=%s, iss=%s)</p>",
			html.EscapeString(scope), html.EscapeString(q.Get("state")), html.EscapeString(q.Get("iss")))
	})}
	go hs.ListenAndServe()
	defer hs.Close()

	base := *console
	if base == "" {
		base = api
	}
	consent := base + "/oauth/authorize?" + url.Values{"response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {redirect},
		"scope": {"cluster.read cluster.edit service.read openid"}, "state": {"fixture-state"}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"}, "resource": {api + "/mcp"}}.Encode()
	fmt.Printf("\nconsole:  %s\npassword: %s\naccounts: owner@mcp.test (owner, 1 connected client), viewer@mcp.test (viewer)\n", base, password)
	fmt.Printf("consent:  %s\nbad:      %s/oauth/authorize?client_id=%s&redirect_uri=%s\n", consent, base, reg.ClientID,
		url.QueryEscape("https://attacker.example/cb"))
	os.Exit(<-done)
}

func pkce() (verifier, challenge string) {
	var b [32]byte
	_, _ = rand.Read(b[:])
	verifier = base64.RawURLEncoding.EncodeToString(b[:])
	h := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(h[:])
}

func exchange(api, clientID, redirect, code, verifier string) (string, error) {
	res, err := http.PostForm(api+"/oauth/token", url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID},
		"redirect_uri": {redirect}, "code": {code}, "code_verifier": {verifier}, "resource": {api + "/mcp"}})
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode != 200 {
		return "", fmt.Errorf("%v: %v", out["error"], out["error_description"])
	}
	s, _ := out["scope"].(string)
	return s, nil
}

type client struct {
	base string
	hc   *http.Client
	csrf string
	hdr  map[string]string
}

func newClient(base string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{base: base, hc: &http.Client{Jar: jar, Timeout: time.Minute}}
}

func (c *client) mustDo(method, path string, body, out any) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.csrf != "" {
		req.Header.Set(apiv1.CSRFHeader, c.csrf)
	}
	for k, v := range c.hdr {
		req.Header.Set(k, v)
	}
	res, err := c.hc.Do(req)
	must(err)
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		log.Fatalf("%s %s: %d %s", method, path, res.StatusCode, b)
	}
	if out != nil && len(b) > 0 {
		must(json.Unmarshal(b, out))
	}
}

func waitHealthy(base string) {
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		res, err := http.Get(base + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				return
			}
		}
	}
	log.Fatal("controller did not become healthy")
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

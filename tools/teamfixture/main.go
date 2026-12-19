// Command teamfixture starts an isolated controller with team members for
// browser testing card 20 (team access, MFA, invitations, scoped UI). It
// uses only real API paths: owner bootstrap, invitations accepted through
// the public accept endpoint and MFA enrolled through /api/v1/me/mfa.
// Nothing leaves 127.0.0.1.
//
//	go run ./tools/teamfixture -dir .fixture/team
//
// It prints the console URL, the members' credentials and a pending
// invitation link. GET http://127.0.0.1:7491/totp returns the MFA member's
// current code (fixture only, so a browser test can sign in).
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/cli"
)

var (
	dir      = flag.String("dir", ".fixture/team", "fixture directory (wiped first)")
	listen   = flag.String("listen", "127.0.0.1:7490", "console/API listener")
	nodeAddr = flag.String("node-listen", "127.0.0.1:7494", "node listener")
	helper   = flag.String("helper", "127.0.0.1:7491", "fixture helper listener (TOTP codes)")
)

const password = "team-fixture-password" // fixture only

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime)
	abs, err := filepath.Abs(*dir)
	must(err)
	must(os.RemoveAll(abs))
	must(os.MkdirAll(abs, 0o700))
	data := filepath.Join(abs, "data")
	cfg := map[string]any{
		"schema": "meridian.config/v1", "roles": []string{"controller"}, "data_dir": data,
		"log":        map[string]string{"level": "warn"},
		"controller": map[string]any{"listen": *listen, "node_listen": *nodeAddr, "public_url": "http://" + *listen},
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
	api := "http://" + *listen
	waitHealthy(api)

	owner := newClient(api)
	token, err := os.ReadFile(filepath.Join(data, "controller", auth.TokenFileName))
	must(err)
	var sess apiv1.Session
	owner.mustDo("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: "owner@team.test", DisplayName: "Team Owner", Password: password}, &sess, nil)
	owner.csrf = sess.CSRFToken
	var w apiv1.SetupWizard
	owner.mustDo("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Team fixture"}, &w, nil)
	owner.mustDo("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, &w,
		map[string]string{"If-Match": apiv1.ETag(w.Revision)})

	var custs []apiv1.Customer
	for _, name := range []string{"alpha", "beta"} {
		var sh apiv1.Share
		owner.mustDo("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: name}, &sh, nil)
		var c apiv1.Customer
		owner.mustDo("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: strings.ToUpper(name[:1]) + name[1:] + " Co",
			Email: "ops@" + name + ".test", Domains: []string{name + ".test"}, ShareIDs: []string{sh.ID}}, &c, nil)
		custs = append(custs, c)
		// One owned service each, so suspension impact lists something (card 21).
		var sv apiv1.Service
		owner.mustDo("POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: name + "_site",
			Domains: []string{"cdn." + name + ".test"}, Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
			Origin: apiv1.ServiceOrigin{ShareID: sh.ID}, CustomerID: c.ID}, &sv, nil)
	}

	invite := func(email string, role apiv1.UserRole, scope apiv1.UserScope, ids []string) apiv1.TeamInvitation {
		var inv apiv1.TeamInvitation
		owner.mustDo("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
			Email: email, Role: role, Scope: scope, CustomerIDs: ids}, &inv, nil)
		return inv
	}
	join := func(inv apiv1.TeamInvitation) *client {
		c := newClient(api)
		var s apiv1.Session
		c.mustDo("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
			Token: inv.Token, Password: password}, &s, nil)
		c.csrf = s.CSRFToken
		return c
	}
	join(invite("scoped@team.test", apiv1.UserOperator, apiv1.ScopeCustomers, []string{custs[0].ID}))
	join(invite("viewer@team.test", apiv1.UserViewer, "", nil))
	mfa := join(invite("mfa@team.test", apiv1.UserOperator, "", nil))
	var setup apiv1.MFASetup
	mfa.mustDo("POST", "/api/v1/me/mfa/setup", apiv1.MFAChallenge{Schema: apiv1.SchemaMFAChallenge, Password: password}, &setup, nil)
	var rc apiv1.RecoveryCodes
	mfa.mustDo("POST", "/api/v1/me/mfa/enable", apiv1.MFACode{Schema: apiv1.SchemaMFACode, Code: totp(setup.Secret, time.Now())}, &rc, nil)
	pending := invite("new@team.test", apiv1.UserViewer, apiv1.ScopeCustomers, []string{custs[1].ID})

	hs := &http.Server{Addr: *helper, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		fmt.Fprint(w, totp(setup.Secret, time.Now()))
	})}
	go hs.ListenAndServe()
	defer hs.Close()

	fmt.Printf("\nconsole:  %s\npassword: %s (all members)\n", api, password)
	fmt.Println("members:  owner@team.test (owner), scoped@team.test (operator, Alpha Co only), viewer@team.test (viewer), mfa@team.test (operator, MFA)")
	fmt.Printf("mfa code: http://%s/totp   recovery: %s\n", *helper, strings.Join(rc.Codes[:2], " "))
	fmt.Printf("invite:   %s/invite#token=%s (new@team.test, viewer, Beta Co)\n", api, pending.Token)
	os.Exit(<-done)
}

func totp(secret string, t time.Time) string {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	must(err)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(t.Unix()/30))
	m := hmac.New(sha1.New, key)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[off:off+4])&0x7fffffff)%1_000_000)
}

type client struct {
	base string
	hc   *http.Client
	csrf string
}

func newClient(base string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{base: base, hc: &http.Client{Jar: jar, Timeout: time.Minute}}
}

func (c *client) mustDo(method, path string, body, out any, hdr map[string]string) {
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
	for k, v := range hdr {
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

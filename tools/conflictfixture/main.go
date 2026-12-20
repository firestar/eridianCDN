// Command conflictfixture starts an isolated cluster for browser testing
// conflicts, version vectors and the rule explanations (PG3): a controller
// and three agents, all `eridian run` with real enrollment, control
// streams, inventories and replication on 127.0.0.1:
//
//	osl-01  read_write   share source
//	lis-02  read_write
//	ams-03  receive_only replica
//
// The share "fares" is seeded on osl-01 and replicated. The fixture then
// pauses the share (transfers stop, indexing continues), makes partitioned
// edits that exercise every rule, and resumes it:
//
//	fares.csv      osl-01 and lis-02 save different fares   -> conflict copy
//	timetable.txt  osl-01 deletes, lis-02 edits             -> edit beats delete
//	notice.txt     both save the same text                  -> histories merge
//	readme.md      osl-01 edits only                        -> one follows the other
//
// Nothing is simulated: the conflict, copies, retained versions and
// vectors are what the agents decided. Nothing leaves 127.0.0.1.
//
//	go run ./tools/conflictfixture -dir .fixture/conflict -port 7650
//
// It prints the console URL and owner credentials, then runs until killed.
package main

import (
	"bytes"
	"context"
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
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cli"
)

var (
	dir      = flag.String("dir", ".fixture/conflict", "fixture directory (wiped first)")
	host     = flag.String("host", "127.0.0.1", "listen host for every listener")
	base     = flag.Int("port", 7650, "first port; the fixture uses 8 consecutive ports")
	email    = flag.String("email", "owner@conflict.test", "owner email")
	password = flag.String("password", "conflict-fixture-password", "owner password (fixture only)")
)

type node struct {
	name      string
	role      apiv1.ShareRole
	cfg, data string
	share     string
	id, fp    string
}

var seed = map[string]string{
	"fares.csv":     "route,fare\nOSL-LIS,EUR 2.40\n",
	"timetable.txt": "09:14 OSL -> LIS\n",
	"notice.txt":    "Platform 2 closed.\n",
	"readme.md":     "# Fares\nPublished fares per route.\n",
}

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime)
	abs, err := filepath.Abs(*dir)
	must(err)
	must(os.RemoveAll(abs))
	must(os.MkdirAll(abs, 0o700))
	port := *base
	next := func() string {
		port++
		return fmt.Sprintf("%s:%d", *host, port-1)
	}
	apiAddr, nodeAddr := next(), next()

	ctlCfg := filepath.Join(abs, "controller.json")
	writeJSON(ctlCfg, map[string]any{
		"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": filepath.Join(abs, "controller"),
		"log":        map[string]string{"level": "warn"},
		"controller": map[string]any{"listen": apiAddr, "node_listen": nodeAddr, "public_url": "http://" + apiAddr},
	})
	nodes := []*node{
		{name: "osl-01", role: apiv1.ShareReadWrite},
		{name: "lis-02", role: apiv1.ShareReadWrite},
		{name: "ams-03", role: apiv1.ShareReceiveOnly},
	}
	for _, n := range nodes {
		n.data = filepath.Join(abs, n.name)
		n.share = filepath.Join(abs, n.name+"-fares")
		must(os.MkdirAll(n.share, 0o755))
		n.cfg = filepath.Join(abs, n.name+".json")
		writeJSON(n.cfg, map[string]any{"schema": "eridian.config/v1", "roles": []string{"agent"}, "data_dir": n.data,
			"log": map[string]string{"level": "warn"}, "controller_url": "https://" + nodeAddr, "shutdown_timeout": "5s",
			"agent": map[string]any{"listen": next(), "scan_interval": "10s"}})
	}
	old := time.Now().Add(-time.Hour)
	for p, body := range seed {
		writeFile(filepath.Join(nodes[0].share, p), body, old)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var wg sync.WaitGroup
	runProc := func(name, cfg string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			logf, err := os.Create(filepath.Join(abs, name+".log"))
			must(err)
			defer logf.Close()
			if code := (&cli.App{Stdout: logf, Stderr: logf}).Run(ctx, []string{"run", "--config", cfg}); code != 0 && ctx.Err() == nil {
				log.Printf("%s exited %d (see %s.log)", name, code, name)
			}
		}()
	}
	runProc("controller", ctlCfg)

	apiURL := "http://" + apiAddr
	waitHealthy(apiURL)
	c := newClient(apiURL)
	token, err := os.ReadFile(filepath.Join(abs, "controller", "controller", auth.TokenFileName))
	must(err)
	var sess apiv1.Session
	c.mustDo("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: *email, DisplayName: "Conflict Owner", Password: *password}, &sess)
	c.csrf = sess.CSRFToken
	finishSetup(c)

	idRe, fpRe := regexp.MustCompile(`node_[0-9a-z]{26}`), regexp.MustCompile(`sha256:[0-9a-f]{64}`)
	for _, n := range nodes {
		var inv apiv1.Invitation
		c.mustDo("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: n.name}, &inv)
		var out bytes.Buffer
		if code := (&cli.App{Stdout: &out, Stderr: &out}).Run(ctx, []string{"enroll", "--config", n.cfg, "--token", inv.Token, "--hostname", n.name}); code != 0 {
			log.Fatalf("enroll %s: %d %s", n.name, code, out.String())
		}
		n.id, n.fp = idRe.FindString(out.String()), fpRe.FindString(out.String())
		var ni apiv1.NodeIdentity
		c.mustDo("GET", "/api/v1/nodes/"+n.id, nil, &ni)
		must(c.do("POST", "/api/v1/nodes/"+n.id+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: n.fp}, &ni,
			map[string]string{"If-Match": apiv1.ETag(ni.Revision)}))
		runProc(n.name, n.cfg)
	}

	var sh apiv1.Share
	c.mustDo("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "fares",
		Description: "Fare tables edited at two sites"}, &sh)
	for _, n := range nodes {
		c.mustDo("PUT", "/api/v1/shares/"+sh.ID+"/members/"+n.id, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
			Role: n.role, Path: n.share}, nil)
	}
	log.Printf("share %s: waiting for the seed to replicate", sh.ID)
	for _, n := range nodes[1:] {
		for p, body := range seed {
			waitContent(n, p, body, 3*time.Minute)
		}
	}
	// Each member must have indexed the replicated seed before the edits.
	time.Sleep(12 * time.Second)

	// Partition: pause the share (transfers stop, indexing continues).
	setPaused(c, sh.ID, true, "fixture: partitioned edits")
	time.Sleep(4 * time.Second)
	osl, lis := nodes[0], nodes[1]
	now := time.Now()
	writeFile(filepath.Join(osl.share, "fares.csv"), "route,fare\nOSL-LIS,EUR 2.90\n", now.Add(30*time.Second)) // saved later: wins
	writeFile(filepath.Join(lis.share, "fares.csv"), "route,fare\nOSL-LIS,EUR 2.60\n", now)
	must(os.Remove(filepath.Join(osl.share, "timetable.txt")))
	writeFile(filepath.Join(lis.share, "timetable.txt"), "09:14 OSL -> LIS\n09:44 OSL -> LIS\n", now)
	writeFile(filepath.Join(osl.share, "notice.txt"), "Platform 2 reopened.\n", now)
	writeFile(filepath.Join(lis.share, "notice.txt"), "Platform 2 reopened.\n", now.Add(time.Second))
	writeFile(filepath.Join(osl.share, "readme.md"), "# Fares\nPublished fares per route, in EUR.\n", now)
	log.Printf("partitioned edits made; waiting for both members to index them")
	time.Sleep(25 * time.Second) // > scan_interval
	setPaused(c, sh.ID, false, "")

	log.Printf("resumed; waiting for the conflict")
	deadline := time.Now().Add(3 * time.Minute)
	for {
		var cs apiv1.ShareConflicts
		if err := c.do("GET", "/api/v1/shares/"+sh.ID+"/conflicts", nil, &cs, nil); err == nil && cs.Total > 0 {
			for _, x := range cs.Items {
				rule := "(no decision)"
				if x.Decision != nil {
					rule = string(x.Decision.Rule) + " by " + string(x.Decision.WinnerBy)
				}
				log.Printf("conflict on %s: %s copy %s, %s", x.NodeID, x.Path, x.CopyPath, rule)
			}
			break
		}
		if time.Now().After(deadline) {
			log.Printf("no conflict reported yet; see %s/*.log", abs)
			break
		}
		time.Sleep(2 * time.Second)
	}

	fmt.Printf("\nConflict fixture ready.\n  console:  %s/shares/%s#files\n  owner:    %s / %s\n", apiURL, sh.ID, *email, *password)
	for _, n := range nodes {
		fmt.Printf("  %-7s %-13s %s  %s\n", n.name, n.role, n.share, n.id)
	}
	fmt.Printf("  logs: %s/*.log\nFIXTURE READY\n", abs)
	<-ctx.Done()
	wg.Wait()
}

func setPaused(c *client, id string, paused bool, reason string) {
	var s apiv1.Share
	c.mustDo("GET", "/api/v1/shares/"+id, nil, &s)
	body := map[string]any{"schema": "eridian.share_pause/v1", "paused": paused}
	if reason != "" {
		body["reason"] = reason
	}
	must(c.do("POST", "/api/v1/shares/"+id+"/pause", body, nil, map[string]string{"If-Match": apiv1.ETag(s.Revision)}))
}

func waitContent(n *node, rel, want string, d time.Duration) {
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(n.share, filepath.FromSlash(rel))); err == nil && string(b) == want {
			return
		}
	}
	log.Fatalf("%s did not receive %s", n.name, rel)
}

func writeFile(path, body string, mt time.Time) {
	must(os.MkdirAll(filepath.Dir(path), 0o755))
	must(os.WriteFile(path, []byte(body), 0o644))
	must(os.Chtimes(path, mt, mt))
}

func writeJSON(path string, v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	must(os.WriteFile(path, b, 0o600))
}

func finishSetup(c *client) {
	var w apiv1.SetupWizard
	c.mustDo("GET", "/api/v1/setup/wizard", nil, &w)
	ifMatch := func() map[string]string {
		if w.Revision == 0 {
			return nil
		}
		return map[string]string{"If-Match": apiv1.ETag(w.Revision)}
	}
	if err := c.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Conflict fixture"}, &w, ifMatch()); err != nil {
		log.Printf("name cluster: %v", err)
		return
	}
	if err := c.do("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, &w, ifMatch()); err != nil {
		log.Printf("complete setup: %v", err)
	}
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

func (c *client) do(method, path string, body, out any, hdr map[string]string) error {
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
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, b)
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (c *client) mustDo(method, path string, body, out any) {
	must(c.do(method, path, body, out, nil))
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

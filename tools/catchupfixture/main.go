// Command catchupfixture starts an isolated cluster for browser testing
// per-server catch-up (PG7): a controller and three agents, all
// `eridian run` with real enrollment, control streams, inventories and
// replication on 127.0.0.1:
//
//	osl-01  read_write   source, keeps editing
//	lis-02  receive_only stays connected
//	ams-03  receive_only disconnected while the source edits, then
//	        reconnects, is cut mid-file and reconnects again
//
// The share "web" is seeded and replicated. ams-03 then stops (offline)
// while osl-01 saves notes.txt three more times and adds a 24 MiB file;
// a per-transfer bandwidth limit keeps the catch-up slow enough to watch.
// ams-03 reconnects (syncing), is stopped mid-file (offline with staged
// chunks), and reconnects to finish: staged chunks are resumed and the
// two intermediate versions of notes.txt are skipped. Phases are logged
// ("PHASE ..."). Nothing is simulated and nothing leaves 127.0.0.1.
//
//	go run ./tools/catchupfixture -dir .fixture/catchup -port 7670
//
// It prints the console URL and owner credentials, then runs until killed.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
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
	dir        = flag.String("dir", ".fixture/catchup", "fixture directory (wiped first)")
	host       = flag.String("host", "127.0.0.1", "listen host for every listener")
	base       = flag.Int("port", 7670, "first port; the fixture uses 5 consecutive ports")
	email      = flag.String("email", "owner@catchup.test", "owner email")
	password   = flag.String("password", "catchup-fixture-password", "owner password (fixture only)")
	offlineFor = flag.Duration("offline-for", 100*time.Second, "how long ams-03 stays away each time (> 60s stale_after)")
	syncFor    = flag.Duration("sync-for", 45*time.Second, "how long ams-03 syncs before the cut")
	rate       = flag.Uint64("rate", 256<<10, "per-transfer limit during the catch-up, bytes/s")
)

type node struct {
	name      string
	role      apiv1.ShareRole
	cfg, data string
	share     string
	id, fp    string
	stop      context.CancelFunc
	done      chan struct{}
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
		{name: "lis-02", role: apiv1.ShareReceiveOnly},
		{name: "ams-03", role: apiv1.ShareReceiveOnly},
	}
	for _, n := range nodes {
		n.data = filepath.Join(abs, n.name)
		n.share = filepath.Join(abs, n.name+"-web")
		must(os.MkdirAll(n.share, 0o755))
		n.cfg = filepath.Join(abs, n.name+".json")
		writeJSON(n.cfg, map[string]any{"schema": "eridian.config/v1", "roles": []string{"agent"}, "data_dir": n.data,
			"log": map[string]string{"level": "warn"}, "controller_url": "https://" + nodeAddr, "shutdown_timeout": "5s",
			"agent": map[string]any{"listen": next(), "scan_interval": "10s"}})
	}
	src, ams := nodes[0], nodes[2]
	old := time.Now().Add(-time.Hour)
	writeFile(filepath.Join(src.share, "notes.txt"), "v1: draft\n", old)
	writeFile(filepath.Join(src.share, "index.html"), "<h1>Eridian</h1>\n", old)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var wg sync.WaitGroup
	runProc := func(name, cfg string, pctx context.Context) chan struct{} {
		done := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(done)
			logf, err := os.OpenFile(filepath.Join(abs, name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			must(err)
			defer logf.Close()
			if code := (&cli.App{Stdout: logf, Stderr: logf}).Run(pctx, []string{"run", "--config", cfg}); code != 0 && pctx.Err() == nil {
				log.Printf("%s exited %d (see %s.log)", name, code, name)
			}
		}()
		return done
	}
	start := func(n *node) {
		nctx, cancel := context.WithCancel(ctx)
		n.stop, n.done = cancel, runProc(n.name, n.cfg, nctx)
	}
	halt := func(n *node) {
		n.stop()
		<-n.done
	}
	runProc("controller", ctlCfg, ctx)

	apiURL := "http://" + apiAddr
	waitHealthy(apiURL)
	c := newClient(apiURL)
	token, err := os.ReadFile(filepath.Join(abs, "controller", "controller", auth.TokenFileName))
	must(err)
	var sess apiv1.Session
	c.mustDo("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: *email, DisplayName: "Catch-up Owner", Password: *password}, &sess)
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
		start(n)
	}

	var sh apiv1.Share
	c.mustDo("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web",
		Description: "Site assets; ams-03 drops off while osl-01 keeps editing"}, &sh)
	for _, n := range nodes {
		c.mustDo("PUT", "/api/v1/shares/"+sh.ID+"/members/"+n.id, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
			Role: n.role, Path: n.share}, nil)
	}
	fmt.Printf("\nCatch-up fixture starting.\n  console:  %s/shares/%s#catchup\n  owner:    %s / %s\n", apiURL, sh.ID, *email, *password)
	for _, n := range nodes {
		fmt.Printf("  %-7s %-13s %s  %s\n", n.name, n.role, n.share, n.id)
	}
	log.Printf("PHASE seeding: waiting for the seed to replicate")
	for _, n := range nodes[1:] {
		waitContent(n, "notes.txt", "v1: draft\n", 3*time.Minute)
	}
	// The limit must reach ams-03 before it goes: on reconnect an agent
	// works from its persisted snapshot until the controller answers.
	setRate(c, sh.ID, *rate)
	time.Sleep(12 * time.Second) // each member indexes what it received; snapshots carry the limit

	log.Printf("PHASE disconnect: ams-03 stops; osl-01 keeps editing")
	halt(ams)
	for i, body := range []string{"v2: reviewed\n", "v3: approved by legal\n", "v4: published\n"} {
		writeFile(filepath.Join(src.share, "notes.txt"), body, time.Now().Add(time.Duration(i)*time.Second))
		time.Sleep(12 * time.Second) // > scan_interval: each save is its own version
	}
	video := make([]byte, 24<<20)
	_, _ = rand.Read(video)
	must(os.WriteFile(filepath.Join(src.share, "video.bin"), video, 0o644))
	waitBytes(nodes[1], "video.bin", video, 5*time.Minute) // lis-02 follows under the same limit
	waitContent(nodes[1], "notes.txt", "v4: published\n", time.Minute)

	log.Printf("PHASE offline: ams-03 away for %s (stale after 60s)", *offlineFor)
	time.Sleep(*offlineFor)
	log.Printf("PHASE syncing: ams-03 reconnects (limited to %d KiB/s per transfer)", *rate>>10)
	start(ams)
	time.Sleep(*syncFor)
	log.Printf("PHASE cut: ams-03 drops mid-file; staged chunks stay")
	halt(ams)
	time.Sleep(*offlineFor)
	log.Printf("PHASE resume: ams-03 reconnects and resumes the staged chunks")
	setRate(c, sh.ID, 4<<20)
	start(ams)
	waitBytes(ams, "video.bin", video, 10*time.Minute)
	waitContent(ams, "notes.txt", "v4: published\n", time.Minute)
	log.Printf("PHASE caught_up: ams-03 holds every current version")
	fmt.Printf("FIXTURE READY\n  logs: %s/*.log\n", abs)
	<-ctx.Done()
	wg.Wait()
}

func setRate(c *client, id string, bps uint64) {
	var s apiv1.Share
	c.mustDo("GET", "/api/v1/shares/"+id, nil, &s)
	p := s.Policy
	p.Bandwidth.PerTransfer = bps
	must(c.do("PUT", "/api/v1/shares/"+id, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: s.Name, Description: s.Description, Policy: &p},
		nil, map[string]string{"If-Match": apiv1.ETag(s.Revision)}))
}

func waitContent(n *node, rel, want string, d time.Duration) {
	waitBytes(n, rel, []byte(want), d)
}

func waitBytes(n *node, rel string, want []byte, d time.Duration) {
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(n.share, filepath.FromSlash(rel))); err == nil && bytes.Equal(b, want) {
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
	if err := c.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Catch-up fixture"}, &w, ifMatch()); err != nil {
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

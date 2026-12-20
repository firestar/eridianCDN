// Command fleetfixture starts an isolated controller and fills it with a
// realistic fleet for browser testing the Servers console (card 23). It
// uses only real paths: the controller runs as `eridian run`, the owner is
// bootstrapped through the setup API, every node enrolls over the mutual-TLS
// node listener with its own key, approvals and placement go through the
// fleet bulk API, and a subset of nodes runs the real control-stream agent
// so connectivity, sync and staleness are live. Remote enrollment targets
// point at closed local ports, so outgoing jobs fail and can be retried.
// Nothing leaves 127.0.0.1.
//
//	go run ./tools/fleetfixture -dir .fixture/fleet -n 500 -online 300
//
// It prints the console URL and owner credentials, then runs until killed.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cli"
	"eridian/internal/config"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/nodesettings"
	"eridian/internal/publish"
)

var (
	dir      = flag.String("dir", ".fixture/fleet", "fixture directory (wiped first)")
	n        = flag.Int("n", 500, "nodes to enroll")
	online   = flag.Int("online", 300, "approved nodes that run a live control agent")
	listen   = flag.String("listen", "127.0.0.1:7480", "console/API listener")
	nodeAddr = flag.String("node-listen", "127.0.0.1:7484", "node listener")
	email    = flag.String("email", "owner@fleet.test", "owner email")
	password = flag.String("password", "fleet-fixture-password", "owner password (fixture only)")
	// Card 36: live agents report telemetry with directional links,
	// including an asymmetric outage (NYC -> FRA failing, FRA -> NYC fine).
	telemetry = flag.Bool("telemetry", true, "live agents report fleet telemetry and peer links")
	// ST3 follow-up: live edges with edge.origin_credentials file entries
	// (Delivery -> Origins "Import from edge").
	originCredEdges = flag.Int("origin-credential-edges", 2, "live edges that report file origin credentials")
)

var siteNames = []string{"SFO", "NYC", "LON", "FRA", "AMS", "SIN", "TYO", "SYD", "GRU", "JNB", "BOM", "YYZ", "ORD"}
var groupNames = []string{"canary", "edge-tier-1", "edge-tier-2", "storage", "windows-fleet", "lab"}
var shareNames = []string{"web-assets", "downloads", "media", "docs"}

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime)
	abs, err := filepath.Abs(*dir)
	must(err)
	must(os.RemoveAll(abs))
	must(os.MkdirAll(abs, 0o700))
	data := filepath.Join(abs, "data")

	cfg := map[string]any{
		"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": data,
		"log": map[string]string{"level": "warn"},
		"controller": map[string]any{
			"listen": *listen, "node_listen": *nodeAddr, "public_url": "http://" + *listen,
			"remote_enroll": map[string]any{"targets": remoteTargets()},
		},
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
	c := newClient(api)
	token, err := os.ReadFile(filepath.Join(data, "controller", auth.TokenFileName))
	must(err)
	var sess apiv1.Session
	c.mustDo("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: *email, DisplayName: "Fleet Owner", Password: *password}, &sess)
	c.csrf = sess.CSRFToken
	finishSetup(c)

	sites := make([]apiv1.Site, len(siteNames))
	for i, s := range siteNames {
		c.mustDo("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: s, Description: "PoP " + s}, &sites[i])
	}
	groups := make([]apiv1.Group, len(groupNames))
	for i, g := range groupNames {
		c.mustDo("POST", "/api/v1/groups", apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: g}, &groups[i])
	}
	shares := make([]apiv1.Share, len(shareNames))
	for i, s := range shareNames {
		req := apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: s}
		if s == "media" { // selective replication: two copies per site
			pol := apiv1.DefaultSharePolicy()
			pol.Placement = &apiv1.SharePlacement{Copies: 2}
			req.Policy = &pol
		}
		c.mustDo("POST", "/api/v1/shares", req, &shares[i])
	}

	// Enroll every node through the real node listener.
	start := time.Now()
	nodeURL := "https://" + *nodeAddr
	type fx struct {
		client *enroll.Client
		host   string
		id, fp string
		win    bool
		roles  []apiv1.Role
	}
	nodes := make([]*fx, *n)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i := range nodes {
		site := siteNames[i%len(siteNames)]
		f := &fx{host: fmt.Sprintf("%s-edge-%03d", strings.ToLower(site), i), win: i%10 == 9}
		f.roles = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
		if i%7 == 3 {
			f.roles = []apiv1.Role{apiv1.RoleAgent}
		}
		var inv apiv1.Invitation
		c.mustDo("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: f.host, ExpiresIn: 86400}, &inv)
		f.client = enroll.NewClient(filepath.Join(abs, "nodes", f.host, "identity"), nodeURL, nil)
		nodes[i] = f
		wg.Add(1)
		sem <- struct{}{}
		go func(f *fx, tok string, i int) {
			defer wg.Done()
			defer func() { <-sem }()
			pl := apiv1.Platform{OS: "linux", Arch: "amd64"}
			if f.win {
				pl.OS = "windows"
			} else if i%5 == 2 {
				pl.Arch = "arm64"
			}
			ver := "1.4.2"
			if i%9 == 0 {
				ver = "1.4.1"
			}
			e, err := f.client.Enroll(ctx, tok, enroll.EnrollInfo{Hostname: f.host, Platform: pl, Roles: f.roles, Version: ver})
			must(err)
			f.id, f.fp = e.NodeID, e.Fingerprint
		}(f, inv.Token, i)
	}
	wg.Wait()
	log.Printf("enrolled %d nodes in %v", len(nodes), time.Since(start).Round(time.Millisecond))

	// Keep ~16% pending for the review flow; approve the rest in bulk.
	var approve []apiv1.FleetActionTarget
	pending := map[string]bool{}
	for i, f := range nodes {
		if i%6 == 5 {
			pending[f.id] = true
			continue
		}
		approve = append(approve, apiv1.FleetActionTarget{ID: f.id, Revision: 1, Fingerprint: f.fp})
	}
	t0 := time.Now()
	res := c.action(apiv1.FleetAction{Action: apiv1.FleetApprove, Nodes: approve})
	log.Printf("bulk approve %d: %d ok, %d failed in %v", len(approve), res.Succeeded, res.Failed, time.Since(t0).Round(time.Millisecond))

	// Placement: site by name prefix, groups by pattern.
	bySite := map[string][]string{}
	for i, f := range nodes {
		if !pending[f.id] {
			bySite[sites[i%len(sites)].ID] = append(bySite[sites[i%len(sites)].ID], f.id)
		}
	}
	for site, ids := range bySite {
		c.action(apiv1.FleetAction{Action: apiv1.FleetSetSite, SiteID: site, Nodes: c.targets(ids)})
	}
	groupOf := func(i int, f *fx) []int {
		var g []int
		switch {
		case i%20 == 0:
			g = append(g, 0)
		case i%2 == 0:
			g = append(g, 1)
		default:
			g = append(g, 2)
		}
		if i%11 == 0 {
			g = append(g, 3)
		}
		if f.win {
			g = append(g, 4)
		}
		if i%50 == 7 {
			g = append(g, 5)
		}
		return g
	}
	byGroup := map[int][]string{}
	for i, f := range nodes {
		if pending[f.id] {
			continue
		}
		for _, g := range groupOf(i, f) {
			byGroup[g] = append(byGroup[g], f.id)
		}
	}
	for g, ids := range byGroup {
		c.action(apiv1.FleetAction{Action: apiv1.FleetAddGroup, GroupID: groups[g].ID, Nodes: c.targets(ids)})
	}

	// Share memberships for Linux nodes.
	for si, sh := range shares {
		var items []apiv1.ShareAssignmentItem
		for i, f := range nodes {
			if pending[f.id] || f.win || (i+si)%3 == 2 {
				continue
			}
			items = append(items, apiv1.ShareAssignmentItem{NodeID: f.id, Role: apiv1.ShareReceiveOnly, Path: "/srv/eridian/" + sh.Name})
		}
		c.mustDo("POST", "/api/v1/shares/"+sh.ID+"/assignments", apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment, Assign: items}, nil)
	}

	// Delivery: release most approved edges, drain a few, maintenance on some.
	var release, drain, maint, revoke []string
	for i, f := range nodes {
		if pending[f.id] {
			continue
		}
		switch {
		case i%97 == 1:
			revoke = append(revoke, f.id)
		case i%4 != 3:
			release = append(release, f.id)
			if i%31 == 0 {
				drain = append(drain, f.id)
			}
		}
		if i%33 == 4 {
			maint = append(maint, f.id)
		}
	}
	c.action(apiv1.FleetAction{Action: apiv1.FleetRelease, Reason: "fixture rollout", Nodes: c.targets(release)})
	c.action(apiv1.FleetAction{Action: apiv1.FleetDrain, Reason: "fixture drain", Nodes: c.targets(drain)})
	c.action(apiv1.FleetAction{Action: apiv1.FleetMaintenanceOn, Reason: "disk swap", Nodes: c.targets(maint)})
	c.action(apiv1.FleetAction{Action: apiv1.FleetRevoke, Nodes: c.targets(revoke)})
	// Two retired nodes: hold, then decommission.
	retired := release[len(release)-2:]
	c.action(apiv1.FleetAction{Action: apiv1.FleetHold, Nodes: c.targets(retired)})
	c.action(apiv1.FleetAction{Action: apiv1.FleetDecommission, Reason: "hardware retired", Nodes: c.targets(retired)})

	// A service over SFO and the canary group, from web-assets.
	c.mustDo("POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "cdn-web",
		Domains: []string{"cdn.fleet.test"}, PathPrefix: "/static/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		Origin: apiv1.ServiceOrigin{ShareID: shares[0].ID}, Targets: apiv1.ServiceTargets{SiteIDs: []string{sites[0].ID}, GroupIDs: []string{groups[0].ID}}}, nil)

	// Outgoing enrollment jobs against closed ports: they fail and retry.
	for _, t := range []string{"sfo-new-01", "nyc-new-02", "win-new-03"} {
		c.mustDo("POST", "/api/v1/remote-enrollments", apiv1.RemoteEnrollmentRequest{Schema: apiv1.SchemaRemoteEnrollmentRequest, Target: t, MaxAttempts: 2}, nil)
	}

	// Live control agents for the first approved nodes; a few stop after
	// their first heartbeats so they turn stale, then offline.
	removed := map[string]bool{}
	for _, id := range append(append([]string{}, revoke...), retired...) {
		removed[id] = true
	}
	credEdges := 0
	started := 0
	for i, f := range nodes {
		if started >= *online {
			break
		}
		if pending[f.id] || removed[f.id] {
			continue
		}
		if _, err := f.client.Refresh(ctx); err != nil {
			log.Printf("refresh %s: %v", f.host, err)
			continue
		}
		ag := control.NewAgent(f.client, filepath.Join(abs, "nodes", f.host, control.Dir), "1.4.2", f.roles, nil)
		idx := i
		ag.ShareReports = func() []apiv1.ShareReport {
			snap, ok := ag.Snapshot()
			if !ok {
				return nil
			}
			out := make([]apiv1.ShareReport, 0, len(snap.Shares))
			for _, s := range snap.Shares {
				out = append(out, fixtureReport(s, idx))
			}
			return out
		}
		// Card 37b/37c: fixture agents advertise node actions and report each
		// one done (or a throttle on a failing peer failed), so automation
		// actions show up with outcomes on the server page.
		var actMu sync.Mutex
		actAt := map[string]time.Time{}
		ag.NodeActionResults = func() []apiv1.NodeActionResult {
			snap, ok := ag.Snapshot()
			if !ok {
				return nil
			}
			actMu.Lock()
			defer actMu.Unlock()
			var out []apiv1.NodeActionResult
			for _, a := range snap.Actions {
				at, seen := actAt[a.ID]
				if !seen {
					at = time.Now().UTC()
					actAt[a.ID] = at
				}
				r := apiv1.NodeActionResult{ID: a.ID, State: apiv1.ActionDone, At: at, Message: "fixture agent applied " + string(a.Kind)}
				if a.Kind == apiv1.NodeThrottle {
					r.State, r.Message = apiv1.ActionFailed, "fixture agent: no transfer from "+a.PeerNodeID+" to throttle"
				}
				out = append(out, r)
			}
			return out
		}
		if *telemetry {
			cnt := len(nodes)
			addTelemetry(ag, idx, func(j int) string { return nodes[((j%cnt)+cnt)%cnt].id })
		}
		// ST3 follow-up: the first live edges run with edge.origin_credentials
		// file entries (fake keys under the fixture directory), report the
		// names in their heartbeat configuration report and upload a file
		// credential through the real node.settings applier when the
		// console asks for an import.
		if credEdges < *originCredEdges && slices.Contains(f.roles, apiv1.RoleEdge) && i%37 != 0 { // not an agent that stops
			credEdges++
			ap := originCredentialEdge(ag, filepath.Join(abs, "nodes", f.host), credEdges)
			go ap.Run(ctx)
			log.Printf("edge %s (%s) reports file origin credentials %v", f.host, f.id, ag.Config().OriginCredentialNames)
		}
		actx := ctx
		if i%37 == 0 {
			var cancel context.CancelFunc
			actx, cancel = context.WithCancel(ctx)
			time.AfterFunc(20*time.Second, cancel)
		}
		go ag.Run(actx)
		started++
	}
	log.Printf("started %d live agents", started)
	log.Printf("console: %s  owner: %s  password: %s", api, *email, *password)
	fmt.Println("FIXTURE READY")
	os.Exit(<-done)
}

// originCredentialEdge gives live agent ag (edge role) two
// edge.origin_credentials file entries with fake fixture keys: its
// heartbeats report the names (nodesettings.Report) and a node.settings
// applier answers import requests from the files (publish.Proxy). The
// returned applier must run.
func originCredentialEdge(ag *control.Agent, dir string, k int) *nodesettings.Applier {
	cdir := filepath.Join(dir, "origin-credentials")
	must(os.MkdirAll(cdir, 0o700))
	cfg := &config.Config{Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Edge: &config.Edge{}}
	files := map[string]string{}
	for _, name := range []string{"media-ro", "logs-archive"} {
		file := filepath.Join(cdir, name+".json")
		keys, _ := json.Marshal(apiv1.OriginKeys{AccessKeyID: fmt.Sprintf("AKIAFIXTURE%02d%s", k, strings.ToUpper(name[:2])),
			SecretAccessKey: fmt.Sprintf("fixture-secret-not-real-%02d-%s", k, name)})
		must(os.WriteFile(file, keys, 0o600))
		cfg.Edge.OriginCredentials = append(cfg.Edge.OriginCredentials, config.OriginCredential{Name: name, File: file})
		files[name] = file
	}
	report := nodesettings.Report(cfg, nil)
	ag.Config = func() *apiv1.NodeConfigReport { return report }
	proxy := &publish.Proxy{Dir: filepath.Join(dir, "edge-cache"), Credentials: files}
	return &nodesettings.Applier{Snapshots: ag, Proxy: proxy, Credentials: ag, RetryEvery: 2 * time.Second}
}
func remoteTargets() []map[string]any {
	key := func() string {
		b := make([]byte, 32)
		rand.Read(b)
		return "sha256:" + hex.EncodeToString(b)
	}
	return []map[string]any{
		{"name": "sfo-new-01", "transport": "agent", "address": "127.0.0.1:1", "host_key": key()},
		{"name": "nyc-new-02", "transport": "agent", "address": "127.0.0.1:2", "host_key": key()},
		{"name": "win-new-03", "transport": "agent", "address": "127.0.0.1:3", "host_key": key()},
	}
}

func finishSetup(c *client) {
	var w apiv1.SetupWizard
	c.mustDo("GET", "/api/v1/setup/wizard", nil, &w)
	ifMatch := func() map[string]string {
		if w.Revision == 0 {
			return nil // not created yet
		}
		return map[string]string{"If-Match": apiv1.ETag(w.Revision)}
	}
	if err := c.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Fleet fixture"}, &w, ifMatch()); err != nil {
		log.Printf("name cluster: %v", err)
		return
	}
	if err := c.do("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, &w, ifMatch()); err != nil {
		log.Printf("complete setup: %v", err)
	}
}

// ---- HTTP client with session cookie and CSRF ----

type client struct {
	base string
	hc   *http.Client
	csrf string
}

func newClient(base string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{base: base, hc: &http.Client{Jar: jar, Timeout: 5 * time.Minute}}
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

// targets returns ids at their current revisions (one scan of the
// approved and revoked nodes).
func (c *client) targets(ids []string) []apiv1.FleetActionTarget {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var out []apiv1.FleetActionTarget
	for _, m := range []string{"approved", "revoked"} {
		after := ""
		for {
			var p apiv1.FleetPage
			path := "/api/v1/fleet?limit=1000&membership=" + m
			if after != "" {
				path += "&after=" + after
			}
			must(c.do("GET", path, nil, &p, nil))
			for _, it := range p.Items {
				if want[it.Node.ID] {
					out = append(out, apiv1.FleetActionTarget{ID: it.Node.ID, Revision: it.Node.Revision})
				}
			}
			if p.NextCursor == "" {
				break
			}
			after = p.NextCursor
		}
	}
	return out
}

func (c *client) action(a apiv1.FleetAction) apiv1.FleetActionResult {
	a.Schema = apiv1.SchemaFleetAction
	var res apiv1.FleetActionResult
	if len(a.Nodes) == 0 {
		return res
	}
	c.mustDo("POST", "/api/v1/fleet/actions", a, &res)
	if res.Failed > 0 {
		for _, it := range res.Items {
			if !it.OK {
				log.Printf("%s %s: %s", a.Action, it.ID, it.Error.Message)
				break
			}
		}
	}
	return res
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

// fixtureReport is the share report a fixture agent sends for one
// membership (card 25): deterministic placement figures, so the Shares
// placement view has sizes, repair backlog, low disk and surplus to show;
// a conflict and retained versions on some "docs" members; and results
// for every restore/resolve action the controller delivers, so console
// actions settle. No files exist; the controller treats it as any report.
func fixtureReport(s apiv1.NodeShare, idx int) apiv1.ShareReport {
	st := apiv1.MemberActive
	if s.Paused {
		st = apiv1.MemberPaused
	}
	var seed int64
	for _, c := range s.ShareID {
		seed = seed*31 + int64(c)
	}
	if seed < 0 {
		seed = -seed
	}
	files := 800 + seed%1200
	const perFile = 5 << 19 // 2.5 MiB
	r := apiv1.ShareReport{ShareID: s.ShareID, MemberRevision: s.MemberRevision, State: st, FreeBytes: 500 << 30}
	switch {
	case s.Policy.Placement.Hashed() && idx%50 != 0:
		r.Files = files * 2 / 25 // about two copies spread over a site's members
	default:
		r.Files = files
	}
	if idx%9 == 1 { // still catching up
		r.Pending = r.Files * 2 / 5
		r.Files -= r.Pending
	}
	r.Bytes = r.Files * perFile
	if idx%41 == 3 {
		r.FreeBytes = 1 << 30
	}
	if idx%13 == 0 {
		r.Surplus = 25
	}
	now := time.Now().UTC()
	if s.Name == "docs" && idx%30 == 0 {
		r.Versions = []apiv1.RetainedVersion{
			{ID: fmt.Sprintf("v%d-1", idx), Path: "handbook/index.md", Hash: strings.Repeat("ab", 32), Size: 18_400,
				ModTime: now.Add(-50 * time.Hour), Reason: apiv1.RetainedReplaced, RetainedAt: now.Add(-26 * time.Hour)},
			{ID: fmt.Sprintf("v%d-2", idx), Path: "handbook/old-policy.md", Hash: strings.Repeat("cd", 32), Size: 7_200,
				ModTime: now.Add(-80 * time.Hour), Reason: apiv1.RetainedDeleted, RetainedAt: now.Add(-3 * time.Hour)},
		}
		r.VersionCount, r.RetainedBytes = 2, 25_600
		if _, done := resolved.Load(fmt.Sprintf("c%d", idx)); idx%60 == 0 && !done {
			r.Conflicts = []apiv1.ShareConflict{{ID: fmt.Sprintf("c%d", idx), Path: "handbook/index.md",
				CopyPath: fmt.Sprintf("handbook/index.sync-conflict-%d.md", idx), CopyHash: strings.Repeat("ef", 32), CopySize: 18_900,
				WinnerHash: strings.Repeat("12", 32), DetectedAt: now.Add(-40 * time.Minute)}}
			r.ConflictCount = 1
		}
	}
	for _, a := range s.Actions {
		r.ActionResults = append(r.ActionResults, apiv1.ShareActionResult{ID: a.ID, State: apiv1.ActionDone, Message: "fixture applied", At: now})
		if a.Kind == apiv1.ActionResolve {
			resolved.Store(a.ConflictID, true)
			r.Conflicts, r.ConflictCount = nil, 0
		}
	}
	return r
}

// resolved remembers conflicts settled through the console, so fixture
// agents stop reporting them.
var resolved sync.Map

// addTelemetry makes a fixture agent report cumulative counters in its
// heartbeats (card 35/36), like a real edge and replicator would: edge
// traffic and cache answers by site, replication bytes, a disk gauge, and
// what it observed pulling from three peers (same site, next site and a
// cross-site partner). Data flows peer -> this node, so this node reports
// link peer -> self. Fixed scenarios for the console:
//   - NYC -> FRA fails (FRA nodes cannot pull from NYC) while FRA -> NYC is
//     healthy: an asymmetric outage.
//   - TYO -> SIN answers slowly (degraded by latency).
//   - agents with idx%37 == 0 stop after 20 s: their inbound links turn
//     unknown, never healthy.
func addTelemetry(ag *control.Agent, idx int, peer func(int) string) {
	site := idx % len(siteNames)
	var mu sync.Mutex
	var beats uint64
	type link struct {
		id        string
		fail      bool
		latencyUs uint64
	}
	links := []link{{id: peer(idx + len(siteNames)), latencyUs: 4000}, {id: peer(idx + 1), latencyUs: 25000}}
	switch siteNames[site] {
	case "FRA": // pulls from NYC (two sites back): broken
		links = append(links, link{id: peer(idx - 2), fail: true})
	case "NYC": // pulls from FRA (two sites ahead): fine
		links = append(links, link{id: peer(idx + 2), latencyUs: 80000})
	case "SIN": // pulls from TYO (next site): slow
		links[1].latencyUs = 900000
	}
	ag.AddTelemetry(func(t *apiv1.TelemetryReport) {
		mu.Lock()
		beats++
		b := beats
		mu.Unlock()
		weight := uint64(1 + site%4) // busier and quieter sites
		req := b * 40 * weight
		t.Edge = &apiv1.EdgeCounters{Requests: req, Bytes: req * 180_000, Errors: req / 400, LatencyMicros: req * (6000 + uint64(site)*900)}
		t.Cache = &apiv1.CacheCounters{Hits: req * 8 / 10, Misses: req * 15 / 100, Bypass: req / 20, Entries: 1200, Bytes: 3 << 30}
		t.Replication = &apiv1.ReplicationCounters{Files: b * 2, Bytes: b * 24 << 20, Active: int(b % 3)}
		free := uint64(400-(idx%7)*45) << 30
		t.Disk = &apiv1.DiskGauge{FreeBytes: free, TotalBytes: 500 << 30}
		for _, l := range links {
			c := apiv1.LinkCounters{PeerID: l.id, Requests: b * 12, Answered: b * 12, Bytes: b * 8 << 20, LatencyMicros: b * 12 * l.latencyUs}
			if l.fail {
				c.Answered, c.Failures, c.Bytes, c.LatencyMicros = 0, b*12, 0, 0
				c.LastError = "peer " + l.id + " unreachable: dial tcp: i/o timeout"
			}
			t.Links = append(t.Links, c)
		}
	})
}

// Command fleetbench is the reproducible control-plane scale and resilience
// run of card 40: a real controller (`meridian run`, as a separate child
// process so its memory is measured alone and it can be SIGKILLed) and N
// real control-stream agents (default 500) in 13 sites, each enrolled over
// the mutual-TLS node listener with its own key. Every site's agents reach
// the controller through their own loopback TCP relay, so a site can be
// partitioned (relay blackholes traffic) without touching the others.
//
//	go run ./tools/fleetbench -dir .fixture/bench -out docs/evidence/fleet-scale/control.json
//
// Phases and what they measure:
//
//	setup       enrollment rate, bulk approve/placement, 13 zone routes
//	connect     time until every node is online and in sync
//	steady      heartbeat round trip (probe agents poll with wait=0),
//	            controller RSS
//	propagate   time from an API write to each affected agent applying it
//	contention  API write latency and errors while N agents heartbeat and
//	            writers hammer the single SQLite writer
//	partition   one site blackholed: time to stale (and offline with
//	            -offline), other sites unaffected, heal to in sync
//	outage      controller SIGKILL: agents keep their snapshots; restart
//	            to every node online and in sync, nodes flagged stale
//	restart     graceful SIGTERM restart, same checks
//
// Nothing leaves 127.0.0.1; no secrets; the directory is wiped first.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/buildinfo"
	"meridian/internal/cli"
	"meridian/internal/control"
	"meridian/internal/enroll"
)

const childEnv = "FLEETBENCH_CHILD"

var (
	dir        = flag.String("dir", ".fixture/bench", "work directory (wiped first)")
	out        = flag.String("out", "", "write the JSON results here")
	n          = flag.Int("n", 500, "nodes")
	probes     = flag.Int("probes", 20, "of the nodes, how many poll with wait=0 every second to sample heartbeat round trips")
	listen     = flag.String("listen", "127.0.0.1:7580", "controller API listener")
	nodeAddr   = flag.String("node-listen", "127.0.0.1:7584", "controller node listener")
	steady     = flag.Duration("steady", 60*time.Second, "steady-state sampling time")
	writers    = flag.Int("writers", 4, "concurrent API writers in the contention phase")
	contention = flag.Duration("contention", 30*time.Second, "contention phase length")
	outage     = flag.Duration("outage", 30*time.Second, "controller down time in the outage phase")
	offline    = flag.Bool("offline", false, "keep the partition until the site goes offline (5m+)")
	partSite   = flag.String("partition-site", "FRA", "site to partition")
	procs      = flag.Int("controller-procs", 4, "GOMAXPROCS of the controller process (0: all CPUs)")
	// Card 40 follow-up: agents advertise share peer sets by default;
	// -inline-peers reproduces the earlier inline peer lists.
	inlinePeers = flag.Bool("inline-peers", false, "agents do not advertise peer sets (inline peer lists, the card 40 baseline)")
)

var siteNames = []string{"SFO", "NYC", "LON", "FRA", "AMS", "SIN", "TYO", "SYD", "GRU", "JNB", "BOM", "YYZ", "ORD"}
var groupNames = []string{"canary", "edge-tier-1", "edge-tier-2", "storage", "windows-fleet", "lab"}
var shareNames = []string{"web-assets", "downloads", "media", "docs"}

// ---- results ----

type dist struct {
	N                       int     `json:"n"`
	P50, P90, P99, Max, Avg float64 `json:"-"`
}

func (d dist) MarshalJSON() ([]byte, error) {
	r := func(v float64) float64 { return math.Round(v*100) / 100 }
	return json.Marshal(map[string]any{"n": d.N, "p50_ms": r(d.P50), "p90_ms": r(d.P90), "p99_ms": r(d.P99), "max_ms": r(d.Max), "avg_ms": r(d.Avg)})
}

func summarize(xs []time.Duration) dist {
	if len(xs) == 0 {
		return dist{}
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	q := func(p float64) float64 { return ms(s[min(len(s)-1, int(math.Ceil(p*float64(len(s))))-1)]) }
	var sum time.Duration
	for _, x := range s {
		sum += x
	}
	return dist{N: len(s), P50: q(0.50), P90: q(0.90), P99: q(0.99), Max: ms(s[len(s)-1]), Avg: ms(sum / time.Duration(len(s)))}
}

type memSample struct {
	Phase  string `json:"phase"`
	RSSMiB int64  `json:"rss_mib"`
	HWMMiB int64  `json:"hwm_mib"`
}

type results struct {
	Started  time.Time      `json:"started"`
	Finished time.Time      `json:"finished"`
	Host     map[string]any `json:"host"`
	Config   map[string]any `json:"config"`
	Phases   map[string]any `json:"phases"`
	Memory   []memSample    `json:"controller_memory"`
	Files    map[string]any `json:"controller_files"`
	Failures []string       `json:"failures"`
	mu       sync.Mutex
}

func (r *results) phase(name string, v map[string]any) {
	r.mu.Lock()
	r.Phases[name] = v
	r.mu.Unlock()
	b, _ := json.Marshal(v)
	log.Printf("%-10s %s", name, b)
}

func (r *results) fail(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Printf("FAIL %s", msg)
	r.mu.Lock()
	r.Failures = append(r.Failures, msg)
	r.mu.Unlock()
}

func main() {
	if os.Getenv(childEnv) == "controller" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		os.Exit((&cli.App{Stdout: os.Stdout, Stderr: os.Stderr}).Run(ctx, os.Args[1:]))
	}
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	if runtime.GOOS != "linux" {
		log.Fatal("fleetbench needs Linux (controller platform, /proc memory figures)")
	}
	abs, err := filepath.Abs(*dir)
	must(err)
	must(os.RemoveAll(abs))
	must(os.MkdirAll(abs, 0o700))
	res := &results{Started: time.Now().UTC(), Phases: map[string]any{}, Failures: []string{},
		Host: map[string]any{"os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(), "go": runtime.Version(), "version": buildinfo.Version()},
		Config: map[string]any{"nodes": *n, "sites": len(siteNames), "probes": *probes, "steady_s": steady.Seconds(),
			"writers": *writers, "contention_s": contention.Seconds(), "outage_s": outage.Seconds(), "partition_site": *partSite, "offline": *offline,
			"controller_gomaxprocs": *procs, "inline_peers": *inlinePeers}}
	b := &bench{abs: abs, data: filepath.Join(abs, "data"), res: res}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	b.run(ctx)
	res.Finished = time.Now().UTC()
	res.Files = b.files()
	if *out != "" {
		buf, _ := json.MarshalIndent(res, "", "  ")
		must(os.MkdirAll(filepath.Dir(*out), 0o755))
		must(os.WriteFile(*out, append(buf, '\n'), 0o644))
		log.Printf("results written to %s", *out)
	}
	if len(res.Failures) > 0 {
		log.Printf("%d check(s) failed", len(res.Failures))
		os.Exit(1)
	}
	log.Print("all checks passed")
}

// ---- bench ----

type node struct {
	idx    int
	host   string
	site   int
	id, fp string
	roles  []apiv1.Role
	client *enroll.Client
	agent  *control.Agent
	probe  bool
	cancel context.CancelFunc
	done   chan struct{}
}

type bench struct {
	abs, data string
	res       *results
	ctrl      *exec.Cmd
	ctrlDone  chan error
	api       *client
	relays    []*relay
	nodes     []*node
	sites     []apiv1.Site
	groups    []apiv1.Group
	shares    []apiv1.Share
	rttMu     sync.Mutex
	rtt       []time.Duration
	rttErrs   atomic.Int64
	sampling  atomic.Bool
}

func (b *bench) run(ctx context.Context) {
	b.writeConfig()
	b.startController()
	defer b.stopController(syscall.SIGTERM)
	b.setup(ctx)
	if ctx.Err() != nil {
		return
	}
	b.startAgents(ctx)
	defer b.stopAgents()
	b.connect(ctx)
	b.steadyState(ctx)
	b.propagate(ctx)
	b.contend(ctx)
	b.partition(ctx)
	b.crash(ctx, "outage", syscall.SIGKILL, *outage)
	b.crash(ctx, "restart", syscall.SIGTERM, 0)
	b.mem("final")
}

func (b *bench) writeConfig() {
	cfg := map[string]any{
		"schema": "meridian.config/v1", "roles": []string{"controller"}, "data_dir": b.data,
		"log":        map[string]string{"level": "info"},
		"controller": map[string]any{"listen": *listen, "node_listen": *nodeAddr, "public_url": "http://" + *listen},
	}
	buf, _ := json.MarshalIndent(cfg, "", "  ")
	must(os.WriteFile(filepath.Join(b.abs, "controller.json"), buf, 0o600))
}

func (b *bench) startController() {
	exe, err := os.Executable()
	must(err)
	lf, err := os.OpenFile(filepath.Join(b.abs, "controller.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	must(err)
	cmd := exec.Command(exe, "run", "--config", filepath.Join(b.abs, "controller.json"))
	cmd.Env = append(os.Environ(), childEnv+"=controller")
	if *procs > 0 {
		cmd.Env = append(cmd.Env, "GOMAXPROCS="+strconv.Itoa(*procs))
	}
	cmd.Stdout, cmd.Stderr = lf, lf
	must(cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); lf.Close() }()
	b.ctrl, b.ctrlDone = cmd, done
	waitHealthy("http://" + *listen)
}

// stopController signals the child and waits for it to exit.
func (b *bench) stopController(sig syscall.Signal) error {
	if b.ctrl == nil {
		return nil
	}
	_ = b.ctrl.Process.Signal(sig)
	var err error
	select {
	case err = <-b.ctrlDone:
	case <-time.After(30 * time.Second):
		_ = b.ctrl.Process.Kill()
		err = <-b.ctrlDone
	}
	b.ctrl = nil
	return err
}

// mem records the controller's resident set (VmRSS) and peak (VmHWM).
func (b *bench) mem(phase string) memSample {
	s := memSample{Phase: phase}
	if b.ctrl == nil {
		return s
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", b.ctrl.Process.Pid))
	if err != nil {
		return s
	}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		kb, _ := strconv.ParseInt(f[1], 10, 64)
		switch f[0] {
		case "VmRSS:":
			s.RSSMiB = kb / 1024
		case "VmHWM:":
			s.HWMMiB = kb / 1024
		}
	}
	b.res.mu.Lock()
	b.res.Memory = append(b.res.Memory, s)
	b.res.mu.Unlock()
	return s
}

func (b *bench) files() map[string]any {
	outm := map[string]any{}
	ents, _ := os.ReadDir(filepath.Join(b.data, "controller"))
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && !e.IsDir() && strings.Contains(e.Name(), ".db") {
			outm[e.Name()+"_kib"] = fi.Size() / 1024
		}
	}
	return outm
}

// ---- setup ----

func (b *bench) setup(ctx context.Context) {
	t0 := time.Now()
	b.api = newClient("http://" + *listen)
	c := b.api
	// /healthz answers before the store is open; the token follows.
	var token []byte
	var err error
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if token, err = os.ReadFile(filepath.Join(b.data, "controller", auth.TokenFileName)); err == nil || time.Now().After(deadline) {
			break
		}
	}
	must(err)
	var sess apiv1.Session
	c.mustDo("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: "owner@bench.test", DisplayName: "Bench Owner", Password: "fleet-bench-password"}, &sess)
	c.csrf = sess.CSRFToken
	b.sites = make([]apiv1.Site, len(siteNames))
	for i, s := range siteNames {
		c.mustDo("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: s, Description: "PoP " + s}, &b.sites[i])
	}
	b.groups = make([]apiv1.Group, len(groupNames))
	for i, g := range groupNames {
		c.mustDo("POST", "/api/v1/groups", apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: g}, &b.groups[i])
	}
	b.shares = make([]apiv1.Share, len(shareNames))
	for i, s := range shareNames {
		c.mustDo("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: s}, &b.shares[i])
	}
	// One relay per site in front of the node listener.
	for range siteNames {
		r, err := newRelay(*nodeAddr)
		must(err)
		b.relays = append(b.relays, r)
	}

	// Enroll.
	nodeURL := "https://" + *nodeAddr
	b.nodes = make([]*node, *n)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)
	var enrollLat []time.Duration
	var elMu sync.Mutex
	te := time.Now()
	for i := range b.nodes {
		site := i % len(siteNames)
		nd := &node{idx: i, site: site, host: fmt.Sprintf("%s-node-%03d", strings.ToLower(siteNames[site]), i),
			roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, probe: i >= *n-*probes}
		if i < 2*len(siteNames) { // two lookups per site
			nd.roles = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleLookup, apiv1.RoleEdge}
		}
		var inv apiv1.Invitation
		c.mustDo("POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: nd.host, ExpiresIn: 86400}, &inv)
		nd.client = enroll.NewClient(filepath.Join(b.abs, "nodes", nd.host, "identity"), nodeURL, nil)
		b.nodes[i] = nd
		wg.Add(1)
		sem <- struct{}{}
		go func(nd *node, tok string) {
			defer wg.Done()
			defer func() { <-sem }()
			t := time.Now()
			e, err := nd.client.Enroll(ctx, tok, enroll.EnrollInfo{Hostname: nd.host, Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: nd.roles, Version: "1.4.2"})
			must(err)
			elMu.Lock()
			enrollLat = append(enrollLat, time.Since(t))
			elMu.Unlock()
			nd.id, nd.fp = e.NodeID, e.Fingerprint
		}(nd, inv.Token)
	}
	wg.Wait()
	enrollTime := time.Since(te)

	ta := time.Now()
	var approve []apiv1.FleetActionTarget
	for _, nd := range b.nodes {
		approve = append(approve, apiv1.FleetActionTarget{ID: nd.id, Revision: 1, Fingerprint: nd.fp})
	}
	ar := c.action(apiv1.FleetAction{Action: apiv1.FleetApprove, Nodes: approve})
	approveTime := time.Since(ta)
	if ar.Failed > 0 {
		b.res.fail("bulk approve: %d failed", ar.Failed)
	}
	tp := time.Now()
	bySite := map[int][]string{}
	byGroup := map[int][]string{}
	for i, nd := range b.nodes {
		bySite[nd.site] = append(bySite[nd.site], nd.id)
		g := 2
		switch {
		case i%20 == 0:
			g = 0
		case i%2 == 0:
			g = 1
		}
		byGroup[g] = append(byGroup[g], nd.id)
		if i%11 == 0 {
			byGroup[3] = append(byGroup[3], nd.id)
		}
	}
	for s, ids := range bySite {
		c.action(apiv1.FleetAction{Action: apiv1.FleetSetSite, SiteID: b.sites[s].ID, Nodes: c.targets(ids)})
	}
	for g, ids := range byGroup {
		c.action(apiv1.FleetAction{Action: apiv1.FleetAddGroup, GroupID: b.groups[g].ID, Nodes: c.targets(ids)})
	}
	// Memberships: web-assets on every node (edges serve it), the other
	// shares on two of three nodes.
	for si, sh := range b.shares {
		var items []apiv1.ShareAssignmentItem
		for i, nd := range b.nodes {
			if si > 0 && (i+si)%3 == 2 {
				continue
			}
			items = append(items, apiv1.ShareAssignmentItem{NodeID: nd.id, Role: apiv1.ShareReceiveOnly, Path: "/srv/meridian/" + sh.Name})
		}
		c.mustDo("POST", "/api/v1/shares/"+sh.ID+"/assignments", apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment, Assign: items}, nil)
	}
	var all []string
	for _, nd := range b.nodes {
		all = append(all, nd.id)
	}
	c.action(apiv1.FleetAction{Action: apiv1.FleetRelease, Reason: "bench", Nodes: c.targets(all)})
	// A service on every site and one zone route per site (two lookups,
	// fallback to the next site).
	siteIDs := make([]string, len(b.sites))
	for i, s := range b.sites {
		siteIDs[i] = s.ID
	}
	var sv apiv1.Service
	c.mustDo("POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "cdn-web",
		Domains: []string{"cdn.bench.test"}, Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		Origin: apiv1.ServiceOrigin{ShareID: b.shares[0].ID}, Targets: apiv1.ServiceTargets{SiteIDs: siteIDs}}, &sv)
	for i, s := range b.sites {
		lk := []string{b.nodes[i].id, b.nodes[i+len(siteNames)].id}
		c.mustDo("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: s.ID,
			Hostname: strings.ToLower(siteNames[i]) + ".cdn.bench.test", EdgeDomain: "cdn.bench.test", LookupNodeIDs: lk,
			FallbackSiteID: b.sites[(i+1)%len(b.sites)].ID}, nil)
	}
	b.res.phase("setup", map[string]any{
		"enroll_total_s": round(enrollTime.Seconds()), "enroll_per_s": round(float64(*n) / enrollTime.Seconds()),
		"enroll_latency": summarize(enrollLat), "bulk_approve_ms": approveTime.Milliseconds(),
		"placement_ms": time.Since(tp).Milliseconds(), "total_s": round(time.Since(t0).Seconds())})
	b.mem("setup")
}

// ---- agents ----

func (b *bench) startAgents(ctx context.Context) {
	sem := make(chan struct{}, 32)
	var wg sync.WaitGroup
	for _, nd := range b.nodes {
		wg.Add(1)
		sem <- struct{}{}
		go func(nd *node) {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := nd.client.Refresh(ctx); err != nil {
				b.res.fail("refresh %s: %v", nd.host, err)
				return
			}
			nd.client.ControllerURL = "https://" + b.relays[nd.site].addr()
			nd.agent = control.NewAgent(nd.client, filepath.Join(b.abs, "nodes", nd.host, control.Dir), "1.4.2", nd.roles, nil)
			nd.agent.InlinePeers = *inlinePeers
			nd.agent.ShareReports = shareReports(nd.agent)
			addTelemetry(nd.agent, nd.idx, func(j int) string { return b.nodes[((j%len(b.nodes))+len(b.nodes))%len(b.nodes)].id })
			b.runAgent(ctx, nd)
		}(nd)
	}
	wg.Wait()
}

func (b *bench) runAgent(ctx context.Context, nd *node) {
	actx, cancel := context.WithCancel(ctx)
	nd.cancel, nd.done = cancel, make(chan struct{})
	go func() {
		defer close(nd.done)
		if !nd.probe {
			nd.agent.Run(actx)
			return
		}
		// Probe: one heartbeat per second without waiting, timed.
		for actx.Err() == nil {
			t := time.Now()
			ectx, ecancel := context.WithTimeout(actx, 20*time.Second)
			_, err := nd.agent.Exchange(ectx, 0)
			ecancel()
			d := time.Since(t)
			if b.sampling.Load() {
				if err != nil {
					b.rttErrs.Add(1)
				} else {
					b.rttMu.Lock()
					b.rtt = append(b.rtt, d)
					b.rttMu.Unlock()
				}
			}
			select {
			case <-actx.Done():
			case <-time.After(max(time.Second-d, 100*time.Millisecond)):
			}
		}
	}()
}

func (b *bench) stopAgents() {
	for _, nd := range b.nodes {
		if nd.cancel != nil {
			nd.cancel()
		}
	}
	for _, nd := range b.nodes {
		if nd.done != nil {
			<-nd.done
		}
	}
}

func shareReports(ag *control.Agent) func() []apiv1.ShareReport {
	return func() []apiv1.ShareReport {
		snap, ok := ag.Snapshot()
		if !ok {
			return nil
		}
		out := make([]apiv1.ShareReport, 0, len(snap.Shares))
		for _, s := range snap.Shares {
			st := apiv1.MemberActive
			if s.Paused {
				st = apiv1.MemberPaused
			}
			out = append(out, apiv1.ShareReport{ShareID: s.ShareID, MemberRevision: s.MemberRevision, State: st,
				Files: 1200, Bytes: 1200 * (5 << 19), FreeBytes: 400 << 30})
		}
		return out
	}
}

// addTelemetry reports cumulative counters like a real edge/replicator:
// edge traffic, replication, disk and links pulled from two peers.
func addTelemetry(ag *control.Agent, idx int, peer func(int) string) {
	var beats atomic.Uint64
	links := []string{peer(idx + len(siteNames)), peer(idx + 1)}
	ag.AddTelemetry(func(t *apiv1.TelemetryReport) {
		bt := beats.Add(1)
		req := bt * 40
		t.Edge = &apiv1.EdgeCounters{Requests: req, Bytes: req * 180_000, Errors: req / 400, LatencyMicros: req * 6000}
		t.Cache = &apiv1.CacheCounters{Hits: req * 8 / 10, Misses: req * 15 / 100, Bypass: req / 20, Entries: 1200, Bytes: 3 << 30}
		t.Replication = &apiv1.ReplicationCounters{Files: bt * 2, Bytes: bt * 24 << 20}
		t.Disk = &apiv1.DiskGauge{FreeBytes: 400 << 30, TotalBytes: 500 << 30}
		for _, id := range links {
			t.Links = append(t.Links, apiv1.LinkCounters{PeerID: id, Requests: bt * 12, Answered: bt * 12, Bytes: bt * 8 << 20, LatencyMicros: bt * 12 * 4000})
		}
	})
}

// ---- fleet view ----

type fleetView struct {
	online, stale, offline, unknown, inSync int
	desired                                 uint64
	conn                                    map[string]apiv1.Connectivity
}

func (b *bench) view() (fleetView, error) {
	v := fleetView{conn: map[string]apiv1.Connectivity{}}
	after := ""
	for {
		var p apiv1.Page[apiv1.NodeHealth]
		path := "/api/v1/node-health?limit=1000"
		if after != "" {
			path += "&after=" + after
		}
		if err := b.api.do("GET", path, nil, &p, nil); err != nil {
			return v, err
		}
		for _, h := range p.Items {
			v.conn[h.NodeID] = h.Connectivity
			switch h.Connectivity {
			case apiv1.ConnOnline:
				v.online++
			case apiv1.ConnStale:
				v.stale++
			case apiv1.ConnOffline:
				v.offline++
			default:
				v.unknown++
			}
			if h.InSync {
				v.inSync++
			}
			v.desired += h.DesiredRevision
		}
		if p.NextCursor == "" {
			return v, nil
		}
		after = p.NextCursor
	}
}

// waitFleet polls until cond holds, returning how long it took (and the
// worst stale count seen meanwhile).
func (b *bench) waitFleet(ctx context.Context, limit time.Duration, cond func(fleetView) bool) (time.Duration, int, bool) {
	t0 := time.Now()
	worstStale := 0
	for time.Since(t0) < limit && ctx.Err() == nil {
		v, err := b.view()
		if err == nil {
			worstStale = max(worstStale, v.stale+v.offline)
			if cond(v) {
				return time.Since(t0), worstStale, true
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return time.Since(t0), worstStale, false
}

func (b *bench) allOK(v fleetView) bool { return v.online == len(b.nodes) && v.inSync == len(b.nodes) }

// ---- phases ----

func (b *bench) connect(ctx context.Context) {
	d, _, ok := b.waitFleet(ctx, 5*time.Minute, b.allOK)
	if !ok {
		v, _ := b.view()
		b.res.fail("connect: %d/%d online, %d in sync after %v", v.online, len(b.nodes), v.inSync, d.Round(time.Second))
	}
	b.res.phase("connect", map[string]any{"all_online_in_sync_s": round(d.Seconds())})
	b.mem("connected")
}

func (b *bench) steadyState(ctx context.Context) {
	b.rttMu.Lock()
	b.rtt = nil
	b.rttMu.Unlock()
	b.rttErrs.Store(0)
	b.sampling.Store(true)
	t0 := time.Now()
	var mems []memSample
	for time.Since(t0) < *steady && ctx.Err() == nil {
		time.Sleep(5 * time.Second)
		mems = append(mems, b.mem("steady"))
	}
	b.sampling.Store(false)
	v, _ := b.view()
	b.rttMu.Lock()
	rtt := summarize(b.rtt)
	b.rttMu.Unlock()
	if v.online != len(b.nodes) {
		b.res.fail("steady: %d/%d online", v.online, len(b.nodes))
	}
	if rtt.P99 > 1000 {
		b.res.fail("steady: heartbeat p99 %.0f ms > 1000 ms", rtt.P99)
	}
	// Snapshot size as delivered: with peer sets (default) memberships
	// carry no peers; the consumer view (peers filled in from the peer
	// sets, the same size inline delivery sends) is reported beside it.
	var sizes, views []int
	var total, viewTotal int64
	for _, nd := range b.nodes {
		if s, ok := nd.agent.WireSnapshot(); ok {
			buf, _ := json.Marshal(s)
			sizes = append(sizes, len(buf))
			total += int64(len(buf))
		}
		if s, ok := nd.agent.Snapshot(); ok {
			buf, _ := json.Marshal(s)
			views = append(views, len(buf))
			viewTotal += int64(len(buf))
		}
	}
	kib := func(sizes []int, total int64) map[string]any {
		if len(sizes) == 0 {
			return map[string]any{}
		}
		slices.Sort(sizes)
		return map[string]any{"min_kib": sizes[0] >> 10, "p50_kib": sizes[len(sizes)/2] >> 10, "max_kib": sizes[len(sizes)-1] >> 10,
			"fleet_total_mib": round(float64(total) / (1 << 20))}
	}
	b.res.phase("steady", map[string]any{"heartbeat_rtt": rtt, "heartbeat_errors": b.rttErrs.Load(), "online": v.online,
		"rate_per_s": round(float64(len(b.nodes)-*probes)/25 + float64(*probes)), "rss_mib_last": mems[len(mems)-1].RSSMiB,
		"snapshot_size": kib(sizes, total), "consumer_view_size": kib(views, viewTotal)})
}

// rx sums the control response bytes every agent received.
// peerCounts are the agents' applied peer set updates (PeerSetStats).
type peerCounts struct{ full, delta, mismatch int64 }

func (b *bench) peerStats() peerCounts {
	var c peerCounts
	for _, nd := range b.nodes {
		if nd.agent != nil {
			f, d, m := nd.agent.PeerSetStats()
			c.full, c.delta, c.mismatch = c.full+f, c.delta+d, c.mismatch+m
		}
	}
	return c
}

func (c peerCounts) minus(o peerCounts) map[string]int64 {
	return map[string]int64{"full": c.full - o.full, "delta": c.delta - o.delta, "hash_mismatch": c.mismatch - o.mismatch}
}
func (b *bench) rx() int64 {
	var n int64
	for _, nd := range b.nodes {
		if nd.agent != nil {
			n += nd.agent.ReceivedBytes()
		}
	}
	return n
}

// propagate times API writes until every affected long-polling agent
// applied them.
func (b *bench) propagate(ctx context.Context) {
	outm := map[string]any{}
	site := b.sites[0]
	var siteNodes, tierNodes []*node
	for i, nd := range b.nodes {
		if nd.probe {
			continue
		}
		if nd.site == 0 {
			siteNodes = append(siteNodes, nd)
		}
		if i%20 != 0 && i%2 == 0 {
			tierNodes = append(tierNodes, nd)
		}
	}
	for round := range 3 {
		desc := fmt.Sprintf("PoP SFO r%d", round)
		lat, missing := b.timeChange(ctx, siteNodes, func() {
			var cur apiv1.Site
			b.api.mustDo("GET", "/api/v1/sites/"+site.ID, nil, &cur)
			must(b.api.do("PUT", "/api/v1/sites/"+site.ID, apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: cur.Name, Description: desc},
				nil, map[string]string{"If-Match": apiv1.ETag(cur.Revision)}))
		}, func(s apiv1.ClusterSnapshot) bool { return s.Site != nil && s.Site.Description == desc })
		outm[fmt.Sprintf("site_%d", round)] = map[string]any{"nodes": len(siteNodes), "missing": missing, "latency": lat}
		if missing > 0 {
			b.res.fail("propagate site round %d: %d nodes never applied", round, missing)
		}
	}
	grp := b.groups[1]
	for round := range 3 {
		desc := fmt.Sprintf("tier one r%d", round)
		lat, missing := b.timeChange(ctx, tierNodes, func() {
			var cur apiv1.Group
			b.api.mustDo("GET", "/api/v1/groups/"+grp.ID, nil, &cur)
			must(b.api.do("PUT", "/api/v1/groups/"+grp.ID, apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: cur.Name, Description: desc},
				nil, map[string]string{"If-Match": apiv1.ETag(cur.Revision)}))
		}, func(s apiv1.ClusterSnapshot) bool {
			for _, g := range s.Groups {
				if g.ID == grp.ID {
					return g.Description == desc
				}
			}
			return false
		})
		outm[fmt.Sprintf("group_%d", round)] = map[string]any{"nodes": len(tierNodes), "missing": missing, "latency": lat}
		if missing > 0 {
			b.res.fail("propagate group round %d: %d nodes never applied", round, missing)
		}
		if lat.P99 > 5000 {
			b.res.fail("propagate group round %d: p99 %.0f ms > 5 s", round, lat.P99)
		}
	}
	b.res.phase("propagate", outm)
}

func (b *bench) timeChange(ctx context.Context, nodes []*node, change func(), applied func(apiv1.ClusterSnapshot) bool) (dist, int) {
	var (
		mu      sync.Mutex
		lat     []time.Duration
		missing int
		wg      sync.WaitGroup
	)
	start := make(chan time.Time)
	for _, nd := range nodes {
		ch := nd.agent.Changed()
		wg.Add(1)
		go func(nd *node, ch <-chan struct{}) {
			defer wg.Done()
			t0 := <-start
			deadline := time.After(60 * time.Second)
			for {
				if s, ok := nd.agent.Snapshot(); ok && applied(s) {
					mu.Lock()
					lat = append(lat, time.Since(t0))
					mu.Unlock()
					return
				}
				select {
				case <-ch:
					ch = nd.agent.Changed()
				case <-deadline:
					mu.Lock()
					missing++
					mu.Unlock()
					return
				case <-ctx.Done():
					return
				}
			}
		}(nd, ch)
	}
	t0 := time.Now()
	change()
	for range nodes {
		start <- t0
	}
	wg.Wait()
	return summarize(lat), missing
}

// contend runs API writers against the single SQLite writer while every
// agent heartbeats; probes keep sampling heartbeat round trips.
func (b *bench) contend(ctx context.Context) {
	// Writers update groups no node belongs to: each write appends an
	// event and makes the controller rebuild every snapshot, but no
	// snapshot changes, so this measures the write path itself.
	scratch := make([]apiv1.Group, *writers)
	for i := range scratch {
		b.api.mustDo("POST", "/api/v1/groups", apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: fmt.Sprintf("bench-%d", i)}, &scratch[i])
	}
	b.rttMu.Lock()
	b.rtt = nil
	b.rttMu.Unlock()
	b.rttErrs.Store(0)
	b.sampling.Store(true)
	var (
		mu     sync.Mutex
		lat    []time.Duration
		errs   int
		wg     sync.WaitGroup
		reads  []time.Duration
		rdErrs int
	)
	stop := time.Now().Add(*contention)
	for w := range *writers {
		wg.Add(1)
		go func(g apiv1.Group) {
			defer wg.Done()
			c := b.api.clone()
			rev := g.Revision
			for k := 0; time.Now().Before(stop) && ctx.Err() == nil; k++ {
				t := time.Now()
				var got apiv1.Group
				err := c.do("PUT", "/api/v1/groups/"+g.ID, apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: g.Name, Description: strconv.Itoa(k)},
					&got, map[string]string{"If-Match": apiv1.ETag(rev)})
				d := time.Since(t)
				mu.Lock()
				if err != nil {
					errs++
					if errs <= 3 {
						log.Printf("contention write: %v", err)
					}
				} else {
					lat = append(lat, d)
					rev = got.Revision
				}
				mu.Unlock()
			}
		}(scratch[w])
	}
	// One reader paging the whole fleet view, like an open console.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for time.Now().Before(stop) && ctx.Err() == nil {
			t := time.Now()
			_, err := b.view()
			mu.Lock()
			if err != nil {
				rdErrs++
			} else {
				reads = append(reads, time.Since(t))
			}
			mu.Unlock()
			time.Sleep(time.Second)
		}
	}()
	wg.Wait()
	b.sampling.Store(false)
	b.rttMu.Lock()
	rtt := summarize(b.rtt)
	b.rttMu.Unlock()
	w := summarize(lat)
	busy := countLog(filepath.Join(b.abs, "controller.log"), "database is locked", "SQLITE_BUSY")
	if errs > 0 || busy > 0 {
		b.res.fail("contention: %d write errors, %d busy log lines", errs, busy)
	}
	if w.P99 > 2000 {
		b.res.fail("contention: write p99 %.0f ms > 2 s", w.P99)
	}
	b.res.phase("contention", map[string]any{"writers": *writers, "writes": w.N, "writes_per_s": round(float64(w.N) / contention.Seconds()),
		"write_latency": w, "write_errors": errs, "fleet_page_latency": summarize(reads), "fleet_page_errors": rdErrs,
		"heartbeat_rtt": rtt, "heartbeat_errors": b.rttErrs.Load(), "busy_log_lines": busy})
	b.mem("contention")
}

// partition blackholes one site's relay.
func (b *bench) partition(ctx context.Context) {
	si := slices.Index(siteNames, *partSite)
	if si < 0 {
		b.res.fail("unknown partition site %s", *partSite)
		return
	}
	in := map[string]bool{}
	for _, nd := range b.nodes {
		if nd.site == si {
			in[nd.id] = true
		}
	}
	before, _ := b.view()
	rx0, ps0 := b.rx(), b.peerStats()
	b.relays[si].block(true)
	t0 := time.Now()
	staleAll, _, ok := b.waitFleet(ctx, 3*time.Minute, func(v fleetView) bool {
		for id := range in {
			if v.conn[id] == apiv1.ConnOnline {
				return false
			}
		}
		return true
	})
	if !ok {
		b.res.fail("partition: %s nodes not all stale after %v", *partSite, staleAll.Round(time.Second))
	}
	v, _ := b.view()
	othersOnline := 0
	for id, c := range v.conn {
		if !in[id] && c == apiv1.ConnOnline {
			othersOnline++
		}
	}
	if othersOnline != len(b.nodes)-len(in) {
		b.res.fail("partition: only %d/%d nodes outside %s online", othersOnline, len(b.nodes)-len(in), *partSite)
	}
	// Agents in the partition keep their snapshot and report disconnected.
	kept, disconnected := 0, 0
	for _, nd := range b.nodes {
		if in[nd.id] {
			if _, ok := nd.agent.Snapshot(); ok {
				kept++
			}
			if !nd.agent.Status().Connected {
				disconnected++
			}
		}
	}
	outm := map[string]any{"site": *partSite, "nodes": len(in), "all_stale_s": round(staleAll.Seconds()), "others_online": othersOnline,
		"snapshots_kept": kept, "agents_report_disconnected": disconnected}
	if *offline {
		_, _, ok := b.waitFleet(ctx, 8*time.Minute, func(v fleetView) bool {
			for id := range in {
				if v.conn[id] != apiv1.ConnOffline {
					return false
				}
			}
			return true
		})
		if !ok {
			b.res.fail("partition: %s nodes not offline", *partSite)
		}
		outm["all_offline_s"] = round(time.Since(t0).Seconds())
		time.Sleep(3 * time.Second) // let the offline reconcile publish
		v2, _ := b.view()
		outm["snapshot_revisions_bumped_by_offline"] = v2.desired - before.desired
		outm["control_received_mib_by_offline"] = round(float64(b.rx()-rx0) / (1 << 20))
	}
	b.relays[si].block(false)
	heal, _, ok := b.waitFleet(ctx, 3*time.Minute, b.allOK)
	if !ok {
		b.res.fail("partition heal: fleet not online and in sync after %v", heal.Round(time.Second))
	}
	after, _ := b.view()
	outm["heal_all_online_in_sync_s"] = round(heal.Seconds())
	outm["snapshot_revisions_bumped_total"] = after.desired - before.desired
	// Everything agents downloaded meanwhile (snapshots and peer sets).
	outm["control_received_mib"] = round(float64(b.rx()-rx0) / (1 << 20))
	outm["peer_set_updates"] = b.peerStats().minus(ps0)
	outm["partitioned_s"] = round(time.Since(t0).Seconds() - heal.Seconds())
	b.res.phase("partition", outm)
	b.mem("partition")
}

// crash stops the controller with sig, keeps it down for down, restarts
// it on the same data dir and waits for the fleet to recover.
func (b *bench) crash(ctx context.Context, name string, sig syscall.Signal, down time.Duration) {
	before, _ := b.view()
	rx0, ps0 := b.rx(), b.peerStats()
	oldBoot := b.nodes[0].agent.Status().ControllerBoot
	t0 := time.Now()
	err := b.stopController(sig)
	exit := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		exit = ee.ExitCode()
	}
	if sig == syscall.SIGTERM && err != nil {
		b.res.fail("%s: controller exit %v", name, err)
	}
	time.Sleep(down)
	kept, connected := 0, 0
	for _, nd := range b.nodes {
		if _, ok := nd.agent.Snapshot(); ok {
			kept++
		}
		if nd.agent.Status().Connected {
			connected++
		}
	}
	if kept != len(b.nodes) {
		b.res.fail("%s: only %d/%d agents kept their snapshot", name, kept, len(b.nodes))
	}
	tr := time.Now()
	b.startController()
	healthy := time.Since(tr)
	// Reconnected: every agent got an answer from the new controller boot.
	// The controller shows persisted state at once, so its view alone
	// proves nothing; watch it meanwhile for nodes flagged stale.
	var reconn []time.Duration
	seen := map[*node]bool{}
	worstStale := 0
	for len(seen) < len(b.nodes) && time.Since(tr) < 4*time.Minute && ctx.Err() == nil {
		for _, nd := range b.nodes {
			if st := nd.agent.Status(); !seen[nd] && st.ControllerBoot != oldBoot && st.ControllerBoot != "" {
				seen[nd] = true
				reconn = append(reconn, time.Since(tr))
			}
		}
		if v, err := b.view(); err == nil {
			worstStale = max(worstStale, v.stale+v.offline)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(seen) < len(b.nodes) {
		b.res.fail("%s: only %d/%d agents reached the restarted controller", name, len(seen), len(b.nodes))
	}
	rec, ws, ok := b.waitFleet(ctx, 4*time.Minute, b.allOK)
	worstStale = max(worstStale, ws)
	if !ok {
		v, _ := b.view()
		b.res.fail("%s: %d/%d online, %d in sync after %v", name, v.online, len(b.nodes), v.inSync, rec.Round(time.Second))
	}
	after, _ := b.view()
	if worstStale > 0 {
		b.res.fail("%s: %d nodes flagged stale/offline after the restart", name, worstStale)
	}
	b.res.phase(name, map[string]any{"signal": sig.String(), "exit_code": exit, "down_s": round(time.Since(t0).Seconds() - time.Since(tr).Seconds()),
		"snapshots_kept": kept, "agents_connected_while_down": connected, "controller_healthy_after_start_ms": healthy.Milliseconds(),
		"agents_reconnected": summarize(reconn), "all_online_in_sync_after_start_s": round(time.Since(tr).Seconds()), "worst_stale_or_offline": worstStale,
		"snapshot_revisions_bumped": after.desired - before.desired, "control_received_mib": round(float64(b.rx()-rx0) / (1 << 20)),
		"peer_set_updates": b.peerStats().minus(ps0)})
	b.mem(name)
}

// ---- relay ----

// relay forwards TCP connections to target; blocked, it closes live
// connections and blackholes new ones (accepted, never answered), like a
// lost route.
type relay struct {
	ln      net.Listener
	target  string
	blocked atomic.Bool
	mu      sync.Mutex
	conns   map[net.Conn]bool
}

func newRelay(target string) (*relay, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r := &relay{ln: ln, target: target, conns: map[net.Conn]bool{}}
	go r.serve()
	return r, nil
}

func (r *relay) addr() string { return r.ln.Addr().String() }

func (r *relay) track(c net.Conn, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if on {
		r.conns[c] = true
	} else {
		delete(r.conns, c)
	}
}

func (r *relay) block(on bool) {
	r.blocked.Store(on)
	r.mu.Lock()
	defer r.mu.Unlock()
	for c := range r.conns {
		c.Close()
	}
}

func (r *relay) serve() {
	for {
		c, err := r.ln.Accept()
		if err != nil {
			return
		}
		r.track(c, true)
		go func() {
			defer func() { c.Close(); r.track(c, false) }()
			if r.blocked.Load() {
				io.Copy(io.Discard, c) // blackhole until unblocked (block closes it)
				return
			}
			up, err := net.DialTimeout("tcp", r.target, 5*time.Second)
			if err != nil {
				return
			}
			r.track(up, true)
			defer func() { up.Close(); r.track(up, false) }()
			done := make(chan struct{}, 2)
			go func() { io.Copy(up, c); done <- struct{}{} }()
			go func() { io.Copy(c, up); done <- struct{}{} }()
			<-done
		}()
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
	return &client{base: base, hc: &http.Client{Jar: jar, Timeout: 2 * time.Minute}}
}

// clone shares the session but not the connection pool.
func (c *client) clone() *client {
	return &client{base: c.base, csrf: c.csrf, hc: &http.Client{Jar: c.hc.Jar, Timeout: c.hc.Timeout, Transport: &http.Transport{}}}
}

func (c *client) do(method, path string, body, out any, hdr map[string]string) error {
	var rd io.Reader
	if body != nil {
		buf, _ := json.Marshal(body)
		rd = bytes.NewReader(buf)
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
	buf, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, buf)
	}
	if out != nil && len(buf) > 0 {
		return json.Unmarshal(buf, out)
	}
	return nil
}

func (c *client) mustDo(method, path string, body, out any) { must(c.do(method, path, body, out, nil)) }

// targets returns ids at their current revisions.
func (c *client) targets(ids []string) []apiv1.FleetActionTarget {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var outt []apiv1.FleetActionTarget
	after := ""
	for {
		var p apiv1.FleetPage
		path := "/api/v1/fleet?limit=1000&membership=approved"
		if after != "" {
			path += "&after=" + after
		}
		must(c.do("GET", path, nil, &p, nil))
		for _, it := range p.Items {
			if want[it.Node.ID] {
				outt = append(outt, apiv1.FleetActionTarget{ID: it.Node.ID, Revision: it.Node.Revision})
			}
		}
		if p.NextCursor == "" {
			return outt
		}
		after = p.NextCursor
	}
}

func (c *client) action(a apiv1.FleetAction) apiv1.FleetActionResult {
	a.Schema = apiv1.SchemaFleetAction
	var res apiv1.FleetActionResult
	if len(a.Nodes) == 0 {
		return res
	}
	c.mustDo("POST", "/api/v1/fleet/actions", a, &res)
	for _, it := range res.Items {
		if !it.OK {
			log.Printf("%s %s: %s", a.Action, it.ID, it.Error.Message)
			break
		}
	}
	return res
}

// ---- helpers ----

func countLog(path string, subs ...string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	nn := 0
	for _, line := range strings.Split(string(raw), "\n") {
		for _, s := range subs {
			if strings.Contains(line, s) {
				nn++
				break
			}
		}
	}
	return nn
}

func waitHealthy(base string) {
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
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

func round(v float64) float64 { return math.Round(v*100) / 100 }

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

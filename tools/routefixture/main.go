// Command routefixture starts an isolated cluster for browser testing the
// Delivery console (card 17): a controller and five node processes, all
// `eridian run` with real enrollment, control streams, replication,
// lookups and edges on 127.0.0.1:
//
//	SFO  sfo-edge-01  agent+edge  share source (read_write), delivery released
//	SFO  sfo-edge-02  agent+edge  replica (receive_only), delivery HELD
//	LAX  lax-edge-01  agent+edge  replica (receive_only), delivery released
//	SFO  sfo-lookup-01, sfo-lookup-02  lookup only
//
// The share "web-assets" holds a small site. Nothing is published: the
// console is used to publish the share, create a zone with lookup hosts
// and test URLs (-publish does both through the API instead). Nothing
// leaves 127.0.0.1.
//
//	go run ./tools/routefixture -dir .fixture/route
//
// With -dns the zones also manage their DNS records (v41) through a mock
// DNS provider (internal/acmedns/dnstest): every node gets a public
// address, the web zone starts with one conflicting record, the media
// zone (-proxy) takes existing records over and a LAX zone stays unmanaged.
//
//	go run ./tools/routefixture -dir .fixture/route -proxy -dns
//
// With -cachesync the proxy service syncs its cache between edges (v42):
// an extra edge without the agent role shows the draft preview warning and
// a background loop fills and reads objects so the sync counters move.
//
//	go run ./tools/routefixture -dir .fixture/route -cachesync
//
// With -cacheshare the proxy service saves its cache to the share
// "media-cache" (v43): sfo-edge-01 and lax-edge-01 are writing members,
// sfo-edge-02 receives only and lax-edge-02 (edge without the agent role)
// is no member, so the draft preview shows cache.share warnings. A
// background loop fills objects on one edge and reads them on the other
// once the share replicated them, so the share counters move.
//
//	go run ./tools/routefixture -dir .fixture/route -cacheshare
//
// With -geo the web service also gets a global zone (v44,
// global.cdn.route.test) and the controller downloads a tiny generated IP
// geolocation database from a local server (203.0.113.0/24 Frankfurt,
// 198.51.100.0/24 Tokyo, 192.0.2.0/24 Los Angeles; for country rules also
// 127.0.1.0/24 DE and 127.0.2.0/24 FR), so route tests with a
// client IP or location show the nearest-site decision.
//
//	go run ./tools/routefixture -dir .fixture/route -proxy -geo
//
// It prints the console URL and owner credentials, then runs until killed.
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/auth"
	"eridian/internal/cli"
	"eridian/internal/config"
	"eridian/internal/geoip/mmdbtest"
	"eridian/internal/lifecycle"
	"eridian/internal/roles/controller"
)

var (
	dir        = flag.String("dir", ".fixture/route", "fixture directory (wiped first)")
	host       = flag.String("host", "127.0.0.1", "listen host for every listener")
	base       = flag.Int("port", 7490, "first port; the fixture uses 16 consecutive ports")
	email      = flag.String("email", "owner@route.test", "owner email")
	password   = flag.String("password", "route-fixture-password", "owner password (fixture only)")
	publish    = flag.Bool("publish", false, "also publish the share and create the SFO zone through the API")
	proxy      = flag.Bool("proxy", false, "also run a local HTTP origin and publish proxy service \"media\" (media.route.test, edge cache 60s) to SFO and LAX; allows 127.0.0.0/8 origins")
	dnsFlag    = flag.Bool("dns", false, "also manage zone DNS records through a mock DNS provider (zone route.test; implies -publish): node public addresses, two DNS providers and one conflicting record")
	cacheSync  = flag.Bool("cachesync", false, "also turn cache sync (push on fill) on for the proxy service (implies -proxy), add lax-edge-02 without the agent role and keep the edges filling and reading objects so the sync counters move")
	cacheShare = flag.Bool("cacheshare", false, "also save the proxy service's cache to share \"media-cache\" (implies -proxy; origin max-age 600 s): two writing member edges, one receive-only, lax-edge-02 not a member, and a loop that fills objects on one edge and reads them from the share on the other")
	geoFlag    = flag.Bool("geo", false, "also create a global zone (global.cdn.route.test) for the web service and serve a tiny generated IP geolocation database from 127.0.0.1 for the controller to download (implies -publish)")
)

type node struct {
	name, site string
	roles      []string
	shareRole  apiv1.ShareRole // "" = no share membership
	release    bool
	cfg, data  string
	id, fp     string
}

func main() {
	flag.Parse()
	if *cacheSync || *cacheShare {
		*proxy = true
	}
	if *geoFlag {
		*publish = true
	}
	if *nsFlag {
		*dnsFlag = true
		installResolver() // before the controller starts (card D6)
	}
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
	originNets := []string{}
	if *proxy {
		originNets = []string{"127.0.0.0/8"}
	}

	ctlCfg := filepath.Join(abs, "controller.json")
	writeJSON(ctlCfg, map[string]any{
		"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": filepath.Join(abs, "controller"),
		"log": map[string]string{"level": "warn"},
		"controller": map[string]any{"listen": apiAddr, "node_listen": nodeAddr, "public_url": "http://" + apiAddr,
			"allow_origin_networks": originNets},
	})
	nodes := []*node{
		{name: "sfo-edge-01", site: "SFO", roles: []string{"agent", "edge"}, shareRole: apiv1.ShareReadWrite, release: true},
		{name: "sfo-edge-02", site: "SFO", roles: []string{"agent", "edge"}, shareRole: apiv1.ShareReceiveOnly},
		{name: "lax-edge-01", site: "LAX", roles: []string{"agent", "edge"}, shareRole: apiv1.ShareReceiveOnly, release: true},
		{name: "sfo-lookup-01", site: "SFO", roles: []string{"lookup"}},
		{name: "sfo-lookup-02", site: "SFO", roles: []string{"lookup"}},
	}
	if *cacheSync || *cacheShare {
		// No agent role, so no peer listener: the draft preview warns that
		// this edge takes no part in cache sync. Appended: the lookups keep
		// their indexes.
		nodes = append(nodes, &node{name: "lax-edge-02", site: "LAX", roles: []string{"edge"}, release: true})
	}
	listens := map[string]string{}
	for _, n := range nodes {
		n.data = filepath.Join(abs, n.name)
		cfg := map[string]any{"schema": "eridian.config/v1", "roles": n.roles, "data_dir": n.data,
			"log": map[string]string{"level": "warn"}, "controller_url": "https://" + nodeAddr, "shutdown_timeout": "5s"}
		if slices.Contains(n.roles, "agent") {
			cfg["agent"] = map[string]any{"listen": next(), "scan_interval": "10s"}
		}
		listens[n.name] = next()
		if slices.Contains(n.roles, "edge") {
			cfg["edge"] = map[string]any{"listen": listens[n.name], "allow_origin_networks": originNets}
		} else {
			cfg["lookup"] = map[string]any{"listen": listens[n.name]}
		}
		n.cfg = filepath.Join(abs, n.name+".json")
		writeJSON(n.cfg, cfg)
	}

	// The site the share source serves.
	src := filepath.Join(abs, "sfo-edge-01-share")
	files := map[string]string{
		"index.html":         "<!doctype html><title>Eridian fixture</title><h1>Hello from the edge</h1>\n",
		"assets/app.css":     "body { font-family: sans-serif; }\n",
		"assets/logo.svg":    `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><circle cx="5" cy="5" r="4"/></svg>` + "\n",
		"downloads/big.bin":  strings.Repeat("eridian fixture payload\n", 100_000), // ~2.4 MiB: the route test reads 1 MiB
		"docs/index.html":    "<h1>Docs</h1>\n",
		"docs/guide.txt":     "Route tests show the lookup's decision and the edge's answer.\n",
		"releases/v1/readme": "v1\n",
	}
	old := time.Now().Add(-time.Minute)
	for p, body := range files {
		f := filepath.Join(src, filepath.FromSlash(p))
		must(os.MkdirAll(filepath.Dir(f), 0o755))
		must(os.WriteFile(f, []byte(body), 0o644))
		must(os.Chtimes(f, old, old))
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
	var mock *dnstest.Server
	if *dnsFlag {
		// The controller runs in-process (the real services) so the DNS
		// provider adapters can point at the mock APIs.
		*publish = true
		mock = dnstest.New(tb{}, "route.test", "example.net")
		cfg, err := config.Load(ctlCfg, nil)
		must(err)
		logf, err := os.Create(filepath.Join(abs, "controller.log"))
		must(err)
		logger := slog.New(slog.NewTextHandler(logf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		svcs := controller.ServicesExtra(cfg, logger, controller.Extras{ACMEDNSEndpoints: mock.Endpoints()})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer logf.Close()
			if err := (&lifecycle.Group{Logger: logger, ShutdownTimeout: 10 * time.Second}).Run(ctx, svcs...); err != nil && ctx.Err() == nil {
				log.Printf("controller exited: %v (see controller.log)", err)
			}
		}()
	} else {
		runProc("controller", ctlCfg)
	}

	apiURL := "http://" + apiAddr
	waitHealthy(apiURL)
	c := newClient(apiURL)
	token, err := os.ReadFile(filepath.Join(abs, "controller", "controller", auth.TokenFileName))
	must(err)
	var sess apiv1.Session
	c.mustDo("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: *email, DisplayName: "Route Owner", Password: *password}, &sess)
	c.csrf = sess.CSRFToken
	finishSetup(c)

	sites := map[string]apiv1.Site{}
	for _, s := range []string{"SFO", "LAX"} {
		var site apiv1.Site
		c.mustDo("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: s, Description: "PoP " + s}, &site)
		sites[s] = site
	}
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
		must(c.do("POST", "/api/v1/nodes/"+n.id+"/assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment,
			SiteID: sites[n.site].ID, GroupIDs: []string{}}, &ni, map[string]string{"If-Match": apiv1.ETag(ni.Revision)}))
		if n.release {
			must(c.do("POST", "/api/v1/nodes/"+n.id+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive,
				Reason: "fixture"}, &ni, map[string]string{"If-Match": apiv1.ETag(ni.Revision)}))
		}
		runProc(n.name, n.cfg)
	}

	var sh apiv1.Share
	c.mustDo("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web-assets",
		Description: "Static site replicated to every edge"}, &sh)
	for _, n := range nodes {
		if n.shareRole == "" {
			continue
		}
		path := src
		if n.shareRole != apiv1.ShareReadWrite {
			path = filepath.Join(abs, n.name+"-share")
		}
		c.mustDo("PUT", "/api/v1/shares/"+sh.ID+"/members/"+n.id, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
			Role: n.shareRole, Path: path}, nil)
	}
	// A second share that is replicated but never published.
	var other apiv1.Share
	c.mustDo("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "backups"}, &other)
	// -dns: a public address for every node, two DNS providers on the mock
	// (only one covers route.test) and one record that already holds
	// another value, so the web zone starts with a conflict.
	zoneDNS := func(bool) *apiv1.ZoneDNS { return nil }
	registrar := "" // -nameservers: the fake registrar's address
	if mock != nil {
		for i, n := range nodes {
			role := apiv1.ReachRoleEdgeHTTP
			if !slices.Contains(n.roles, "edge") {
				role = apiv1.ReachRoleLookupHTTP
			}
			must(c.do("PUT", "/api/v1/nodes/"+n.id+"/reach", apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest,
				Addresses: []apiv1.ReachAddress{{Role: role, LAN: listens[n.name], Public: fmt.Sprintf("203.0.113.%d:80", 11+i)}}}, nil, nil))
		}
		provider := func(kind apiv1.DNSProviderKind, name string, zones ...string) apiv1.DNSProvider {
			d, _ := json.Marshal(mock.Credential(string(kind)))
			var cred apiv1.StoredCredential
			c.mustDo("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns." + string(kind),
				Name: name + " DNS", Data: d, CredentialReauth: apiv1.CredentialReauth{Password: *password}}, &cred)
			var p apiv1.DNSProvider
			c.mustDo("POST", "/api/v1/dns-providers", apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: name, Kind: kind,
				AuthRef: cred.ID, Zones: zones, Nameservers: []string{mock.DNSAddr()}}, &p)
			if err := c.do("POST", "/api/v1/dns-providers/"+p.ID+"/test", nil, &p, nil); err != nil {
				log.Printf("test DNS provider %s: %v", name, err)
			}
			return p
		}
		cf := provider(apiv1.DNSCloudflare, "cloudflare-route", "route.test")
		provider(apiv1.DNSRoute53, "route53-other", "example.net")
		mock.SetAddress("sfo-edge-02.cdn.route.test", "A", "198.51.100.7")
		zoneDNS = func(adopt bool) *apiv1.ZoneDNS { return &apiv1.ZoneDNS{ProviderID: cf.ID, Adopt: adopt} }
		if *nsFlag {
			provider(apiv1.DNSCloudflare, "cloudflare-legacy", "example.net")
			registrar = setupNameservers(c, nodes, listens, next, mock, cf)
		}
	}
	if *proxy {
		originAddr := next()
		maxAge := 60
		if *cacheShare {
			// Long enough for a fill to replicate through the share and still be fresh.
			maxAge = 600
		}
		startOrigin(originAddr, maxAge)
		cache := &apiv1.CachePolicy{DefaultTTLSeconds: 60}
		if *cacheSync {
			// The origin's max-age is 60 s: sync entries with 30 s left.
			cache.Sync = &apiv1.CacheSync{Mode: apiv1.CacheSyncPush, MinTTLSeconds: 30}
		}
		if *cacheShare {
			var cs apiv1.Share
			c.mustDo("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "media-cache",
				Description: "Edge cache of the media service"}, &cs)
			for _, n := range nodes {
				if n.shareRole == "" {
					continue // lookups and lax-edge-02 (no agent role) are no members
				}
				role := apiv1.ShareReadWrite
				if n.name == "sfo-edge-02" {
					role = apiv1.ShareReceiveOnly // reads the share, never writes: a preview warning
				}
				c.mustDo("PUT", "/api/v1/shares/"+cs.ID+"/members/"+n.id, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
					Role: role, Path: filepath.Join(abs, n.name+"-cache")}, nil)
			}
			cache.Share = &apiv1.CacheShare{ShareID: cs.ID}
		}
		var sv apiv1.Service
		c.mustDo("POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "media", Domains: []string{"media.route.test"},
			Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Cache: cache,
			Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{
				{Name: "local-origin", Kind: apiv1.EndpointUpstream, URL: "http://" + originAddr}}},
			Targets: apiv1.ServiceTargets{SiteIDs: []string{sites["SFO"].ID, sites["LAX"].ID}}}, &sv)
		// Its own edge domain: edge host names are per node, and the share
		// zone's cdn.route.test hosts already route "/" to the web service.
		var z apiv1.ZoneRoute
		c.mustDo("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: sites["SFO"].ID,
			Hostname: "media.sfo.route.test", EdgeDomain: "media-cdn.route.test", LookupNodeIDs: []string{nodes[3].id, nodes[4].id},
			FallbackSiteID: sites["LAX"].ID, DNS: zoneDNS(true)}, &z)
		log.Printf("proxy service %s (origin http://%s), zone %s", sv.ID, originAddr, z.ID)
	}

	if *publish {
		var sv apiv1.Service
		c.mustDo("POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "web", Domains: []string{"www.route.test"},
			Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: sh.ID},
			Targets: apiv1.ServiceTargets{SiteIDs: []string{sites["SFO"].ID, sites["LAX"].ID}}, IndexDocument: "index.html"}, &sv)
		var z apiv1.ZoneRoute
		c.mustDo("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: sites["SFO"].ID,
			Hostname: "sfo.cdn.route.test", EdgeDomain: "cdn.route.test", LookupNodeIDs: []string{nodes[3].id, nodes[4].id},
			FallbackSiteID: sites["LAX"].ID, DNS: zoneDNS(false)}, &z)
		log.Printf("published service %s and zone %s", sv.ID, z.ID)
		if mock != nil {
			// A second zone whose DNS stays with the operator (not managed).
			var lax apiv1.ZoneRoute
			c.mustDo("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: sites["LAX"].ID,
				Hostname: "lax.cdn.route.test", EdgeDomain: "cdn.route.test", LookupNodeIDs: []string{}, FallbackSiteID: sites["SFO"].ID}, &lax)
		}
		if *geoFlag {
			// The controller accepts plain http only from 127.0.0.1, whatever -host is.
			geoAddr := fmt.Sprintf("127.0.0.1:%d", port)
			port++
			startGeoDB(geoAddr)
			tmpl, _ := json.Marshal("http://" + geoAddr + "/dbip-city-lite-{year}-{month}.mmdb.gz")
			// PUT replaces every value: carry the current ones over.
			var cur struct {
				Current apiv1.SettingsDocument `json:"current"`
			}
			c.mustDo("GET", "/api/v1/settings/cluster", nil, &cur)
			vals := map[string]json.RawMessage{"geoip.url_template": tmpl}
			for k, v := range cur.Current.Values {
				if _, ok := vals[k]; !ok {
					vals[k] = v
				}
			}
			var hdr map[string]string
			if cur.Current.Revision > 0 {
				hdr = map[string]string{"If-Match": apiv1.ETag(cur.Current.Revision)}
			}
			must(c.do("PUT", "/api/v1/settings/cluster", apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument, Scope: apiv1.SettingsScopeCluster,
				Values: vals, Note: "fixture: local geolocation database"}, nil, hdr))
			var g apiv1.ZoneRoute
			c.mustDo("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, Scope: apiv1.ZoneScopeGlobal,
				Hostname: "global.cdn.route.test", EdgeDomain: "cdn.route.test", LookupNodeIDs: []string{nodes[3].id, nodes[4].id}}, &g)
			log.Printf("global zone %s, geolocation database at http://%s", g.ID, geoAddr)
		}
	}

	fmt.Printf("\nRoute fixture ready.\n  console:  %s/delivery\n  owner:    %s / %s\n", apiURL, *email, *password)
	for _, n := range nodes {
		fmt.Printf("  %-14s %-5s %-12s %s  %s\n", n.name, n.site, strings.Join(n.roles, "+"), listens[n.name], n.id)
	}
	fmt.Printf("  share web-assets: source %s (replicas fill in within ~30s)\n  logs: %s/*.log\n", src, abs)
	if mock != nil {
		fmt.Printf("  dns: mock provider APIs %s (zones route.test, example.net); sfo-edge-02.cdn.route.test A 198.51.100.7 is a conflict\n", mock.Endpoints().Cloudflare)
	}
	if *cacheSync {
		fmt.Printf("  cache sync: media pushes fills between its edges; sfo-edge-01 and lax-edge-01 fill and read /sync/object-N.txt every few seconds\n")
		go syncTraffic(ctx, [2]string{listens["sfo-edge-01"], listens["lax-edge-01"]})
	}
	if *cacheShare {
		fmt.Printf("  cache to share: media saves fills to share media-cache; sfo-edge-01 and lax-edge-01 fill /share/object-N.txt and read each other's objects from the share ~40 s later\n")
		go shareTraffic(ctx, [2]string{listens["sfo-edge-01"], listens["lax-edge-01"]})
	}
	if registrar != "" {
		fmt.Printf("  nameservers: DNS console %s/dns; registrar: curl -X POST 'http://%s/registrar?domain=example.net&ns=ns1.eridian-demo.test,ns2.eridian-demo.test'\n", apiURL, registrar)
	}
	<-ctx.Done()
	wg.Wait()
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
	if err := c.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Route fixture"}, &w, ifMatch()); err != nil {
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

// startOrigin serves a tiny upstream for the proxy service (-proxy): every
// path answers a small text body with an ETag and max-age=maxAge, so edges
// cache it (X-Cache MISS, then HIT) and revalidate after a purge.
func startOrigin(addr string, maxAge int) {
	var hits sync.Map
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		n, _ := hits.LoadOrStore(r.URL.Path, new(atomic.Int64))
		body := fmt.Sprintf("origin copy of %s (origin request %d)\n", r.URL.Path, n.(*atomic.Int64).Add(1))
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", maxAge))
		w.Header().Set("ETag", fmt.Sprintf("%q", "v1-"+r.URL.Path))
		io.WriteString(w, body)
	})
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("origin: %v", err)
		}
	}()
}

// startGeoDB serves a tiny generated IP geolocation database (-geo): any
// path answers the gzipped MMDB, like DB-IP's monthly download.
func startGeoDB(addr string) {
	db, err := mmdbtest.Build(24, uint64(time.Now().Add(-48*time.Hour).Unix()),
		mmdbtest.City{Prefix: "203.0.113.0/24", Country: "DE", City: "Frankfurt", Latitude: 50.11, Longitude: 8.68},
		mmdbtest.City{Prefix: "198.51.100.0/24", Country: "JP", City: "Tokyo", Latitude: 35.68, Longitude: 139.69},
		mmdbtest.City{Prefix: "192.0.2.0/24", Country: "US", City: "Los Angeles", Latitude: 34.05, Longitude: -118.24},
		// Source addresses a client on this host can use (curl --interface),
		// to try country rules (contract v47) without coordinates.
		mmdbtest.City{Prefix: "127.0.1.0/24", Country: "DE"}, mmdbtest.City{Prefix: "127.0.2.0/24", Country: "FR"})
	must(err)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, err = zw.Write(db)
	must(err)
	must(zw.Close())
	srv := &http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.Write(gz.Bytes())
	})}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("geo database server: %v", err)
		}
	}()
}

// tb lets the mock DNS provider (dnstest) run outside go test.
type tb struct{}

func (tb) Helper()           {}
func (tb) Cleanup(func())    {}
func (tb) Fatal(args ...any) { log.Fatal(args...) }

// syncTraffic keeps the cache sync counters moving (-cachesync): every
// few seconds one edge fills a new object from the origin (it announces
// the fill to its peers) and, once the other edge pulled it, that edge
// serves it twice from the synced entry (peer hits). The filling edge
// alternates. sfo-edge-02 is a peer too but its delivery is held, so
// announcements to it count as dropped.
func syncTraffic(ctx context.Context, edges [2]string) {
	hc := &http.Client{Timeout: 10 * time.Second}
	get := func(addr, path string) {
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+path, nil)
		req.Host = "media.route.test"
		res, err := hc.Do(req)
		if err != nil {
			return
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	wait := func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	for i := 0; wait(4 * time.Second); i++ {
		path := fmt.Sprintf("/sync/object-%04d.txt", i)
		get(edges[i%2], path)
		if !wait(2 * time.Second) {
			return
		}
		get(edges[(i+1)%2], path)
		get(edges[(i+1)%2], path)
	}
}

// shareTraffic keeps the cache to share counters moving (-cacheshare):
// every few seconds one edge fills a new object from the origin and
// writes it into the share; about 40 s later, once the share replicated
// it, the other edge reads it twice (a miss served from its share copy,
// then a share hit). The filling edge alternates.
func shareTraffic(ctx context.Context, edges [2]string) {
	hc := &http.Client{Timeout: 10 * time.Second}
	get := func(addr, path string) {
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+path, nil)
		req.Host = "media.route.test"
		res, err := hc.Do(req)
		if err != nil {
			return
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	const lag = 8 // rounds of 5 s
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
		get(edges[i%2], fmt.Sprintf("/share/object-%04d.txt", i))
		if j := i - lag; j >= 0 {
			path := fmt.Sprintf("/share/object-%04d.txt", j)
			get(edges[(j+1)%2], path)
			get(edges[(j+1)%2], path)
		}
	}
}

// Package edge wires the edge role: it serves explicitly published content
// (internal/publish) from local share replicas. Replication alone never
// publishes anything.
package edge

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/control"
	"eridian/internal/geoip"
	"eridian/internal/httpapi"
	"eridian/internal/lifecycle"
	"eridian/internal/listenslot"
	"eridian/internal/nodesettings"
	"eridian/internal/publish"
	"eridian/internal/routing"
)

// Services returns the edge's lifecycle services: "edge.http" on
// edge.listen and "edge.https" on edge.tls_listen. ctl supplies the
// published services (snapshot) and freshness, and receives the in-flight
// count for draining; shares resolves local share folders (nil when the
// process has no agent role: nothing is served). lookups, when set, is the
// agent peer listener's lookup endpoint (card 13); it reports this edge's
// load and serving state. cacheSync, when set (agent role with a peer
// listener), is cache sync between edges (v42). colo, when set (the node
// also runs the lookup role), sends the lookup's zone hostnames to it on
// these listeners. geo is the process's IP geolocation database, for
// country rules (contract v47).
func Services(cfg *config.Config, ctl *control.Agent, shares publish.LocalShares, lookups *routing.EdgeServer, cacheSync *publish.CacheSync, colo *routing.Colocated, geo *geoip.Node, log *slog.Logger, ap *nodesettings.Applier) []lifecycle.Service {
	e := &publish.Edge{Snapshots: ctl, Shares: shares, Log: log.With("component", "publish"),
		LastContact: func() time.Time { return ctl.Status().LastContact }, Grace: ctl.InDrainGrace, Countries: geo}
	ctl.InFlight = e.InFlight
	// Access logs (contract v47): on this disk only; the controller reads
	// them over the control connection.
	e.Logs = publish.NewAccessLogs(filepath.Join(cfg.DataDir, "edge", "logs"), ctl, log.With("component", "access_log"))
	ctl.EdgeLogs = e.Logs
	// Per-service usage counters go out in heartbeats (customer metering).
	ctl.Usage = e.Usage
	// Which edge features this build has (contract v47).
	ctl.EdgeReport = e.Report
	// Request, latency and cache counters for fleet telemetry (card 35).
	ctl.AddTelemetry(func(t *apiv1.TelemetryReport) {
		ec, cc := e.Telemetry()
		t.Edge, t.Cache = &ec, cc
	})
	if lookups != nil {
		lookups.Load, lookups.Capacity = e, cfg.Edge.CapacityBytesPerSecond
	}
	// Proxy origins (card 26): upstream and object-storage endpoints with
	// a local disk cache, restricted to public addresses plus the
	// configured networks; credentials come from local files only.
	allow, _ := apiv1.ParseOriginNetworks(cfg.Edge.AllowOriginNetworks) // validated by config.Load
	creds := map[string]string{}
	for _, c := range cfg.Edge.OriginCredentials {
		creds[c.Name] = c.File
	}
	proxy := &publish.Proxy{Dir: filepath.Join(cfg.DataDir, "edge", "cache"), MaxBytes: cfg.Edge.CacheMaxBytes,
		Allow: allow, Credentials: creds, Snapshots: ctl, Log: log.With("component", "proxy")}
	e.Proxy = proxy
	if ap != nil {
		// Card ST3: delivered node settings resize the cache and rebuild the
		// origin transport live; stored origin credentials arrive over the
		// control connection and stay in memory.
		ap.Proxy, ap.Credentials = proxy, ctl
		// Signing keys of signed URLs, too (contract v47).
		ap.URLKeys, ap.URLKeySource = &nodesettings.URLKeys{}, ctl
		e.Keys = ap.URLKeys
		if lookups != nil {
			ap.Capacity = lookups.SetCapacity
		}
	}
	if shares == nil {
		log.Warn("edge runs without the agent role: no local share replicas, only proxy services will be served")
	}
	mux := func(health *httpapi.Health, kind apiv1.ListenerKind) http.Handler {
		m := http.NewServeMux()
		m.Handle("GET /healthz", health)
		m.Handle("/", colo.Wrap(kind, e.Handler(kind)))
		return m
	}
	// The logs come first, so they stop after the listeners and still get
	// the last requests.
	svcs := []lifecycle.Service{lifecycle.Func{N: "edge.access_logs", F: e.Logs.Run}, lifecycle.Func{N: "edge.origins", F: proxy.Run}}
	if cacheSync != nil {
		// Cache sync (v42): announce fresh fills to the services' peer
		// edges and store theirs; its endpoints are on the peer listener.
		cacheSync.Edge, proxy.Sync = e, cacheSync
		svcs = append(svcs, lifecycle.Func{N: "edge.cache_sync", F: cacheSync.Run})
	}
	// Card ST5: listeners run in slots so their address can move as a
	// trial (nodesettings.Listeners).
	if cfg.Edge.Listen != "" {
		health := httpapi.NewHealth(apiv1.RoleEdge)
		svcs = append(svcs, listenslot.NewHTTP(&httpapi.Server{Label: "edge.http", Addr: cfg.Edge.Listen, Handler: mux(health, apiv1.ListenerHTTP),
			Health: health, Logger: log}, apiv1.NodeKeyListenEdge))
	}
	// Card PD6: every edge gets the HTTPS slot. Without edge.tls_listen it
	// starts idle and binds once the console's per-server listen.edge_tls
	// gives it an address (servers the controller installed, e.g. cloud
	// edges, have no file value; open_web already redirects 443 to 7443).
	{
		health := httpapi.NewHealth(apiv1.RoleEdge)
		srv := &httpapi.Server{Label: "edge.https", Addr: cfg.Edge.TLSListen, Handler: mux(health, apiv1.ListenerHTTPS),
			Health: health, Logger: log}
		files := make([]publish.CertFile, 0, len(cfg.Edge.Certificates))
		for _, c := range cfg.Edge.Certificates {
			files = append(files, publish.CertFile{CertFile: c.CertFile, KeyFile: c.KeyFile})
		}
		// Certificates per SNI name (card 27): managed/imported ones from
		// the snapshot, then local files (reloaded when they change).
		et := &publish.EdgeTLS{Snapshots: ctl, Files: files, Log: log.With("component", "edge_tls")}
		var (
			loadOnce sync.Once
			loadErr  error
		)
		load := func() error {
			loadOnce.Do(func() { loadErr = et.Load() })
			return loadErr
		}
		e.HTTPSPort = cfg.Edge.PublicHTTPSPort
		if e.HTTPSPort == 0 && cfg.Edge.TLSListen != "" {
			e.HTTPSPort = portOf(cfg.Edge.TLSListen)
		}
		if ap != nil {
			ap.HTTPSPort = e.SetPublicHTTPSPort
		}
		ls := listenslot.NewHTTP(srv, apiv1.NodeKeyListenEdgeTLS)
		ls.Slot.Idle = true // no file address: bind nothing until the console sets one
		ls.Before = func(ctx context.Context) error {
			if err := load(); err != nil {
				return err
			}
			// ALPN per name: h2 only for services with tls.http2.
			srv.TLSConfig = et.ServerConfig()
			return nil
		}
		if cfg.Edge.PublicHTTPSPort == 0 {
			// Redirects follow the listener when no public port is set.
			ls.OnMove = func(addr string) { e.SetPublicHTTPSPort(portOf(addr)) }
		}
		svcs = append(svcs, ls)
		if cfg.Edge.QUICListen != "" && cfg.Edge.TLSListen != "" {
			port := cfg.Edge.PublicHTTPSPort
			if port == 0 {
				port = portOf(cfg.Edge.QUICListen)
			}
			e.AltSvc = fmt.Sprintf(`h3=":%d"; ma=86400`, port)
			h3mux := mux(httpapi.NewHealth(apiv1.RoleEdge), apiv1.ListenerHTTPS)
			slot := &listenslot.Slot{Label: "edge.http3", Log: log, New: func(addr string, bound func(net.Addr), seen, closed func()) func(ctx context.Context) error {
				h3 := &publish.H3{Addr: addr, TLS: et, Log: log, Bound: bound,
					Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen(); h3mux.ServeHTTP(w, r) })}
				return func(ctx context.Context) error {
					// The UDP socket also carries the open connections, so it
					// closes only after their drain: do not make Remove wait.
					defer context.AfterFunc(ctx, closed)()
					return h3.Run(ctx)
				}
			}}
			svcs = append(svcs, &listenslot.Service{Slot: slot, Key: apiv1.NodeKeyListenEdgeQUIC, File: cfg.Edge.QUICListen, UDP: true,
				Before: func(context.Context) error { return load() }})
		}
	}
	return svcs
}

func portOf(addr string) int {
	_, p, _ := net.SplitHostPort(addr)
	n, _ := strconv.Atoi(p)
	return n
}

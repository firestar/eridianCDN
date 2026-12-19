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

	apiv1 "meridian/api/v1"
	"meridian/internal/config"
	"meridian/internal/control"
	"meridian/internal/httpapi"
	"meridian/internal/lifecycle"
	"meridian/internal/publish"
	"meridian/internal/routing"
)

// Services returns the edge's lifecycle services: "edge.http" on
// edge.listen and "edge.https" on edge.tls_listen. ctl supplies the
// published services (snapshot) and freshness, and receives the in-flight
// count for draining; shares resolves local share folders (nil when the
// process has no agent role: nothing is served). lookups, when set, is the
// agent peer listener's lookup endpoint (card 13); it reports this edge's
// load and serving state.
func Services(cfg *config.Config, ctl *control.Agent, shares publish.LocalShares, lookups *routing.EdgeServer, log *slog.Logger) []lifecycle.Service {
	e := &publish.Edge{Snapshots: ctl, Shares: shares, Log: log.With("component", "publish"),
		LastContact: func() time.Time { return ctl.Status().LastContact }}
	ctl.InFlight = e.InFlight
	// Per-service usage counters go out in heartbeats (customer metering).
	ctl.Usage = e.Usage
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
	if shares == nil {
		log.Warn("edge runs without the agent role: no local share replicas, only proxy services will be served")
	}
	mux := func(health *httpapi.Health, kind apiv1.ListenerKind) http.Handler {
		m := http.NewServeMux()
		m.Handle("GET /healthz", health)
		m.Handle("/", e.Handler(kind))
		return m
	}
	svcs := []lifecycle.Service{lifecycle.Func{N: "edge.origins", F: proxy.Run}}
	if cfg.Edge.Listen != "" {
		health := httpapi.NewHealth(apiv1.RoleEdge)
		svcs = append(svcs, &httpapi.Server{Label: "edge.http", Addr: cfg.Edge.Listen, Handler: mux(health, apiv1.ListenerHTTP),
			Health: health, Logger: log})
	}
	if cfg.Edge.TLSListen != "" {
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
		if e.HTTPSPort == 0 {
			e.HTTPSPort = portOf(cfg.Edge.TLSListen)
		}
		svcs = append(svcs, lifecycle.Func{N: srv.Name(), F: func(ctx context.Context) error {
			if err := load(); err != nil {
				return err
			}
			// ALPN per name: h2 only for services with tls.http2.
			srv.TLSConfig = et.ServerConfig()
			return srv.Run(ctx)
		}})
		if cfg.Edge.QUICListen != "" {
			port := cfg.Edge.PublicHTTPSPort
			if port == 0 {
				port = portOf(cfg.Edge.QUICListen)
			}
			e.AltSvc = fmt.Sprintf(`h3=":%d"; ma=86400`, port)
			h3 := &publish.H3{Addr: cfg.Edge.QUICListen, TLS: et, Handler: mux(httpapi.NewHealth(apiv1.RoleEdge), apiv1.ListenerHTTPS), Log: log}
			svcs = append(svcs, lifecycle.Func{N: "edge.http3", F: func(ctx context.Context) error {
				if err := load(); err != nil {
					return err
				}
				return h3.Run(ctx)
			}})
		}
	}
	return svcs
}

func portOf(addr string) int {
	_, p, _ := net.SplitHostPort(addr)
	n, _ := strconv.Atoi(p)
	return n
}

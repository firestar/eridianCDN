// Package lookup wires the lookup role: it answers zone requests with a
// redirect to a ready edge holding the file (internal/routing). It never
// proxies content.
package lookup

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/geoip"
	"eridian/internal/httpapi"
	"eridian/internal/lifecycle"
	"eridian/internal/listenslot"
	"eridian/internal/publish"
	"eridian/internal/routing"
	"eridian/internal/transfer"
)

// nodeDir mirrors roles.NodeDir (importing roles here would be a cycle).
const nodeDir = "node"

// Services returns the lookup's lifecycle services: "lookup.routing"
// (replica index and edge health, <data_dir>/node/routing.db),
// "lookup.http" on lookup.listen and "lookup.https" on lookup.tls_listen
// (card 13b). Routes come from ctl's snapshot; edges are reached over
// mutual TLS with the node certificate of ec, or (card PD3) over the
// connections edges opened to this node's peer listener (rev; nil: none).
// colo, when set, receives the lookup for the node's edge listeners.
func Services(cfg *config.Config, ctl *control.Agent, ec *enroll.Client, rev *transfer.Reverse, colo *routing.Colocated, log *slog.Logger) []lifecycle.Service {
	// Global zones (contract v44): the IP geolocation database the
	// snapshot names, fetched from the controller and memory-mapped.
	geo := &geoip.Node{Snapshots: ctl, Fetch: ctl.FetchGeoIP, Dir: filepath.Join(cfg.DataDir, nodeDir, "geoip"),
		Log: log.With("component", "geoip")}
	lk := &routing.Lookup{Snapshots: ctl, Creds: ec, Reverse: rev, IndexPath: filepath.Join(cfg.DataDir, nodeDir, routing.IndexFile),
		LastContact: func() time.Time { return ctl.Status().LastContact }, Log: log.With("component", "routing"), Geo: geo}
	// A node that is also an edge answers zone hostnames on its edge
	// listeners too (80/443 on cloud servers).
	colo.Set(lk)
	mux := func(health *httpapi.Health) http.Handler {
		m := http.NewServeMux()
		m.Handle("GET /healthz", health)
		m.Handle("/", lk.Handler())
		return m
	}
	svcs := []lifecycle.Service{lk, geo}
	// Card ST5: listeners run in slots so their address can move as a
	// trial (nodesettings.Listeners).
	if cfg.Lookup.Listen != "" {
		health := httpapi.NewHealth(apiv1.RoleLookup)
		svcs = append(svcs, listenslot.NewHTTP(&httpapi.Server{Label: "lookup.http", Addr: cfg.Lookup.Listen, Handler: mux(health),
			Health: health, Logger: log}, apiv1.NodeKeyListenLookup))
	}
	if cfg.Lookup.TLSListen != "" {
		health := httpapi.NewHealth(apiv1.RoleLookup)
		srv := &httpapi.Server{Label: "lookup.https", Addr: cfg.Lookup.TLSListen, Handler: mux(health), Health: health, Logger: log}
		files := make([]publish.CertFile, 0, len(cfg.Lookup.Certificates))
		for _, c := range cfg.Lookup.Certificates {
			files = append(files, publish.CertFile{CertFile: c.CertFile, KeyFile: c.KeyFile})
		}
		ls := listenslot.NewHTTP(srv, apiv1.NodeKeyListenLookupTLS)
		ls.Before = func(ctx context.Context) error {
			tc, err := lk.ServerTLS(files)
			if err != nil {
				return err
			}
			srv.TLSConfig = tc
			return nil
		}
		svcs = append(svcs, ls)
	}
	return svcs
}

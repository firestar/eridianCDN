// Package controller wires the controller role: the console and management
// API listener, and the mutual-TLS node listener agents enroll through and
// hold their control stream on (internal/control). The controller holds
// cluster state and never serves published content; content traffic goes
// to edges directly.
package controller

import (
	"context"
	"crypto"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/agentsettings"
	"eridian/internal/auth"
	"eridian/internal/backup"
	"eridian/internal/buildinfo"
	"eridian/internal/certs"
	"eridian/internal/cloud"
	"eridian/internal/cloud/aws"
	"eridian/internal/cloud/azure"
	"eridian/internal/cloud/gcp"
	"eridian/internal/config"
	"eridian/internal/console"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/enroll/remote"
	"eridian/internal/fleet"
	"eridian/internal/httpapi"
	"eridian/internal/lifecycle"
	"eridian/internal/linkpolicy"
	"eridian/internal/mcpmodules"
	"eridian/internal/mcpremote"
	"eridian/internal/ops"
	"eridian/internal/publish"
	"eridian/internal/routing"
	"eridian/internal/secrets"
	"eridian/internal/setup"
	"eridian/internal/shares"
	"eridian/internal/store"
	"eridian/internal/telemetry"
	"eridian/internal/tenancy"
	"eridian/internal/transport"
)

// LocalNodeInfo describes this process's node for single-host setup.
func LocalNodeInfo(cfg *config.Config) enroll.EnrollInfo {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "localhost"
	}
	info := enroll.EnrollInfo{Hostname: host, Version: buildinfo.Version(),
		Platform: apiv1.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}}
	for _, r := range cfg.Roles {
		if r != apiv1.RoleController {
			info.Roles = append(info.Roles, r)
		}
	}
	return info
}

// PublishOptions wires the service API to the control stream: writes
// rebuild snapshots at once, resolutions show live folder states and
// staged rollouts follow per-node apply acknowledgments (card 28).
func PublishOptions(ctl *control.Service, log *slog.Logger) publish.Options {
	return publish.Options{Logger: log.With("component", "publish"), Changed: ctl.Notify, Acks: ctl,
		Folder: func(nodeID, shareID string) (apiv1.MemberState, bool) {
			reps, _ := ctl.ShareReports(nodeID)
			r, ok := reps[shareID]
			return r.State, ok
		}}
}

// CADir is the cluster CA directory inside <data_dir>/controller.
const CADir = "ca"

// Services returns the controller's lifecycle services. The store comes
// first so it opens before, and closes after, everything that uses it. The
// API listener opens only once the store is ready, so /healthz never reports
// ok while API calls would still answer "controller is starting"; the node
// listener opens once the cluster CA is loaded.
func Services(cfg *config.Config, log *slog.Logger) []lifecycle.Service {
	return ServicesWith(cfg, log, nil)
}

// ServicesWith is Services for a process that also runs node roles: local
// is that process's node enrollment client, which the first-install
// wizard enrolls directly for single-host setup (nil: none).
func ServicesWith(cfg *config.Config, log *slog.Logger, local setup.LocalNode) []lifecycle.Service {
	return ServicesExtra(cfg, log, Extras{Local: local})
}

// Extras are optional additions to the controller's services.
type Extras struct {
	// Local is the process's node enrollment client (see ServicesWith).
	Local setup.LocalNode
	// CloudProviders are added after the built-in adapters; one with the
	// same name replaces the built-in (browser fixtures register fake
	// providers as aws, azure and gcp so nothing reaches a real cloud).
	CloudProviders []cloud.Provider
}

// ServicesExtra is ServicesWith plus Extras.
func ServicesExtra(cfg *config.Config, log *slog.Logger, ex Extras) []lifecycle.Service {
	local := ex.Local
	health := httpapi.NewHealth(apiv1.RoleController)
	st := store.NewService(store.Path(cfg.DataDir), log)
	// Schema upgrades write a pre-upgrade backup first (internal/backup).
	st.Options.BeforeMigrate = backup.PreUpgradeHook(cfg.DataDir, log.With("component", "backup"))
	a := auth.New(st, AuthOptions(cfg, log))
	enOpts := enroll.Options{
		Logger: log.With("component", "enroll"),
		CADir:  filepath.Join(filepath.Dir(store.Path(cfg.DataDir)), CADir),
	}
	// After a restore, nodes holding certificates the restored database
	// lost may rejoin for a bounded time.
	if rec, err := backup.ReadRestoreRecord(backup.ControllerDir(cfg.DataDir)); err != nil {
		log.Warn("unreadable restore record; node rejoin window disabled", "err", err)
	} else if rec != nil {
		enOpts.RejoinAfter, enOpts.RejoinUntil = backup.RejoinWindow(rec)
		if time.Now().Before(enOpts.RejoinUntil) {
			log.Info("controller state was restored from backup; nodes may rejoin",
				"backup_created_at", rec.BackupCreatedAt, "restored_at", rec.RestoredAt, "rejoin_until", enOpts.RejoinUntil)
		}
	}
	en := enroll.New(st, enOpts)
	// Edges' usage reports feed customer metering (internal/tenancy).
	var ten *tenancy.Service
	var sh *shares.Service
	var crt *certs.Service
	var opsSvc *ops.Service
	var pub *publish.Service
	// Fleet telemetry and directional link health (card 35): bounded
	// local history next to the database.
	tel := telemetry.New(telemetry.Options{Logger: log.With("component", "telemetry"),
		Path: filepath.Join(filepath.Dir(store.Path(cfg.DataDir)), telemetry.FileName),
		// ?share= on link lists (card 42c): the share's member nodes.
		ShareMembers: func(ctx context.Context, share string) (map[string]bool, error) {
			return ShareMemberSet(ctx, sh, share)
		}})
	ctl := control.New(st, control.Options{Logger: log.With("component", "control"),
		Usage: func(node, boot string, u []apiv1.ServiceUsage) { ten.Record(node, boot, u) },
		// Members' restore/resolve outcomes settle share actions (card 24).
		ShareActions: func(ctx context.Context, node string, res map[string][]apiv1.ShareActionResult) {
			sh.RecordActionResults(ctx, node, res)
		},
		Telemetry: func(n apiv1.NodeIdentity, hb apiv1.Heartbeat, at time.Time) { tel.Observe(n.ID, n.SiteID, hb, at) },
		// Certificates and ACME challenges for edges (card 27).
		TLS: func(r *store.ReadTx) (*certs.Delivery, error) { return crt.ReadDelivery(r) },
		// Peer transport settings for approved nodes (card 36).
		Transport: transport.Read,
		// Link policies for both nodes of each link (card 42c).
		LinkPolicies: linkpolicy.Read,
		// Group defaults and per-server agent settings (card 42b).
		AgentSettings: agentsettings.Read,
		// Failed agent-side automation actions are notified (card 37b).
		NodeActionDone: func(ctx context.Context, rec apiv1.NodeActionRecord) { opsSvc.NodeActionFinished(ctx, rec) },
		// Stored services re-checked against the credential registry on
		// every rebuild; refused specs are held and audited (card 26c).
		OriginCredentials: cfg.Controller.CredentialRegistry(),
		CredentialRefused: func(ctx context.Context, refused []publish.CredentialRefusal) {
			if pub != nil {
				pub.NoteRefusedCredentials(ctx, refused)
			}
		}})
	// Peer transport settings API with validation, history and rollback.
	trn := transport.New(st, transport.Options{Logger: log.With("component", "transport"), Changed: ctl.Notify, Acks: ctl.TransportAcks})
	// Link policies (card 42c); slow thresholds feed link health.
	lp := linkpolicy.New(st, linkpolicy.Options{Logger: log.With("component", "link_policy"), Changed: ctl.Notify, Thresholds: tel.SetSlowThresholds})
	ags := agentsettings.New(st, agentsettings.Options{Logger: log.With("component", "agent_settings"), Changed: ctl.Notify,
		Acks: ctl.AgentAcks, Heartbeat: ctl.HeartbeatSeconds})
	crt = certs.New(st, CertOptions(cfg, ctl, en, log))
	ten = tenancy.New(st, tenancy.Options{Logger: log.With("component", "tenancy"), Changed: ctl.Notify})
	// Live share transfer rates and stalled members (v25 console) come
	// from telemetry.
	sh = shares.New(st, shares.Options{Logger: log.With("component", "shares"), Reports: ctl, Changed: ctl.Notify,
		TransferRate: tel.ShareRate, MovedAt: tel.ShareMovedAt})
	pubOpts := PublishOptions(ctl, log)
	pubOpts.Tenancy = ten
	// Proxy origins by IP literal (card 26); validated by config.Load.
	pubOpts.AllowOriginNetworks, _ = apiv1.ParseOriginNetworks(cfg.Controller.AllowOriginNetworks)
	// Origin credential owners (card 26b); validated by config.Load.
	pubOpts.OriginCredentials = cfg.Controller.CredentialRegistry()
	// Live service rates (v25 console) come from telemetry.
	pubOpts.Rate = tel.ServiceRate
	pub = publish.New(st, pubOpts)
	// Zone routes for lookup nodes (card 13).
	// Route tests (card 17) sign lookup trace tokens with the cluster CA.
	zr := routing.New(st, routing.Options{Logger: log.With("component", "routing"), Changed: ctl.Notify,
		TraceSigner: func() (crypto.Signer, error) { return en.CA() }})
	wiz := setup.New(st, setup.Options{Logger: log.With("component", "setup"), Enroll: en, Shares: sh, Local: local,
		LocalInfo: LocalNodeInfo(cfg), NodeListen: cfg.Controller.NodeListen, PublicURL: cfg.Controller.PublicURL})
	rem := remote.New(st, en, cfg.Controller.RemoteEnroll, remote.Options{Logger: log.With("component", "remote_enroll")})
	fl := fleet.New(st, ctl, en, sh, fleet.Options{Logger: log.With("component", "fleet")})
	// Stored credentials entered in the console (v25): encrypted 0600
	// files under <data_dir>/controller/secrets, generic /api/v1/credentials;
	// create/rotate need a fresh password (and MFA code when enabled).
	sec := secrets.New(st, secrets.Options{Logger: log.With("component", "secrets"),
		Dir: filepath.Join(backup.ControllerDir(cfg.DataDir), secrets.DirName),
		Reauth: func(r *http.Request, password, code string) (string, error) {
			p, _ := auth.PrincipalFrom(r.Context())
			return a.Reauthenticate(r.Context(), p, password, code, auth.Client(r))
		}})
	// Cloud accounts and provisioning (card 30). Provider adapters: AWS
	// (card 31), Azure (card 32), GCP (card 33).
	// Placement and share assignments are written to each new node on
	// enrollment (card 34).
	cl := cloud.New(st, en, cfg.Controller.Cloud, cloud.Options{Logger: log.With("component", "cloud"),
		Providers: append([]cloud.Provider{
			aws.New(aws.Options{Logger: log.With("component", "cloud.aws")}),
			azure.New(azure.Options{Logger: log.With("component", "cloud.azure")}),
			gcp.New(gcp.Options{Logger: log.With("component", "cloud.gcp")}),
		}, ex.CloudProviders...),
		Setup: CloudNodeSetup{Enroll: en, Control: ctl, Shares: sh},
		// Credentials entered in the console (v25): kinds cloud.aws|azure|gcp.
		Secrets: sec})
	// Job history, automation rules, alerts and notifications (card 37).
	opsSvc = ops.New(st, OpsOptions(cfg, ctl, tel, log))
	// Remote MCP over Streamable HTTP with OAuth (card MCP5); nil when
	// controller.mcp.enabled is off.
	var rm *mcpremote.Service
	if cfg.Controller.MCPEnabled() {
		rm = mcpremote.New(mcpremote.Options{Config: cfg.Controller.MCP, PublicURL: cfg.Controller.PublicURL, Auth: a, Store: st,
			Modules: mcpmodules.All(), Logger: log.With("component", "mcp")})
	}
	api := &httpapi.Server{
		Label:  "controller.api",
		Addr:   cfg.Controller.Listen,
		Health: health,
		Logger: log,
		// End open remote MCP event streams at once so they do not hold
		// shutdown until the drain timeout (nil-safe when MCP is off).
		OnShutdown: rm.BeginShutdown,
		Handler: HandlerMCP(health, a, rm, func(mux *http.ServeMux) {
			en.Routes(mux, a)
			ctl.Routes(mux, a)
			sh.Routes(mux, a)
			pub.Routes(mux, a)
			wiz.Routes(mux, a)
			rem.Routes(mux, a)
			pub.NodeRoutes(mux, a)
			pub.CacheRoutes(mux, a)
			fl.Routes(mux, a)
			ten.Routes(mux, a)
			zr.Routes(mux, a)
			cl.Routes(mux, a)
			sec.Routes(mux, a)
			crt.Routes(mux, a)
			tel.Routes(mux, a)
			pub.RolloutRoutes(mux, a)
			trn.Routes(mux, a)
			lp.Routes(mux, a)
			ags.Routes(mux, a)
			opsSvc.Routes(mux, a)
		}),
	}
	// Telemetry starts before (and stops after) the control stream feeding it;
	// the rollout runner (card 28) follows the control stream's acks; ops
	// (card 37) evaluates both.
	svcs := []lifecycle.Service{st, a, en, tel, lp, ctl, ten, rem, cl, crt, pub, opsSvc}
	if rm != nil {
		svcs = append(svcs, rm)
	}
	svcs = append(svcs, lifecycle.Func{N: api.Name(), F: func(ctx context.Context) error {
		select {
		case <-st.Ready():
		case <-ctx.Done():
			return nil
		}
		return api.Run(ctx)
	}})
	if cfg.Controller.NodeListen == "" {
		log.Warn("controller.node_listen is not set: nodes cannot enroll or connect")
		return svcs
	}
	nodeHealth := httpapi.NewHealth(apiv1.RoleController)
	nodes := &httpapi.Server{
		Label:     "controller.nodes",
		Addr:      cfg.Controller.NodeListen,
		Handler:   NodeHandler(nodeHealth, en, ControlRoutes(ctl, en)),
		Health:    nodeHealth,
		Logger:    log,
		TLSConfig: en.ServerTLSConfig(),
		// Answer held control polls at once so shutdown is not delayed.
		OnShutdown: ctl.BeginShutdown,
	}
	return append(svcs, lifecycle.Func{N: nodes.Name(), F: func(ctx context.Context) error {
		select {
		case <-en.Ready():
		case <-ctx.Done():
			return nil
		}
		return nodes.Run(ctx)
	}})
}

// NodeHandler returns the node listener's routes (mutual TLS; see
// enroll.Service.NodeRoutes) plus feature routes (ControlRoutes). It serves
// no console and no content.
func NodeHandler(health *httpapi.Health, en *enroll.Service, routes ...func(*http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", health)
	en.NodeRoutes(mux)
	for _, r := range routes {
		r(mux)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpapi.WriteError(w, apiv1.Errorf(apiv1.CodeNotFound, "no route for %s %s", r.Method, r.URL.Path))
	})
	return mux
}

// ControlRoutes registers the control stream on the node listener,
// authenticated per request by the enrollment service.
func ControlRoutes(ctl *control.Service, en *enroll.Service) func(*http.ServeMux) {
	return func(mux *http.ServeMux) { ctl.NodeRoutes(mux, en, enroll.NodeFrom) }
}

// AuthOptions derives auth settings from the configuration: the bootstrap
// token file sits next to the database, and an https public_url makes
// session cookies Secure behind a TLS-terminating proxy.
func AuthOptions(cfg *config.Config, log *slog.Logger) auth.Options {
	base := strings.TrimSuffix(cfg.Controller.PublicURL, "/")
	if base == "" {
		base = "http://" + cfg.Controller.Listen
	}
	opts := auth.Options{
		Logger:        log,
		TokenFile:     filepath.Join(filepath.Dir(store.Path(cfg.DataDir)), auth.TokenFileName),
		SetupURL:      base + "/setup",
		SecureCookies: strings.HasPrefix(cfg.Controller.PublicURL, "https://"),
	}
	if o := auth.OriginOf(cfg.Controller.PublicURL); o != "" {
		opts.TrustedOrigins = []string{o}
	}
	return opts
}

// Handler returns the controller HTTP routes. Every /api/ route except the
// public setup, sign-in and version endpoints requires a session (see
// auth.Service.Protect). routes register feature endpoints on the API mux.
func Handler(health *httpapi.Health, a *auth.Service, routes ...func(*http.ServeMux)) http.Handler {
	return HandlerMCP(health, a, nil, routes...)
}

// HandlerMCP is Handler plus the remote MCP endpoint (card MCP5; nil when
// controller.mcp is off): its OAuth consent and grant API on the API mux,
// and /mcp, /oauth/* and the .well-known metadata outside /api/ (they
// carry OAuth tokens, not sessions or API credentials).
func HandlerMCP(health *httpapi.Health, a *auth.Service, rm *mcpremote.Service, routes ...func(*http.ServeMux)) http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /api/v1/version", func(w http.ResponseWriter, r *http.Request) {
		httpapi.WriteJSON(w, http.StatusOK, buildinfo.Get())
	})
	a.Routes(api)
	api.Handle("GET /api/v1/events", a.Require(auth.PermAuditRead, eventsHandler(a)))
	for _, r := range routes {
		r(api)
	}
	if rm != nil {
		rm.Routes(api)
	}
	api.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		httpapi.WriteError(w, apiv1.Errorf(apiv1.CodeNotFound, "no route for %s %s", r.Method, r.URL.Path))
	})

	mux := http.NewServeMux()
	mux.Handle("GET /healthz", health)
	mux.Handle("/api/", a.Protect(api))
	if rm != nil {
		// Tools call the API in process through this same mux.
		rm.Mount(mux, mux)
	}
	// Everything else is the embedded console (static assets + SPA routes,
	// including the OAuth consent page /oauth/authorize).
	mux.Handle("/", console.MustNew())
	return mux
}

// eventsHandler serves the audit/event log:
// GET /api/v1/events?after=<seq>&limit=<n>&type=<type or prefix.>&subject_kind=&subject_id=&user=
// returning v1.Page[v1.Event]; next_cursor is the seq to pass as after.
// With order=desc the newest come first and next_cursor is passed as
// before=<seq>. user=<usr_...> keeps events that user caused or that are
// about them (access history, card 21).
func eventsHandler(a *auth.Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st, err := a.Store()
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		q := r.URL.Query()
		eq := store.EventQuery{
			Type:    q.Get("type"),
			Subject: apiv1.Subject{Kind: apiv1.ResourceKind(q.Get("subject_kind")), ID: q.Get("subject_id")},
			User:    q.Get("user"),
		}
		switch q.Get("order") {
		case "", "asc":
		case "desc":
			eq.Desc = true
		default:
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "order must be asc or desc").WithField("order"))
			return
		}
		if v := q.Get("before"); v != "" {
			if eq.Before, err = strconv.ParseUint(v, 10, 64); err != nil {
				httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "before must be an event seq").WithField("before"))
				return
			}
		}
		if v := q.Get("after"); v != "" {
			if eq.After, err = strconv.ParseUint(v, 10, 64); err != nil {
				httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "after must be an event seq").WithField("after"))
				return
			}
		}
		if v := q.Get("limit"); v != "" {
			if eq.Limit, err = strconv.Atoi(v); err != nil || eq.Limit < 1 {
				httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit"))
				return
			}
		}
		evs, err := st.Events(r.Context(), eq)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		page := apiv1.Page[apiv1.Event]{Items: evs}
		if page.Items == nil {
			page.Items = []apiv1.Event{}
		}
		if n := len(evs); n > 0 && (n == eq.Limit || (eq.Limit == 0 && n == 100) || n == 1000) {
			page.NextCursor = strconv.FormatUint(evs[n-1].Seq, 10)
		}
		httpapi.WriteJSON(w, http.StatusOK, page)
	})
}

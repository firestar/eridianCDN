// Package controller wires the controller role: the console and management
// API listener, and the mutual-TLS node listener agents enroll through and
// hold their control stream on (internal/control). The controller holds
// cluster state and never serves published content; content traffic goes
// to edges directly.
package controller

import (
	"context"
	"crypto"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/agentsettings"
	"eridian/internal/auth"
	"eridian/internal/backup"
	"eridian/internal/buildinfo"
	"eridian/internal/certs"
	"eridian/internal/cloud"
	"eridian/internal/cloud/aws"
	"eridian/internal/cloud/azure"
	"eridian/internal/cloud/gcp"
	"eridian/internal/clustersettings"
	"eridian/internal/config"
	"eridian/internal/console"
	"eridian/internal/control"
	"eridian/internal/dnshost"
	"eridian/internal/dnsports"
	"eridian/internal/dnsrecords"
	"eridian/internal/enroll"
	"eridian/internal/enroll/remote"
	"eridian/internal/fleet"
	"eridian/internal/geoip"
	"eridian/internal/httpapi"
	"eridian/internal/lifecycle"
	"eridian/internal/linkpolicy"
	"eridian/internal/listenctl"
	"eridian/internal/listenslot"
	"eridian/internal/mcpmodules"
	"eridian/internal/mcpremote"
	"eridian/internal/ops"
	"eridian/internal/origincreds"
	"eridian/internal/publish"
	"eridian/internal/reach"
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
	return publish.Options{Logger: log.With("component", "publish"), Changed: ctl.Notify, Acks: ctl, EdgeReports: ctl.EdgeReport, LookupReports: ctl.LookupReport,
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
	// CloudInstaller replaces the SSH/WinRM installer of new cloud servers
	// (card PD2; browser fixtures bring simulated servers up in process).
	CloudInstaller cloud.Installer
	// CloudHTTPClient fetches packages and probes the egress address
	// (fixtures: trusts their loopback package server).
	CloudHTTPClient *http.Client
	// ACMEDNSEndpoints point the DNS-01 provider adapters at mock APIs
	// (card PD5 browser fixtures; zero: the public APIs).
	ACMEDNSEndpoints acmedns.Endpoints
}

// cloudInstaller is ex's installer, else the SSH/WinRM one.
func cloudInstaller(ex Extras, log *slog.Logger) cloud.Installer {
	if ex.CloudInstaller != nil {
		return ex.CloudInstaller
	}
	return &remote.CloudInstaller{Log: log.With("component", "cloud.install")}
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
	var cset *clustersettings.Service
	// Managed zone DNS records (v41).
	var zdns *dnsrecords.Service
	// IP geolocation database of global zones (contract v44).
	var geo *geoip.Controller
	// Hosted domains, nameservers and their automatic names (v48, v50).
	var dnsh *dnshost.Service
	// Card ST3: node settings import and stored origin credentials.
	var ags *agentsettings.Service
	var oc *origincreds.Service
	// Card ST5: listen addresses from the console.
	var lsvc *listenctl.Service
	// Fleet telemetry and directional link health (card 35): bounded
	// local history next to the database.
	var ctlRef *control.Service // set once control is built below
	tel := telemetry.New(telemetry.Options{Logger: log.With("component", "telemetry"),
		Path: filepath.Join(filepath.Dir(store.Path(cfg.DataDir)), telemetry.FileName),
		// ?share= on link lists (card 42c): the share's member nodes.
		ShareMembers: func(ctx context.Context, share string) (map[string]bool, error) {
			return ShareMemberSet(ctx, sh, share)
		},
		// Reach mode and last heartbeat per direction (card PD1).
		Reach: func(id string) apiv1.ReachSeen { return ctlRef.ReachSeen(id) },
		// Fleet counts leave out decommissioned and revoked servers, so
		// retired servers are not shown as "not reporting". control
		// calls telemetry only after releasing its lock, so taking it
		// here under the collector's lock cannot deadlock.
		Member: func(id string) bool { return ctlRef == nil || ctlRef.Member(id) }})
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
		// Runtime settings document revision and node values (card ST1).
		Settings: clustersettings.Read,
		// Node reachability (card PD1): controller-dialed nodes, explicit
		// addresses and per-node/group controller URLs.
		Reach: reach.Read,
		// Managed zone DNS records (v41) follow every committed change.
		Rebuilt: func() {
			if zdns != nil {
				zdns.Kick()
			}
			// A new global zone or country rule starts the geolocation download.
			if geo != nil {
				geo.Kick()
			}
			// A server switched on, renamed, moved or removed changes the
			// automatic nameserver names (contract v50).
			if dnsh != nil {
				dnsh.KickNames()
			}
		},
		// Lookups of global zones and edges with country rules fetch the
		// geolocation database from the node listener (contracts v44, v47).
		GeoIPFile: func(sum string) string {
			if geo == nil {
				return ""
			}
			return geo.File(sum)
		},
		// Peer link directions (card PD3): direct links seen failing are
		// reversed when the serving node can dial the puller.
		LinkHealth: OpsLinks(tel),
		// Controller listen addresses (card ST5): nodes learn the node
		// listener URL first; heartbeats on a new listener count as
		// reconnects and node listener trials are probed.
		Endpoint: func() *apiv1.ControllerEndpoint { return lsvc.Endpoint() },
		Observed: func(ctx context.Context, n apiv1.NodeIdentity, hb apiv1.Heartbeat, remote string) {
			lsvc.Observed(ctx, n, hb, remote)
		},
		// ST5 follow-up: other servers probe node listener trials.
		ListenProbes: func(id string) []apiv1.ListenProbeRequest { return lsvc.ListenProbes(id) },
		// Failed agent-side automation actions are notified (card 37b).
		NodeActionDone: func(ctx context.Context, rec apiv1.NodeActionRecord) { opsSvc.NodeActionFinished(ctx, rec) },
		// Stored services re-checked against the credential registry on
		// every rebuild; refused specs are held and audited (card 26c).
		OriginCredentials: cfg.Controller.CredentialRegistry(),
		// Live registry: runtime setting origins.credentials (card ST2).
		CredentialRegistry: func() map[string][]string {
			if cset == nil {
				return cfg.Controller.CredentialRegistry()
			}
			return cset.CredentialRegistry()
		},
		// Card ST3: configuration-file reports (seeds imported once, legacy
		// roots as memberships) and stored origin credentials for edges.
		ConfigReported: func(ctx context.Context, node string, rep apiv1.NodeConfigReport) {
			(&ConfigImporter{Agent: ags, Shares: sh, Log: log.With("component", "node_settings")}).Reported(ctx, node, rep)
		},
		OriginCredentialKeys: func(ctx context.Context, id string) (apiv1.OriginKeys, error) { return oc.Keys(ctx, id) },
		URLKey:               func(ctx context.Context, id string) ([]byte, error) { return pub.URLSigningKey(ctx, id) },
		OriginCredentialImported: func(ctx context.Context, actor apiv1.Actor, factor string, up apiv1.OriginCredentialUpload) (string, error) {
			return oc.Imported(ctx, actor, factor, up)
		},
		CredentialRefused: func(ctx context.Context, refused []publish.CredentialRefusal) {
			if pub != nil {
				pub.NoteRefusedCredentials(ctx, refused)
			}
		}})
	ctlRef = ctl
	// Peer transport settings API with validation, history and rollback.
	trn := transport.New(st, transport.Options{Logger: log.With("component", "transport"), Changed: ctl.Notify, Acks: ctl.TransportAcks})
	// Link policies (card 42c); slow thresholds feed link health.
	lp := linkpolicy.New(st, linkpolicy.Options{Logger: log.With("component", "link_policy"), Changed: ctl.Notify, Thresholds: tel.SetSlowThresholds})
	// Runtime settings (card ST1): one versioned document, file values
	// imported once, consumers read live values.
	// Card ST2: controller sections (cloud, remote enrollment, ACME, SMTP,
	// MCP, origin credential owners) are settings too; Base keeps the
	// bootstrap values and deprecated file credentials; trust and secret
	// changes need a fresh password.
	cset = clustersettings.New(st, clustersettings.Options{Logger: log.With("component", "settings"), Changed: ctl.Notify,
		Acks: ctl.SettingsAcks, FileSeed: clustersettings.FileSeed(cfg), Base: cfg.Controller,
		Reauth: func(r *http.Request, password, code string) (string, error) {
			p, _ := auth.PrincipalFrom(r.Context())
			return a.Reauthenticate(r.Context(), p, password, code, auth.Client(r))
		}})
	// Global zones (contract v44) and country rules (v47): DB-IP City Lite,
	// downloaded while one of them exists (settings geoip.*).
	geoOpts := geoip.ControllerOptions{Dir: filepath.Join(backup.ControllerDir(cfg.DataDir), "geoip"),
		Logger: log.With("component", "geoip")}
	geoOpts.FromSettings(cset.Value)
	geo = geoip.NewController(st, geoOpts)
	cset.OnChange(geo.Kick)
	ags = agentsettings.New(st, agentsettings.Options{Logger: log.With("component", "agent_settings"), Changed: ctl.Notify,
		Acks: ctl.AgentAcks, Heartbeat: ctl.HeartbeatSeconds, Config: ctl.NodeConfig})
	crt = certs.New(st, CertOptions(cfg, ctl, en, log, cset.ACME))
	ten = tenancy.New(st, tenancy.Options{Logger: log.With("component", "tenancy"), Changed: ctl.Notify})
	// Live share transfer rates and stalled members (v25 console) come
	// from telemetry.
	// File uploads and deletes (contract v45) stream to a writing member
	// over its control link; the size limit is a live cluster setting.
	sh = shares.New(st, shares.Options{Logger: log.With("component", "shares"), Reports: ctl, Changed: ctl.Notify,
		TransferRate: tel.ShareRate, MovedAt: tel.ShareMovedAt, FileOps: ctl, FileReads: ctl,
		UploadLimit: func() int64 { return UploadLimit(cset) }})
	pubOpts := PublishOptions(ctl, log)
	pubOpts.Tenancy = ten
	// Proxy origins by IP literal (card 26): the live cluster setting
	// origins.allow_networks (card ST1), seeded from the file.
	pubOpts.AllowOriginNetworks, _ = apiv1.ParseOriginNetworks(cfg.Controller.AllowOriginNetworks)
	pubOpts.OriginNetworks = cset.OriginNetworks
	// Origin credential owners (card 26b): live setting origins.credentials
	// (card ST2), seeded from the file.
	pubOpts.OriginCredentials = cfg.Controller.CredentialRegistry()
	pubOpts.CredentialRegistry = cset.CredentialRegistry
	// Live service rates (v25 console) come from telemetry.
	pubOpts.Rate = tel.ServiceRate
	pubOpts.Countries = geo
	// Site drafts name what their managed DNS would change (contract v51).
	pubOpts.SiteDNS = func(r *store.ReadTx, cur *apiv1.Service, next apiv1.Service) ([]apiv1.ValidationProblem, error) {
		if zdns == nil {
			return nil, nil
		}
		return zdns.PreviewSite(r, cur, next)
	}
	pub = publish.New(st, pubOpts)
	// Zone routes for lookup nodes (card 13).
	// Route tests (card 17) sign lookup trace tokens with the cluster CA.
	zr := routing.New(st, routing.Options{Logger: log.With("component", "routing"), Changed: ctl.Notify,
		TraceSigner: func() (crypto.Signer, error) { return en.CA() },
		// Card PD3: route tests and previews reach listeners at their
		// explicit addresses (LAN first) before the heartbeat's guess.
		Advertise: func(n apiv1.NodeIdentity, kind apiv1.NodeListenerKind) string {
			return ctl.Reach(n.ID).Address(apiv1.ReachRole(kind))
		}})
	wiz := setup.New(st, setup.Options{Logger: log.With("component", "setup"), Enroll: en, Shares: sh, Local: local,
		LocalInfo: LocalNodeInfo(cfg), NodeListen: cfg.Controller.NodeListen, PublicURL: cfg.Controller.PublicURL,
		// Card ST5: node_listen and public_url in effect.
		Live: func() (string, string) { v := lsvc.Effective(); return v.NodeListen, v.PublicURL }})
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
	// Settings credential kinds (card ST1): settings hold scred_ IDs only.
	clustersettings.RegisterKinds(sec)
	// Stored origin credentials (card ST3): kind origin.s3 re-registered
	// with key validation and service usage; keys reach edges over mTLS.
	oc = origincreds.New(st, sec, ctl, log.With("component", "origin_credentials"))
	oc.Register()
	// Signing keys of signed URLs (contract v47): kind edge.url_signing.
	pub.RegisterURLKeys(sec)
	// ACME DNS-01 (card PD5): DNS providers whose API secrets are stored
	// credentials (kinds dns.<kind>); managed certificates pick dns-01 per
	// domain. Only outbound calls: provider APIs and the zone's nameservers.
	dnsp := acmedns.New(st, acmedns.Options{Logger: log.With("component", "acme_dns"), Secrets: sec, Changed: ctl.Notify,
		Endpoints: ex.ACMEDNSEndpoints})
	dnsp.Register()
	crt.SetDNS(dnsp)
	// Remote enrollment (card 22) reads live settings and stored
	// credentials (card ST2).
	rem := remote.New(st, en, cfg.Controller.RemoteEnroll, remote.Options{Logger: log.With("component", "remote_enroll"),
		Live: cset.RemoteEnroll, Secrets: sec})
	// Cloud accounts and provisioning (card 30). Provider adapters: AWS
	// (card 31), Azure (card 32), GCP (card 33); budget providers (v49,
	// cards B1-B5) only once built (cloud_adapters.go).
	// Placement and share assignments are written to each new node on
	// enrollment (card 34).
	cl := cloud.New(st, en, cfg.Controller.Cloud, cloud.Options{Logger: log.With("component", "cloud"),
		Providers: append(append([]cloud.Provider{
			aws.New(aws.Options{Logger: log.With("component", "cloud.aws")}),
			azure.New(azure.Options{Logger: log.With("component", "cloud.azure")}),
			gcp.New(gcp.Options{Logger: log.With("component", "cloud.gcp")}),
		}, budgetCloudAdapters(log)...), ex.CloudProviders...),
		Setup: CloudNodeSetup{Enroll: en, Control: ctl, Shares: sh},
		// open_web edges get their HTTPS listener (443 -> 7443) on.
		WebListeners: func(ctx context.Context, actor apiv1.Actor, nodeID string) error {
			return CloudWebListeners(ctx, ags, actor, nodeID)
		},
		// Credentials entered in the console (v25): kinds cloud.aws|azure|gcp.
		Secrets: sec,
		// Live controller.cloud settings and the signed release feed
		// (card ST2).
		Live: cset.Cloud,
		Feed: &cloud.ReleaseFeed{Version: buildinfo.Get().Version, Logger: log.With("component", "cloud.release_feed"),
			Base: func() string { return cset.StringValue("cloud.release_feed_url") },
			// The official release key is always trusted (1.1.1): stock
			// images work without setup; the setting adds keys.
			Keys: func() []string { return cloud.TrustedReleaseKeys(cset.ListValue("cloud.release_keys")) }},
		// Card PD2: no callback. The controller dials new servers over
		// SSH/WinRM (the remote enrollment drivers), copies packages from
		// its own store and enrolls them over their control listener
		// (reach, attached below).
		Installer:    cloudInstaller(ex, log),
		HTTPClient:   ex.CloudHTTPClient,
		ControllerCA: en.CAPin,
		PackageDir:   filepath.Join(backup.ControllerDir(cfg.DataDir), "cloud", "packages"),
		BootstrapDir: filepath.Join(backup.ControllerDir(cfg.DataDir), "cloud", "bootstrap")})
	cset.Attach(sec, cl)
	// Card PD4: extra console addresses (a LAN http one next to an https
	// public URL) are trusted and pick each request's cookie mode.
	a.SetConsoleOrigins(func() []string { return cset.ListValue("console.origins") })
	// Job history, automation rules, alerts and notifications (card 37);
	// email per the live SMTP settings (card ST2).
	opsOpts := OpsOptions(cfg, ctl, tel, log)
	opsOpts.LiveSMTP, opsOpts.Secrets = cset.SMTP, sec
	// Card ST5: emails link the public URL in effect; card PD4: or the
	// configured link address (console.link_url), e.g. the LAN console.
	opsOpts.LiveConsoleURL = func() string { return EmailLinkURL(cset.StringValue("console.link_url"), lsvc.PublicURL()) }
	opsSvc = ops.New(st, opsOpts)
	// Missing or stale geolocation database alerts (contract v44).
	geo.SetAlerts(opsSvc)
	// Edges that drop access log lines (contract v47).
	ctl.SetAlerts(opsSvc)
	// Managed zone DNS records (v41): zones with dns set get their address
	// records written through the DNS provider (outbound only); conflicts
	// and provider errors are ops alerts.
	// Site services with delivery.dns (contract v51) list the edges serving
	// them: live by the control stream's offline rule, with site delivery.
	zdns = dnsrecords.New(st, dnsrecords.Options{Logger: log.With("component", "zone_dns"), DNS: dnsp, Alerts: opsSvc, Reach: reach.Read,
		Live: ctl.Live, EdgeReports: ctl.EdgeReport})
	// DNS domains and nameservers (contract v48, card D2): hosted domains
	// go to nameservers over the control stream (the controller never
	// dials them for delivery); delegation and move checks are outbound
	// DNS queries; alerts go to the ops inbox. Provider domains are read
	// and edited through the DNS provider adapters (D3); port 53 checks
	// (D5, outbound only) feed the nameserver problems, reading the last
	// report error from the control stream's memory (no query per server).
	ports := dnsports.New(st, dnsports.Options{Logger: log.With("component", "dns_ports"), Cloud: cl.NameserverProblems,
		LastError: func(id string) string {
			if v := ctl.Nameserver(id); v.Report != nil {
				return v.Report.LastError
			}
			return ""
		}})
	dnsh = dnshost.New(st, dnshost.Options{Logger: log.With("component", "dns"), Nodes: ctl, Changed: ctl.Notify, Alerts: opsSvc,
		Reach: reach.Read, AgentSettings: agentsettings.Read, AgentSettingsHistory: agentsettings.ReadHistory, PortProblems: ports.Problems,
		Providers: dnshost.ProviderFuncs{
			List: func(ctx context.Context, id, zone string) ([]apiv1.DNSRecordSet, error) {
				zr, err := dnsp.ListRecords(ctx, id, zone, acmedns.ListOptions{})
				return zr.Sets, err
			},
			Preview: dnsp.PreviewChanges, Apply: dnsp.ApplyChanges,
			Read: dnsp.ReadRecordSet, WriteNameserver: dnsp.WriteNameserverSet,
			Import: func(ctx context.Context, id, domain string) ([]apiv1.DNSRecordSet, []apiv1.DNSWarning, []apiv1.DNSWarning, error) {
				pi, err := dnsp.ImportFromProvider(ctx, id, domain)
				return pi.Sets, pi.Skipped, pi.Warnings, err
			}}})
	// Setting dns.nameserver_domain (contract v50) applies at once.
	cset.OnChange(dnsh.KickNames)
	cset.SetNameserverCheck(dnsh.NameserverDomainWarning)
	// Card D4: DNS providers of kind eridian write zone records and DNS-01
	// challenges into hosted domains.
	dnsp.UseHosted(dnsh)
	// Remote MCP over Streamable HTTP with OAuth (card MCP5). Card ST2: the
	// routes are always mounted and gated by the live mcp.enabled setting,
	// so turning MCP on or off needs no restart.
	rm := mcpremote.New(mcpremote.Options{Live: cset.MCP, PublicURL: cfg.Controller.PublicURL, Auth: a, Store: st,
		Modules: mcpmodules.All(), Logger: log.With("component", "mcp")})
	cset.OnChange(rm.Reconfigured)
	// Listen addresses (card ST5): both listeners run in slots so a change
	// opens the new address next to the old one; the values in effect are
	// the stored ones (file values are the seed) under the break-glass
	// listen_override file. The templates are completed below.
	api := &httpapi.Server{Label: "controller.api", Addr: cfg.Controller.Listen, Logger: log}
	apiSlot := listenslot.HTTP(api)
	var (
		nodes     *httpapi.Server
		nodesSlot *listenslot.Slot
	)
	if cfg.Controller.NodeListen != "" {
		nodes = &httpapi.Server{Label: "controller.nodes", Addr: cfg.Controller.NodeListen, Logger: log}
		nodesSlot = listenslot.HTTP(nodes)
	}
	lsvc = listenctl.New(st, listenctl.Options{Logger: log.With("component", "listen"),
		Dir: backup.ControllerDir(cfg.DataDir),
		File: apiv1.ListenValues{Listen: cfg.Controller.Listen, NodeListen: cfg.Controller.NodeListen,
			PublicURL: cfg.Controller.PublicURL},
		// Card PD1: controller-dialed nodes never use the node listener.
		API: apiSlot, Nodes: nodesSlot, Changed: ctl.Notify, Online: ctl.NodeListenerOnline,
		// Nodes fetch the new controller URL at once ("retry reachable").
		Wake: func(ctx context.Context) {
			if _, err := ctl.RetryReachable(ctx, apiv1.Actor{Kind: apiv1.ActorSystem, ID: "listen_trial"}, nil); err != nil {
				log.Warn("could not wake nodes for the new controller URL", "err", err)
			}
		},
		// ST5 follow-up: a sample of servers probes node listener trials;
		// the previous node listener stays open until every known server
		// moved to the new one.
		ProbePeers: ctl.ListenProbePeers, WakeNodes: ctl.WakeNodes, Known: ctl.NodeListenerKnown,
		// Card PD3: probes at the address each prober reaches the role at;
		// peers that cannot reach the node are not asked.
		Reach: func(id string) (apiv1.LinkEndpoint, []apiv1.ReachAddress, bool) {
			e, ok := ctl.LinkEndpoint(id)
			return e, ctl.Reach(id).Addresses, ok
		},
		Auth: a, PublicURL: []func(string){rm.SetPublicURL}})
	// Node reachability (card PD1): the controller dials controller_dials
	// nodes and serves the node routes over those connections, with or
	// without its own node listener.
	nodeHealth := httpapi.NewHealth(apiv1.RoleController)
	nodeRoutes := NodeHandler(nodeHealth, en, ControlRoutes(ctl, en))
	rd := &reach.Dialer{Cert: en.ControllerCertificate, Identify: en.IdentifyKey, OnShutdown: ctl.BeginShutdown,
		Logger: log.With("component", "reach_dialer")}
	rsvc := reach.New(st, reach.Options{Logger: log.With("component", "reach"), Enroll: en, Control: ctl, Dialer: rd,
		Changed: ctl.Notify, Endpoint: lsvc.Endpoint})
	rd.Seen, rd.Handler = rsvc.Seen, rsvc.NodeHandler(nodeRoutes)
	// Card PD4: remote enrollment (ssh, winrm, remote agents) and the
	// setup wizard's servers elsewhere enroll over connections the
	// controller opens; nothing calls back. Card PD2: cloud servers too.
	rem.SetReach(rsvc)
	wiz.SetReach(rsvc)
	cl.SetReach(CloudReach{rsvc})
	// End open remote MCP event streams at once so they do not hold
	// shutdown until the drain timeout (nil-safe when MCP is off).
	api.Health, api.OnShutdown = health, rm.BeginShutdown
	// Card D2: taking an assigned nameserver out of service (decommission,
	// revoke, drain, nameserver.enabled off) needs ?confirm_nameserver=true.
	// The remote MCP tools call the API in process through the same guard
	// (HandlerMCPGuarded), so they cannot bypass it.
	api.Handler = HandlerMCPGuarded(health, a, rm, func(h http.Handler) http.Handler { return dnsh.Guard(a, h) }, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		sh.Routes(mux, a)
		pub.Routes(mux, a)
		wiz.Routes(mux, a)
		rem.Routes(mux, a)
		pub.NodeRoutes(mux, a)
		pub.CacheRoutes(mux, a)
		pub.LogRoutes(mux, a, ctl)
		fl.Routes(mux, a)
		ten.Routes(mux, a)
		zr.Routes(mux, a)
		cl.Routes(mux, a)
		sec.Routes(mux, a)
		crt.Routes(mux, a)
		dnsp.Routes(mux, a)
		// Managed zone DNS records (v41).
		zdns.Routes(mux, a)
		zdns.SiteRoutes(mux, a) // site DNS status, sync, adopt (contract v51)
		// DNS domains and nameservers (contract v48).
		dnsh.Routes(mux, a)
		// IP geolocation database status (contract v44).
		geo.Routes(mux, a)
		tel.Routes(mux, a)
		pub.RolloutRoutes(mux, a)
		trn.Routes(mux, a)
		lp.Routes(mux, a)
		ags.Routes(mux, a)
		// Stored origin credentials listing and import (card ST3).
		oc.Routes(mux, a)
		cset.Routes(mux, a)
		// Listen addresses (card ST5).
		lsvc.Routes(mux, a)
		// Node reachability (card PD1).
		rsvc.Routes(mux, a)
		opsSvc.Routes(mux, a)
	})
	// Telemetry starts before (and stops after) the control stream feeding it;
	// the rollout runner (card 28) follows the control stream's acks; ops
	// (card 37) evaluates both.
	// Settings (card ST1) import file values once the store is open; the
	// listen settings (card ST5) load before either listener binds.
	svcs := []lifecycle.Service{st, a, en, tel, lp, ctl, cset, lsvc, rd, rsvc, ten, rem, cl, crt, pub, opsSvc, zdns, geo, dnsh, ports}
	if rm != nil {
		svcs = append(svcs, rm)
	}
	svcs = append(svcs, lifecycle.Func{N: api.Name(), F: func(ctx context.Context) error {
		for _, ready := range []<-chan struct{}{st.Ready(), lsvc.Ready()} {
			select {
			case <-ready:
			case <-ctx.Done():
				return nil
			}
		}
		return apiSlot.Run(ctx, lsvc.Effective().Listen)
	}})
	if nodes == nil {
		log.Warn("controller.node_listen is not set: only nodes the controller dials (controller_dials) can enroll and connect")
		return svcs
	}
	nodes.Handler = nodeRoutes
	nodes.Health, nodes.TLSConfig = nodeHealth, en.ServerTLSConfig()
	// Answer held control polls at once so shutdown is not delayed.
	nodes.OnShutdown = ctl.BeginShutdown
	return append(svcs, lifecycle.Func{N: nodes.Name(), F: func(ctx context.Context) error {
		for _, ready := range []<-chan struct{}{en.Ready(), lsvc.Ready()} {
			select {
			case <-ready:
			case <-ctx.Done():
				return nil
			}
		}
		return nodesSlot.Run(ctx, lsvc.Effective().NodeListen)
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

// EmailLinkURL is the console address notification emails link (card
// PD4): the configured console.link_url, else the public URL in effect.
func EmailLinkURL(linkURL, publicURL string) string {
	if linkURL != "" {
		return linkURL
	}
	return publicURL
}

// UploadLimit is the live share upload limit (cluster setting
// shares.upload_max_bytes, contract v45); 0 when unset or unreadable
// (shares then use the default).
func UploadLimit(cset *clustersettings.Service) int64 {
	if cset == nil {
		return 0
	}
	raw, _ := cset.Value(apiv1.SettingShareUploadMaxBytes)
	var v int64
	if json.Unmarshal(raw, &v) != nil {
		return 0
	}
	return v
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
	return HandlerMCPGuarded(health, a, rm, nil, routes...)
}

// HandlerMCPGuarded is HandlerMCP with wrap (nil: none) around the whole
// handler, both the one returned and the one the remote MCP tools call in
// process, so a guard (card D2's nameserver removal guard) covers tool
// calls as well as HTTP requests.
func HandlerMCPGuarded(health *httpapi.Health, a *auth.Service, rm *mcpremote.Service, wrap func(http.Handler) http.Handler, routes ...func(*http.ServeMux)) http.Handler {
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
	var top http.Handler = mux
	if wrap != nil {
		top = wrap(mux)
	}
	mux.Handle("GET /healthz", health)
	mux.Handle("/api/", a.Protect(api))
	if rm != nil {
		// Tools call the API in process through this same handler.
		rm.Mount(mux, top)
	}
	// Everything else is the embedded console (static assets + SPA routes,
	// including the OAuth consent page /oauth/authorize).
	mux.Handle("/", console.MustNew())
	return top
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

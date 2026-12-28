package control

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/certs"
	"eridian/internal/placement"
	"eridian/internal/publish"
	"eridian/internal/routing"
	"eridian/internal/store"
	"eridian/internal/tenancy"
)

// Defaults for Options.
const (
	DefaultHeartbeat    = 25 * time.Second
	DefaultStaleAfter   = 60 * time.Second
	DefaultOfflineAfter = 5 * time.Minute
	DefaultTick         = time.Second
	DefaultFlushEvery   = 30 * time.Second
)

// systemActor attributes liveness transitions to the controller itself.
var systemActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "control"}

// Options configure the controller-side Service.
type Options struct {
	Logger *slog.Logger
	// Now is the clock; use the store's clock in tests.
	Now func() time.Time
	// Heartbeat is the long-poll wait agents are told to use; heartbeats
	// ListenProbes returns the listener probe requests for a node
	// advertising apiv1.CapabilityListenProbe (ST5 follow-up,
	// listenctl.Service.ListenProbes); a poll with requests is answered
	// at once. nil: none.
	ListenProbes func(nodeID string) []apiv1.ListenProbeRequest
	// arrive at least this often (default 25s).
	Heartbeat time.Duration
	// StaleAfter without a heartbeat marks a node stale (default 60s);
	// OfflineAfter marks it offline (default 5m).
	StaleAfter   time.Duration
	OfflineAfter time.Duration
	// Tick is how often the event log is checked for changes and liveness
	// is evaluated (default 1s).
	Tick time.Duration
	// FlushEvery bounds how long routine heartbeat details stay only in
	// memory (default 30s). Transitions are written immediately.
	FlushEvery time.Duration
	// Usage receives the cumulative per-service usage counters an edge
	// reported for its agent boot (tenancy.Service.Record), limited to
	// services in the node's current snapshot. nil: usage is ignored.
	Usage func(nodeID, bootID string, usage []apiv1.ServiceUsage)
	// ShareActions receives the share action outcomes a node reported
	// (card 24, shares.Service.RecordActionResults), by share ID; called
	// only when some were reported. nil: ignored.
	ShareActions func(ctx context.Context, nodeID string, results map[string][]apiv1.ShareActionResult)
	// TLS reads the certificates and ACME challenges snapshots carry
	// (card 27, certs.Service.ReadDelivery) in the snapshot transaction.
	// nil: none.
	TLS func(r *store.ReadTx) (*certs.Delivery, error)
	// Telemetry receives every heartbeat carrying telemetry (card 35,
	// telemetry.Service.Observe) with the controller's receive time; it
	// must not block. nil: ignored.
	Telemetry func(n apiv1.NodeIdentity, hb apiv1.Heartbeat, received time.Time)
	// Transport reads the peer transport settings approved nodes get
	// (card 36, transport.Read) in the snapshot transaction; nil result:
	// built-in defaults. nil: never delivered.
	Transport func(r *store.ReadTx) (*apiv1.TransportSettings, error)
	// AgentSettings reads every group's and node's agent settings record
	// (card 42b, agentsettings.Read) by group or node ID in the snapshot
	// transaction; approved nodes get their resolved values. nil: never
	// delivered.
	AgentSettings func(r *store.ReadTx) (map[string]apiv1.AgentSettings, error)
	// LinkPolicies reads every link policy (card 42c, linkpolicy.Read) in
	// the snapshot transaction; approved nodes get the ones joining them
	// to a peer. nil: never delivered.
	LinkPolicies func(r *store.ReadTx) ([]apiv1.LinkPolicy, error)
	// Settings reads the cluster settings delivery (card ST1,
	// clustersettings.Read) in the snapshot transaction; nil result: the
	// document does not exist yet. nil: never delivered.
	Settings func(r *store.ReadTx) (*apiv1.NodeClusterSettings, error)
	// NodeActionDone receives every node action (card 37b) a node settled
	// with its outcome (ops.Service.NodeActionFinished); it must not
	// block long. nil: ignored.
	NodeActionDone func(ctx context.Context, rec apiv1.NodeActionRecord)
	// OriginCredentials is the controller.origin_credentials registry
	// (card 26c): every snapshot rebuild re-checks stored proxy services'
	// credential_ref bindings against it and holds refused specs from
	// delivery (publish.HoldRefusedCredentials). nil: only operator
	// credentials, for unowned services.
	OriginCredentials map[string][]string
	// CredentialRegistry returns the live registry (runtime setting
	// origins.credentials, card ST2); it replaces OriginCredentials.
	CredentialRegistry func() map[string][]string
	// CredentialRefused receives the specs held by that check after each
	// rebuild (publish.Service.NoteRefusedCredentials). nil: ignored.
	CredentialRefused func(ctx context.Context, refused []publish.CredentialRefusal)
	// ConfigReported receives a node's configuration-file report (card
	// ST3) whenever it changes (agentsettings import of file seeds, legacy
	// roots); it must not block long. nil: reports are only kept.
	ConfigReported func(ctx context.Context, nodeID string, rep apiv1.NodeConfigReport)
	// OriginCredentialKeys reads a stored origin.s3 credential's keys
	// (card ST3) for an edge whose snapshot references it. nil: edges
	// cannot fetch stored origin credentials.
	OriginCredentialKeys func(ctx context.Context, id string) (apiv1.OriginKeys, error)
	// URLKey reads a stored signing key (contract v47) for an edge whose
	// snapshot references it. nil: edges cannot fetch signing keys.
	URLKey func(ctx context.Context, id string) ([]byte, error)
	// OriginCredentialImported stores keys an edge uploaded for an import
	// request as an origin.s3 credential, as the requesting user; it
	// returns the stored credential ID.
	OriginCredentialImported func(ctx context.Context, actor apiv1.Actor, factor string, up apiv1.OriginCredentialUpload) (string, error)
	// Endpoint is what nodes are told about the controller's node
	// listener (card ST5, listenctl.Service.Endpoint); nil or returning
	// nil: nothing (snapshots unchanged).
	Endpoint func() *apiv1.ControllerEndpoint
	// Observed receives every heartbeat on the node listener with the
	// node's remote address; ctx carries http.LocalAddrContextKey (card
	// ST5 reconnect detection and node listener probes). Must not block.
	Observed func(ctx context.Context, n apiv1.NodeIdentity, hb apiv1.Heartbeat, remote string)
	// Reach reads the node reachability records (card PD1,
	// reach.Read) by node or group ID in the snapshot transaction:
	// controller-dialed nodes learn their mode, per-node/group controller
	// URLs replace Endpoint for those nodes and explicit addresses replace
	// guesses from the connection source. nil: everything node_dials.
	Reach func(r *store.ReadTx) (map[string]apiv1.NodeReach, error)
	// LinkHealth lists the directional links' current health (card PD3,
	// telemetry): a direct link seen failing is reversed for a while when
	// the serving node can dial the puller. nil: reachability only.
	LinkHealth func() ([]apiv1.LinkHealth, error)
	// Rebuilt is called after every rebuild that read a new event-log
	// position (any committed write: zones, nodes, reach records, ...);
	// it must not block (v41: dnsrecords.Service.Kick). nil: ignored.
	Rebuilt func()
	// GeoIPFile is the controller's file of the geolocation database with
	// this SHA-256 (contract v44, geoip.Controller.File); "": not held.
	// nil: lookups cannot fetch a database.
	GeoIPFile func(sha256 string) string
}

// Service is the controller side of the control stream.
type Service struct {
	src  auth.StoreSource
	opts Options
	log  *slog.Logger
	now  func() time.Time
	boot string

	reachOnce sync.Once
	reach     *reachState
	links     linkFlips
	ready     chan struct{}
	startOnce sync.Once
	started   time.Time
	stopping  chan struct{}
	stopOnce  sync.Once
	kick      chan struct{}

	recMu   sync.Mutex // serializes reconcile
	lastSeq uint64     // guarded by recMu
	// builtSeq is the event-log position the current snapshots were
	// built from (card 28: rollouts wait until it covers their writes).
	builtSeq atomic.Uint64

	mu    sync.Mutex
	nodes map[string]*nodeState
	// peerSets are the shares' peer documents by share ID (card 40
	// follow-up); replaced by reconcile under recMu and s.mu.
	peerSets map[string]*peerSet
	// modeDirty: a node's peer delivery mode changed since the last
	// rebuild (it advertised or dropped apiv1.CapabilityPeerSets).
	modeDirty atomic.Bool
	// edgeDirty: an edge gained or lost a feature that a service needs
	// (contract v47, edgereport.go). neededFeatures are those features and
	// edgeGen counts the report changes that matter (both guarded by mu).
	edgeDirty      atomic.Bool
	neededFeatures map[apiv1.EdgeFeature]bool
	edgeGen        uint64
	// imports are origin credential import requests by node/name (card
	// ST3; persisted in control_origin_imports, guarded by mu).
	imports map[string]*originImport
	// fops are pending share file operations (contract v45; memory only,
	// own lock).
	fops fileOpTable
	// lops are pending access log operations, alerts the inbox for dropped
	// log lines and drops what was seen of them (contract v47, edgelogs.go).
	lops   logOpTable
	alerts Alerts
	drops  map[string]*dropWatch
	// dns are the nameserver reports (contract v48, dns.go; guarded by mu).
	dns dnsState
}

// nodeState is the controller's in-memory view of one node; the
// persisted subset lives in control_nodes.
type nodeState struct {
	keysOver  bool // too many signing keys, logged (urlkeys.go)
	id        string
	desired   uint64
	hash      string
	snap      *apiv1.ClusterSnapshot // current desired snapshot (nil until built)
	wake      chan struct{}          // closed when snap changes
	applied   uint64
	applyErr  string
	bootID    string
	startedAt time.Time
	version   string
	status    apiv1.NodeStatus
	checks    []apiv1.HealthCheck
	inFlight  int64
	// cpu and mem are the last reported host gauges (v25 console; nil:
	// never reported).
	cpu, mem *float64
	lastHB   time.Time
	conn     apiv1.Connectivity
	drained  bool
	dirty    bool
	// shares is the last heartbeat's membership report (in memory only:
	// agents repeat it in every heartbeat).
	shares map[string]apiv1.ShareReport
	// hist holds the service revisions of the last desired snapshots, so
	// an acknowledged revision tells which service revisions the node
	// applied (card 28). acked is that set for ackedRev; ackedKnown is
	// false when the acknowledged revision is not in hist (in memory only).
	hist       []snapRevs
	acked      map[string]uint64
	ackedRev   uint64
	ackedKnown bool
	// ackedTransport is the transport settings revision of ackedRev's
	// snapshot (card 36), valid when ackedKnown.
	ackedTransport uint64
	// ackedSettings is the cluster settings revision of ackedRev's
	// snapshot (card ST1), valid when ackedKnown.
	ackedSettings uint64
	// ackedAgent are the resolved agent settings of ackedRev's snapshot
	// (card 42b), valid when ackedKnown.
	ackedAgent apiv1.AgentEffective
	// ackedValues is the node settings hash of ackedRev's snapshot (card
	// ST3), valid when ackedKnown.
	ackedValues string
	// config is the last configuration-file report (card ST3) and
	// configKey its encoding (in memory only).
	config    *apiv1.NodeConfigReport
	configKey string
	// peerMode: the node's snapshots deliver memberships as peer sets
	// (apiv1.CapabilityPeerSets) instead of inline peers. modeKnown is
	// false until a heartbeat said so or a rebuild inferred it from the
	// persisted snapshot hash after a restart (in memory only).
	peerMode, modeKnown bool
	// nodeActions: the agent advertised apiv1.CapabilityNodeActions in its
	// last heartbeat (card 37b; in memory only).
	nodeActions bool
	// listenProbe: the agent advertised apiv1.CapabilityListenProbe in its
	// last heartbeat (ST5 follow-up; in memory only).
	listenProbe bool
	// shareFiles: the agent advertised apiv1.CapabilityShareFiles in its
	// last heartbeat (contract v45; in memory only).
	shareFiles bool
	// shareReads: same for apiv1.CapabilityShareFileRead (contract v46).
	shareReads bool
	// edge is the last edge feature report (contract v47; nil: none ever),
	// edgeUnsaved that control_node_edge does not have it yet.
	edge        *apiv1.EdgeReport
	edgeUnsaved bool
	// lookup is the same for the lookup role; nil: not heard from since
	// this controller started (in memory only: it serves a warning).
	lookup *apiv1.LookupReport
}

// snapHistory bounds nodeState.hist.
const snapHistory = 8

type snapRevs struct {
	rev       uint64
	svcs      map[string]uint64 // service ID -> service revision
	transport uint64            // transport settings revision (0: defaults)
	settings  uint64            // cluster settings revision (0: no document)
	agent     apiv1.AgentEffective
	values    string // node settings hash (card ST3)
}

// setSnap makes snap the node's desired snapshot and remembers its
// service revisions. Callers hold s.mu.
func (ns *nodeState) setSnap(snap *apiv1.ClusterSnapshot) {
	ns.snap = snap
	revs := make(map[string]uint64, len(snap.Services))
	for _, sv := range snap.Services {
		revs[sv.ServiceID] = sv.Revision
	}
	ns.hist = append(ns.hist, snapRevs{rev: snap.Revision, svcs: revs, transport: transportRev(snap), settings: settingsRev(snap), agent: agentOf(snap), values: valuesOf(snap)})
	if len(ns.hist) > snapHistory {
		ns.hist = slices.Clone(ns.hist[len(ns.hist)-snapHistory:])
	}
	ns.noteAck(ns.applied)
}

func transportRev(snap *apiv1.ClusterSnapshot) uint64 {
	if snap.Transport == nil {
		return 0
	}
	return snap.Transport.Revision
}
func settingsRev(snap *apiv1.ClusterSnapshot) uint64 {
	if snap.Settings == nil {
		return 0
	}
	return snap.Settings.Revision
}

func agentOf(snap *apiv1.ClusterSnapshot) apiv1.AgentEffective {
	if snap.Agent == nil {
		return apiv1.AgentEffective{}
	}
	return *snap.Agent
}

// noteAck records that the node applied snapshot revision rev. Callers
// hold s.mu.
func (ns *nodeState) noteAck(rev uint64) {
	for i := len(ns.hist) - 1; i >= 0; i-- {
		if ns.hist[i].rev == rev {
			ns.acked, ns.ackedRev, ns.ackedKnown = ns.hist[i].svcs, rev, true
			ns.ackedTransport, ns.ackedAgent, ns.ackedSettings = ns.hist[i].transport, ns.hist[i].agent, ns.hist[i].settings
			ns.ackedValues = ns.hist[i].values
			return
		}
	}
	if rev != ns.ackedRev {
		ns.acked, ns.ackedRev, ns.ackedKnown, ns.ackedTransport, ns.ackedAgent = nil, rev, false, 0, apiv1.AgentEffective{}
		ns.ackedSettings, ns.ackedValues = 0, ""
	}
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Heartbeat <= 0 {
		opts.Heartbeat = DefaultHeartbeat
	}
	if opts.Heartbeat > apiv1.MaxControlWait*time.Second {
		opts.Heartbeat = apiv1.MaxControlWait * time.Second
	}
	if opts.StaleAfter <= opts.Heartbeat {
		opts.StaleAfter = max(DefaultStaleAfter, 2*opts.Heartbeat+5*time.Second)
	}
	if opts.OfflineAfter <= opts.StaleAfter {
		opts.OfflineAfter = max(DefaultOfflineAfter, 2*opts.StaleAfter)
	}
	if opts.Tick <= 0 {
		opts.Tick = DefaultTick
	}
	if opts.FlushEvery <= 0 {
		opts.FlushEvery = DefaultFlushEvery
	}
	s := &Service{src: src, opts: opts, log: opts.Logger, boot: newBootID(),
		ready: make(chan struct{}), stopping: make(chan struct{}), kick: make(chan struct{}, 1),
		nodes: map[string]*nodeState{}, peerSets: map[string]*peerSet{}}
	s.now = func() time.Time { return opts.Now().UTC() }
	return s
}

func newBootID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.control" }

// Ready is closed once persisted state is loaded and snapshots are built.
func (s *Service) Ready() <-chan struct{} { return s.ready }

// Boot is this controller process's boot ID, sent in every response.
func (s *Service) Boot() string { return s.boot }

// Run waits for the store, loads state, then reconciles snapshots on every
// event-log change and evaluates liveness each Tick until ctx ends. On
// shutdown it releases waiting polls and flushes heartbeat details.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	if err := s.Start(ctx); err != nil {
		return err
	}
	tick := time.NewTicker(s.opts.Tick)
	defer tick.Stop()
	flush := time.NewTicker(s.opts.FlushEvery)
	defer flush.Stop()
	for {
		select {
		case <-ctx.Done():
			s.BeginShutdown()
			if err := s.flush(context.Background()); err != nil {
				s.log.Error("control state flush failed at shutdown", "err", err)
			}
			return nil
		case <-tick.C:
			s.step(ctx)
		case <-s.kick:
			s.step(ctx)
		case <-flush.C:
			if err := s.flush(ctx); err != nil {
				s.log.Warn("control state flush failed; retrying", "err", err)
			}
		}
	}
}

// step reconciles if the event log moved and evaluates liveness.
func (s *Service) step(ctx context.Context) {
	s.checkLinkHealth()
	if err := s.reconcileIfChanged(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("cluster snapshot reconcile failed; retrying", "err", err)
	}
	if err := s.CheckLiveness(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("liveness check failed; retrying", "err", err)
	}
	s.checkLogDrops(ctx)
}

// Start loads persisted per-node state and builds every snapshot. Run calls
// it; tests call it directly.
func (s *Service) Start(ctx context.Context) error {
	var err error
	s.startOnce.Do(func() {
		s.started = s.now()
		if err = s.load(ctx); err != nil {
			return
		}
		if err = s.Reconcile(ctx); err != nil {
			return
		}
		close(s.ready)
		s.log.Info("control stream ready", "controller_boot", s.boot, "nodes", len(s.nodes))
	})
	return err
}

// BeginShutdown answers every waiting poll at once. The node listener calls
// it when it starts shutting down (httpapi.Server.OnShutdown).
func (s *Service) BeginShutdown() { s.stopOnce.Do(func() { close(s.stopping) }) }

// Notify asks Run to reconcile soon (e.g. after an in-process write).
func (s *Service) Notify() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Service) store() (*store.Store, error) {
	select {
	case <-s.ready:
	default:
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

// ---- persistence ----

func (s *Service) load(ctx context.Context) error {
	st := s.src.Store()
	if st == nil {
		return apiv1.NewError(apiv1.CodeUnavailable, "controller store is not open")
	}
	return st.View(ctx, func(r *store.ReadTx) error {
		rows, err := r.Query(`SELECT node_id, desired_revision, snapshot_hash, applied_revision, apply_error, boot_id,
			agent_started_at, version, status, checks, in_flight, last_heartbeat_at, connectivity FROM control_nodes`)
		if err != nil {
			return err
		}
		defer rows.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		for rows.Next() {
			var (
				ns                nodeState
				desired, applied  int64
				started, lastHB   int64
				status, conn, cks string
			)
			if err := rows.Scan(&ns.id, &desired, &ns.hash, &applied, &ns.applyErr, &ns.bootID, &started, &ns.version,
				&status, &cks, &ns.inFlight, &lastHB, &conn); err != nil {
				return store.DBError(ctx, err, "read control state")
			}
			ns.desired, ns.applied = uint64(desired), uint64(applied)
			ns.startedAt, ns.lastHB = store.FromNanos(started), store.FromNanos(lastHB)
			ns.status, ns.conn = apiv1.NodeStatus(status), apiv1.Connectivity(conn)
			_ = json.Unmarshal([]byte(cks), &ns.checks)
			ns.wake = make(chan struct{})
			s.nodes[ns.id] = &ns
		}
		if err := store.DBError(ctx, rows.Err(), "read control state"); err != nil {
			return err
		}
		if err := s.loadOriginImportsLocked(ctx, r); err != nil {
			return err
		}
		if err := s.loadEdgeReportsLocked(ctx, r); err != nil {
			return err
		}
		if err := s.loadDNSReportsLocked(ctx, r); err != nil {
			return err
		}
		return s.loadPeerSets(ctx, r)
	})
}

type rowValues []any

// rowLocked returns the control_nodes values for ns. Callers hold s.mu.
func rowLocked(ns *nodeState, now time.Time) rowValues {
	cks, _ := json.Marshal(ns.checks)
	if ns.checks == nil {
		cks = []byte("[]")
	}
	conn := ns.conn
	if conn == "" {
		conn = apiv1.ConnUnknown
	}
	return rowValues{ns.id, int64(ns.desired), ns.hash, int64(ns.applied), ns.applyErr, ns.bootID,
		store.Nanos(ns.startedAt), ns.version, string(ns.status), string(cks), ns.inFlight,
		store.Nanos(ns.lastHB), string(conn), store.Nanos(now)}
}

const upsertRow = `INSERT INTO control_nodes (node_id, desired_revision, snapshot_hash, applied_revision, apply_error, boot_id,
	agent_started_at, version, status, checks, in_flight, last_heartbeat_at, connectivity, updated_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (node_id) DO UPDATE SET desired_revision = excluded.desired_revision, snapshot_hash = excluded.snapshot_hash,
	applied_revision = excluded.applied_revision, apply_error = excluded.apply_error, boot_id = excluded.boot_id,
	agent_started_at = excluded.agent_started_at, version = excluded.version, status = excluded.status,
	checks = excluded.checks, in_flight = excluded.in_flight, last_heartbeat_at = excluded.last_heartbeat_at,
	connectivity = excluded.connectivity, updated_at = excluded.updated_at`

// write stores rows and events, then runs extra, in one transaction.
func (s *Service) write(ctx context.Context, rows []rowValues, evs []apiv1.Event, extra ...func(*store.Tx) error) error {
	if len(rows) == 0 && len(evs) == 0 && len(extra) == 0 {
		return nil
	}
	st := s.src.Store()
	if st == nil {
		return apiv1.NewError(apiv1.CodeUnavailable, "controller store is not open")
	}
	return st.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		for _, r := range rows {
			if _, err := tx.Exec(upsertRow, r...); err != nil {
				return err
			}
		}
		for _, ev := range evs {
			if _, err := tx.Append(ev); err != nil {
				return err
			}
		}
		for _, f := range extra {
			if err := f(tx); err != nil {
				return err
			}
		}
		return nil
	})
}

// flush writes every dirty node row in one transaction. It holds recMu so
// it never overwrites a revision Reconcile is publishing.
func (s *Service) flush(ctx context.Context) error {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	now := s.now()
	s.mu.Lock()
	var (
		rows  []rowValues
		dirty []*nodeState
	)
	for _, ns := range s.nodes {
		if ns.dirty {
			rows = append(rows, rowLocked(ns, now))
			dirty = append(dirty, ns)
			ns.dirty = false
		}
	}
	edges := s.takeEdgeRowsLocked()
	dnsRows := s.takeDNSRowsLocked()
	s.mu.Unlock()
	var extra []func(*store.Tx) error
	if len(edges) > 0 {
		extra = append(extra, saveEdgeRows(edges, now))
	}
	if len(dnsRows) > 0 {
		extra = append(extra, saveDNSRows(dnsRows))
	}
	if err := s.write(ctx, rows, nil, extra...); err != nil {
		s.retryEdgeRows(edges)
		s.retryDNSRows(dnsRows)
		s.mu.Lock()
		for _, ns := range dirty {
			ns.dirty = true
		}
		s.mu.Unlock()
		return err
	}
	return nil
}

func nodeEvent(typ string, actor apiv1.Actor, id string, data map[string]any) apiv1.Event {
	ev := apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceNode, ID: id}}
	if data != nil {
		ev.Data, _ = json.Marshal(data)
	}
	return ev
}

// ---- snapshots ----

// reconcileIfChanged rebuilds snapshots when the event log advanced or a
// node's peer delivery mode or edge features changed.
func (s *Service) reconcileIfChanged(ctx context.Context) error {
	st := s.src.Store()
	if st == nil {
		return nil
	}
	var seq uint64
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		seq, err = r.LastSeq()
		return err
	}); err != nil {
		return err
	}
	s.recMu.Lock()
	same := seq == s.lastSeq
	s.recMu.Unlock()
	if same && !s.modeDirty.Load() && !s.edgeDirty.Load() {
		return nil
	}
	return s.Reconcile(ctx)
}

// clusterState is everything snapshots are built from, read in one
// consistent transaction.
type clusterState struct {
	seq     uint64
	nodes   []apiv1.NodeIdentity
	sites   map[string]apiv1.Site
	groups  map[string]apiv1.Group
	shares  map[string]apiv1.Share
	members map[string][]apiv1.ShareMember // by node ID, in share ID order
	// byShare and nodeByID give each membership its peers (card 10).
	byShare  map[string][]apiv1.ShareMember // by share ID, in node ID order
	nodeByID map[string]apiv1.NodeIdentity
	// services are the published services in ID order (card 11).
	services []apiv1.Service
	// blocked are suspended customers and why (card 19).
	blocked map[string]apiv1.SuspensionReason
	// lost are memberships (ShareMemberID) placement skips (card 12).
	lost map[string]bool
	// actions are pending share actions by ShareMemberID (card 24).
	actions map[string][]apiv1.ShareAction
	// nodeActs are pending node actions by node ID (card 37b).
	nodeActs map[string][]apiv1.NodeAction
	// routing is the zone routes' delivery (card 13).
	routing *routing.Plan
	// caches are proxy services' purge states by service ID (card 26).
	caches map[string]apiv1.ServiceCache
	// tls is the certificate material and challenges (card 27).
	tls *certs.Delivery
	// rollouts are the services' active staged rollouts (card 28).
	rollouts publish.Rollouts
	// transport are the peer transport settings (card 36); nil: defaults.
	transport *apiv1.TransportSettings
	// settings are the cluster settings delivery (card ST1); nil: none yet.
	settings *apiv1.NodeClusterSettings
	// agent are the agent settings records by group or node ID (card 42b).
	agent map[string]apiv1.AgentSettings
	// links are the link policies by node ID, seen from that node (card 42c).
	links map[string][]apiv1.NodeLinkPolicy
	// peerMode are the nodes whose memberships are delivered as peer sets
	// (card 40 follow-up) instead of inline peers.
	peerMode map[string]bool
	// refused are the service specs held for unbound credential_refs (card
	// 26c), reported to Options.CredentialRefused.
	refused []publish.CredentialRefusal
	// originCreds are the stored origin.s3 credentials by ID and uploads
	// the pending import uploads by node ID (card ST3).
	originCreds map[string]apiv1.NodeOriginCredential
	uploads     map[string][]string
	// endpoint is the controller node listener endpoint (card ST5).
	endpoint *apiv1.ControllerEndpoint
	// reach are the node reachability records (card PD1).
	reach map[string]apiv1.NodeReach
	// zones are the valid zone routes (card 13).
	zones []apiv1.ZoneRoute
	// endpoints are the nodes' reachability for peer links and failing
	// the direct links (server -> puller) seen failing (card PD3).
	endpoints map[string]apiv1.LinkEndpoint
	failing   map[[2]string]bool
	// syncPeers are the cache sync candidates by service ID (v42).
	syncPeers map[string][]apiv1.NodeIdentity
	// geoip is the controller's IP geolocation database (contract v44),
	// delivered to lookups of global zones and edges with country rules;
	// nil: none yet.
	geoip *apiv1.NodeGeoIP
	// countries are the versions of services and drafts with country rules:
	// the edges they select need the database, also those that have another
	// version (needsGeoIP).
	countries []apiv1.Service
	// edge decides which edges may have which services (contract v47);
	// urlKeys are the stored signing keys by ID, without the keys.
	edge    *publish.EdgePolicy
	urlKeys map[string]apiv1.NodeURLKey
	// dns are the hosted domains' delivery to nameservers (contract v48).
	dns *dnsDelivery
}

func readState(r *store.ReadTx, creds map[string][]string, reports publish.EdgeReports) (clusterState, error) {
	cs := clusterState{sites: map[string]apiv1.Site{}, groups: map[string]apiv1.Group{},
		shares: map[string]apiv1.Share{}, members: map[string][]apiv1.ShareMember{},
		byShare: map[string][]apiv1.ShareMember{}, nodeByID: map[string]apiv1.NodeIdentity{}}
	var err error
	if cs.seq, err = r.LastSeq(); err != nil {
		return cs, err
	}
	err = listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
		n, err := decodeNode(res)
		cs.nodes = append(cs.nodes, n)
		cs.nodeByID[n.ID] = n
		return err
	})
	if err != nil {
		return cs, err
	}
	err = listAll(r, apiv1.ResourceSite, func(res store.Resource) error {
		l, err := decodeLabel(res)
		cs.sites[l.ID] = l.site()
		return err
	})
	if err != nil {
		return cs, err
	}
	err = listAll(r, apiv1.ResourceGroup, func(res store.Resource) error {
		l, err := decodeLabel(res)
		cs.groups[l.ID] = l.group()
		return err
	})
	if err != nil {
		return cs, err
	}
	err = listAll(r, apiv1.ResourceShare, func(res store.Resource) error {
		var sh apiv1.Share
		if err := json.Unmarshal(res.Data, &sh); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode share")
		}
		sh.Revision = res.Revision
		cs.shares[sh.ID] = sh
		return nil
	})
	if err != nil {
		return cs, err
	}
	err = listAll(r, apiv1.ResourceShareMember, func(res store.Resource) error {
		var m apiv1.ShareMember
		if err := json.Unmarshal(res.Data, &m); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode share member")
		}
		m.Revision = res.Revision
		cs.members[m.NodeID] = append(cs.members[m.NodeID], m)
		cs.byShare[m.ShareID] = append(cs.byShare[m.ShareID], m)
		return nil
	})
	if err != nil {
		return cs, err
	}
	var stored []apiv1.Service
	err = listAll(r, apiv1.ResourceService, func(res store.Resource) error {
		var sv apiv1.Service
		if err := json.Unmarshal(res.Data, &sv); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode service")
		}
		sv.Revision = res.Revision
		stored = append(stored, sv)
		// One bad record must not block every snapshot.
		if sv.Validate() == nil {
			cs.services = append(cs.services, sv)
		}
		return nil
	})
	if err != nil {
		return cs, err
	}
	if cs.caches, err = publish.ReadServiceCaches(r); err != nil {
		return cs, err
	}
	if cs.nodeActs, err = pendingNodeActions(r); err != nil {
		return cs, err
	}
	if cs.actions, err = pendingShareActions(r); err != nil {
		return cs, err
	}
	if cs.blocked, err = tenancy.Blocked(r); err != nil {
		return cs, err
	}
	if cs.rollouts, err = publish.ReadRollouts(r); err != nil {
		return cs, err
	}
	// Card 26c: specs whose credential_ref is not bound to their owner
	// under the current registry reach neither snapshots nor routing.
	// Card ST3: stored origin.s3 credentials (metadata); referenced by ID
	// they are bound like their name.
	if cs.originCreds, err = readOriginCredentials(r); err != nil {
		return cs, err
	}
	if cs.urlKeys, err = readURLKeys(r); err != nil {
		return cs, err
	}
	// Paths of protected services stay closed (contract v47) also while the
	// service itself is held below or its record is not valid.
	cs.edge = &publish.EdgePolicy{Guards: publish.ComputeGuards(stored, cs.rollouts), Reports: reports}
	cs.services, cs.refused = publish.HoldRefusedCredentials(cs.services, cs.rollouts, expandRegistry(creds, cs.originCreds))
	err = listAll(r, apiv1.ResourceZone, func(res store.Resource) error {
		var z apiv1.ZoneRoute
		if err := json.Unmarshal(res.Data, &z); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode zone route")
		}
		z.Revision = res.Revision
		z.Normalize()
		if z.Validate() == nil {
			cs.zones = append(cs.zones, z)
		}
		return nil
	})
	if err != nil {
		return cs, err
	}
	if cs.geoip, err = readGeoIP(r); err != nil {
		return cs, err
	}
	if cs.countries, err = readCountryRules(r, stored, cs.rollouts); err != nil {
		return cs, err
	}
	cs.planRouting()
	// Cache sync (v42): the agent-role edges of each syncing service.
	cs.syncPeers = publish.CacheSyncCandidates(cs.services, cs.nodes, cs.edge)
	return cs, nil
}

// planRouting computes the zone routes' delivery from cs; reconcile runs
// it again once the reach records (edge exposure, card PD3) are read.
func (cs *clusterState) planRouting() {
	svcs := make(map[string]apiv1.Service, len(cs.services))
	for _, sv := range cs.services {
		svcs[sv.ID] = sv
	}
	cs.routing = routing.Build(routing.Inputs{Routes: cs.zones, Nodes: cs.nodes, Services: svcs, Shares: cs.shares,
		Blocked: cs.blocked, Effective: cs.rollouts.Effective, Member: func(node, share string) bool {
			for _, m := range cs.members[node] {
				if m.ShareID == share {
					return true
				}
			}
			return false
		}, Internal: cs.internal, Sites: cs.sites, Edge: cs.edge})
}

// listAll pages through every live resource of kind.
func listAll(r *store.ReadTx, kind apiv1.ResourceKind, fn func(store.Resource) error) error {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			if err := fn(res); err != nil {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

// build returns node n's snapshot content (revision unset) and its hash,
// in the node's peer delivery mode (cs.peerMode). Cards that add snapshot
// content extend buildMode and clusterState.
func build(cs clusterState, n apiv1.NodeIdentity) (apiv1.ClusterSnapshot, string) {
	return buildMode(cs, n, cs.peerMode[n.ID])
}

// buildMode is build with memberships delivered as peer sets (peerSets)
// or with inline peers.
func buildMode(cs clusterState, n apiv1.NodeIdentity, peerSets bool) (apiv1.ClusterSnapshot, string) {
	snap := apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: n.ID, Node: n, Groups: []apiv1.Group{}}
	if site, ok := cs.sites[n.SiteID]; ok && n.SiteID != "" {
		snap.Site = &site
	}
	for _, g := range n.GroupIDs {
		if grp, ok := cs.groups[g]; ok {
			snap.Groups = append(snap.Groups, grp)
		}
	}
	snap.Shares = nodeShares(cs, n, peerSets)
	// Staged rollouts (card 28): nodes not yet released get the previous spec.
	// Edges without a protecting feature of a service do not get it (v47).
	snap.Services = publish.NodeServicesWith(cs.services, n, snap.Shares, cs.rollouts, cs.edge)
	for i := range snap.Services {
		if id := snap.Services[i].CustomerID; id != "" {
			snap.Services[i].Suspended = cs.blocked[id]
		}
	}
	// Zone routing (card 13): edges learn their own host names and the
	// lookups that route to them; lookups get their routes.
	cs.routing.Decorate(n.ID, snap.Services)
	publish.DecoratePurges(snap.Services, cs.caches)
	// Cache sync (v42): the service's other agent-role edges.
	publish.DecorateCacheSync(snap.Services, n, cs.syncPeers)
	// Cache to share (v43): this node's folder of each service's cache share.
	publish.DecorateCacheShare(snap.Services, snap.Shares)
	// TLS (card 27): the certificates the delivered services use, and
	// pending ACME challenges for their domains.
	snap.Certificates, snap.Challenges = cs.tls.For(snap.Services)
	if n.Membership == apiv1.MembershipApproved {
		snap.Routes = cs.routing.LookupRoutes(n.ID)
		// Lookup HTTPS (card 13b): the certificates of its routes' services.
		snap.Certificates = cs.tls.ForRoutes(snap.Certificates, snap.Routes)
		// The zone hostnames' pending challenges, if its edge role answers them.
		snap.Challenges = cs.tls.ChallengesForRoutes(snap.Challenges, n, snap.Routes)
		// Peer transport settings (card 36), once changed from defaults.
		snap.Transport = cs.transport
		// Resolved agent settings (card 42b), once any level sets one.
		snap.Agent, snap.NodeSettings = resolveAgent(cs, n)
		// Link policies joining it to peers (card 42c).
		snap.LinkPolicies = cs.links[n.ID]
		// Agent-side automation actions (card 37b) until acknowledged.
		snap.Actions = cs.nodeActs[n.ID]
		// Cluster settings (card ST1), once the document exists.
		snap.Settings = cs.settings
		// Stored origin credentials its services use (card ST3; references
		// only) and file credentials an operator asked it to upload. A held
		// edge serves nothing, so it gets no references (card ST6): its
		// fetches are refused until it is released.
		if n.Delivery != apiv1.DeliveryHeld {
			snap.OriginCredentials = originRefs(snap.Services, cs.originCreds)
			// And the signing keys of signed URLs (contract v47).
			snap.URLKeys = urlKeyRefs(snap.Services, cs.urlKeys)
		}
		snap.CredentialUploads = cs.uploads[n.ID]
		// Controller node listener URL (card ST5), once changed; per node
		// or group controller URLs (card PD1) win.
		snap.Controller = cs.endpoint
		res := apiv1.ResolveReach(cs.reach, n.ID, n.GroupIDs)
		if len(res.ControllerURLs) > 0 {
			snap.Controller = &apiv1.ControllerEndpoint{URLs: res.ControllerURLs}
		}
		// Only once the controller has an address to dial: a node told
		// controller_dials stops dialing itself, so a group-level mode on a
		// node without a control address would strand it.
		if res.Mode == apiv1.ReachControllerDials && res.Address(apiv1.ReachRoleControl) != "" {
			snap.Reach = &apiv1.NodeReachDelivery{Mode: res.Mode}
		}
		// Reversed, impossible or re-addressed peer links (card PD3).
		snap.PeerLinks = peerLinks(cs, n, snap.Shares, snap.Services, snap.Routes)
		// IP geolocation database (contracts v44 and v47).
		if needsGeoIP(&cs, n, &snap) {
			snap.GeoIP = cs.geoip
		}
		// Hosted DNS domains (contract v48, dns.go).
		snap.Nameserver = nodeNameserver(&cs, n)
	}
	content, _ := json.Marshal(struct {
		Node   apiv1.NodeIdentity `json:"node"`
		Site   *apiv1.Site        `json:"site"`
		Groups []apiv1.Group      `json:"groups"`
		// omitempty: nodes without shares keep the hash (and revision)
		// they had before shares existed.
		Shares []apiv1.NodeShare `json:"shares,omitempty"`
		// Same for services (card 11) and routes (card 13).
		Services []apiv1.NodeService `json:"services,omitempty"`
		Routes   []apiv1.NodeRoute   `json:"routes,omitempty"`
		// And certificates/challenges (card 27).
		Certificates []apiv1.NodeCertificate `json:"certificates,omitempty"`
		Challenges   []apiv1.NodeChallenge   `json:"challenges,omitempty"`
		// And transport settings (card 36).
		Transport *apiv1.TransportSettings `json:"transport,omitempty"`
		// And node actions (card 37b).
		Actions []apiv1.NodeAction `json:"actions,omitempty"`
		// And agent settings (card 42b).
		Agent *apiv1.AgentEffective `json:"agent,omitempty"`
		// And link policies (card 42c).
		LinkPolicies []apiv1.NodeLinkPolicy `json:"link_policies,omitempty"`
		// And cluster settings (card ST1).
		Settings *apiv1.NodeClusterSettings `json:"settings,omitempty"`
		// And node settings and origin credential references (card ST3).
		NodeSettings      *apiv1.NodeSettingsDelivery  `json:"node_settings,omitempty"`
		OriginCredentials []apiv1.NodeOriginCredential `json:"origin_credentials,omitempty"`
		CredentialUploads []string                     `json:"credential_uploads,omitempty"`
		// And the controller endpoint (card ST5).
		Controller *apiv1.ControllerEndpoint `json:"controller,omitempty"`
		// And the reach mode (card PD1).
		Reach *apiv1.NodeReachDelivery `json:"reach,omitempty"`
		// And peer links (card PD3).
		PeerLinks []apiv1.PeerLink `json:"peer_links,omitempty"`
		// And the geolocation database (contract v44).
		GeoIP *apiv1.NodeGeoIP `json:"geoip,omitempty"`
		// And the signing key references (contract v47).
		URLKeys []apiv1.NodeURLKey `json:"url_keys,omitempty"`
		// And the nameserver (contract v48).
		Nameserver *apiv1.NodeNameserver `json:"nameserver,omitempty"`
	}{snap.Node, snap.Site, snap.Groups, snap.Shares, snap.Services, snap.Routes, snap.Certificates, snap.Challenges, snap.Transport, snap.Actions, snap.Agent,
		snap.LinkPolicies, snap.Settings, snap.NodeSettings, snap.OriginCredentials, snap.CredentialUploads, snap.Controller, snap.Reach, snap.PeerLinks, snap.GeoIP, snap.URLKeys,
		snap.Nameserver})
	sum := sha256.Sum256(content)
	return snap, hex.EncodeToString(sum[:])
}

// resolveAgent is n's resolved agent settings (card 42b): its own record
// over its defaults group's; nil while nothing is set, so snapshots and
// hashes stay as before.
func resolveAgent(cs clusterState, n apiv1.NodeIdentity) (*apiv1.AgentEffective, *apiv1.NodeSettingsDelivery) {
	if len(cs.agent) == 0 {
		return nil, nil
	}
	// Card ST3: the cluster default record is the last level.
	res := resolveNode(cs, n)
	eff := res.Effective
	if eff.IsZero() {
		return nil, res.Delivery()
	}
	return &eff, res.Delivery()
}

// nodeShares lists the memberships delivered to n: only approved nodes get
// them, and only memberships whose share exists and whose path is valid
// for the node's platform (the controller validated it on write; this
// keeps one bad record from blocking the whole snapshot). With peerSets
// the peers are left to the share's peer set (card 40 follow-up), so
// share-mates' liveness and addresses never change n's snapshot.
func nodeShares(cs clusterState, n apiv1.NodeIdentity, peerSets bool) []apiv1.NodeShare {
	if n.Membership != apiv1.MembershipApproved {
		return nil
	}
	var out []apiv1.NodeShare
	for _, m := range cs.members[n.ID] {
		sh, ok := cs.shares[m.ShareID]
		if !ok || len(out) >= apiv1.MaxNodeShares {
			continue
		}
		if p, err := apiv1.CleanLocalPath(n.Platform.OS, m.Path); err != nil || p != m.Path {
			continue
		}
		ns := apiv1.NodeShare{ShareID: sh.ID, Name: sh.Name, Role: m.Role, Path: m.Path,
			Paused: sh.Paused || m.Paused, Policy: sh.Policy, ShareRevision: sh.Revision, MemberRevision: m.Revision,
			Actions: cs.actions[apiv1.ShareMemberID(n.ID, sh.ID)]}
		if peerSets {
			ns.PeerSet = true
		} else {
			ns.Peers = sharePeers(cs, sh.ID, n.ID)
		}
		out = append(out, ns)
	}
	return out
}

// sharePeers lists share's other members on approved nodes, with the peer
// listener address each last reported (card 10). Receivers pull from the
// sending ones; senders serve only the receiving ones listed here, so a
// revoked node drops out of every peer list with its next snapshot. Site,
// groups and Lost feed replica placement (card 12). Only agents without
// apiv1.CapabilityPeerSets get them inline.
func sharePeers(cs clusterState, share, self string) []apiv1.SharePeer {
	var out []apiv1.SharePeer
	for _, m := range cs.byShare[share] {
		pn, ok := cs.nodeByID[m.NodeID]
		if m.NodeID == self || !ok || pn.Membership != apiv1.MembershipApproved || len(out) >= apiv1.MaxSharePeers {
			continue
		}
		out = append(out, peerEntry(cs, m, pn, share))
	}
	return out
}

// lostLocked marks the memberships placement must skip: the node never
// reported, is offline, or reported the folder rejected or unavailable
// (placement.LostReason). Each of those transitions is an event, so the
// next reconcile sees it. Callers hold s.mu.
func (s *Service) lostLocked(cs clusterState) map[string]bool {
	out := map[string]bool{}
	for share, ms := range cs.byShare {
		for _, m := range ms {
			if s.lostReasonLocked(m.NodeID, share) != "" {
				out[apiv1.ShareMemberID(m.NodeID, share)] = true
			}
		}
	}
	return out
}

func (s *Service) lostReasonLocked(node, share string) string {
	ns := s.nodes[node]
	if ns == nil || ns.lastHB.IsZero() {
		return placement.LostReason(apiv1.ConnUnknown, "")
	}
	return placement.LostReason(ns.conn, ns.shares[share].State)
}

// LostReason says why node's membership of share does not count for
// replica placement ("": it does).
func (s *Service) LostReason(node, share string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lostReasonLocked(node, share)
}

// Reconcile rebuilds every node's snapshot and bumps the desired revision
// of each node whose content changed, waking its waiting poll.
func (s *Service) Reconcile(ctx context.Context) error {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	return s.reconcileLocked(ctx)
}

// reconcileCovering publishes the writes committed so far: it returns as
// soon as a rebuild that read the event log after them has finished, so
// concurrent writers share one rebuild instead of queueing one each
// (card 40: at 500 nodes a rebuild takes a noticeable fraction of a
// second).
func (s *Service) reconcileCovering(ctx context.Context) error {
	st := s.src.Store()
	if st == nil {
		return apiv1.NewError(apiv1.CodeUnavailable, "controller store is not open")
	}
	var target uint64
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		target, err = r.LastSeq()
		return err
	}); err != nil {
		return err
	}
	s.recMu.Lock()
	defer s.recMu.Unlock()
	if s.lastSeq >= target {
		return nil // a rebuild read the log after these writes
	}
	return s.reconcileLocked(ctx)
}

type built struct {
	snap apiv1.ClusterSnapshot
	hash string
}

// buildAll builds every node's snapshot of cs. build only reads cs, so
// nodes are built in parallel.
func buildAll(cs clusterState) []built {
	out := make([]built, len(cs.nodes))
	workers := min(runtime.GOMAXPROCS(0), max(len(cs.nodes)/32, 1))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := int(next.Add(1)) - 1; i < len(cs.nodes); i = int(next.Add(1)) - 1 {
				out[i].snap, out[i].hash = build(cs, cs.nodes[i])
			}
		}()
	}
	wg.Wait()
	return out
}

// reconcileLocked is Reconcile; callers hold recMu. Snapshots are built
// outside s.mu so heartbeats and health reads are not held up meanwhile
// (card 40); revisions and hashes only change under recMu, so comparing
// afterwards is safe.
func (s *Service) reconcileLocked(ctx context.Context) error {
	st := s.src.Store()
	if st == nil {
		return apiv1.NewError(apiv1.CodeUnavailable, "controller store is not open")
	}
	var cs clusterState
	s.edgeDirty.Store(false) // this rebuild reads the current reports
	reports, edgeGen := s.edgeReports()
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		reg := s.opts.OriginCredentials
		if s.opts.CredentialRegistry != nil {
			reg = s.opts.CredentialRegistry()
		}
		cs, err = readState(r, reg, reports)
		if err == nil {
			err = s.readDNS(r, &cs) // hosted DNS delivery (contract v48)
		}
		if err == nil && s.opts.TLS != nil {
			cs.tls, err = s.opts.TLS(r)
		}
		if err == nil && s.opts.Transport != nil {
			cs.transport, err = s.opts.Transport(r)
		}
		if err == nil && s.opts.Settings != nil {
			cs.settings, err = s.opts.Settings(r)
		}
		if err == nil && s.opts.Endpoint != nil {
			cs.endpoint = s.opts.Endpoint()
		}
		if err == nil {
			cs.reach, err = s.readReach(r)
			if err == nil && len(cs.reach) > 0 {
				cs.planRouting() // node and group exposure (card PD3)
			}
		}
		if err == nil && s.opts.AgentSettings != nil {
			if cs.agent, err = s.opts.AgentSettings(r); err == nil {
				cs.dns.names.Reserve(cs.nodes, cs.agent) // typed names win (contract v50)
			}
		}
		if err == nil && s.opts.LinkPolicies != nil {
			var ps []apiv1.LinkPolicy
			if ps, err = s.opts.LinkPolicies(r); err == nil {
				cs.links = apiv1.LinkPoliciesByNode(ps)
			}
		}
		return err
	}); err != nil {
		s.edgeDirty.Store(true) // not read after all; the next step retries
		return err
	}
	s.setReach(cs)
	s.preparePeerLinks(&cs)
	if s.opts.CredentialRefused != nil && len(cs.refused) > 0 {
		s.opts.CredentialRefused(ctx, cs.refused)
	}
	var (
		changed []built
		rows    []rowValues
	)
	s.modeDirty.Store(false) // this rebuild reads the current modes
	s.mu.Lock()
	cs.lost = s.lostLocked(cs)
	s.noteNeededLocked(&cs, edgeGen)
	cs.uploads = s.pendingUploadsLocked()
	// Peer delivery modes (card 40 follow-up). Nodes not heard from since
	// this controller started are built as peer-set nodes first; one whose
	// persisted hash matches only the inline build keeps that mode until
	// its agent says otherwise, so a restart moves no revisions.
	cs.peerMode = make(map[string]bool, len(cs.nodes))
	unknown := map[string]string{} // node ID -> persisted hash
	for _, n := range cs.nodes {
		ns := s.nodes[n.ID]
		switch {
		case ns != nil && ns.modeKnown:
			cs.peerMode[n.ID] = ns.peerMode
		default:
			cs.peerMode[n.ID] = true
			if ns != nil && ns.desired > 0 && ns.hash != "" {
				unknown[n.ID] = ns.hash
			}
		}
	}
	s.mu.Unlock()
	all := buildAll(cs)
	inferred := map[string]bool{}
	for i, n := range cs.nodes {
		if h, ok := unknown[n.ID]; ok && all[i].hash != h {
			if snap, hash := buildMode(cs, n, false); hash == h {
				all[i] = built{snap, hash}
				inferred[n.ID], cs.peerMode[n.ID] = false, false
				continue
			}
		}
		if _, ok := unknown[n.ID]; ok {
			inferred[n.ID] = true
		}
	}
	nextSets, goneSets := diffPeerSets(cs, s.peerSets)
	plan := s.planPeerSets(nextSets, goneSets)
	now := s.now()
	s.mu.Lock()
	for i, n := range cs.nodes {
		snap, hash := all[i].snap, all[i].hash
		ns := s.nodes[n.ID]
		if ns == nil {
			ns = &nodeState{id: n.ID, conn: apiv1.ConnUnknown, wake: make(chan struct{})}
			s.nodes[n.ID] = ns
		}
		ns.noteURLKeysLocked(s, &snap, cs.urlKeys)
		if mode, ok := inferred[n.ID]; ok && !ns.modeKnown {
			ns.peerMode, ns.modeKnown = mode, true
		}
		if ns.hash == hash && ns.desired > 0 {
			if ns.snap == nil { // after restart: same content, same revision
				snap.Revision, snap.GeneratedAt = ns.desired, now
				ns.setSnap(&snap)
			}
			continue
		}
		snap.Revision, snap.GeneratedAt = ns.desired+1, now
		changed = append(changed, built{snap, hash})
		// Persist the new revision with the current health fields.
		tmp := *ns
		tmp.desired, tmp.hash = snap.Revision, hash
		rows = append(rows, rowLocked(&tmp, now))
	}
	s.mu.Unlock()
	// Peer sets are persisted before any agent can be sent their new
	// revisions, so a restarted controller can serve deltas from them.
	var extra []func(*store.Tx) error
	if !plan.empty() {
		extra = append(extra, plan.persist(now))
	}
	if err := s.write(ctx, rows, nil, extra...); err != nil {
		s.edgeDirty.Store(true) // no edge gets this rebuild; the next step retries
		return err
	}
	s.mu.Lock()
	wake := map[string]bool{}
	for _, c := range changed {
		ns := s.nodes[c.snap.NodeID]
		snap := c.snap
		ns.desired, ns.hash = snap.Revision, c.hash
		ns.setSnap(&snap)
		wake[ns.id] = true
	}
	// Peer sets change with the snapshots built from the same state, so a
	// new membership's snapshot and its peer set arrive together.
	s.applyPeerSetsLocked(plan)
	for _, n := range nextSets {
		if len(n.diff) == 0 {
			continue // loaded set filled in, unchanged
		}
		for _, m := range cs.byShare[n.share] {
			if ns := s.nodes[m.NodeID]; ns != nil && ns.snap != nil && cs.peerMode[m.NodeID] {
				wake[m.NodeID] = true
			}
		}
	}
	for id := range wake {
		ns := s.nodes[id]
		close(ns.wake)
		ns.wake = make(chan struct{})
	}
	s.mu.Unlock()
	prevSeq := s.lastSeq
	s.lastSeq = cs.seq
	s.builtSeq.Store(cs.seq)
	if s.opts.Rebuilt != nil && cs.seq != prevSeq {
		s.opts.Rebuilt()
	}
	if len(changed) > 0 {
		s.log.Debug("cluster snapshots updated", "nodes", len(changed))
	}
	return nil
}

// Snapshot returns node id's current desired snapshot.
func (s *Service) Snapshot(id string) (apiv1.ClusterSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ns := s.nodes[id]; ns != nil && ns.snap != nil {
		return *ns.snap, true
	}
	return apiv1.ClusterSnapshot{}, false
}

// Acknowledged counts the online nodes whose desired snapshot satisfies
// has (want) and how many of them applied that snapshot (acked). ACME
// issuance (card 27) waits on it before asking the CA to validate.
func (s *Service) Acknowledged(has func(*apiv1.ClusterSnapshot) bool) (want, acked int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ns := range s.nodes {
		if ns.snap == nil || ns.conn != apiv1.ConnOnline || !has(ns.snap) {
			continue
		}
		want++
		if ns.applied >= ns.desired {
			acked++
		}
	}
	return want, acked
}

// ServiceAcks reports every node's desired and acknowledged revision of
// service id (card 28), with the event-log position the desired snapshots
// were built from. Nodes without a built snapshot are left out.
func (s *Service) ServiceAcks(id string) (uint64, map[string]publish.NodeAck) {
	seq := s.builtSeq.Load()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]publish.NodeAck, len(s.nodes))
	for nid, ns := range s.nodes {
		if ns.snap == nil {
			continue
		}
		a := publish.NodeAck{Conn: ns.conn, ApplyError: ns.applyErr, Since: ns.snap.GeneratedAt}
		if a.Conn == "" {
			a.Conn = apiv1.ConnUnknown
		}
		for _, sv := range ns.snap.Services {
			if sv.ServiceID == id {
				a.Desired = sv.Revision
				break
			}
		}
		if ns.ackedKnown {
			a.Applied, a.AppliedKnown = ns.acked[id], true
		}
		if ns.applied == ns.desired && ns.applyErr == "" {
			a.InSync = true
		}
		out[nid] = a
	}
	return seq, out
}

// TransportAcks reports every node's desired and acknowledged peer
// transport settings revision (card 36; 0: built-in defaults). Nodes
// without a built snapshot are left out.
func (s *Service) TransportAcks() map[string]publish.NodeAck {
	return s.revAcks(transportRev, func(ns *nodeState) uint64 { return ns.ackedTransport })
}

// SettingsAcks reports every node's desired and acknowledged cluster
// settings revision (card ST1; 0: no document). Nodes without a built
// snapshot are left out.
func (s *Service) SettingsAcks() map[string]publish.NodeAck {
	return s.revAcks(settingsRev, func(ns *nodeState) uint64 { return ns.ackedSettings })
}

func (s *Service) revAcks(desired func(*apiv1.ClusterSnapshot) uint64, acked func(*nodeState) uint64) map[string]publish.NodeAck {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]publish.NodeAck, len(s.nodes))
	for nid, ns := range s.nodes {
		if ns.snap == nil {
			continue
		}
		a := publish.NodeAck{Conn: ns.conn, ApplyError: ns.applyErr, Since: ns.snap.GeneratedAt, Desired: desired(ns.snap)}
		if a.Conn == "" {
			a.Conn = apiv1.ConnUnknown
		}
		if ns.ackedKnown {
			a.Applied, a.AppliedKnown = acked(ns), true
		}
		a.InSync = ns.applied == ns.desired && ns.applyErr == ""
		out[nid] = a
	}
	return out
}

// AgentAck is one node's resolved agent settings (card 42b): what its
// current snapshot carries and what its acknowledged one did.
type AgentAck struct {
	Conn         apiv1.Connectivity
	ApplyError   string
	Desired      apiv1.AgentEffective
	Applied      apiv1.AgentEffective
	AppliedKnown bool
	// DesiredValues/AppliedValues are the node settings hashes (card ST3;
	// "": none set).
	DesiredValues, AppliedValues string
}

// AgentAcks reports every node with a built snapshot.
func (s *Service) AgentAcks() map[string]AgentAck {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]AgentAck, len(s.nodes))
	for nid, ns := range s.nodes {
		if ns.snap == nil {
			continue
		}
		a := AgentAck{Conn: ns.conn, ApplyError: ns.applyErr, Desired: agentOf(ns.snap), DesiredValues: valuesOf(ns.snap)}
		if a.Conn == "" {
			a.Conn = apiv1.ConnUnknown
		}
		if ns.ackedKnown {
			a.Applied, a.AppliedKnown, a.AppliedValues = ns.ackedAgent, true, ns.ackedValues
		}
		out[nid] = a
	}
	return out
}

// HeartbeatSeconds is the longest the controller holds a poll; agents
// report at least this often.
func (s *Service) HeartbeatSeconds() int { return max(int(s.opts.Heartbeat/time.Second), 1) }

// Redeliver re-sends the current snapshot to each listed node under a new
// revision (drift reconciliation, card 28): the agent re-applies and
// acknowledges it. It returns the nodes that had a snapshot.
func (s *Service) Redeliver(ctx context.Context, ids []string) ([]string, error) {
	var out []string
	s.mu.Lock()
	for _, id := range ids {
		if ns := s.nodes[id]; ns != nil && ns.snap != nil {
			ns.hash = ""
			out = append(out, id)
		}
	}
	s.mu.Unlock()
	if len(out) == 0 {
		return nil, nil
	}
	s.log.Info("re-sending cluster snapshots", "nodes", len(out))
	return out, s.Reconcile(ctx)
}

// Drifted lists the connected nodes without an apply error whose desired
// snapshot, built more than grace ago, is still not applied (card 28).
// Disconnected nodes are left out: they get it when they reconnect.
func (s *Service) Drifted(grace time.Duration) []string {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id, ns := range s.nodes {
		if ns.snap == nil || ns.conn != apiv1.ConnOnline || ns.applyErr != "" || ns.applied == ns.desired {
			continue
		}
		if now.Sub(ns.snap.GeneratedAt) >= grace {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

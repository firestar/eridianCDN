package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	apiv1 "eridian/api/v1"
	"eridian/internal/enroll"
)

// Agent-side layout and defaults.
const (
	// Dir is the agent's control state directory inside <data_dir>/node.
	Dir          = "control"
	snapshotFile = "snapshot.json"
	// peerSetsFile holds the share peer sets (card 40 follow-up).
	peerSetsFile = "peer_sets.json"

	defaultAgentWait = DefaultHeartbeat
	// defaultMaxBackoff caps retries of an unreachable controller. Card 40:
	// with 1m, nodes reconnected up to a minute after a controller
	// restart or healed partition, past the 60s stale grace (and spread
	// rejoins over more snapshot rebuilds); 10s keeps reconnects well
	// inside it at ~50 retries/s for 500 nodes while it is down.
	defaultMaxBackoff = 10 * time.Second
	defaultIdlePoll   = 5 * time.Second
	minRequestGap     = time.Second
	probeTimeout      = 5 * time.Second
)

// Probe reports one health check. Probes must be fast; each runs with a
// 5s timeout before every heartbeat.
type Probe func(ctx context.Context) apiv1.HealthCheck

// Agent is the node side of the control stream. It long-polls the
// controller with heartbeats, applies and persists cluster snapshots and
// acknowledges them, and keeps the last applied snapshot through
// partitions and restarts.
type Agent struct {
	Identity *enroll.Client // node certificate and controller URL
	Dir      string         // state directory (<data_dir>/node/control)
	Version  string
	Roles    []apiv1.Role
	Logger   *slog.Logger
	Now      func() time.Time
	// InFlight reports content requests in progress (edge); nil means 0.
	InFlight func() int64
	// ShareReports returns the node's membership states for the next
	// heartbeat (internal/shares); nil sends none.
	ShareReports func() []apiv1.ShareReport
	// Usage returns the edge's cumulative per-service usage counters for
	// the next heartbeat (publish.Edge.Usage); nil sends none.
	Usage func() []apiv1.ServiceUsage
	// PeerAddress is the peer-transfer listener address sent in heartbeats
	// (card 10); ":port" lets the controller fill in the source address.
	PeerAddress string
	// Listeners are the client-facing listeners (lookup, edge) sent in
	// heartbeats (card 17); set before Run.
	Listeners []apiv1.NodeListener
	// EdgeReport returns the edge's features and state for the next
	// heartbeat (contract v47, publish.Edge.Report); nil: no edge role.
	EdgeReport func() *apiv1.EdgeReport
	// LookupReport is the same for the lookup role (routing.Lookup.Report).
	LookupReport func() *apiv1.LookupReport
	// InlinePeers: do not advertise apiv1.CapabilityPeerSets, so the
	// controller lists peers inline in every snapshot as before card 40's
	// follow-up (compatibility tests and the fleet bench baseline).
	InlinePeers bool
	// NodeActionResults returns the outcomes of the node actions in the
	// applied snapshot (card 37b, nodeactions.Runner.Results); set, the
	// agent advertises apiv1.CapabilityNodeActions. nil: no node actions.
	NodeActionResults func() []apiv1.NodeActionResult
	// Config returns the configuration-file report sent with every
	// heartbeat (card ST3); nil sends none.
	Config func() *apiv1.NodeConfigReport
	// ListenTrials returns the node listener changes to report (card
	// ST5, nodesettings.Listeners.Reports); nil sends none.
	ListenTrials func() []apiv1.NodeListenTrialReport
	// DialProbe dials another server's new listener address for a listen
	// probe request (ST5 follow-up); nil: TCP connect.
	DialProbe func(ctx context.Context, addr string) error
	// ControlListen is the node control listener (card PD1) reported in
	// heartbeats; "" without one.
	ControlListen string
	// ReachMode receives the reach mode of the applied snapshot (card PD1:
	// reach.Pool.SetMode); nil: ignored.
	ReachMode func(apiv1.ReachMode)
	// ShareFileOps executes share file uploads and deletes (contract v45,
	// shares.Node.FileOp); set, the agent advertises
	// apiv1.CapabilityShareFiles. nil: none.
	ShareFileOps ShareFileHandler
	// ShareFileRead opens the file of a read operation (contract v46,
	// shares.Node.ReadFile); set, the agent advertises
	// apiv1.CapabilityShareFileRead and ShareFileOps must run list and
	// stat operations. nil: none.
	ShareFileRead ShareFileOpener
	// NameserverReport returns the nameserver's report for the next
	// heartbeat (contract v48, nameserver.Node.Report); nil sends none.
	NameserverReport func() *apiv1.NameserverReport
	// EdgeLogs reads the edge's access logs (contract v47,
	// publish.AccessLogs); nil: operations are ignored.
	EdgeLogs EdgeLogHandler

	MaxBackoff time.Duration // cap for retrying an unreachable controller (default 10s)
	IdlePoll   time.Duration // re-check identity while not approved (default 5s)
	// DrainGrace is how long the edge keeps serving new requests after a
	// drain or maintenance arrives (default DefaultDrainGrace, drain.go).
	DrainGrace time.Duration

	rxBytes atomic.Int64 // control response bytes received
	// peer set updates applied (PeerSetStats)
	peerFull, peerDelta, peerMismatch atomic.Int64

	mu          sync.Mutex
	loaded      bool
	snap        *apiv1.ClusterSnapshot // as delivered (memberships may reference peer sets)
	view        *apiv1.ClusterSnapshot // snap with peer sets filled in, for consumers
	sets        map[string]*heldPeerSet
	applyErr    string
	ctrlBoot    string
	lastContact time.Time
	// heldContact is the last contact of an earlier process (contact.go);
	// snapSum the sha256 of the held snapshot's file; confirmed (and
	// confirmedUp, the host uptime then) the last contact that left the
	// held snapshot in force; saved/savedSum what last_contact.json has.
	heldContact time.Time
	snapSum     string
	confirmed   time.Time
	confirmedUp time.Duration
	saved       time.Time
	savedSum    string
	stoppedAt   time.Time            // drain or maintenance arrived (drain.go)
	uptime      func() time.Duration // tests; nil: hostUptime
	wait        int                  // heartbeat seconds from the controller
	staleAfter  time.Duration
	bootID      string
	startedAt   time.Time
	seq         uint64
	changed     chan struct{}
	nudge       chan struct{}
	probes      []Probe
	telemetry   []func(*apiv1.TelemetryReport)
	tr          *http.Transport
	certSerial  string
	// reachMode is the mode last passed to ReachMode ("" undecided).
	reachMode    apiv1.ReachMode
	reachModeSet bool
	// probeResults are listen probe outcomes for the next heartbeat;
	// probeDone remembers recent ones so a repeated request is answered
	// without dialing again.
	probeResults []apiv1.ListenProbeResult
	probeDone    map[string]apiv1.ListenProbeResult
	// fileOpsSeen are the share file operations started (by ID), so a
	// repeated delivery never runs one twice.
	fileOpsSeen map[string]time.Time
	// logOpsSeen is the same for access log operations.
	logOpsSeen map[string]time.Time
	// runCtx is Run's context (operations started by one exchange keep
	// running after it ends).
	runCtx context.Context
}

// NewAgent returns an agent using identity, keeping state in dir.
func NewAgent(identity *enroll.Client, dir, version string, roles []apiv1.Role, log *slog.Logger) *Agent {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Agent{Identity: identity, Dir: dir, Version: version, Roles: roles, Logger: log}
}

// Name implements lifecycle.Service.
func (a *Agent) Name() string { return "node.control" }

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// initLocked loads the persisted snapshot once and sets the boot identity.
func (a *Agent) initLocked() {
	if a.loaded {
		return
	}
	a.loaded = true
	a.bootID = newBootID()
	a.startedAt = a.now().UTC()
	a.changed = make(chan struct{})
	a.nudge = make(chan struct{}, 1)
	a.staleAfter = DefaultStaleAfter
	b, err := os.ReadFile(filepath.Join(a.Dir, snapshotFile))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			a.Logger.Warn("cannot read persisted cluster snapshot; waiting for the controller", "err", err)
		}
		return
	}
	var s apiv1.ClusterSnapshot
	if err := apiv1.Decode(b, apiv1.SchemaClusterSnapshot, &s); err != nil {
		a.Logger.Warn("discarding unreadable persisted cluster snapshot", "err", err)
		return
	}
	a.snap, a.snapSum = &s, snapshotSum(b)
	a.heldContact = a.loadContactLocked()
	a.loadPeerSetsLocked()
	a.reachModeLocked()
	a.refreshViewLocked()
}

// AddProbe registers a health check; call before Run.
func (a *Agent) AddProbe(p Probe) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.probes = append(a.probes, p)
}

// AddTelemetry registers a contributor that fills its section of the
// heartbeat's telemetry report (card 35); call before Run. Contributors
// must be fast and report cumulative counters since process start.
func (a *Agent) AddTelemetry(f func(*apiv1.TelemetryReport)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.telemetry = append(a.telemetry, f)
}

// telemetryReport collects every contributor's section; nil without
// contributors. An invalid report is dropped (logged), never sent.
func (a *Agent) telemetryReport() *apiv1.TelemetryReport {
	a.mu.Lock()
	fs := slices.Clone(a.telemetry)
	a.mu.Unlock()
	if len(fs) == 0 {
		return nil
	}
	t := &apiv1.TelemetryReport{}
	for _, f := range fs {
		f(t)
	}
	if err := t.Validate(); err != nil {
		a.Logger.Warn("dropping invalid telemetry report", "err", err)
		return nil
	}
	return t
}

// Snapshot returns the last applied cluster snapshot (possibly persisted
// from an earlier run, possibly stale: see Status), with memberships
// delivered as peer sets filled in from them (NodeShare.Peers).
func (a *Agent) Snapshot() (apiv1.ClusterSnapshot, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.initLocked()
	if a.view == nil {
		return apiv1.ClusterSnapshot{}, false
	}
	return *a.view, true
}

// WireSnapshot returns the last applied snapshot as the controller sent
// it (peer-set memberships without peers); the fleet bench measures it.
func (a *Agent) WireSnapshot() (apiv1.ClusterSnapshot, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.initLocked()
	if a.snap == nil {
		return apiv1.ClusterSnapshot{}, false
	}
	return *a.snap, true
}

// ReceivedBytes is the total size of the control responses received.
func (a *Agent) ReceivedBytes() int64 { return a.rxBytes.Load() }

// Changed returns a channel closed at the next snapshot change.
func (a *Agent) Changed() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.initLocked()
	return a.changed
}

// AgentStatus summarizes the agent's connection to the controller.
type AgentStatus struct {
	// Connected: a controller response arrived within stale_after.
	Connected bool
	// LastContact is the last controller response, before the first one the
	// persisted contact of an earlier process (contact.go); zero: unknown.
	LastContact    time.Time
	ControllerBoot string
	Revision       uint64 // applied snapshot revision (0: none)
}

// Status reports the control connection. Consumers treat the snapshot as
// stale while Connected is false (partition or controller down) but keep
// using it: the last known state stays authoritative until replaced.
func (a *Agent) Status() AgentStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.initLocked()
	st := AgentStatus{LastContact: a.lastContact, ControllerBoot: a.ctrlBoot}
	st.Connected = !a.lastContact.IsZero() && a.now().Sub(a.lastContact) < a.staleAfter
	if st.LastContact.IsZero() {
		st.LastContact = a.heldContact
	}
	if a.snap != nil {
		st.Revision = a.snap.Revision
	}
	return st
}

// Nudge sends a heartbeat now (e.g. after a health change), cancelling
// the poll in progress.
func (a *Agent) Nudge() {
	a.mu.Lock()
	a.initLocked()
	ch := a.nudge
	a.mu.Unlock()
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (a *Agent) controllerURL() (string, string, error) {
	// Card ST5: the candidate in use (pushed URLs, the file's, the one
	// enrolled with).
	base := a.Identity.ControllerBase()
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", base, apiv1.Errorf(apiv1.CodeInvalidArgument, "controller_url must be an https URL of the controller node listener, got %q", base)
	}
	return strings.TrimSuffix(u.String(), "/") + "/node/v1/control", base, nil
}

// transport returns the HTTP transport, dropping pooled connections when
// the node certificate changed (rotation) so the next request presents it.
func (a *Agent) transport() *http.Transport {
	serial := ""
	if c := a.Identity.Certificate(); c != nil {
		serial = c.SerialNumber.String()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tr == nil {
		a.tr = &http.Transport{
			TLSClientConfig:     a.Identity.TLSConfig(),
			TLSHandshakeTimeout: 15 * time.Second,
			IdleConnTimeout:     2 * time.Minute,
			MaxIdleConns:        2,
			Proxy:               http.ProxyFromEnvironment,
		}
		a.Identity.ApplyTransport(a.tr)
	}
	if serial != a.certSerial {
		a.certSerial = serial
		a.tr.CloseIdleConnections()
	}
	return a.tr
}

func (a *Agent) health(ctx context.Context) (apiv1.NodeStatus, []apiv1.HealthCheck) {
	a.mu.Lock()
	probes := append([]Probe(nil), a.probes...)
	a.mu.Unlock()
	status := apiv1.StatusOK
	var checks []apiv1.HealthCheck
	seen := map[string]bool{}
	for _, p := range probes {
		pctx, cancel := context.WithTimeout(ctx, probeTimeout)
		c := p(pctx)
		cancel()
		// A malformed check would make the controller refuse the whole
		// heartbeat, so drop it rather than go dark.
		if !checkNameRe.MatchString(c.Name) || seen[c.Name] || len(checks) >= maxChecks {
			a.Logger.Warn("dropping invalid, duplicate or excess health check", "name", c.Name)
			continue
		}
		seen[c.Name] = true
		if !c.Status.Valid() {
			c.Status = apiv1.StatusDegraded
		}
		c.Message = cleanText(c.Message)
		switch {
		case c.Status == apiv1.StatusFailing:
			status = apiv1.StatusFailing
		case c.Status == apiv1.StatusDegraded && status == apiv1.StatusOK:
			status = apiv1.StatusDegraded
		}
		checks = append(checks, c)
	}
	return status, checks
}

// Heartbeat text limits (mirror api/v1 validation).
const (
	maxChecks     = 32
	maxMessageLen = 512
)

var checkNameRe = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

// cleanText makes s acceptable as heartbeat text: control characters
// become spaces and it is cut to maxMessageLen bytes on a rune boundary.
func cleanText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
	if len(s) <= maxMessageLen {
		return s
	}
	cut := maxMessageLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// shareReports collects membership states, dropping any the controller
// would refuse so one bad report never stops heartbeats.
func (a *Agent) shareReports() []apiv1.ShareReport {
	if a.ShareReports == nil {
		return nil
	}
	var out []apiv1.ShareReport
	seen := map[string]bool{}
	for _, r := range a.ShareReports() {
		if len(out) >= apiv1.MaxNodeShares || seen[r.ShareID] || apiv1.ValidateID(r.ShareID, apiv1.PrefixShare) != nil {
			continue
		}
		switch r.State {
		case apiv1.MemberActive, apiv1.MemberPaused, apiv1.MemberRejected, apiv1.MemberUnavailable:
		default:
			continue
		}
		seen[r.ShareID] = true
		r.Message = cleanText(r.Message)
		out = append(out, r)
	}
	return out
}

// Exchange sends one heartbeat, waiting up to wait seconds for a change,
// and applies the snapshot in the response. It reports whether a new
// snapshot was applied.
func (a *Agent) Exchange(ctx context.Context, wait int) (bool, error) {
	st, ok := a.Identity.State()
	if !ok {
		return false, apiv1.NewError(apiv1.CodeFailedPrecondition, "node is not enrolled")
	}
	u, base, err := a.controllerURL()
	if err != nil {
		return false, err
	}
	status, checks := a.health(ctx)
	var inFlight int64
	if a.InFlight != nil {
		inFlight = max(a.InFlight(), 0)
		if a.drainOpen() {
			inFlight = max(inFlight, 1)
		}
	}
	reports := a.shareReports()
	var actResults []apiv1.NodeActionResult
	if a.NodeActionResults != nil {
		actResults = a.NodeActionResults()
		if len(actResults) > apiv1.MaxReportedActionResults {
			actResults = actResults[:apiv1.MaxReportedActionResults]
		}
	}
	usage := a.usageReports()
	tel := a.telemetryReport()
	var cfgRep *apiv1.NodeConfigReport
	if a.Config != nil {
		if c := a.Config(); c != nil && c.Validate() == nil {
			cfgRep = c
		}
	}
	var trials []apiv1.NodeListenTrialReport
	if a.ListenTrials != nil {
		trials = a.ListenTrials()
	}
	var edge *apiv1.EdgeReport
	if a.EdgeReport != nil {
		edge = a.EdgeReport()
	}
	var lookup *apiv1.LookupReport
	if a.LookupReport != nil {
		lookup = a.LookupReport()
	}
	a.mu.Lock()
	a.initLocked()
	a.seq++
	hb := apiv1.Heartbeat{
		Schema: apiv1.SchemaHeartbeat, NodeID: st.NodeID, BootID: a.bootID, Seq: a.seq,
		StartedAt: a.startedAt, SentAt: a.now().UTC(), Version: a.Version, Roles: a.Roles,
		ApplyError: a.applyErr, ControllerBoot: a.ctrlBoot, Status: status, Checks: checks,
		InFlight: inFlight, WaitSeconds: min(max(wait, 0), apiv1.MaxControlWait), Shares: reports, PeerAddress: a.PeerAddress,
		ControlListen: a.ControlListen,
		Usage:         usage, Listeners: slices.Clone(a.Listeners), Telemetry: tel, Config: cfgRep, ListenTrials: trials, Edge: edge, Lookup: lookup,
		Nameserver: a.nameserverReport(),
	}
	if a.snap != nil && a.snap.NodeID == st.NodeID {
		hb.AppliedRevision = a.snap.Revision
	}
	if !a.InlinePeers {
		hb.Capabilities = []string{apiv1.CapabilityPeerSets}
		hb.PeerSets = a.peerAcksLocked()
	}
	if a.NodeActionResults != nil {
		hb.Capabilities = append(hb.Capabilities, apiv1.CapabilityNodeActions)
		hb.ActionResults = actResults
	}
	// Listen probes (ST5 follow-up): every agent runs them.
	hb.Capabilities = append(hb.Capabilities, apiv1.CapabilityListenProbe)
	if a.ShareFileOps != nil {
		hb.Capabilities = append(hb.Capabilities, apiv1.CapabilityShareFiles)
		if a.ShareFileRead != nil {
			hb.Capabilities = append(hb.Capabilities, apiv1.CapabilityShareFileRead)
		}
	}
	hb.ListenProbeResults, a.probeResults = a.probeResults, nil
	a.mu.Unlock()
	body, err := json.Marshal(hb)
	if err != nil {
		return false, err
	}
	// Never let telemetry push a heartbeat past the controller's limit:
	// drop the links first, then the whole report.
	for _, drop := range []func(){func() { hb.Telemetry.Links = nil }, func() { hb.Telemetry = nil }} {
		if len(body) <= apiv1.MaxHeartbeatBytes || hb.Telemetry == nil {
			break
		}
		a.Logger.Warn("heartbeat too large; dropping telemetry", "bytes", len(body))
		drop()
		if body, err = json.Marshal(hb); err != nil {
			return false, err
		}
	}
	rctx, cancel := context.WithTimeout(ctx, time.Duration(hb.WaitSeconds)*time.Second+30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := (&http.Client{Transport: a.transport()}).Do(req)
	if err != nil {
		if ctx.Err() == nil {
			// Card ST5: try the next controller URL candidate.
			a.Identity.ControllerUnreachable(base)
		}
		return false, apiv1.Wrap(apiv1.CodeUnavailable, err, "controller unreachable")
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	a.rxBytes.Add(int64(len(data)))
	if err != nil {
		return false, apiv1.Wrap(apiv1.CodeUnavailable, err, "read controller response")
	}
	if res.StatusCode != http.StatusOK {
		var env apiv1.ErrorEnvelope
		if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code != "" {
			return false, env.Error
		}
		return false, apiv1.Errorf(apiv1.CodeUnavailable, "controller answered HTTP %d", res.StatusCode)
	}
	var resp apiv1.ControlResponse
	if err := apiv1.Decode(data, apiv1.SchemaControl, &resp); err != nil {
		return false, apiv1.Wrap(apiv1.CodeUnavailable, err, "controller sent an invalid control response: "+err.Error())
	}
	if resp.NodeID != st.NodeID {
		return false, apiv1.Errorf(apiv1.CodeInternal, "controller answered for node %s, expected %s", resp.NodeID, st.NodeID)
	}
	return a.handle(ctx, resp)
}

// handle records a control response and applies its snapshot and peer
// sets. It reports whether either changed (the agent then acknowledges
// at once).
func (a *Agent) handle(ctx context.Context, resp apiv1.ControlResponse) (bool, error) {
	uptime := a.hostUptime()
	a.mu.Lock()
	a.initLocked()
	connected := !a.lastContact.IsZero() // heard from the controller before
	a.lastContact = a.now()
	a.wait = resp.HeartbeatSeconds
	a.staleAfter = time.Duration(resp.StaleAfterSeconds) * time.Second
	if resp.ControllerBoot != a.ctrlBoot {
		if a.ctrlBoot != "" {
			a.Logger.Info("controller restarted; control stream resumed", "controller_boot", resp.ControllerBoot)
		}
		a.ctrlBoot = resp.ControllerBoot
	}
	snap := resp.Snapshot
	prev := a.snap
	a.mu.Unlock()
	applied := false
	if snap != nil {
		if err := a.apply(*snap); err != nil {
			a.mu.Lock()
			a.applyErr = cleanText(err.Error())
			a.mu.Unlock()
			a.Logger.Error("cluster snapshot rejected", "revision", snap.Revision, "err", err)
			snap = nil
		} else {
			applied = true
		}
	}
	peerAcks, peerView := a.applyPeerSets(resp.PeerSets)
	// Listen probes (ST5 follow-up): answered in the next heartbeat, sent
	// at once.
	if a.runListenProbes(ctx, resp.ListenProbes) {
		peerAcks = true
	}
	// Share file operations (contract v45) run in the background.
	a.runShareFileOps(ctx, resp.ShareFileOps)
	a.runEdgeLogOps(ctx, resp.EdgeLogOps)
	if applied || peerView {
		a.mu.Lock()
		old := a.view
		a.refreshViewLocked()
		if applied {
			a.noteDeliveryLocked(old, connected)
		}
		close(a.changed)
		a.changed = make(chan struct{})
		a.mu.Unlock()
	}
	// A response confirms the held snapshot when it asks for no other one;
	// after a rejected snapshot the old one is no longer the wanted one.
	a.mu.Lock()
	if a.snap != nil && a.snap.Revision == resp.Revision && (applied || resp.Snapshot == nil) {
		a.confirmed, a.confirmedUp = a.lastContact, uptime
	}
	a.mu.Unlock()
	a.saveContact(false)
	if snap == nil {
		return peerAcks, nil
	}
	n := snap.Node
	switch {
	case prev == nil:
		a.Logger.Info("cluster snapshot applied", "revision", snap.Revision, "delivery", n.Delivery, "maintenance", n.Maintenance)
	case prev.Revision > snap.Revision:
		a.Logger.Warn("controller sent an older cluster snapshot (restored controller?); applied it",
			"revision", snap.Revision, "previous_revision", prev.Revision)
	case prev.Node.Delivery != n.Delivery || prev.Node.Maintenance != n.Maintenance || prev.Node.SiteID != n.SiteID:
		a.Logger.Info("node state changed", "revision", snap.Revision, "delivery", n.Delivery,
			"maintenance", n.Maintenance, "site_id", n.SiteID)
	}
	if n.Membership != apiv1.MembershipApproved {
		// Revoked or decommissioned: let the identity drop its
		// certificate now instead of at its next status check.
		if _, err := a.Identity.Refresh(ctx); err != nil {
			a.Logger.Warn("identity refresh after membership change failed", "err", err)
		}
	}
	return true, nil
}

// apply persists and installs s; handle refreshes the view and notifies.
func (a *Agent) apply(s apiv1.ClusterSnapshot) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if st, ok := a.Identity.State(); ok && st.NodeID != s.NodeID {
		return fmt.Errorf("snapshot is for node %s, this node is %s", s.NodeID, st.NodeID)
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := writeFileAtomic(filepath.Join(a.Dir, snapshotFile), b); err != nil {
		return fmt.Errorf("persist snapshot: %w", err)
	}
	a.mu.Lock()
	a.snap, a.snapSum, a.applyErr = &s, snapshotSum(b), ""
	a.mu.Unlock()
	// Card ST5: the controller's node listener endpoint (pushed before it
	// moves; persisted in the identity state).
	if s.Node.Membership == apiv1.MembershipApproved {
		a.Identity.SetEndpoint(s.Controller)
	}
	// Card PD1: who opens the control connection.
	a.mu.Lock()
	a.reachModeLocked()
	a.mu.Unlock()
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".snapshot-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Run keeps the control stream up until ctx ends. Controller problems are
// logged and retried with capped, jittered backoff; it never returns an
// error for them, so the node keeps serving its last known state.
func (a *Agent) Run(ctx context.Context) error {
	maxBackoff, idle := a.MaxBackoff, a.IdlePoll
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	if idle <= 0 {
		idle = defaultIdlePoll
	}
	a.mu.Lock()
	a.initLocked()
	nudge := a.nudge
	a.runCtx = ctx // share file operations outlive one exchange
	a.mu.Unlock()
	var (
		backoff  time.Duration
		failures int
		said     string
	)
	once := func(key, msg string, level slog.Level, args ...any) {
		if said != key {
			said = key
			a.Logger.Log(ctx, level, msg, args...)
		}
	}
	sleep := func(d time.Duration) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return true
		case <-nudge:
			return true
		}
	}
	defer a.saveContact(true)
	defer func() {
		a.mu.Lock()
		if a.tr != nil {
			a.tr.CloseIdleConnections()
		}
		a.mu.Unlock()
	}()
	for ctx.Err() == nil {
		st, ok := a.Identity.State()
		cert := a.Identity.Certificate()
		if !ok || st.Membership != apiv1.MembershipApproved || cert == nil || !a.now().Before(cert.NotAfter) {
			once("waiting", "control stream waiting for an approved node identity", slog.LevelInfo)
			if !sleep(idle) {
				return nil
			}
			continue
		}
		a.mu.Lock()
		wait := a.reportWaitLocked()
		a.mu.Unlock()
		// A nudge cancels the poll in progress so a fresh heartbeat goes
		// out at once.
		rctx, cancel := context.WithCancel(ctx)
		stop := make(chan struct{})
		nudged := make(chan bool, 1)
		go func() {
			select {
			case <-nudge:
				nudged <- true
				cancel()
			case <-stop:
				nudged <- false
			}
		}()
		start := a.now()
		applied, err := a.Exchange(rctx, wait)
		close(stop)
		wasNudged := <-nudged
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		if wasNudged {
			continue
		}
		if err != nil {
			failures++
			backoff = min(max(backoff*2, time.Second), maxBackoff)
			code := apiv1.CodeOf(err)
			if code == apiv1.CodePermissionDenied || code == apiv1.CodeUnauthenticated {
				// Revoked, rotated or expired: the identity loop owns
				// recovery; refresh so it notices now.
				if _, rerr := a.Identity.Refresh(ctx); rerr != nil {
					a.Logger.Debug("identity refresh failed", "err", rerr)
				}
			}
			if failures == 1 || failures%10 == 0 {
				a.Logger.Warn("control stream failed; retrying", "err", err, "failures", failures, "retry_in", backoff.String())
			}
			said = ""
			if !sleep(backoff/2 + time.Duration(mrand.Int64N(int64(backoff/2)+1))) {
				return nil
			}
			continue
		}
		if failures > 0 {
			a.Logger.Info("control stream reconnected", "after_failures", failures)
		}
		once("connected", "control stream connected", slog.LevelInfo, "node_id", st.NodeID)
		failures, backoff = 0, 0
		if !applied {
			// Bound the request rate even if the controller answers at
			// once; an applied snapshot is acknowledged immediately.
			if gap := minRequestGap - a.now().Sub(start); gap > 0 && !sleep(gap) {
				return nil
			}
		}
	}
	return nil
}

// reportWaitLocked is the heartbeat wait: the controller's heartbeat,
// shortened to the node's report interval (card 42b) when that is set.
// Callers hold a.mu.
func (a *Agent) reportWaitLocked() int {
	wait := a.wait
	if wait <= 0 {
		wait = int(defaultAgentWait / time.Second)
	}
	if a.view != nil && a.view.Agent != nil {
		if r := a.view.Agent.ReportIntervalSeconds; r > 0 && r < wait {
			wait = r
		}
	}
	return wait
}

// ReportInterval is the report interval in use (card 42b).
func (a *Agent) ReportInterval() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.initLocked()
	return time.Duration(a.reportWaitLocked()) * time.Second
}

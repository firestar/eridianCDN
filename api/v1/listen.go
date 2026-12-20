package v1

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Listen addresses (card ST5, contract v34): the controller's API
// listener (controller.listen), node listener (controller.node_listen),
// public URL (controller.public_url) and the URL nodes use for the node
// listener are managed from the console, the API and MCP. The
// configuration file only seeds them on first start.
//
// A change is applied as a trial: the new listener opens next to the old
// one, nodes are told the new controller URL first (ClusterSnapshot.
// controller), and the old listener stays until a client reconnects on the
// new one and the change is confirmed ("keep changes?") within
// timeout_seconds; otherwise the trial reverts by itself. A restart during
// a trial reverts it too. The break-glass file
// <data_dir>/controller/listen_override always wins, and
// `eridian settings reset` clears the stored values back to the file's.
//
// Node listeners (agent, lookup, edge, edge HTTP/3) are node settings
// (NodeKeyListen*) applied the same way on the node: the new address is
// bound next to the old one and kept only once a client connected to it
// (the controller probes it) within listen.trial_seconds.

// Listen schemas.
const (
	SchemaListenSettings   = "eridian.listen_settings/v1"   // GET /api/v1/settings/listen
	SchemaListenChange     = "eridian.listen_change/v1"     // POST /api/v1/settings/listen[/validate]
	SchemaListenValidation = "eridian.listen_validation/v1" // POST /api/v1/settings/listen/validate
	SchemaListenDecision   = "eridian.listen_decision/v1"   // POST /api/v1/settings/listen/confirm|revert
)

// ListenSettingsID is the ID of the listen document in resource "settings".
const ListenSettingsID = "listen"

// Trial bounds (seconds).
const (
	DefaultListenTrialSeconds = 120
	MinListenTrialSeconds     = 15
	MaxListenTrialSeconds     = 900
	MaxListenHistory          = 20
)

// Listen field names (ListenValues JSON names).
const (
	ListenFieldListen     = "listen"
	ListenFieldNodeListen = "node_listen"
	ListenFieldPublicURL  = "public_url"
	ListenFieldNodeURL    = "node_url"
)

// ListenValues are the controller's listen addresses.
type ListenValues struct {
	// Listen is the console and API listener, host:port.
	Listen string `json:"listen"`
	// NodeListen is the mutual-TLS node listener, host:port ("" : none).
	NodeListen string `json:"node_listen,omitempty"`
	// PublicURL is the console's external base URL (setup links, OAuth
	// issuer, cookie and origin checks).
	PublicURL string `json:"public_url,omitempty"`
	// NodeURL is the https URL nodes reach the node listener at. Empty:
	// each node keeps the host it uses and takes node_listen's port.
	NodeURL string `json:"node_url,omitempty"`
}

// Changed lists the fields that differ from o.
func (v ListenValues) Changed(o ListenValues) []string {
	var out []string
	if v.Listen != o.Listen {
		out = append(out, ListenFieldListen)
	}
	if v.NodeListen != o.NodeListen {
		out = append(out, ListenFieldNodeListen)
	}
	if v.PublicURL != o.PublicURL {
		out = append(out, ListenFieldPublicURL)
	}
	if v.NodeURL != o.NodeURL {
		out = append(out, ListenFieldNodeURL)
	}
	return out
}

// Over returns v with o's non-empty fields on top.
func (v ListenValues) Over(o ListenValues) ListenValues {
	if o.Listen != "" {
		v.Listen = o.Listen
	}
	if o.NodeListen != "" {
		v.NodeListen = o.NodeListen
	}
	if o.PublicURL != "" {
		v.PublicURL = o.PublicURL
	}
	if o.NodeURL != "" {
		v.NodeURL = o.NodeURL
	}
	return v
}

// Fields lists the non-empty fields of v.
func (v ListenValues) Fields() []string {
	return ListenValues{}.Changed(v)
}

// Validate checks the syntax of every field (not bindability).
func (v ListenValues) Validate() error {
	if err := ValidateListenAddress(v.Listen, false); err != nil {
		return err.(*Error).WithField(ListenFieldListen)
	}
	if v.NodeListen != "" {
		if err := ValidateListenAddress(v.NodeListen, false); err != nil {
			return err.(*Error).WithField(ListenFieldNodeListen)
		}
		if PortOf(v.NodeListen) == PortOf(v.Listen) && SameBindHost(v.NodeListen, v.Listen) {
			return NewError(CodeInvalidArgument, "node_listen must not use the API listener's port").WithField(ListenFieldNodeListen)
		}
	}
	if v.PublicURL != "" {
		u, err := url.Parse(v.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			len(v.PublicURL) > 512 || (u.Path != "" && u.Path != "/") {
			return NewError(CodeInvalidArgument, "public_url must be an http(s) base URL without path, query or credentials").WithField(ListenFieldPublicURL)
		}
	}
	if v.NodeURL != "" {
		if v.NodeListen == "" {
			return NewError(CodeInvalidArgument, "node_url needs node_listen").WithField(ListenFieldNodeURL)
		}
		u, err := url.Parse(v.NodeURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			len(v.NodeURL) > 512 || (u.Path != "" && u.Path != "/") {
			return NewError(CodeInvalidArgument, "node_url must be an https base URL without path, query or credentials").WithField(ListenFieldNodeURL)
		}
	}
	return nil
}

// ValidateListenAddress checks a listen address "host:port"; host may be
// empty (every interface) or an IP or name. port 0 only with allowZero.
func ValidateListenAddress(addr string, allowZero bool) error {
	if addr == "" {
		return NewError(CodeInvalidArgument, "listen address required (host:port)")
	}
	if len(addr) > 255 {
		return NewError(CodeInvalidArgument, "listen address too long")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return Errorf(CodeInvalidArgument, "listen address %q must be host:port", addr)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 0 || p > 65535 || (p == 0 && !allowZero) {
		return Errorf(CodeInvalidArgument, "listen address %q has an invalid port", addr)
	}
	if host != "" && net.ParseIP(host) == nil && (len(host) > 253 || !hostnameRe.MatchString(host)) {
		return Errorf(CodeInvalidArgument, "listen address %q has an invalid host", addr)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsMulticast() {
		return Errorf(CodeInvalidArgument, "listen address %q must not be multicast", addr)
	}
	return nil
}

// PortOf returns addr's port (0 when malformed).
func PortOf(addr string) int {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(p)
	return n
}

// SameBindHost reports whether two listen addresses may collide on their
// port: equal hosts, or either binds every interface.
func SameBindHost(a, b string) bool {
	ha, _, _ := net.SplitHostPort(a)
	hb, _, _ := net.SplitHostPort(b)
	wild := func(h string) bool {
		ip := net.ParseIP(h)
		return h == "" || (ip != nil && ip.IsUnspecified())
	}
	return wild(ha) || wild(hb) || strings.EqualFold(ha, hb)
}

// ListenChange asks to validate or apply new values
// (eridian.listen_change/v1).
type ListenChange struct {
	Schema string       `json:"schema"`
	Values ListenValues `json:"values"`
	// TimeoutSeconds is how long the trial waits for a reconnect and the
	// confirmation (default DefaultListenTrialSeconds).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// Validate checks ListenChange invariants (syntax only).
func (c *ListenChange) Validate() error {
	if err := CheckSchema(c.Schema, SchemaListenChange); err != nil {
		return err
	}
	if c.TimeoutSeconds != 0 && (c.TimeoutSeconds < MinListenTrialSeconds || c.TimeoutSeconds > MaxListenTrialSeconds) {
		return Errorf(CodeInvalidArgument, "timeout_seconds must be %d-%d", MinListenTrialSeconds, MaxListenTrialSeconds).WithField("timeout_seconds")
	}
	return c.Values.Validate()
}

// ListenCheck is one validation result.
type ListenCheck struct {
	Name    string `json:"name"` // syntax, bind, port_conflict, override, nodes_reachable, public_url
	Field   string `json:"field,omitempty"`
	OK      bool   `json:"ok"`
	Warning bool   `json:"warning,omitempty"` // not blocking
	Message string `json:"message"`
}

// ListenValidation answers validate (eridian.listen_validation/v1).
type ListenValidation struct {
	Schema  string        `json:"schema"`
	OK      bool          `json:"ok"`
	Changed []string      `json:"changed"`
	Checks  []ListenCheck `json:"checks"`
	// Reauth: applying it signs every console user out (public_url or the
	// API listener changes the console origin).
	Reauth bool `json:"reauth"`
}

// Listen trial states.
const (
	ListenTrialPending   = "pending"
	ListenTrialConfirmed = "confirmed"
	ListenTrialReverted  = "reverted"
)

// ListenTrial is a change being tried.
type ListenTrial struct {
	ID        string       `json:"id"`
	From      ListenValues `json:"from"`
	To        ListenValues `json:"to"`
	Changed   []string     `json:"changed"`
	StartedAt time.Time    `json:"started_at"`
	Deadline  time.Time    `json:"deadline"`
	StartedBy string       `json:"started_by"`
	// ConfirmURL is the console on the new API listener; the confirmation
	// must arrive there when listen changes.
	ConfirmURL string `json:"confirm_url,omitempty"`
	// APIReconnected: a request reached the new API listener.
	APIReconnected bool `json:"api_reconnected"`
	// NodesReconnected / NodesOnline: nodes polling on the new node
	// listener, of the nodes online when the trial started.
	NodesReconnected int `json:"nodes_reconnected"`
	NodesOnline      int `json:"nodes_online"`
	// Ready: every changed listener saw its client reconnect; confirm is
	// allowed.
	Ready bool `json:"ready"`
	// Waiting says what confirmation still waits for.
	Waiting []string `json:"waiting,omitempty"`
}

// ListenHistoryEntry is one past change.
type ListenHistoryEntry struct {
	Values  ListenValues `json:"values"`
	Outcome string       `json:"outcome"` // imported, confirmed, reverted, reset
	Reason  string       `json:"reason,omitempty"`
	At      time.Time    `json:"at"`
	By      string       `json:"by"`
}

// NodeListenTrialStatus is one server's node listener change.
type NodeListenTrialStatus struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name,omitempty"`
	NodeListenTrialReport
	// Probe is the controller's reachability probe of the new address
	// Probe is the controller's reachability probe of the new address
	// ("" while none ran).
	Probe string `json:"probe,omitempty"`
	// PeerProbes are the same probe from a sample of other servers
	// (ST5 follow-up, contract v35): peers and clients elsewhere in the
	// fleet test the new address too.
	PeerProbes []NodeListenPeerProbe `json:"peer_probes,omitempty"`
}

// Peer probe states (NodeListenPeerProbe.State).
const (
	ListenProbePending     = "pending"     // asked, no answer yet
	ListenProbeReachable   = "reachable"   // the peer connected
	ListenProbeUnreachable = "unreachable" // the peer could not connect
	ListenProbeNoAnswer    = "no_answer"   // the peer did not answer in time
)

// NodeListenPeerProbe is one peer's probe of a node listener trial.
type NodeListenPeerProbe struct {
	PeerNodeID string     `json:"peer_node_id"`
	Addr       string     `json:"addr"`
	State      string     `json:"state"`
	Message    string     `json:"message,omitempty"`
	At         *time.Time `json:"at,omitempty"`
}

// Listen probes (ST5 follow-up, contract v35): during a node listener
// trial the controller asks a sample of other online servers to dial the
// new address. Requests ride ControlResponse.listen_probes to agents
// advertising CapabilityListenProbe (their polls are woken like "retry
// reachable"); outcomes come back in Heartbeat.listen_probe_results.
const (
	CapabilityListenProbe = "listen_probe"
	// MaxListenProbes bounds the requests in one response and the results
	// in one heartbeat.
	MaxListenProbes = 8
	// ListenPeerSample is how many peers probe one trial.
	ListenPeerSample = 3
	// PrefixListenProbe identifies probe requests.
	PrefixListenProbe = "lp"
)

// ListenProbeRequest asks a node to dial Addr (TCP connect).
type ListenProbeRequest struct {
	ID   string `json:"id"` // lp_...
	Addr string `json:"addr"`
}

// ListenProbeResult is a node's outcome for one ListenProbeRequest.
type ListenProbeResult struct {
	ID      string    `json:"id"`
	OK      bool      `json:"ok"`
	Message string    `json:"message,omitempty"`
	At      time.Time `json:"at"`
}

func validListenProbeID(id string) bool {
	return strings.HasPrefix(id, PrefixListenProbe+"_") && len(id) <= 64 && validText(id, 64)
}

func validateListenProbes(rs []ListenProbeRequest) error {
	if len(rs) > MaxListenProbes {
		return Errorf(CodeInvalidArgument, "at most %d listen_probes", MaxListenProbes).WithField("listen_probes")
	}
	for i, r := range rs {
		if !validListenProbeID(r.ID) {
			return NewError(CodeInvalidArgument, "malformed probe id").WithField(fmt.Sprintf("listen_probes[%d].id", i))
		}
		if err := ValidatePeerAddress(r.Addr, false); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("listen_probes[%d].addr", i))
		}
	}
	return nil
}

func validateListenProbeResults(rs []ListenProbeResult) error {
	if len(rs) > MaxListenProbes {
		return Errorf(CodeInvalidArgument, "at most %d listen_probe_results", MaxListenProbes).WithField("listen_probe_results")
	}
	for i, r := range rs {
		if !validListenProbeID(r.ID) {
			return NewError(CodeInvalidArgument, "malformed probe id").WithField(fmt.Sprintf("listen_probe_results[%d].id", i))
		}
		if !validText(r.Message, maxMessageLen) {
			return NewError(CodeInvalidArgument, "probe message too long").WithField(fmt.Sprintf("listen_probe_results[%d].message", i))
		}
	}
	return nil
}

// ListenRetiring is the previous node listener kept open after a
// confirmed node_listen change (ST5 follow-up, contract v35): servers
// that were offline during the trial still reach it, learn the new URL
// and move. It closes once every known server polled on the new node
// listener, or when an operator closes it
// (POST /api/v1/settings/listen/close-previous). It survives restarts.
type ListenRetiring struct {
	TrialID    string    `json:"trial_id"`
	NodeListen string    `json:"node_listen"`
	Since      time.Time `json:"since"`
	// Pending are the servers that have not polled on the new node
	// listener yet.
	Pending []string `json:"pending"`
}

// ListenBound are the addresses actually listening now.
type ListenBound struct {
	API   []string `json:"api"`
	Nodes []string `json:"nodes"`
}

// ListenSettings is GET /api/v1/settings/listen
// (eridian.listen_settings/v1).
type ListenSettings struct {
	Schema   string `json:"schema"`
	Revision uint64 `json:"revision"`
	// Current are the stored values; Effective what runs (override on
	// top); File the configuration file's seed.
	Current   ListenValues `json:"current"`
	Effective ListenValues `json:"effective"`
	File      ListenValues `json:"file"`
	// Override are the break-glass file's values (nil: no file);
	// OverridePath where it is read from.
	Override     *ListenValues `json:"override,omitempty"`
	OverridePath string        `json:"override_path"`
	Overridden   []string      `json:"overridden"`
	Pending      *ListenTrial  `json:"pending,omitempty"`
	Bound        ListenBound   `json:"bound"`
	// NodeEndpoint is what nodes are told (ClusterSnapshot.controller).
	NodeEndpoint *ControllerEndpoint  `json:"node_endpoint,omitempty"`
	History      []ListenHistoryEntry `json:"history"`
	// LastOutcome is the latest trial's end (confirmed or reverted).
	LastOutcome           *ListenHistoryEntry `json:"last_outcome,omitempty"`
	DefaultTimeoutSeconds int                 `json:"default_timeout_seconds"`
	// NodeTrials are node listener changes (node settings listen.*) the
	// servers reported, newest first.
	NodeTrials []NodeListenTrialStatus `json:"node_trials"`
	// Retiring is the previous node listener still open for servers that
	// have not moved yet (nil: none).
	Retiring *ListenRetiring `json:"retiring,omitempty"`
}

// ListenDecision confirms or reverts a pending trial.
type ListenDecision struct {
	Schema  string `json:"schema"`
	TrialID string `json:"trial_id"`
}

// Validate checks ListenDecision invariants.
func (d *ListenDecision) Validate() error {
	if err := CheckSchema(d.Schema, SchemaListenDecision); err != nil {
		return err
	}
	if d.TrialID == "" || len(d.TrialID) > 64 {
		return NewError(CodeInvalidArgument, "trial_id required").WithField("trial_id")
	}
	return nil
}

// NodeListenTrialReport reports a node listener change (card ST5).
// listener (ClusterSnapshot.controller, card ST5), in preference order:
// explicit URLs, then each port on the host the node already uses. A
// node keeps the last URL that worked and its file's controller_url as
// fallbacks.
type ControllerEndpoint struct {
	URLs  []string `json:"urls,omitempty"`
	Ports []int    `json:"ports,omitempty"`
}

// Validate checks ControllerEndpoint invariants.
func (e *ControllerEndpoint) Validate() error {
	if len(e.URLs) > 4 || len(e.Ports) > 4 {
		return NewError(CodeInvalidArgument, "at most 4 urls and 4 ports").WithField("controller")
	}
	for i, s := range e.URLs {
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "https" || u.Host == "" || len(s) > 512 {
			return Errorf(CodeInvalidArgument, "controller url %q must be https", s).WithField(fmt.Sprintf("controller.urls[%d]", i))
		}
	}
	for i, p := range e.Ports {
		if p < 1 || p > 65535 {
			return NewError(CodeInvalidArgument, "invalid port").WithField(fmt.Sprintf("controller.ports[%d]", i))
		}
	}
	return nil
}

// Node listener trial states (Heartbeat.listen_trials).
const (
	NodeListenTrial     = "trial"     // new address bound next to the old one
	NodeListenCommitted = "committed" // a client connected: old address closed
	NodeListenReverted  = "reverted"  // no client in time: new address closed
	NodeListenFailed    = "failed"    // could not bind / not supported
	NodeListenOverride  = "override"  // listen_override file wins
)

// NodeListenTrial reports a node listener change (card ST5).
type NodeListenTrialReport struct {
	Key      string     `json:"key"` // NodeKeyListen*
	From     string     `json:"from,omitempty"`
	To       string     `json:"to"`
	State    string     `json:"state"`
	Message  string     `json:"message,omitempty"`
	Deadline *time.Time `json:"deadline,omitempty"`
	At       time.Time  `json:"at"`
}

// MaxListenTrialReports bounds Heartbeat.listen_trials.
const MaxListenTrialReports = 8

func validateListenTrials(ts []NodeListenTrialReport) error {
	if len(ts) > MaxListenTrialReports {
		return Errorf(CodeInvalidArgument, "at most %d listen_trials", MaxListenTrialReports).WithField("listen_trials")
	}
	for i, t := range ts {
		f := fmt.Sprintf("listen_trials[%d]", i)
		if !IsNodeListenKey(t.Key) {
			return Errorf(CodeInvalidArgument, "unknown listener key %q", t.Key).WithField(f + ".key")
		}
		if len(t.From) > 255 || len(t.To) > 255 || !validText(t.Message, maxMessageLen) {
			return NewError(CodeInvalidArgument, "listener trial fields too long").WithField(f)
		}
		switch t.State {
		case NodeListenTrial, NodeListenCommitted, NodeListenReverted, NodeListenFailed, NodeListenOverride:
		default:
			return Errorf(CodeInvalidArgument, "unknown state %q", t.State).WithField(f + ".state")
		}
	}
	return nil
}

// Node listener keys (node settings, card ST5).
const (
	NodeKeyListenAgent     = "listen.agent"
	NodeKeyListenLookup    = "listen.lookup"
	NodeKeyListenLookupTLS = "listen.lookup_tls"
	NodeKeyListenEdge      = "listen.edge"
	NodeKeyListenEdgeTLS   = "listen.edge_tls"
	NodeKeyListenEdgeQUIC  = "listen.edge_quic"
	NodeKeyListenTrial     = "listen.trial_seconds"
)

// NodeListenKeys maps each node listener key to its configuration-file
// key (the seed).
var NodeListenKeys = map[string]string{
	NodeKeyListenAgent:     "agent.listen",
	NodeKeyListenLookup:    "lookup.listen",
	NodeKeyListenLookupTLS: "lookup.tls_listen",
	NodeKeyListenEdge:      "edge.listen",
	NodeKeyListenEdgeTLS:   "edge.tls_listen",
	NodeKeyListenEdgeQUIC:  "edge.quic_listen",
}

// IsNodeListenKey reports whether k is a node listener key.
func IsNodeListenKey(k string) bool {
	_, ok := NodeListenKeys[k]
	return ok
}

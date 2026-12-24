package v1

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"
)

// Node settings (card ST3, contract v33): per-node configuration-file
// settings managed on the controller. Every key is in the settings catalog
// (NodeSettingKeys, Scope SettingsScopeNode) and resolves per server:
//
//	server record → defaults group record → cluster default record → the
//	node's own configuration file (seed) → built-in default.
//
// Records are the agent settings records of card 42b (resource
// "agent_settings": one per group, one per node, plus the cluster default
// record NodeDefaultsID). The three typed knobs of card 42b keep their
// fields; every other node key lives in AgentSettings.Values. Approved
// nodes get their resolved values in ClusterSnapshot.node_settings and
// apply them live (no restart); the acknowledged snapshot tells which
// values a node runs with.
//
// File values are seeds: each node reports the values its configuration
// file sets (Heartbeat.config.file_settings) and the controller imports
// them once into the node's own record (UpdatedBy SettingsImportUpdater,
// key listed in AgentSettings.Imported). After that only the console, API
// and MCP change them; a later file edit is shown as shadowed.

// NodeDefaultsID is the ID of the cluster default record in resource
// "agent_settings" (GET/PUT /api/v1/settings/node).
const NodeDefaultsID = "cluster"

// Node settings schemas.
const (
	SchemaNodeDefaults = "eridian.node_defaults/v1" // GET /api/v1/settings/node
)

// Node settings sections (console).
const (
	SettingsSectionEdge      = "edge"
	SettingsSectionNode      = "node"
	SettingsSectionListeners = "listeners"
)

// Bounds of node keys.
const (
	MinEdgeCacheBytes  = 16 << 20
	MaxNodeBytesValue  = 1 << 50 // ~1 PiB; stays exact in JavaScript numbers
	MaxShutdownTimeout = 600     // seconds (config.MaxShutdownTimeout)
)

// Node keys whose value is not a catalog type alone.
const (
	NodeKeyAdvertise        = "agent.advertise"
	NodeKeyConcurrency      = "agent.transfer.concurrency"
	NodeKeyMinFree          = "agent.transfer.min_free_bytes"
	NodeKeyCapacity         = "edge.capacity_bytes_per_second"
	NodeKeyCacheMax         = "edge.cache_max_bytes"
	NodeKeyHTTPSPort        = "edge.public_https_port"
	NodeKeyOriginNetworks   = "edge.allow_origin_networks"
	NodeKeyLogLevel         = "log.level"
	NodeKeyLogFormat        = "log.format"
	NodeKeyShutdownTimeout  = "shutdown_timeout_seconds"
	NodeKeyTransferCap      = "agent.transfer_cap_mib_per_second"
	NodeKeyReportInterval   = "agent.report_interval_seconds"
	NodeKeyScanIntervalMins = "agent.scan_interval_minutes"
)

// typedNodeKeys are the card 42b knobs (typed AgentSettings fields).
var typedNodeKeys = map[string]AgentField{
	NodeKeyTransferCap:      AgentFieldTransferCap,
	NodeKeyReportInterval:   AgentFieldReport,
	NodeKeyScanIntervalMins: AgentFieldScan,
}

// NodeSettingKeys are the node keys of the settings catalog.
func NodeSettingKeys() []SettingKey {
	node := func(k SettingKey) SettingKey {
		k.Scope, k.AppliesTo = SettingsScopeNode, SettingsAppliesNodes
		if k.Default == nil {
			k.Default = json.RawMessage(`null`)
		}
		return k
	}
	return append([]SettingKey{
		node(SettingKey{Key: NodeKeyTransferCap, Section: "agents", Title: "Transfer cap (MiB/s)",
			Help: "Replication download cap per server; set per group or server.", Type: SettingInt, Min: i64(1), Max: i64(10000)}),
		node(SettingKey{Key: NodeKeyReportInterval, Section: "agents", Title: "Report interval (s)",
			Type: SettingInt, Min: i64(2), Max: i64(60)}),
		node(SettingKey{Key: NodeKeyScanIntervalMins, Section: "agents", Title: "Scan interval (min)",
			Help: "Full inventory reconcile period. The configuration file value (agent.scan_interval) is a seed only.",
			Type: SettingInt, Min: i64(1), Max: i64(1440), FileKey: "agent.scan_interval"}),
		node(SettingKey{Key: NodeKeyConcurrency, Section: "agents", Title: "Transfer concurrency",
			Help: "Files downloaded at once. The configuration file value is a seed only.",
			Type: SettingInt, Default: json.RawMessage(`4`), Min: i64(1), Max: i64(64), FileKey: "agent.transfer.concurrency"}),
		node(SettingKey{Key: NodeKeyMinFree, Section: "agents", Title: "Minimum free disk (bytes)",
			Help: "Space a download must leave free on the share's volume.",
			Type: SettingInt, Default: json.RawMessage(`268435456`), Min: i64(0), Max: i64(MaxNodeBytesValue), FileKey: "agent.transfer.min_free_bytes"}),
		node(SettingKey{Key: NodeKeyAdvertise, Section: "agents", Title: "Peer advertise address",
			Help: "host:port share peers reach this server's peer listener at. Empty: the listen address or the address the server connects from.",
			Type: SettingString, MaxLen: 255, FileKey: "agent.advertise"}),
		node(SettingKey{Key: NodeKeyCapacity, Section: SettingsSectionEdge, Title: "Edge capacity (bytes/s)",
			Help: "Outbound capacity reported to lookups; utilization and round robin weights follow it.",
			Type: SettingInt, Default: json.RawMessage(`125000000`), Min: i64(1), Max: i64(MaxNodeBytesValue), FileKey: "edge.capacity_bytes_per_second"}),
		node(SettingKey{Key: NodeKeyCacheMax, Section: SettingsSectionEdge, Title: "Proxy cache size (bytes)",
			Help: "Bound of the proxy cache; lowering it evicts at once.",
			Type: SettingInt, Default: json.RawMessage(`10737418240`), Min: i64(MinEdgeCacheBytes), Max: i64(MaxNodeBytesValue), FileKey: "edge.cache_max_bytes"}),
		node(SettingKey{Key: NodeKeyHTTPSPort, Section: SettingsSectionEdge, Title: "Public HTTPS port",
			Help: "Port clients reach the HTTPS listener on, for redirects and Alt-Svc. Default: the listener's own port.",
			Type: SettingInt, Min: i64(1), Max: i64(65535), FileKey: "edge.public_https_port"}),
		node(SettingKey{Key: NodeKeyOriginNetworks, Section: SettingsSectionEdge, Title: "Allowed private origin networks",
			Help: "Non-public networks (CIDR) this edge may connect to for proxy origins. Public addresses are always allowed.",
			Type: SettingCIDRList, Default: json.RawMessage(`[]`), MaxItems: 64, FileKey: "edge.allow_origin_networks"}),
		node(SettingKey{Key: NodeKeyLogLevel, Section: SettingsSectionNode, Title: "Log level",
			Type: SettingEnum, Default: json.RawMessage(`"info"`), Options: []string{"debug", "info", "warn", "error"}, FileKey: "log.level"}),
		node(SettingKey{Key: NodeKeyLogFormat, Section: SettingsSectionNode, Title: "Log format",
			Type: SettingEnum, Default: json.RawMessage(`"text"`), Options: []string{"text", "json"}, FileKey: "log.format"}),
		node(SettingKey{Key: NodeKeyShutdownTimeout, Section: SettingsSectionNode, Title: "Shutdown timeout (s)",
			Help: "How long a stopping server waits for requests and transfers to finish.",
			Type: SettingInt, Default: json.RawMessage(`30`), Min: i64(1), Max: i64(MaxShutdownTimeout), FileKey: "shutdown_timeout"}),
		// Card ST5: listener addresses, applied as a trial (the old address
		// stays until a client reached the new one).
		node(SettingKey{Key: NodeKeyListenAgent, Section: SettingsSectionListeners, Title: "Peer listener",
			Help: "host:port of the agent peer listener. Applied as a trial: the old address closes once a client reached the new one.",
			Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenAgent]}),
		node(SettingKey{Key: NodeKeyListenLookup, Section: SettingsSectionListeners, Title: "Lookup HTTP listener",
			Help: "host:port of the lookup zone listener (plain HTTP).", Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenLookup]}),
		node(SettingKey{Key: NodeKeyListenLookupTLS, Section: SettingsSectionListeners, Title: "Lookup HTTPS listener",
			Help: "host:port of the lookup HTTPS listener.", Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenLookupTLS]}),
		node(SettingKey{Key: NodeKeyListenEdge, Section: SettingsSectionListeners, Title: "Edge HTTP listener",
			Help: "host:port of the edge's plain HTTP content listener.", Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenEdge]}),
		node(SettingKey{Key: NodeKeyListenEdgeTLS, Section: SettingsSectionListeners, Title: "Edge HTTPS listener",
			Help: "host:port of the edge's HTTPS content listener.", Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenEdgeTLS]}),
		node(SettingKey{Key: NodeKeyListenEdgeQUIC, Section: SettingsSectionListeners, Title: "Edge HTTP/3 listener",
			Help: "UDP host:port of the edge's HTTP/3 listener.", Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenEdgeQUIC]}),
		node(SettingKey{Key: NodeKeyListenTrial, Section: SettingsSectionListeners, Title: "Listener trial (s)",
			Help: "How long a server keeps a new listener without a client before it reverts to the old address.",
			Type: SettingInt, Default: json.RawMessage(`120`), Min: i64(MinListenTrialSeconds), Max: i64(MaxListenTrialSeconds)}),
		// Contract v48 (card D2): the nameserver. Never delivered in
		// node_settings (NodeResolution.Delivery strips them).
	}, NameserverSettingKeys()...)
}

// NodeSettingSections are the node sections added to the console.
func NodeSettingSections() []SettingSection {
	return []SettingSection{
		{ID: SettingsSectionEdge, Title: "Edge", Description: "Per-server edge settings; cluster default, group defaults and server overrides."},
		{ID: SettingsSectionNode, Title: "Servers", Description: "Logging and shutdown of every server; cluster default, group defaults and server overrides."},
		{ID: SettingsSectionListeners, Title: "Listeners", Description: "Listener addresses of each server, applied as a trial with automatic revert."},
		NameserverSettingSection(),
	}
}

// NodeValueKeys indexes the node keys held in AgentSettings.Values (every
// node key but the typed card 42b knobs).
func NodeValueKeys() map[string]SettingKey {
	out := map[string]SettingKey{}
	for _, k := range NodeSettingKeys() {
		if _, typed := typedNodeKeys[k.Key]; !typed {
			out[k.Key] = k
		}
	}
	return out
}

// CheckNodeValue validates and canonicalizes one node value.
func CheckNodeValue(key string, raw json.RawMessage) (json.RawMessage, error) {
	if IsNameserverKey(key) {
		return CheckNameserverValue(key, raw)
	}
	k, ok := NodeValueKeys()[key]
	if !ok {
		return nil, Errorf(CodeInvalidArgument, "unknown node setting %q", key).WithField("values." + key)
	}
	c, err := k.CheckValue(raw)
	if err != nil {
		return nil, err
	}
	if key == NodeKeyAdvertise {
		var s string
		_ = json.Unmarshal(c, &s)
		if err := ValidatePeerAddress(s, false); err != nil {
			return nil, Errorf(CodeInvalidArgument, "must be host:port").WithField("values." + key)
		}
	}
	if IsNodeListenKey(key) {
		var s string
		_ = json.Unmarshal(c, &s)
		if err := ValidateListenAddress(s, false); err != nil {
			return nil, Errorf(CodeInvalidArgument, "must be host:port").WithField("values." + key)
		}
	}
	return c, nil
}
// NodeValuesProblems checks a record's values: every error, values
// canonicalized in place.
func NodeValuesProblems(values map[string]json.RawMessage) []TransportProblem {
	var errs []TransportProblem
	names := make([]string, 0, len(values))
	for n := range values {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c, err := CheckNodeValue(n, values[n])
		if err != nil {
			errs = append(errs, TransportProblem{"values." + n, err.(*Error).Message})
			continue
		}
		values[n] = c
	}
	return errs
}

// NodeSettingsDelivery is what an approved node gets in
// ClusterSnapshot.node_settings: the resolved values of the node keys held
// in AgentSettings.Values that some record sets (absent keys: the node's
// configuration file, else the built-in default).
type NodeSettingsDelivery struct {
	Values map[string]json.RawMessage `json:"values"`
}

// Validate checks NodeSettingsDelivery invariants.
func (d *NodeSettingsDelivery) Validate() error {
	for _, p := range NodeValuesProblems(cloneRaw(d.Values)) {
		return NewError(CodeInvalidArgument, p.Message).WithField(p.Field)
	}
	return nil
}

// Hash identifies the values (acknowledgment tracking); "" when empty.
func (d *NodeSettingsDelivery) Hash() string {
	if d == nil || len(d.Values) == 0 {
		return ""
	}
	b, _ := json.Marshal(d.Values) // map keys sorted
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// Int returns key's int value (ok false when absent or not an integer).
func (d *NodeSettingsDelivery) Int(key string) (int64, bool) {
	if d == nil {
		return 0, false
	}
	raw, ok := d.Values[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	return n, err == nil
}

// String returns key's string value.
func (d *NodeSettingsDelivery) String(key string) (string, bool) {
	if d == nil {
		return "", false
	}
	raw, ok := d.Values[key]
	if !ok {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// Strings returns key's list value.
func (d *NodeSettingsDelivery) Strings(key string) ([]string, bool) {
	if d == nil {
		return nil, false
	}
	raw, ok := d.Values[key]
	if !ok {
		return nil, false
	}
	var s []string
	if json.Unmarshal(raw, &s) != nil {
		return nil, false
	}
	return s, true
}

func cloneRaw(m map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// AgentSourceCluster: the value comes from the cluster default record.
const AgentSourceCluster AgentSource = "cluster"

// AgentSourceFile: the value comes from the node's configuration file
// (reported, not imported yet).
const AgentSourceFile AgentSource = "file"

// NodeResolution is one node's resolution of every node key.
type NodeResolution struct {
	Effective     AgentEffective
	Sources       AgentSources
	DefaultsGroup string
	// Values are the resolved Values keys (only those some record sets);
	// ValueSources their sources.
	Values       map[string]json.RawMessage
	ValueSources map[string]AgentSource
}

// Delivery is what the node gets in node_settings (nil when nothing is
// set). Nameserver keys never travel there (contract v48 section 7.1: a
// 1.2.x node refuses a snapshot with a key it does not know); they go in
// ClusterSnapshot.nameserver.
func (r NodeResolution) Delivery() *NodeSettingsDelivery {
	values := map[string]json.RawMessage{}
	for k, v := range r.Values {
		if !IsNameserverKey(k) {
			values[k] = v
		}
	}
	if len(values) == 0 {
		return nil
	}
	return &NodeSettingsDelivery{Values: values}
}

// ResolveNode resolves a node from its own record (nil: none), its groups
// with their records and the cluster default record (nil: none).
func ResolveNode(override *AgentSettings, groups []AgentGroupRef, cluster *AgentSettings) NodeResolution {
	gid := DefaultsGroup(override, groups)
	var grp *AgentSettings
	for _, g := range groups {
		if g.GroupID == gid {
			grp = g.Settings
		}
	}
	out := NodeResolution{DefaultsGroup: gid, Values: map[string]json.RawMessage{}, ValueSources: map[string]AgentSource{}}
	out.Effective, out.Sources = resolveLevels([]agentLevel{{override, AgentSourceNode}, {grp, AgentSourceGroup}, {cluster, AgentSourceCluster}})
	valid := NodeValueKeys()
	for _, lvl := range []agentLevel{{cluster, AgentSourceCluster}, {grp, AgentSourceGroup}, {override, AgentSourceNode}} {
		if lvl.s == nil {
			continue
		}
		for k, v := range lvl.s.Values {
			if _, ok := valid[k]; !ok {
				continue
			}
			if c, err := CheckNodeValue(k, v); err == nil {
				out.Values[k], out.ValueSources[k] = c, lvl.src
			}
		}
	}
	return out
}

// NodeDefaults is the cluster default record's view
// (eridian.node_defaults/v1): the record, the catalog's node keys and how
// many servers it reaches.
type NodeDefaults struct {
	Schema   string        `json:"schema"`
	Settings AgentSettings `json:"settings"`
	Keys     []SettingKey  `json:"keys"`
	// Servers counts approved servers; Inheriting those where at least
	// one key resolves to the cluster default.
	Servers        int `json:"servers"`
	Inheriting     int `json:"inheriting"`
	HeartbeatLimit int `json:"heartbeat_limit_seconds"`
}

// NodeConfigReport is what a node reports about its configuration file
// (Heartbeat.config; card ST3). The controller imports FileSettings once
// per key into the node's record, Roots once as share memberships, and
// shows the rest in the console.
type NodeConfigReport struct {
	// FileSettings are the node keys the file sets (catalog key → value;
	// the typed card 42b knobs by their catalog keys).
	FileSettings map[string]json.RawMessage `json:"file_settings,omitempty"`
	// Roots are legacy agent.roots[] bindings (deprecated).
	Roots []LegacyRoot `json:"roots,omitempty"`
	// CertificateFiles count local certificate/key file pairs in use as
	// emergency fallback (edge.certificates[], lookup.certificates[]);
	// CertificateNames are the DNS names they cover (at most 32).
	CertificateFiles int      `json:"certificate_files,omitempty"`
	CertificateNames []string `json:"certificate_names,omitempty"`
	// OriginCredentialNames are the edge.origin_credentials[] names the
	// node holds key files for (never the keys).
	OriginCredentialNames []string `json:"origin_credential_names,omitempty"`
}

// LegacyRoot is one agent.roots[] entry.
type LegacyRoot struct {
	ShareID string `json:"share_id"`
	Path    string `json:"path"`
}

// Limits of NodeConfigReport.
const (
	maxReportedRoots     = 64
	maxReportedCertNames = 32
	maxReportedCredNames = 64
)

// Validate checks NodeConfigReport invariants.
func (c *NodeConfigReport) Validate() error {
	vk := NodeValueKeys()
	for k, v := range c.FileSettings {
		if _, typed := typedNodeKeys[k]; typed {
			var n int
			if json.Unmarshal(v, &n) != nil {
				return Errorf(CodeInvalidArgument, "file_settings.%s must be an integer", k).WithField("config.file_settings." + k)
			}
			continue
		}
		if _, ok := vk[k]; !ok {
			return Errorf(CodeInvalidArgument, "unknown node setting %q", k).WithField("config.file_settings")
		}
		if len(v) > 4096 {
			return Errorf(CodeInvalidArgument, "file_settings.%s too large", k).WithField("config.file_settings." + k)
		}
	}
	if len(c.Roots) > maxReportedRoots {
		return Errorf(CodeInvalidArgument, "at most %d roots", maxReportedRoots).WithField("config.roots")
	}
	for i, r := range c.Roots {
		if ValidateID(r.ShareID, PrefixShare) != nil || !validText(r.Path, 4096) || r.Path == "" {
			return Errorf(CodeInvalidArgument, "invalid root").WithField(fmt.Sprintf("config.roots[%d]", i))
		}
	}
	if c.CertificateFiles < 0 || len(c.CertificateNames) > maxReportedCertNames {
		return NewError(CodeInvalidArgument, "invalid certificate report").WithField("config.certificate_files")
	}
	for _, n := range c.CertificateNames {
		if !validText(n, 253) {
			return NewError(CodeInvalidArgument, "invalid certificate name").WithField("config.certificate_names")
		}
	}
	if len(c.OriginCredentialNames) > maxReportedCredNames {
		return NewError(CodeInvalidArgument, "too many origin credential names").WithField("config.origin_credential_names")
	}
	for _, n := range c.OriginCredentialNames {
		if len(n) > maxCredentialRef || !credentialRefRe.MatchString(n) {
			return NewError(CodeInvalidArgument, "invalid origin credential name").WithField("config.origin_credential_names")
		}
	}
	return nil
}

// NodeFileState is the controller's view of one node's configuration
// file report (NodeAgentSettings.file).
type NodeFileState struct {
	// Reported: the node sent a report since the controller started.
	Reported bool `json:"reported"`
	// Values the file sets; Shadowed the keys whose file value differs
	// from the effective one (the file is a seed only).
	Values   map[string]json.RawMessage `json:"values,omitempty"`
	Shadowed []string                   `json:"shadowed,omitempty"`
	// CertificateFiles/Names: local certificate files in use (emergency
	// fallback).
	CertificateFiles int      `json:"certificate_files,omitempty"`
	CertificateNames []string `json:"certificate_names,omitempty"`
	// Roots: legacy agent.roots[] entries still in the file (deprecated;
	// imported as share memberships).
	Roots []LegacyRoot `json:"roots,omitempty"`
	// OriginCredentialNames: edge.origin_credentials[] names still held
	// in files (import them from the Origins credential page).
	OriginCredentialNames []string `json:"origin_credential_names,omitempty"`
}

// FileValue converts a typed card 42b knob's file value: scan interval
// from a Go duration in minutes (rounded up), others as is.
// FileScanMinutes converts agent.scan_interval (a duration) to the
// scan_interval_minutes knob, rounded up and clamped.
func FileScanMinutes(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	m := int((d + time.Minute - 1) / time.Minute)
	return min(max(m, MinScanInterval), MaxScanInterval)
}

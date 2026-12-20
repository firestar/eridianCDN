package v1

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"
)

// Agent settings (card 42b): per-group defaults and per-server overrides
// of three agent knobs — the per-transfer receive cap, the report
// (heartbeat) interval and the full inventory scan interval. One
// revisioned record per group (ID grp_...) or node (ID node_...) in
// resource "agent_settings"; a field left unset inherits. A node resolves
// each field from its own override, else from its defaults group, else
// from the agent's local configuration (built-in defaults). Approved
// nodes receive the resolved values in ClusterSnapshot.agent.

// Agent settings schemas.
const (
	SchemaAgentSettings           = "eridian.agent_settings/v1"            // PUT body, stored record
	SchemaGroupAgentSettings      = "eridian.group_agent_settings/v1"      // GET /api/v1/groups/{id}/agent-settings
	SchemaNodeAgentSettings       = "eridian.node_agent_settings/v1"       // GET /api/v1/nodes/{id}/agent-settings
	SchemaAgentSettingsList       = "eridian.agent_settings_list/v1"       // GET /api/v1/agent-settings
	SchemaAgentSettingsValidation = "eridian.agent_settings_validation/v1" // POST .../agent-settings/validate
)

// ResourceAgentSettings holds one record per group or node.
const ResourceAgentSettings ResourceKind = "agent_settings"

// Agent settings bounds.
const (
	MinTransferCapMiB, MaxTransferCapMiB = 1, 10000
	MinReportInterval, MaxReportInterval = 2, MaxControlWait // seconds
	MinScanInterval, MaxScanInterval     = 1, 1440           // minutes
)

// AgentSettings is one group's defaults or one node's overrides
// (eridian.agent_settings/v1). Unset (nil) fields inherit. Revision is
// the stored record's revision (0: never written).
type AgentSettings struct {
	Schema   string `json:"schema"`
	Revision uint64 `json:"revision"`
	// TransferCapMiB caps each incoming file transfer on the node, MiB/s
	// (1 MiB = 1048576 bytes); the lower of it and the share's
	// per-transfer bandwidth applies.
	TransferCapMiB *int `json:"transfer_cap_mib_per_second,omitempty"`
	// ReportIntervalSeconds is how long the node waits between status
	// reports (heartbeats) while nothing changes; the controller's own
	// heartbeat bounds it.
	ReportIntervalSeconds *int `json:"report_interval_seconds,omitempty"`
	// ScanIntervalMinutes is the period of the full inventory reconcile
	// (agent.scan_interval); change notifications still apply at once.
	// (agent.scan_interval); change notifications still apply at once.
	ScanIntervalMinutes *int `json:"scan_interval_minutes,omitempty"`
	// Values set the other node keys of the settings catalog (card ST3,
	// NodeValueKeys) by catalog key; absent keys inherit.
	Values map[string]json.RawMessage `json:"values,omitempty"`
	// Imported (node records only) lists the keys imported once from the
	// node's configuration file (card ST3); the file is a seed only after.
	Imported []string `json:"imported,omitempty"`
	// DefaultsGroupID (node records only) picks which of the node's groups
	// supplies its defaults; empty: the first of its groups with settings,
	// by name.
	DefaultsGroupID string `json:"defaults_group_id,omitempty"`
	// Note says why this version was written (PUT body or rollback;
	// recorded in the version history, never part of the values).
	Note      string     `json:"note,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"` // actor ID
}

// AgentField names one knob.
type AgentField string

const (
	AgentFieldTransferCap AgentField = "transfer_cap_mib_per_second"
	AgentFieldReport      AgentField = "report_interval_seconds"
	AgentFieldScan        AgentField = "scan_interval_minutes"
)

type agentField struct {
	name     AgentField
	min, max int
	get      func(*AgentSettings) **int
	eff      func(*AgentEffective) *int
}

var agentFields = []agentField{
	{AgentFieldTransferCap, MinTransferCapMiB, MaxTransferCapMiB,
		func(s *AgentSettings) **int { return &s.TransferCapMiB }, func(e *AgentEffective) *int { return &e.TransferCapMiB }},
	{AgentFieldReport, MinReportInterval, MaxReportInterval,
		func(s *AgentSettings) **int { return &s.ReportIntervalSeconds }, func(e *AgentEffective) *int { return &e.ReportIntervalSeconds }},
	{AgentFieldScan, MinScanInterval, MaxScanInterval,
		func(s *AgentSettings) **int { return &s.ScanIntervalMinutes }, func(e *AgentEffective) *int { return &e.ScanIntervalMinutes }},
}

// AgentFields lists the knobs in display order.
func AgentFields() []AgentField {
	out := make([]AgentField, len(agentFields))
	for i, f := range agentFields {
		out[i] = f.name
	}
	return out
}

// Problems returns every error; warnings come from the service, which
// Problems returns every error; warnings come from the service, which
// knows the controller's heartbeat. Values are canonicalized in place.
func (s *AgentSettings) Problems() []TransportProblem {
	var errs []TransportProblem
	for _, f := range agentFields {
		if v := *f.get(s); v != nil && (*v < f.min || *v > f.max) {
			errs = append(errs, TransportProblem{string(f.name), fmt.Sprintf("must be %d-%d (or empty to inherit)", f.min, f.max)})
		}
	}
	errs = append(errs, NodeValuesProblems(s.Values)...)
	if s.DefaultsGroupID != "" && ValidateID(s.DefaultsGroupID, PrefixGroup) != nil {
		errs = append(errs, TransportProblem{"defaults_group_id", "must be a group ID"})
	}
	if len(s.Imported) > 64 {
		errs = append(errs, TransportProblem{"imported", "at most 64 keys"})
	}
	if checkNote(s.Note) != nil {
		errs = append(errs, TransportProblem{"note", "must be at most 256 printable characters"})
	}
	return errs
}

// Validate checks AgentSettings invariants (the first error).
func (s *AgentSettings) Validate() error {
	if err := CheckSchema(s.Schema, SchemaAgentSettings); err != nil {
		return err
	}
	if errs := s.Problems(); len(errs) > 0 {
		return NewError(CodeInvalidArgument, errs[0].Field+" "+errs[0].Message).WithField(errs[0].Field)
	}
	return nil
}

// Empty reports whether s sets nothing (inherit everything).
func (s *AgentSettings) Empty() bool {
	for _, f := range agentFields {
		if *f.get(s) != nil {
			return false
		}
	}
	return s.DefaultsGroupID == "" && len(s.Values) == 0
}

// SameValues reports whether s and o set the same knobs, values and
// defaults group.
func (s *AgentSettings) SameValues(o *AgentSettings) bool {
	for _, f := range agentFields {
		a, b := *f.get(s), *f.get(o)
		if (a == nil) != (b == nil) || (a != nil && *a != *b) {
			return false
		}
	}
	if len(s.Values) != len(o.Values) {
		return false
	}
	for k, v := range s.Values {
		if w, ok := o.Values[k]; !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	return s.DefaultsGroupID == o.DefaultsGroupID
}

// AgentEffective are the values a node runs with (ClusterSnapshot.agent);
// 0 means the agent's local configuration applies.
type AgentEffective struct {
	TransferCapMiB        int `json:"transfer_cap_mib_per_second,omitempty"`
	ReportIntervalSeconds int `json:"report_interval_seconds,omitempty"`
	ScanIntervalMinutes   int `json:"scan_interval_minutes,omitempty"`
}

// IsZero reports whether nothing is set.
func (e AgentEffective) IsZero() bool { return e == AgentEffective{} }

// Validate checks AgentEffective invariants.
func (e *AgentEffective) Validate() error {
	for _, f := range agentFields {
		if v := *f.eff(e); v != 0 && (v < f.min || v > f.max) {
			return Errorf(CodeInvalidArgument, "must be %d-%d", f.min, f.max).WithField(string(f.name))
		}
	}
	return nil
}

// TransferCapBytes is the cap in bytes per second (0: none).
func (e AgentEffective) TransferCapBytes() uint64 { return uint64(e.TransferCapMiB) << 20 }

// AgentSource says where an effective value comes from.
type AgentSource string

const (
	AgentSourceNode    AgentSource = "node"    // the node's override
	AgentSourceGroup   AgentSource = "group"   // its defaults group
	AgentSourceDefault AgentSource = "default" // the agent's local configuration
)

// AgentSources are each knob's source.
type AgentSources struct {
	TransferCapMiB        AgentSource `json:"transfer_cap_mib_per_second"`
	ReportIntervalSeconds AgentSource `json:"report_interval_seconds"`
	ScanIntervalMinutes   AgentSource `json:"scan_interval_minutes"`
}

func (s *AgentSources) at(i int) *AgentSource {
	return [...]*AgentSource{&s.TransferCapMiB, &s.ReportIntervalSeconds, &s.ScanIntervalMinutes}[i]
}

// AgentGroupRef names a group with its settings record (nil: none).
type AgentGroupRef struct {
	GroupID  string         `json:"group_id"`
	Name     string         `json:"name"`
	Settings *AgentSettings `json:"settings,omitempty"`
}

// DefaultsGroup picks the node's defaults group among groups (the node's
// groups, any order) given its override: the override's DefaultsGroupID
// when the node is in that group, else the first group by name (then ID)
// that has settings. "" when none applies.
func DefaultsGroup(override *AgentSettings, groups []AgentGroupRef) string {
	if override != nil && override.DefaultsGroupID != "" {
		for _, g := range groups {
			if g.GroupID == override.DefaultsGroupID {
				return g.GroupID
			}
		}
	}
	cands := make([]AgentGroupRef, 0, len(groups))
	for _, g := range groups {
		if g.Settings != nil && !g.Settings.Empty() {
			cands = append(cands, g)
		}
	}
	if len(cands) == 0 {
		return ""
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].Name != cands[j].Name {
			return cands[i].Name < cands[j].Name
		}
		return cands[i].GroupID < cands[j].GroupID
	})
	return cands[0].GroupID
}

// ResolveNodeAgent resolves a node from its override (nil: none) and its
// groups (with their records): the resolved values, their sources and the
// defaults group in use ("": none).
func ResolveNodeAgent(override *AgentSettings, groups []AgentGroupRef) (AgentEffective, AgentSources, string) {
	gid := DefaultsGroup(override, groups)
	var grp *AgentSettings
	for _, g := range groups {
		if g.GroupID == gid {
			grp = g.Settings
		}
	}
	eff, src := ResolveAgent(override, grp)
	return eff, src, gid
}

// ResolveAgent resolves a node's effective values from its override
// (nil: none) and its defaults group's settings (nil: none).
func ResolveAgent(override, group *AgentSettings) (AgentEffective, AgentSources) {
	return resolveLevels([]agentLevel{{override, AgentSourceNode}, {group, AgentSourceGroup}})
}

type agentLevel struct {
	s   *AgentSettings
	src AgentSource
}

// resolveLevels takes each typed knob from the first level setting it.
func resolveLevels(levels []agentLevel) (AgentEffective, AgentSources) {
	var (
		eff AgentEffective
		src AgentSources
	)
	for i, f := range agentFields {
		*src.at(i) = AgentSourceDefault
		for _, lvl := range levels {
			if lvl.s == nil {
				continue
			}
			if v := *f.get(lvl.s); v != nil && *v >= f.min && *v <= f.max {
				*f.eff(&eff), *src.at(i) = *v, lvl.src
				break
			}
		}
	}
	return eff, src
}

// values ("inherit (…)" or a number).
type AgentChange struct {
	Field AgentField `json:"field"`
	From  string     `json:"from"`
	To    string     `json:"to"`
}

// DiffAgent lists the knobs whose resolved value changes from a to b.
func DiffAgent(a, b AgentEffective) []AgentChange {
	out := []AgentChange{}
	for _, f := range agentFields {
		if x, y := *f.eff(&a), *f.eff(&b); x != y {
			out = append(out, AgentChange{Field: f.name, From: agentValue(x), To: agentValue(y)})
		}
	}
	return out
}

// DiffAgentSettings lists the knobs a record changes (unset shown as
// "inherit").
func DiffAgentSettings(a, b *AgentSettings) []AgentChange {
	out := []AgentChange{}
	str := func(p *int) string {
		if p == nil {
			return "inherit"
		}
		return strconv.Itoa(*p)
	}
	for _, f := range agentFields {
		if x, y := str(*f.get(a)), str(*f.get(b)); x != y {
			out = append(out, AgentChange{Field: f.name, From: x, To: y})
		}
	}
	if a.DefaultsGroupID != b.DefaultsGroupID {
		out = append(out, AgentChange{Field: "defaults_group_id", From: orInherit(a.DefaultsGroupID), To: orInherit(b.DefaultsGroupID)})
	}
	keys := map[string]bool{}
	for k := range a.Values {
		keys[k] = true
	}
	for k := range b.Values {
		keys[k] = true
	}
	names := make([]string, 0, len(keys))
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	raw := func(v json.RawMessage) string {
		if v == nil {
			return "inherit"
		}
		return string(v)
	}
	for _, k := range names {
		if x, y := raw(a.Values[k]), raw(b.Values[k]); x != y {
			out = append(out, AgentChange{Field: AgentField(k), From: x, To: y})
		}
	}
	return out
}

func orInherit(s string) string {
	if s == "" {
		return "automatic"
	}
	return s
}

func agentValue(v int) string {
	if v == 0 {
		return "agent default"
	}
	return strconv.Itoa(v)
}

// AgentSummary renders changes for revision summaries.
func AgentSummary(changes []AgentChange) string {
	if len(changes) == 0 {
		return "no value changes"
	}
	out := ""
	for i, c := range changes {
		if i > 0 {
			out += ", "
		}
		out += string(c.Field) + " " + c.From + "→" + c.To
	}
	return out
}

// AgentApplyState is how far a node is with its resolved settings.
type AgentApplyState string

const (
	AgentApplied      AgentApplyState = "applied"       // acknowledged a snapshot carrying them
	AgentPending      AgentApplyState = "pending"       // connected, not acknowledged yet
	AgentOffline      AgentApplyState = "offline"       // not connected; applies on reconnect
	AgentFailed       AgentApplyState = "failed"        // reported an apply error
	AgentNotDelivered AgentApplyState = "not_delivered" // not approved: snapshots carry no settings
)

// NodeAgentSettings is one node's view (eridian.node_agent_settings/v1):
// its override, its groups (the defaults group choices), the defaults
// group in use, the resolved values with their sources and whether the
// node applied them.
type NodeAgentSettings struct {
	Schema         string          `json:"schema"`
	NodeID         string          `json:"node_id"`
	Override       AgentSettings   `json:"override"`
	Groups         []AgentGroupRef `json:"groups"`
	DefaultsGroup  string          `json:"defaults_group_id,omitempty"`
	Effective      AgentEffective  `json:"effective"`
	Sources        AgentSources    `json:"sources"`
	State          AgentApplyState `json:"state"`
	Error          string          `json:"error,omitempty"`
	HeartbeatLimit int             `json:"heartbeat_limit_seconds"` // the controller's heartbeat; report intervals above it act as it
	// Card ST3: the cluster default record, the resolved node values
	// (keys some record sets) with their sources, and the node's
	// configuration file report.
	Cluster      AgentSettings              `json:"cluster"`
	Values       map[string]json.RawMessage `json:"values"`
	ValueSources map[string]AgentSource     `json:"value_sources"`
	File         NodeFileState              `json:"file"`
}

// GroupAgentSettings is one group's view
// (eridian.group_agent_settings/v1).
type GroupAgentSettings struct {
	Schema   string        `json:"schema"`
	GroupID  string        `json:"group_id"`
	Name     string        `json:"name"`
	Settings AgentSettings `json:"settings"`
	// Members counts the group's nodes; Inheriting those whose defaults
	// group it is.
	Members    int `json:"members"`
	Inheriting int `json:"inheriting"`
	// Overrides counts inheriting nodes that override at least one knob.
	Overrides      int `json:"overrides"`
	HeartbeatLimit int `json:"heartbeat_limit_seconds"`
}

// AgentSettingsRecord is one stored record in a list.
type AgentSettingsRecord struct {
	ID       string        `json:"id"` // group or node ID
	Settings AgentSettings `json:"settings"`
}

// AgentSettingsList lists every group's and node's record
// (eridian.agent_settings_list/v1).
type AgentSettingsList struct {
	Schema         string                `json:"schema"`
	Groups         []AgentSettingsRecord `json:"groups"`
	Nodes          []AgentSettingsRecord `json:"nodes"`
	HeartbeatLimit int                   `json:"heartbeat_limit_seconds"`
}

// AgentSettingsValidation answers a proposed change
// (eridian.agent_settings_validation/v1); nothing is stored. Changes are
// the record's changed knobs; Affected the nodes whose resolved values
// change.
type AgentSettingsValidation struct {
	Schema       string             `json:"schema"`
	Valid        bool               `json:"valid"`
	Errors       []TransportProblem `json:"errors"`
	Warnings     []TransportProblem `json:"warnings"`
	Changes      []AgentChange      `json:"changes"`
	BaseRevision uint64             `json:"base_revision"`
	Affected     int                `json:"affected"`
}

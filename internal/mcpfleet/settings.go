package mcpfleet

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Runtime settings tools (card ST1, extended by card ST4): generic get /
// validate / set / history / rollback over every controller-stored
// settings document:
//
//	cluster        /api/v1/settings/cluster               (catalog keys, history, rollback)
//	node_defaults  /api/v1/settings/node                  (cluster default node record, card ST3)
//	group          /api/v1/groups/{id}/agent-settings     (a server group's node settings)
//	server         /api/v1/nodes/{id}/agent-settings      (one server's overrides)
//	transport      /api/v1/transport                      (peer transport, history, rollback)
//	ops            /api/v1/ops/settings                   (alert and automation limits)
//
// Every document is shown as a flat map of values: catalog keys for the
// cluster and node documents (the typed agent knobs by their catalog keys
// agent.transfer_cap_mib_per_second, agent.report_interval_seconds and
// agent.scan_interval_minutes, plus defaults_group_id on servers), field
// names for transport and dotted field paths for ops
// (heartbeat.overdue_seconds). Changes merge into the current values; null
// resets a key (unset/inherit, or the built-in value for transport and
// ops). Writes always preview first and apply with the confirmation.

// Settings documents.
const (
	DocCluster      = "cluster"
	DocNodeDefaults = "node_defaults"
	DocGroup        = "group"
	DocServer       = "server"
	DocTransport    = "transport"
	DocOps          = "ops"
)

// SettingsDocuments lists the documents the eridian_settings_* tools edit.
var SettingsDocuments = []string{DocCluster, DocNodeDefaults, DocGroup, DocServer, DocTransport, DocOps}

const docHelp = "settings document: cluster (default; catalog keys), node_defaults (cluster-wide node defaults), group (needs group_id), " +
	"server (needs node_id), transport (peer transport) or ops (alert and automation limits)"

// SettingsGetInput selects what eridian_settings_get returns.
type SettingsGetInput struct {
	Document       string `json:"document,omitempty" jsonschema:"settings document (default cluster)"`
	GroupID        string `json:"group_id,omitempty" jsonschema:"group of document group"`
	NodeID         string `json:"node_id,omitempty" jsonschema:"server of document server"`
	IncludeHistory bool   `json:"include_history,omitempty" jsonschema:"also return earlier versions (rollback targets)"`
	IncludeNodes   bool   `json:"include_nodes,omitempty" jsonschema:"also return every approved server's delivery state (cluster, transport)"`
}

// SettingsGetOutput is one document's values plus its view.
type SettingsGetOutput struct {
	Document  string                `json:"document"`
	Revision  uint64                `json:"revision" jsonschema:"current document revision (0: never written); pass as expected_revision"`
	Values    map[string]any        `json:"values" jsonschema:"the document's editable values by key (what eridian_settings_set merges into)"`
	Effective []apiv1.SettingValue  `json:"effective,omitempty" jsonschema:"cluster: every key with its effective value and source (default, file, cluster); file_shadowed marks a file seed the document overrides"`
	Keys      []apiv1.SettingKey    `json:"keys,omitempty" jsonschema:"the catalog of the document's keys: type, bounds, default, file key"`
	Counts    *apiv1.SettingsCounts `json:"counts,omitempty"`
	Nodes     []apiv1.SettingsNode  `json:"nodes,omitempty"`
	History   []SettingsVersion     `json:"history,omitempty"`
	Defaults  map[string]any        `json:"defaults,omitempty" jsonschema:"transport and ops: the built-in values null resets to"`
	View      map[string]any        `json:"view,omitempty" jsonschema:"node_defaults, group, server, ops: the controller's full view (effective values, sources, apply state)"`
	UpdatedBy string                `json:"updated_by,omitempty"`
}

// SettingsVersion is one stored version of a document.
type SettingsVersion struct {
	Revision  uint64         `json:"revision"`
	Values    map[string]any `json:"values"`
	Note      string         `json:"note,omitempty"`
	UpdatedAt *time.Time     `json:"updated_at,omitempty"`
	UpdatedBy string         `json:"updated_by,omitempty"`
}

// SettingsChangeInput proposes changes merged into the current document.
type SettingsChangeInput struct {
	Document string `json:"document,omitempty" jsonschema:"settings document (default cluster)"`
	GroupID  string `json:"group_id,omitempty" jsonschema:"group of document group"`
	NodeID   string `json:"node_id,omitempty" jsonschema:"server of document server"`
	// Values maps keys to new values; null resets a key.
	Values           map[string]any `json:"values" jsonschema:"keys to change; a null value resets the key (unset, inherit or built-in value)"`
	Note             string         `json:"note,omitempty" jsonschema:"why (recorded with the new version in the history)"`
	ExpectedRevision *uint64        `json:"expected_revision,omitempty" jsonschema:"revision the change is based on (from eridian_settings_get); default: the current one"`
	// ConfirmNameserver confirms turning nameserver.enabled off on servers
	// assigned to hosted DNS domains (node documents; else refused with
	// reason nameserver_assigned) and what renames nameservers
	// (nameserver_renamed): a cluster change of dns.nameserver_domain, or a
	// typed name another server has automatically.
	ConfirmNameserver bool   `json:"confirm_nameserver,omitempty" jsonschema:"node_defaults, group, server: allow turning the nameserver off on servers assigned to hosted DNS domains (they stop answering); server: allow a nameserver.public_name another server has automatically, which gets another name; cluster: allow a change of dns.nameserver_domain that renames nameservers or takes their name away; only after the user explicitly agrees"`
	Mode              string `json:"mode,omitempty"`
	Confirmation      string `json:"confirmation,omitempty"`
}

// SettingsImpact is what a change would do.
type SettingsImpact struct {
	Document     string                  `json:"document"`
	BaseRevision uint64                  `json:"base_revision"`
	Valid        bool                    `json:"valid"`
	Errors       []apiv1.SettingsProblem `json:"errors"`
	Warnings     []apiv1.SettingsProblem `json:"warnings"`
	Changes      []apiv1.SettingsChange  `json:"changes"`
	Targets      int                     `json:"targets" jsonschema:"approved servers that receive the document (cluster, transport) or whose resolved values change (node documents)"`
	Offline      int                     `json:"offline"`
}

// SettingsHistoryInput selects a document's history.
type SettingsHistoryInput struct {
	Document string `json:"document,omitempty" jsonschema:"settings document (default cluster)"`
	GroupID  string `json:"group_id,omitempty" jsonschema:"group of document group"`
	NodeID   string `json:"node_id,omitempty" jsonschema:"server of document server"`
}

// SettingsHistoryOutput is a document's stored earlier versions (rollback
// targets), newest first.
type SettingsHistoryOutput struct {
	Document string            `json:"document"`
	Revision uint64            `json:"revision"`
	Versions []SettingsVersion `json:"versions" jsonschema:"earlier versions newest first (at most 20); pass a revision to eridian_settings_rollback"`
}

// SettingsRollbackInput restores an earlier version.
type SettingsRollbackInput struct {
	Document     string `json:"document,omitempty" jsonschema:"settings document (default cluster)"`
	GroupID      string `json:"group_id,omitempty" jsonschema:"group of document group"`
	NodeID       string `json:"node_id,omitempty" jsonschema:"server of document server"`
	Revision     uint64 `json:"revision" jsonschema:"version to restore (from eridian_settings_history); 0 restores the built-in state (cluster, node documents: nothing set; transport, ops: built-in values)"`
	Note         string `json:"note,omitempty"`
	Mode         string `json:"mode,omitempty"`
	Confirmation string `json:"confirmation,omitempty"`
	// ConfirmNameserver confirms restoring a version that turns
	// nameserver.enabled off on servers assigned to hosted DNS domains (node
	// documents; reason nameserver_assigned) or that renames nameservers
	// (cluster, dns.nameserver_domain; reason nameserver_renamed).
	ConfirmNameserver bool `json:"confirm_nameserver,omitempty" jsonschema:"node_defaults, group, server: allow restoring a version that turns the nameserver off on servers assigned to hosted DNS domains (they stop answering); cluster: allow restoring another dns.nameserver_domain, which renames nameservers; only after the user explicitly agrees"`
}

func docSchema(in *jsonschema.Schema, docs ...string) {
	if len(docs) == 0 {
		docs = SettingsDocuments
	}
	enum(in, "document", docs...)
	in.Properties["document"].Description = docHelp
	if in.Properties["group_id"] != nil {
		maxLen(in, 64, "group_id", "node_id")
	}
}

func (m *module) settings(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_settings_get", Title: "Show settings", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show one settings document: cluster runtime settings (default: key catalog, effective values and sources, shadowed file seeds), " +
			"node_defaults, a group's or a server's node settings, transport or ops settings. Values are what eridian_settings_set merges into.",
		Schema: func(in *jsonschema.Schema) { docSchema(in) },
	}, settingsGet)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_settings_validate", Title: "Validate settings", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Check proposed changes to a settings document (merged into the current values; null resets a key) without storing anything: " +
			"errors, warnings, the diff and the servers it reaches.",
		Schema: func(in *jsonschema.Schema) {
			docSchema(in)
			maxLen(in, 256, "note")
			delete(in.Properties, "mode")
			delete(in.Properties, "confirmation")
			delete(in.Properties, "confirm_nameserver")
		},
	}, func(ctx context.Context, c *mcpserver.Call, in SettingsChangeInput) (SettingsImpact, error) {
		p, err := m.settingsPlan(ctx, c, in)
		return p.imp, err
	})
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_settings_set", Title: "Change settings", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Description: "Change a settings document (cluster, node_defaults, group, server, transport, ops). Values merge into the current values " +
			"(null resets a key). Preview first (default): nothing changes; show the diff to the user, then apply with the confirmation. " +
			"The write is conditional on the previewed revision, so a concurrent change is refused (revision_mismatch). Trust and secret keys " +
			"(reauth in the key catalog of eridian_settings_get) need a credential granted " + PermSecretWrite + "; without it they are " +
			"refused with reason reauth_required. The cluster key dns.nameserver_domain (automatic nameserver names) also needs dns.edit, and a " +
			"change that renames nameservers is refused (reason nameserver_renamed, with the servers) unless confirm_nameserver is set after " +
			"the user agrees.",
		Schema: func(in *jsonschema.Schema) { docSchema(in); modeSchema(in); maxLen(in, 256, "note") },
	}, m.settingsSet)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_settings_history", Title: "Settings history", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Earlier stored versions of any settings document (cluster, node_defaults, group, server, transport, ops), newest " +
			"first, with who wrote them and why: the rollback targets of eridian_settings_rollback.",
		Schema: func(in *jsonschema.Schema) { docSchema(in) },
	}, settingsHistory)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_settings_rollback", Title: "Roll back settings", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Description: "Restore an earlier version of a settings document (cluster, node_defaults, group, server, transport, ops) as a new " +
			"revision. Preview first (default): shows the diff; apply with the confirmation after the user approves. The write is " +
			"conditional on the previewed revision, so a concurrent change is refused (revision_mismatch). A node settings version that " +
			"turns the nameserver off on servers assigned to hosted DNS domains is refused (reason nameserver_assigned) unless " +
			"confirm_nameserver is set after the user agrees; so is a cluster version whose dns.nameserver_domain renames nameservers " +
			"(reason nameserver_renamed; also needs dns.edit).",
		Schema: func(in *jsonschema.Schema) { docSchema(in); modeSchema(in); maxLen(in, 256, "note") },
	}, m.settingsRollback)
}

// ---- documents ----

type docRef struct{ doc, groupID, nodeID string }

func resolveDoc(doc, group, node string) (docRef, error) {
	if doc == "" {
		doc = DocCluster
	}
	d := docRef{doc: doc}
	switch doc {
	case DocGroup:
		if err := checkID(group, apiv1.PrefixGroup, "group_id"); err != nil {
			return d, err
		}
		d.groupID = group
	case DocServer:
		if err := checkID(node, apiv1.PrefixNode, "node_id"); err != nil {
			return d, err
		}
		d.nodeID = node
	case DocCluster, DocNodeDefaults, DocTransport, DocOps:
	default:
		return d, apiv1.Errorf(apiv1.CodeInvalidArgument, "document must be one of %s", strings.Join(SettingsDocuments, ", ")).WithField("document")
	}
	if group != "" && doc != DocGroup {
		return d, apiv1.NewError(apiv1.CodeInvalidArgument, "group_id goes with document group").WithField("group_id")
	}
	if node != "" && doc != DocServer {
		return d, apiv1.NewError(apiv1.CodeInvalidArgument, "node_id goes with document server").WithField("node_id")
	}
	return d, nil
}

func (d docRef) path() string {
	switch d.doc {
	case DocCluster:
		return "/api/v1/settings/cluster"
	case DocNodeDefaults:
		return "/api/v1/settings/node"
	case DocGroup:
		return "/api/v1/groups/" + esc(d.groupID) + "/agent-settings"
	case DocServer:
		return "/api/v1/nodes/" + esc(d.nodeID) + "/agent-settings"
	case DocTransport:
		return "/api/v1/transport"
	}
	return "/api/v1/ops/settings"
}

func (d docRef) agent() bool {
	return d.doc == DocNodeDefaults || d.doc == DocGroup || d.doc == DocServer
}

// key identifies the document in confirmation revisions.
func (d docRef) key() string { return "settings:" + d.doc + ":" + d.groupID + d.nodeID }

// subject is the audit subject of the document.
func (d docRef) subject() (apiv1.ResourceKind, string) {
	switch d.doc {
	case DocCluster:
		return apiv1.ResourceKind("settings"), apiv1.SettingsScopeCluster
	case DocNodeDefaults:
		return apiv1.ResourceAgentSettings, apiv1.NodeDefaultsID
	case DocGroup:
		return apiv1.ResourceAgentSettings, d.groupID
	case DocServer:
		return apiv1.ResourceAgentSettings, d.nodeID
	case DocTransport:
		return apiv1.ResourceTransport, apiv1.TransportResourceID
	}
	return apiv1.ResourceOpsSettings, apiv1.OpsSettingsID
}

// docState is a loaded document.
type docState struct {
	ref      docRef
	rev      uint64
	flat     map[string]json.RawMessage
	defaults map[string]json.RawMessage // transport, ops
	history  []SettingsVersion
	histRaw  map[uint64]map[string]json.RawMessage // flat values by revision
	out      SettingsGetOutput
}

// typed agent knobs: catalog key ↔ record JSON field.
var agentTyped = map[string]string{
	apiv1.NodeKeyTransferCap:      string(apiv1.AgentFieldTransferCap),
	apiv1.NodeKeyReportInterval:   string(apiv1.AgentFieldReport),
	apiv1.NodeKeyScanIntervalMins: string(apiv1.AgentFieldScan),
}

const fieldDefaultsGroup = "defaults_group_id"

// metaFields are never values of typed documents.
var metaFields = map[string]bool{"schema": true, "revision": true, "note": true, "updated_at": true, "updated_by": true,
	"email_configured": true}

// flatten turns a typed document into dotted leaf paths.
func flatten(v any) map[string]json.RawMessage {
	b, _ := json.Marshal(v)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	out := map[string]json.RawMessage{}
	var walk func(prefix string, m map[string]json.RawMessage)
	walk = func(prefix string, m map[string]json.RawMessage) {
		for k, raw := range m {
			if prefix == "" && metaFields[k] {
				continue
			}
			var inner map[string]json.RawMessage
			if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) && json.Unmarshal(raw, &inner) == nil {
				walk(prefix+k+".", inner)
				continue
			}
			out[prefix+k] = raw
		}
	}
	walk("", m)
	return out
}

// unflatten is flatten's inverse.
func unflatten(flat map[string]json.RawMessage) map[string]any {
	out := map[string]any{}
	for k, raw := range flat {
		parts := strings.Split(k, ".")
		cur := out
		for _, p := range parts[:len(parts)-1] {
			next, ok := cur[p].(map[string]any)
			if !ok {
				next = map[string]any{}
				cur[p] = next
			}
			cur = next
		}
		cur[parts[len(parts)-1]] = raw
	}
	return out
}

func agentFlat(a apiv1.AgentSettings, server bool) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for k, v := range a.Values {
		out[k] = v
	}
	for key, p := range map[string]*int{apiv1.NodeKeyTransferCap: a.TransferCapMiB, apiv1.NodeKeyReportInterval: a.ReportIntervalSeconds,
		apiv1.NodeKeyScanIntervalMins: a.ScanIntervalMinutes} {
		if p != nil {
			out[key], _ = json.Marshal(*p)
		}
	}
	if server && a.DefaultsGroupID != "" {
		out[fieldDefaultsGroup], _ = json.Marshal(a.DefaultsGroupID)
	}
	return out
}

func agentBody(flat map[string]json.RawMessage) (apiv1.AgentSettings, error) {
	a := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings}
	for k, raw := range flat {
		if _, ok := agentTyped[k]; ok {
			var n int
			if err := json.Unmarshal(raw, &n); err != nil {
				return a, apiv1.Errorf(apiv1.CodeInvalidArgument, "values.%s must be an integer", k).WithField("values." + k)
			}
			switch k {
			case apiv1.NodeKeyTransferCap:
				a.TransferCapMiB = &n
			case apiv1.NodeKeyReportInterval:
				a.ReportIntervalSeconds = &n
			default:
				a.ScanIntervalMinutes = &n
			}
			continue
		}
		if k == fieldDefaultsGroup {
			if err := json.Unmarshal(raw, &a.DefaultsGroupID); err != nil {
				return a, apiv1.NewError(apiv1.CodeInvalidArgument, "values.defaults_group_id must be a group ID").WithField("values." + k)
			}
			continue
		}
		if a.Values == nil {
			a.Values = map[string]json.RawMessage{}
		}
		a.Values[k] = raw
	}
	return a, nil
}

func decoded(flat map[string]json.RawMessage) map[string]any {
	out := make(map[string]any, len(flat))
	for k, raw := range flat {
		var x any
		_ = json.Unmarshal(raw, &x)
		out[k] = x
	}
	return out
}

func viewMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if r, ok := redact(m).(map[string]any); ok {
		return r
	}
	return m
}

// loadDoc reads the document and its view.
func loadDoc(ctx context.Context, c *mcpserver.Call, d docRef) (*docState, error) {
	s := &docState{ref: d}
	switch d.doc {
	case DocCluster:
		var v apiv1.Settings
		if err := get(ctx, c, d.path(), nil, &v); err != nil {
			return nil, err
		}
		s.rev, s.flat = v.Current.Revision, map[string]json.RawMessage{}
		for k, raw := range v.Current.Values {
			s.flat[k] = raw
		}
		for _, h := range v.History {
			s.keep(h.Revision, h.Values)
			s.history = append(s.history, SettingsVersion{Revision: h.Revision, Values: decoded(h.Values), Note: h.Note,
				UpdatedAt: h.UpdatedAt, UpdatedBy: h.UpdatedBy})
		}
		counts := v.Counts
		s.out = SettingsGetOutput{Effective: v.Effective, Counts: &counts, Nodes: v.Nodes, UpdatedBy: v.Current.UpdatedBy}
	case DocNodeDefaults:
		var v apiv1.NodeDefaults
		if err := get(ctx, c, d.path(), nil, &v); err != nil {
			return nil, err
		}
		s.rev, s.flat = v.Settings.Revision, agentFlat(v.Settings, false)
		s.out = SettingsGetOutput{Keys: v.Keys, View: viewMap(v), UpdatedBy: v.Settings.UpdatedBy}
		delete(s.out.View, "keys")
	case DocGroup:
		var v apiv1.GroupAgentSettings
		if err := get(ctx, c, d.path(), nil, &v); err != nil {
			return nil, err
		}
		s.rev, s.flat = v.Settings.Revision, agentFlat(v.Settings, false)
		s.out = SettingsGetOutput{View: viewMap(v), UpdatedBy: v.Settings.UpdatedBy}
	case DocServer:
		var v apiv1.NodeAgentSettings
		if err := get(ctx, c, d.path(), nil, &v); err != nil {
			return nil, err
		}
		s.rev, s.flat = v.Override.Revision, agentFlat(v.Override, true)
		s.out = SettingsGetOutput{View: viewMap(v), UpdatedBy: v.Override.UpdatedBy}
	case DocTransport:
		var v apiv1.Transport
		if err := get(ctx, c, d.path(), nil, &v); err != nil {
			return nil, err
		}
		s.rev, s.flat, s.defaults = v.Current.Revision, flatten(v.Current), flatten(v.Defaults)
		for _, h := range v.History {
			s.keep(h.Revision, flatten(h))
			s.history = append(s.history, SettingsVersion{Revision: h.Revision, Values: decoded(flatten(h)), Note: h.Note,
				UpdatedAt: h.UpdatedAt, UpdatedBy: h.UpdatedBy})
		}
		counts := v.Counts
		s.out = SettingsGetOutput{Counts: &counts, Nodes: v.Nodes, UpdatedBy: v.Current.UpdatedBy}
	case DocOps:
		var v apiv1.OpsSettings
		if err := get(ctx, c, d.path(), nil, &v); err != nil {
			return nil, err
		}
		s.rev, s.flat, s.defaults = v.Revision, flatten(v), flatten(apiv1.DefaultOpsSettings())
		s.out = SettingsGetOutput{View: viewMap(v), UpdatedBy: v.UpdatedBy}
	}
	s.out.Document, s.out.Revision, s.out.Values = d.doc, s.rev, decoded(s.flat)
	if s.defaults != nil {
		s.out.Defaults = decoded(s.defaults)
	}
	return s, nil
}

func settingsGet(ctx context.Context, c *mcpserver.Call, in SettingsGetInput) (SettingsGetOutput, error) {
	d, err := resolveDoc(in.Document, in.GroupID, in.NodeID)
	if err != nil {
		return SettingsGetOutput{}, err
	}
	s, err := loadDoc(ctx, c, d)
	if err != nil {
		return SettingsGetOutput{}, err
	}
	out := s.out
	if d.doc == DocCluster {
		var cat apiv1.SettingsCatalog
		if err := get(ctx, c, "/api/v1/settings/catalog", nil, &cat); err != nil {
			return SettingsGetOutput{}, err
		}
		out.Keys = cat.Keys
	}
	if !in.IncludeNodes {
		out.Nodes = nil
	}
	if in.IncludeHistory {
		if err := s.versions(ctx, c); err != nil {
			return SettingsGetOutput{}, err
		}
		out.History = s.history
	}
	return out, nil
}

// ---- plan / validate / apply ----

type settingsPlan struct {
	state *docState
	next  map[string]json.RawMessage
	body  any
	imp   SettingsImpact
}

func (s *docState) keep(rev uint64, flat map[string]json.RawMessage) {
	if s.histRaw == nil {
		s.histRaw = map[uint64]map[string]json.RawMessage{}
	}
	s.histRaw[rev] = flat
}

func problems(ps []apiv1.TransportProblem) []apiv1.SettingsProblem {
	out := []apiv1.SettingsProblem{}
	for _, p := range ps {
		out = append(out, apiv1.SettingsProblem{Field: p.Field, Message: p.Message})
	}
	return out
}

// body builds the PUT/validate body of next.
func (s *docState) body(next map[string]json.RawMessage, note string) (any, error) {
	switch s.ref.doc {
	case DocCluster:
		return apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument, Scope: apiv1.SettingsScopeCluster, Note: note, Values: next}, nil
	case DocNodeDefaults, DocGroup, DocServer:
		a, err := agentBody(next)
		a.Note = note
		return a, err
	}
	m := unflatten(next)
	if s.ref.doc == DocTransport {
		m["schema"], m["note"] = apiv1.SchemaTransportSettings, note
	} else {
		m["schema"] = apiv1.SchemaOpsSettings
		if note != "" {
			m["note"] = note
		}
	}
	return m, nil
}

// mergeValues applies the requested changes to the current values.
func (s *docState) merge(values map[string]any) (map[string]json.RawMessage, error) {
	next := map[string]json.RawMessage{}
	for k, raw := range s.flat {
		next[k] = raw
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var nodeKeys map[string]apiv1.SettingKey
	if s.ref.agent() {
		nodeKeys = apiv1.KeyIndex(apiv1.NodeSettingKeys())
	}
	for _, k := range keys {
		name := k
		if s.ref.agent() {
			for key, field := range agentTyped { // accept the record field names too
				if k == field {
					name = key
				}
			}
			_, known := nodeKeys[name]
			if !known && !(name == fieldDefaultsGroup && s.ref.doc == DocServer) {
				return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "values.%s is not a node settings key (see eridian_settings_get document node_defaults keys)", k).
					WithField("values." + k)
			}
		}
		if s.defaults != nil {
			if _, ok := s.defaults[name]; !ok {
				return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "values.%s is not a %s setting (see defaults in eridian_settings_get)", k, s.ref.doc).
					WithField("values." + k)
			}
		}
		if values[k] == nil {
			if def, ok := s.defaults[name]; ok {
				next[name] = def
			} else {
				delete(next, name)
			}
			continue
		}
		b, err := json.Marshal(values[k])
		if err != nil {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "values.%s is not JSON", k).WithField("values." + k)
		}
		next[name] = b
	}
	return next, nil
}

// check validates next on the controller (or locally for ops).
func (s *docState) check(ctx context.Context, c *mcpserver.Call, next map[string]json.RawMessage, body any) (SettingsImpact, error) {
	imp := SettingsImpact{Document: s.ref.doc, BaseRevision: s.rev, Valid: true, Errors: []apiv1.SettingsProblem{},
		Warnings: []apiv1.SettingsProblem{}, Changes: apiv1.DiffSettings(s.flat, next)}
	switch s.ref.doc {
	case DocCluster:
		var val apiv1.SettingsValidation
		if err := send(ctx, c, http.MethodPost, s.ref.path()+"/validate", 0, body, &val); err != nil {
			return imp, err
		}
		imp.Valid, imp.Errors, imp.Warnings, imp.Changes, imp.Targets, imp.Offline = val.Valid, val.Errors, val.Warnings, val.Changes, val.Targets, val.Offline
	case DocNodeDefaults, DocGroup, DocServer:
		var val apiv1.AgentSettingsValidation
		if err := send(ctx, c, http.MethodPost, s.ref.path()+"/validate", 0, body, &val); err != nil {
			return imp, err
		}
		imp.Valid, imp.Errors, imp.Warnings, imp.Targets = val.Valid, problems(val.Errors), problems(val.Warnings), val.Affected
	case DocTransport:
		var val apiv1.TransportValidation
		if err := send(ctx, c, http.MethodPost, "/api/v1/transport/validate", 0, body, &val); err != nil {
			return imp, err
		}
		imp.Valid, imp.Errors, imp.Warnings, imp.Targets, imp.Offline = val.Valid, problems(val.Errors), problems(val.Warnings), val.Targets, val.Offline
	case DocOps:
		b, _ := json.Marshal(body)
		var o apiv1.OpsSettings
		err := json.Unmarshal(b, &o)
		if err == nil {
			err = o.Validate()
		}
		if err != nil {
			field := ""
			if e, ok := err.(*apiv1.Error); ok {
				field = e.Field
			}
			imp.Valid, imp.Errors = false, []apiv1.SettingsProblem{{Field: field, Message: err.Error()}}
		}
	}
	if imp.Errors == nil {
		imp.Errors = []apiv1.SettingsProblem{}
	}
	if imp.Warnings == nil {
		imp.Warnings = []apiv1.SettingsProblem{}
	}
	if imp.Changes == nil {
		imp.Changes = []apiv1.SettingsChange{}
	}
	return imp, nil
}

func (m *module) settingsPlan(ctx context.Context, c *mcpserver.Call, in SettingsChangeInput) (settingsPlan, error) {
	if len(in.Values) == 0 {
		return settingsPlan{}, apiv1.NewError(apiv1.CodeInvalidArgument, "values must name at least one key").WithField("values")
	}
	d, err := resolveDoc(in.Document, in.GroupID, in.NodeID)
	if err != nil {
		return settingsPlan{}, err
	}
	s, err := loadDoc(ctx, c, d)
	if err != nil {
		return settingsPlan{}, err
	}
	if in.ExpectedRevision != nil && *in.ExpectedRevision != s.rev {
		return settingsPlan{}, apiv1.Errorf(apiv1.CodeRevisionMismatch,
			"the %s settings are at revision %d, not %d: read them again", d.doc, s.rev, *in.ExpectedRevision).WithField("expected_revision")
	}
	next, err := s.merge(in.Values)
	if err != nil {
		return settingsPlan{}, err
	}
	body, err := s.body(next, in.Note)
	if err != nil {
		return settingsPlan{}, err
	}
	imp, err := s.check(ctx, c, next, body)
	if err != nil {
		return settingsPlan{}, err
	}
	return settingsPlan{state: s, next: next, body: body, imp: imp}, nil
}

func (m *module) settingsSet(ctx context.Context, c *mcpserver.Call, in SettingsChangeInput) (ChangeResult[SettingsImpact, SettingsGetOutput], error) {
	type R = ChangeResult[SettingsImpact, SettingsGetOutput]
	const tool = "eridian_settings_set"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	key := struct {
		Document, GroupID, NodeID string
		Values                    map[string]any
		Note                      string
		ConfirmNameserver         bool
	}{in.Document, in.GroupID, in.NodeID, in.Values, in.Note, in.ConfirmNameserver}
	if key.Document == "" {
		key.Document = DocCluster
	}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	p, err := m.settingsPlan(ctx, c, in)
	if err != nil {
		return R{}, err
	}
	s, imp := p.state, p.imp
	if err := checkConfirmNameserver(s.ref, imp.Changes, in.ConfirmNameserver); err != nil {
		return R{}, err
	}
	if g != nil && g.revs[s.ref.key()] != s.rev {
		return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the %s settings changed since the preview (now revision %d): preview again", s.ref.doc, s.rev)
	}
	// Settings reach many servers: always preview → confirm → apply.
	out := R{Mode: mode, Impact: imp, RequiresConfirmation: true}
	for _, w := range imp.Warnings {
		out.Warnings = append(out.Warnings, w.Field+": "+w.Message)
	}
	out.Warnings = append(out.Warnings, renameWarning(s.ref, imp, in.ConfirmNameserver)...)
	if !imp.Valid {
		e := imp.Errors[0]
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, strings.TrimPrefix(e.Field+": ", ": ")+e.Message).WithField(e.Field)
	}
	if len(imp.Changes) == 0 {
		return R{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "the settings already have these values").WithField("values")
	}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{s.ref.key(): s.rev}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(false)
		return out, nil
	}
	if g == nil {
		return R{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "settings changes need the confirmation from a preview "+
			"of exactly this request; call with mode preview, show the diff to the user and apply only with their approval").WithField("confirmation")
	}
	if err := sendQ(ctx, c, http.MethodPut, s.ref.path(), nameserverQuery(in.ConfirmNameserver), s.rev, p.body, nil); err != nil {
		return R{}, err
	}
	res, err := loadDoc(ctx, c, s.ref)
	if err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res.out
	return out, nil
}

// ---- history / rollback ----

// versions loads the stored earlier versions of documents whose history
// is a separate route (node documents, ops); cluster and transport carry
// theirs in the document.
func (s *docState) versions(ctx context.Context, c *mcpserver.Call) error {
	switch s.ref.doc {
	case DocCluster, DocTransport:
		return nil
	case DocOps:
		var h apiv1.OpsSettingsHistory
		if err := get(ctx, c, s.ref.path()+"/history", nil, &h); err != nil {
			return err
		}
		for _, v := range h.Versions {
			flat := flatten(v)
			s.keep(v.Revision, flat)
			s.history = append(s.history, SettingsVersion{Revision: v.Revision, Values: decoded(flat), Note: v.Note,
				UpdatedAt: v.UpdatedAt, UpdatedBy: v.UpdatedBy})
		}
	default:
		var h apiv1.AgentSettingsHistory
		if err := get(ctx, c, s.ref.path()+"/history", nil, &h); err != nil {
			return err
		}
		for _, v := range h.Versions {
			flat := agentFlat(v, s.ref.doc == DocServer)
			s.keep(v.Revision, flat)
			s.history = append(s.history, SettingsVersion{Revision: v.Revision, Values: decoded(flat), Note: v.Note,
				UpdatedAt: v.UpdatedAt, UpdatedBy: v.UpdatedBy})
		}
	}
	return nil
}

func settingsHistory(ctx context.Context, c *mcpserver.Call, in SettingsHistoryInput) (SettingsHistoryOutput, error) {
	d, err := resolveDoc(in.Document, in.GroupID, in.NodeID)
	if err != nil {
		return SettingsHistoryOutput{}, err
	}
	s, err := loadDoc(ctx, c, d)
	if err != nil {
		return SettingsHistoryOutput{}, err
	}
	if err := s.versions(ctx, c); err != nil {
		return SettingsHistoryOutput{}, err
	}
	out := SettingsHistoryOutput{Document: d.doc, Revision: s.rev, Versions: s.history}
	if out.Versions == nil {
		out.Versions = []SettingsVersion{}
	}
	return out, nil
}

func (m *module) settingsRollback(ctx context.Context, c *mcpserver.Call, in SettingsRollbackInput) (ChangeResult[SettingsImpact, SettingsGetOutput], error) {
	type R = ChangeResult[SettingsImpact, SettingsGetOutput]
	const tool = "eridian_settings_rollback"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	d, err := resolveDoc(in.Document, in.GroupID, in.NodeID)
	if err != nil {
		return R{}, err
	}
	key := struct {
		Document, GroupID, NodeID string
		Revision                  uint64
		Note                      string
		ConfirmNameserver         bool
	}{d.doc, d.groupID, d.nodeID, in.Revision, in.Note, in.ConfirmNameserver}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	s, err := loadDoc(ctx, c, d)
	if err != nil {
		return R{}, err
	}
	if g != nil && g.revs[d.key()] != s.rev {
		return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the %s settings changed since the preview (now revision %d): preview again", d.doc, s.rev)
	}
	if err := s.versions(ctx, c); err != nil {
		return R{}, err
	}
	var target map[string]json.RawMessage
	switch {
	case in.Revision == 0 && s.defaults == nil: // cluster, node documents: nothing set
		target = map[string]json.RawMessage{}
	case in.Revision == 0:
		target = s.defaults
	default:
		if h, ok := s.histRaw[in.Revision]; ok {
			target = h
		}
	}
	if target == nil {
		return R{}, apiv1.Errorf(apiv1.CodeNotFound, "revision %d is not in the %s history (see eridian_settings_history)", in.Revision, d.doc).WithField("revision")
	}
	imp := SettingsImpact{Document: d.doc, BaseRevision: s.rev, Valid: true, Errors: []apiv1.SettingsProblem{}, Warnings: []apiv1.SettingsProblem{},
		Changes: apiv1.DiffSettings(s.flat, target), Targets: len(s.out.Nodes)}
	if err := checkConfirmNameserver(d, imp.Changes, in.ConfirmNameserver); err != nil {
		return R{}, err
	}
	if len(imp.Changes) == 0 {
		return R{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "the %s settings already have revision %d's values", d.doc, in.Revision).WithField("revision")
	}
	if d.agent() || d.doc == DocOps || d.doc == DocCluster && changesNameserverDomain(imp.Changes) {
		// Check the restored values as they stand today (a server may have
		// left the group a version names, bounds may have changed, the
		// nameserver domain may be gone or rename nameservers).
		body, err := s.body(target, in.Note)
		if err != nil {
			return R{}, err
		}
		if imp, err = s.check(ctx, c, target, body); err != nil {
			return R{}, err
		}
	}
	out := R{Mode: mode, Impact: imp, RequiresConfirmation: true}
	for _, w := range imp.Warnings {
		out.Warnings = append(out.Warnings, w.Field+": "+w.Message)
	}
	out.Warnings = append(out.Warnings, renameWarning(d, imp, in.ConfirmNameserver)...)
	if !imp.Valid {
		e := imp.Errors[0]
		return R{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "revision %d can no longer be restored: %s", in.Revision,
			strings.TrimPrefix(e.Field+": ", ": ")+e.Message).WithField("revision")
	}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{d.key(): s.rev}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(false)
		return out, nil
	}
	if g == nil {
		return R{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "a rollback needs the confirmation from a preview of exactly this request; "+
			"call with mode preview, show the diff to the user and apply only with their approval").WithField("confirmation")
	}
	var body any
	path := d.path() + "/rollback"
	switch d.doc {
	case DocCluster:
		body = apiv1.SettingsRollback{Schema: apiv1.SchemaSettingsRollback, Revision: in.Revision, Note: in.Note}
	case DocTransport:
		body = apiv1.TransportRollback{Schema: apiv1.SchemaTransportRollback, Revision: in.Revision, Note: in.Note}
	default: // node documents, ops
		body = apiv1.VersionRollback{Schema: apiv1.SchemaVersionRollback, Revision: in.Revision, Note: in.Note}
	}
	if err := sendQ(ctx, c, http.MethodPost, path, nameserverQuery(in.ConfirmNameserver), s.rev, body, nil); err != nil {
		return R{}, err
	}
	res, err := loadDoc(ctx, c, d)
	if err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res.out
	return out, nil
}

// ---- nameserver confirmation ----

func changesNameserverDomain(changes []apiv1.SettingsChange) bool {
	return slices.ContainsFunc(changes, func(c apiv1.SettingsChange) bool { return c.Key == apiv1.SettingDNSNameserverDomain })
}

// checkConfirmNameserver refuses confirm_nameserver where it confirms
// nothing: it goes with node settings and with a change of the cluster
// setting dns.nameserver_domain.
func checkConfirmNameserver(d docRef, changes []apiv1.SettingsChange, confirm bool) error {
	if !confirm || d.agent() || d.doc == DocCluster && changesNameserverDomain(changes) {
		return nil
	}
	return apiv1.NewError(apiv1.CodeInvalidArgument, "confirm_nameserver applies only to node_defaults, group and server documents "+
		"and to a change of "+apiv1.SettingDNSNameserverDomain+" in the cluster document").WithField(dnsConfirmNameserver)
}

// renameWarning says in a preview that the controller asks for
// confirm_nameserver when the nameserver domain renames nameservers.
func renameWarning(d docRef, imp SettingsImpact, confirmed bool) []string {
	if confirmed || d.doc != DocCluster || !slices.ContainsFunc(imp.Warnings, func(w apiv1.SettingsProblem) bool {
		return w.Field == "values."+apiv1.SettingDNSNameserverDomain
	}) {
		return nil
	}
	return []string{"a change that renames nameservers or takes their name away is refused (reason nameserver_renamed, details servers and " +
		"domains_without_nameservers) unless confirm_nameserver is true; preview again with confirm_nameserver after the user agrees"}
}

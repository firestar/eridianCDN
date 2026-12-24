package mcpguide

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// The guide's MCP module (card MCP8): eridian_help, eridian_config_check
// and the eridian://guide resources, served by both transports through
// internal/mcpmodules.

const guideInstructions = `eridian_help is the built-in guide: with no arguments it lists guide topics and tool groups; "query" searches topics, tools and configuration keys; "topic", "key" or "tool" open one entry. A tool page lists its arguments, required permissions, examples and whether this credential may use it now. For settings.*, transport.*, cloud_settings.* and agent_settings.* keys it also reports the controller's current value when the credential holds cluster.read (pass node_id or group_id for agent settings). eridian_config_check explains a eridian.json document key by key (defaults, effective values, problems) without reading any file. The same pages are browsable as resources under eridian://guide/ (start at eridian://guide/index).`

// Help tool names.
const (
	HelpToolName        = "eridian_help"
	ConfigCheckToolName = "eridian_config_check"
	// ToolsTopicID is the generated topic listing every tool by group.
	ToolsTopicID = "mcp-tools"
)

// ToolTopicID is the guide topic of a tool's page:
// eridian_fleet_list → tool-eridian-fleet-list.
func ToolTopicID(tool string) string { return "tool-" + strings.ReplaceAll(tool, "_", "-") }

// ToolExamples returns the documented examples of a tool and whether the
// tool is in the catalog.
func ToolExamples(tool string) ([]ToolExample, bool) {
	n, ok := toolCatalog[tool]
	return slices.Clone(n.examples), ok
}

// CatalogTools lists the tool names the catalog documents.
func CatalogTools() []string {
	out := make([]string, 0, len(toolCatalog))
	for k := range toolCatalog {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// HelpInput is eridian_help's input.
type HelpInput struct {
	Topic    string `json:"topic,omitempty" jsonschema:"guide topic ID (from the index or a search), a configuration key or a tool name"`
	Key      string `json:"key,omitempty" jsonschema:"configuration key, e.g. agent.transfer.concurrency, transport.concurrency, env.ERIDIAN_API_URL"`
	Tool     string `json:"tool,omitempty" jsonschema:"tool name: its arguments, permissions, examples and whether this credential may use it now"`
	Query    string `json:"query,omitempty" jsonschema:"keywords or a question; searches topics, tool pages and configuration keys"`
	Kind     string `json:"kind,omitempty" jsonschema:"search filter: topic (topics and tool pages) or config (configuration keys)"`
	Category string `json:"category,omitempty" jsonschema:"index and search filter"`
	Scope    string `json:"scope,omitempty" jsonschema:"search filter for configuration keys"`
	Limit    int    `json:"limit,omitempty" jsonschema:"search hits (1-50, default 10)"`
	NodeID   string `json:"node_id,omitempty" jsonschema:"with an agent_settings.* key: that server's effective value and its source (needs cluster.read)"`
	GroupID  string `json:"group_id,omitempty" jsonschema:"with an agent_settings.* key: that group's stored value (needs cluster.read)"`
}

// ToolHelp describes one tool for the caller.
type ToolHelp struct {
	Name        string        `json:"name"`
	Title       string        `json:"title,omitempty"`
	Group       string        `json:"group"`
	Permissions []string      `json:"permissions"`
	ReadOnly    bool          `json:"read_only"`
	Destructive bool          `json:"destructive"`
	Available   bool          `json:"available" jsonschema:"whether this credential may call the tool now"`
	Missing     []string      `json:"missing,omitempty"`
	Reason      string        `json:"reason,omitempty"`
	URI         string        `json:"uri"`
	Examples    []ToolExample `json:"examples"`
}

// ToolGroup summarizes one tool group for the caller.
type ToolGroup struct {
	Group     string   `json:"group"`
	Tools     int      `json:"tools"`
	Available int      `json:"available"`
	Names     []string `json:"names"`
}

// LiveValue is a controller-stored setting's current value.
type LiveValue struct {
	Available bool                   `json:"available" jsonschema:"false when the value could not be read; note says why"`
	Value     string                 `json:"value,omitempty" jsonschema:"empty: unset (the documented default or the server's configuration applies)"`
	Source    string                 `json:"source,omitempty" jsonschema:"cluster (saved), default (built-in, never saved), file (seeded from the configuration file), node, group, inherit (unset here) or default (agent configuration)"`
	Revision  uint64                 `json:"revision,omitempty"`
	NodeID    string                 `json:"node_id,omitempty"`
	GroupID   string                 `json:"group_id,omitempty" jsonschema:"the group asked for, or the server's defaults group"`
	State     string                 `json:"state,omitempty" jsonschema:"agent settings of one server: applied, pending, offline, failed or not_delivered"`
	Records   *int                   `json:"records,omitempty" jsonschema:"without node_id or group_id: groups and servers that set this knob"`
	Nodes     *apiv1.TransportCounts `json:"nodes,omitempty" jsonschema:"transport settings: approved nodes by apply state"`
	Note      string                 `json:"note,omitempty"`
}

// HelpOutput is eridian_help's result: Markdown for display plus the
// structured entry.
type HelpOutput struct {
	Kind        string      `json:"kind" jsonschema:"index, topic, config, tool or search"`
	Found       bool        `json:"found" jsonschema:"false when the topic, key or tool does not exist; suggestions lists close matches"`
	Markdown    string      `json:"markdown"`
	Topic       *Topic      `json:"topic,omitempty"`
	Key         *ConfigKey  `json:"key,omitempty"`
	Tool        *ToolHelp   `json:"tool,omitempty"`
	Live        *LiveValue  `json:"live,omitempty"`
	Search      *Results    `json:"search,omitempty"`
	Index       []TopicRef  `json:"index,omitempty"`
	Groups      []ToolGroup `json:"groups,omitempty"`
	Suggestions []Hit       `json:"suggestions,omitempty"`
}

// ConfigCheckInput is eridian_config_check's input.
type ConfigCheckInput struct {
	Document map[string]any `json:"document" jsonschema:"the configuration document (eridian.json) as a JSON object; referenced key, password and credential files are never read"`
	Roles    []string       `json:"roles,omitempty" jsonschema:"replace the document's roles, as --role does"`
	OnlySet  bool           `json:"only_set,omitempty" jsonschema:"list only keys the document sets"`
}

// module is the registered guide: the catalog plus the tool pages of the
// registry it was added to.
type module struct {
	reg   *mcpserver.Registry
	guide *Guide
	docs  map[string]mcpserver.ToolDoc
}

// Tools is the guide module. Register it after every feature module (as
// internal/mcpmodules does): it writes a page for each tool registered
// before it. It panics when the catalog is invalid (a programmer error,
// caught by the tests).
func Tools(r *mcpserver.Registry) {
	m := &module{reg: r}
	var names []string
	for _, d := range r.ToolDocs() {
		names = append(names, d.Name)
	}
	names = append(names, HelpToolName, ConfigCheckToolName)
	strProp := func(in *jsonschema.Schema, name string, max int, enum ...string) {
		p := in.Properties[name]
		p.MaxLength = &max
		for _, e := range enum {
			p.Enum = append(p.Enum, e)
		}
	}
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: HelpToolName, Title: "Eridian guide", Group: mcpserver.GroupGuide, ReadOnly: true, Anonymous: true,
		Description: "Explain Eridian: purpose, architecture, features, workflows, troubleshooting, every configuration key (values, defaults, units, precedence, scope, restart behavior) and every MCP tool (arguments, permissions, examples, availability for this credential). " +
			"No arguments: the index with tool groups. query: keyword search. topic, key or tool: one entry. " +
			"For settings.*, transport.*, cloud_settings.* and agent_settings.* keys the controller's current value is included when this credential holds cluster.read.",
		Schema: func(in *jsonschema.Schema) {
			strProp(in, "topic", 128)
			strProp(in, "key", 128)
			strProp(in, "tool", 64, names...)
			strProp(in, "query", maxQueryLen)
			strProp(in, "kind", 16, KindTopic, KindConfig)
			cats := []string{}
			for _, c := range Categories() {
				cats = append(cats, string(c))
			}
			strProp(in, "category", 32, cats...)
			scopes := []string{}
			for _, s := range Scopes() {
				scopes = append(scopes, string(s))
			}
			strProp(in, "scope", 32, scopes...)
			strProp(in, "node_id", 64)
			strProp(in, "group_id", 64)
			lo, hi := 1.0, float64(MaxSearchLimit)
			in.Properties["limit"].Minimum, in.Properties["limit"].Maximum = &lo, &hi
		},
	}, m.help)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: ConfigCheckToolName, Title: "Explain a configuration file", Group: mcpserver.GroupGuide, ReadOnly: true, Anonymous: true,
		Description: "Check a eridian.json document the user provides and explain it key by key: whether each key is set, its built-in default, the value the process would run with and where it comes from (file, default, derived, unset, disabled, inactive), plus the `eridian config validate` problems. " +
			"Runs entirely in this MCP server: nothing is stored, no file the document references is read, and values of key, password and credential settings are withheld.",
		Schema: func(in *jsonschema.Schema) {
			roles := in.Properties["roles"]
			if roles.Items != nil {
				roles.Items.Enum = []any{string(apiv1.RoleController), string(apiv1.RoleAgent), string(apiv1.RoleLookup), string(apiv1.RoleEdge)}
			}
			n := 4
			roles.MaxItems = &n
		},
	}, m.configCheck)

	docs := r.ToolDocs()
	m.docs = map[string]mcpserver.ToolDoc{}
	extra := []Topic{toolsTopic(docs)}
	for _, d := range docs {
		m.docs[d.Name] = d
		extra = append(extra, toolTopic(d))
	}
	g, err := New(extra)
	if err != nil {
		panic("mcpguide: " + err.Error())
	}
	m.guide = g
	for _, res := range g.Resources() {
		r.AddResource(mcpserver.ResourceSpec{Anonymous: true, Read: m.read,
			Resource: &mcp.Resource{URI: res.URI, Name: res.Name, Title: res.Title, Description: res.Description, MIMEType: res.MIMEType}})
	}
	for _, tpl := range g.ResourceTemplates() {
		r.AddResource(mcpserver.ResourceSpec{Anonymous: true, Read: m.read,
			Template: &mcp.ResourceTemplate{URITemplate: tpl.URITemplate, Name: tpl.Name, Title: tpl.Title, Description: tpl.Description, MIMEType: tpl.MIMEType}})
	}
	r.AddInstructions(guideInstructions)
}

func (m *module) read(_ context.Context, _ *mcpserver.Call, uri string) (*mcp.ReadResourceResult, error) {
	c, err := m.guide.ReadResource(uri)
	if err != nil {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: c.URI, MIMEType: c.MIMEType, Text: c.Text}}}, nil
}

func invalid(err error) error {
	return apiv1.NewError(apiv1.CodeInvalidArgument, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
}

func (m *module) help(ctx context.Context, c *mcpserver.Call, in HelpInput) (HelpOutput, error) {
	nodeID, groupID := strings.TrimSpace(in.NodeID), strings.TrimSpace(in.GroupID)
	tool := strings.TrimSpace(in.Tool)
	if tool == "" {
		if _, ok := m.docs[strings.TrimSpace(in.Topic)]; ok {
			tool = strings.TrimSpace(in.Topic)
		}
	}
	if tool != "" {
		return m.toolHelp(c, tool)
	}
	resp, err := m.guide.Help(HelpRequest{Topic: in.Topic, Key: in.Key, Query: in.Query, Kind: in.Kind, Category: in.Category, Scope: in.Scope, Limit: in.Limit})
	switch {
	case errors.Is(err, ErrInvalid):
		return HelpOutput{}, invalid(err)
	case errors.Is(err, ErrNotFound):
		return HelpOutput{Kind: resp.Kind, Markdown: resp.Markdown, Search: resp.Search, Suggestions: resp.Suggestions}, nil
	case err != nil:
		return HelpOutput{}, err
	}
	out := HelpOutput{Kind: resp.Kind, Found: true, Markdown: resp.Markdown, Topic: resp.Topic, Key: resp.Key, Search: resp.Search, Index: resp.Index}
	if (nodeID != "" || groupID != "") && (out.Key == nil || out.Key.Scope != ScopeGroupNode) {
		return HelpOutput{}, apiv1.NewError(apiv1.CodeInvalidArgument, "node_id and group_id apply only with an agent_settings.* key").WithField("node_id")
	}
	if nodeID != "" && groupID != "" {
		return HelpOutput{}, apiv1.NewError(apiv1.CodeInvalidArgument, "give node_id or group_id, not both").WithField("group_id")
	}
	switch out.Kind {
	case HelpIndex:
		out.Groups = m.groups(c)
		out.Markdown += renderGroups(out.Groups)
	case HelpConfig:
		if out.Key.Scope == ScopeCluster || out.Key.Scope == ScopeGroupNode {
			out.Live = m.live(ctx, c, *out.Key, nodeID, groupID)
			out.Markdown += renderLive(out.Live)
		}
	case HelpTopic:
		if out.Topic.ID == ToolsTopicID {
			out.Groups = m.groups(c)
		}
	}
	return out, nil
}

func (m *module) toolHelp(c *mcpserver.Call, name string) (HelpOutput, error) {
	d, ok := m.docs[name]
	if !ok {
		r, _ := m.guide.Search(name, SearchOptions{Kind: KindTopic, Limit: 5})
		return HelpOutput{Kind: "tool", Search: &r, Suggestions: r.Hits,
			Markdown: fmt.Sprintf("No tool %q. eridian_discover lists every tool.\n\n", name) + renderResults(r)}, nil
	}
	t, _ := m.guide.Topic(ToolTopicID(name))
	th := &ToolHelp{Name: d.Name, Title: d.Title, Group: d.Group, Permissions: d.Permissions, ReadOnly: d.ReadOnly,
		Destructive: d.Destructive, URI: TopicURI(t.ID), Examples: toolCatalog[name].examples}
	if th.Examples == nil {
		th.Examples = []ToolExample{}
	}
	for _, ti := range m.reg.Tools(c.Identity) {
		if ti.Name == name {
			th.Available, th.Missing, th.Reason = ti.Available, ti.Missing, ti.Reason
		}
	}
	md := m.guide.RenderTopic(t)
	if th.Available {
		md += "\n**For you now:** available.\n"
	} else {
		md += "\n**For you now:** not available — " + th.Reason + ".\n"
	}
	return HelpOutput{Kind: "tool", Found: true, Markdown: md, Topic: &t, Tool: th}, nil
}

// groups summarizes every registered tool by group for the caller.
func (m *module) groups(c *mcpserver.Call) []ToolGroup {
	var out []ToolGroup
	idx := map[string]int{}
	for _, t := range m.reg.Tools(c.Identity) {
		i, ok := idx[t.Group]
		if !ok {
			i = len(out)
			idx[t.Group] = i
			out = append(out, ToolGroup{Group: t.Group, Names: []string{}})
		}
		out[i].Tools++
		out[i].Names = append(out[i].Names, t.Name)
		if t.Available {
			out[i].Available++
		}
	}
	return out
}

func renderGroups(gs []ToolGroup) string {
	var b strings.Builder
	b.WriteString("\n## MCP tools\n\nAsk `eridian_help` with `tool` for a tool's arguments and examples; `eridian_discover` says why a tool is unavailable.\n\n")
	for _, g := range gs {
		fmt.Fprintf(&b, "- **%s** (%d of %d available): %s\n", g.Group, g.Available, g.Tools, strings.Join(g.Names, ", "))
	}
	return b.String()
}

// live reads a controller-stored setting's current value. Failures are
// reported in the value, never as a tool error: the documentation is
// still useful.
func (m *module) live(ctx context.Context, c *mcpserver.Call, k ConfigKey, nodeID, groupID string) *LiveValue {
	if !c.Has("cluster.read") {
		return &LiveValue{Note: "the current value needs cluster.read, which this credential does not hold; the documented default applies unless an operator changed it"}
	}
	fail := func(err error) *LiveValue {
		return &LiveValue{Note: "could not read the current value: " + apiv1.Envelope(err).Error.Message}
	}
	prefix, name, _ := strings.Cut(k.Key, ".")
	if k.Scope == ScopeCluster && prefix == "settings" {
		var st apiv1.Settings
		if err := mcpserver.Get(ctx, c.Controller, "/api/v1/settings/cluster", nil, &st); err != nil {
			return fail(err)
		}
		for _, v := range st.Effective {
			if v.Key == name {
				return &LiveValue{Available: true, Value: rawText(v.Value), Source: v.Source, Revision: st.Current.Revision}
			}
		}
		return &LiveValue{Note: "the controller's cluster settings do not list this key (an older controller?)"}
	}
	if k.Scope == ScopeCluster && prefix == "cloud_settings" {
		var cs apiv1.CloudSettings
		if err := mcpserver.Get(ctx, c.Controller, "/api/v1/cloud-settings", nil, &cs); err != nil {
			return fail(err)
		}
		lv := &LiveValue{Available: true, Value: fieldValue(cs, name), Source: "cluster", Revision: cs.Revision}
		if cs.Revision == 0 {
			lv.Source = "default"
		}
		return lv
	}
	if k.Scope == ScopeCluster {
		var t apiv1.Transport
		if err := mcpserver.Get(ctx, c.Controller, "/api/v1/transport", nil, &t); err != nil {
			return fail(err)
		}
		lv := &LiveValue{Available: true, Value: fieldValue(t.Current, name), Source: "cluster", Revision: t.Current.Revision, Nodes: &t.Counts}
		if t.Current.Revision == 0 {
			lv.Source = "default"
		}
		lv.Note = fmt.Sprintf("approved nodes: %d applied, %d pending, %d offline, %d failed", t.Counts.Applied, t.Counts.Pending, t.Counts.Offline, t.Counts.Failed)
		return lv
	}
	if prefix == "node_settings" {
		return m.liveNodeValue(ctx, c, k, name, nodeID, groupID, fail)
	}
	switch {
	case nodeID != "":
		var n apiv1.NodeAgentSettings
		if err := mcpserver.Get(ctx, c.Controller, "/api/v1/nodes/"+mcpserver.PathEscape(nodeID)+"/agent-settings", nil, &n); err != nil {
			return fail(err)
		}
		lv := &LiveValue{Available: true, NodeID: n.NodeID, GroupID: n.DefaultsGroup, State: string(n.State), Revision: n.Override.Revision}
		if name == "defaults_group_id" {
			lv.Value, lv.Source = n.DefaultsGroup, "derived"
			if n.Override.DefaultsGroupID != "" {
				lv.Source = "node"
			}
			return lv
		}
		lv.Value, lv.Source = fieldValue(n.Effective, name), fieldValue(n.Sources, name)
		if lv.Value == "" {
			lv.Note = "unset for this server and its defaults group: the server's configuration file applies (" + k.DefaultNote + ")"
		}
		return lv
	case groupID != "":
		var g apiv1.GroupAgentSettings
		if err := mcpserver.Get(ctx, c.Controller, "/api/v1/groups/"+mcpserver.PathEscape(groupID)+"/agent-settings", nil, &g); err != nil {
			return fail(err)
		}
		lv := &LiveValue{Available: true, GroupID: g.GroupID, Value: fieldValue(g.Settings, name), Source: "group", Revision: g.Settings.Revision,
			Note: fmt.Sprintf("%d members, %d take their defaults from this group, %d of those override a knob", g.Members, g.Inheriting, g.Overrides)}
		if lv.Value == "" {
			lv.Source = "inherit"
		}
		return lv
	}
	var l apiv1.AgentSettingsList
	if err := mcpserver.Get(ctx, c.Controller, "/api/v1/agent-settings", nil, &l); err != nil {
		return fail(err)
	}
	n := 0
	for _, rec := range append(slices.Clone(l.Groups), l.Nodes...) {
		if fieldValue(rec.Settings, name) != "" {
			n++
		}
	}
	return &LiveValue{Available: true, Records: &n,
		Note: fmt.Sprintf("%d group or server records set this knob; pass node_id for one server's effective value or group_id for a group's", n)}
}

// liveNodeValue reads a node settings catalog key (node_settings.<key>,
// such as the nameserver keys) from a server's resolved values, a group's
// record or every record.
func (m *module) liveNodeValue(ctx context.Context, c *mcpserver.Call, k ConfigKey, key, nodeID, groupID string, fail func(error) *LiveValue) *LiveValue {
	switch {
	case nodeID != "":
		var n apiv1.NodeAgentSettings
		if err := mcpserver.Get(ctx, c.Controller, "/api/v1/nodes/"+mcpserver.PathEscape(nodeID)+"/agent-settings", nil, &n); err != nil {
			return fail(err)
		}
		lv := &LiveValue{Available: true, NodeID: n.NodeID, GroupID: n.DefaultsGroup, State: string(n.State), Revision: n.Override.Revision,
			Value: rawText(n.Values[key]), Source: string(n.ValueSources[key])}
		if lv.Value == "" {
			lv.Value, lv.Source = rawText(json.RawMessage(k.Default)), "default"
		}
		return lv
	case groupID != "":
		var g apiv1.GroupAgentSettings
		if err := mcpserver.Get(ctx, c.Controller, "/api/v1/groups/"+mcpserver.PathEscape(groupID)+"/agent-settings", nil, &g); err != nil {
			return fail(err)
		}
		lv := &LiveValue{Available: true, GroupID: g.GroupID, Value: rawText(g.Settings.Values[key]), Source: "group", Revision: g.Settings.Revision}
		if lv.Value == "" {
			lv.Source = "inherit"
		}
		return lv
	}
	var l apiv1.AgentSettingsList
	if err := mcpserver.Get(ctx, c.Controller, "/api/v1/agent-settings", nil, &l); err != nil {
		return fail(err)
	}
	n := 0
	for _, rec := range append(slices.Clone(l.Groups), l.Nodes...) {
		if _, ok := rec.Settings.Values[key]; ok {
			n++
		}
	}
	return &LiveValue{Available: true, Records: &n,
		Note: fmt.Sprintf("%d group or server records set this key; pass node_id for one server's effective value or group_id for a group's", n)}
}

// fieldValue is the JSON field name of v as text ("" when absent, null or
// an empty string).
func fieldValue(v any, name string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil || m[name] == nil {
		return ""
	}
	return fmt.Sprint(m[name])
}

// rawText is a JSON value as text: a string unquoted, null or nothing as
// "", anything else as compact JSON.
func rawText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s // also null
	}
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return ""
	}
	return b.String()
}

func renderLive(lv *LiveValue) string {
	var b strings.Builder
	b.WriteString("\n## Current value\n\n")
	switch {
	case !lv.Available:
		b.WriteString(lv.Note + ".\n")
		return b.String()
	case lv.Records != nil:
	case lv.Value == "":
		fmt.Fprintf(&b, "- Value: unset (source %s)\n", lv.Source)
	default:
		fmt.Fprintf(&b, "- Value: `%s` (source %s", lv.Value, lv.Source)
		if lv.Revision > 0 {
			fmt.Fprintf(&b, ", revision %d", lv.Revision)
		}
		b.WriteString(")\n")
	}
	if lv.NodeID != "" {
		fmt.Fprintf(&b, "- Server: %s (apply state %s, defaults group %s)\n", lv.NodeID, lv.State, orNone(lv.GroupID))
	}
	if lv.Note != "" {
		b.WriteString("- " + lv.Note + "\n")
	}
	return b.String()
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func (m *module) configCheck(_ context.Context, _ *mcpserver.Call, in ConfigCheckInput) (*EffectiveReport, error) {
	if in.Document == nil {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "document is required").WithField("document")
	}
	raw, err := json.Marshal(in.Document)
	if err != nil {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "document is not JSON").WithField("document")
	}
	var roles []apiv1.Role
	for _, r := range in.Roles {
		roles = append(roles, apiv1.Role(r))
	}
	rep, err := m.guide.Effective(raw, roles)
	if err != nil {
		return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "the document does not decode as a configuration: %v", err).WithField("document")
	}
	if in.OnlySet {
		kept := rep.Values[:0]
		for _, v := range rep.Values {
			if v.Set {
				kept = append(kept, v)
			}
		}
		rep.Values = kept
	}
	return rep, nil
}

// --- generated tool pages ---

type propSchema struct {
	Type        any                    `json:"type"`
	Description string                 `json:"description"`
	Enum        []any                  `json:"enum"`
	Minimum     *float64               `json:"minimum"`
	Maximum     *float64               `json:"maximum"`
	MaxLength   *int                   `json:"maxLength"`
	MaxItems    *int                   `json:"maxItems"`
	Items       *propSchema            `json:"items"`
	Properties  map[string]*propSchema `json:"properties"`
	Required    []string               `json:"required"`
}

func (p *propSchema) typeText() string {
	var ts []string
	switch t := p.Type.(type) {
	case string:
		ts = []string{t}
	case []any:
		for _, x := range t {
			if s, _ := x.(string); s != "null" {
				ts = append(ts, s)
			}
		}
	}
	s := strings.Join(ts, "|")
	if s == "array" && p.Items != nil {
		s = "array of " + p.Items.typeText()
	}
	if s == "" {
		s = "any"
	}
	return s
}

func (p *propSchema) constraints() string {
	var c []string
	if len(p.Enum) > 0 {
		var e []string
		for _, v := range p.Enum {
			if v == nil {
				continue // null clears the field
			}
			e = append(e, fmt.Sprintf("`%v`", v))
		}
		c = append(c, "one of "+strings.Join(e, ", "))
	}
	if p.Items != nil && len(p.Items.Enum) > 0 {
		var e []string
		for _, v := range p.Items.Enum {
			e = append(e, fmt.Sprintf("`%v`", v))
		}
		c = append(c, "items one of "+strings.Join(e, ", "))
	}
	if p.Minimum != nil && p.Maximum != nil {
		c = append(c, fmt.Sprintf("%g-%g", *p.Minimum, *p.Maximum))
	} else if p.Minimum != nil {
		c = append(c, fmt.Sprintf("≥ %g", *p.Minimum))
	}
	if p.MaxLength != nil {
		c = append(c, fmt.Sprintf("at most %d characters", *p.MaxLength))
	}
	if p.MaxItems != nil {
		c = append(c, fmt.Sprintf("at most %d items", *p.MaxItems))
	}
	return strings.Join(c, "; ")
}

func cell(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "|", "\\|"), "\n", " ") }

func toolTopic(d mcpserver.ToolDoc) Topic {
	var in propSchema
	_ = json.Unmarshal(d.InputSchema, &in)
	n := toolCatalog[d.Name]
	var b strings.Builder
	b.WriteString(d.Description + "\n\n")
	perms := "none"
	if len(d.Permissions) > 0 {
		perms = "`" + strings.Join(d.Permissions, "`, `") + "`"
	}
	effect := "changes data"
	switch {
	case d.ReadOnly:
		effect = "read-only"
	case d.Destructive:
		effect = "may delete or interrupt; preview first and apply only after the user approved"
	case d.Idempotent:
		effect = "changes data; safe to retry"
	}
	fmt.Fprintf(&b, "- **Group:** %s\n- **Permissions:** %s\n- **Effect:** %s\n", d.Group, perms, effect)
	if d.Anonymous {
		b.WriteString("- **Credential:** works without a valid credential\n")
	}
	b.WriteString("\n## Arguments\n\n")
	if len(in.Properties) == 0 {
		b.WriteString("None.\n")
	} else {
		names := make([]string, 0, len(in.Properties))
		for k := range in.Properties {
			names = append(names, k)
		}
		sort.SliceStable(names, func(i, j int) bool {
			ri, rj := slices.Contains(in.Required, names[i]), slices.Contains(in.Required, names[j])
			if ri != rj {
				return ri
			}
			return names[i] < names[j]
		})
		b.WriteString("| Name | Type | Required | Description |\n| --- | --- | --- | --- |\n")
		for _, k := range names {
			p := in.Properties[k]
			req := ""
			if slices.Contains(in.Required, k) {
				req = "yes"
			}
			desc := p.Description
			if c := p.constraints(); c != "" {
				if desc != "" {
					desc += " "
				}
				desc += "(" + c + ")"
			}
			fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", k, p.typeText(), req, cell(desc))
			// The fields of an object argument.
			sub := make([]string, 0, len(p.Properties))
			for s := range p.Properties {
				sub = append(sub, s)
			}
			sort.Strings(sub)
			for _, s := range sub {
				q := p.Properties[s]
				desc := q.Description
				if c := q.constraints(); c != "" {
					desc = strings.TrimSpace(desc + " (" + c + ")")
				}
				fmt.Fprintf(&b, "| `%s.%s` | %s | %s | %s |\n", k, s, q.typeText(), map[bool]string{true: "yes"}[slices.Contains(p.Required, s)], cell(desc))
			}
		}
	}
	if len(n.examples) > 0 {
		b.WriteString("\n## Examples\n\nIDs are placeholders; take real ones from the list tools.\n")
		for _, e := range n.examples {
			args, _ := json.Marshal(e.Arguments)
			fmt.Fprintf(&b, "\n%s:\n\n```json\n%s\n```\n", e.Title, args)
		}
	}
	title := d.Name
	if d.Title != "" {
		title += " — " + d.Title
	}
	kw := []string{d.Name, d.Group, "tool", "mcp"}
	kw = append(kw, strings.Split(strings.TrimPrefix(d.Name, mcpserver.ToolPrefix), "_")...)
	kw = append(kw, d.Permissions...)
	return Topic{ID: ToolTopicID(d.Name), Title: title, Category: CategoryFeature, Summary: firstSentence(d.Description),
		Keywords: kw, Related: append([]string{ToolsTopicID}, n.related...), Sources: []string{"docs/mcp-guide.md"}, Body: b.String()}
}

func toolsTopic(docs []mcpserver.ToolDoc) Topic {
	var b strings.Builder
	b.WriteString("Every MCP tool both transports serve (`eridian mcp stdio` and the controller's `/mcp`), by group. " +
		"A tool is listed to a client only while its credential or OAuth grant holds every permission it needs; `eridian_discover` lists hidden tools and why. " +
		"Writes preview their impact first and apply only with the confirmation the preview returned.\n")
	group := ""
	for _, d := range docs {
		if d.Group != group {
			group = d.Group
			fmt.Fprintf(&b, "\n## %s\n\n", group)
		}
		perms := "no permission"
		if len(d.Permissions) > 0 {
			perms = strings.Join(d.Permissions, ", ")
		}
		mode := "changes data"
		if d.ReadOnly {
			mode = "read-only"
		}
		fmt.Fprintf(&b, "- `%s` — %s (%s; %s)\n", d.Name, firstSentence(d.Description), perms, mode)
	}
	return Topic{ID: ToolsTopicID, Title: "MCP tools by group", Category: CategoryFeature,
		Summary:  "Every MCP tool with its group, required permissions and whether it changes anything.",
		Keywords: []string{"mcp", "tools", "discover", "capabilities", "what can you do", "permissions", "agent", "ai"},
		Related:  []string{"mcp-stdio-setup", "mcp-remote-setup"}, Sources: []string{"docs/mcp-guide.md", "internal/mcpmodules/modules.go"}, Body: b.String()}
}

func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i > 0 {
		return s[:i+1]
	}
	return s
}

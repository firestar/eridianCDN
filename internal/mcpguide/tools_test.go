package mcpguide_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpguide"
	"eridian/internal/mcpmodules"
	"eridian/internal/mcpserver"
)

// fakeController answers fixed controller routes and records the paths
// asked for.
type fakeController struct {
	mu     sync.Mutex
	routes map[string]any
	calls  []string
}

func (f *fakeController) Call(_ context.Context, r mcpserver.Request, out any) error {
	f.mu.Lock()
	f.calls = append(f.calls, r.Path)
	v, ok := f.routes[r.Path]
	f.mu.Unlock()
	if !ok {
		return apiv1.NewError(apiv1.CodeNotFound, "no such route in the fixture")
	}
	if err, isErr := v.(error); isErr {
		return err
	}
	b, _ := json.Marshal(v)
	return json.Unmarshal(b, out)
}

func (f *fakeController) Endpoint() mcpserver.Endpoint {
	return mcpserver.Endpoint{URL: "https://eridian.example.net", TLS: true, Transport: "https"}
}

func (f *fakeController) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func identity(perms ...string) *apiv1.CredentialIdentity {
	now := time.Now().UTC()
	return &apiv1.CredentialIdentity{Schema: apiv1.SchemaCredentialIdentity, ServerTime: now,
		Credential: apiv1.APICredential{Schema: apiv1.SchemaAPICredential, ID: "apic_test", UserID: "usr_test", Name: "guide test",
			Permissions: perms, EffectivePermissions: perms, State: apiv1.APICredentialActive, CreatedAt: now, ExpiresAt: now.Add(48 * time.Hour)},
		User: apiv1.User{Schema: apiv1.SchemaUser, ID: "usr_test", Email: "owner@example.com", Role: apiv1.UserOwner, Status: apiv1.UserActive}}
}

// connect serves mcpmodules.All() to an SDK client as the given identity
// (nil: no credential).
func connect(t *testing.T, ctl *fakeController, id *apiv1.CredentialIdentity) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	reg := mcpserver.NewRegistry(mcpmodules.All()...)
	opts := mcpserver.SessionOptions{Controller: ctl}
	if id == nil {
		opts.SetupError = apiv1.NewError(apiv1.CodeUnauthenticated, "no API credential is configured")
	} else {
		opts.Identity = func(context.Context) (*apiv1.CredentialIdentity, error) { return id, nil }
	}
	srv, _ := reg.NewServer(ctx, opts)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "guide-test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// call runs a tool and decodes its structured result into out; it returns
// the error envelope of a failed call.
func call(t *testing.T, cs *mcp.ClientSession, name string, args any, out any) *mcpserver.ErrorInfo {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		var er mcpserver.ErrorResult
		_ = json.Unmarshal([]byte(text), &er)
		return &er.Error
	}
	if err := json.Unmarshal([]byte(text), out); err != nil {
		t.Fatalf("%s: %v in %s", name, err, text)
	}
	return nil
}

func help(t *testing.T, cs *mcp.ClientSession, args map[string]any) mcpguide.HelpOutput {
	t.Helper()
	var out mcpguide.HelpOutput
	if e := call(t, cs, mcpguide.HelpToolName, args, &out); e != nil {
		t.Fatalf("help %v: %+v", args, e)
	}
	return out
}

func group(gs []mcpguide.ToolGroup, name string) mcpguide.ToolGroup {
	for _, g := range gs {
		if g.Group == name {
			return g
		}
	}
	return mcpguide.ToolGroup{}
}

func TestHelpIndexAndToolPages(t *testing.T) {
	ctl := &fakeController{}
	anon := connect(t, ctl, nil)
	idx := help(t, anon, map[string]any{})
	if idx.Kind != mcpguide.HelpIndex || !idx.Found || len(idx.Index) == 0 || !strings.Contains(idx.Markdown, "## MCP tools") {
		t.Fatalf("index: %+v", idx.Kind)
	}
	if g := group(idx.Groups, mcpserver.GroupGuide); g.Tools != 2 || g.Available != 2 {
		t.Errorf("guide group without a credential: %+v", g)
	}
	if g := group(idx.Groups, mcpserver.GroupFleet); g.Tools != 72 || g.Available != 0 {
		t.Errorf("fleet group without a credential: %+v", g)
	}
	if g := group(idx.Groups, mcpserver.GroupDelivery); g.Tools != 56 { // 45 delivery + 11 DNS (internal/mcpdns)
		t.Errorf("delivery group: %+v", g)
	}

	reader := connect(t, ctl, identity("cluster.read"))
	idx = help(t, reader, map[string]any{})
	if g := group(idx.Groups, mcpserver.GroupFleet); g.Available == 0 || g.Available == g.Tools {
		t.Errorf("fleet group with cluster.read only: %+v", g)
	}

	page := help(t, reader, map[string]any{"tool": "eridian_fleet_action"})
	tl := page.Tool
	if page.Kind != "tool" || !page.Found || tl == nil || tl.Available || len(tl.Missing) != 1 || tl.Missing[0] != "cluster.edit" ||
		tl.URI != mcpguide.TopicURI("tool-eridian-fleet-action") || len(tl.Examples) == 0 || !tl.Destructive {
		t.Fatalf("fleet_action page: %+v", tl)
	}
	for _, want := range []string{"## Arguments", "| `action` | string | yes |", "`approve`", "## Examples", "not available — this credential lacks cluster.edit"} {
		if !strings.Contains(page.Markdown, want) {
			t.Errorf("fleet_action markdown lacks %q:\n%s", want, page.Markdown)
		}
	}
	if p := help(t, reader, map[string]any{"tool": "eridian_fleet_list"}); !p.Tool.Available || !strings.Contains(p.Markdown, "**For you now:** available.") {
		t.Errorf("fleet_list for a reader: %+v", p.Tool)
	}
	// A tool name given as topic opens the tool page too.
	if p := help(t, anon, map[string]any{"topic": "eridian_help"}); p.Kind != "tool" || !p.Tool.Available || p.Tool.Group != mcpserver.GroupGuide {
		t.Errorf("topic=eridian_help: %+v", p.Tool)
	}
	if p := help(t, anon, map[string]any{"topic": mcpguide.ToolsTopicID}); !p.Found || !strings.Contains(p.Markdown, "`eridian_delivery_purge`") || len(p.Groups) == 0 {
		t.Errorf("mcp-tools topic: %+v", p.Kind)
	}

	s := help(t, anon, map[string]any{"query": "purge edge cache", "kind": "topic"})
	found := false
	for _, h := range s.Search.Hits {
		found = found || h.ID == "tool-eridian-delivery-purge"
	}
	if s.Kind != mcpguide.HelpSearch || !found {
		t.Errorf("search did not find the purge tool page: %+v", s.Search)
	}
	if s := help(t, anon, map[string]any{"query": "claude desktop credential file"}); len(s.Search.Hits) == 0 || s.Search.Hits[0].ID != "mcp-stdio-setup" {
		t.Errorf("setup search: %+v", s.Search.Hits)
	}
	if s := help(t, anon, map[string]any{"query": "oauth consent remote", "kind": "topic", "limit": 3}); len(s.Search.Hits) == 0 || s.Search.Hits[0].ID != "mcp-remote-setup" {
		t.Errorf("remote setup search: %+v", s.Search.Hits)
	}

	nf := help(t, anon, map[string]any{"topic": "certificate"})
	if nf.Found || len(nf.Suggestions) == 0 || nf.Suggestions[0].ID != "certificates" {
		t.Errorf("not found: %+v", nf)
	}
	if k := help(t, anon, map[string]any{"key": "env.ERIDIAN_API_CREDENTIAL_FILE"}); !k.Found || k.Key == nil || !k.Key.SecretRef || k.Live != nil {
		t.Errorf("credential file key: %+v", k.Key)
	}

	for _, bad := range []map[string]any{
		{"tool": "eridian_nope"}, {"category": "misc"}, {"query": "x", "scope": "galaxy"}, {"limit": 51, "query": "x"},
		{"key": "agent.scan_interval", "node_id": "node_x"}, {"query": "x", "group_id": "grp_x"}, {"unknown": true},
	} {
		if e := call(t, anon, mcpguide.HelpToolName, bad, &mcpguide.HelpOutput{}); e == nil || e.Code != apiv1.CodeInvalidArgument {
			t.Errorf("%v: %+v", bad, e)
		}
	}
	if len(ctl.asked()) != 0 {
		t.Errorf("guide without live keys called the controller: %v", ctl.asked())
	}
}

func intp(n int) *int { return &n }

func TestHelpLiveSettings(t *testing.T) {
	cur := apiv1.DefaultTransportSettings()
	cur.Revision, cur.Concurrency = 3, 8
	ctl := &fakeController{routes: map[string]any{
		"/api/v1/transport": apiv1.Transport{Schema: apiv1.SchemaTransport, Current: cur, Defaults: apiv1.DefaultTransportSettings(),
			Counts: apiv1.TransportCounts{Applied: 2, Pending: 1}},
		"/api/v1/nodes/node_a/agent-settings": apiv1.NodeAgentSettings{Schema: apiv1.SchemaNodeAgentSettings, NodeID: "node_a",
			Override: apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Revision: 2}, DefaultsGroup: "grp_core",
			Effective: apiv1.AgentEffective{ScanIntervalMinutes: 30},
			Sources:   apiv1.AgentSources{TransferCapMiB: apiv1.AgentSourceDefault, ReportIntervalSeconds: apiv1.AgentSourceDefault, ScanIntervalMinutes: apiv1.AgentSourceGroup},
			State:     apiv1.AgentApplied},
		"/api/v1/groups/grp_core/agent-settings": apiv1.GroupAgentSettings{Schema: apiv1.SchemaGroupAgentSettings, GroupID: "grp_core", Name: "core",
			Settings: apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Revision: 5, ScanIntervalMinutes: intp(30)}, Members: 4, Inheriting: 3},
		"/api/v1/agent-settings": apiv1.AgentSettingsList{Schema: apiv1.SchemaAgentSettingsList,
			Groups: []apiv1.AgentSettingsRecord{{ID: "grp_core", Settings: apiv1.AgentSettings{ScanIntervalMinutes: intp(30)}}},
			Nodes:  []apiv1.AgentSettingsRecord{{ID: "node_a", Settings: apiv1.AgentSettings{TransferCapMiB: intp(50)}}, {ID: "node_b", Settings: apiv1.AgentSettings{ScanIntervalMinutes: intp(5)}}}},
		"/api/v1/nodes/node_gone/agent-settings": apiv1.NewError(apiv1.CodeNotFound, "node not found"),
	}}

	// Without cluster.read nothing is fetched.
	viewer := connect(t, ctl, identity("service.read"))
	out := help(t, viewer, map[string]any{"key": "transport.concurrency"})
	if out.Live == nil || out.Live.Available || !strings.Contains(out.Live.Note, "cluster.read") || len(ctl.asked()) != 0 {
		t.Fatalf("viewer live: %+v calls %v", out.Live, ctl.asked())
	}

	cs := connect(t, ctl, identity("cluster.read"))
	out = help(t, cs, map[string]any{"key": "transport.concurrency"})
	if lv := out.Live; lv == nil || !lv.Available || lv.Value != "8" || lv.Source != "cluster" || lv.Revision != 3 || lv.Nodes == nil || lv.Nodes.Applied != 2 ||
		!strings.Contains(out.Markdown, "## Current value") || !strings.Contains(out.Markdown, "`8` (source cluster, revision 3)") {
		t.Errorf("transport live: %+v\n%s", out.Live, out.Markdown)
	}
	out = help(t, cs, map[string]any{"key": "agent_settings.scan_interval_minutes", "node_id": "node_a"})
	if lv := out.Live; lv == nil || lv.Value != "30" || lv.Source != "group" || lv.GroupID != "grp_core" || lv.State != "applied" {
		t.Errorf("node live: %+v", out.Live)
	}
	out = help(t, cs, map[string]any{"key": "agent_settings.transfer_cap_mib_per_second", "node_id": "node_a"})
	if lv := out.Live; lv == nil || lv.Value != "" || lv.Source != "default" || !strings.Contains(lv.Note, "configuration file applies") {
		t.Errorf("node unset live: %+v", out.Live)
	}
	out = help(t, cs, map[string]any{"key": "agent_settings.defaults_group_id", "node_id": "node_a"})
	if lv := out.Live; lv == nil || lv.Value != "grp_core" || lv.Source != "derived" {
		t.Errorf("defaults group live: %+v", out.Live)
	}
	out = help(t, cs, map[string]any{"key": "agent_settings.scan_interval_minutes", "group_id": "grp_core"})
	if lv := out.Live; lv == nil || lv.Value != "30" || lv.Source != "group" || lv.Revision != 5 || !strings.Contains(lv.Note, "4 members") {
		t.Errorf("group live: %+v", out.Live)
	}
	out = help(t, cs, map[string]any{"key": "agent_settings.scan_interval_minutes"})
	if lv := out.Live; lv == nil || lv.Records == nil || *lv.Records != 2 {
		t.Errorf("list live: %+v", out.Live)
	}
	out = help(t, cs, map[string]any{"key": "agent_settings.scan_interval_minutes", "node_id": "node_gone"})
	if lv := out.Live; lv == nil || lv.Available || !strings.Contains(lv.Note, "node not found") || !out.Found {
		t.Errorf("failed live: %+v", out.Live)
	}
	// File keys are never fetched.
	before := len(ctl.asked())
	if out := help(t, cs, map[string]any{"key": "agent.transfer.concurrency"}); out.Live != nil || len(ctl.asked()) != before {
		t.Errorf("file key fetched: %+v", out.Live)
	}
	for _, p := range ctl.asked() {
		if !strings.HasPrefix(p, "/api/v1/") {
			t.Errorf("unexpected path %s", p)
		}
	}
	if e := call(t, cs, mcpguide.HelpToolName, map[string]any{"key": "agent_settings.scan_interval_minutes", "node_id": "node_a", "group_id": "grp_core"}, &mcpguide.HelpOutput{}); e == nil || e.Code != apiv1.CodeInvalidArgument {
		t.Errorf("node and group: %+v", e)
	}
}

func TestConfigCheck(t *testing.T) {
	cs := connect(t, &fakeController{}, nil)
	doc := map[string]any{"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": "/var/lib/eridian",
		"controller": map[string]any{"listen": "127.0.0.1:7400", "public_url": "https://eridian.example.net",
			"smtp": map[string]any{"host": "smtp.example.com", "from": "Eridian <alerts@example.com>", "username": "alerts", "password_file": "/etc/eridian/secret-smtp-password"}}}
	var rep mcpguide.EffectiveReport
	if e := call(t, cs, mcpguide.ConfigCheckToolName, map[string]any{"document": doc, "only_set": true}, &rep); e != nil {
		t.Fatalf("config check: %+v", e)
	}
	vals := map[string]mcpguide.EffectiveValue{}
	for _, v := range rep.Values {
		if !v.Set {
			t.Errorf("only_set returned unset %s", v.Key)
		}
		vals[v.Key] = v
	}
	if v := vals["controller.smtp.password_file"]; v.Configured != mcpguide.Withheld || strings.Contains(v.Effective, "secret-smtp") {
		t.Errorf("password file not withheld: %+v", v)
	}
	if v := vals["controller.listen"]; v.Source != mcpguide.SourceFile {
		t.Errorf("listen: %+v", v)
	}
	if _, ok := vals["shutdown_timeout"]; ok {
		t.Error("unset key listed with only_set")
	}
	var all mcpguide.EffectiveReport
	call(t, cs, mcpguide.ConfigCheckToolName, map[string]any{"document": doc, "roles": []string{"agent"}}, &all)
	if len(all.Values) <= len(rep.Values) || len(all.Roles) != 1 || all.Roles[0] != apiv1.RoleAgent || all.Valid {
		t.Errorf("role override: roles %v valid %v values %d", all.Roles, all.Valid, len(all.Values))
	}
	for _, bad := range []map[string]any{
		{}, {"document": map[string]any{"schema": "eridian.config/v1", "bogus": 1}}, {"document": doc, "roles": []string{"admin"}}, {"document": "x"},
	} {
		if e := call(t, cs, mcpguide.ConfigCheckToolName, bad, &mcpguide.EffectiveReport{}); e == nil || e.Code != apiv1.CodeInvalidArgument {
			t.Errorf("%v: %+v", bad, e)
		}
	}
}

func TestGuideResources(t *testing.T) {
	cs := connect(t, &fakeController{}, nil)
	ctx := context.Background()
	uris := map[string]bool{}
	for r, err := range cs.Resources(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		uris[r.URI] = true
		if r.MIMEType != mcpguide.MIMEMarkdown {
			t.Errorf("%s: mime %s", r.URI, r.MIMEType)
		}
	}
	g := mcpguide.Default()
	if want := 2 + len(g.Topics("")) + len(g.ConfigKeys("")) + 1 + 133; len(uris) != want {
		t.Errorf("%d resources, want %d (index, config index, static topics, keys, tools topic, tool pages)", len(uris), want)
	}
	for _, u := range []string{mcpguide.IndexURI, mcpguide.ConfigIndexURI, mcpguide.TopicURI("mcp-stdio-setup"), mcpguide.TopicURI("mcp-remote-setup"),
		mcpguide.TopicURI(mcpguide.ToolsTopicID), mcpguide.TopicURI(mcpguide.ToolTopicID("eridian_zone_test")), mcpguide.ConfigURI("env.ERIDIAN_API_URL")} {
		if !uris[u] {
			t.Errorf("resource %s not listed", u)
		}
	}
	var tpls []string
	for tp, err := range cs.ResourceTemplates(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		tpls = append(tpls, tp.URITemplate)
	}
	if len(tpls) != 2 {
		t.Errorf("templates %v", tpls)
	}
	res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpguide.TopicURI(mcpguide.ToolTopicID("eridian_delivery_purge"))})
	if err != nil || len(res.Contents) != 1 || !strings.Contains(res.Contents[0].Text, "# eridian_delivery_purge") || !strings.Contains(res.Contents[0].Text, "`service_id`") {
		t.Fatalf("read tool page: %v %+v", err, res)
	}
	res, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpguide.ConfigURI("agent.transfer.concurrency")})
	if err != nil || !strings.Contains(res.Contents[0].Text, "agent.transfer.concurrency") {
		t.Fatalf("read key: %v", err)
	}
	if _, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpguide.TopicURI("no-such-topic")}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not found") {
		t.Errorf("unknown topic read: %v", err)
	}
	init := cs.InitializeResult()
	if !strings.Contains(init.Instructions, "eridian_help") || init.Capabilities.Resources == nil {
		t.Errorf("instructions/capabilities: %+v", init.Capabilities)
	}
}

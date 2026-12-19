package mcpguide_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpguide"
)

func TestCatalogShape(t *testing.T) {
	g := mcpguide.Default()
	cats := map[mcpguide.Category]int{}
	for _, tp := range g.Topics("") {
		cats[tp.Category]++
	}
	for _, c := range mcpguide.Categories() {
		if cats[c] == 0 {
			t.Errorf("no %s topics", c)
		}
	}
	if n := len(g.ConfigKeys("")); n < 100 {
		t.Errorf("only %d configuration keys", n)
	}
	for _, s := range mcpguide.Scopes() {
		if len(g.ConfigKeys(s)) == 0 {
			t.Errorf("no keys in scope %s", s)
		}
	}
	// Every role-specific file key under a role section names that role.
	for _, k := range g.ConfigKeys(mcpguide.ScopeFile) {
		for _, sec := range []apiv1.Role{apiv1.RoleController, apiv1.RoleAgent, apiv1.RoleLookup, apiv1.RoleEdge} {
			if k.Key == string(sec) || strings.HasPrefix(k.Key, string(sec)+".") {
				if len(k.Roles) != 1 || k.Roles[0] != sec {
					t.Errorf("%s: roles %v, want [%s]", k.Key, k.Roles, sec)
				}
			}
		}
	}
}

func TestSecretKeysMarked(t *testing.T) {
	g := mcpguide.Default()
	secretName := regexp.MustCompile(`(key_file|password_file|passphrase_file|credentials\[\]\.file|TOKEN|PASSPHRASE)$`)
	for _, k := range g.ConfigKeys("") {
		if secretName.MatchString(k.Key) && !k.SecretRef {
			t.Errorf("%s looks secret but is not marked SecretRef", k.Key)
		}
	}
	// No secret material in the catalog text.
	leak := regexp.MustCompile(`-----BEGIN|AKIA[0-9A-Z]{16}|secret_access_key"\s*:\s*"[^"]`)
	for _, tp := range g.Topics("") {
		if leak.MatchString(tp.Body) {
			t.Errorf("topic %s contains secret-looking material", tp.ID)
		}
	}
	for _, k := range g.ConfigKeys("") {
		b, _ := json.Marshal(k)
		if leak.Match(b) {
			t.Errorf("key %s contains secret-looking material", k.Key)
		}
	}
}

func TestTopicLookup(t *testing.T) {
	g := mcpguide.Default()
	tp, ok := g.Topic(" Certificates ")
	if !ok || tp.ID != "certificates" || !strings.Contains(tp.Body, "HTTP-01") {
		t.Fatalf("Topic(certificates) = %+v, %v", tp.ID, ok)
	}
	tp.Keywords[0] = "mutated"
	again, _ := g.Topic("certificates")
	if again.Keywords[0] == "mutated" {
		t.Error("Topic returns shared slices")
	}
	if _, ok := g.Topic("nope"); ok {
		t.Error("unknown topic found")
	}
	k, ok := g.ConfigKey("agent.roots[3].path")
	if !ok || k.Key != "agent.roots[].path" {
		t.Errorf("index normalization: %q %v", k.Key, ok)
	}
	if _, ok := g.ConfigKey("env.ERIDIAN_CONFIG"); !ok {
		t.Error("env key not found")
	}
	if _, ok := g.ConfigKey("flag.--role"); !ok {
		t.Error("flag key not found")
	}
}

func TestNewValidatesExtraTopics(t *testing.T) {
	good := mcpguide.Topic{ID: "tool-eridian-help", Title: "eridian_help tool", Category: mcpguide.CategoryFeature,
		Summary: "Ask the guide.", Body: "Use zebraquux to search.", Related: []string{"overview", "controller.listen"}}
	g, err := mcpguide.New([]mcpguide.Topic{good})
	if err != nil {
		t.Fatal(err)
	}
	r, err := g.Search("zebraquux", mcpguide.SearchOptions{})
	if err != nil || len(r.Hits) != 1 || r.Hits[0].ID != good.ID {
		t.Fatalf("extra topic not searchable: %+v %v", r, err)
	}
	if _, ok := mcpguide.Default().Topic(good.ID); ok {
		t.Error("New changed the default guide")
	}
	for name, bad := range map[string]mcpguide.Topic{
		"duplicate":  {ID: "overview", Title: "x", Category: mcpguide.CategoryFeature, Summary: "x", Body: "x"},
		"bad id":     {ID: "Bad ID", Title: "x", Category: mcpguide.CategoryFeature, Summary: "x", Body: "x"},
		"category":   {ID: "x-y", Title: "x", Category: "misc", Summary: "x", Body: "x"},
		"empty body": {ID: "x-y", Title: "x", Category: mcpguide.CategoryFeature, Summary: "x"},
		"related":    {ID: "x-y", Title: "x", Category: mcpguide.CategoryFeature, Summary: "x", Body: "x", Related: []string{"missing-topic"}},
		"key clash":  {ID: "schema", Title: "x", Category: mcpguide.CategoryFeature, Summary: "x", Body: "x"},
	} {
		if _, err := mcpguide.New([]mcpguide.Topic{bad}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func topIDs(r mcpguide.Results, n int) []string {
	var out []string
	for i, h := range r.Hits {
		if i == n {
			break
		}
		out = append(out, h.ID)
	}
	return out
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestSearch(t *testing.T) {
	g := mcpguide.Default()
	for _, c := range []struct {
		q    string
		opt  mcpguide.SearchOptions
		want string
		top  int
	}{
		{"agent.transfer.concurrency", mcpguide.SearchOptions{}, "agent.transfer.concurrency", 1},
		{"ERIDIAN_ENROLL_TOKEN", mcpguide.SearchOptions{}, "env.ERIDIAN_ENROLL_TOKEN", 1},
		{"--role", mcpguide.SearchOptions{}, "flag.--role", 1},
		{"acme port 80", mcpguide.SearchOptions{}, "certificates", 3},
		{"lookup returns 503", mcpguide.SearchOptions{}, "troubleshoot-routing", 3},
		{"disk full replication", mcpguide.SearchOptions{}, "troubleshoot-replication", 3},
		{"heartbeat interval", mcpguide.SearchOptions{Kind: mcpguide.KindConfig}, "agent_settings.report_interval_seconds", 3},
		{"cert", mcpguide.SearchOptions{Kind: mcpguide.KindTopic}, "certificates", 3},         // prefix
		{"shares", mcpguide.SearchOptions{Kind: mcpguide.KindTopic}, "shares-replication", 3}, // plural
		{"install", mcpguide.SearchOptions{Category: mcpguide.CategoryWorkflow}, "workflow-first-install", 1},
		{"concurrency", mcpguide.SearchOptions{Scope: mcpguide.ScopeCluster}, "transport.concurrency", 1},
		{"how do I back up the controller", mcpguide.SearchOptions{}, "workflow-backup-upgrade", 3},
	} {
		r, err := g.Search(c.q, c.opt)
		if err != nil {
			t.Fatalf("%q: %v", c.q, err)
		}
		if ids := topIDs(r, c.top); !contains(ids, c.want) {
			t.Errorf("Search(%q, %+v) top %d = %v (partial=%v), want %s", c.q, c.opt, c.top, ids, r.Partial, c.want)
		}
		for _, h := range r.Hits {
			if c.opt.Kind != "" && h.Kind != c.opt.Kind {
				t.Errorf("%q: kind filter leaked %s %s", c.q, h.Kind, h.ID)
			}
			if h.URI == "" {
				t.Errorf("%q: hit %s without URI", c.q, h.ID)
			}
		}
	}

	// Both the file key and the per-server knob match "scan interval".
	r, _ := g.Search("scan interval", mcpguide.SearchOptions{Kind: mcpguide.KindConfig, Limit: 5})
	ids := topIDs(r, 5)
	if !contains(ids, "agent.scan_interval") || !contains(ids, "agent_settings.scan_interval_minutes") {
		t.Errorf("scan interval: %v", ids)
	}

	// Nothing matches: no hits, no error.
	r, err := g.Search("xylophone", mcpguide.SearchOptions{})
	if err != nil || len(r.Hits) != 0 || r.Total != 0 {
		t.Errorf("nonsense query: %+v %v", r, err)
	}
	// Partial: one known and one unknown word.
	r, _ = g.Search("certificates xylophone", mcpguide.SearchOptions{})
	if !r.Partial || len(r.Hits) == 0 {
		t.Errorf("partial query: %+v", r)
	}
	// Limits.
	r, _ = g.Search("controller", mcpguide.SearchOptions{Limit: 3})
	if len(r.Hits) != 3 || r.Total <= 3 {
		t.Errorf("limit 3: %d hits of %d", len(r.Hits), r.Total)
	}
	r, _ = g.Search("controller", mcpguide.SearchOptions{Limit: 1000})
	if len(r.Hits) > mcpguide.MaxSearchLimit {
		t.Errorf("limit not capped: %d", len(r.Hits))
	}
	// Empty query.
	if r, err := g.Search("  ", mcpguide.SearchOptions{}); err != nil || len(r.Hits) != 0 {
		t.Errorf("empty query: %+v %v", r, err)
	}
	// Invalid options.
	for _, opt := range []mcpguide.SearchOptions{{Kind: "tool"}, {Category: "misc"}, {Scope: "global"}} {
		if _, err := g.Search("x", opt); !errors.Is(err, mcpguide.ErrInvalid) {
			t.Errorf("%+v: err %v", opt, err)
		}
	}
	if _, err := g.Search(strings.Repeat("a", 300), mcpguide.SearchOptions{}); !errors.Is(err, mcpguide.ErrInvalid) {
		t.Errorf("long query: %v", err)
	}
	// Snippets come from the matching line.
	r, _ = g.Search("ReadWritePaths", mcpguide.SearchOptions{Kind: mcpguide.KindTopic})
	if len(r.Hits) == 0 || !strings.Contains(strings.ToLower(r.Hits[0].Snippet), "readwritepaths") {
		t.Errorf("snippet: %+v", r.Hits)
	}
}

func TestHelp(t *testing.T) {
	g := mcpguide.Default()
	idx, err := g.Help(mcpguide.HelpRequest{})
	if err != nil || idx.Kind != mcpguide.HelpIndex || len(idx.Index) != len(g.Topics("")) || !strings.Contains(idx.Markdown, "## Troubleshooting") {
		t.Fatalf("index: %v %+v", err, idx.Kind)
	}
	ts, _ := g.Help(mcpguide.HelpRequest{Category: "troubleshooting"})
	for _, r := range ts.Index {
		if r.Category != mcpguide.CategoryTroubleshooting {
			t.Errorf("category filter leaked %s", r.ID)
		}
	}
	tp, err := g.Help(mcpguide.HelpRequest{Topic: "zones-routing"})
	if err != nil || tp.Kind != mcpguide.HelpTopic || tp.Topic == nil || !strings.HasPrefix(tp.Markdown, "# Zones") || !strings.Contains(tp.Markdown, "Verified against:") {
		t.Errorf("topic: %v %+v", err, tp.Kind)
	}
	// A key passed as topic resolves to the key.
	kk, err := g.Help(mcpguide.HelpRequest{Topic: "edge.cache_max_bytes"})
	if err != nil || kk.Kind != mcpguide.HelpConfig || !strings.Contains(kk.Markdown, "`10737418240`") || !strings.Contains(kk.Markdown, "**Unit:** bytes") {
		t.Errorf("key via topic: %v\n%s", err, kk.Markdown)
	}
	sec, _ := g.Help(mcpguide.HelpRequest{Key: "controller.smtp.password_file"})
	if !strings.Contains(sec.Markdown, "**Secret:**") || !strings.Contains(sec.Markdown, "file read on each use") {
		t.Errorf("secret key render:\n%s", sec.Markdown)
	}
	ov, _ := g.Help(mcpguide.HelpRequest{Key: "agent.scan_interval"})
	if !strings.Contains(ov.Markdown, "**Overridden by:** `agent_settings.scan_interval_minutes`") || !strings.Contains(ov.Markdown, "after a service restart") {
		t.Errorf("override render:\n%s", ov.Markdown)
	}
	s, err := g.Help(mcpguide.HelpRequest{Query: "proxy cache", Limit: 2})
	if err != nil || s.Kind != mcpguide.HelpSearch || s.Search == nil || len(s.Search.Hits) > 2 {
		t.Errorf("search: %v %+v", err, s)
	}
	nf, err := g.Help(mcpguide.HelpRequest{Topic: "certificate"})
	if !errors.Is(err, mcpguide.ErrNotFound) || len(nf.Suggestions) == 0 || nf.Suggestions[0].ID != "certificates" {
		t.Errorf("not found: %v %+v", err, nf.Suggestions)
	}
	if _, err := g.Help(mcpguide.HelpRequest{Key: "edge.nope"}); !errors.Is(err, mcpguide.ErrNotFound) {
		t.Errorf("unknown key: %v", err)
	}
	if _, err := g.Help(mcpguide.HelpRequest{Category: "misc"}); !errors.Is(err, mcpguide.ErrInvalid) {
		t.Errorf("bad category: %v", err)
	}
	if _, err := g.Help(mcpguide.HelpRequest{Query: "x", Scope: "galaxy"}); !errors.Is(err, mcpguide.ErrInvalid) {
		t.Errorf("bad scope: %v", err)
	}
	// Structured output marshals for MCP tool results.
	if _, err := json.Marshal(kk); err != nil {
		t.Error(err)
	}
}

func TestResources(t *testing.T) {
	g := mcpguide.Default()
	res := g.Resources()
	if want := 2 + len(g.Topics("")) + len(g.ConfigKeys("")); len(res) != want {
		t.Fatalf("%d resources, want %d", len(res), want)
	}
	seen := map[string]bool{}
	for _, r := range res {
		if seen[r.URI] {
			t.Errorf("duplicate URI %s", r.URI)
		}
		seen[r.URI] = true
		c, err := g.ReadResource(r.URI)
		if err != nil || c.Text == "" || c.MIMEType != mcpguide.MIMEMarkdown || r.MIMEType != mcpguide.MIMEMarkdown {
			t.Errorf("read %s: %v", r.URI, err)
		}
	}
	for _, key := range []string{"agent.roots[].path", "flag.--role", "env.ERIDIAN_CONFIG"} {
		c, err := g.ReadResource(mcpguide.ConfigURI(key))
		if err != nil || !strings.Contains(c.Text, "`"+key+"`") {
			t.Errorf("%s round trip: %v", key, err)
		}
	}
	idx, _ := g.ReadResource(mcpguide.ConfigIndexURI)
	if !strings.Contains(idx.Text, "`transport.concurrency`") || !strings.Contains(idx.Text, "## command-line flag") {
		t.Error("config index incomplete")
	}
	for _, bad := range []string{"eridian://guide/topics/nope", "eridian://guide/config/%zz", "https://example.com/", "eridian://guide/other"} {
		if _, err := g.ReadResource(bad); !errors.Is(err, mcpguide.ErrNotFound) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	if tpl := g.ResourceTemplates(); len(tpl) != 2 || !strings.HasPrefix(tpl[0].URITemplate, mcpguide.URIPrefix) {
		t.Errorf("templates: %+v", tpl)
	}
}

func readExample(t *testing.T, name string) []byte {
	b, err := os.ReadFile(filepath.Join(repoRoot, "docs/examples/sfo", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func values(rep *mcpguide.EffectiveReport) map[string]mcpguide.EffectiveValue {
	out := map[string]mcpguide.EffectiveValue{}
	for _, v := range rep.Values {
		out[v.Key] = v
	}
	return out
}

func TestEffectiveSFONode(t *testing.T) {
	g := mcpguide.Default()
	rep, err := g.Effective(readExample(t, "sfo-node.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Valid || len(rep.Problems) > 0 {
		t.Fatalf("example invalid: %+v", rep.Problems)
	}
	v := values(rep)
	for key, want := range map[string][3]string{ // source, effective, default
		"edge.public_https_port":         {mcpguide.SourceFile, "443", ""},
		"edge.capacity_bytes_per_second": {mcpguide.SourceFile, "125000000", "125000000"},
		"edge.cache_max_bytes":           {mcpguide.SourceDefault, "10737418240", "10737418240"},
		"agent.scan_interval":            {mcpguide.SourceDefault, "10m", "10m"},
		"agent.transfer.concurrency":     {mcpguide.SourceDefault, "4", "4"},
		"shutdown_timeout":               {mcpguide.SourceFile, `"30s"`, "30s"},
		"agent.advertise":                {mcpguide.SourceFile, `"sfo1.cdn.example.net:7401"`, ""},
		"controller.listen":              {mcpguide.SourceInactive, "", ""},
		"accept_enrollment.listen":       {mcpguide.SourceDisabled, "", ""},
		"lookup.tls_listen":              {mcpguide.SourceUnset, "", ""},
	} {
		got := v[key]
		if got.Source != want[0] || got.Effective != want[1] || got.Default != want[2] {
			t.Errorf("%s = %+v, want source %s effective %s default %s", key, got, want[0], want[1], want[2])
		}
	}
	if o := v["agent.scan_interval"]; !contains(o.OverriddenBy, "agent_settings.scan_interval_minutes") || o.Note == "" {
		t.Errorf("override not reported: %+v", o)
	}
	for _, x := range rep.Values {
		if strings.Contains(x.Key, "[]") {
			t.Errorf("list element key %s in report", x.Key)
		}
	}
	if len(rep.Notes) == 0 {
		t.Error("no notes")
	}
}

func TestEffectiveDerivedZeroAndRoles(t *testing.T) {
	g := mcpguide.Default()
	raw := []byte(`{"schema":"eridian.config/v1","roles":["controller","agent","edge"],"data_dir":"/var/lib/eridian",
		"controller":{"listen":"127.0.0.1:7400","node_listen":":7404",
		  "smtp":{"host":"smtp.example.com","from":"a@example.com","security":"tls","username":"u","password_file":"/etc/eridian/smtp-secret.pass"}},
		"agent":{"listen":"10.0.0.5:7401","transfer":{"concurrency":0}},
		"edge":{"listen":":7403","tls_listen":":7443","certificates":[{"cert_file":"/etc/c.pem","key_file":"/etc/eridian/edge-secret.key"}]}}`)
	rep, err := g.Effective(raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := values(rep)
	if p := v["controller.smtp.port"]; p.Source != mcpguide.SourceDerived || p.Effective != "465" {
		t.Errorf("smtp port: %+v", p)
	}
	if p := v["edge.public_https_port"]; p.Source != mcpguide.SourceDerived || p.Effective != "7443" {
		t.Errorf("public https port: %+v", p)
	}
	if p := v["agent.advertise"]; p.Source != mcpguide.SourceDerived || p.Effective != "10.0.0.5:7401" {
		t.Errorf("advertise: %+v", p)
	}
	if p := v["agent.transfer.concurrency"]; p.Source != mcpguide.SourceDefault || p.Effective != "4" || !p.Set || p.Note == "" {
		t.Errorf("zero means default: %+v", p)
	}
	if p := v["controller.smtp.password_file"]; p.Configured != mcpguide.Withheld || p.Effective != mcpguide.Withheld {
		t.Errorf("secret not withheld: %+v", p)
	}
	if p := v["edge.certificates"]; p.Configured != "1 item(s)" {
		t.Errorf("list summary: %+v", p)
	}
	if p := v["controller_url"]; p.Source != mcpguide.SourceDerived {
		t.Errorf("in-process controller url: %+v", p)
	}
	b, _ := json.Marshal(rep)
	for _, secret := range []string{"smtp-secret.pass", "edge-secret.key"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("report leaks %s", secret)
		}
	}

	// --role replaces the roles; controller keys become inactive.
	rep, err = g.Effective(raw, []apiv1.Role{apiv1.RoleAgent})
	if err != nil {
		t.Fatal(err)
	}
	v = values(rep)
	if r := v["roles"]; r.Source != mcpguide.SourceFlag || r.Effective != `["agent"]` {
		t.Errorf("roles override: %+v", r)
	}
	if c := v["controller.listen"]; c.Source != mcpguide.SourceInactive || c.Configured != `"127.0.0.1:7400"` {
		t.Errorf("inactive controller key: %+v", c)
	}
	if rep.Valid {
		t.Error("agent-only config without controller_url reported valid")
	}
}

func TestEffectiveErrors(t *testing.T) {
	g := mcpguide.Default()
	if _, err := g.Effective([]byte(`{"schema":"eridian.config/v1","bogus":1}`), nil); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Errorf("unknown field: %v", err)
	}
	if _, err := g.Effective([]byte(`{`), nil); err == nil {
		t.Error("syntax error accepted")
	}
	rep, err := g.Effective([]byte(`{"schema":"eridian.config/v1","roles":["edge"],"data_dir":"rel"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Valid || len(rep.Problems) == 0 {
		t.Errorf("problems not reported: %+v", rep)
	}
	if d := values(rep)["data_dir"]; d.Source != mcpguide.SourceFile {
		t.Errorf("data_dir: %+v", d)
	}
}

func TestEffectiveProblemsWithholdSecretPaths(t *testing.T) {
	g := mcpguide.Default()
	raw := []byte(`{"schema":"eridian.config/v1","roles":["edge"],"data_dir":"/var/lib/eridian",
		"edge":{"certificates":[{"cert_file":"/etc/c.pem","key_file":"rel/topsecret-key.pem"}]}}`)
	rep, err := g.Effective(raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range rep.Problems {
		if strings.Contains(p.Message, "topsecret") {
			t.Errorf("secret path echoed: %+v", p)
		}
		if strings.HasSuffix(p.Field, ".key_file") && strings.Contains(p.Message, mcpguide.Withheld) {
			found = true
		}
	}
	if !found {
		t.Errorf("key_file problem not reported as withheld: %+v", rep.Problems)
	}
}

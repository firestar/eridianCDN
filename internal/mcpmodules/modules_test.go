package mcpmodules_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpguide"
	"eridian/internal/mcpmodules"
	"eridian/internal/mcpserver"
)

// TestToolCoverage: every tool both transports serve is documented by the
// guide with examples that pass its input schema, the catalog names no
// tool that is not served, and permissions match what each tool does.
func TestToolCoverage(t *testing.T) {
	reg := mcpserver.NewRegistry(mcpmodules.All()...)
	docs := reg.ToolDocs()
	if len(docs) != 133 {
		t.Errorf("%d tools served, want 133 (3 core, 72 fleet, 45 delivery, 11 dns, 2 guide); update docs/mcp-guide.md when this changes", len(docs))
	}
	served := map[string]bool{}
	groups := map[string]bool{}
	for _, d := range docs {
		served[d.Name] = true
		groups[d.Group] = true
		exs, ok := mcpguide.ToolExamples(d.Name)
		if !ok || len(exs) == 0 {
			t.Errorf("%s: no guide entry with examples in internal/mcpguide/examples.go", d.Name)
		}
		for _, e := range exs {
			b, _ := json.Marshal(e.Arguments)
			if err := reg.ValidateArguments(d.Name, b); err != nil {
				t.Errorf("%s example %q: %v", d.Name, e.Title, err)
			}
		}
		var writes, reads int
		for _, p := range d.Permissions {
			if !slices.Contains(mcpserver.KnownPermissions, p) {
				t.Errorf("%s: unknown permission %s", d.Name, p)
			}
			if strings.HasSuffix(p, ".read") {
				reads++
			} else {
				writes++
			}
		}
		switch {
		case d.Anonymous && len(d.Permissions) > 0:
			t.Errorf("%s: anonymous tool requires %v", d.Name, d.Permissions)
		case !d.Anonymous && len(d.Permissions) == 0:
			t.Errorf("%s: needs at least one permission", d.Name)
		case d.ReadOnly && writes > 0:
			t.Errorf("%s: read-only tool requires a write permission %v", d.Name, d.Permissions)
		case !d.ReadOnly && writes == 0:
			t.Errorf("%s: changes data but requires only %v", d.Name, d.Permissions)
		}
		if d.Anonymous && d.Group != mcpserver.GroupCore && d.Group != mcpserver.GroupGuide {
			t.Errorf("%s: only core and guide tools may run without a credential", d.Name)
		}
	}
	for _, name := range mcpguide.CatalogTools() {
		if !served[name] {
			t.Errorf("examples.go documents %s, which no module serves", name)
		}
	}
	for g := range groups {
		if !slices.Contains([]string{mcpserver.GroupCore, mcpserver.GroupGuide, mcpserver.GroupFleet, mcpserver.GroupDelivery}, g) {
			t.Errorf("group %s is not in eridian_discover's group enum", g)
		}
	}
	if err := reg.ValidateArguments("eridian_fleet_list", json.RawMessage(`{"bogus":1}`)); err == nil {
		t.Error("ValidateArguments accepted an unknown argument")
	}
	if err := reg.ValidateArguments("eridian_nope", json.RawMessage(`{}`)); err == nil {
		t.Error("ValidateArguments accepted an unknown tool")
	}
}

// TestEveryToolHasAGuidePage reads each tool's guide page and the guide
// pages of every configuration key as MCP resources, without a credential.
func TestEveryToolHasAGuidePage(t *testing.T) {
	ctx := context.Background()
	reg := mcpserver.NewRegistry(mcpmodules.All()...)
	srv, _ := reg.NewServer(ctx, mcpserver.SessionOptions{Controller: nil,
		SetupError: apiv1.NewError(apiv1.CodeUnauthenticated, "no API credential is configured")})
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "coverage", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	read := func(uri string) string {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil || len(res.Contents) != 1 {
			t.Errorf("%s: %v", uri, err)
			return ""
		}
		return res.Contents[0].Text
	}
	for _, d := range reg.ToolDocs() {
		page := read(mcpguide.TopicURI(mcpguide.ToolTopicID(d.Name)))
		if !strings.HasPrefix(page, "# "+d.Name) || !strings.Contains(page, "## Arguments") || !strings.Contains(page, "## Examples") {
			t.Errorf("%s: incomplete page", d.Name)
		}
	}
	tools := read(mcpguide.TopicURI(mcpguide.ToolsTopicID))
	for _, d := range reg.ToolDocs() {
		if !strings.Contains(tools, "`"+d.Name+"`") {
			t.Errorf("mcp-tools topic lacks %s", d.Name)
		}
	}
	for _, k := range mcpguide.Default().ConfigKeys("") {
		if text := read(mcpguide.ConfigURI(k.Key)); !strings.Contains(text, k.Key) {
			t.Errorf("config resource %s does not name its key", k.Key)
		}
	}
}

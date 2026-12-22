package mcpmodules_test

import (
	"regexp"
	"strings"
	"testing"

	"eridian/internal/mcpguide"
	"eridian/internal/mcpmodules"
	"eridian/internal/mcpserver"
)

// TestEveryToolNamedInATopic: agents find tools through the hand-written
// guide topics, so each registered tool is named in at least one, and the
// topics name no tool that is not served. It lives here because mcpguide
// cannot import the registry of every module. The generated tool pages
// and the mcp-tools list do not count.
func TestEveryToolNamedInATopic(t *testing.T) {
	name := regexp.MustCompile(`\beridian_[a-z]+(?:_[a-z]+)*\b`)
	named := map[string]string{}
	for _, tp := range mcpguide.Default().Topics("") {
		body := strings.ReplaceAll(tp.Body, "__Host-eridian_session", "") // the console's cookie
		for _, n := range name.FindAllString(body, -1) {
			named[n] = tp.ID
		}
	}
	served := map[string]bool{}
	for _, d := range mcpserver.NewRegistry(mcpmodules.All()...).ToolDocs() {
		served[d.Name] = true
		if named[d.Name] == "" {
			t.Errorf("%s is named in no topic: add it to the one in internal/mcpguide/topics where an agent would look for it, with when to use it", d.Name)
		}
	}
	for n, topic := range named {
		if !served[n] {
			t.Errorf("topic %s names %s, which is not a tool", topic, n)
		}
	}
}

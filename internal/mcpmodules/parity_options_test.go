package mcpmodules_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// Option parity (card D4 gaps): some routes change what they do through a
// query switch or take an enumerated value whose set grows (a provider
// kind). Route parity only sees METHOD + path, so these tables pin the
// tool input that carries each switch and value: a route option or kind
// the tool cannot express fails here.

// routeOptions: "METHOD route ?query" -> the tool input carrying it (the
// route must map to that tool in mcpRoutes).
var routeOptions = map[string]struct{ tool, prop, value string }{
	"POST /api/v1/zones/{id}/dns/sync ?remove_previous=true": {"eridian_zone_dns_change", "action", "remove_previous"},
}

// enumOf returns the enum of input property path (dotted, below
// "properties") of a tool's input schema.
func enumOf(t *testing.T, schema json.RawMessage, path string) []string {
	t.Helper()
	var node map[string]any
	if err := json.Unmarshal(schema, &node); err != nil {
		t.Fatal(err)
	}
	for _, p := range strings.Split(path, ".") {
		props, _ := node["properties"].(map[string]any)
		next, _ := props[p].(map[string]any)
		if next == nil {
			return nil
		}
		node = next
	}
	var out []string
	vals, _ := node["enum"].([]any)
	for _, v := range vals {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestRouteOptionParity(t *testing.T) {
	tools := servedTools()
	for opt, w := range routeOptions {
		route, _, _ := strings.Cut(opt, " ?")
		if mcpRoutes[route] != w.tool {
			t.Errorf("%s: route maps to %q in mcpRoutes, want %s", opt, mcpRoutes[route], w.tool)
			continue
		}
		d, ok := tools[w.tool]
		if !ok {
			t.Errorf("%s: %s not served", opt, w.tool)
			continue
		}
		if got := enumOf(t, d.InputSchema, w.prop); !slices.Contains(got, w.value) {
			t.Errorf("%s: %s %s offers %v, want %q", opt, w.tool, w.prop, got, w.value)
		}
	}
	// Every DNS provider kind the controller offers (eridian included:
	// no auth_ref, contract v48 section 11) can be created over MCP.
	d := tools["eridian_dns_provider_change"]
	got := enumOf(t, d.InputSchema, "fields.kind")
	for _, k := range apiv1.DNSKinds().Kinds {
		if !slices.Contains(got, string(k.Kind)) {
			t.Errorf("eridian_dns_provider_change fields.kind %v lacks %s", got, k.Kind)
		}
	}
	if !slices.Contains(got, string(apiv1.DNSEridian)) {
		t.Errorf("eridian_dns_provider_change fields.kind %v lacks eridian", got)
	}
}

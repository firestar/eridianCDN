package mcpmodules_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
	"eridian/internal/mcpguide"
	"eridian/internal/mcpmodules"
	"eridian/internal/mcpserver"
)

// Settings parity (card ST4): the contract ST2/ST3 and later settings
// work register against. It fails when
//   - a settings API route registered anywhere under internal/ has no
//     entry in settingsRoutes, or its entry names a tool no transport
//     serves (or is stale: the route is gone);
//   - a settings catalog key (cluster or node) has no document the
//     eridian_settings_* tools edit;
//   - a configuration-file key is file-only: not seeded into a settings
//     key, not managed by an API with an MCP tool and not a bootstrap
//     key.

// consoleOnly marks routes deliberately left to the browser (none today:
// since card "ST4 gap: MCP create/rotate" secret-writing routes accept an
// API credential granted credentials.secret_write instead of a fresh
// password, and eridian_credential_change takes secret input).
const consoleOnly = "console:"

// settingsRoutes maps every settings route literal (as written in the
// route registration, method included; base paths built by concatenation
// are listed as their literal) to the MCP tool covering it.
var settingsRoutes = map[string]string{
	// cluster runtime settings (internal/clustersettings)
	"GET /api/v1/settings/catalog":                  "eridian_settings_get",
	"GET /api/v1/settings/cluster":                  "eridian_settings_get",
	"POST /api/v1/settings/cluster/validate":        "eridian_settings_validate",
	"PUT /api/v1/settings/cluster":                  "eridian_settings_set",
	"POST /api/v1/settings/cluster/rollback":        "eridian_settings_rollback",
	"GET /api/v1/settings/file-credentials":         "eridian_credentials",
	"POST /api/v1/settings/file-credentials/import": "eridian_credential_change", // import_file
	// controller listen addresses (internal/listenctl, card ST5)
	"GET /api/v1/settings/listen":                 "eridian_listen",
	"POST /api/v1/settings/listen/validate":       "eridian_listen_change", // preview
	"POST /api/v1/settings/listen":                "eridian_listen_change",
	"POST /api/v1/settings/listen/confirm":        "eridian_listen_change",
	"POST /api/v1/settings/listen/revert":         "eridian_listen_change",
	"POST /api/v1/settings/listen/close-previous": "eridian_listen_change", // ST5 follow-up
	// node reachability (internal/reach, card PD1)
	"GET /api/v1/reach":                     "eridian_reach",
	"GET /api/v1/nodes/{id}/reach":          "eridian_reach",
	"GET /api/v1/groups/{id}/reach":         "eridian_reach",
	"/api/v1/nodes/{id}/reach":              "eridian_reach_change", // PUT, DELETE
	"/api/v1/groups/{id}/reach":             "eridian_reach_change", // PUT, DELETE
	"GET /api/v1/reach/enrollments":         "eridian_reach_enrollments",
	"GET /api/v1/reach/enrollments/{id}":    "eridian_reach_enrollments",
	"POST /api/v1/reach/enrollments":        "eridian_reach_enrollment_change",
	"DELETE /api/v1/reach/enrollments/{id}": "eridian_reach_enrollment_change",
	// node settings (internal/agentsettings, cards 42b + ST3)
	"GET /api/v1/agent-settings":          "eridian_settings_get",
	"/api/v1/groups/{id}/agent-settings":  "eridian_settings_set", // GET, POST .../validate, PUT
	"/api/v1/nodes/{id}/agent-settings":   "eridian_settings_set", // GET, POST .../validate, PUT
	"GET /api/v1/settings/node":           "eridian_settings_get",
	"POST /api/v1/settings/node/validate": "eridian_settings_validate",
	"PUT /api/v1/settings/node":           "eridian_settings_set",
	// node settings versions (card "ST4 gap: settings rollback")
	"GET /api/v1/settings/node/history":                "eridian_settings_history",
	"POST /api/v1/settings/node/rollback":              "eridian_settings_rollback",
	"GET /api/v1/groups/{id}/agent-settings/history":   "eridian_settings_history",
	"POST /api/v1/groups/{id}/agent-settings/rollback": "eridian_settings_rollback",
	"GET /api/v1/nodes/{id}/agent-settings/history":    "eridian_settings_history",
	"POST /api/v1/nodes/{id}/agent-settings/rollback":  "eridian_settings_rollback",
	// transport (internal/transport, card 36)
	"GET /api/v1/transport":           "eridian_settings_get",
	"POST /api/v1/transport/validate": "eridian_settings_validate",
	"PUT /api/v1/transport":           "eridian_settings_set",
	"POST /api/v1/transport/rollback": "eridian_settings_rollback",
	// ops settings (internal/ops, card 37)
	"GET /api/v1/ops/settings":           "eridian_settings_get",
	"PUT /api/v1/ops/settings":           "eridian_settings_set",
	"GET /api/v1/ops/settings/history":   "eridian_settings_history",
	"POST /api/v1/ops/settings/rollback": "eridian_settings_rollback",
	// link policies (internal/linkpolicy, card 42c)
	"GET /api/v1/link-policies":         "eridian_link_policies",
	"GET /api/v1/link-policies/{id}":    "eridian_link_policies",
	"POST /api/v1/link-policies":        "eridian_link_policy_change",
	"PUT /api/v1/link-policies/{id}":    "eridian_link_policy_change",
	"DELETE /api/v1/link-policies/{id}": "eridian_link_policy_change",
	// certificates (internal/certs, card 27)
	"GET /api/v1/certificates":                "eridian_certificates",
	"GET /api/v1/certificates/acme":           "eridian_certificates",
	"GET /api/v1/certificates/{id}":           "eridian_certificates",
	"POST /api/v1/certificates":               "eridian_certificate_change",
	"PUT /api/v1/certificates/{id}":           "eridian_certificate_change",
	"DELETE /api/v1/certificates/{id}":        "eridian_certificate_change",
	"POST /api/v1/certificates/{id}/renew":    "eridian_certificate_change",
	"POST /api/v1/certificates/{id}/rollback": "eridian_certificate_change",
	// ACME challenge readiness and DNS-01 providers (card PD5)
	"GET /api/v1/certificates/readiness":   "eridian_certificate_readiness",
	"POST /api/v1/certificates/readiness":  "eridian_certificate_readiness",
	"GET /api/v1/dns-provider-kinds":       "eridian_dns_providers",
	"GET /api/v1/dns-providers":            "eridian_dns_providers",
	"GET /api/v1/dns-providers/{id}":       "eridian_dns_providers",
	"POST /api/v1/dns-providers":           "eridian_dns_provider_change",
	"PUT /api/v1/dns-providers/{id}":       "eridian_dns_provider_change",
	"DELETE /api/v1/dns-providers/{id}":    "eridian_dns_provider_change",
	"POST /api/v1/dns-providers/{id}/test": "eridian_dns_provider_change",
	// remote enrollment (internal/enroll/remote, card 22)
	"GET /api/v1/remote-targets":            "eridian_remote_enrollments",
	"POST /api/v1/remote-enrollments":       "eridian_remote_enrollment_change",
	"GET /api/v1/remote-enrollments":        "eridian_remote_enrollments",
	"GET /api/v1/remote-enrollments/{id}":   "eridian_remote_enrollments",
	"POST /api/v1/remote-enrollments/{id}/": "eridian_remote_enrollment_change", // cancel, retry
	// stored credentials (internal/secrets, v25)
	"GET /api/v1/credential-kinds":           "eridian_credentials",
	"GET /api/v1/credentials":                "eridian_credentials",
	"GET /api/v1/credentials/{id}":           "eridian_credentials",
	"POST /api/v1/credentials/test":          "eridian_credential_change", // test (secret_data)
	"POST /api/v1/credentials":               "eridian_credential_change", // create (secret_data)
	"POST /api/v1/credentials/{id}/rotate":   "eridian_credential_change", // rotate (secret_data)
	"DELETE /api/v1/credentials/{id}":        "eridian_credential_change",
	"GET /api/v1/credentials/{id}/options":   "eridian_cloud_account_options",
	"PATCH /api/v1/credentials/{id}/options": "eridian_cloud_account_options",
	// stored origin credentials (internal/origincreds, card ST3)
	"GET /api/v1/origin-credentials":         "eridian_credentials",
	"GET /api/v1/origin-credentials/stored":  "eridian_credentials",
	"POST /api/v1/origin-credentials/import": "eridian_credential_change", // import_origin
	// cloud settings (internal/cloud, cards 30 + CS6)
	"GET /api/v1/cloud-settings":               "eridian_cloud_settings",
	"PUT /api/v1/cloud-settings":               "eridian_cloud_settings",
	"PUT /api/v1/cloud-accounts/{id}/settings": "eridian_cloud_account_settings",
}

// settingsPrefixes are the API paths that hold settings; every route
// under them must be in settingsRoutes.
var settingsPrefixes = []string{
	"/api/v1/settings/", "/api/v1/agent-settings", "/api/v1/groups/{id}/agent-settings", "/api/v1/nodes/{id}/agent-settings",
	"/api/v1/transport", "/api/v1/ops/settings", "/api/v1/link-policies", "/api/v1/certificates", "/api/v1/remote-targets",
	"/api/v1/remote-enrollments", "/api/v1/credential-kinds", "/api/v1/credentials", "/api/v1/origin-credentials",
	"/api/v1/cloud-settings", "/api/v1/cloud-accounts/{id}/settings",
	"/api/v1/reach", "/api/v1/nodes/{id}/reach", "/api/v1/groups/{id}/reach",
	"/api/v1/dns-providers", "/api/v1/dns-provider-kinds",
}

var routeLit = regexp.MustCompile(`^(?:(GET|PUT|POST|PATCH|DELETE) )?(/api/v1/[^ ]*)$`)

func settingsPath(p string) bool {
	for _, pre := range settingsPrefixes {
		if p == strings.TrimSuffix(pre, "/") || strings.HasPrefix(p, pre) {
			return true
		}
	}
	return false
}

// routeLiterals returns the settings route literals registered by
// non-test Go files under internal/ (MCP packages excluded: they call
// routes, they do not serve them). Path literals without a method count
// only in files that register routes.
func routeLiterals(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	root := ".."
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), "mcp") || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		var withMethod, bare []string
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			m := routeLit.FindStringSubmatch(s)
			if m == nil || !settingsPath(m[2]) {
				return true
			}
			if m[1] != "" {
				withMethod = append(withMethod, s)
			} else {
				bare = append(bare, s)
			}
			return true
		})
		rel, _ := filepath.Rel(root, path)
		for _, s := range withMethod {
			out[s] = rel
		}
		if len(withMethod) > 0 || fileRegistersRoutes(f) {
			for _, s := range bare {
				out[s] = rel
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// fileRegistersRoutes reports whether f calls mux.Handle/HandleFunc.
func fileRegistersRoutes(f *ast.File) bool {
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Handle" || sel.Sel.Name == "HandleFunc") {
			found = true
		}
		return !found
	})
	return found
}

func servedTools() map[string]mcpserver.ToolDoc {
	out := map[string]mcpserver.ToolDoc{}
	for _, d := range mcpserver.NewRegistry(mcpmodules.All()...).ToolDocs() {
		out[d.Name] = d
	}
	return out
}

// TestSettingsRouteParity: every settings API route has an MCP tool.
func TestSettingsRouteParity(t *testing.T) {
	tools := servedTools()
	found := routeLiterals(t)
	if len(found) < 40 {
		t.Fatalf("found only %d settings routes: is the source scan broken?", len(found))
	}
	var missing []string
	for lit, file := range found {
		tool, ok := settingsRoutes[lit]
		switch {
		case !ok:
			missing = append(missing, lit+" ("+file+")")
		case strings.HasPrefix(tool, consoleOnly):
			if len(tool) < len(consoleOnly)+10 {
				t.Errorf("%s: console-only entries need a reason", lit)
			}
		case tools[tool].Name == "":
			t.Errorf("%s maps to %s, which no transport serves", lit, tool)
		}
	}
	sort.Strings(missing)
	for _, m := range missing {
		t.Errorf("settings route %s has no MCP tool: add one and map it in settingsRoutes (internal/mcpmodules/parity_test.go)", m)
	}
	for lit := range settingsRoutes {
		if _, ok := found[lit]; !ok {
			t.Errorf("settingsRoutes lists %s, which no route registers (stale entry)", lit)
		}
	}
}

// TestSettingsKeyParity: every settings catalog key is editable through
// eridian_settings_set, and the tool's documents cover every typed
// settings document.
func TestSettingsKeyParity(t *testing.T) {
	tools := servedTools()
	for _, name := range []string{"eridian_settings_get", "eridian_settings_validate", "eridian_settings_set",
		"eridian_settings_history", "eridian_settings_rollback"} {
		if tools[name].Name == "" {
			t.Fatalf("%s is not served", name)
		}
	}
	reg := mcpserver.NewRegistry(mcpmodules.All()...)
	accepts := func(doc string, values map[string]any) bool {
		b, _ := json.Marshal(map[string]any{"document": doc, "values": values})
		return reg.ValidateArguments("eridian_settings_set", b) == nil
	}
	for _, doc := range mcpfleet.SettingsDocuments {
		if !accepts(doc, map[string]any{"k": 1}) {
			t.Errorf("eridian_settings_set does not accept document %s", doc)
		}
	}
	nodeKeys := apiv1.KeyIndex(apiv1.NodeSettingKeys())
	for _, k := range apiv1.ClusterSettingKeys() {
		if k.Scope != "" && k.Scope != apiv1.SettingsScopeCluster {
			if _, ok := nodeKeys[k.Key]; !ok {
				t.Errorf("cluster catalog key %s has scope %s, which no settings document holds", k.Key, k.Scope)
			}
		}
	}
	if len(nodeKeys) == 0 {
		t.Error("no node settings keys: node_defaults/group/server documents are empty")
	}
	// Guide: every cluster-scope key documented (node keys: mcpguide
	// coverage tests).
	guideKeys := map[string]mcpguide.ConfigKey{}
	for _, k := range mcpguide.Default().ConfigKeys("") {
		guideKeys[k.Key] = k
	}
	for _, k := range apiv1.ClusterSettingKeys() {
		if _, node := nodeKeys[k.Key]; node {
			continue
		}
		if _, ok := guideKeys["settings."+k.Key]; !ok {
			t.Errorf("cluster settings key %s has no guide entry settings.%s (internal/mcpguide)", k.Key, k.Key)
		}
	}
}

// bootstrapKeys may stay in the configuration file: the process needs
// them before it can reach the controller or open its store, or they are
// per-host identity/paths (see the "No file-only configuration" rule).
var bootstrapKeys = map[string]string{
	"schema": "format id", "roles": "which roles this process runs", "data_dir": "where the store lives",
	"controller_url": "how a node reaches the controller", "log": "object", "controller": "object",
	// Card ST5: controller.listen, controller.public_url and
	// controller.node_listen are first-run seeds managed by
	// eridian_listen_change (fileManaged); node listeners are node settings
	// listen.* seeded from agent.listen, edge.listen, ... (FileKey).
	// Preinstalled agents waiting for remote enrollment have no controller
	// connection yet.
	"accept_enrollment.listen": "pre-enrollment listener", "accept_enrollment.controller_ca": "controller CA a pre-enrollment trusts",
	// Card PD1: the node control listener must exist before the controller
	// can reach the node; its reach mode and addresses are API-managed
	// (eridian_reach_change).
	"control_listener.listen": "node control listener the controller dials", "control_listener.controller_ca": "controller CA a not yet enrolled node trusts",
	// Cards PD4/PD2: retired; still parsed so old files load, then ignored.
	"controller.remote_enroll.callback_url": "retired, ignored",
	"controller.cloud.callback_url":         "retired, ignored",
}

// TestNoFileOnlySettings: every configuration-file key is bootstrap, the
// seed of a settings key (imported once, then API-managed) or managed by
// an API with an MCP tool.
func TestNoFileOnlySettings(t *testing.T) {
	seeds := map[string]string{}
	for _, k := range append(apiv1.ClusterSettingKeys(), apiv1.NodeSettingKeys()...) {
		if k.FileKey != "" {
			seeds[k.FileKey] = k.Key
		}
	}
	covered := func(key string) bool {
		if _, ok := bootstrapKeys[key]; ok {
			return true
		}
		if _, ok := fileManaged[key]; ok {
			return true
		}
		for fk := range seeds {
			if key == fk || strings.HasPrefix(key, fk+".") || strings.HasPrefix(key, fk+"[]") {
				return true
			}
		}
		// An object is covered when all its children are.
		return false
	}
	tools := servedTools()
	for key, why := range fileManaged {
		tool := why
		if i := strings.Index(why, " "); i > 0 {
			tool = why[:i]
		}
		if strings.HasPrefix(tool, "eridian_") && tools[tool].Name == "" {
			t.Errorf("fileManaged %s names %s, which no transport serves", key, tool)
		}
	}
	var fileOnly []string
	keys := mcpguide.Default().ConfigKeys(mcpguide.ScopeFile)
	children := map[string]bool{}
	for _, k := range keys {
		if i := strings.LastIndexAny(strings.TrimSuffix(k.Key, "[]"), ".["); i > 0 {
			children[k.Key[:i]] = true
		}
	}
	for _, k := range keys {
		if k.Type == "object" && children[k.Key] {
			continue // judged by its children
		}
		if !covered(k.Key) {
			fileOnly = append(fileOnly, k.Key)
		}
	}
	sort.Strings(fileOnly)
	for _, k := range fileOnly {
		t.Errorf("configuration key %s is file-only: make it a settings key (FileKey seed), manage it through an API with an MCP tool, "+
			"or (true bootstrap only) list it in bootstrapKeys", k)
	}
	if slices.Contains(fileOnly, "") {
		t.Error("empty key")
	}
}

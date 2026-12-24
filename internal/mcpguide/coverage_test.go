package mcpguide_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/backup"
	"eridian/internal/cli"
	"eridian/internal/config"
	"eridian/internal/mcpguide"
	"eridian/internal/mcpserver"
	"eridian/internal/routing"
	"eridian/internal/transfer"
)

const repoRoot = "../.."

// structKeys lists every JSON path of t: nested objects recurse, lists of
// objects recurse with "[]".
func structKeys(t *testing.T, typ reflect.Type, prefix string, out map[string]bool) {
	t.Helper()
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			t.Errorf("%s.%s has no json tag", typ.Name(), f.Name)
			continue
		}
		key := name
		if prefix != "" {
			key = prefix + "." + name
		}
		out[key] = true
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		switch {
		case ft.Kind() == reflect.Struct && ft != reflect.TypeOf(time.Time{}):
			structKeys(t, ft, key, out)
		case ft.Kind() == reflect.Slice:
			et := ft.Elem()
			for et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct {
				structKeys(t, et, key+"[]", out)
			}
		}
	}
}

// catalogKeys lists the documented keys of scope that start with prefix,
// without it (every key of the scope when prefix is empty).
func catalogKeys(scope mcpguide.Scope, prefix string) map[string]bool {
	out := map[string]bool{}
	for _, k := range mcpguide.Default().ConfigKeys(scope) {
		if strings.HasPrefix(k.Key, prefix) {
			out[strings.TrimPrefix(k.Key, prefix)] = true
		}
	}
	return out
}

func diffSets(t *testing.T, what string, want, got map[string]bool) {
	t.Helper()
	var missing, extra []string
	for k := range want {
		if !got[k] {
			missing = append(missing, k)
		}
	}
	for k := range got {
		if !want[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("%s: defined but not documented: %v", what, missing)
	}
	if len(extra) > 0 {
		t.Errorf("%s: documented but not defined: %v", what, extra)
	}
}

// TestCoverageConfigFile: the catalog documents exactly the fields of
// config.Config.
func TestCoverageConfigFile(t *testing.T) {
	want := map[string]bool{}
	structKeys(t, reflect.TypeOf(config.Config{}), "", want)
	diffSets(t, "config file", want, catalogKeys(mcpguide.ScopeFile, ""))
}

// metadata fields of controller documents that are not settings.
var docMeta = map[string]bool{"schema": true, "revision": true, "updated_at": true, "updated_by": true}

func settingFields(t *testing.T, v any) map[string]bool {
	all := map[string]bool{}
	structKeys(t, reflect.TypeOf(v), "", all)
	for k := range docMeta {
		delete(all, k)
	}
	return all
}

func TestCoverageTransportSettings(t *testing.T) {
	diffSets(t, "transport settings", settingFields(t, apiv1.TransportSettings{}), catalogKeys(mcpguide.ScopeCluster, "transport."))
}

func TestCoverageAgentSettings(t *testing.T) {
	want := settingFields(t, apiv1.AgentSettings{})
	for _, f := range apiv1.AgentFields() {
		if !want[string(f)] {
			t.Errorf("AgentFields lists %q but AgentSettings has no such field", f)
		}
	}
	diffSets(t, "agent settings", want, catalogKeys(mcpguide.ScopeGroupNode, "agent_settings."))
}

// TestCoverageCloudSettings: the catalog documents every cloud setting
// (card CS6) and the account allow-lists.
func TestCoverageCloudSettings(t *testing.T) {
	diffSets(t, "cloud settings", settingFields(t, apiv1.CloudSettings{}), catalogKeys(mcpguide.ScopeCluster, "cloud_settings."))
	want := settingFields(t, apiv1.CloudAccountSettings{})
	for _, k := range []string{"allowed_regions", "allowed_sizes"} {
		if !want[k] {
			t.Errorf("CloudAccountSettings has no %s", k)
		}
		if _, ok := mcpguide.Default().ConfigKey("cloud_account." + k); !ok {
			t.Errorf("cloud_account.%s not documented", k)
		}
	}
}

// TestCoverageEnvironment: every variable the CLI, backup and the Linux
// installer read is documented, and every documented variable appears in
// one of its source files.
func TestCoverageEnvironment(t *testing.T) {
	want := map[string]bool{cli.EnvConfig: true, cli.EnvEnrollToken: true, backup.EnvPassphrase: true,
		// eridian mcp stdio (card MCP4)
		mcpserver.EnvAPIURL: true, mcpserver.EnvCredential: true, mcpserver.EnvCredentialFile: true, mcpserver.EnvCAFile: true}
	b, err := os.ReadFile(filepath.Join(repoRoot, "packaging/linux/postinst.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`\$\{?(ERIDIAN_[A-Z_]+)`).FindAllStringSubmatch(string(b), -1) {
		want[m[1]] = true
	}
	got := map[string]bool{}
	for _, s := range []mcpguide.Scope{mcpguide.ScopeEnv, mcpguide.ScopeInstaller} {
		for _, k := range mcpguide.Default().ConfigKeys(s) {
			name := strings.TrimPrefix(k.Key, "env.")
			got[name] = true
			found := false
			for _, src := range k.Sources {
				if c, err := os.ReadFile(filepath.Join(repoRoot, src)); err == nil && strings.Contains(string(c), name) {
					found = true
				}
			}
			if !found && name != cli.EnvConfig && name != cli.EnvEnrollToken && name != backup.EnvPassphrase {
				t.Errorf("%s: name not found in its sources %v", k.Key, k.Sources)
			}
		}
	}
	diffSets(t, "environment", want, got)
}

func dur(d time.Duration) string { return d.String() }

// TestDefaultsMatchSource: every documented default equals the
// production constant it describes.
func TestDefaultsMatchSource(t *testing.T) {
	want := map[string]string{
		"shutdown_timeout":                              dur(config.DefaultShutdownTimeout),
		"log.level":                                     config.DefaultLogLevel,
		"log.format":                                    config.DefaultLogFormat,
		"agent.scan_interval":                           dur(config.DefaultScanInterval),
		"controller.remote_enroll.concurrency":          strconv.Itoa(config.DefaultRemoteConcurrency),
		"controller.cloud.concurrency":                  strconv.Itoa(config.DefaultCloudConcurrency),
		"controller.cloud.enroll_timeout":               dur(config.DefaultCloudEnrollTimeout),
		"controller.smtp.security":                      config.SMTPStartTLS,
		"controller.smtp.timeout":                       dur(config.DefaultSMTPTimeout),
		"controller.mcp.enabled":                        strconv.FormatBool(config.MCP{}.Enabled),
		"controller.mcp.dynamic_registration":           strconv.FormatBool((&config.MCP{}).DynamicRegistrationEnabled()),
		"controller.mcp.access_token_ttl":               dur(config.DefaultMCPAccessTokenTTL),
		"controller.mcp.refresh_token_ttl":              dur(config.DefaultMCPRefreshTokenTTL),
		"edge.cache_max_bytes":                          strconv.Itoa(config.DefaultCacheMaxBytes),
		"edge.capacity_bytes_per_second":                strconv.Itoa(routing.DefaultCapacity),
		"agent.transfer.concurrency":                    strconv.Itoa(transfer.DefaultConcurrency),
		"cloud_settings.high_cost_threshold_usd_micros": strconv.Itoa(apiv1.DefaultHighCostThresholdUSDMicros),
		"cloud_settings.catalog_ttl_seconds":            strconv.Itoa(apiv1.DefaultCatalogTTLSeconds),
		"cloud_settings.price_ttl_seconds":              strconv.Itoa(apiv1.DefaultPriceTTLSeconds),
		// v32: Azure credential server options (defaults resolved by the API).
		"cloud_credential.azure.disk_sku":            (&apiv1.CloudAzureSecret{}).AzureOptions().DiskSKU,
		"cloud_credential.azure.public_ip":           strconv.FormatBool((&apiv1.CloudAzureSecret{}).AzureOptions().PublicIP),
		"agent.transfer.min_free_bytes":              strconv.Itoa(transfer.DefaultMinFree),
		"controller.remote_enroll.targets[].network": string(apiv1.RemoteLAN),
	}
	def := apiv1.DefaultTransportSettings()
	dv := reflect.ValueOf(def)
	for i := 0; i < dv.NumField(); i++ {
		name, _, _ := strings.Cut(dv.Type().Field(i).Tag.Get("json"), ",")
		if docMeta[name] || name == "note" {
			continue
		}
		want["transport."+name] = fmt.Sprint(dv.Field(i).Interface())
	}
	// Runtime settings (card ST1): the catalog's defaults.
	for _, k := range apiv1.ClusterSettingKeys() {
		if k.Scope == apiv1.SettingsScopeCluster {
			want["settings."+k.Key] = string(k.Default)
		}
	}
	// Nameserver node settings (contract v48): the catalog's defaults.
	for _, k := range apiv1.NameserverSettingKeys() {
		want["node_settings."+k.Key] = string(k.Default)
	}
	// Defaults documented from comments and installer scripts, checked by
	// other tests or by reading: no exported constant.
	docOnly := map[string]bool{"controller.smtp.hello_name": true, "controller.remote_enroll.targets[].roles": true, "env.ERIDIAN_ROLES": true}
	g := mcpguide.Default()
	for _, k := range g.ConfigKeys("") {
		if k.Default == "" || docOnly[k.Key] {
			continue
		}
		w, ok := want[k.Key]
		if !ok {
			t.Errorf("%s: default %q not checked against a source constant", k.Key, k.Default)
			continue
		}
		if k.Type == "duration" {
			got, err := time.ParseDuration(k.Default)
			wd, _ := time.ParseDuration(w)
			if err != nil || got != wd {
				t.Errorf("%s: default %q, source %s", k.Key, k.Default, w)
			}
		} else if k.Default != w {
			t.Errorf("%s: default %q, source %s", k.Key, k.Default, w)
		}
		delete(want, k.Key)
	}
	for k, v := range want {
		t.Errorf("%s: source default %s not documented", k, v)
	}
	// ERIDIAN_ROLES default appears in the installer script.
	b, _ := os.ReadFile(filepath.Join(repoRoot, "packaging/linux/postinst.sh"))
	if !strings.Contains(string(b), "${ERIDIAN_ROLES:-controller}") {
		t.Error("postinst.sh no longer defaults ERIDIAN_ROLES to controller")
	}
}

// TestParsedDefaults: config.Parse applies exactly the documented
// defaults for keys it fills in.
func TestParsedDefaults(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"schema":"eridian.config/v1","roles":["agent"],"data_dir":"/d","agent":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	g := mcpguide.Default()
	check := func(key, got string) {
		k, _ := g.ConfigKey(key)
		if k.Type == "duration" {
			d, _ := time.ParseDuration(k.Default)
			if d.String() != got {
				t.Errorf("%s: parsed default %s, documented %s", key, got, k.Default)
			}
			return
		}
		if k.Default != got {
			t.Errorf("%s: parsed default %s, documented %s", key, got, k.Default)
		}
	}
	check("shutdown_timeout", time.Duration(cfg.ShutdownTimeout).String())
	check("log.level", cfg.Log.Level)
	check("log.format", cfg.Log.Format)
	check("agent.scan_interval", time.Duration(cfg.Agent.ScanInterval).String())
	s := &config.SMTP{}
	check("controller.smtp.security", s.Mode())
	check("controller.smtp.timeout", s.EffectiveTimeout().String())
}

var rangeRe = regexp.MustCompile(`^(-?\d+)-(\d+)`)

func setField(t *testing.T, v any, name string, n int) {
	rv := reflect.ValueOf(v).Elem()
	for i := 0; i < rv.NumField(); i++ {
		tag, _, _ := strings.Cut(rv.Type().Field(i).Tag.Get("json"), ",")
		if tag == name {
			f := rv.Field(i)
			if f.Kind() == reflect.Pointer {
				f.Set(reflect.ValueOf(&n))
			} else {
				f.SetInt(int64(n))
			}
			return
		}
	}
	t.Fatalf("no field %s", name)
}

func hasField(ps []apiv1.TransportProblem, f string) bool {
	for _, p := range ps {
		if p.Field == f {
			return true
		}
	}
	return false
}

// TestControllerSettingRanges: documented ranges of transport and agent
// settings match the API validation at and beyond each bound.
func TestControllerSettingRanges(t *testing.T) {
	g := mcpguide.Default()
	for _, k := range append(g.ConfigKeys(mcpguide.ScopeCluster), g.ConfigKeys(mcpguide.ScopeGroupNode)...) {
		m := rangeRe.FindStringSubmatch(k.Values)
		if m == nil {
			continue
		}
		lo, _ := strconv.Atoi(m[1])
		hi, _ := strconv.Atoi(m[2])
		_, name, _ := strings.Cut(k.Key, ".")
		for _, c := range []struct {
			n  int
			ok bool
		}{{lo, true}, {hi, true}, {lo - 1, false}, {hi + 1, false}} {
			var errs []apiv1.TransportProblem
			if strings.HasPrefix(k.Key, "cloud_settings.") {
				cs := apiv1.DefaultCloudSettings()
				setField(t, &cs, name, c.n)
				err := cs.Validate()
				if rejected := err != nil && err.(*apiv1.Error).Field == name; rejected == c.ok {
					t.Errorf("%s = %d: documented %q, validation accepted=%v", k.Key, c.n, k.Values, !rejected)
				}
				continue
			}
			if k.Scope == mcpguide.ScopeCluster {
				ts := apiv1.DefaultTransportSettings()
				setField(t, &ts, name, c.n)
				errs, _ = ts.Problems()
			} else {
				as := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings}
				setField(t, &as, name, c.n)
				errs = as.Problems()
			}
			if hasField(errs, name) == c.ok {
				t.Errorf("%s = %d: documented %q, validation accepted=%v", k.Key, c.n, k.Values, !hasField(errs, name))
			}
		}
	}
}

func setPath(m map[string]any, key string, v any) {
	parts := strings.Split(key, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	m[parts[len(parts)-1]] = v
}

func problemFields(t *testing.T, doc map[string]any) map[string]bool {
	b, _ := json.Marshal(doc)
	cfg, err := config.Parse(b)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out := map[string]bool{}
	if err := cfg.Validate(); err != nil {
		for _, p := range err.(*config.ValidationError).Problems {
			out[p.Field] = true
		}
	}
	return out
}

func baseDoc() map[string]any {
	var m map[string]any
	_ = json.Unmarshal([]byte(`{"schema":"eridian.config/v1","roles":["controller","agent"],"data_dir":"/var/lib/eridian",
		"controller":{"listen":"127.0.0.1:7400","node_listen":":7404","remote_enroll":{},"cloud":{},
		"smtp":{"host":"smtp.example.com","from":"Eridian <alerts@example.com>"}},
		"agent":{"listen":":7401","transfer":{}}}`), &m)
	return m
}

// TestFileSettingRanges: documented numeric and duration ranges of file
// keys match config.Validate at and beyond each bound.
func TestFileSettingRanges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix paths")
	}
	if p := problemFields(t, baseDoc()); len(p) > 0 {
		t.Fatalf("base fixture invalid: %v", p)
	}
	type rangeCase struct {
		v  any
		ok bool
	}
	durRe := regexp.MustCompile(`(\d+[smh])-(\d+[smh])`)
	checked := 0
	for _, k := range mcpguide.Default().ConfigKeys(mcpguide.ScopeFile) {
		// Lookup, edge and accept_enrollment keys need other roles in the
		// fixture; the config package tests cover their bounds.
		if strings.Contains(k.Key, "[]") || strings.HasPrefix(k.Key, "lookup.") || strings.HasPrefix(k.Key, "edge.") || strings.HasPrefix(k.Key, "accept_enrollment.") {
			continue
		}
		var cases []rangeCase
		switch k.Type {
		case "duration":
			m := durRe.FindStringSubmatch(k.Values)
			if m == nil {
				continue
			}
			lo, _ := time.ParseDuration(m[1])
			hi, _ := time.ParseDuration(m[2])
			cases = []rangeCase{{lo.String(), true}, {hi.String(), true}, {(lo - time.Millisecond).String(), false}, {(hi + time.Second).String(), false}}
		case "integer":
			m := rangeRe.FindStringSubmatch(k.Values)
			if m == nil {
				continue
			}
			lo, _ := strconv.Atoi(m[1])
			hi, _ := strconv.Atoi(m[2])
			below := lo - 1
			if below == 0 && strings.Contains(k.Values, "0 = default") {
				below = -1
			}
			cases = []rangeCase{{lo, true}, {hi, true}, {below, false}, {hi + 1, false}}
		default:
			continue
		}
		for _, c := range cases {
			doc := baseDoc()
			setPath(doc, k.Key, c.v)
			bad := problemFields(t, doc)[k.Key]
			if bad == c.ok {
				t.Errorf("%s = %v: documented %q, validation accepted=%v", k.Key, c.v, k.Values, !bad)
			}
			checked++
		}
	}
	if checked < 20 {
		t.Errorf("only %d range cases checked", checked)
	}
}

// TestExampleListenersDocumented: the listener addresses `eridian config
// example` writes are the ones the catalog and the ports topic name.
func TestExampleListenersDocumented(t *testing.T) {
	ex := config.Example([]apiv1.Role{apiv1.RoleController, apiv1.RoleAgent, apiv1.RoleLookup, apiv1.RoleEdge})
	g := mcpguide.Default()
	ports, _ := g.Topic("ports")
	for key, addr := range map[string]string{
		"controller.listen": ex.Controller.Listen, "controller.node_listen": ex.Controller.NodeListen,
		"agent.listen": ex.Agent.Listen, "lookup.listen": ex.Lookup.Listen, "edge.listen": ex.Edge.Listen,
	} {
		k, ok := g.ConfigKey(key)
		if !ok || !strings.Contains(k.DefaultNote, addr) {
			t.Errorf("%s: default note %q does not name config example's %q", key, k.DefaultNote, addr)
		}
		_, port, _ := strings.Cut(addr, ":")
		if !strings.Contains(ports.Body, "| "+port+" | `"+key+"`") {
			t.Errorf("ports topic does not list %s on %s", key, port)
		}
	}
}

func flatten(prefix string, v any, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, c := range x {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			out[p] = true
			flatten(p, c, out)
		}
	case []any:
		for _, c := range x {
			if _, ok := c.(map[string]any); ok {
				flatten(prefix+"[]", c, out)
			}
		}
	}
}

// TestDocsKeysDocumented: every configuration key the operator guide,
// the packaging page and the example files mention is in the catalog.
func TestDocsKeysDocumented(t *testing.T) {
	g := mcpguide.Default()
	keyRe := regexp.MustCompile("`((?:controller|agent|lookup|edge|log|accept_enrollment)\\.[a-z0-9_.]*[a-z0-9_]|controller_url|data_dir|shutdown_timeout)")
	seen := 0
	for _, f := range []string{"docs/operator-guide.md", "packaging/linux/README.md", "docs/windows-installer.md"} {
		b, err := os.ReadFile(filepath.Join(repoRoot, f))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range keyRe.FindAllStringSubmatch(string(b), -1) {
			seen++
			if _, ok := g.ConfigKey(m[1]); !ok {
				t.Errorf("%s mentions %s, not in the catalog", f, m[1])
			}
		}
	}
	if seen < 20 {
		t.Errorf("only %d key mentions found in docs; pattern broken?", seen)
	}
	files, _ := filepath.Glob(filepath.Join(repoRoot, "docs/examples/*/*.json"))
	if len(files) == 0 {
		t.Fatal("no example configurations")
	}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		var doc map[string]any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		keys := map[string]bool{}
		flatten("", doc, keys)
		for k := range keys {
			if _, ok := g.ConfigKey(k); !ok {
				t.Errorf("%s uses %s, not in the catalog", f, k)
			}
		}
	}
}

// TestSourcesExist: every topic and key names files that exist.
func TestSourcesExist(t *testing.T) {
	g := mcpguide.Default()
	check := func(owner string, srcs []string) {
		if len(srcs) == 0 {
			t.Errorf("%s: no sources", owner)
		}
		for _, s := range srcs {
			if _, err := os.Stat(filepath.Join(repoRoot, s)); err != nil {
				t.Errorf("%s: source %s: %v", owner, s, err)
			}
		}
	}
	for _, tp := range g.Topics("") {
		check("topic "+tp.ID, tp.Sources)
	}
	for _, k := range g.ConfigKeys("") {
		check("key "+k.Key, k.Sources)
	}
}

// TestEnumsMatchValidation: documented enum values are accepted and an
// undocumented value is refused for the simple top-level enums.
func TestEnumsMatchValidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix paths")
	}
	g := mcpguide.Default()
	for _, key := range []string{"log.level", "log.format", "controller.smtp.security"} {
		k, _ := g.ConfigKey(key)
		for _, v := range k.Enum {
			doc := baseDoc()
			setPath(doc, key, v)
			if problemFields(t, doc)[key] {
				t.Errorf("%s = %q documented but refused", key, v)
			}
		}
		doc := baseDoc()
		setPath(doc, key, "bogus")
		if !problemFields(t, doc)[key] {
			t.Errorf("%s = bogus accepted", key)
		}
	}
	roles, _ := g.ConfigKey("roles")
	for _, r := range roles.Enum {
		if !apiv1.Role(r).Valid() {
			t.Errorf("roles enum %q is not a valid role", r)
		}
	}
}

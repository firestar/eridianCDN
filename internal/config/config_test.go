package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

func writeFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "meridian.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func problems(t *testing.T, err error) map[string]string {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want *ValidationError, got %T %v", err, err)
	}
	m := map[string]string{}
	for _, p := range ve.Problems {
		m[p.Field] = p.Message
	}
	return m
}

func TestExamplesValid(t *testing.T) {
	sets := [][]apiv1.Role{
		{apiv1.RoleController},
		{apiv1.RoleAgent},
		{apiv1.RoleAgent, apiv1.RoleEdge},
		{apiv1.RoleAgent, apiv1.RoleLookup, apiv1.RoleEdge},
		apiv1.AllRoles, // single-host: controller URL not needed
	}
	for _, roles := range sets {
		c := Example(roles)
		c.DataDir = t.TempDir() // absolute on every platform
		if err := c.Validate(); err != nil {
			t.Errorf("Example(%v) invalid: %v", roles, err)
		}
		b, err := c.MarshalIndent()
		if err != nil {
			t.Fatal(err)
		}
		back, err := Parse(b)
		if err != nil {
			t.Fatalf("Example(%v) does not re-parse: %v", roles, err)
		}
		if err := back.Validate(); err != nil {
			t.Errorf("re-parsed Example(%v) invalid: %v", roles, err)
		}
	}
}

func TestLoadDefaultsAndOverride(t *testing.T) {
	dir := t.TempDir()
	body := `{
  "schema": "meridian.config/v1",
  "roles": ["controller"],
  "data_dir": ` + quote(dir) + `,
  "controller": {"listen": "127.0.0.1:0"},
  "edge": {"listen": "127.0.0.1:0"}
}`
	p := writeFile(t, body)
	c, err := Load(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if time.Duration(c.ShutdownTimeout) != DefaultShutdownTimeout || c.Log.Level != "info" || c.Log.Format != "text" {
		t.Errorf("defaults not applied: %+v", c)
	}
	// --role edge selects a section present in the file. Edge then needs a
	// controller URL because the controller is not in this process.
	_, err = Load(p, []apiv1.Role{apiv1.RoleEdge})
	if _, ok := problems(t, err)["controller_url"]; !ok {
		t.Errorf("override to edge should require controller_url: %v", err)
	}
	c, err = Load(p, []apiv1.Role{apiv1.RoleController, apiv1.RoleEdge})
	if err != nil || !c.Has(apiv1.RoleEdge) {
		t.Fatalf("override: %v", err)
	}
}

func TestValidationProblems(t *testing.T) {
	abs := t.TempDir()
	cases := map[string]struct {
		body  string
		field string
	}{
		"bad schema":           {`{"schema":"meridian.config/v2","roles":["controller"],"data_dir":DIR,"controller":{"listen":":1"}}`, "schema"},
		"no roles":             {`{"schema":"meridian.config/v1","roles":[],"data_dir":DIR}`, "roles"},
		"unknown role":         {`{"schema":"meridian.config/v1","roles":["proxy"],"data_dir":DIR}`, "roles[0]"},
		"duplicate role":       {`{"schema":"meridian.config/v1","roles":["controller","controller"],"data_dir":DIR,"controller":{"listen":":1"}}`, "roles[1]"},
		"relative data_dir":    {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":"data","controller":{"listen":":1"}}`, "data_dir"},
		"missing data_dir":     {`{"schema":"meridian.config/v1","roles":["controller"],"controller":{"listen":":1"}}`, "data_dir"},
		"missing section":      {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR}`, "controller"},
		"missing listen":       {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"controller":{}}`, "controller.listen"},
		"bad listen":           {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"controller":{"listen":"8080"}}`, "controller.listen"},
		"bad port":             {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"controller":{"listen":":70000"}}`, "controller.listen"},
		"bad public_url":       {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"controller":{"listen":":1","public_url":"ftp://x"}}`, "controller.public_url"},
		"short timeout":        {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"shutdown_timeout":"10ms","controller":{"listen":":1"}}`, "shutdown_timeout"},
		"bad log level":        {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"log":{"level":"loud"},"controller":{"listen":":1"}}`, "log.level"},
		"bad log format":       {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"log":{"format":"xml"},"controller":{"listen":":1"}}`, "log.format"},
		"agent no url":         {`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":DIR,"agent":{}}`, "controller_url"},
		"plain http remote":    {`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":DIR,"controller_url":"http://ctl.example.com","agent":{}}`, "controller_url"},
		"url credentials":      {`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":DIR,"controller_url":"https://u:p@ctl.example.com","agent":{}}`, "controller_url"},
		"port conflict":        {`{"schema":"meridian.config/v1","roles":["lookup","edge"],"data_dir":DIR,"controller_url":"https://c.example.com","lookup":{"listen":":8080"},"edge":{"listen":"10.0.0.1:8080"}}`, "edge.listen"},
		"same addr":            {`{"schema":"meridian.config/v1","roles":["controller","edge"],"data_dir":DIR,"controller":{"listen":"127.0.0.1:9000"},"edge":{"listen":"127.0.0.1:9000"}}`, "edge.listen"},
		"http loopback":        {`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":DIR,"controller_url":"http://127.0.0.1:7404","agent":{}}`, "controller_url"},
		"bad node_listen":      {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"controller":{"listen":":1","node_listen":"7404"}}`, "controller.node_listen"},
		"node_listen clash":    {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"controller":{"listen":"127.0.0.1:7400","node_listen":":7400"}}`, "controller.node_listen"},
		"edge no listener":     {`{"schema":"meridian.config/v1","roles":["edge"],"data_dir":DIR,"controller_url":"https://c.example.com","edge":{}}`, "edge.listen"},
		"quic without tls":     {`{"schema":"meridian.config/v1","roles":["edge"],"data_dir":DIR,"controller_url":"https://c.example.com","edge":{"listen":":80","quic_listen":":443"}}`, "edge.quic_listen"},
		"bad quic listen":      {`{"schema":"meridian.config/v1","roles":["edge"],"data_dir":DIR,"controller_url":"https://c.example.com","edge":{"tls_listen":":443","quic_listen":"443"}}`, "edge.quic_listen"},
		"bad https port":       {`{"schema":"meridian.config/v1","roles":["edge"],"data_dir":DIR,"controller_url":"https://c.example.com","edge":{"tls_listen":":443","public_https_port":70000}}`, "edge.public_https_port"},
		"acme no terms":        {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"controller":{"listen":":1","acme":{"directory_url":"https://acme.example.com/dir"}}}`, "controller.acme.accept_terms"},
		"acme plain http":      {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"controller":{"listen":":1","acme":{"directory_url":"http://acme.example.com/dir","accept_terms":true}}}`, "controller.acme.directory_url"},
		"acme bad email":       {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"controller":{"listen":":1","acme":{"directory_url":"https://acme.example.com/dir","accept_terms":true,"email":"nope"}}}`, "controller.acme.email"},
		"acme relative ca":     {`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":DIR,"controller":{"listen":":1","acme":{"directory_url":"https://acme.example.com/dir","accept_terms":true,"ca_file":"roots.pem"}}}`, "controller.acme.ca_file"},
		"certs without tls":    {`{"schema":"meridian.config/v1","roles":["edge"],"data_dir":DIR,"controller_url":"https://c.example.com","edge":{"listen":":80","certificates":[{"cert_file":"/c.pem","key_file":"/k.pem"}]}}`, "edge.tls_listen"},
		"relative cert":        {`{"schema":"meridian.config/v1","roles":["edge"],"data_dir":DIR,"controller_url":"https://c.example.com","edge":{"tls_listen":":8443","certificates":[{"cert_file":"c.pem","key_file":"/k.pem"}]}}`, "edge.certificates[0].cert_file"},
		"tls port clash":       {`{"schema":"meridian.config/v1","roles":["edge"],"data_dir":DIR,"controller_url":"https://c.example.com","edge":{"listen":":8443","tls_listen":":8443","certificates":[{"cert_file":"/c.pem","key_file":"/k.pem"}]}}`, "edge.tls_listen"},
		"lookup no listener":   {`{"schema":"meridian.config/v1","roles":["lookup"],"data_dir":DIR,"controller_url":"https://c.example.com","lookup":{}}`, "lookup.listen"},
		"lookup bad tls":       {`{"schema":"meridian.config/v1","roles":["lookup"],"data_dir":DIR,"controller_url":"https://c.example.com","lookup":{"tls_listen":"443"}}`, "lookup.tls_listen"},
		"lookup certs, no tls": {`{"schema":"meridian.config/v1","roles":["lookup"],"data_dir":DIR,"controller_url":"https://c.example.com","lookup":{"listen":":80","certificates":[{"cert_file":"/c.pem","key_file":"/k.pem"}]}}`, "lookup.tls_listen"},
		"lookup relative cert": {`{"schema":"meridian.config/v1","roles":["lookup"],"data_dir":DIR,"controller_url":"https://c.example.com","lookup":{"tls_listen":":8443","certificates":[{"cert_file":"/c.pem","key_file":"k.pem"}]}}`, "lookup.certificates[0].key_file"},
		"lookup tls clash":     {`{"schema":"meridian.config/v1","roles":["lookup","edge"],"data_dir":DIR,"controller_url":"https://c.example.com","lookup":{"tls_listen":":443"},"edge":{"tls_listen":":443"}}`, "edge.tls_listen"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := writeFile(t, strings.ReplaceAll(c.body, "DIR", quote(abs)))
			_, err := Load(p, nil)
			got := problems(t, err)
			if _, ok := got[c.field]; !ok {
				t.Fatalf("want problem on %q, got %v", c.field, got)
			}
			if !strings.Contains(err.Error(), p) {
				t.Errorf("error should name the file: %v", err)
			}
		})
	}
}

func TestAllProblemsReported(t *testing.T) {
	p := writeFile(t, `{"schema":"x","roles":["controller","lookup"],"data_dir":"rel","log":{"level":"loud"},"controller":{"listen":"nope"}}`)
	got := problems(t, func() error { _, err := Load(p, nil); return err }())
	for _, f := range []string{"schema", "data_dir", "log.level", "controller.listen", "lookup"} {
		if _, ok := got[f]; !ok {
			t.Errorf("missing problem for %s in %v", f, got)
		}
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"unknown field": {`{"schema":"meridian.config/v1","rolez":["controller"]}`, `unknown field "rolez"`},
		"syntax":        {"{\n  \"schema\": \"meridian.config/v1\",\n  \"roles\": [\"controller\",]\n}", "line 3"},
		"type":          {"{\n\"roles\": \"controller\"\n}", "line 2"},
		"empty":         {``, "empty"},
		"trailing":      {`{} {}`, "after the JSON object"},
		"bad duration":  {`{"shutdown_timeout":"soon"}`, `invalid duration "soon"`},
		"numeric dur":   {`{"shutdown_timeout":30}`, "duration must be a string"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(c.body))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want mention of %q", err, c.want)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "absent.json"), nil)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("got %v", err)
	}
}

func TestListenConflict(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{":80", ":80", true},
		{"0.0.0.0:80", "127.0.0.1:80", true},
		{"[::]:80", "10.0.0.1:80", true},
		{"10.0.0.1:80", "10.0.0.2:80", false},
		{":80", ":81", false},
		{":0", ":0", false},
	} {
		if got := listenConflict(c.a, c.b); got != c.want {
			t.Errorf("listenConflict(%q,%q)=%v", c.a, c.b, got)
		}
	}
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `\`, `\\`) + `"` }

func TestAgentRoots(t *testing.T) {
	data := t.TempDir()
	srv := t.TempDir()
	const s1, s2 = "share_0g00000000000000000000000g", "share_0g000000000000000000000000"
	base := func(agent string) *Config {
		c, err := Parse([]byte(`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":` + quote(data) +
			`,"controller_url":"https://c.example.com","agent":` + agent + `}`))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	root := func(id, p string) string { return `{"share_id":"` + id + `","path":` + quote(p) + `}` }
	a, b := filepath.Join(srv, "a"), filepath.Join(srv, "b")

	ok := base(`{"roots":[` + root(s1, a) + `,` + root(s2, b) + `]}`)
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid roots rejected: %v", err)
	}
	if time.Duration(ok.Agent.ScanInterval) != DefaultScanInterval {
		t.Errorf("scan_interval default = %v", ok.Agent.ScanInterval)
	}

	cases := map[string]struct{ agent, field string }{
		"bad id":                     {`{"roots":[` + root("node_0g00000000000000000000000g", a) + `]}`, "agent.roots[0].share_id"},
		"duplicate id":               {`{"roots":[` + root(s1, a) + `,` + root(s1, b) + `]}`, "agent.roots[1].share_id"},
		"relative":                   {`{"roots":[` + root(s1, "srv/a") + `]}`, "agent.roots[0].path"},
		"unclean":                    {`{"roots":[` + root(s1, a+string(filepath.Separator)) + `]}`, "agent.roots[0].path"},
		"nested":                     {`{"roots":[` + root(s1, a) + `,` + root(s2, filepath.Join(a, "x")) + `]}`, "agent.roots[1].path"},
		"in data_dir":                {`{"roots":[` + root(s1, filepath.Join(data, "x")) + `]}`, "agent.roots[0].path"},
		"has data_dir":               {`{"roots":[` + root(s1, filepath.Dir(data)) + `]}`, "agent.roots[0].path"},
		"interval":                   {`{"scan_interval":"1s"}`, "agent.scan_interval"},
		"advertise without listener": {`{"advertise":"10.0.0.1:7401"}`, "agent.advertise"},
		"advertise unspecified":      {`{"listen":":7401","advertise":"0.0.0.0:7401"}`, "agent.advertise"},
		"transfer concurrency":       {`{"transfer":{"concurrency":65}}`, "agent.transfer.concurrency"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := problems(t, base(c.agent).Validate())
			if _, ok := got[c.field]; !ok {
				t.Fatalf("want problem on %q, got %v", c.field, got)
			}
		})
	}
	// Sibling with a shared name prefix is not nested.
	if err := base(`{"roots":[` + root(s1, a) + `,` + root(s2, a+"b") + `]}`).Validate(); err != nil {
		t.Errorf("prefix sibling rejected: %v", err)
	}
}
func TestAgentTransferSettings(t *testing.T) {
	c, err := Parse([]byte(`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":` + quote(t.TempDir()) +
		`,"controller_url":"https://c.example.com","agent":{"listen":":7401","advertise":"node-7.example.internal:7401",` +
		`"transfer":{"concurrency":8,"min_free_bytes":1073741824}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Agent.Transfer.Concurrency != 8 || c.Agent.Transfer.MinFreeBytes != 1<<30 || c.Agent.Advertise != "node-7.example.internal:7401" {
		t.Fatalf("%+v", c.Agent)
	}
}

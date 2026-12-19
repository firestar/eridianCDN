package config

import (
	"path/filepath"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

func fakeEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestEnvReadsCanonicalNameOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"canonical":         {map[string]string{"ERIDIAN_CONFIG": "/new"}, "/new"},
		"neither":           {map[string]string{}, ""},
		"unrelated ignored": {map[string]string{"ERIDIAN_OTHER": "x"}, ""},
	} {
		if got := Env(fakeEnv(tc.env), "CONFIG"); got != tc.want {
			t.Errorf("%s: Env = %q, want %q", name, got, tc.want)
		}
	}
	if EnvName("ENROLL_TOKEN") != "ERIDIAN_ENROLL_TOKEN" {
		t.Errorf("EnvName = %q", EnvName("ENROLL_TOKEN"))
	}
}

func TestDefaultConfigPath(t *testing.T) {
	if got := DefaultConfigPath(fakeEnv(map[string]string{"ERIDIAN_CONFIG": "/x/e.json"})); got != "/x/e.json" {
		t.Errorf("env path = %q", got)
	}
	if got := DefaultConfigPath(fakeEnv(nil)); got != ConfigPath() {
		t.Errorf("default path = %q, want %q", got, ConfigPath())
	}
}

func TestDefaultsUseProductName(t *testing.T) {
	for _, p := range []string{ConfigPath(), DefaultDataDir()} {
		if !strings.Contains(strings.ToLower(p), "eridian") {
			t.Errorf("default %q is not product-named", p)
		}
	}
}

// Only the canonical schema identifier validates.
func TestSchemaAccepted(t *testing.T) {
	check := func(raw string) (*Config, error) {
		c, err := Parse([]byte(raw))
		if err != nil {
			return nil, err
		}
		return c, c.Validate()
	}
	dir := t.TempDir()
	c, err := check(`{"schema":"` + Schema + `","roles":["agent"],"data_dir":"` + filepath.ToSlash(dir) + `","controller_url":"https://ctl.example.com","agent":{}}`)
	if err != nil {
		t.Fatalf("%s: %v", Schema, err)
	}
	if !c.Has(apiv1.RoleAgent) {
		t.Errorf("%s: agent role missing", Schema)
	}
	if _, err := check(`{"schema":"other/v1","roles":["agent"],"data_dir":"` + filepath.ToSlash(dir) + `","controller_url":"https://ctl.example.com","agent":{}}`); err == nil {
		t.Error("unknown schema accepted")
	}
}

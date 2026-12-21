package config

import (
	"strings"
	"testing"
)

func parseValidate(s string) error {
	c, err := Parse([]byte(s))
	if err != nil {
		return err
	}
	return c.Validate()
}

// TestControlListener (card PD1): a node the controller dials needs no
// controller_url; the listener address is required and the CA pin well
// formed; it needs a node role.
func TestControlListener(t *testing.T) {
	base := `{"schema":"` + Schema + `","roles":["agent"],"data_dir":"/var/lib/eridian","agent":{}%s}`
	ok := `,"control_listener":{"listen":":7405","controller_ca":"sha256:` + strings.Repeat("0a", 32) + `"}`
	if err := parseValidate(strings.Replace(base, "%s", ok, 1)); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for name, c := range map[string]struct{ extra, field string }{
		"no url, no listener": {``, "controller_url"},
		"no listen":           {`,"control_listener":{}`, "control_listener.listen"},
		"bad pin":             {`,"control_listener":{"listen":":7405","controller_ca":"md5:x"}`, "control_listener.controller_ca"},
	} {
		err := parseValidate(strings.Replace(base, "%s", c.extra, 1))
		if err == nil || !strings.Contains(err.Error(), c.field) {
			t.Errorf("%s: %v (want %s)", name, err, c.field)
		}
	}
	ctl := `{"schema":"` + Schema + `","roles":["controller"],"data_dir":"/var/lib/eridian","controller":{"listen":"127.0.0.1:7400"},"control_listener":{"listen":":7405"}}`
	if err := parseValidate(ctl); err == nil || !strings.Contains(err.Error(), "control_listener") {
		t.Fatalf("controller-only: %v", err)
	}
}

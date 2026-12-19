package setup

import (
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// Every command the controller hands out (enroll, validation, recovery) uses
// the product's executable, service user and unit, and none of them mentions
// the retired name (spelled in pieces so this file does not contain it).
func TestCommandsUseProductNames(t *testing.T) {
	w := &apiv1.SetupWizard{NodeListener: true, ControllerURL: "https://ctl.example.net:7404"}
	cmds := commands(w, apiv1.SetupTokenPlaceholder)
	want := map[string]string{
		"linux-install":    "ERIDIAN_ROLES=agent ERIDIAN_CONTROLLER_URL=https://ctl.example.net:7404 ERIDIAN_NO_START=1 apt-get install -y ./eridian_",
		"linux-enroll":     "sudo -u eridian env ERIDIAN_ENROLL_TOKEN=",
		"linux-start":      "sudo systemctl start eridian",
		"linux-identity":   "sudo -u eridian eridian identity",
		"linux-status":     "sudo -u eridian eridian node status",
		"linux-logs":       "sudo journalctl -u eridian -n 50 --no-pager",
		"setup-url":        "sudo eridian setup-url",
		"config-validate":  "sudo eridian config validate",
		"linux-reenroll":   "eridian enroll --force",
		"windows-install":  "msiexec /i Eridian-Node-",
		"windows-enroll":   `C:\Program Files\Eridian\eridian.exe' enroll`,
		"windows-identity": `C:\Program Files\Eridian\eridian.exe' identity`,
		"windows-status":   `C:\Program Files\Eridian\eridian.exe' node status`,
		"windows-logs":     `C:\ProgramData\Eridian\logs\eridian.log`,
		"windows-reenroll": "enroll --force",
	}
	got := map[string]string{}
	for _, c := range cmds {
		got[c.ID] = c.Command
		if strings.Contains(strings.ToLower(c.Command), "m"+"eridian") {
			t.Errorf("%s still names the retired product: %s", c.ID, c.Command)
		}
	}
	for id, sub := range want {
		if c, ok := got[id]; !ok || !strings.Contains(c, sub) {
			t.Errorf("%s = %q, want it to contain %q", id, c, sub)
		}
	}
	// Validation and recovery commands are present without a node listener.
	for _, c := range commands(&apiv1.SetupWizard{}, apiv1.SetupTokenPlaceholder) {
		delete(want, c.ID)
	}
	for _, id := range []string{"linux-identity", "linux-status", "linux-logs", "setup-url", "config-validate", "linux-reenroll", "windows-identity", "windows-status", "windows-logs", "windows-reenroll"} {
		if _, stillWanted := want[id]; stillWanted {
			t.Errorf("%s missing when the controller has no node listener", id)
		}
	}
}

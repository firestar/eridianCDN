package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/listenctl"
	"eridian/internal/store"
)

// controllerConfigFile writes a controller configuration with its data
// directory in a temp dir and returns its path and data directory.
func controllerConfigFile(t *testing.T) (string, string) {
	t.Helper()
	code, out, _ := run(t, "config", "example", "--role", "controller")
	if code != ExitOK {
		t.Fatal(code)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	m["data_dir"] = filepath.Join(dir, "data")
	ctl := m["controller"].(map[string]any)
	ctl["listen"], ctl["node_listen"], ctl["public_url"] = "127.0.0.1:7400", ":7404", "https://eridian.example.com"
	b, _ := json.Marshal(m)
	p := filepath.Join(dir, "eridian.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p, filepath.Join(dir, "data")
}

// TestSettingsReset: `eridian settings reset` restores the configuration
// file's listen addresses while the controller is stopped, refuses while
// the database is in use and reports an override file.
func TestSettingsReset(t *testing.T) {
	cfgPath, dataDir := controllerConfigFile(t)
	if code, _, errOut := run(t, "settings", "reset", "--config", cfgPath); code != ExitError || !strings.Contains(errOut, "no controller database") {
		t.Fatalf("reset without database: %d %s", code, errOut)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "controller"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, store.Path(dataDir), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Stored values that cut the operator off (e.g. a wrong port).
	moved := apiv1.ListenValues{Listen: "127.0.0.1:9999", NodeListen: ":9998", PublicURL: "https://wrong.example.com"}
	if _, err := listenctl.Reset(ctx, st, moved, "test"); err != nil {
		t.Fatal(err)
	}
	// The controller (here: this open store) is running.
	if code, _, errOut := run(t, "settings", "reset", "--config", cfgPath); code != ExitError || !strings.Contains(errOut, "controller is running") {
		t.Fatalf("reset while running: %d %s", code, errOut)
	}
	st.Close()
	if err := os.WriteFile(filepath.Join(dataDir, "controller", listenctl.OverrideFile), []byte(`{"node_listen":":7410"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, "settings", "reset", "--config", cfgPath)
	if code != ExitOK || !strings.Contains(out, "* listen       127.0.0.1:9999 -> 127.0.0.1:7400") || !strings.Contains(out, "still overrides node_listen") {
		t.Fatalf("reset: %d %s %s", code, out, errOut)
	}
	code, out, _ = run(t, "settings", "reset", "--config", cfgPath, "--json")
	var res struct {
		Before, After apiv1.ListenValues
	}
	if code != ExitOK || json.Unmarshal([]byte(out), &res) != nil || res.Before.Listen != "127.0.0.1:7400" || res.After.PublicURL != "https://eridian.example.com" {
		t.Fatalf("reset --json: %d %s", code, out)
	}
	if code, _, _ := run(t, "settings"); code != ExitUsage {
		t.Fatal("settings without subcommand accepted")
	}
}

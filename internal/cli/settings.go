package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/backup"
	"eridian/internal/listenctl"
	"eridian/internal/store"
)

// cmdSettings implements `eridian settings reset` (card ST5 break-glass):
// with the controller stopped, the stored listen addresses (listen,
// node_listen, public_url, node_url) return to the configuration file's
// values. The listen_override file is reported, never changed.
func (a *App) cmdSettings(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] != "reset" {
		fmt.Fprintln(a.Stderr, "eridian settings: want reset")
		return ExitUsage
	}
	fs := a.newFlags("settings reset")
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	cfg, code := a.controllerConfig(*path)
	if cfg == nil {
		return code
	}
	dbPath := store.Path(cfg.DataDir)
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(a.Stderr, "eridian settings reset: no controller database at %s: nothing to reset\n", dbPath)
		return ExitError
	}
	st, err := store.Open(ctx, dbPath, store.Options{BeforeMigrate: backup.PreUpgradeHook(cfg.DataDir, newLogger(a.Stderr, cfg.Log))})
	if err != nil {
		if errors.Is(err, store.ErrLocked) || apiv1.CodeOf(err) == apiv1.CodeUnavailable {
			fmt.Fprintln(a.Stderr, "eridian settings reset: the controller is running; stop it first (systemctl stop eridian), "+
				"or write "+filepath.Join(backup.ControllerDir(cfg.DataDir), listenctl.OverrideFile)+" and restart it")
			return ExitError
		}
		fmt.Fprintf(a.Stderr, "eridian settings reset: %v\n", err)
		return ExitError
	}
	defer st.Close()
	file := apiv1.ListenValues{Listen: cfg.Controller.Listen, NodeListen: cfg.Controller.NodeListen, PublicURL: cfg.Controller.PublicURL}
	before, err := listenctl.Reset(ctx, st, file, "cli:settings reset")
	if err != nil {
		fmt.Fprintf(a.Stderr, "eridian settings reset: %v\n", err)
		return ExitError
	}
	ovPath := filepath.Join(backup.ControllerDir(cfg.DataDir), listenctl.OverrideFile)
	ov, ovErr := listenctl.ReadOverride(ovPath)
	if *asJSON {
		res := map[string]any{"before": before, "after": file, "override_path": ovPath, "override": ov}
		if ovErr != nil {
			res["override_error"] = ovErr.Error()
		}
		a.printJSON(res)
		return ExitOK
	}
	fmt.Fprintln(a.Stdout, "Listen addresses reset to the configuration file:")
	for _, f := range []struct{ name, from, to string }{
		{"listen", before.Listen, file.Listen}, {"node_listen", before.NodeListen, file.NodeListen},
		{"public_url", before.PublicURL, file.PublicURL}, {"node_url", before.NodeURL, file.NodeURL},
	} {
		mark := "  "
		if f.from != f.to {
			mark = "* "
		}
		fmt.Fprintf(a.Stdout, "  %s%-12s %s -> %s\n", mark, f.name, orNone(f.from), orNone(f.to))
	}
	switch {
	case ovErr != nil:
		fmt.Fprintf(a.Stdout, "Note: %s is unreadable and ignored: %v\n", ovPath, ovErr)
	case ov != nil:
		fmt.Fprintf(a.Stdout, "Note: %s still overrides %s.\n", ovPath, strings.Join(ov.Fields(), ", "))
	}
	fmt.Fprintln(a.Stdout, "Start the controller (systemctl start eridian) to apply. Nodes keep the controller URLs they were told and fall back to their controller_url.")
	return ExitOK
}

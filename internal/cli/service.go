package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/logx"
	"eridian/internal/winsvc"
)

// parseRoles accepts a comma/space separated list and ignores empty items, so
// installers can concatenate optional values ("agent,,edge,").
func parseRoles(s string) ([]apiv1.Role, error) {
	var out []apiv1.Role
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		role, err := apiv1.ParseRole(part)
		if err != nil {
			return nil, errors.New(err.(*apiv1.Error).Message)
		}
		out = append(out, role)
	}
	return out, nil
}

// cmdConfigure writes a node configuration for installers. An existing file
// is kept unless --overwrite is given, so repair and upgrade preserve edits.
func (a *App) cmdConfigure(args []string) int {
	fs := a.newFlags("configure")
	path := fs.String("config", DefaultConfigPath(), "configuration file to write")
	roles := fs.String("roles", "agent", "node roles: agent, lookup, edge (comma-separated)")
	url := fs.String("controller-url", "", "https URL of the controller node listener (required unless --control-listen)")
	controlListen := fs.String("control-listen", "", "node control listener the controller dials, host:port (card PD4)")
	controllerCA := fs.String("controller-ca", "", "cluster CA fingerprint sha256:<hex> the control listener accepts")
	dataDir := fs.String("data-dir", "", "data directory (default: platform default)")
	agentL := fs.String("agent-listen", "", "agent listener host:port")
	lookupL := fs.String("lookup-listen", "", "lookup listener host:port")
	edgeL := fs.String("edge-listen", "", "edge listener host:port")
	overwrite := fs.Bool("overwrite", false, "replace an existing configuration file")
	rollbackCreated := fs.Bool("rollback-created", false, "installer rollback: remove the configuration file only if configure created it")
	commitCreated := fs.Bool("commit-created", false, "installer commit: forget that configure created the configuration file")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || (*rollbackCreated && *commitCreated) {
		return ExitUsage
	}
	switch {
	case *rollbackCreated:
		removed, err := winsvc.RollbackCreated(*path)
		if err != nil {
			fmt.Fprintf(a.Stderr, "eridian configure: %v\n", err)
			return ExitError
		}
		if removed {
			fmt.Fprintf(a.Stdout, "Removed %s (created by this install)\n", *path)
		} else {
			fmt.Fprintf(a.Stdout, "Kept %s (not created by this install)\n", *path)
		}
		return ExitOK
	case *commitCreated:
		if err := winsvc.CommitCreated(*path); err != nil {
			fmt.Fprintf(a.Stderr, "eridian configure: %v\n", err)
			return ExitError
		}
		return ExitOK
	}
	rl, err := parseRoles(*roles)
	if err != nil {
		fmt.Fprintf(a.Stderr, "eridian configure: %v\n", err)
		return ExitUsage
	}
	written, err := winsvc.Configure(winsvc.ConfigureOptions{
		Path: *path, DataDir: *dataDir, Roles: rl, ControllerURL: *url, ControlListen: *controlListen, ControllerCA: *controllerCA,
		AgentListen: *agentL, LookupListen: *lookupL, EdgeListen: *edgeL, Overwrite: *overwrite,
	})
	if err != nil {
		fmt.Fprintf(a.Stderr, "eridian configure: %v\n", err)
		return ExitConfig
	}
	if written {
		fmt.Fprintf(a.Stdout, "Wrote %s\n", *path)
	} else {
		fmt.Fprintf(a.Stdout, "Kept existing %s\n", *path)
	}
	return ExitOK
}

// Well-known service accounts (SIDs avoid localised names).
var serviceAccountSIDs = map[string]string{
	`nt authority\networkservice`: "S-1-5-20",
	`nt authority\localservice`:   "S-1-5-19",
}

func (a *App) cmdService(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(a.Stderr, "eridian service: want install, uninstall, start, stop, status or run")
		return ExitUsage
	}
	sub := args[0]
	fs := a.newFlags("service " + sub)
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	account := fs.String("account", "", `service account (default LocalSystem; or "NT AUTHORITY\NetworkService", "NT AUTHORITY\LocalService")`)
	start := fs.Bool("start", false, "install: start the service afterwards")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	if !winsvc.Supported && sub != "run" {
		fmt.Fprintln(a.Stderr, "eridian service: only available on Windows")
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(a.Stderr, "eridian service %s: %v\n", sub, err)
		return ExitError
	}
	switch sub {
	case "install":
		cfg, err := config.Load(*path, nil)
		if err != nil {
			fmt.Fprintln(a.Stderr, err)
			return ExitConfig
		}
		var extra []string
		if *account != "" {
			sid, ok := serviceAccountSIDs[strings.ToLower(*account)]
			if !ok {
				fmt.Fprintf(a.Stderr, "eridian service: unsupported account %q\n", *account)
				return ExitUsage
			}
			extra = append(extra, sid)
		}
		exe, err := os.Executable()
		if err != nil {
			return fail(err)
		}
		cfgAbs, err := filepath.Abs(*path)
		if err != nil {
			return fail(err)
		}
		// Protect configuration and data (identity key, indexes, logs).
		for _, d := range []string{filepath.Dir(cfgAbs), cfg.DataDir} {
			if err := winsvc.ProtectDir(d, extra...); err != nil {
				return fail(err)
			}
		}
		if err := winsvc.Install(winsvc.InstallOptions{Exe: exe, ConfigPath: cfgAbs, Account: *account}); err != nil {
			return fail(err)
		}
		fmt.Fprintf(a.Stdout, "Service %s installed.\n", winsvc.ServiceName)
		if *start {
			if err := winsvc.Start(); err != nil {
				return fail(err)
			}
			fmt.Fprintln(a.Stdout, "Service started.")
		}
	case "uninstall":
		if err := winsvc.Uninstall(); err != nil {
			return fail(err)
		}
		fmt.Fprintf(a.Stdout, "Service %s removed. Configuration and data were kept.\n", winsvc.ServiceName)
	case "start":
		if err := winsvc.Start(); err != nil {
			return fail(err)
		}
	case "stop":
		if err := winsvc.Stop(); err != nil {
			return fail(err)
		}
	case "status":
		s, err := winsvc.Status()
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(a.Stdout, s)
	case "run":
		return a.serviceRun(ctx, *path)
	default:
		fmt.Fprintf(a.Stderr, "eridian service: unknown subcommand %q\n", sub)
		return ExitUsage
	}
	return ExitOK
}

// serviceRun is the service entry point. Under the service control manager it
// logs to a rotating file in the data directory; from a console it behaves
// like `eridian run`.
func (a *App) serviceRun(ctx context.Context, path string) int {
	cfg, err := config.Load(path, nil)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return ExitConfig
	}
	if !winsvc.IsService() {
		if runtime.GOOS == "windows" {
			sw := logx.New(a.Stderr, cfg.Log.Level, cfg.Log.Format)
			return a.runRoles(ctx, cfg, sw.Logger(), true, sw)
		}
		fmt.Fprintln(a.Stderr, "eridian service run: only available on Windows")
		return ExitUsage
	}
	lf, err := winsvc.OpenRotatingFile(winsvc.LogPath(cfg.DataDir), 0, 0)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return ExitError
	}
	defer lf.Close()
	sw := logx.New(lf, cfg.Log.Level, cfg.Log.Format)
	log := sw.Logger()
	code := ExitOK
	err = winsvc.RunService(func(ctx context.Context) error {
		if code = a.runRoles(ctx, cfg, log, false, sw); code != ExitOK {
			return fmt.Errorf("exit code %d", code)
		}
		return nil
	})
	if err != nil {
		log.Error("service stopped", "err", err)
		if code == ExitOK {
			code = ExitError
		}
	}
	return code
}

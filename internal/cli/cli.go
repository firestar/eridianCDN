// Package cli implements the `meridian` command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"runtime"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/buildinfo"
	"meridian/internal/config"
	"meridian/internal/enroll"
	"meridian/internal/lifecycle"
	"meridian/internal/roles"
	"meridian/internal/roles/agent"
)

// Exit codes.
const (
	ExitOK     = 0
	ExitError  = 1 // runtime failure
	ExitUsage  = 2 // bad command line
	ExitConfig = 3 // configuration invalid or unreadable
)

// EnvConfig overrides the default configuration path.
const EnvConfig = "MERIDIAN_CONFIG"

const usage = `Meridian — self-hosted file replication and CDN.

Usage:
  meridian run [--config PATH] [--role ROLE[,ROLE]]   run the configured roles
  meridian enroll --token TOKEN [--config PATH] [--name NAME] [--force]
                                                      enroll this node with an invitation
  meridian identity [--config PATH]                   print (creating if needed) this node's key fingerprint
                                                      for pinning a preinstalled agent (remote_enroll host_key)
  meridian node status [--config PATH] [--json]       this node's enrollment, certificate and cluster state
                                                      (exit 0 when approved and ready)
  meridian config validate [--config PATH] [--role ROLE[,ROLE]] [--json]
  meridian config example [--role ROLE[,ROLE]] [--controller-url URL]
                                                      print a starter configuration
  meridian configure --roles ROLES --controller-url URL [--config PATH] [--data-dir DIR] [--overwrite]
                                                      write a node configuration (installers)
  meridian service install|uninstall|start|stop|status|run [--config PATH]
                                                      Windows service management
  meridian backup create --out FILE [--config PATH] [--passphrase-file FILE] [--no-keys] [--json]
                                                      consistent controller backup (CA key encrypted)
  meridian backup verify --in FILE [--passphrase-file FILE] [--json]
                                                      validate an archive without restoring it
  meridian backup restore --in FILE [--config PATH] [--passphrase-file FILE] [--force] [--json]
                                                      restore controller state (controller stopped)
  meridian upgrade check [--config PATH] [--json]     can this build run on the existing data?
  meridian setup-url [--config PATH]                  print the console URL for first-time owner setup
  meridian version [--json]                           print build information
  meridian help

Roles: controller, agent, lookup, edge.
Config path: --config, else $MERIDIAN_CONFIG, else %s.

Exit codes: 0 ok, 1 runtime error, 2 usage error, 3 invalid configuration.
`

// DefaultConfigPath returns the platform's default configuration file.
func DefaultConfigPath() string {
	if p := os.Getenv(EnvConfig); p != "" {
		return p
	}
	if runtime.GOOS == "windows" {
		return `C:\ProgramData\Meridian\meridian.json`
	}
	return "/etc/meridian/meridian.json"
}

// App holds the process streams; tests substitute buffers.
type App struct {
	Stdout, Stderr io.Writer
	// Signals lists the OS signals that trigger graceful shutdown.
	Signals []os.Signal
}

// Main runs the CLI and returns the exit code.
func Main(args []string) int {
	a := &App{Stdout: os.Stdout, Stderr: os.Stderr, Signals: []os.Signal{os.Interrupt, syscall.SIGTERM}}
	return a.Run(context.Background(), args)
}

// Run dispatches a command.
func (a *App) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.printUsage(a.Stderr)
		return ExitUsage
	}
	switch args[0] {
	case "run":
		return a.cmdRun(ctx, args[1:])
	case "enroll":
		return a.cmdEnroll(ctx, args[1:])
	case "node":
		return a.cmdNode(args[1:])
	case "identity":
		return a.cmdIdentity(args[1:])
	case "config":
		if len(args) < 2 {
			fmt.Fprintln(a.Stderr, "meridian config: want validate or example")
			return ExitUsage
		}
		switch args[1] {
		case "validate":
			return a.cmdValidate(args[2:])
		case "example":
			return a.cmdExample(args[2:])
		}
		fmt.Fprintf(a.Stderr, "meridian config: unknown subcommand %q\n", args[1])
		return ExitUsage
	case "configure":
		return a.cmdConfigure(args[1:])
	case "service":
		return a.cmdService(ctx, args[1:])
	case "backup":
		return a.cmdBackup(ctx, args[1:])
	case "upgrade":
		return a.cmdUpgrade(ctx, args[1:])
	case "setup-url":
		return a.cmdSetupURL(args[1:])
	case "version", "--version":
		return a.cmdVersion(args[1:])
	case "help", "-h", "--help":
		a.printUsage(a.Stdout)
		return ExitOK
	}
	fmt.Fprintf(a.Stderr, "meridian: unknown command %q\n\n", args[0])
	a.printUsage(a.Stderr)
	return ExitUsage
}

func (a *App) printUsage(w io.Writer) { fmt.Fprintf(w, usage, DefaultConfigPath()) }

// roleList is a repeatable, comma-separated --role flag.
type roleList []apiv1.Role

func (r *roleList) String() string {
	s := make([]string, len(*r))
	for i, v := range *r {
		s[i] = string(v)
	}
	return strings.Join(s, ",")
}

func (r *roleList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		role, err := apiv1.ParseRole(part)
		if err != nil {
			return errors.New(err.(*apiv1.Error).Message)
		}
		*r = append(*r, role)
	}
	return nil
}

func (a *App) newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("meridian "+name, flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	return fs
}

func (a *App) cmdVersion(args []string) int {
	fs := a.newFlags("version")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	v := buildinfo.Get()
	if *asJSON {
		enc := json.NewEncoder(a.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(v)
		return ExitOK
	}
	fmt.Fprintf(a.Stdout, "meridian %s (commit %s, built %s) %s %s/%s api %s\n",
		v.Version, v.Commit, v.BuildDate, v.GoVersion, v.Platform.OS, v.Platform.Arch, v.APIVersion)
	return ExitOK
}

func (a *App) cmdExample(args []string) int {
	fs := a.newFlags("config example")
	var rl roleList
	fs.Var(&rl, "role", "roles to include (repeatable or comma-separated)")
	controllerURL := fs.String("controller-url", "", "https node-listener URL of the controller (node-only roles)")
	listen := fs.String("listen", "", "controller console/API listen address, host:port")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	if len(rl) == 0 {
		rl = roleList{apiv1.RoleController}
	}
	cfg := config.Example(rl)
	if *controllerURL != "" && cfg.Controller == nil {
		cfg.ControllerURL = *controllerURL
	}
	if *listen != "" && cfg.Controller != nil {
		cfg.Controller.Listen = *listen
	}
	b, err := cfg.MarshalIndent()
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return ExitError
	}
	a.Stdout.Write(b)
	return ExitOK
}

// cmdSetupURL prints the console URL where the first owner is created.
func (a *App) cmdSetupURL(args []string) int {
	fs := a.newFlags("setup-url")
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	cfg, err := config.Load(*path, nil)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return ExitConfig
	}
	if cfg.Controller == nil {
		fmt.Fprintln(a.Stderr, "meridian setup-url: configuration has no controller role")
		return ExitConfig
	}
	host, port, err := net.SplitHostPort(cfg.Controller.Listen)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return ExitConfig
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		if host, err = os.Hostname(); err != nil {
			host = "localhost"
		}
	}
	fmt.Fprintf(a.Stdout, "http://%s/\n", net.JoinHostPort(host, port))
	return ExitOK
}
func (a *App) cmdValidate(args []string) int {
	fs := a.newFlags("config validate")
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	var rl roleList
	fs.Var(&rl, "role", "override roles (repeatable or comma-separated)")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	cfg, err := config.Load(*path, rl)
	if *asJSON {
		res := struct {
			Valid    bool             `json:"valid"`
			Path     string           `json:"path"`
			Roles    []apiv1.Role     `json:"roles,omitempty"`
			Problems []config.Problem `json:"problems,omitempty"`
		}{Valid: err == nil, Path: *path}
		if cfg != nil {
			res.Roles = cfg.Roles
		}
		var ve *config.ValidationError
		switch {
		case errors.As(err, &ve):
			res.Problems = ve.Problems
		case err != nil:
			res.Problems = []config.Problem{{Field: "(file)", Message: err.Error()}}
		}
		enc := json.NewEncoder(a.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else if err != nil {
		fmt.Fprintln(a.Stderr, err)
	} else {
		fmt.Fprintf(a.Stdout, "%s: valid (roles: %s)\n", *path, (*roleList)(&cfg.Roles).String())
	}
	if err != nil {
		return ExitConfig
	}
	return ExitOK
}

func (a *App) cmdRun(ctx context.Context, args []string) int {
	fs := a.newFlags("run")
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	var rl roleList
	fs.Var(&rl, "role", "override roles (repeatable or comma-separated)")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	cfg, err := config.Load(*path, rl)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return ExitConfig
	}
	return a.runRoles(ctx, cfg, newLogger(a.Stderr, cfg.Log), true)
}

// runRoles starts the configured roles and blocks until ctx is done (or, when
// handleSignals is set, an OS signal arrives).
func (a *App) runRoles(ctx context.Context, cfg *config.Config, log *slog.Logger, handleSignals bool) int {
	v := buildinfo.Get()
	log.Info("meridian starting", "version", v.Version, "commit", v.Commit, "roles", fmt.Sprint(cfg.Roles), "pid", os.Getpid())

	if err := roles.Prepare(cfg); err != nil {
		log.Error("startup failed", "err", err)
		return ExitError
	}
	svcs, err := roles.Build(cfg, log)
	if err != nil {
		log.Error("startup failed", "err", err)
		return ExitError
	}

	if handleSignals && len(a.Signals) > 0 {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, a.Signals...)
		defer stop()
		// After the first signal restore default handling, so a second
		// signal terminates immediately if graceful shutdown hangs.
		go func() { <-ctx.Done(); stop() }()
	}

	g := &lifecycle.Group{Logger: log, ShutdownTimeout: time.Duration(cfg.ShutdownTimeout)}
	if err := g.Run(ctx, svcs...); err != nil {
		log.Error("meridian stopped with errors", "err", err)
		return ExitError
	}
	log.Info("meridian stopped")
	return ExitOK
}

// EnvEnrollToken supplies the invitation token without putting it on the
// command line.
const EnvEnrollToken = "MERIDIAN_ENROLL_TOKEN"

func (a *App) cmdEnroll(ctx context.Context, args []string) int {
	fs := a.newFlags("enroll")
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	var rl roleList
	fs.Var(&rl, "role", "override roles (repeatable or comma-separated)")
	token := fs.String("token", "", "invitation token (or $"+EnvEnrollToken+", or --token-file)")
	tokenFile := fs.String("token-file", "", "read the invitation token from this file")
	name := fs.String("name", "", "node name shown in the console (default: hostname)")
	hostname := fs.String("hostname", "", "hostname to report (default: this host's name)")
	force := fs.Bool("force", false, "discard an existing node identity and enroll with a new key")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	cfg, err := config.Load(*path, rl)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return ExitConfig
	}
	var nodeRoles []apiv1.Role
	for _, r := range cfg.Roles {
		if r != apiv1.RoleController {
			nodeRoles = append(nodeRoles, r)
		}
	}
	if len(nodeRoles) == 0 {
		fmt.Fprintln(a.Stderr, "meridian enroll: configuration has no node role (agent, lookup or edge)")
		return ExitConfig
	}
	tok := strings.TrimSpace(*token)
	if tok == "" && *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			fmt.Fprintf(a.Stderr, "meridian enroll: %v\n", err)
			return ExitUsage
		}
		tok = strings.TrimSpace(string(b))
	}
	if tok == "" {
		tok = strings.TrimSpace(os.Getenv(EnvEnrollToken))
	}
	if tok == "" {
		fmt.Fprintln(a.Stderr, "meridian enroll: an invitation token is required (--token, --token-file or $"+EnvEnrollToken+")")
		return ExitUsage
	}
	if agent.ControllerURL(cfg) == "" {
		fmt.Fprintln(a.Stderr, "meridian enroll: set controller_url (or controller.node_listen when the controller runs in this process)")
		return ExitConfig
	}
	host := *hostname
	if host == "" {
		if host, err = os.Hostname(); err != nil {
			fmt.Fprintf(a.Stderr, "meridian enroll: %v (pass --hostname)\n", err)
			return ExitError
		}
	}
	if err := roles.Prepare(cfg); err != nil {
		fmt.Fprintf(a.Stderr, "meridian enroll: %v\n", err)
		return ExitError
	}
	code := a.enroll(ctx, cfg, *force, tok, enroll.EnrollInfo{
		Hostname: host, Name: *name, Roles: nodeRoles, Version: buildinfo.Version(),
		Platform: apiv1.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH},
	})
	// Run as root, the node directory must still belong to the service
	// user (the data directory owner), success or not.
	if err := matchDataOwner(filepath.Join(cfg.DataDir, roles.NodeDir), cfg.DataDir); err != nil {
		fmt.Fprintf(a.Stderr, "meridian enroll: node directory owner: %v\n", err)
		return ExitError
	}
	return code
}

func (a *App) enroll(ctx context.Context, cfg *config.Config, force bool, tok string, info enroll.EnrollInfo) int {
	c := agent.Enrollment(cfg, newLogger(a.Stderr, cfg.Log))
	if force {
		if err := c.Reset(); err != nil {
			fmt.Fprintf(a.Stderr, "meridian enroll: %v\n", err)
			return ExitError
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	e, err := c.Enroll(ctx, tok, info)
	if err != nil {
		fmt.Fprintf(a.Stderr, "meridian enroll: %v\n", err)
		return ExitError
	}
	fmt.Fprintf(a.Stdout, "Enrolled as %s (membership %s, delivery %s).\n", e.NodeID, e.Membership, e.Delivery)
	fmt.Fprintf(a.Stdout, "Node key fingerprint: %s\n", e.Fingerprint)
	fmt.Fprintln(a.Stdout, "An operator must confirm this fingerprint when approving the node. Delivery stays held until an operator releases it.")
	fmt.Fprintln(a.Stdout, "Start (or restart) `meridian run` on this host; it collects the certificate once the node is approved.")
	return ExitOK
}

func newLogger(w io.Writer, c config.Log) *slog.Logger {
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(c.Level))
	opts := &slog.HandlerOptions{Level: lvl}
	if c.Format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

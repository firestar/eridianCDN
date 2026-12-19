package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpmodules"
	"eridian/internal/mcpserver"
)

// mcpModules are the tool modules served by `eridian mcp`. Feature
// packages (fleet, delivery, guide: cards MCP6-MCP8) add theirs to
// internal/mcpmodules, which the controller's remote endpoint (card MCP5)
// serves too; the core tools are always present.
var mcpModules = mcpmodules.All()

// cmdMCP runs `eridian mcp stdio`.
func (a *App) cmdMCP(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] != "stdio" {
		fmt.Fprintln(a.Stderr, "eridian mcp: want stdio (eridian mcp stdio [--url URL] [--credential-file FILE] [--ca-file FILE])")
		return ExitUsage
	}
	fs := a.newFlags("mcp stdio")
	url := fs.String("url", "", "controller console/API base URL (https, or http to this host); else $"+mcpserver.EnvAPIURL)
	credFile := fs.String("credential-file", "", "file holding the API credential (chmod 600); else $"+mcpserver.EnvCredentialFile+" or $"+mcpserver.EnvCredential)
	caFile := fs.String("ca-file", "", "PEM bundle replacing the system roots for the controller's TLS certificate; else $"+mcpserver.EnvCAFile)
	level := fs.String("log-level", "info", "stderr log level: debug, info, warn, error")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	var lv slog.Level
	if err := lv.UnmarshalText([]byte(*level)); err != nil {
		fmt.Fprintf(a.Stderr, "eridian mcp stdio: bad --log-level %q\n", *level)
		return ExitUsage
	}
	in := a.Stdin
	if in == nil {
		in = os.Stdin
	}
	// stdout carries the protocol; diagnostics go to stderr only.
	log := slog.New(slog.NewTextHandler(a.Stderr, &slog.HandlerOptions{Level: lv}))
	getenv := a.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	opts := mcpserver.StdioOptions{URL: *url, CredentialFile: *credFile, CAFile: *caFile, Getenv: getenv,
		In: in, Out: a.Stdout, Log: log, Modules: mcpModules}
	if a.Getenv == nil {
		// Read once, then keep the secret out of anything this process
		// might start.
		opts.Getenv = snapshotEnv(getenv)
		_ = os.Unsetenv(mcpserver.EnvCredential)
	}
	if len(a.Signals) > 0 {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, a.Signals...)
		defer stop()
	}
	if err := mcpserver.RunStdio(ctx, opts); err != nil {
		fmt.Fprintf(a.Stderr, "eridian mcp stdio: %s\n", apiv1.Envelope(err).Error.Message)
		if apiv1.CodeOf(err) == apiv1.CodeInvalidArgument || apiv1.CodeOf(err) == apiv1.CodeFailedPrecondition {
			return ExitConfig
		}
		return ExitError
	}
	return ExitOK
}

// snapshotEnv captures the MCP variables before the credential variable
// is unset.
func snapshotEnv(get func(string) string) func(string) string {
	vals := map[string]string{}
	for _, k := range []string{mcpserver.EnvAPIURL, mcpserver.EnvCredential, mcpserver.EnvCredentialFile, mcpserver.EnvCAFile} {
		vals[k] = strings.TrimSpace(get(k))
	}
	return func(k string) string { return vals[k] }
}

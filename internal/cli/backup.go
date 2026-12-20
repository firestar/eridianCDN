package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	apiv1 "eridian/api/v1"
	"eridian/internal/backup"
	"eridian/internal/config"
)

func (a *App) printJSON(v any) {
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// cmdBackup implements `eridian backup create|verify|restore`.
func (a *App) cmdBackup(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(a.Stderr, "eridian backup: want create, verify or restore")
		return ExitUsage
	}
	switch args[0] {
	case "create":
		return a.cmdBackupCreate(ctx, args[1:])
	case "verify":
		return a.cmdBackupVerify(ctx, args[1:])
	case "restore":
		return a.cmdBackupRestore(ctx, args[1:])
	}
	fmt.Fprintf(a.Stderr, "eridian backup: unknown subcommand %q\n", args[0])
	return ExitUsage
}

func (a *App) passphrase(file string) (string, bool) {
	p, err := backup.ReadPassphrase(file)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return "", false
	}
	return p, true
}

func (a *App) controllerConfig(path string) (*config.Config, int) {
	cfg, err := config.Load(path, nil)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return nil, ExitConfig
	}
	if cfg.Controller == nil {
		fmt.Fprintln(a.Stderr, "configuration has no controller role")
		return nil, ExitConfig
	}
	return cfg, ExitOK
}

func (a *App) cmdBackupCreate(ctx context.Context, args []string) int {
	fs := a.newFlags("backup create")
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	out := fs.String("out", "", "archive to write (e.g. eridian-backup.mbak); never overwritten")
	passFile := fs.String("passphrase-file", "", "file holding the passphrase that protects the CA key (else $"+backup.EnvPassphrase+")")
	noKeys := fs.Bool("no-keys", false, "leave the CA private key out (restorable only onto the same controller)")
	asJSON := fs.Bool("json", false, "print the manifest as JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || *out == "" {
		if *out == "" {
			fmt.Fprintln(a.Stderr, "eridian backup create: --out is required")
		}
		return ExitUsage
	}
	cfg, code := a.controllerConfig(*path)
	if cfg == nil {
		return code
	}
	pass, ok := a.passphrase(*passFile)
	if !ok {
		return ExitUsage
	}
	m, err := backup.CreateFile(ctx, *out, backup.CreateOptions{DataDir: cfg.DataDir, Passphrase: pass, NoKeys: *noKeys})
	if err != nil {
		fmt.Fprintf(a.Stderr, "eridian backup create: %v\n", err)
		if apiv1.CodeOf(err) == apiv1.CodeInvalidArgument {
			return ExitUsage
		}
		return ExitError
	}
	if *asJSON {
		a.printJSON(m)
		return ExitOK
	}
	keys := "CA key encrypted with the passphrase"
	switch {
	case m.ClusterCA == "":
		keys = "no cluster CA yet"
	case m.Keys == nil:
		keys = "CA key NOT included"
	}
	fmt.Fprintf(a.Stdout, "Wrote %s (schema %d, %s, cluster CA %s).\n", *out, m.SchemaVersion, keys, orNone(m.ClusterCA))
	fmt.Fprintln(a.Stdout, "Store it off this host. Without the passphrase the CA key cannot be recovered.")
	return ExitOK
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func (a *App) printReport(w io.Writer, r *backup.Report) {
	if r == nil {
		return
	}
	if r.Manifest.Schema != "" {
		fmt.Fprintf(w, "Backup %s: %s, created %s by eridian %s, schema %d.\n", r.Archive, r.Manifest.Kind,
			r.Manifest.CreatedAt.Format("2006-01-02 15:04:05Z07:00"), r.Manifest.EridianVersion, r.Manifest.SchemaVersion)
	}
	for _, c := range r.Checks {
		mark := "ok  "
		if !c.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(w, "  %s %-15s %s\n", mark, c.Name, c.Detail)
	}
}

func (a *App) cmdBackupVerify(ctx context.Context, args []string) int {
	fs := a.newFlags("backup verify")
	in := fs.String("in", "", "archive to check")
	passFile := fs.String("passphrase-file", "", "also check the CA key decrypts (else $"+backup.EnvPassphrase+")")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || *in == "" {
		if *in == "" {
			fmt.Fprintln(a.Stderr, "eridian backup verify: --in is required")
		}
		return ExitUsage
	}
	pass, ok := a.passphrase(*passFile)
	if !ok {
		return ExitUsage
	}
	r, err := backup.Verify(ctx, *in, backup.VerifyOptions{Passphrase: pass})
	if *asJSON && r != nil {
		a.printJSON(r)
	} else {
		a.printReport(a.Stdout, r)
	}
	if err != nil {
		fmt.Fprintf(a.Stderr, "eridian backup verify: %v\n", err)
		return ExitError
	}
	if !*asJSON {
		fmt.Fprintln(a.Stdout, "Backup is valid and restorable by this build.")
	}
	return ExitOK
}

func (a *App) cmdBackupRestore(ctx context.Context, args []string) int {
	fs := a.newFlags("backup restore")
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	in := fs.String("in", "", "archive to restore")
	passFile := fs.String("passphrase-file", "", "passphrase for the CA key (else $"+backup.EnvPassphrase+")")
	force := fs.Bool("force", false, "replace existing controller state (it is moved aside, not deleted)")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || *in == "" {
		if *in == "" {
			fmt.Fprintln(a.Stderr, "eridian backup restore: --in is required")
		}
		return ExitUsage
	}
	cfg, code := a.controllerConfig(*path)
	if cfg == nil {
		return code
	}
	pass, ok := a.passphrase(*passFile)
	if !ok {
		return ExitUsage
	}
	res, err := backup.Restore(ctx, *in, backup.RestoreOptions{DataDir: cfg.DataDir, Passphrase: pass, Force: *force,
		Logger: newLogger(a.Stderr, cfg.Log)})
	if *asJSON && res != nil {
		a.printJSON(res)
	} else if res != nil {
		a.printReport(a.Stdout, res.Report)
	}
	if err != nil {
		fmt.Fprintf(a.Stderr, "eridian backup restore: %v\n", err)
		switch apiv1.CodeOf(err) {
		case apiv1.CodeInvalidArgument, apiv1.CodeAlreadyExists:
			return ExitUsage
		}
		return ExitError
	}
	if !*asJSON {
		fmt.Fprintf(a.Stdout, "Restored controller state into %s.\n", res.ControllerDir)
		for _, n := range res.Notes {
			fmt.Fprintln(a.Stdout, "  - "+n)
		}
		fmt.Fprintln(a.Stdout, "Start the controller (systemctl start eridian) to resume.")
	}
	return ExitOK
}

// cmdUpgrade implements `eridian upgrade check`.
func (a *App) cmdUpgrade(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprintln(a.Stderr, "eridian upgrade: want check")
		return ExitUsage
	}
	fs := a.newFlags("upgrade check")
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	cfg, err := config.Load(*path, nil)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return ExitConfig
	}
	res := backup.CheckUpgrade(ctx, cfg.DataDir, cfg.Roles)
	if *asJSON {
		a.printJSON(res)
	} else {
		fmt.Fprintf(a.Stdout, "eridian %s (api %s), data directory %s\n", res.Version, res.APIVersion, res.DataDir)
		if c := res.Controller; c != nil {
			if c.Present {
				fmt.Fprintf(a.Stdout, "  controller database: schema %d, this build supports %d, integrity %s\n", c.SchemaVersion, c.SupportedVersion, c.Integrity)
			}
			if c.ClusterCA != "" {
				fmt.Fprintf(a.Stdout, "  cluster CA: %s\n", c.ClusterCA)
			}
		}
		if n := res.Node; n != nil {
			fmt.Fprintf(a.Stdout, "  node: enrolled=%t %s membership=%s index schema %d (supports %d)\n", n.Enrolled, n.NodeID, orNone(string(n.Membership)), n.IndexVersion, n.SupportedIndexVersion)
			if n.TransferStatePresent {
				fmt.Fprintf(a.Stdout, "  node replication state: schema %d (supports %d)\n", n.TransferStateVersion, n.SupportedTransferStateVersion)
			}
			for _, c := range n.TransferStateCopies {
				fmt.Fprintf(a.Stdout, "  node replication state pre-upgrade copy: %s\n", c)
			}
		}
		for _, n := range res.Notes {
			fmt.Fprintln(a.Stdout, "  note: "+n)
		}
		for _, p := range res.Problems {
			fmt.Fprintln(a.Stdout, "  PROBLEM: "+p)
		}
		if res.Compatible {
			fmt.Fprintln(a.Stdout, "Compatible: this build can run on this data directory.")
		} else {
			fmt.Fprintln(a.Stdout, "NOT compatible: fix the problems above or restore a backup before starting this build.")
		}
	}
	if !res.Compatible {
		return ExitError
	}
	return ExitOK
}

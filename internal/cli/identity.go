package cli

import (
	"fmt"

	apiv1 "meridian/api/v1"
	"meridian/internal/config"
	"meridian/internal/roles"
	"meridian/internal/roles/agent"
)

// cmdIdentity prints the node key fingerprint, creating the key when the
// node has none yet. Operators pin it as the host_key of an "agent"
// remote_enroll target before the controller pushes an invitation.
func (a *App) cmdIdentity(args []string) int {
	fs := a.newFlags("identity")
	path := fs.String("config", DefaultConfigPath(), "configuration file")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	cfg, err := config.Load(*path, nil)
	if err != nil {
		fmt.Fprintln(a.Stderr, err)
		return ExitConfig
	}
	if !(cfg.Has(apiv1.RoleAgent) || cfg.Has(apiv1.RoleLookup) || cfg.Has(apiv1.RoleEdge)) {
		fmt.Fprintln(a.Stderr, "meridian identity: configuration has no node role (agent, lookup or edge)")
		return ExitConfig
	}
	if err := roles.Prepare(cfg); err != nil {
		fmt.Fprintf(a.Stderr, "meridian identity: %v\n", err)
		return ExitError
	}
	c := agent.Enrollment(cfg, newLogger(a.Stderr, cfg.Log))
	fp, err := c.EnsureKey()
	if err != nil {
		fmt.Fprintf(a.Stderr, "meridian identity: %v\n", err)
		return ExitError
	}
	fmt.Fprintln(a.Stdout, fp)
	if st, ok := c.State(); ok {
		fmt.Fprintf(a.Stderr, "Enrolled as %s (membership %s).\n", st.NodeID, st.Membership)
	}
	return ExitOK
}

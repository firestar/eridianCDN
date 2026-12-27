package roles

import (
	"log/slog"
	"os"
	"path/filepath"

	"eridian/internal/cloud"
)

// hostFirewallMarker is the rules file the first-boot data writes on
// servers whose only inbound filter is Eridian's own firewall (card B11).
var hostFirewallMarker = filepath.Join(cloud.HostFirewallDir, "rules.nft")

// hostFirewallFlag returns the nameserver engine's HostFirewall hook: on
// servers with Eridian's host firewall it writes "on" or "off" to flag
// (atomically, in the node's own data directory); the root-only path unit
// eridian-hostfw-dns.path then opens or closes port 53. The node service
// gets no firewall right: the file is all it can change. Elsewhere it
// does nothing.
func hostFirewallFlag(flag string, log *slog.Logger) func(on bool) {
	return func(on bool) {
		if _, err := os.Stat(hostFirewallMarker); err != nil {
			return
		}
		v := "off\n"
		if on {
			v = "on\n"
		}
		tmp := flag + ".tmp"
		if err := os.WriteFile(tmp, []byte(v), 0o644); err != nil {
			log.Warn("host firewall: cannot write the nameserver switch; port 53 does not follow it", "file", flag, "err", err)
			return
		}
		if err := os.Rename(tmp, flag); err != nil {
			_ = os.Remove(tmp)
			log.Warn("host firewall: cannot write the nameserver switch; port 53 does not follow it", "file", flag, "err", err)
			return
		}
		log.Info("host firewall: nameserver switch written for port 53", "on", on)
	}
}

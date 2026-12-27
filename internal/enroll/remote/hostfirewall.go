package remote

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Host firewalls on new cloud servers (card B8). Some provider images
// ship with a host firewall on: Vultr's Ubuntu images enable ufw with
// only SSH allowed, so the node control listener (7405) and the role
// ports stay dropped even though the provider firewall the adapter made
// allows them, and the controller can never enroll the server (found on a
// real Vultr server; the mocks have no host firewall). After installing,
// the cloud installer opens the control port and the role ports in ufw
// or firewalld when one is active. The provider firewall stays the gate:
// it limits the control port to the controller's egress addresses.
// Nameserver port 53 (B8 follow-up, B9). UDP and TCP 53 are opened in the
// host firewall at install too, whatever the nameserver switch says, and
// never closed there; the provider firewall is the gate that follows the
// switch (every adapter implements cloud.NameserverFirewall and opens 53
// only while the switch is on; off closes it there, cloud.SyncNameservers).
// While the switch is off nothing listens on 53 on the server either (the
// nameserver engine binds only when enabled), so off is closed twice
// over. Options weighed (B9):
//
//   - open 53 in the host firewall at install, provider firewall as the
//     gate (chosen): no new privilege anywhere, works the same for ufw,
//     firewalld and none;
//   - a narrow privileged helper on the node (sudoers rule or a root
//     systemd unit the node service triggers): a new root-run path the
//     node service can reach, two firewall front ends to drive, and a
//     compromised node could still flip it; rejected;
//   - giving the node service CAP_NET_ADMIN or firewall rights: broad
//     rights over all host networking; rejected;
//   - keeping the bootstrap SSH access to follow the switch later: a
//     standing root credential on every server; rejected.
//
// The node service runs as user eridian with CAP_NET_BIND_SERVICE only,
// and the bootstrap credential is revoked after enrollment. Every cloud
// server Eridian creates has a provider firewall (no provision skips it);
// a server whose provider firewall was removed by hand would have 53
// reachable while the switch is on, and nothing answering while it is
// off. Servers enrolled without the cloud installer are not touched.
// Servers installed before 1.4.0 have no CloudServer.HostFirewall: the
// controller then shows cloud.HostFirewallProblem with the exact command
// while their switch is on, until its port check gets answers.

// rolePortNumbers are the role listener ports (config example).
var rolePortNumbers = map[apiv1.Role]int{apiv1.RoleAgent: 7401, apiv1.RoleLookup: 7402, apiv1.RoleEdge: 7403}

// hostFirewallPorts are the TCP ports a cloud server with roles listens
// on for the controller and its peers: the control listener's and each
// role port (cloud.PortRoles).
func hostFirewallPorts(controlListen string, roles []apiv1.Role) []int {
	var out []int
	if _, p, err := net.SplitHostPort(controlListen); err == nil {
		if n, err := strconv.Atoi(p); err == nil && validPort(n) {
			out = append(out, n)
		}
	}
	for _, r := range cloud.PortRoles(roles) {
		if p, ok := rolePortNumbers[r]; ok && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// hostFirewallLinux opens ports in an active ufw or firewalld (runtime
// and permanent). It changes nothing when neither is active and always
// prints "opened" with what it did; failures of single rules are
// reported, not fatal (the controller's dial then says what is missing).
func hostFirewallLinux(ports []int) string {
	ps := make([]string, len(ports))
	for i, p := range ports {
		ps[i] = strconv.Itoa(p)
	}
	ns := strconv.Itoa(apiv1.NameserverPort)
	return `# eridian:host-firewall
set -u
ports="` + strings.Join(ps, " ") + `"
rules=""
for p in $ports; do rules="$rules $p/tcp"; done
rules="$rules ` + ns + `/udp ` + ns + `/tcp"
did=
# Card B11: a server the provider cannot filter carries Eridian's own
# nftables rules from the first-boot data; they must be loaded, else the
# server is not used.
if [ -f ` + cloud.HostFirewallDir + `/rules.nft ]; then
	if /bin/sh ` + cloud.HostFirewallDir + `/apply >/dev/null 2>&1 && nft list table inet ` + cloud.HostFirewallTable + ` >/dev/null 2>&1; then
		did=" ` + apiv1.HostFirewallEridian + `"
	else
		echo "the server's own firewall (nftables table inet ` + cloud.HostFirewallTable + `) is not loaded" >&2
		echo "hostfw:failed"
		exit 3
	fi
fi
if command -v ufw >/dev/null 2>&1; then
	case "$(ufw status 2>/dev/null)" in
	*"Status: active"*)
		for r in $rules; do ufw allow "$r" comment eridian >/dev/null 2>&1 || ufw allow "$r" >/dev/null 2>&1 || echo "ufw allow $r failed" >&2; done
		did="$did ufw" ;;
	esac
fi
if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
	for r in $rules; do
		firewall-cmd -q --permanent --add-port="$r" || echo "firewall-cmd --permanent $r failed" >&2
		firewall-cmd -q --add-port="$r" || echo "firewall-cmd $r failed" >&2
	done
	did="$did firewalld"
fi
echo "opened:${did:- none}"
`
}

// openHostFirewall runs hostFirewallLinux over the bootstrap credential.
func (c *CloudInstaller) openHostFirewall(ctx context.Context, req cloud.InstallRequest) (string, error) {
	ports := hostFirewallPorts(req.ControlListen, req.Roles)
	if len(ports) == 0 {
		return "", nil
	}
	s := c.session(req.Target, &req)
	cl, err := (&sshDriver{dial: c.dial}).connect(ctx, s)
	if err != nil {
		return "", asCloudError(err, req.Target.HostKey)
	}
	defer cl.Close()
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	so, se, code, err := sshExec(rctx, cl, "sudo -n sh -s", strings.NewReader(hostFirewallLinux(ports)))
	if err != nil {
		return "", err
	}
	if strings.Contains(so, "hostfw:failed") {
		return "", cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"the server's own firewall is not loaded (%s); it is the only filter of this server, so the server is not used", lastLine(se)))
	}
	if code != 0 || !strings.Contains(so, "opened:") {
		return "", apiv1.Errorf(apiv1.CodeUnavailable, "opening the host firewall failed (exit %d): %s", code, lastLine(se))
	}
	_, did, _ := strings.Cut(strings.TrimSpace(so), "opened:")
	if se = strings.TrimSpace(se); se != "" {
		c.log().Warn("host firewall rules partly failed", "server", req.Name, "detail", lastLine(se))
	}
	return strings.TrimSpace(did), nil
}

// hostFirewallStep describes the host firewall result for Progress.
func hostFirewallStep(ports []int, did string) string {
	if did == "" || did == "none" {
		return "no host firewall active"
	}
	if strings.Contains(did, apiv1.HostFirewallEridian) {
		return fmt.Sprintf("Eridian's own firewall (nftables) is loaded and is this server's only inbound filter: TCP %s as planned, UDP/TCP %d only while the nameserver switch is on",
			strings.Trim(strings.ReplaceAll(fmt.Sprint(ports), " ", ", "), "[]"), apiv1.NameserverPort)
	}
	return fmt.Sprintf("opened TCP %s and UDP/TCP %d (nameserver; the provider firewall opens it only while the switch is on) in the host firewall (%s)",
		strings.Trim(strings.ReplaceAll(fmt.Sprint(ports), " ", ", "), "[]"), apiv1.NameserverPort, did)
}

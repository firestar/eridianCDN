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
	return `# eridian:host-firewall
set -u
ports="` + strings.Join(ps, " ") + `"
did=
if command -v ufw >/dev/null 2>&1; then
	case "$(ufw status 2>/dev/null)" in
	*"Status: active"*)
		for p in $ports; do ufw allow "$p/tcp" comment eridian >/dev/null 2>&1 || ufw allow "$p/tcp" >/dev/null 2>&1 || echo "ufw allow $p/tcp failed" >&2; done
		did="$did ufw" ;;
	esac
fi
if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
	for p in $ports; do
		firewall-cmd -q --permanent --add-port="$p/tcp" || echo "firewall-cmd --permanent $p/tcp failed" >&2
		firewall-cmd -q --add-port="$p/tcp" || echo "firewall-cmd $p/tcp failed" >&2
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
	return fmt.Sprintf("opened TCP %s in the host firewall (%s)", strings.Trim(strings.ReplaceAll(fmt.Sprint(ports), " ", ", "), "[]"), did)
}

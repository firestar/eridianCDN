package cloud

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
)

// Host firewall from the first-boot data (card B11). Some projects give
// Eridian no provider firewall: an OVHcloud project whose security group
// quota is 0 (seen on a real CA project, all regions) can only attach the
// project's default group, which allows all inbound traffic and which
// Eridian never changes. Such servers get the same inbound plan as the
// provider firewall would hold, in nftables on the server itself:
//
//   - cloud-init bootcmd (init stage: right after the network is up, before
//     the user-data script, the package or the node service; sshd may
//     already listen, Ubuntu socket-activates it) writes /etc/eridian-hostfw and loads
//     table inet eridian: inbound policy drop for IPv4 and IPv6; loopback,
//     established and related, the ICMP/ICMPv6 types the network needs
//     (neighbour discovery, router adverts, packet too big, unreachable,
//     time exceeded, parameter problem, echo), DHCPv4 and DHCPv6 replies;
//     SSH and the node control port only from the controller's egress
//     addresses; the role ports and, for edges that asked, 80/443 from
//     anywhere; UDP and TCP 53 only while the nameserver switch is on;
//   - the unit eridian-hostfw.service loads the same rules on every later
//     boot before the network (DefaultDependencies=no, Before=
//     network-pre.target and ssh); bootcmd runs again each boot too;
//   - if the rules cannot be loaded (no nft, a refused rule) the server is
//     not used: sshd is stopped and masked and the server powers off
//     (unit FailureAction=poweroff on later boots), so the controller
//     never connects and the engine deletes it ("stopped before the
//     controller could install it");
//   - port 53 follows the switch without giving the node service any
//     firewall right: the nameserver engine writes "on" or "off" to
//     HostFirewallDNSFlag (inside its own data directory), and the
//     root-only path unit eridian-hostfw-dns.path runs
//     /etc/eridian-hostfw/apply dns, which only adds port 53 to, or
//     empties, the set dns_ports. The worst a compromised node service can
//     do with it is open or close port 53, where it already may listen.
//
// Weaker than a provider firewall: packets reach the server before they
// are filtered, root on the server can stop the rules, and between DHCP
// and bootcmd at first boot nothing filters (sshd may already listen
// there: key-only, no password, no key installed yet; nothing else
// listens on the supported images until the controller installs).

// HostFirewallDir holds the rules and the apply script on the server.
const HostFirewallDir = "/etc/eridian-hostfw"

// HostFirewallDNSFlag is the file the node service writes ("on"/"off")
// for the root-only unit that opens and closes port 53 (package data
// directory /var/lib/eridian, node directory "node").
const HostFirewallDNSFlag = "/var/lib/eridian/node/hostfw-dns"

// HostFirewallTable is the nftables table (family inet).
const HostFirewallTable = "eridian"

// HostFirewall is the inbound plan a server gets in its own firewall.
type HostFirewall struct {
	// ControlPorts (SSH and the node control port) accept only
	// ControlSources (the controller's egress CIDRs, IPv4 and IPv6).
	ControlPorts   []int
	ControlSources []string
	// PublicTCP are open to everyone (role ports, 80/443 for edges).
	PublicTCP []int
}

func (h *HostFirewall) check() error {
	if len(h.ControlPorts) == 0 || len(h.ControlSources) == 0 {
		return Permanent(apiv1.NewError(apiv1.CodeInternal, "host firewall: controller access is missing"))
	}
	for _, p := range append(slices.Clone(h.ControlPorts), h.PublicTCP...) {
		if p < 1 || p > 65535 || p == apiv1.NameserverPort {
			return Permanent(apiv1.Errorf(apiv1.CodeInternal, "host firewall: port %d cannot be planned", p))
		}
	}
	for _, s := range h.ControlSources {
		if _, err := netip.ParsePrefix(s); err != nil {
			return Permanent(apiv1.Errorf(apiv1.CodeInternal, "host firewall: source %q is not a CIDR", s))
		}
	}
	return nil
}

func portList(ps []int) string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = strconv.Itoa(p)
	}
	return strings.Join(s, ", ")
}

// HostFirewallRules renders the nftables ruleset (one atomic nft -f: the
// table is replaced as a whole, the dns_ports set starts empty).
func HostFirewallRules(h HostFirewall) (string, error) {
	if err := h.check(); err != nil {
		return "", err
	}
	var v4, v6 []string
	for _, s := range h.ControlSources {
		pfx := netip.MustParsePrefix(s).Masked()
		if pfx.Addr().Is4() {
			v4 = append(v4, pfx.String())
		} else {
			v6 = append(v6, pfx.String())
		}
	}
	set := func(name, typ string, elems []string) string {
		e := ""
		if len(elems) > 0 {
			e = " elements = { " + strings.Join(elems, ", ") + " }"
		}
		return fmt.Sprintf("\tset %s { type %s; flags interval;%s }\n", name, typ, e)
	}
	var sb strings.Builder
	sb.WriteString("# eridian:host-firewall (generated by the Eridian controller; the only inbound filter of this server)\n")
	fmt.Fprintf(&sb, "add table inet %[1]s\ndelete table inet %[1]s\ntable inet %[1]s {\n", HostFirewallTable)
	sb.WriteString(set("ctl4", "ipv4_addr", v4))
	sb.WriteString(set("ctl6", "ipv6_addr", v6))
	sb.WriteString("\tset dns_ports { type inet_service; }\n")
	sb.WriteString("\tchain input {\n\t\ttype filter hook input priority filter - 10; policy drop;\n")
	sb.WriteString("\t\tiif \"lo\" accept\n")
	sb.WriteString("\t\tct state established,related accept\n")
	sb.WriteString("\t\tct state invalid drop\n")
	sb.WriteString("\t\tmeta l4proto icmp icmp type { echo-request, destination-unreachable, time-exceeded, parameter-problem } accept\n")
	sb.WriteString("\t\tmeta l4proto ipv6-icmp icmpv6 type { echo-request, destination-unreachable, packet-too-big, time-exceeded, parameter-problem, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert, mld-listener-query } accept\n")
	sb.WriteString("\t\tudp sport 67 udp dport 68 accept\n")
	sb.WriteString("\t\tip6 saddr fe80::/10 udp sport 547 udp dport 546 accept\n")
	fmt.Fprintf(&sb, "\t\tip saddr @ctl4 tcp dport { %s } accept\n", portList(h.ControlPorts))
	fmt.Fprintf(&sb, "\t\tip6 saddr @ctl6 tcp dport { %s } accept\n", portList(h.ControlPorts))
	if len(h.PublicTCP) > 0 {
		fmt.Fprintf(&sb, "\t\ttcp dport { %s } accept\n", portList(h.PublicTCP))
	}
	sb.WriteString("\t\tudp dport @dns_ports accept\n\t\ttcp dport @dns_ports accept\n")
	sb.WriteString("\t}\n}\n")
	return sb.String(), nil
}

// hostFirewallApply is /etc/eridian-hostfw/apply: without an argument it
// loads the rules (and port 53 when the flag says on), with "dns" it only
// follows the flag. It exits non-zero when the table is not in place.
func hostFirewallApply() string {
	return `#!/bin/sh
# eridian:host-firewall apply (root only; run by eridian-hostfw.service, eridian-hostfw-dns.service and first boot)
set -u
PATH=/usr/sbin:/usr/bin:/sbin:/bin
dir=` + HostFirewallDir + `
flag=` + HostFirewallDNSFlag + `
dns=off
if [ -f "$flag" ] && [ ! -L "$flag" ] && [ "$(head -c 2 "$flag" 2>/dev/null)" = "on" ]; then dns=on; fi
command -v nft >/dev/null 2>&1 || { echo "eridian host firewall: nft is not installed" >&2; exit 2; }
if [ "${1:-}" != dns ]; then
	nft -f "$dir/rules.nft" || { echo "eridian host firewall: the rules did not load" >&2; exit 3; }
fi
nft list table inet ` + HostFirewallTable + ` >/dev/null 2>&1 || { echo "eridian host firewall: table inet ` + HostFirewallTable + ` is missing" >&2; exit 4; }
if [ "$dns" = on ]; then
	nft add element inet ` + HostFirewallTable + ` dns_ports '{ 53 }' || exit 5
else
	nft flush set inet ` + HostFirewallTable + ` dns_ports || exit 5
fi
echo "eridian host firewall: loaded (port 53 $dns)"
`
}

var hostFirewallUnits = map[string]string{
	"eridian-hostfw.service": `[Unit]
Description=Eridian host firewall (the only inbound filter of this server)
DefaultDependencies=no
After=local-fs.target
Before=network-pre.target ssh.socket ssh.service sshd.service eridian.service
Wants=network-pre.target
FailureAction=poweroff

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh ` + HostFirewallDir + `/apply

[Install]
WantedBy=sysinit.target
`,
	"eridian-hostfw-dns.path": `[Unit]
Description=Eridian host firewall: follow the nameserver switch (port 53)

[Path]
PathChanged=` + HostFirewallDNSFlag + `

[Install]
WantedBy=multi-user.target
`,
	"eridian-hostfw-dns.service": `[Unit]
Description=Eridian host firewall: open or close port 53 as the nameserver switch says
Requires=eridian-hostfw.service
After=eridian-hostfw.service

[Service]
Type=oneshot
ExecStart=/bin/sh ` + HostFirewallDir + `/apply dns
`,
}

// hostFirewallBoot is the bootcmd script: write the files, load the rules,
// enable the units; on failure stop sshd and power off.
func hostFirewallBoot(rules string) string {
	var sb strings.Builder
	sb.WriteString(`set -u
umask 022
log=` + LinuxBootstrapLog + `
fail() {
	for c in /dev/ttyS0 /dev/ttyAMA0 /dev/console; do [ -w "$c" ] && echo "eridian host firewall FAILED: $*; this server is not used and powers off" >"$c" 2>/dev/null; done
	echo "eridian host firewall FAILED: $*" >>"$log"
	for u in ssh.socket ssh.service sshd.service; do systemctl stop "$u" >/dev/null 2>&1; systemctl mask "$u" >/dev/null 2>&1; done
	systemctl poweroff --no-block >/dev/null 2>&1 || poweroff -f
	exit 1
}
install -d -m 0755 ` + HostFirewallDir + `
cat >` + HostFirewallDir + `/rules.nft <<'ERIDIAN_RULES_EOF'
`)
	sb.WriteString(rules)
	sb.WriteString("ERIDIAN_RULES_EOF\ncat >" + HostFirewallDir + "/apply <<'ERIDIAN_APPLY_EOF'\n")
	sb.WriteString(hostFirewallApply())
	sb.WriteString("ERIDIAN_APPLY_EOF\nchmod 0644 " + HostFirewallDir + "/rules.nft\nchmod 0755 " + HostFirewallDir + "/apply\n")
	names := make([]string, 0, len(hostFirewallUnits))
	for n := range hostFirewallUnits {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		fmt.Fprintf(&sb, "cat >/etc/systemd/system/%s <<'ERIDIAN_UNIT_EOF'\n%sERIDIAN_UNIT_EOF\n", n, hostFirewallUnits[n])
	}
	sb.WriteString(`out=$(/bin/sh ` + HostFirewallDir + `/apply 2>&1) || fail "$out"
echo "$out" >>"$log"
for c in /dev/ttyS0 /dev/ttyAMA0 /dev/console; do [ -w "$c" ] && echo "$out" >"$c" 2>/dev/null; done
systemctl daemon-reload >/dev/null 2>&1 || true
systemctl enable eridian-hostfw.service eridian-hostfw-dns.path >/dev/null 2>&1 || fail "the host firewall units could not be enabled"
# --no-block (card B11, real OVHcloud Ubuntu 24.04): bootcmd runs inside
# cloud-init's network stage, which is ordered before sysinit.target; a
# path unit is ordered after it, so a blocking start waits for itself and
# the boot never finishes (sshd never starts).
systemctl --no-block start eridian-hostfw-dns.path >/dev/null 2>&1 || true
`)
	return sb.String()
}

// indent prefixes every line of s with pfx (YAML block scalars).
func indent(s, pfx string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = pfx + l
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// MIME boundary of the multipart first-boot data.
const userDataBoundary = "ERIDIAN-BOOTSTRAP-B11"

// hostFirewallUserData wraps the first-boot script in multipart MIME
// user data whose cloud-config part loads the host firewall in bootcmd.
func hostFirewallUserData(h HostFirewall, script string) (string, error) {
	rules, err := HostFirewallRules(h)
	if err != nil {
		return "", err
	}
	boot := hostFirewallBoot(rules)
	if strings.Contains(boot+script, userDataBoundary) {
		return "", Permanent(apiv1.NewError(apiv1.CodeInternal, "first-boot data contains the MIME boundary"))
	}
	var sb strings.Builder
	sb.WriteString("Content-Type: multipart/mixed; boundary=\"" + userDataBoundary + "\"\nMIME-Version: 1.0\n\n")
	sb.WriteString("--" + userDataBoundary + "\nContent-Type: text/cloud-config; charset=\"us-ascii\"\nMIME-Version: 1.0\n\n")
	sb.WriteString("#cloud-config\n# eridian:host-firewall: loaded in bootcmd (cloud-init init stage), before the script below runs\nbootcmd:\n  - |\n")
	// YAML indents with spaces only: tabs of the rules and scripts become spaces.
	sb.WriteString(indent(strings.ReplaceAll(boot, "\t", "  "), "    "))
	sb.WriteString("\n--" + userDataBoundary + "\nContent-Type: text/x-shellscript; charset=\"us-ascii\"\nMIME-Version: 1.0\n\n")
	sb.WriteString(script)
	sb.WriteString("\n--" + userDataBoundary + "--\n")
	return sb.String(), nil
}

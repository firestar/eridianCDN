# shellcheck shell=bash
# Sourced by host-test.sh and host-upgrade.sh (needs their fail and ok): the
# nameserver on its default :53 beside the real systemd-resolved, whose stub
# listeners hold 127.0.0.53:53 and 127.0.0.54:53. The checks run when run.sh
# mounts tools/nsdrill (ERIDIAN_NS_DRILL).
nsd=/nsd/nsdrill
ns_ip=198.51.100.10 # an address of this host that is not loopback

# ns_wanted: is the helper there? If not, the suite log says so;
# scripts/release-candidate.sh fails on this line.
ns_wanted() {
	[ -x $nsd ] && return 0
	echo "port 53 checks SKIPPED: ERIDIAN_NS_DRILL not set"
	return 1
}

# ns_sockets prints the port 53 sockets: protocol, address, process.
ns_sockets() { ss -Hlntup 'sport = :53' | awk '{print "  " $1, $5, $7}'; }
ns_indent() { awk '{print "  " $0}' "$1"; }

# ns_host gives the host that address (amd64 containers have only loopback),
# makes port 53 privileged as on real hosts (container runtimes set
# ip_unprivileged_port_start=0) and starts systemd-resolved. The arm64 guest
# runs both suites in one boot, so the interface may be there.
ns_host() {
	ip link show nsdrill0 >/dev/null 2>&1 || {
		ip link add nsdrill0 type veth peer name nsdrill1 && ip addr add $ns_ip/24 dev nsdrill0 &&
			ip link set nsdrill0 up && ip link set nsdrill1 up
	} || fail "no test interface"
	echo 1024 >/proc/sys/net/ipv4/ip_unprivileged_port_start || fail "cannot make port 53 privileged"
	systemctl start systemd-resolved || fail "systemd-resolved does not start"
	local s proto
	s=$(ns_sockets)
	for proto in udp tcp; do
		[[ $s =~ $proto\ 127\.0\.0\.53[^[:space:]]*:53\ [^[:space:]]*systemd-resolve ]] || fail "systemd-resolved holds no $proto 127.0.0.53:53: $s"
	done
	echo "$s"
	ok "real systemd-resolved holds 127.0.0.53:53 over UDP and TCP; this host is $ns_ip"
}

# ns_config writes the example configuration with every role (the
# controller and its own server in one process).
ns_config() {
	/usr/bin/eridian config example --role controller,agent,lookup,edge >/tmp/ns.json || fail "config example"
	install -m 0640 -o root -g eridian /tmp/ns.json /etc/eridian/eridian.json
}

# ns_setup <owner password>: single server, nameserver.enabled on, listen
# address left at its default, a hosted domain.
ns_setup() {
	$nsd setup --password "$1" --ip $ns_ip >/tmp/ns.out 2>&1 || { cat /tmp/ns.out; fail "nameserver setup"; }
	ok "$(cat /tmp/ns.out)"
}

# ns_unit_new: the unit allows AF_NETLINK.
ns_families() { systemctl show -p RestrictAddressFamilies --value eridian; }
ns_unit_new() { [[ " $(ns_families) " == *" AF_NETLINK "* ]]; }

# ns_has_fix <semver>: 1.5.0 or later (its candidates included), whose unit
# must allow AF_NETLINK.
ns_has_fix() { [ "$(printf '%s\n' 1.5.0 "${1%%-*}" | sort -V | head -n1)" = 1.5.0 ]; }

# ns_answers <owner password> <what>: listening, and answering on $ns_ip.
ns_answers() {
	local st
	st=$($nsd wait --password "$1" --listening=true 2>&1) || fail "$2: $st"
	$nsd query --addr $ns_ip:53 >/tmp/ns.q 2>&1 || { cat /tmp/ns.q; fail "$2: no DNS answer on $ns_ip:53"; }
	systemctl is-active -q systemd-resolved || fail "$2: systemd-resolved stopped"
	echo "  unit allows: $(ns_families)"
	echo "  $st"
	ns_indent /tmp/ns.q
	ns_sockets
	ok "$2: DNS answered over UDP and TCP on $ns_ip:53 beside systemd-resolved"
}

# ns_silent <owner password> <what>: not listening, no answer on $ns_ip.
ns_silent() {
	local st
	st=$($nsd wait --password "$1" --listening=false 2>&1) || fail "$2: $st"
	if $nsd query --addr $ns_ip:53 >/tmp/ns.q 2>&1; then cat /tmp/ns.q; fail "$2: answered on $ns_ip:53"; fi
	echo "  unit allows: $(ns_families)"
	echo "  $st"
	ns_indent /tmp/ns.q
	ns_sockets
	ok "$2: nothing answers on $ns_ip:53"
}

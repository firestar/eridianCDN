#!/bin/bash
# Runs INSIDE a throwaway container whose PID 1 is systemd (see run.sh).
# Real package manager + real systemd: install -> sandbox checks -> owner
# setup -> restart -> crash restart -> upgrade -> remove -> reinstall -> all
# roles under the sandbox -> root `eridian enroll` keeps node dir owner.
# Usage: host-test.sh rpm|deb <v1-package> <v2-package> [v2-version]
#   v2-version: what the upgraded binary must print (default 0.9.1).
set -uo pipefail
kind=$1 v1=$2 v2=$3 want2=${4:-0.9.1}
fail() {
	echo "FAIL: $*" >&2
	systemctl --no-pager status eridian 2>&1 | head -n 6 >&2
	journalctl --no-pager -u eridian -o cat 2>&1 | grep -v 'level=INFO' | tail -n 20 >&2
	exit 1
}
ok() { echo "ok: $*"; }
tok=/var/lib/eridian/controller/bootstrap-token
base=http://127.0.0.1:7400
since='' allowed=0 # journal window + restarts already caused by the test itself
statedb() { ls /var/lib/eridian/controller/*.db 2>/dev/null | head -n1; } # the controller database, whatever its file name

install_pkg() {
	case $kind in
	rpm) dnf -y -q --disablerepo='*' install "$1" ;;
	deb) DEBIAN_FRONTEND=noninteractive apt-get -y -q install "$1" ;;
	esac
}
remove_pkg() {
	case $kind in
	rpm) rpm -e eridian ;;
	deb) DEBIAN_FRONTEND=noninteractive apt-get -y -q remove eridian ;;
	esac
}
mainpid() { systemctl show -p MainPID --value eridian; }
wait_http() { # wait until /healthz answers 200
	for _ in $(seq 150); do
		[ "$(curl -s -o /dev/null -w '%{http_code}' $base/healthz)" = 200 ] && return 0
		sleep 0.2
	done
	return 1
}
wait_file() { for _ in $(seq 100); do [ -s "$1" ] && return 0; sleep 0.1; done; return 1; }
sandbox_clean() { # no seccomp kills / core dumps / failed restarts so far
	local j
	j=$(journalctl --no-pager -u eridian -o cat ${since:+--since="$since"} 2>&1)
	case $j in *SIGSYS* | *"Bad system call"* | *core-dump* | *"status=31"* | *"Failed with result"*) fail "sandbox kill in journal: $(echo "$j" | grep -Ei 'sigsys|bad system|core-dump|status=31|failed with' | head -n 5)" ;; esac
	[ "$(systemctl show -p NRestarts --value eridian)" -le "$allowed" ] || fail "service restarted by systemd"
}

for _ in $(seq 100); do
	s=$(systemctl is-system-running 2>/dev/null)
	case $s in running | degraded) break ;; esac
	sleep 0.2
done
echo "host: $(. /etc/os-release; echo "$PRETTY_NAME") $(uname -m) systemd $(systemctl --version | head -n1 | cut -d' ' -f2) state=$s"

# 1. Install with the real package manager; postinst enables and starts.
install_pkg "$v1" >/tmp/install.out 2>&1 || { cat /tmp/install.out; fail "install $v1"; }
# Older dnf5 (5.2.6 in the Fedora 41 release cloud image; 5.2.17 prints it)
# records scriptlet stdout only in /var/log/dnf5.log; accept it there.
grep -q 'Open http://127.0.0.1:7400/' /tmp/install.out ||
	{ [ "$kind" = rpm ] && grep -q '\[scriptlet\] Eridian is installed. Open http://127.0.0.1:7400/' /var/log/dnf5.log 2>/dev/null; } ||
	{ cat /tmp/install.out; fail "setup URL not printed"; }
[ "$(systemctl is-enabled eridian)" = enabled ] || fail "not enabled"
wait_http || fail "no /healthz after install"
[ "$(systemctl is-active eridian)" = active ] || fail "not active"
wait_file $tok || fail "no bootstrap token"
ok "$kind install: enabled, active, serving"

# 2. Sandbox actually applied to the running process.
pid=$(mainpid)
st=/proc/$pid/status
[ "$(stat -c %U /proc/$pid)" = eridian ] || fail "runs as $(stat -c %U /proc/$pid)"
grep -q '^NoNewPrivs:[[:space:]]*1' $st || fail "NoNewPrivs off"
grep -q '^Seccomp:[[:space:]]*2' $st || fail "no seccomp filter"
# Capabilities: none before 1.3.0; from 1.3.0 on exactly CAP_NET_BIND_SERVICE
# (bit 10 = 0x400, card D5) in every set the unit grants. v1 may be either.
caps_ok() { # status-file allowed-mask...
	local f=$1 k v m
	shift
	for k in CapEff CapPrm CapBnd; do
		v=$(awk -v k="$k:" '$1==k {print $2}' "$f")
		for m in "$@"; do [ "$v" = "$m" ] && continue 2; done
		echo "$k=$v"
		return 1
	done
}
caps_ok $st 0000000000000000 0000000000000400 || fail "unexpected capabilities: $(grep ^Cap $st | tr '\n' ' ')"
[ "$(systemctl show -p MemoryDenyWriteExecute --value eridian)" = yes ] || fail "MemoryDenyWriteExecute not active"
[ "$(systemctl show -p ProtectSystem --value eridian)" = strict ] || fail "ProtectSystem not strict"
[ -n "$(systemctl show -p SystemCallFilter --value eridian)" ] || fail "SystemCallFilter empty"
[ "$(systemctl show -p SystemCallArchitectures --value eridian)" = native ] || fail "SystemCallArchitectures not native: $(systemctl show -p SystemCallArchitectures --value eridian)"
grep -Eq ' /usr ro[, ]| / ro[, ]' /proc/$pid/mountinfo || grep -Eq ' / / ro[, ]' /proc/$pid/mountinfo || fail "ProtectSystem=strict not applied"
grep -q ' /var/lib/eridian rw' /proc/$pid/mountinfo || fail "/var/lib/eridian not writable"
# Writes outside ReadWritePaths fail inside the service's mount namespace,
# even for root; the state dir stays writable for the service user.
if nsenter -t "$pid" -m touch /etc/eridian/.probe 2>/dev/null; then rm -f /etc/eridian/.probe; fail "wrote /etc in sandbox"; fi
nsenter -t "$pid" -m setpriv --reuid=eridian --regid=eridian --init-groups touch /var/lib/eridian/.probe || fail "state dir not writable in sandbox"
rm -f /var/lib/eridian/.probe
sleep 10
[ "$(mainpid)" = "$pid" ] || fail "process replaced while idle"
sandbox_clean
ok "sandbox: uid eridian, seccomp=2, NoNewPrivs, no caps, ro system; idle 10s without kill"
# 2b. systemctl restart before setup keeps the one-time bootstrap token.
token=$(<$tok)
systemctl restart eridian || fail "restart before setup"
wait_http || fail "no /healthz after first restart"
[ "$(mainpid)" != "$pid" ] || fail "restart kept old pid"
[ "$(<$tok)" = "$token" ] || fail "bootstrap token changed on restart"
curl -s $base/api/v1/setup | grep -q '"bootstrapped":false' || fail "setup status after restart"
sandbox_clean
ok "systemctl restart keeps bootstrap token"
pid=$(mainpid)

# 3. Owner setup exercises crypto, SQLite writes and sessions under the filter.
code=$(curl -s -o /tmp/owner.json -w '%{http_code}' -H 'Content-Type: application/json' \
	-d "{\"schema\":\"eridian.owner_setup/v1\",\"bootstrap_token\":\"$(tr -d '[:space:]' <$tok)\",\"email\":\"owner@example.invalid\",\"display_name\":\"Owner\",\"password\":\"systemd host test password\"}" \
	$base/api/v1/setup/owner)
[ "${code:0:1}" = 2 ] || { cat /tmp/owner.json; fail "owner setup $code"; }
sandbox_clean
ok "owner setup succeeds in sandbox ($code)"
idfile=$(ls /var/lib/eridian/controller/ca/ca.crt)
ca=$(sha256sum "$idfile" | cut -c1-16)

# 4. systemctl restart: new process, same identity, owner persisted.
systemctl restart eridian || fail "restart"
wait_http || fail "no /healthz after restart"
[ "$(mainpid)" != "$pid" ] || fail "restart kept old pid"
[ "$(sha256sum "$idfile" | cut -c1-16)" = "$ca" ] || fail "CA changed on restart"
curl -s $base/api/v1/setup | grep -q '"bootstrapped":true' || fail "owner lost on restart"
sandbox_clean
ok "systemctl restart keeps identity and owner"

# 5. Restart=on-failure after a crash.
pid=$(mainpid)
systemctl kill -s KILL eridian
for _ in $(seq 100); do p=$(mainpid); [ "$p" != 0 ] && [ "$p" != "$pid" ] && break; sleep 0.2; done
wait_http || fail "not restarted after SIGKILL"
[ "$(systemctl show -p NRestarts --value eridian)" = 1 ] || fail "NRestarts after crash"
ok "Restart=on-failure recovers from SIGKILL"
systemctl reset-failed eridian 2>/dev/null
allowed=1; sleep 1; since=$(date '+%Y-%m-%d %H:%M:%S'); sleep 1 # deliberate kill above is not a sandbox kill
systemctl restart eridian && wait_http || fail "restart after crash"

# 6. Upgrade restarts onto the new binary and keeps state.
pid=$(mainpid)
cp /etc/eridian/eridian.json /tmp/conf.before
install_pkg "$v2" >/tmp/upgrade.out 2>&1 || { cat /tmp/upgrade.out; fail "upgrade"; }
wait_http || fail "no /healthz after upgrade"
[ "$(mainpid)" != "$pid" ] || fail "upgrade did not restart"
newver=$(/usr/bin/eridian version 2>&1 | head -n1)
case $newver in "eridian $want2 "*) ;; *) fail "binary not upgraded to $want2: $newver" ;; esac
readlink /proc/$(mainpid)/exe | grep -q '^/usr/bin/eridian$' || fail "running stale binary $(readlink /proc/$(mainpid)/exe)"
cmp -s /etc/eridian/eridian.json /tmp/conf.before || fail "upgrade changed config"
[ "$(sha256sum "$idfile" | cut -c1-16)" = "$ca" ] || fail "CA changed on upgrade"
curl -s $base/api/v1/setup | grep -q '"bootstrapped":true' || fail "owner lost on upgrade"
[ "$(systemctl is-enabled eridian)" = enabled ] || fail "upgrade disabled unit"
sandbox_clean
ok "upgrade -> $want2 restarts service, keeps config and state ($newver)"
# 6b. Card D5: the 1.3.0 unit holds CAP_NET_BIND_SERVICE and nothing else,
# and it lets user eridian bind UDP and TCP 53 under NoNewPrivileges and the
# syscall filter. A drop-in replaces only ExecStart with tools/portprobe (a
# static helper mounted at /pp when ERIDIAN_PORT_PROBE is set; the
# nameserver itself is card D1), keeping every other line of the unit.
st=/proc/$(mainpid)/status
if caps_ok $st 0000000000000400 >/dev/null; then
	# Ambient capabilities must also be inheritable (kernel rule), so every
	# set is exactly 0x400.
	for k in CapInh CapPrm CapEff CapBnd CapAmb; do
		grep -q "^$k:[[:space:]]*0000000000000400" $st || fail "$k is not exactly CAP_NET_BIND_SERVICE: $(grep "^$k" $st)"
	done
	grep -q '^NoNewPrivs:[[:space:]]*1' $st || fail "v2 NoNewPrivs off"
	grep -q '^Seccomp:[[:space:]]*2' $st || fail "v2 without seccomp filter"
	ok "v2 unit: every capability set is exactly 0x400 (CAP_NET_BIND_SERVICE), NoNewPrivs, seccomp"
else
	caps_ok $st 0000000000000000 >/dev/null || fail "v2 capabilities: $(grep ^Cap $st | tr '\n' ' ')"
	echo "note: v2 is a build before 1.3.0 (no capabilities); port 53 checks skipped"
fi
probe=$(ls /pp/portprobe 2>/dev/null)
if [ -n "$probe" ] && grep -q '^CapAmb:[[:space:]]*0000000000000400' $st; then
	install -m 0755 "$probe" /usr/local/bin/eridian-portprobe
	# Container runtimes set net.ipv4.ip_unprivileged_port_start=0 in the
	# container's network namespace, which lets anyone bind 53; real hosts
	# keep the kernel default 1024. Use the host default so the checks below
	# prove the capability is what allows the bind.
	ups=/proc/sys/net/ipv4/ip_unprivileged_port_start
	ups_was=$(cat $ups)
	echo 1024 >$ups || fail "cannot set $ups"
	setpriv --reuid=eridian --regid=eridian --init-groups /usr/local/bin/eridian-portprobe hold 127.0.0.1:53 >/tmp/noprobe.out 2>&1 &
	np=$!
	sleep 0.5
	if kill -0 $np 2>/dev/null; then kill $np; fail "user eridian binds 53 without the capability (ip_unprivileged_port_start=$(cat $ups))"; fi
	grep -q 'permission denied' /tmp/noprobe.out || fail "plain eridian process: $(cat /tmp/noprobe.out)"
	ok "without the unit, user eridian cannot bind 53 (ip_unprivileged_port_start=1024, as on real hosts)"
	dd=/run/systemd/system/eridian.service.d
	mkdir -p $dd
	probe_unit() { # extra drop-in lines
		printf '[Service]\nExecStart=\nExecStart=/usr/local/bin/eridian-portprobe serve :53\n%s\n' "$1" >$dd/zz-portprobe.conf
		systemctl daemon-reload
		systemctl reset-failed eridian 2>/dev/null
		mark=$(date '+%Y-%m-%d %H:%M:%S'); sleep 1
		systemctl restart eridian
	}
	probe_log() { journalctl --no-pager -u eridian -o cat --since="$mark" 2>&1; }

	probe_wait() { for _ in $(seq 50); do probe_log | grep -q "$1" && return 0; sleep 0.2; done; return 1; }
	probe_unit ''
	probe_wait '^listening udp' || { probe_log | tail -n 5; fail "probe did not bind 53 under the unit"; }
	pp=$(mainpid) uid=$(id -u eridian)
	log=$(probe_log)
	for want in "uid $uid" 'CapEff: 0000000000000400' 'CapBnd: 0000000000000400' 'CapAmb: 0000000000000400' 'CapPrm: 0000000000000400' 'NoNewPrivs: 1' 'Seccomp: 2'; do
		case $log in *"$want"*) ;; *) echo "$log" | tail -n 9; fail "probe under the unit: missing '$want'" ;; esac
	done
	[ "$(stat -c %U /proc/$pp)" = eridian ] || fail "probe runs as $(stat -c %U /proc/$pp)"
	for net in udp tcp; do
		out=$(/usr/local/bin/eridian-portprobe query $net 127.0.0.1:53) || fail "no $net answer on 53: $out"
	done
	ok "unit binds UDP+TCP 53 as eridian (uid $uid) with CAP_NET_BIND_SERVICE only; queries answered over UDP and TCP"
	# Port held by another program (systemd-resolved's stub address): the
	# failure names it and says what to do.
	systemctl stop eridian
	/usr/local/bin/eridian-portprobe hold 127.0.0.53:53 >/dev/null 2>&1 &
	holder=$!
	sleep 0.5
	probe_unit ''
	probe_wait 'address already in use' || { probe_log | tail -n 5; fail "no in-use error with 127.0.0.53:53 held"; }
	probe_log | grep -q 'systemd-resolved stub listener' || fail "in-use error does not name systemd-resolved: $(probe_log | grep 'in use' | head -n1)"
	probe_log | grep -q 'nameserver.listen' || fail "in-use error gives no advice"
	kill $holder; wait $holder 2>/dev/null
	ok "port 53 held by 127.0.0.53: clear error naming systemd-resolved and nameserver.listen"
	# Without the capability (a drop-in clearing it) binding fails with
	# the permission advice.
	systemctl stop eridian
	probe_unit $'AmbientCapabilities=\nCapabilityBoundingSet='
	probe_wait 'permission denied' || { probe_log | tail -n 5; fail "no permission error without the capability"; }
	probe_log | grep -q 'CAP_NET_BIND_SERVICE' || fail "permission error gives no advice"
	ok "without the capability: clear permission error naming CAP_NET_BIND_SERVICE"
	systemctl stop eridian
	rm -f $dd/zz-portprobe.conf /usr/local/bin/eridian-portprobe
	echo "$ups_was" >$ups
	systemctl daemon-reload
	systemctl reset-failed eridian 2>/dev/null
	systemctl restart eridian && wait_http || fail "restart after port 53 checks"
	allowed=$(systemctl show -p NRestarts --value eridian)
	sleep 1; since=$(date '+%Y-%m-%d %H:%M:%S'); sleep 1 # the deliberate failures above are not sandbox kills
elif [ -z "$probe" ]; then
	echo "note: ERIDIAN_PORT_PROBE not set; port 53 bind checks skipped"
fi
# 7. Remove stops/disables, retains config, state and user.
remove_pkg >/tmp/remove.out 2>&1 || { cat /tmp/remove.out; fail "remove"; }
[ ! -e /usr/bin/eridian ] || fail "binary left"
[ ! -e /usr/lib/systemd/system/eridian.service ] || fail "unit left"
systemctl is-active -q eridian && fail "still running after remove"
[ ! -e /etc/systemd/system/multi-user.target.wants/eridian.service ] || fail "enable symlink left"
cmp -s /etc/eridian/eridian.json /tmp/conf.before || fail "config changed by remove"
[ -s "$(statedb)" ] || fail "state lost"
getent passwd eridian >/dev/null || fail "user removed"
ok "remove: stopped, disabled, /etc/eridian + /var/lib/eridian + user kept"

# 8. Reinstall resumes the same cluster.
install_pkg "$v2" >/tmp/re.out 2>&1 || { cat /tmp/re.out; fail "reinstall"; }
wait_http || fail "no /healthz after reinstall"
[ "$(sha256sum "$idfile" | cut -c1-16)" = "$ca" ] || fail "CA changed on reinstall"
curl -s $base/api/v1/setup | grep -q '"bootstrapped":true' || fail "owner lost on reinstall"
ok "reinstall resumes identity"

# 9. All four roles start and stay up under the same sandbox.
systemctl stop eridian
/usr/bin/eridian config example --role controller,agent,lookup,edge >/tmp/all.json || fail "config example all roles"
install -m 0640 -o root -g eridian /tmp/all.json /etc/eridian/eridian.json
/usr/bin/eridian config validate --config /etc/eridian/eridian.json >/dev/null || fail "all-roles config invalid"
systemctl reset-failed eridian 2>/dev/null
journalctl --rotate >/dev/null 2>&1; journalctl --vacuum-time=1s >/dev/null 2>&1
systemctl restart eridian || fail "start all roles"
wait_http || fail "no /healthz with all roles"
pid=$(mainpid)
sleep 20
[ "$(mainpid)" = "$pid" ] && [ "$(systemctl is-active eridian)" = active ] || fail "all-roles process died"
j=$(journalctl --no-pager -u eridian -o cat --since="$since" 2>&1)
case $j in *SIGSYS* | *"Bad system call"* | *"operation not permitted"* | *"read-only file system"*) fail "sandbox denial with all roles: $(echo "$j" | grep -Ei 'sigsys|bad system|not permitted|read-only' | head -n 5)" ;; esac
ok "controller,agent,lookup,edge run 20s under sandbox"
# 10. `eridian enroll` run as root (sudo, remote install script) leaves the
# node directory owned by the service user, even when enrollment fails.
systemctl stop eridian
mv /var/lib/eridian/node /tmp/node.keep || fail "move node dir aside"
/usr/bin/eridian enroll --config /etc/eridian/eridian.json --token not-a-token >/tmp/enroll.out 2>&1 && fail "bogus token enrolled"
nd=/var/lib/eridian/node
[ -d $nd ] || { cat /tmp/enroll.out; fail "root enroll did not create $nd"; }
[ "$(stat -c '%U:%G %a' $nd)" = "eridian:eridian 700" ] || fail "root enroll left $nd as $(stat -c '%U:%G %a' $nd)"
[ -z "$(find $nd ! -user eridian)" ] || fail "root-owned under $nd: $(find $nd ! -user eridian | head -n 3)"
setpriv --reuid=eridian --regid=eridian --init-groups touch $nd/.probe || fail "service user cannot write $nd"
rm -rf $nd && mv /tmp/node.keep $nd || fail "restore node dir"
systemctl restart eridian && wait_http || fail "restart after root enroll"
ok "root eridian enroll leaves node dir owned by eridian"

# 11. The nameserver on its default :53 beside the real systemd-resolved:
# per-address binding needs AF_NETLINK in the unit. The unit line of 1.4.3
# (a drop-in) must fail the same check, or the check proves nothing.
if [ -x /nsd/nsdrill ]; then
	. /t/ns-lib.sh
	pw='systemd host test password'
	ns_host
	ns_setup "$pw"
	ns_answers "$pw" "packaged unit"
	dd=/run/systemd/system/eridian.service.d
	mkdir -p $dd
	printf '[Service]\nRestrictAddressFamilies=\nRestrictAddressFamilies=AF_UNIX AF_INET AF_INET6\n' >$dd/zz-old-families.conf
	systemctl daemon-reload
	systemctl restart eridian && wait_http || fail "restart with the old address families"
	ns_silent "$pw" "unit line of 1.4.3 (no AF_NETLINK)"
	rm $dd/zz-old-families.conf
	systemctl daemon-reload
	systemctl restart eridian && wait_http || fail "restart with the packaged unit"
	ns_answers "$pw" "packaged unit again"
else
	echo "note: ERIDIAN_NS_DRILL not set; nameserver beside systemd-resolved skipped"
fi

if [ "$kind" = deb ]; then
	DEBIAN_FRONTEND=noninteractive apt-get -y -q purge eridian >/dev/null 2>&1 || fail "purge"
	[ -s "$(statedb)" ] && [ -f /etc/eridian/eridian.json ] || fail "purge removed state"
	ok "purge retains state"
fi
echo "ALL PASSED ($kind)"

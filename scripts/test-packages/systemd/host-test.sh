#!/bin/bash
# Runs INSIDE a throwaway container whose PID 1 is systemd (see run.sh).
# Real package manager + real systemd: install -> sandbox checks -> owner
# setup -> restart -> crash restart -> upgrade -> remove -> reinstall -> all
# roles under the sandbox -> root `meridian enroll` keeps node dir owner.
# Usage: host-test.sh rpm|deb <v1-package> <v2-package> [v2-version]
#   v2-version: what the upgraded binary must print (default 0.9.1).
set -uo pipefail
kind=$1 v1=$2 v2=$3 want2=${4:-0.9.1}
fail() {
	echo "FAIL: $*" >&2
	systemctl --no-pager status meridian 2>&1 | head -n 6 >&2
	journalctl --no-pager -u meridian -o cat 2>&1 | grep -v 'level=INFO' | tail -n 20 >&2
	exit 1
}
ok() { echo "ok: $*"; }
tok=/var/lib/meridian/controller/bootstrap-token
base=http://127.0.0.1:7400
since='' allowed=0 # journal window + restarts already caused by the test itself

install_pkg() {
	case $kind in
	rpm) dnf -y -q --disablerepo='*' install "$1" ;;
	deb) DEBIAN_FRONTEND=noninteractive apt-get -y -q install "$1" ;;
	esac
}
remove_pkg() {
	case $kind in
	rpm) rpm -e meridian ;;
	deb) DEBIAN_FRONTEND=noninteractive apt-get -y -q remove meridian ;;
	esac
}
mainpid() { systemctl show -p MainPID --value meridian; }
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
	j=$(journalctl --no-pager -u meridian -o cat ${since:+--since="$since"} 2>&1)
	case $j in *SIGSYS* | *"Bad system call"* | *core-dump* | *"status=31"* | *"Failed with result"*) fail "sandbox kill in journal: $(echo "$j" | grep -Ei 'sigsys|bad system|core-dump|status=31|failed with' | head -n 5)" ;; esac
	[ "$(systemctl show -p NRestarts --value meridian)" -le "$allowed" ] || fail "service restarted by systemd"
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
	{ [ "$kind" = rpm ] && grep -q '\[scriptlet\] Meridian is installed. Open http://127.0.0.1:7400/' /var/log/dnf5.log 2>/dev/null; } ||
	{ cat /tmp/install.out; fail "setup URL not printed"; }
[ "$(systemctl is-enabled meridian)" = enabled ] || fail "not enabled"
wait_http || fail "no /healthz after install"
[ "$(systemctl is-active meridian)" = active ] || fail "not active"
wait_file $tok || fail "no bootstrap token"
ok "$kind install: enabled, active, serving"

# 2. Sandbox actually applied to the running process.
pid=$(mainpid)
st=/proc/$pid/status
[ "$(stat -c %U /proc/$pid)" = meridian ] || fail "runs as $(stat -c %U /proc/$pid)"
grep -q '^NoNewPrivs:[[:space:]]*1' $st || fail "NoNewPrivs off"
grep -q '^Seccomp:[[:space:]]*2' $st || fail "no seccomp filter"
grep -q '^CapEff:[[:space:]]*0000000000000000' $st || fail "has capabilities"
grep -q '^CapBnd:[[:space:]]*0000000000000000' $st || fail "bounding set not empty"
[ "$(systemctl show -p MemoryDenyWriteExecute --value meridian)" = yes ] || fail "MemoryDenyWriteExecute not active"
[ "$(systemctl show -p ProtectSystem --value meridian)" = strict ] || fail "ProtectSystem not strict"
[ -n "$(systemctl show -p SystemCallFilter --value meridian)" ] || fail "SystemCallFilter empty"
[ "$(systemctl show -p SystemCallArchitectures --value meridian)" = native ] || fail "SystemCallArchitectures not native: $(systemctl show -p SystemCallArchitectures --value meridian)"
grep -Eq ' /usr ro[, ]| / ro[, ]' /proc/$pid/mountinfo || grep -Eq ' / / ro[, ]' /proc/$pid/mountinfo || fail "ProtectSystem=strict not applied"
grep -q ' /var/lib/meridian rw' /proc/$pid/mountinfo || fail "/var/lib/meridian not writable"
# Writes outside ReadWritePaths fail inside the service's mount namespace,
# even for root; the state dir stays writable for the service user.
if nsenter -t "$pid" -m touch /etc/meridian/.probe 2>/dev/null; then rm -f /etc/meridian/.probe; fail "wrote /etc in sandbox"; fi
nsenter -t "$pid" -m setpriv --reuid=meridian --regid=meridian --init-groups touch /var/lib/meridian/.probe || fail "state dir not writable in sandbox"
rm -f /var/lib/meridian/.probe
sleep 10
[ "$(mainpid)" = "$pid" ] || fail "process replaced while idle"
sandbox_clean
ok "sandbox: uid meridian, seccomp=2, NoNewPrivs, no caps, ro system; idle 10s without kill"
# 2b. systemctl restart before setup keeps the one-time bootstrap token.
token=$(<$tok)
systemctl restart meridian || fail "restart before setup"
wait_http || fail "no /healthz after first restart"
[ "$(mainpid)" != "$pid" ] || fail "restart kept old pid"
[ "$(<$tok)" = "$token" ] || fail "bootstrap token changed on restart"
curl -s $base/api/v1/setup | grep -q '"bootstrapped":false' || fail "setup status after restart"
sandbox_clean
ok "systemctl restart keeps bootstrap token"
pid=$(mainpid)

# 3. Owner setup exercises crypto, SQLite writes and sessions under the filter.
code=$(curl -s -o /tmp/owner.json -w '%{http_code}' -H 'Content-Type: application/json' \
	-d "{\"schema\":\"meridian.owner_setup/v1\",\"bootstrap_token\":\"$(tr -d '[:space:]' <$tok)\",\"email\":\"owner@example.invalid\",\"display_name\":\"Owner\",\"password\":\"systemd host test password\"}" \
	$base/api/v1/setup/owner)
[ "${code:0:1}" = 2 ] || { cat /tmp/owner.json; fail "owner setup $code"; }
sandbox_clean
ok "owner setup succeeds in sandbox ($code)"
idfile=$(ls /var/lib/meridian/controller/ca/ca.crt)
ca=$(sha256sum "$idfile" | cut -c1-16)

# 4. systemctl restart: new process, same identity, owner persisted.
systemctl restart meridian || fail "restart"
wait_http || fail "no /healthz after restart"
[ "$(mainpid)" != "$pid" ] || fail "restart kept old pid"
[ "$(sha256sum "$idfile" | cut -c1-16)" = "$ca" ] || fail "CA changed on restart"
curl -s $base/api/v1/setup | grep -q '"bootstrapped":true' || fail "owner lost on restart"
sandbox_clean
ok "systemctl restart keeps identity and owner"

# 5. Restart=on-failure after a crash.
pid=$(mainpid)
systemctl kill -s KILL meridian
for _ in $(seq 100); do p=$(mainpid); [ "$p" != 0 ] && [ "$p" != "$pid" ] && break; sleep 0.2; done
wait_http || fail "not restarted after SIGKILL"
[ "$(systemctl show -p NRestarts --value meridian)" = 1 ] || fail "NRestarts after crash"
ok "Restart=on-failure recovers from SIGKILL"
systemctl reset-failed meridian 2>/dev/null
allowed=1; sleep 1; since=$(date '+%Y-%m-%d %H:%M:%S'); sleep 1 # deliberate kill above is not a sandbox kill
systemctl restart meridian && wait_http || fail "restart after crash"

# 6. Upgrade restarts onto the new binary and keeps state.
pid=$(mainpid)
cp /etc/meridian/meridian.json /tmp/conf.before
install_pkg "$v2" >/tmp/upgrade.out 2>&1 || { cat /tmp/upgrade.out; fail "upgrade"; }
wait_http || fail "no /healthz after upgrade"
[ "$(mainpid)" != "$pid" ] || fail "upgrade did not restart"
newver=$(/usr/bin/meridian version 2>&1 | head -n1)
case $newver in "meridian $want2 "*) ;; *) fail "binary not upgraded to $want2: $newver" ;; esac
readlink /proc/$(mainpid)/exe | grep -q '^/usr/bin/meridian$' || fail "running stale binary $(readlink /proc/$(mainpid)/exe)"
cmp -s /etc/meridian/meridian.json /tmp/conf.before || fail "upgrade changed config"
[ "$(sha256sum "$idfile" | cut -c1-16)" = "$ca" ] || fail "CA changed on upgrade"
curl -s $base/api/v1/setup | grep -q '"bootstrapped":true' || fail "owner lost on upgrade"
[ "$(systemctl is-enabled meridian)" = enabled ] || fail "upgrade disabled unit"
sandbox_clean
ok "upgrade -> $want2 restarts service, keeps config and state ($newver)"
# 7. Remove stops/disables, retains config, state and user.
remove_pkg >/tmp/remove.out 2>&1 || { cat /tmp/remove.out; fail "remove"; }
[ ! -e /usr/bin/meridian ] || fail "binary left"
[ ! -e /usr/lib/systemd/system/meridian.service ] || fail "unit left"
systemctl is-active -q meridian && fail "still running after remove"
[ ! -e /etc/systemd/system/multi-user.target.wants/meridian.service ] || fail "enable symlink left"
cmp -s /etc/meridian/meridian.json /tmp/conf.before || fail "config changed by remove"
[ -s /var/lib/meridian/controller/meridian.db ] || fail "state lost"
getent passwd meridian >/dev/null || fail "user removed"
ok "remove: stopped, disabled, /etc/meridian + /var/lib/meridian + user kept"

# 8. Reinstall resumes the same cluster.
install_pkg "$v2" >/tmp/re.out 2>&1 || { cat /tmp/re.out; fail "reinstall"; }
wait_http || fail "no /healthz after reinstall"
[ "$(sha256sum "$idfile" | cut -c1-16)" = "$ca" ] || fail "CA changed on reinstall"
curl -s $base/api/v1/setup | grep -q '"bootstrapped":true' || fail "owner lost on reinstall"
ok "reinstall resumes identity"

# 9. All four roles start and stay up under the same sandbox.
systemctl stop meridian
/usr/bin/meridian config example --role controller,agent,lookup,edge >/tmp/all.json || fail "config example all roles"
install -m 0640 -o root -g meridian /tmp/all.json /etc/meridian/meridian.json
/usr/bin/meridian config validate --config /etc/meridian/meridian.json >/dev/null || fail "all-roles config invalid"
systemctl reset-failed meridian 2>/dev/null
journalctl --rotate >/dev/null 2>&1; journalctl --vacuum-time=1s >/dev/null 2>&1
systemctl restart meridian || fail "start all roles"
wait_http || fail "no /healthz with all roles"
pid=$(mainpid)
sleep 20
[ "$(mainpid)" = "$pid" ] && [ "$(systemctl is-active meridian)" = active ] || fail "all-roles process died"
j=$(journalctl --no-pager -u meridian -o cat --since="$since" 2>&1)
case $j in *SIGSYS* | *"Bad system call"* | *"operation not permitted"* | *"read-only file system"*) fail "sandbox denial with all roles: $(echo "$j" | grep -Ei 'sigsys|bad system|not permitted|read-only' | head -n 5)" ;; esac
ok "controller,agent,lookup,edge run 20s under sandbox"
# 10. `meridian enroll` run as root (sudo, remote install script) leaves the
# node directory owned by the service user, even when enrollment fails.
systemctl stop meridian
mv /var/lib/meridian/node /tmp/node.keep || fail "move node dir aside"
/usr/bin/meridian enroll --config /etc/meridian/meridian.json --token not-a-token >/tmp/enroll.out 2>&1 && fail "bogus token enrolled"
nd=/var/lib/meridian/node
[ -d $nd ] || { cat /tmp/enroll.out; fail "root enroll did not create $nd"; }
[ "$(stat -c '%U:%G %a' $nd)" = "meridian:meridian 700" ] || fail "root enroll left $nd as $(stat -c '%U:%G %a' $nd)"
[ -z "$(find $nd ! -user meridian)" ] || fail "root-owned under $nd: $(find $nd ! -user meridian | head -n 3)"
setpriv --reuid=meridian --regid=meridian --init-groups touch $nd/.probe || fail "service user cannot write $nd"
rm -rf $nd && mv /tmp/node.keep $nd || fail "restore node dir"
systemctl restart meridian && wait_http || fail "restart after root enroll"
ok "root meridian enroll leaves node dir owned by meridian"

if [ "$kind" = deb ]; then
	DEBIAN_FRONTEND=noninteractive apt-get -y -q purge meridian >/dev/null 2>&1 || fail "purge"
	[ -s /var/lib/meridian/controller/meridian.db ] && [ -f /etc/meridian/meridian.json ] || fail "purge removed state"
	ok "purge retains state"
fi
echo "ALL PASSED ($kind)"

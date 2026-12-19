#!/bin/bash
# Runs INSIDE a throwaway Debian-family container (no network needed):
#   clean install -> run as the service user -> restart -> remove -> reinstall
#   -> purge, asserting state survives. Invoked by scripts/test-packages.sh.
# $1 = path to the .deb to install.
set -euo pipefail
deb=$1
fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }
has() { case $1 in *"$2"*) return 0 ;; esac; return 1; } # has TEXT NEEDLE

http_get() { # path -> raw response on stdout
	exec 3<>/dev/tcp/127.0.0.1/7400
	printf 'GET %s HTTP/1.0\r\nHost: x\r\n\r\n' "$1" >&3
	cat <&3
	exec 3<&-
}
wait_up() {
	for _ in $(seq 100); do
		if has "$(http_get /healthz 2>/dev/null | head -n1)" ' 200 '; then return 0; fi
		sleep 0.1
	done
	return 1
}
start() {
	setpriv --reuid=meridian --regid=meridian --init-groups /usr/bin/meridian run --config /etc/meridian/meridian.json >/tmp/meridian.log 2>&1 &
	pid=$!
	wait_up || { cat /tmp/meridian.log; fail "service did not come up"; }
}
stop() { kill -TERM "$pid"; wait "$pid" || fail "unclean exit $?"; }

# 1. Clean install, default role.
dpkg -i "$deb" >/tmp/install.out 2>&1 || { cat /tmp/install.out; fail "dpkg -i"; }
cat /tmp/install.out
getent passwd meridian >/dev/null || fail "no meridian user"
[ "$(stat -c '%a %U:%G' /etc/meridian)" = "750 root:meridian" ] || fail "config dir perms"
[ "$(stat -c '%a %U:%G' /etc/meridian/meridian.json)" = "640 root:meridian" ] || fail "config perms"
[ "$(stat -c '%a %U:%G' /var/lib/meridian)" = "750 meridian:meridian" ] || fail "data dir perms"
[ -f /usr/lib/systemd/system/meridian.service ] || fail "unit missing"
has "$(</tmp/install.out)" 'Open http://127.0.0.1:7400/ ' || fail "setup URL not printed"
[ "$(meridian setup-url)" = "http://127.0.0.1:7400/" ] || fail "setup-url"
ok "clean install"

# 2. Run as the unprivileged service user; first-boot token appears.
start
[ -s /var/lib/meridian/controller/bootstrap-token ] || fail "no bootstrap token"
has "$(http_get /api/v1/setup)" '"bootstrapped":false' || fail "setup status"
ok "service runs as meridian and serves setup"

# 3. Restart keeps identity: same token, same data.
before=$(</var/lib/meridian/controller/bootstrap-token)
stop
start
[ "$(</var/lib/meridian/controller/bootstrap-token)" = "$before" ] || fail "state changed on restart"
ok "restart preserves state"
stop

# 4. Remove keeps config, state, user.
cp /etc/meridian/meridian.json /tmp/conf.before
dpkg -r meridian >/dev/null 2>&1 || fail "dpkg -r"
[ ! -e /usr/bin/meridian ] || fail "binary left after remove"
cmp /etc/meridian/meridian.json /tmp/conf.before || fail "config changed by remove"
[ -s /var/lib/meridian/controller/bootstrap-token ] || fail "state lost on remove"
getent passwd meridian >/dev/null || fail "user removed"
ok "remove retains state"

# 5. Reinstall with different env: existing config untouched.
MERIDIAN_ROLES=agent dpkg -i "$deb" >/dev/null 2>&1 || fail "reinstall"
cmp /etc/meridian/meridian.json /tmp/conf.before || fail "reinstall rewrote config"
start
[ "$(</var/lib/meridian/controller/bootstrap-token)" = "$before" ] || fail "reinstall lost identity"
stop
ok "reinstall resumes"

# 5b. Retained state after uninstall/reinstall passes the upgrade check,
#     backs up, verifies and restores (as root, files stay owned by meridian).
printf '%s\n' 'container drill passphrase' >/tmp/pass
meridian upgrade check >/tmp/upgrade.out 2>&1 || { cat /tmp/upgrade.out; fail "upgrade check"; }
has "$(</tmp/upgrade.out)" 'Compatible' || fail "upgrade check output"
meridian backup create --out /tmp/drill.mbak --passphrase-file /tmp/pass >/dev/null || fail "backup create"
meridian backup verify --in /tmp/drill.mbak --passphrase-file /tmp/pass >/dev/null || fail "backup verify"
if meridian backup restore --in /tmp/drill.mbak --passphrase-file /tmp/pass >/dev/null 2>&1; then fail "restore over state without --force"; fi
meridian backup restore --in /tmp/drill.mbak --passphrase-file /tmp/pass --force >/tmp/restore.out 2>&1 || { cat /tmp/restore.out; fail "restore"; }
[ "$(stat -c '%U %a' /var/lib/meridian/controller/meridian.db)" = "meridian 600" ] || fail "restored db ownership"
[ "$(stat -c '%U %a' /var/lib/meridian/controller/ca/ca.key)" = "meridian 600" ] || fail "restored key ownership"
ls -d /var/lib/meridian/controller.replaced-* >/dev/null || fail "previous state not kept"
start
for _ in $(seq 50); do [ -s /var/lib/meridian/controller/bootstrap-token ] && break; sleep 0.1; done
stop
ok "upgrade check, backup and restore on retained state"
# 6. Purge also retains.
dpkg -P meridian >/dev/null 2>&1 || fail "dpkg -P"
[ -s /var/lib/meridian/controller/bootstrap-token ] && [ -f /etc/meridian/meridian.json ] || fail "purge removed state"
ok "purge retains state"

# 7. Unattended node-role install on fresh config.
rm -rf /etc/meridian /var/lib/meridian
MERIDIAN_ROLES=agent,edge MERIDIAN_CONTROLLER_URL=https://ctl.example.invalid:7404 dpkg -i "$deb" >/tmp/node.out 2>&1 || { cat /tmp/node.out; fail "node install"; }
has "$(/usr/bin/meridian config validate --config /etc/meridian/meridian.json)" 'roles: agent,edge' || fail "node roles"
has "$(</etc/meridian/meridian.json)" 'ctl.example.invalid:7404' || fail "controller_url not written"
has "$(</tmp/node.out)" 'enroll' || fail "no enroll hint"
ok "unattended node-role install"

# 8. Bad role aborts the install.
rm -rf /etc/meridian
dpkg -r meridian >/dev/null 2>&1
if MERIDIAN_ROLES=bogus dpkg -i "$deb" >/dev/null 2>&1; then fail "bogus role accepted"; fi
ok "invalid role rejected"
echo "ALL PASSED"

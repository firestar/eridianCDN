#!/bin/bash
# Runs INSIDE a throwaway Debian-family container (no network needed):
#   install PREV -> upgrade to RC -> roll back to PREV (restore + downgrade)
#   -> roll forward to RC -> uninstall (remove, purge, full wipe) -> clean
#   reinstall. Asserts identity (CA, bootstrap token, config) at every step.
# Invoked by scripts/test-packages.sh when a previous-version .deb is given.
# $1 = previous .deb, $2 = candidate .deb, $3 = previous version, $4 = candidate version
set -euo pipefail
prev=$1 rc=$2 prevver=$3 rcver=$4
fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }
has() { case $1 in *"$2"*) return 0 ;; esac; return 1; }

http_get() {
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
installed() { dpkg-query -W -f='${Version}' meridian 2>/dev/null; }
identity() { # CA cert digest + bootstrap token: the cluster identity
	printf '%s %s' "$(sha256sum /var/lib/meridian/controller/ca/ca.crt | cut -d' ' -f1)" \
		"$(</var/lib/meridian/controller/bootstrap-token)"
}
assert_version() { # $1 = expected dpkg version (pre-release as ~, binary prints -)
	[ "$(installed)" = "$1" ] || fail "dpkg version $(installed), want $1"
	has "$(meridian version)" "meridian ${1/\~/-} " || fail "binary version $(meridian version), want ${1/\~/-}"
}

# 1. Install previous release, create state.
dpkg -i "$prev" >/tmp/prev.out 2>&1 || { cat /tmp/prev.out; fail "install $prevver"; }
assert_version "$prevver"
start
stop
id0=$(identity)
cp /etc/meridian/meridian.json /tmp/conf.before
printf '%s\n' 'upgrade drill passphrase' >/tmp/pass
meridian backup create --out /tmp/pre-upgrade.mbak --passphrase-file /tmp/pass >/dev/null || fail "backup before upgrade"
ok "installed $prevver, state created, backup taken"

# 2. Upgrade check with the NEW binary before switching (as documented).
rm -rf /tmp/rcx && dpkg-deb -x "$rc" /tmp/rcx
/tmp/rcx/usr/bin/meridian upgrade check >/tmp/check.out 2>&1 || { cat /tmp/check.out; fail "upgrade check (new binary)"; }
has "$(</tmp/check.out)" 'Compatible' || fail "upgrade check output"
ok "candidate binary reports existing state compatible"

# 3. Upgrade in place.
dpkg -i "$rc" >/tmp/up.out 2>&1 || { cat /tmp/up.out; fail "upgrade to $rcver"; }
assert_version "$rcver"
cmp /etc/meridian/meridian.json /tmp/conf.before || fail "upgrade changed config"
start
[ "$(identity)" = "$id0" ] || fail "upgrade changed identity"
has "$(http_get /api/v1/setup)" '"bootstrapped":false' || fail "setup status after upgrade"
stop
ok "upgrade $prevver -> $rcver keeps config and identity"

# 4. Roll back (docs/backup-upgrade-recovery.md): stop, restore, older package.
meridian backup restore --in /tmp/pre-upgrade.mbak --passphrase-file /tmp/pass --force >/tmp/restore.out 2>&1 || { cat /tmp/restore.out; fail "restore for rollback"; }
dpkg -i "$prev" >/tmp/down.out 2>&1 || { cat /tmp/down.out; fail "downgrade to $prevver"; }
assert_version "$prevver"
cmp /etc/meridian/meridian.json /tmp/conf.before || fail "rollback changed config"
[ "$(stat -c '%U' /var/lib/meridian/controller/meridian.db)" = meridian ] || fail "restored db ownership"
start
[ "$(sha256sum /var/lib/meridian/controller/ca/ca.crt | cut -d' ' -f1)" = "${id0%% *}" ] || fail "rollback changed CA"
stop
ok "rollback $rcver -> $prevver restores backup, keeps CA and config"

# 5. Roll forward again.
dpkg -i "$rc" >/dev/null 2>&1 || fail "re-upgrade"
assert_version "$rcver"
start
stop
ok "roll forward to $rcver"

# 6. Uninstall: remove, purge, then the documented full wipe.
dpkg -r meridian >/dev/null 2>&1 || fail "dpkg -r"
[ ! -e /usr/bin/meridian ] && [ ! -e /usr/lib/systemd/system/meridian.service ] || fail "files left after remove"
dpkg -P meridian >/dev/null 2>&1 || fail "dpkg -P"
[ -z "$(installed)" ] || fail "package still registered after purge"
[ -f /etc/meridian/meridian.json ] && [ -f /var/lib/meridian/controller/ca/ca.crt ] || fail "purge removed retained state"
rm -rf /etc/meridian /var/lib/meridian
userdel meridian
getent group meridian >/dev/null && groupdel meridian
getent passwd meridian >/dev/null && fail "user left after wipe"
[ ! -e /var/lib/dpkg/info/meridian.list ] || fail "dpkg still has a file list for meridian"
ok "uninstall: remove, purge (state kept), manual wipe leaves nothing"

# 7. Clean install after full wipe gets a fresh identity.
dpkg -i "$rc" >/dev/null 2>&1 || fail "clean reinstall"
assert_version "$rcver"
start
stop
[ "$(identity)" != "$id0" ] || fail "wiped host reused old identity"
ok "clean install after wipe starts a new cluster"
echo "ALL PASSED"

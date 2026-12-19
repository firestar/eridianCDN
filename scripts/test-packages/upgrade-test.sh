#!/bin/bash
# Runs INSIDE a throwaway Debian-family container (no network needed):
#   install PREV -> upgrade to RC -> roll back to PREV (restore + downgrade)
#   -> roll forward to RC -> uninstall (remove, purge, full wipe) -> clean
#   reinstall. Asserts identity (CA, bootstrap token, config) at every step.
# PREV is an earlier eridian package.
# Invoked by scripts/test-packages.sh when a previous-version .deb is given.
# $1 = previous .deb, $2 = candidate .deb, $3 = previous version, $4 = candidate version
set -euo pipefail
prev=$1 rc=$2 prevver=$3 rcver=$4
fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }
has() { case $1 in *"$2"*) return 0 ;; esac; return 1; }

# Names the PREV package installs under (the same as the candidate).
prevpkg=$(dpkg-deb -f "$prev" Package)
[ "$prevpkg" = eridian ] || fail "unexpected previous package $prevpkg"
puser=eridian pbin=/usr/bin/eridian pconf=/etc/eridian/eridian.json pdata=/var/lib/eridian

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
run_as() { # user binary config
	setpriv --reuid="$1" --regid="$1" --init-groups "$2" run --config "$3" >/tmp/service.log 2>&1 &
	pid=$!
	wait_up || { cat /tmp/service.log; fail "service did not come up"; }
}
start_prev() { run_as "$puser" "$pbin" "$pconf"; }
start() { run_as eridian /usr/bin/eridian /etc/eridian/eridian.json; }
stop() { kill -TERM "$pid"; wait "$pid" || fail "unclean exit $?"; }
installed() { dpkg-query -W -f='${Version}' "${1:-eridian}" 2>/dev/null; }
identity() { # $1 = data dir; CA cert digest + bootstrap token: the cluster identity
	printf '%s %s' "$(sha256sum "$1/controller/ca/ca.crt" | cut -d' ' -f1)" \
		"$(<"$1/controller/bootstrap-token")"
}
assert_version() { # $1 = package, $2 = expected dpkg version (pre-release as ~, binary prints -)
	[ "$(installed "$1")" = "$2" ] || fail "dpkg version of $1 $(installed "$1"), want $2"
	has "$("/usr/bin/$1" version)" "$1 ${2/\~/-} " || fail "binary version $("/usr/bin/$1" version), want ${2/\~/-}"
}

# 1. Install previous release, create state.
dpkg -i "$prev" >/tmp/prev.out 2>&1 || { cat /tmp/prev.out; fail "install $prevver"; }
assert_version "$prevpkg" "$prevver"
start_prev
stop
id0=$(identity "$pdata")
uid0=$(id -u "$puser")
cp "$pconf" /tmp/conf.before
printf '%s\n' 'upgrade drill passphrase' >/tmp/pass
"$pbin" backup create --out /tmp/pre-upgrade.mbak --passphrase-file /tmp/pass >/dev/null || fail "backup before upgrade"
ok "installed $prevpkg $prevver, state created, backup taken"

# 2. Upgrade check with the NEW binary before switching (as documented).
rm -rf /tmp/rcx && dpkg-deb -x "$rc" /tmp/rcx
/tmp/rcx/usr/bin/eridian upgrade check --config "$pconf" >/tmp/check.out 2>&1 || { cat /tmp/check.out; fail "upgrade check (new binary)"; }
has "$(</tmp/check.out)" 'Compatible' || fail "upgrade check output"
ok "candidate binary reports existing state compatible"

# 3. Upgrade in place.
dpkg -i "$rc" >/tmp/up.out 2>&1 || { cat /tmp/up.out; fail "upgrade to $rcver"; }
assert_version eridian "$rcver"
cmp /etc/eridian/eridian.json /tmp/conf.before || fail "upgrade changed config"
start
[ "$(identity /var/lib/eridian)" = "$id0" ] || fail "upgrade changed identity"
has "$(http_get /api/v1/setup)" '"bootstrapped":false' || fail "setup status after upgrade"
stop
ok "upgrade $prevpkg $prevver -> eridian $rcver keeps config and identity"

# 4. Roll back (docs/backup-upgrade-recovery.md): stop, restore, older package.
eridian backup restore --in /tmp/pre-upgrade.mbak --passphrase-file /tmp/pass --force >/tmp/restore.out 2>&1 || { cat /tmp/restore.out; fail "restore for rollback"; }
dpkg -i "$prev" >/tmp/down.out 2>&1 || { cat /tmp/down.out; fail "downgrade to $prevver"; }
assert_version eridian "$prevver"
cmp /etc/eridian/eridian.json /tmp/conf.before || fail "rollback changed config"
[ "$(stat -c '%U' "$(ls /var/lib/eridian/controller/*.db | head -n1)")" = eridian ] || fail "restored db ownership"
start
[ "$(sha256sum /var/lib/eridian/controller/ca/ca.crt | cut -d' ' -f1)" = "${id0%% *}" ] || fail "rollback changed CA"
stop
ok "rollback $rcver -> $prevver restores backup, keeps CA and config"

# 5. Roll forward again.
dpkg -i "$rc" >/dev/null 2>&1 || fail "re-upgrade"
assert_version eridian "$rcver"
start
stop
ok "roll forward to $rcver"

# 6. Uninstall: remove, purge, then the documented full wipe.
dpkg -r eridian >/dev/null 2>&1 || fail "dpkg -r"
[ ! -e /usr/bin/eridian ] && [ ! -e /usr/lib/systemd/system/eridian.service ] || fail "files left after remove"
dpkg -P eridian >/dev/null 2>&1 || fail "dpkg -P"
[ -z "$(installed)" ] || fail "package still registered after purge"
[ -f /etc/eridian/eridian.json ] && [ -f /var/lib/eridian/controller/ca/ca.crt ] || fail "purge removed retained state"
rm -rf /etc/eridian /var/lib/eridian
userdel eridian
getent group eridian >/dev/null && groupdel eridian
getent passwd eridian >/dev/null && fail "user left after wipe"
[ ! -e /var/lib/dpkg/info/eridian.list ] || fail "dpkg still has a file list for eridian"
ok "uninstall: remove, purge (state kept), manual wipe leaves nothing"

# 7. Clean install after full wipe gets a fresh identity.
dpkg -i "$rc" >/dev/null 2>&1 || fail "clean reinstall"
assert_version eridian "$rcver"
start
stop
[ "$(identity /var/lib/eridian)" != "$id0" ] || fail "wiped host reused old identity"
ok "clean install after wipe starts a new cluster"
echo "ALL PASSED"

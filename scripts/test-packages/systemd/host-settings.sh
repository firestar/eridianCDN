#!/bin/bash
# Runs INSIDE a throwaway host whose PID 1 is systemd (amd64 container from
# run.sh). Runtime settings upgrade drill (card ST6) with the real package
# manager under the unit sandbox:
#   install PREV (a release before runtime settings, e.g. 1.0.1) -> fully
#   populated eridian.json (cloud, smtp, acme, mcp, remote_enroll, edge,
#   agent, origin credentials, log, shutdown) -> single-host setup ->
#   backup -> upgrade to RC -> every file value imported once (cluster
#   document revision 1, server override, listen), effective values equal
#   the file, file untouched -> console changes leave the file a shadowed
#   seed -> downgrade: package alone refuses the newer database; restore the
#   pre-upgrade backup + the agent's pre-upgrade replication state copy +
#   older package serve from the file -> roll forward imports again ->
#   remove/wipe.
# API checks are done by tools/settingsdrill (static binary at $4).
# Usage: host-settings.sh rpm|deb <prev-package> <rc-package> <drill> <prev-version> <rc-version>
set -uo pipefail
kind=$1 prev=$2 rc=$3 drill=$4 prevver=$5 rcver=$6
conf=/etc/eridian/eridian.json
tok=/var/lib/eridian/controller/bootstrap-token
fail() {
	echo "FAIL: $*" >&2
	systemctl --no-pager status eridian 2>&1 | head -n 6 >&2
	journalctl --no-pager -u eridian -o cat 2>&1 | grep -v 'level=INFO' | tail -n 20 >&2
	exit 1
}
ok() { echo "ok: $*"; }
base=http://127.0.0.1:7400
pkgver() {
	case $kind:$1 in
	rpm:*-*) v=${1%%-*} r=${1#*-}; echo "$v-${r//-/.}" ;;
	rpm:*) echo "$1-1" ;;
	deb:*-*) echo "${1%%-*}~${1#*-}" ;;
	deb:*) echo "$1" ;;
	esac
}
installed() {
	case $kind in
	rpm) rpm -q --quiet eridian && rpm -q --qf '%{VERSION}-%{RELEASE}' eridian ;;
	deb) dpkg-query -W -f='${db:Status-Abbrev} ${Version}' eridian 2>/dev/null | awk '$1=="ii"{print $2}' ;;
	esac
}
rl() { systemctl reset-failed eridian >/dev/null 2>&1; return 0; }
pm_install() {
	rl
	case $kind in
	rpm) dnf -y -q --disablerepo='*' install "$1" ;;
	deb) DEBIAN_FRONTEND=noninteractive apt-get -y -q install "$1" ;;
	esac
}
pm_downgrade() {
	rl
	case $kind in
	rpm) dnf -y -q --disablerepo='*' downgrade "$1" ;;
	deb) DEBIAN_FRONTEND=noninteractive apt-get -y -q --allow-downgrades install "$1" ;;
	esac
}
wait_http() {
	for _ in $(seq 300); do
		[ "$(curl -s -o /dev/null -w '%{http_code}' $base/healthz)" = 200 ] && return 0
		sleep 0.2
	done
	return 1
}
assert_version() {
	[ "$(installed)" = "$(pkgver "$1")" ] || fail "$kind reports $(installed), want $(pkgver "$1")"
	case $(/usr/bin/eridian version 2>&1) in "eridian $1 "*) ;; *) fail "binary $(/usr/bin/eridian version 2>&1), want $1" ;; esac
}
assert_running() {
	wait_http || fail "no /healthz ($1)"
	[ "$(systemctl is-active eridian)" = active ] || fail "not active ($1)"
	p=$(systemctl show -p MainPID --value eridian)
	[ "$(stat -c %U /proc/$p)" = eridian ] || fail "runs as $(stat -c %U /proc/$p) ($1)"
	grep -q '^Seccomp:[[:space:]]*2' /proc/$p/status || fail "no seccomp filter ($1)"
}
no_denials() {
	j=$(journalctl --no-pager -u eridian -o cat 2>&1)
	case $j in *SIGSYS* | *"Bad system call"* | *"read-only file system"*) fail "sandbox denial ($1): $(echo "$j" | grep -Ei 'sigsys|bad system|read-only' | head -n 3)" ;; esac
}
d() { "$drill" "$@" || fail "settingsdrill $1"; }

for _ in $(seq 100); do
	s=$(systemctl is-system-running 2>/dev/null)
	case $s in running | degraded) break ;; esac
	sleep 0.2
done
echo "host: $(. /etc/os-release; echo "$PRETTY_NAME") $(uname -m) systemd $(systemctl --version | head -n1 | cut -d' ' -f2) state=$s"
[ -z "$(installed)" ] || fail "eridian already installed"

# 1. Previous release with a fully populated configuration file.
pm_install "$prev" >/tmp/prev.out 2>&1 || { cat /tmp/prev.out; fail "install $prevver"; }
assert_version "$prevver"
assert_running "after install $prevver"
systemctl stop eridian
/usr/bin/eridian config example --role controller,agent,edge >/tmp/base.json || fail "config example"
d write-config --base /tmp/base.json --out $conf --aux /etc/eridian/drill
chown -R root:eridian /etc/eridian && chmod 0750 /etc/eridian/drill /etc/eridian/drill/packages && chmod 0640 $conf /etc/eridian/drill/*.* /etc/eridian/drill/ssh_key /etc/eridian/drill/smtp-password
/usr/bin/eridian config validate --config $conf >/tmp/validate.out 2>&1 || { cat /tmp/validate.out; fail "$prevver refuses the populated configuration"; }
cp $conf /tmp/conf.before
rl
systemctl start eridian || fail "start $prevver with populated configuration"
assert_running "$prevver populated"
for _ in $(seq 100); do [ -s $tok ] && break; sleep 0.1; done
d setup --token $tok
d verify-file
ok "$prevver runs the populated configuration (controller, agent, edge; single-host server approved)"

# 2. Backup (documented rollback path), then upgrade in place.
systemctl stop eridian || fail "stop for backup"
printf '%s\n' 'settings drill passphrase' >/tmp/pass
/usr/bin/eridian backup create --out /tmp/pre-upgrade.mbak --passphrase-file /tmp/pass >/tmp/backup.out 2>&1 || { cat /tmp/backup.out; fail "backup"; }
rl
systemctl start eridian || fail "start after backup"
assert_running "after backup"
pm_install "$rc" >/tmp/up.out 2>&1 || { cat /tmp/up.out; fail "upgrade to $rcver"; }
assert_version "$rcver"
assert_running "after upgrade"
cmp -s $conf /tmp/conf.before || fail "upgrade changed the configuration file"
ok "upgrade $prevver -> $rcver, configuration file unchanged"
# The agent copied its replication state before migrating it (node
# rollback path, used in step 5).
for _ in $(seq 100); do compgen -G '/var/lib/eridian/node/transfer.db.pre-upgrade-v*' >/dev/null && break; sleep 0.2; done
compgen -G '/var/lib/eridian/node/transfer.db.pre-upgrade-v*' >/dev/null || fail "no pre-upgrade copy of the replication state"
ok "agent wrote $(basename $(compgen -G '/var/lib/eridian/node/transfer.db.pre-upgrade-v*')) before migrating"

# 3. Every value imported to revision 1; effective == file; nothing shadowed.
d verify-import --config $conf
no_denials "after upgrade"

# 4. Console changes: the file stays a shadowed seed, never re-imported.
d shadow
rl
systemctl restart eridian || fail "restart after console changes"
assert_running "restart after console changes"
cmp -s $conf /tmp/conf.before || fail "console change wrote the configuration file"
ok "restart keeps console values; configuration file unchanged"

# 5. Downgrade. The older package alone refuses the newer database (no
#    silent data loss); restoring the pre-upgrade backup + older package
#    serve from the configuration file.
pm_downgrade "$prev" >/tmp/down.out 2>&1
assert_version "$prevver"
rl
systemctl restart eridian >/dev/null 2>&1
for _ in $(seq 100); do
	journalctl --no-pager -u eridian -o cat 2>&1 | grep -q 'newer than this build supports' && break
	sleep 0.2
done
journalctl --no-pager -u eridian -o cat 2>&1 | grep -q 'newer than this build supports' || fail "$prevver did not refuse the newer database"
ok "$prevver package alone refuses the upgraded database (schema newer than this build)"
systemctl stop eridian >/dev/null 2>&1
/usr/bin/eridian backup restore --in /tmp/pre-upgrade.mbak --passphrase-file /tmp/pass --force >/tmp/restore.out 2>&1 || { cat /tmp/restore.out; fail "restore"; }
# Node side: the controller backup does not cover node-local state. The
# agent's replication state (transfer.db) was migrated too and the older
# release refuses it; the documented node rollback
# (docs/backup-upgrade-recovery.md) puts back the pre-upgrade copy the
# newer build wrote before migrating.
nd=/var/lib/eridian/node
set -- $nd/transfer.db.pre-upgrade-v*
[ $# = 1 ] && [ -s "$1" ] || fail "want one pre-upgrade copy of the replication state, have: $*"
copy=$1
mkdir -p $nd/rolled-back
for f in transfer.db transfer.db-wal transfer.db-shm; do [ -e $nd/$f ] && mv $nd/$f $nd/rolled-back/; done
cp -p "$copy" $nd/transfer.db || fail "restore $copy"
[ "$(stat -c %U:%a $nd/transfer.db)" = eridian:600 ] || fail "restored state is $(stat -c %U:%a $nd/transfer.db)"
ok "node replication state rolled back from $(basename "$copy")"
sleep 1
t0=$(date +%s)
rl
systemctl start eridian || fail "start $prevver after restore"
assert_running "$prevver after restore"
sleep 3
if journalctl --no-pager -u eridian -o cat --since "@$t0" 2>&1 | grep -q 'state schema'; then
	fail "$prevver agent refuses the restored replication state: $(journalctl --no-pager -u eridian -o cat --since "@$t0" | grep 'state schema' | head -n 1)"
fi
ok "$prevver agent opens the restored replication state"
cmp -s $conf /tmp/conf.before || fail "downgrade changed the configuration file"
d verify-file
ok "downgrade: backup restored + $prevver package, serving from the configuration file"

# 6. Roll forward: the restored database imports the file again.
pm_install "$rc" >/tmp/fwd.out 2>&1 || { cat /tmp/fwd.out; fail "roll forward"; }
assert_version "$rcver"
assert_running "after roll forward"
d verify-import --config $conf
no_denials "after roll forward"
ok "roll forward to $rcver imports the file again"

case $kind in
rpm) rpm -e eridian >/dev/null 2>&1 ;;
deb) DEBIAN_FRONTEND=noninteractive apt-get -y -q purge eridian >/dev/null 2>&1 ;;
esac
rm -rf /etc/eridian /var/lib/eridian
echo "ALL PASSED (settings upgrade $kind)"

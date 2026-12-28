#!/bin/bash
# Runs INSIDE a throwaway host whose PID 1 is systemd (amd64 container from
# run.sh, or the arm64 qemu guest from arm64-vm.sh). Real dnf/rpm or apt/dpkg:
#   install PREV -> owner setup -> backup -> upgrade check with the candidate
#   binary -> upgrade -> rollback (stop, restore, package downgrade) -> roll
#   forward -> remove (+ purge on deb) -> full wipe -> clean reinstall.
# The rpm counterpart of scripts/test-packages/upgrade-test.sh, but under real
# systemd and the unit sandbox, and for both package kinds.
# PREV is an earlier eridian package.
# Usage: host-upgrade.sh rpm|deb <prev-package> <rc-package> <prev-version> <rc-version>
#        versions in the semver form the binary prints (1.0.0-rc.2).
# With /nsd/nsdrill (ERIDIAN_NS_DRILL; PREV 1.3.0 or later) PREV also runs the
# nameserver on its default :53 beside systemd-resolved. A PREV older than
# 1.5.0 whose unit lacks AF_NETLINK (the released packages up to 1.4.3) must be
# silent before the upgrade and after the rollback. A PREV with the fix (1.5.0
# or later, or an older version stamp on a build of a newer tree, as in
# release-candidate.sh) must answer. The candidate must always answer.
set -uo pipefail
kind=$1 prev=$2 rc=$3 prevver=$4 rcver=$5
case $kind in
rpm) prevpkg=$(rpm -qp --nosignature --qf '%{NAME}' "$prev") ;;
deb) prevpkg=$(dpkg-deb -f "$prev" Package) ;;
esac
[ "$prevpkg" = eridian ] || { echo "FAIL: unexpected previous package $prevpkg" >&2; exit 1; }

# cur = the package whose names the drill currently expects: unit, user,
# executable, configuration and state locations.
setcur() {
	cur=$1
	ca=/var/lib/$cur/controller/ca/ca.crt
	tok=/var/lib/$cur/controller/bootstrap-token
	conf=/etc/$cur/$cur.json
}
setcur "$prevpkg"
fail() {
	echo "FAIL: $*" >&2
	systemctl --no-pager status "$cur" 2>&1 | head -n 6 >&2
	journalctl --no-pager -u "$cur" -o cat 2>&1 | grep -v 'level=INFO' | tail -n 20 >&2
	exit 1
}
ok() { echo "ok: $*"; }
base=http://127.0.0.1:7400

pkgver() { # semver -> what the package manager reports
	case $kind:$1 in
	rpm:*-*) v=${1%%-*} r=${1#*-}; echo "$v-${r//-/.}" ;;
	rpm:*) echo "$1-1" ;;
	deb:*-*) echo "${1%%-*}~${1#*-}" ;;
	deb:*) echo "$1" ;;
	esac
}
installed() { # [package], default the candidate's name
	local p=${1:-eridian}
	case $kind in
	rpm) rpm -q --quiet "$p" && rpm -q --qf '%{VERSION}-%{RELEASE}' "$p" ;;
	deb) dpkg-query -W -f='${db:Status-Abbrev} ${Version}' "$p" 2>/dev/null | awk '$1=="ii"{print $2}' ;;
	esac
}
# The drill starts/stops the unit more often than systemd's default start
# rate limit (5 per 10s) allows; clear the counter before each start so the
# test's own pace is not mistaken for a crash loop.
rl() { systemctl reset-failed "$cur" >/dev/null 2>&1; return 0; }
svc() { rl; systemctl "$1" "$cur"; }
pm_install() { # first install / upgrade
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
pm_remove() {
	case $kind in
	rpm) rpm -e eridian ;;
	deb) DEBIAN_FRONTEND=noninteractive apt-get -y -q remove eridian ;;
	esac
}
extract() { # package -> dir (no scripts, no package database touched)
	rm -rf "$2" && mkdir -p "$2"
	case $kind in
	rpm) rpm -i --root "$2" --dbpath /var/lib/rpm-extract --nodeps --noscripts --notriggers --nosignature "$1" ;;
	deb) dpkg-deb -x "$1" "$2" ;;
	esac
}
wait_http() {
	for _ in $(seq 300); do
		[ "$(curl -s -o /dev/null -w '%{http_code}' $base/healthz)" = 200 ] && return 0
		sleep 0.2
	done
	return 1
}
mainpid() { systemctl show -p MainPID --value "$cur"; }
assert_version() { # package semver
	[ "$(installed "$1")" = "$(pkgver "$2")" ] || fail "$kind reports $(installed "$1"), want $(pkgver "$2")"
	case $(/usr/bin/"$1" version 2>&1) in "$1 $2 "*) ;; *) fail "binary $(/usr/bin/"$1" version 2>&1), want $2" ;; esac
}
assert_running() { # service active on /usr/bin/$cur under the sandbox
	wait_http || fail "no /healthz ($1)"
	[ "$(systemctl is-active "$cur")" = active ] || fail "not active ($1)"
	[ "$(systemctl is-enabled "$cur")" = enabled ] || fail "not enabled ($1)"
	p=$(mainpid)
	[ "$(stat -c %U /proc/$p)" = "$cur" ] || fail "runs as $(stat -c %U /proc/$p) ($1)"
	grep -q '^Seccomp:[[:space:]]*2' /proc/$p/status || fail "no seccomp filter ($1)"
	[ "$(readlink /proc/$p/exe)" = "/usr/bin/$cur" ] || fail "running stale binary $(readlink /proc/$p/exe) ($1)"
}
bootstrapped() { curl -s $base/api/v1/setup | grep -q '"bootstrapped":true'; }
wipe() {
	rm -rf /etc/eridian /var/lib/eridian
	getent passwd eridian >/dev/null && userdel eridian
	getent group eridian >/dev/null && groupdel eridian
	return 0
}

for _ in $(seq 100); do
	s=$(systemctl is-system-running 2>/dev/null)
	case $s in running | degraded) break ;; esac
	sleep 0.2
done
echo "host: $(. /etc/os-release; echo "$PRETTY_NAME") $(uname -m) systemd $(systemctl --version | head -n1 | cut -d' ' -f2) state=$s"
[ -z "$(installed eridian)" ] || fail "eridian already installed"

# 1. Previous release: install (postinst enables + starts), owner setup, backup.
pm_install "$prev" >/tmp/prev.out 2>&1 || { cat /tmp/prev.out; fail "install $prevver"; }
assert_version "$prevpkg" "$prevver"
assert_running "after install $prevver"
for _ in $(seq 100); do [ -s $tok ] && break; sleep 0.1; done
code=$(curl -s -o /tmp/owner.json -w '%{http_code}' -H 'Content-Type: application/json' \
	-d "{\"schema\":\"eridian.owner_setup/v1\",\"bootstrap_token\":\"$(tr -d '[:space:]' <$tok)\",\"email\":\"owner@example.invalid\",\"display_name\":\"Owner\",\"password\":\"upgrade drill password\"}" \
	$base/api/v1/setup/owner)
[ "${code:0:1}" = 2 ] || { cat /tmp/owner.json; fail "owner setup $code"; }
bootstrapped || fail "owner not recorded"
ns=
. /t/ns-lib.sh
if ns_wanted; then
	ns=1 pw='upgrade drill password'
	ns_host
	systemctl stop "$cur"
	ns_config
	svc start || fail "start with every role"
	assert_running "with every role"
	ns_setup "$pw"
fi
ns_prev() { # what: PREV's behaviour depends on its version and unit
	[ -n "$ns" ] || return 0
	if ns_unit_new; then
		ns_answers "$pw" "$1 (unit has the port 53 fix)"
	elif ns_has_fix "$prevver"; then
		fail "$1: the unit does not allow AF_NETLINK, which every release from 1.5.0 on must"
	else
		ns_silent "$pw" "$1 (unit before the port 53 fix)"
	fi
}
ns_prev "$prevver"
ca0=$(sha256sum $ca | cut -d' ' -f1)
cp $conf /tmp/conf.before
systemctl stop "$cur" || fail "stop for backup"
printf '%s\n' 'upgrade drill passphrase' >/tmp/pass
/usr/bin/"$prevpkg" backup create --out /tmp/pre-upgrade.mbak --passphrase-file /tmp/pass >/tmp/backup.out 2>&1 || { cat /tmp/backup.out; fail "backup before upgrade"; }
svc start || fail "start after backup"
assert_running "restart after backup"
ok "installed $prevpkg $prevver ($(installed "$prevpkg")) with $kind, owner set up, backup taken"

# 2. Upgrade check with the NEW binary before switching (documented order).
extract "$rc" /tmp/rcx >/tmp/extract.out 2>&1 || { cat /tmp/extract.out; fail "extract $rc"; }
systemctl stop "$cur"
/tmp/rcx/usr/bin/eridian upgrade check --config $conf >/tmp/check.out 2>&1 || { cat /tmp/check.out; fail "upgrade check (new binary)"; }
grep -q Compatible /tmp/check.out || { cat /tmp/check.out; fail "upgrade check output"; }
svc start || fail "start after upgrade check"
assert_running "after upgrade check"
ok "candidate binary reports existing state compatible"

# 3. Upgrade in place: package manager restarts the service onto the new binary.
pid=$(mainpid)
pm_install "$rc" >/tmp/up.out 2>&1 || { cat /tmp/up.out; fail "upgrade to $rcver"; }
setcur eridian
assert_version eridian "$rcver"
assert_running "after upgrade"
[ "$(mainpid)" != "$pid" ] || fail "upgrade did not restart the service"
cmp -s $conf /tmp/conf.before || fail "upgrade changed config"
[ "$(sha256sum $ca | cut -d' ' -f1)" = "$ca0" ] || fail "upgrade changed CA"
bootstrapped || fail "owner lost on upgrade"
ok "upgrade $prevpkg $prevver -> eridian $rcver: service restarted on new binary, config, CA and owner kept"
[ -z "$ns" ] || ns_answers "$pw" "after the upgrade to $rcver, no setting changed"

# 4. Rollback (docs/backup-upgrade-recovery.md): stop, restore, older package.
systemctl stop "$cur" || fail "stop for rollback"
/usr/bin/eridian backup restore --in /tmp/pre-upgrade.mbak --passphrase-file /tmp/pass --force >/tmp/restore.out 2>&1 || { cat /tmp/restore.out; fail "restore for rollback"; }
db=$(ls /var/lib/eridian/controller/*.db | head -n1)
[ "$(stat -c %U "$db")" = eridian ] || fail "restored db owned by $(stat -c %U "$db")"
pm_downgrade "$prev" >/tmp/down.out 2>&1 || { cat /tmp/down.out; fail "downgrade to $prevver"; }
assert_version eridian "$prevver"
svc restart || fail "start after rollback"
assert_running "after rollback"
cmp -s $conf /tmp/conf.before || fail "rollback changed config"
[ "$(sha256sum $ca | cut -d' ' -f1)" = "$ca0" ] || fail "rollback changed CA"
bootstrapped || fail "owner lost on rollback"
ok "rollback $rcver -> $prevver: backup restored, $kind downgrade, service up with CA, config and owner"
ns_prev "after the rollback to $prevver"

# 5. Roll forward again.
pm_install "$rc" >/tmp/fwd.out 2>&1 || { cat /tmp/fwd.out; fail "roll forward"; }
assert_version eridian "$rcver"
assert_running "after roll forward"
bootstrapped || fail "owner lost on roll forward"
ok "roll forward to $rcver"
[ -z "$ns" ] || ns_answers "$pw" "after rolling forward to $rcver"

# 6. Uninstall: remove keeps state; purge (deb) keeps state; manual wipe.
pm_remove >/tmp/remove.out 2>&1 || { cat /tmp/remove.out; fail "remove"; }
[ -z "$(installed)" ] || fail "package still installed after remove"
[ ! -e /usr/bin/eridian ] && [ ! -e /usr/lib/systemd/system/eridian.service ] || fail "files left after remove"
systemctl is-active -q eridian && fail "still running after remove"
[ -f /etc/eridian/eridian.json ] && [ -f $ca ] || fail "remove dropped retained state"
if [ "$kind" = deb ]; then
	DEBIAN_FRONTEND=noninteractive apt-get -y -q purge eridian >/dev/null 2>&1 || fail "purge"
	[ -f /etc/eridian/eridian.json ] && [ -f $ca ] || fail "purge removed retained state"
fi
wipe
getent passwd eridian >/dev/null && fail "user left after wipe"
case $kind in
rpm) rpm -q eridian >/dev/null 2>&1 && fail "rpm database still has eridian" ;;
deb) [ ! -e /var/lib/dpkg/info/eridian.list ] || fail "dpkg still has a file list for eridian" ;;
esac
ok "uninstall: remove keeps state, manual wipe leaves nothing"

# 7. Clean install after wipe starts a new cluster.
pm_install "$rc" >/tmp/clean.out 2>&1 || { cat /tmp/clean.out; fail "clean reinstall"; }
assert_version eridian "$rcver"
assert_running "after clean reinstall"
for _ in $(seq 100); do [ -s $ca ] && break; sleep 0.1; done
[ "$(sha256sum $ca | cut -d' ' -f1)" != "$ca0" ] || fail "wiped host reused old CA"
curl -s $base/api/v1/setup | grep -q '"bootstrapped":false' || fail "wiped host still bootstrapped"
ok "clean install after wipe starts a new cluster"
pm_remove >/dev/null 2>&1
wipe
echo "ALL PASSED (upgrade-rollback $kind)"

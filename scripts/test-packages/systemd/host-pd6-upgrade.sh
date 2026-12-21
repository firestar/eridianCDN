#!/bin/bash
# Runs INSIDE a throwaway Debian host whose PID 1 is systemd (see
# scripts/privlab/upgrade.sh). Card PD6 upgrade drill: 1.0.2 (callback URL
# settings for cloud and remote enrollment) -> the private-controller build.
#   install 1.0.2 -> populated eridian.json incl. controller.cloud.callback_url
#   and controller.remote_enroll.callback_url -> single-host setup -> both
#   callback URLs stored as runtime settings -> backup -> upgrade -> file
#   untouched and still valid, retired keys gone from stored/effective
#   settings, settings editable, restart keeps it -> remove.
# Usage: host-pd6-upgrade.sh <prev.deb> <rc.deb> <settingsdrill> <prev-version> <rc-version>
set -uo pipefail
prev=$1 rc=$2 drill=$3 prevver=$4 rcver=$5
conf=/etc/eridian/eridian.json
tok=/var/lib/eridian/controller/bootstrap-token
fail() {
	echo "FAIL: $*" >&2
	journalctl --no-pager -u eridian -o cat 2>&1 | grep -v 'level=INFO' | tail -n 20 >&2
	exit 1
}
ok() { echo "ok: $*"; }
rl() { systemctl reset-failed eridian >/dev/null 2>&1; return 0; }
wait_http() {
	for _ in $(seq 300); do
		[ "$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:7400/healthz)" = 200 ] && return 0
		sleep 0.2
	done
	return 1
}
d() { "$drill" "$@" || fail "settingsdrill $1"; }
for _ in $(seq 100); do
	case $(systemctl is-system-running 2>/dev/null) in running | degraded) break ;; esac
	sleep 0.2
done

DEBIAN_FRONTEND=noninteractive apt-get -y -q install "$prev" >/tmp/prev.out 2>&1 || { cat /tmp/prev.out; fail "install $prevver"; }
case $(/usr/bin/eridian version 2>&1) in "eridian $prevver "*) ;; *) fail "binary $(/usr/bin/eridian version 2>&1), want $prevver" ;; esac
wait_http || fail "$prevver not serving"
systemctl stop eridian
/usr/bin/eridian config example --role controller,agent,edge >/tmp/base.json || fail "config example"
d write-config --base /tmp/base.json --out $conf --aux /etc/eridian/drill
chown -R root:eridian /etc/eridian && chmod 0750 /etc/eridian/drill /etc/eridian/drill/packages && chmod 0640 $conf /etc/eridian/drill/*.* /etc/eridian/drill/ssh_key /etc/eridian/drill/smtp-password
grep -q '"callback_url"' $conf || fail "drill configuration has no callback_url"
/usr/bin/eridian config validate --config $conf >/tmp/validate.out 2>&1 || { cat /tmp/validate.out; fail "$prevver refuses the populated configuration"; }
cp $conf /tmp/conf.before
rl
systemctl start eridian || fail "start $prevver"
wait_http || fail "$prevver populated not serving"
for _ in $(seq 100); do [ -s $tok ] && break; sleep 0.1; done
d setup --token $tok
d callback-seed
ok "$prevver runs with callback_url in the file and in the stored settings"

systemctl stop eridian
printf '%s\n' 'pd6 drill passphrase' >/tmp/pass
/usr/bin/eridian backup create --out /tmp/pre-upgrade.mbak --passphrase-file /tmp/pass >/tmp/backup.out 2>&1 || { cat /tmp/backup.out; fail "backup"; }
rl
systemctl start eridian || fail "start after backup"
/usr/bin/eridian upgrade check --config $conf >/tmp/check.out 2>&1; echo "upgrade check with $prevver binary: $(tail -n 1 /tmp/check.out)"
DEBIAN_FRONTEND=noninteractive apt-get -y -q install "$rc" >/tmp/up.out 2>&1 || { cat /tmp/up.out; fail "upgrade to $rcver"; }
case $(/usr/bin/eridian version 2>&1) in "eridian $rcver "*) ;; *) fail "binary $(/usr/bin/eridian version 2>&1), want $rcver" ;; esac
wait_http || fail "$rcver not serving after upgrade"
[ "$(systemctl is-active eridian)" = active ] || fail "not active after upgrade"
cmp -s $conf /tmp/conf.before || fail "upgrade changed the configuration file"
/usr/bin/eridian config validate --config $conf >/tmp/validate2.out 2>&1 || { cat /tmp/validate2.out; fail "$rcver refuses a file with the retired callback_url"; }
ok "upgrade $prevver -> $rcver: file unchanged and valid (callback_url accepted, ignored)"
d callback-verify
rl
systemctl restart eridian || fail "restart"
wait_http || fail "not serving after restart"
d callback-verify
j=$(journalctl --no-pager -u eridian -o cat 2>&1)
case $j in *callback*) echo "journal mentions callback: $(echo "$j" | grep -i callback | head -n 3)" ;; esac
case $j in *SIGSYS* | *"Bad system call"*) fail "sandbox denial" ;; esac
ok "restart keeps the migrated settings"
DEBIAN_FRONTEND=noninteractive apt-get -y -q purge eridian >/dev/null 2>&1
rm -rf /etc/eridian /var/lib/eridian
echo "ALL PASSED (PD6 upgrade $prevver -> $rcver)"

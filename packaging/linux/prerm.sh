#!/bin/sh
# Meridian pre-removal (deb: remove|upgrade|deconfigure; rpm: $1 = 0 erase, 1 upgrade).
# Stops the service only on real removal; upgrades are restarted by postinst.
set -e
case "$1" in
remove | 0)
	if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
		systemctl stop meridian.service || true
		systemctl disable meridian.service >/dev/null 2>&1 || true
	fi
	;;
esac
exit 0

#!/bin/sh
# Meridian post-removal. Configuration (/etc/meridian), state
# (/var/lib/meridian) and the meridian user are deliberately retained on
# remove AND purge, so a reinstall resumes with the same cluster identity.
set -e
if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
	systemctl daemon-reload || true
fi
case "$1" in
purge | remove | 0)
	echo "meridian: kept /etc/meridian and /var/lib/meridian (delete them by hand to discard all state)." >&2
	;;
esac
exit 0

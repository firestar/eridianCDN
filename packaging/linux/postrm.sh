#!/bin/sh
# Eridian post-removal. Configuration (/etc/eridian), state
# (/var/lib/eridian) and the eridian user are deliberately retained on
# remove AND purge, so a reinstall resumes with the same cluster identity.
set -e
if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
	systemctl daemon-reload || true
fi
case "$1" in
purge | remove | 0)
	echo "eridian: kept /etc/eridian and /var/lib/eridian (delete them by hand to discard all state)." >&2
	;;
esac
exit 0

#!/bin/sh
# Card PD6 upgrade drill: 1.0.2 -> the private-controller build, real apt
# and systemd in a privileged Debian container with no network.
# Usage: scripts/privlab/upgrade.sh <prev.deb> <rc.deb> <settingsdrill-binary> <prev-version> <rc-version>
set -eu
here=$(cd "$(dirname "$0")/../test-packages/systemd" && pwd)
prev=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
rc=$(cd "$(dirname "$2")" && pwd)/$(basename "$2")
drill=$(cd "$(dirname "$3")" && pwd)/$(basename "$3")
name=eridian-pd6-upgrade-$$
docker run -d --rm --name "$name" --privileged --cgroupns=private --network none --tmpfs /run --tmpfs /run/lock \
	-v "$prev:/p/prev.deb:ro" -v "$rc:/p/rc.deb:ro" -v "$drill:/p/settingsdrill:ro" -v "$here:/t:ro" eridian-privlab >/dev/null
rc_=0
docker exec "$name" bash /t/host-pd6-upgrade.sh /p/prev.deb /p/rc.deb /p/settingsdrill "$4" "$5" || rc_=$?
docker rm -f "$name" >/dev/null 2>&1 || true
exit $rc_

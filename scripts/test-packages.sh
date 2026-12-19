#!/bin/sh
# Validate the amd64 .deb in a throwaway local container, offline.
# Usage: scripts/test-packages.sh [pkgdir] [image] [prevdir]
#        (default: dist/pkg, postgres:18 = Debian)
# With prevdir (a directory holding an older meridian_*_amd64.deb) it also
# runs the upgrade / rollback / uninstall drill (test-packages/upgrade-test.sh).
# SKIP_LIFECYCLE=1 skips the clean-install drill (container-test.sh).
# Uses an image that is already present locally; nothing is pulled or published.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
dir=${1:-dist/pkg}
image=${2:-postgres:18}
prevdir=${3:-}
case $dir in /*) ;; *) dir=$root/$dir ;; esac
deb=$(ls "$dir"/meridian_*_amd64.deb | head -n1)

# Static checks that need no container.
for f in "$dir"/*.deb; do dpkg-deb --info "$f" >/dev/null; done

if [ -z "${SKIP_LIFECYCLE:-}" ]; then
	docker run --rm --pull never --network none \
		-v "$dir:/pkg:ro" -v "$root/scripts/test-packages:/t:ro" \
		--entrypoint bash "$image" /t/container-test.sh "/pkg/$(basename "$deb")"
fi

if [ -n "$prevdir" ]; then
	case $prevdir in /*) ;; *) prevdir=$root/$prevdir ;; esac
	prev=$(ls "$prevdir"/meridian_*_amd64.deb | head -n1)
	pv=$(dpkg-deb -f "$prev" Version)
	rv=$(dpkg-deb -f "$deb" Version)
	docker run --rm --pull never --network none \
		-v "$dir:/pkg:ro" -v "$prevdir:/prev:ro" -v "$root/scripts/test-packages:/t:ro" \
		--entrypoint bash "$image" /t/upgrade-test.sh \
		"/prev/$(basename "$prev")" "/pkg/$(basename "$deb")" "$pv" "$rv"
fi

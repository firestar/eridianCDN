#!/bin/sh
# Build Linux .deb and .rpm packages for amd64 and arm64. Local only.
#
# Usage: scripts/package-linux.sh [outdir]        (default: dist)
# Env:   VERSION, COMMIT, SOURCE_DATE_EPOCH as in scripts/build.sh
#
# Output: <outdir>/meridian_<version>_<amd64|arm64>.deb
#         <outdir>/meridian-<ver>-<rel>.<x86_64|aarch64>.rpm  and PACKAGES.sha256
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
out=${1:-dist}
case $out in /*) ;; *) out=$root/$out ;; esac
VERSION=${VERSION:-0.0.0-dev}
SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH:-0}
export VERSION SOURCE_DATE_EPOCH

TARGETS="linux/amd64 linux/arm64" sh "$root/scripts/build.sh" "$out" >/dev/null
cd "$root"
rm -f "$out"/*.deb "$out"/*.rpm "$out"/PACKAGES.sha256
tool=$out/.mkpkg
CGO_ENABLED=0 go build -trimpath -o "$tool" ./tools/mkpkg
for arch in amd64 arm64; do
	"$tool" --binary "$out/meridian-$VERSION-linux-$arch" --arch "$arch" \
		--version "$VERSION" --src packaging/linux --out "$out"
done
rm -f "$tool"
cd "$out"
sha256sum *.deb *.rpm >PACKAGES.sha256
cat PACKAGES.sha256

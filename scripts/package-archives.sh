#!/bin/sh
# Pack the plain downloads from built executables: a tar.gz per Linux
# architecture and a zip for Windows, each with the README and the
# third-party licence notices. Local only; publishes nothing.
#
# Usage: scripts/package-archives.sh BINDIR [outdir]   (default: BINDIR)
#        BINDIR holds eridian-<version>-<os>-<arch>[.exe] from scripts/build.sh
# Env:   VERSION, SOURCE_DATE_EPOCH as in scripts/build.sh
#
# Output: <outdir>/eridian-<version>-linux-<amd64|arm64>.tar.gz
#         <outdir>/eridian-<version>-windows-amd64.zip
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
bin=${1:?usage: package-archives.sh BINDIR [outdir]}
out=${2:-$bin}
case $bin in /*) ;; *) bin=$root/$bin ;; esac
case $out in /*) ;; *) out=$root/$out ;; esac
VERSION=${VERSION:-0.0.0-dev}
SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH:-0}
export VERSION SOURCE_DATE_EPOCH

mkdir -p "$out"
cd "$root"
tool=$out/.mkpkg
CGO_ENABLED=0 go build -trimpath -o "$tool" ./tools/mkpkg
for arch in amd64 arm64; do
	"$tool" --format tar.gz --binary "$bin/eridian-$VERSION-linux-$arch" --arch "$arch" --version "$VERSION" --out "$out"
done
"$tool" --format zip --binary "$bin/eridian-$VERSION-windows-amd64.exe" --arch amd64 --version "$VERSION" --out "$out"
rm -f "$tool"

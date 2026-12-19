#!/bin/sh
# Reproducible cross-platform build. Local only; publishes nothing.
#
# Usage: scripts/build.sh [outdir]        (default: dist)
# Env:   VERSION            default 0.0.0-dev
#        COMMIT             default "unknown"
#        SOURCE_DATE_EPOCH  default 0 (fixed build date => identical bytes)
#        TARGETS            default "linux/amd64 linux/arm64 windows/amd64"
#
# Output: <outdir>/meridian-<version>-<os>-<arch>[.exe] and <outdir>/SHA256SUMS
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
out=${1:-dist}
case $out in /*) ;; *) out=$root/$out ;; esac

VERSION=${VERSION:-0.0.0-dev}
COMMIT=${COMMIT:-unknown}
SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH:-0}
TARGETS=${TARGETS:-"linux/amd64 linux/arm64 windows/amd64"}

if date -u -d "@$SOURCE_DATE_EPOCH" +%Y-%m-%dT%H:%M:%SZ >/dev/null 2>&1; then
	date=$(date -u -d "@$SOURCE_DATE_EPOCH" +%Y-%m-%dT%H:%M:%SZ)
else
	date=$(date -u -r "$SOURCE_DATE_EPOCH" +%Y-%m-%dT%H:%M:%SZ)
fi

pkg=meridian/internal/buildinfo
ldflags="-s -w -buildid= -X $pkg.version=$VERSION -X $pkg.commit=$COMMIT -X $pkg.date=$date"

mkdir -p "$out"
rm -f "$out"/meridian-* "$out"/SHA256SUMS
cd "$root"
for t in $TARGETS; do
	os=${t%/*}
	arch=${t#*/}
	ext=
	[ "$os" = windows ] && ext=.exe
	name=meridian-$VERSION-$os-$arch$ext
	echo "build $name"
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch GOFLAGS=-mod=readonly \
		go build -trimpath -buildvcs=false -ldflags "$ldflags" -o "$out/$name" ./cmd/meridian
done

cd "$out"
if command -v sha256sum >/dev/null 2>&1; then
	sha256sum meridian-* >SHA256SUMS
else
	shasum -a 256 meridian-* >SHA256SUMS
fi
cat SHA256SUMS

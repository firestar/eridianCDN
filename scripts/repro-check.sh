#!/bin/sh
# Build twice into separate dirs, fail if artifact hashes differ.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
a=$root/dist/repro-a
b=$root/dist/repro-b
sh "$root/scripts/build.sh" "$a" >/dev/null
sh "$root/scripts/build.sh" "$b" >/dev/null
if cmp -s "$a/SHA256SUMS" "$b/SHA256SUMS"; then
	echo "reproducible: OK"
	cat "$a/SHA256SUMS"
else
	echo "NOT reproducible" >&2
	diff "$a/SHA256SUMS" "$b/SHA256SUMS" >&2 || true
	exit 1
fi

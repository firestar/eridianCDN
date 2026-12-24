#!/bin/sh
# Local/CI checks: format, vet, race tests, frontend type check (if present).
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

echo "== gofmt"
bad=$(gofmt -l api cmd internal tools)
if [ -n "$bad" ]; then
	echo "unformatted files:" >&2
	echo "$bad" >&2
	exit 1
fi

echo "== go mod verify / tidy"
go mod verify
go mod tidy -diff

echo "== go vet"
go vet ./...

echo "== known vulnerabilities (needs network)"
go run golang.org/x/vuln/cmd/govulncheck@latest ./cmd/eridian

echo "== go test -race"
go test -race -count=1 ./...

if [ -f web/package.json ]; then
	echo "== frontend typecheck"
	(cd web && npm ci --ignore-scripts --no-audit --no-fund && npm run typecheck)
else
	echo "== frontend typecheck skipped (no web/package.json yet)"
fi

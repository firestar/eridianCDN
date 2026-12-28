#!/bin/sh
# Validate .rpm/.deb with the REAL package manager under REAL systemd (PID 1)
# in throwaway local containers. Nothing is published; the test containers run
# with --network none and are removed afterwards.
#
# Usage: scripts/test-packages/systemd/run.sh <v1-pkgdir> <v2-pkgdir> [rpm|deb|all] [amd64|arm64|arm64-user]
#   v1/v2: two package builds (e.g. VERSION=0.9.0 / 0.9.1 scripts/package-linux.sh <dir>);
#   v2 is the upgrade target.
# Env: SUITES  "lifecycle" (default) and/or "upgrade":
#              lifecycle = host-test.sh (install, sandbox, restart, crash,
#              upgrade v1 -> v2, remove, reinstall, all roles, root enroll);
#              upgrade = host-upgrade.sh on a fresh host (install v1, backup,
#              upgrade check, upgrade, rollback = restore + downgrade, roll
#              forward, remove/wipe, clean reinstall);
#              settings = host-settings.sh (card ST6, amd64 only): v1 with
#              a fully populated eridian.json, upgrade, every value imported
#              to runtime settings, shadowed seeds, downgrade from file,
#              roll forward. Needs ERIDIAN_SETTINGS_DRILL = a static
#              linux/amd64 build of tools/settingsdrill.
#      ERIDIAN_PORT_PROBE  a static linux build of tools/portprobe for the
#              arch (card D5): the lifecycle suite then proves the v2 unit
#              binds UDP+TCP 53 as eridian with CAP_NET_BIND_SERVICE only,
#              and checks the in-use and permission messages (amd64).
#      ERIDIAN_NS_DRILL  a static linux build of tools/nsdrill for the arch:
#              the nameserver on its default :53 answers beside the real
#              systemd-resolved (ns-lib.sh). lifecycle: the v2 unit, and that
#              the unit line of 1.4.3 fails the same check; upgrade: v1
#              (1.3.0 or later) before, after and rolled back; only a v1
#              without the fix must be silent. Unset: the suite logs say
#              "port 53 checks SKIPPED: ERIDIAN_NS_DRILL not set".
#      V1_VERSION / V2_VERSION  semver the v1 / v2 binaries print
#              (default 0.9.0 / 0.9.1).
#      ERIDIAN_RESULTS  directory for per-suite logs
#              <arch>-<kind>-<suite>.log (default: a temp dir, printed).
# arm64: the host has no arm64 CPU/KVM/binfmt, so each kind boots a full
# arm64 cloud guest (Fedora 41 / Debian 13) under qemu-system-aarch64 in a
# helper container and runs the same scripts there: real aarch64 kernel,
# real systemd, real seccomp/MDWE/SystemCallArchitectures=native. Images come
# from fetch-arm64-images.sh into $ERIDIAN_ARM64_IMAGES
# (default dist/pkgtest/arm64-images). Slow (TCG), ~5-10 min per kind.
# arm64-user: quick qemu-user check only (real rpm/dpkg unpack, packaged
# binary serves a controller); does not exercise the unit sandbox.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
v1=$(cd "$1" && pwd) v2=$(cd "$2" && pwd)
which=${3:-all} arch=${4:-amd64}
SUITES=${SUITES:-lifecycle} V1_VERSION=${V1_VERSION:-0.9.0} V2_VERSION=${V2_VERSION:-0.9.1}
case $arch in amd64) rarch=x86_64 ;; arm64 | arm64-user) rarch=aarch64 ;; *) echo "bad arch" >&2; exit 2 ;; esac
res=${ERIDIAN_RESULTS:-$(mktemp -d)}
mkdir -p "$res"
res=$(cd "$res" && pwd)
has_suite() { case " $SUITES " in *" $1 "*) return 0 ;; esac; return 1; }
# docker would create a directory for a missing file.
if [ -n "${ERIDIAN_NS_DRILL:-}" ] && { [ ! -f "$ERIDIAN_NS_DRILL" ] || [ ! -x "$ERIDIAN_NS_DRILL" ]; }; then
	echo "ERIDIAN_NS_DRILL=$ERIDIAN_NS_DRILL is not an executable file" >&2
	exit 2
fi
if [ "$arch" = arm64-user ]; then
	docker build -q -t eridian-pkg-qemu -f "$here/Dockerfile.qemu" "$here" >/dev/null
	exec docker run --rm --network none -v "$v1:/p:ro" -v "$here:/t:ro" eridian-pkg-qemu bash /t/arm64-qemu.sh \
		"/p/$(cd "$v1" && ls eridian-*.aarch64.rpm)" "/p/$(cd "$v1" && ls eridian_*_arm64.deb)"
fi
if [ "$arch" = arm64 ]; then
	imgs=${ERIDIAN_ARM64_IMAGES:-$here/../../../dist/pkgtest/arm64-images}
	sh "$here/fetch-arm64-images.sh" "$imgs" >/dev/null
	imgs=$(cd "$imgs" && pwd)
	logs=$(mktemp -d)
	docker build -q -t eridian-pkg-vm -f "$here/Dockerfile.vm" "$here" >/dev/null
	vm() { # kind image pkg1 pkg2
		nsmount=
		[ -n "${ERIDIAN_NS_DRILL:-}" ] && nsmount="-v $(cd "$(dirname "$ERIDIAN_NS_DRILL")" && pwd)/$(basename "$ERIDIAN_NS_DRILL"):/nsd/nsdrill:ro"
		vname=eridian-pkg-vm-$1-$$
		trap 'docker rm -f "$vname" >/dev/null 2>&1' EXIT
		trap 'exit 130' INT TERM
		# shellcheck disable=SC2086 # nsmount is empty or a -v pair
		docker run --rm --name "$vname" --network none $nsmount -v "$imgs:/img:ro" -v "$v1:/v1:ro" -v "$v2:/v2:ro" -v "$here:/t:ro" -v "$logs:/out" \
			-e SUITES="$SUITES" -e V1_VERSION="$V1_VERSION" -e V2_VERSION="$V2_VERSION" \
			eridian-pkg-vm bash /t/arm64-vm.sh "$1" "/img/$2.qcow2" "/v1/$3" "/v2/$4" >"$res/arm64-$1-vm.log" 2>&1
		rc=$?
		cat "$res/arm64-$1-vm.log"
		# Split the guest summary into per-suite logs for callers.
		for s in lifecycle upgrade; do
			has_suite $s || continue
			awk -v s="$s" '$0 ~ "^SUITE " {cur=$2; next} cur==s' "$logs/$1/summary.log" >"$res/arm64-$1-$s.log" 2>/dev/null || true
		done
		return $rc
	}
	status=0
	if [ "$which" = all ] || [ "$which" = rpm ]; then
		vm rpm fedora "$(cd "$v1" && ls eridian-*.aarch64.rpm)" "$(cd "$v2" && ls eridian-*.aarch64.rpm)" || status=1
	fi
	if [ "$which" = all ] || [ "$which" = deb ]; then
		vm deb debian "$(cd "$v1" && ls eridian_*_arm64.deb)" "$(cd "$v2" && ls eridian_*_arm64.deb)" || status=1
	fi
	echo "guest console logs: $logs; suite logs: $res"
	exit $status
fi

one() { # kind image suite script args...
	kind=$1 img=eridian-systemd-$1-$arch df=$here/Dockerfile.$2 suite=$3 script=$4
	shift 4
	docker build -q -t "$img" -f "$df" "$here" >/dev/null
	name=eridian-systemd-test-$kind-$suite-$arch-$$
	drillmount=
	[ -n "${ERIDIAN_SETTINGS_DRILL:-}" ] && drillmount="-v $(cd "$(dirname "$ERIDIAN_SETTINGS_DRILL")" && pwd):/d:ro"
	[ -n "${ERIDIAN_PORT_PROBE:-}" ] && drillmount="$drillmount -v $(cd "$(dirname "$ERIDIAN_PORT_PROBE")" && pwd)/$(basename "$ERIDIAN_PORT_PROBE"):/pp/portprobe:ro"
	[ -n "${ERIDIAN_NS_DRILL:-}" ] && drillmount="$drillmount -v $(cd "$(dirname "$ERIDIAN_NS_DRILL")" && pwd)/$(basename "$ERIDIAN_NS_DRILL"):/nsd/nsdrill:ro"
	# shellcheck disable=SC2086 # drillmount is empty or -v pairs
	docker run -d --rm --name "$name" --privileged --cgroupns=private \
		--network none --tmpfs /run --tmpfs /run/lock $drillmount \
		-v "$v1:/v1:ro" -v "$v2:/v2:ro" -v "$here:/t:ro" "$img" >/dev/null
	rc=0
	docker exec "$name" bash "/t/$script" "$kind" "$@" >"$res/$arch-$kind-$suite.log" 2>&1 || rc=$?
	cat "$res/$arch-$kind-$suite.log"
	docker rm -f "$name" >/dev/null 2>&1 || true
	return $rc
}
both() { # kind image pkg1 pkg2
	st=0
	if has_suite lifecycle; then one "$1" "$2" lifecycle host-test.sh "/v1/$3" "/v2/$4" "$V2_VERSION" || st=1; fi
	if has_suite upgrade; then one "$1" "$2" upgrade host-upgrade.sh "/v1/$3" "/v2/$4" "$V1_VERSION" "$V2_VERSION" || st=1; fi
	if has_suite settings; then
		[ -n "${ERIDIAN_SETTINGS_DRILL:-}" ] || { echo "settings suite needs ERIDIAN_SETTINGS_DRILL" >&2; return 1; }
		one "$1" "$2" settings host-settings.sh "/v1/$3" "/v2/$4" "/d/$(basename "$ERIDIAN_SETTINGS_DRILL")" "$V1_VERSION" "$V2_VERSION" || st=1
	fi
	return $st
}
status=0
if [ "$which" = all ] || [ "$which" = rpm ]; then
	both rpm fedora "$(cd "$v1" && ls eridian-*."$rarch".rpm)" "$(cd "$v2" && ls eridian-*."$rarch".rpm)" || status=1
fi
if [ "$which" = all ] || [ "$which" = deb ]; then
	both deb debian "$(cd "$v1" && ls eridian_*_"$arch".deb)" "$(cd "$v2" && ls eridian_*_"$arch".deb)" || status=1
fi
echo "suite logs: $res"
exit $status

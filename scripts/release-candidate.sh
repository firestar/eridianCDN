#!/bin/sh
# Build, sign and verify an Eridian release candidate. LOCAL ONLY: nothing is
# uploaded, tagged, published or deployed. See docs/release.md.
#
# Usage: scripts/release-candidate.sh [outdir]      (default: dist/rc/<version>)
# Env:   VERSION          candidate version            (default 1.0.0-rc.1)
#        PREV_VERSION     baseline for the upgrade/rollback drill, built from
#                         this tree with that version stamp (default 0.9.0)
#        COMMIT, SOURCE_DATE_EPOCH as in scripts/build.sh
#        SIGNING_KEY      key from `go run ./tools/signpkg genkey`; unset =>
#                         a throwaway TEST key in a temp dir, deleted on exit
#        KEY_KIND         test (default) | release — only the release owner
#        CONTAINER_TESTS  auto (default: run every drill whose docker images are
#                         local; nothing is pulled) | no; the port53 checks are
#                         mandatory and fail when their hosts do not run
#        TEST_IMAGE       local Debian-family image (default postgres:18)
#        ERIDIAN_ARM64_IMAGES  arm64 cloud images for the qemu guests
#                         (default dist/pkgtest/arm64-images; never downloaded here)
#        WINDOWS_EVIDENCE dir with checks.tsv + inputs.sha256 from the Windows
#                         device (default docs/evidence/windows-msi)
#        WINDOWS_MSI      MSI built there (default dist/windows-msi/Eridian-Node-<v>-x64.msi)
#        EXTRA_CHECKS     TSV of further checks run elsewhere
#
# Output: <outdir>/ binaries, .deb, .rpm, sbom.spdx.json, release-manifest.json,
#         RELEASE-NOTES.md, SHA256SUMS, a .sig next to each, evidence/*.log.
# Exit 1 if any check failed or the final verify fails; the manifest and
# notes are still written so the failure is on record.
set -eu
export LC_ALL=C
root=$(cd "$(dirname "$0")/.." && pwd)
VERSION=${VERSION:-1.0.0-rc.1}
PREV_VERSION=${PREV_VERSION:-0.9.0}
COMMIT=${COMMIT:-unknown}
SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH:-0}
KEY_KIND=${KEY_KIND:-test}
CONTAINER_TESTS=${CONTAINER_TESTS:-auto}
TEST_IMAGE=${TEST_IMAGE:-postgres:18}
WINDOWS_EVIDENCE=${WINDOWS_EVIDENCE:-docs/evidence/windows-msi}
WINDOWS_MSI=${WINDOWS_MSI:-dist/windows-msi/Eridian-Node-$VERSION-x64.msi}
arm64imgs=${ERIDIAN_ARM64_IMAGES:-dist/pkgtest/arm64-images}
case $WINDOWS_EVIDENCE in /*) ;; *) WINDOWS_EVIDENCE=$root/$WINDOWS_EVIDENCE ;; esac
case $WINDOWS_MSI in /*) ;; *) WINDOWS_MSI=$root/$WINDOWS_MSI ;; esac
case $arm64imgs in /*) ;; *) arm64imgs=$root/$arm64imgs ;; esac
export VERSION COMMIT SOURCE_DATE_EPOCH
out=${1:-dist/rc/$VERSION}
case $out in /*) ;; *) out=$root/$out ;; esac

# Only a directory this script created (marker .eridian-rc) may be replaced.
if [ -e "$out" ] && [ -n "$(ls -A "$out")" ] && [ ! -f "$out/.eridian-rc" ]; then
	echo "release-candidate: $out exists and is not a previous candidate; refusing to overwrite" >&2
	exit 1
fi
if [ "$KEY_KIND" = release ] && [ -z "${SIGNING_KEY:-}" ]; then
	echo "release-candidate: KEY_KIND=release needs SIGNING_KEY" >&2
	exit 1
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/eridian-rc.XXXXXX")
trap 'rm -rf "$work"' EXIT INT TERM
checks=$work/checks.tsv
: >"$checks"
failed=0
record() { # id status detail
	printf '%s\t%s\t%s\n' "$1" "$2" "$3" >>"$checks"
	echo "check $1: $2 $3"
	[ "$2" != fail ] || failed=1
}

if [ -n "${EXTRA_CHECKS:-}" ]; then
	case $EXTRA_CHECKS in /*) ;; *) EXTRA_CHECKS=$root/$EXTRA_CHECKS ;; esac
fi

# Build from a frozen snapshot so edits made to the working tree while this
# runs (other workers, editors) cannot mix into the candidate.
echo "== source snapshot"
src=$work/src
mkdir -p "$src"
tar -C "$root" --exclude=./dist --exclude=./web/node_modules --exclude=./graphify-out --exclude=./.git --exclude=./.release-keys \
	-cf - . | tar -C "$src" -xf -
srcsum=$(cd "$src" && find . -type f -print0 | sort -z | xargs -0 sha256sum | sha256sum | cut -d' ' -f1)
echo "source sha256 $srcsum"
cd "$src"
echo "== tools"
CGO_ENABLED=0 go build -trimpath -o "$work/release" ./tools/release
CGO_ENABLED=0 go build -trimpath -o "$work/signpkg" ./tools/signpkg
for a in amd64 arm64; do # runs inside the systemd test hosts (port 53 checks)
	CGO_ENABLED=0 GOOS=linux GOARCH=$a go build -trimpath -o "$work/nsdrill-$a" ./tools/nsdrill
done

# assemble DIR: binaries for every target, Linux packages and the SBOM.
assemble() {
	d=$1
	sh scripts/build.sh "$d/bin" >/dev/null
	sh scripts/package-linux.sh "$d/pkg" >/dev/null
	mkdir -p "$d/out"
	cp "$d/bin/eridian-$VERSION-"* "$d/pkg/"*.deb "$d/pkg/"*.rpm "$d/out/"
	(cd "$d/out" && "$work/release" sbom -version "$VERSION" -lock "$src/web/package-lock.json" \
		-out sbom.spdx.json eridian* >/dev/null)
	(cd "$d/out" && sha256sum -- *) >"$d/sums"
}

echo "== build twice (reproducibility; second build with an empty GOCACHE)"
assemble "$work/a"
(
	export GOCACHE="$work/gocache-b"
	assemble "$work/b"
)
if cmp -s "$work/a/sums" "$work/b/sums"; then
	record reproducible pass "two builds (shared and empty GOCACHE) of binaries, .deb, .rpm and SBOM from source snapshot sha256:$srcsum are byte-identical ($(wc -l <"$work/a/sums" | tr -d ' ') files)"
else
	record reproducible fail "artifact digests differ between builds: $(diff "$work/a/sums" "$work/b/sums" | tr '\n' ' ')"
fi

rm -rf "$out"
mkdir -p "$out/evidence"
cp "$work/a/out/"* "$out/"
: >"$out/.eridian-rc"

# The MSI and the native Windows evidence come from the Peckboard device
# 'windows' (installer/windows/*.ps1, see docs/release.md). They count only if
# that run used the exact exe of this candidate (reproducible build) and the
# MSI file is the one it tested.
winexe=eridian-$VERSION-windows-amd64.exe
winmsi=Eridian-Node-$VERSION-x64.msi
win_ev=no
winref="no native evidence in $WINDOWS_EVIDENCE (run installer/windows/test-msi.ps1 + test-msi-upgrade.ps1 on Peckboard device 'windows'; never a hosted runner)"
if [ -f "$WINDOWS_EVIDENCE/checks.tsv" ] && [ -f "$WINDOWS_EVIDENCE/inputs.sha256" ]; then
	want_exe=$(awk -v f="$winexe" '$2==f{print $1}' "$WINDOWS_EVIDENCE/inputs.sha256")
	want_msi=$(awk -v f="$winmsi" '$2==f{print $1}' "$WINDOWS_EVIDENCE/inputs.sha256")
	have_exe=$(sha256sum "$out/$winexe" | cut -d' ' -f1)
	if [ -z "$want_exe" ]; then
		winref="$WINDOWS_EVIDENCE is not for $winexe"
	elif [ "$want_exe" != "$have_exe" ]; then
		winref="$WINDOWS_EVIDENCE was produced from $winexe sha256:$want_exe, this candidate's is sha256:$have_exe; rerun on the Windows device"
	elif [ ! -f "$WINDOWS_MSI" ]; then
		winref="evidence matches the exe but the tested MSI $WINDOWS_MSI is missing"
	elif [ "$(sha256sum "$WINDOWS_MSI" | cut -d' ' -f1)" != "$want_msi" ]; then
		winref="$WINDOWS_MSI is not the MSI that was tested (want sha256:$want_msi)"
	else
		cp "$WINDOWS_MSI" "$out/$winmsi"
		win_ev=yes
	fi
fi
echo "== signing key ($KEY_KIND)"
if [ -n "${SIGNING_KEY:-}" ]; then
	key=$SIGNING_KEY
else
	key=$work/test-signing.key
	"$work/signpkg" genkey -out "$key" >/dev/null
fi
pub=$("$work/signpkg" pub -key "$key")
echo "public key $pub"

echo "== sign artifacts"
# The Windows installer is Eridian-Node-<v>-x64.msi.
"$work/signpkg" sign -key "$key" "$out"/[Ee]ridian* "$out/sbom.spdx.json" >/dev/null
bad=
for f in "$out"/[Ee]ridian* "$out/sbom.spdx.json"; do
	case $f in *.sig) continue ;; esac
	"$work/signpkg" verify -pub "$pub" "$f" 2>/dev/null || bad="$bad $(basename "$f")"
done
if [ -z "$bad" ]; then record signatures pass "every artifact .sig verifies against $pub"; else record signatures fail "bad:$bad"; fi

echo "== static package checks"
haspath() { awk -v p="$1" -v col="$2" '$col==p{f=1} END{exit !f}'; } # stdin listing has path p in column col
case $VERSION in *-*) debver=${VERSION%%-*}~${VERSION#*-} ;; *) debver=$VERSION ;; esac
for arch in amd64 arm64; do
	f=$out/eridian_${VERSION}_$arch.deb
	if ! command -v dpkg-deb >/dev/null 2>&1; then
		record "package-static:linux-$arch-deb" skip "dpkg-deb not installed"
	elif dpkg-deb --info "$f" >/dev/null 2>&1 &&
		[ "$(dpkg-deb -f "$f" Version)" = "$debver" ] && [ "$(dpkg-deb -f "$f" Architecture)" = "$arch" ] &&
		dpkg-deb --contents "$f" | haspath ./usr/bin/eridian 6 &&
		dpkg-deb --contents "$f" | haspath ./usr/lib/systemd/system/eridian.service 6 &&
		dpkg-deb --contents "$f" | haspath ./usr/share/doc/eridian/THIRD-PARTY-NOTICES.txt 6; then
		record "package-static:linux-$arch-deb" pass "dpkg-deb parses; Version $debver, Architecture $arch, binary, unit and licence notices present"
	else
		record "package-static:linux-$arch-deb" fail "dpkg-deb metadata/contents check failed for $(basename "$f")"
	fi
done
have_docker=no
if [ "$CONTAINER_TESTS" != no ] && command -v docker >/dev/null 2>&1; then have_docker=yes; fi
img_ok() { [ "$have_docker" = yes ] || return 1; for i; do docker image inspect "$i" >/dev/null 2>&1 || return 1; done; }
rpmimg=eridian-systemd-rpm-amd64 # Fedora 41 + systemd, built by scripts/test-packages/systemd/run.sh
for arch in x86_64 aarch64; do
	goarch=amd64
	[ "$arch" = aarch64 ] && goarch=arm64
	f=$(ls "$out"/eridian-*."$arch".rpm)
	n=$(basename "$f")
	case $VERSION in *-*) rpmver=${VERSION%%-*}-$(echo "${VERSION#*-}" | tr - .) ;; *) rpmver=$VERSION-1 ;; esac
	# rpm on this host, else the real rpm of the local Fedora test image.
	if command -v rpm >/dev/null 2>&1; then
		rpmq() { rpm "$@"; }
		rpmf=$f where="host rpm $(rpm --version | cut -d' ' -f3)"
	elif img_ok "$rpmimg"; then
		rpmq() { docker run --rm --network none -v "$out:/p:ro" "$rpmimg" rpm "$@"; }
		rpmf=/p/$n where="rpm of local image $rpmimg (Fedora 41)"
	else
		rpmq() { return 1; }
		rpmf= where=
	fi
	if [ -z "$where" ]; then
		record "package-static:linux-$goarch-rpm" skip "rpm not installed and no local $rpmimg image"
	elif rpmq -K --nosignature "$rpmf" >/dev/null 2>&1 &&
		[ "$(rpmq -qp --nosignature --qf '%{ARCH} %{VERSION}-%{RELEASE}' "$rpmf" 2>/dev/null)" = "$arch $rpmver" ] &&
		rpmq -qpl --nosignature "$rpmf" 2>/dev/null | haspath /usr/bin/eridian 1 &&
		rpmq -qpl --nosignature "$rpmf" 2>/dev/null | haspath /usr/lib/systemd/system/eridian.service 1 &&
		rpmq -qpl --nosignature "$rpmf" 2>/dev/null | haspath /usr/share/doc/eridian/THIRD-PARTY-NOTICES.txt 1; then
		record "package-static:linux-$goarch-rpm" pass "$where: rpm -K digests ok, $arch $rpmver, binary, unit and licence notices present in $n"
	else
		record "package-static:linux-$goarch-rpm" fail "$where could not verify $n (rpm -K / -qp / -qpl)"
	fi
done

echo "== binary smoke"
qemuimg=eridian-pkg-qemu # Debian + qemu-user-static, built by run.sh arm64-user
for t in linux-amd64 linux-arm64; do
	b=$out/eridian-$VERSION-$t
	v= how=
	if v=$("$b" version 2>/dev/null); then
		how="native $(uname -m)"
	elif [ "$t" = linux-arm64 ] && img_ok "$qemuimg" &&
		v=$(docker run --rm --network none -v "$out:/p:ro" "$qemuimg" qemu-aarch64-static "/p/$(basename "$b")" version 2>/dev/null); then
		how="qemu-aarch64-static user emulation in local image $qemuimg (no arm64 host)"
	fi
	if [ -z "$how" ]; then
		record "smoke:$t-bin" skip "cannot execute $t binary on $(uname -m) host (no native host or emulation image)"
	else
		case $v in "eridian $VERSION "*) record "smoke:$t-bin" pass "$v ($how)" ;; *) record "smoke:$t-bin" fail "version printed: $v ($how)" ;; esac
	fi
done

echo "== container drills"
if img_ok "$TEST_IMAGE" || img_ok $rpmimg || img_ok eridian-pkg-vm; then
	VERSION=$PREV_VERSION sh scripts/package-linux.sh "$work/prev" >/dev/null
fi
if img_ok "$TEST_IMAGE"; then
	if sh scripts/test-packages.sh "$out" "$TEST_IMAGE" >"$out/evidence/lifecycle-linux-amd64-deb.log" 2>&1; then
		record lifecycle:linux-amd64-deb pass "clean install, run as service user, restart, remove, reinstall, backup/restore, purge, node-role install, bad role ($TEST_IMAGE, offline)"
	else
		record lifecycle:linux-amd64-deb fail "see evidence/lifecycle-linux-amd64-deb.log: $(tail -n1 "$out/evidence/lifecycle-linux-amd64-deb.log")"
	fi
	if SKIP_LIFECYCLE=1 sh scripts/test-packages.sh "$out" "$TEST_IMAGE" "$work/prev" >"$out/evidence/upgrade-rollback-linux-amd64-deb.log" 2>&1; then
		record upgrade-rollback:linux-amd64-deb pass "install $PREV_VERSION -> upgrade $VERSION -> rollback (restore + downgrade) -> roll forward -> remove/purge/wipe -> clean reinstall ($TEST_IMAGE, offline)"
	else
		record upgrade-rollback:linux-amd64-deb fail "see evidence/upgrade-rollback-linux-amd64-deb.log: $(tail -n1 "$out/evidence/upgrade-rollback-linux-amd64-deb.log")"
	fi
else
	record lifecycle:linux-amd64-deb skip "docker or local image $TEST_IMAGE unavailable (CONTAINER_TESTS=$CONTAINER_TESTS)"
	record upgrade-rollback:linux-amd64-deb skip "docker or local image $TEST_IMAGE unavailable"
fi

# Real package manager under real systemd (scripts/test-packages/systemd):
# amd64 rpm in a privileged Fedora container, arm64 rpm/deb in full
# qemu-system-aarch64 guests (Fedora 41 / Debian 13 cloud images). Each runs
# the lifecycle suite (host-test.sh) and the upgrade/rollback suite
# (host-upgrade.sh) with PREV_VERSION -> VERSION. --network none throughout.
# ERIDIAN_NS_DRILL turns on the port 53 checks of both suites. They are
# mandatory: port53:<host> fails when they were skipped or did not run.
pkgres=$work/pkgres
mkdir -p "$pkgres"
sysd() { # arch kind
	ERIDIAN_RESULTS=$pkgres SUITES="lifecycle upgrade" V1_VERSION=$PREV_VERSION V2_VERSION=$VERSION \
		ERIDIAN_NS_DRILL=$work/nsdrill-$1 ERIDIAN_ARM64_IMAGES=$arm64imgs \
		sh scripts/test-packages/systemd/run.sh "$work/prev" "$out" "$2" "$1" \
		>"$pkgres/run-$1-$2.out" 2>&1
}
sysd_record() { # arch kind where
	ns_bad=
	for s in lifecycle upgrade; do
		log=$pkgres/$1-$2-$s.log
		case $s in
		lifecycle) id=lifecycle:linux-$1-$2 want="ALL PASSED ($2)"
			detail="install $PREV_VERSION, sandbox applied (uid eridian, seccomp, NoNewPrivs, no caps, ProtectSystem=strict), restart keeps token, owner setup, crash restart, upgrade to $VERSION, remove keeps state, reinstall, all four roles 20s under sandbox, root enroll ownership" ;;
		upgrade) id=upgrade-rollback:linux-$1-$2 want="ALL PASSED (upgrade-rollback $2)"
			detail="install $PREV_VERSION + owner + backup -> upgrade check with $VERSION binary -> upgrade (service restarted on new binary, config/CA/owner kept) -> rollback (stop, restore, package downgrade) -> roll forward -> remove/wipe -> clean reinstall gets new CA" ;;
		esac
		ev=evidence/$(echo "$id" | tr : -).log
		if [ -f "$log" ]; then cp "$log" "$out/$ev"; else cp "$pkgres/run-$1-$2.out" "$out/$ev" 2>/dev/null || : >"$out/$ev"; fi
		host=$(awk '/^host:/{sub(/^host: /,""); print; exit}' "$out/$ev")
		if grep -qF "$want" "$out/$ev"; then
			record "$id" pass "$detail ($3; $host)"
		else
			record "$id" fail "see $ev: $(grep -m1 '^FAIL' "$out/$ev" || tail -n1 "$out/$ev")"
		fi
		if grep -qF 'port 53 checks SKIPPED' "$out/$ev"; then
			ns_bad="$ns_bad $s: port 53 checks SKIPPED, see $ev;"
		elif ! grep -qF "$want" "$out/$ev" || ! grep -q '^ok: .*DNS answered over UDP and TCP on' "$out/$ev"; then
			ns_bad="$ns_bad $s: port 53 checks did not complete, see $ev;"
		fi
	done
	if [ -z "$ns_bad" ]; then
		record "port53:linux-$1-$2" pass "nameserver on its default :53 answers over UDP and TCP beside the real systemd-resolved: packaged unit, after the upgrade to $VERSION and after roll forward; the same check fails with the unit line of 1.4.3 ($3)"
	else
		record "port53:linux-$1-$2" fail "${ns_bad# }"
	fi
}
port53_missing() { # arch kind
	record "port53:linux-$1-$2" fail "port 53 checks did not run: systemd suites skipped (see lifecycle:linux-$1-$2); a release candidate needs them"
}
if img_ok $rpmimg; then
	sysd amd64 rpm || true
	sysd_record amd64 rpm "real dnf + systemd PID 1 in privileged local container $rpmimg, --network none"
else
	record lifecycle:linux-amd64-rpm skip "docker or local image $rpmimg unavailable (build it once with scripts/test-packages/systemd/run.sh)"
	record upgrade-rollback:linux-amd64-rpm skip "docker or local image $rpmimg unavailable"
	port53_missing amd64 rpm
fi
if img_ok eridian-pkg-vm && [ -s "$arm64imgs/fedora.qcow2" ] && [ -s "$arm64imgs/debian.qcow2" ]; then
	echo "booting arm64 rpm + deb guests in parallel (qemu TCG, ~10-20 min)"
	sysd arm64 rpm &
	p_rpm=$!
	sysd arm64 deb &
	p_deb=$!
	wait $p_rpm || true
	wait $p_deb || true
	vmwhere="full arm64 guest under qemu-system-aarch64 TCG (real aarch64 kernel + systemd), --network none"
	sysd_record arm64 rpm "real dnf, $vmwhere"
	sysd_record arm64 deb "real apt, $vmwhere"
else
	for k in rpm deb; do
		record lifecycle:linux-arm64-$k skip "no arm64 host; local image eridian-pkg-vm or arm64 cloud images in $arm64imgs missing (scripts/test-packages/systemd/fetch-arm64-images.sh)"
		record upgrade-rollback:linux-arm64-$k skip "no arm64 host; eridian-pkg-vm or arm64 cloud images missing"
		port53_missing arm64 $k
	done
fi

# Native Windows results (see the fold-in above).
if [ "$win_ev" = yes ]; then
	record provenance:windows-amd64-msi pass "$winmsi and native evidence from $WINDOWS_EVIDENCE were produced from this candidate's $winexe (sha256:$have_exe)"
	cat "$WINDOWS_EVIDENCE/checks.tsv" >>"$checks"
	printf '\n' >>"$checks"
	cp "$WINDOWS_EVIDENCE/"*.log "$out/evidence/" 2>/dev/null || true
	echo "merged native Windows checks from $WINDOWS_EVIDENCE"
else
	record smoke:windows-amd64-exe skip "cross-built only; $winref"
	record lifecycle:windows-amd64-msi skip "MSI not in this candidate; $winref"
	record upgrade-rollback:windows-amd64-msi skip "MSI not in this candidate; $winref"
fi
# EXTRA_CHECKS: results produced elsewhere (e.g. the Windows MSI card), same
# TSV format; later lines override earlier ones for the same id.
if [ -n "${EXTRA_CHECKS:-}" ]; then
	cat "$EXTRA_CHECKS" >>"$checks"
	echo "merged external checks from $EXTRA_CHECKS"
fi
# Final status per id (later lines win, as in tools/release readChecks): any
# fail, including one from EXTRA_CHECKS, makes the run exit 1.
if awk -F '\t' '!/^[ \t]*(#|$)/{s[$1]=$2} END{for(k in s) if(s[k]=="fail") exit 0; exit 1}' "$checks"; then
	failed=1
fi
cp "$checks" "$out/evidence/checks.tsv"

echo "== manifest and notes"
notes=
[ -f "docs/release/notes-$VERSION.md" ] && notes=docs/release/notes-$VERSION.md
"$work/release" manifest -dir "$out" -version "$VERSION" -commit "$COMMIT" -pub "$pub" \
	-key-kind "$KEY_KIND" -checks "$checks" ${notes:+-notes "$notes"}
"$work/signpkg" sign -key "$key" "$out/release-manifest.json" "$out/RELEASE-NOTES.md" >/dev/null
(
	cd "$out"
	for f in *; do
		case $f in *.sig | SHA256SUMS) continue ;; esac
		if [ -f "$f" ]; then sha256sum -- "$f"; fi
	done >SHA256SUMS
)
"$work/signpkg" sign -key "$key" "$out/SHA256SUMS" >/dev/null

echo "== final verify"
"$work/release" verify -dir "$out" -pub "$pub" || failed=1
echo "candidate: $out (publication WITHHELD, production rollout NOT APPROVED)"
exit $failed

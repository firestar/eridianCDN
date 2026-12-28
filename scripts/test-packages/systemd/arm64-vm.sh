#!/bin/bash
# Runs INSIDE the amd64 helper container (Dockerfile.vm). Boots a throwaway
# arm64 cloud image under qemu-system-aarch64 (full-system TCG: real aarch64
# kernel, real systemd PID 1, real seccomp/MDWE), feeds it the packages and
# host-test.sh on a NoCloud seed ISO, and collects the result from a
# virtio console. The guest NIC is slirp with restrict=on: DHCP only, no
# route out. The base image is mounted read-only; writes go to an overlay.
# Usage: arm64-vm.sh rpm|deb <base.qcow2> <v1-package> <v2-package>
# Env (see run.sh): SUITES, V1_VERSION, V2_VERSION.
set -uo pipefail
kind=$1 base=$2 p1=$3 p2=$4
SUITES=${SUITES:-lifecycle}
w=$(mktemp -d)
mkdir -p "$w/seed/t/v1" "$w/seed/t/v2"
cp /t/host-test.sh /t/host-upgrade.sh /t/arm64-guest.sh /t/ns-lib.sh "$w/seed/t/"
[ ! -f /nsd/nsdrill ] || cp /nsd/nsdrill "$w/seed/t/nsdrill"
cp "$p1" "$w/seed/t/v1/"
cp "$p2" "$w/seed/t/v2/"
echo "$kind" >"$w/seed/t/kind"
echo "$SUITES" >"$w/seed/t/suites"
echo "${V1_VERSION:-0.9.0}" >"$w/seed/t/v1ver"
echo "${V2_VERSION:-0.9.1}" >"$w/seed/t/v2ver"
cat >"$w/seed/meta-data" <<EOF
instance-id: eridian-arm64-$kind-$$
local-hostname: eridian-arm64-$kind
EOF
cat >"$w/seed/user-data" <<'EOF'
#cloud-config
runcmd:
  - [sh, -c, "mkdir -p /mnt/seed && mount -o ro $(blkid -L cidata) /mnt/seed && cp -r /mnt/seed/t /root/t && umount /mnt/seed && systemd-run --no-block --unit=eridian-arm64-test /bin/bash /root/t/arm64-guest.sh"]
EOF
genisoimage -quiet -output "$w/seed.iso" -volid cidata -joliet -rock "$w/seed" || exit 1
qemu-img create -q -f qcow2 -b "$base" -F qcow2 "$w/disk.qcow2" 20G || exit 1
out=/out/$kind
mkdir -p "$out"
: >"$out/result.log"
echo "booting arm64 $kind guest (TCG; several minutes)..."
timeout 5400 qemu-system-aarch64 -M virt -accel tcg,thread=multi -cpu max,pauth-impdef=on -smp 8 -m 4096 \
	-bios /usr/share/qemu-efi-aarch64/QEMU_EFI.fd -no-reboot -nographic -monitor none \
	-drive if=virtio,file="$w/disk.qcow2",format=qcow2 \
	-drive if=virtio,file="$w/seed.iso",format=raw,readonly=on \
	-nic user,model=virtio-net-pci,restrict=on \
	-device virtio-serial-device -chardev file,id=res,path="$out/result.log" -device virtserialport,chardev=res,name=eridian.result \
	</dev/null >"$out/console.log" 2>&1
qrc=$?
rm -rf "$w"
# Guest writes to a dedicated virtio-serial port (result.log; not a tty, so
# no getty can hang it up), else to the serial console (console.log).
res=$out/result.log
grep -q '^RESULT rc=' "$res" || res=$out/console.log
tr -d '\r' <"$res" | awk '/^(guest|selinux|host|ok|FAIL|diag|RESULT|SUITE|ALL PASSED|Warning|error|port 53 checks|  (unit|server|udp|tcp) )/' >"$out/summary.log"
cat "$out/summary.log"
[ $qrc = 0 ] || { echo "FAIL: qemu exit $qrc (124 = timeout); see $out/console.log" >&2; tail -n 20 "$out/console.log" >&2; exit 1; }
grep -q '^RESULT rc=0' "$out/summary.log" || { tail -n 40 "$res"; exit 1; }
case " $SUITES " in *" lifecycle "*) grep -q "^ALL PASSED ($kind)" "$out/summary.log" || exit 1 ;; esac
case " $SUITES " in *" upgrade "*) grep -q "^ALL PASSED (upgrade-rollback $kind)" "$out/summary.log" || exit 1 ;; esac

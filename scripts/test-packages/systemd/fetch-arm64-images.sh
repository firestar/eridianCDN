#!/bin/sh
# Download the public arm64 cloud images used by arm64-vm.sh and verify them
# against the distributions' published checksums. No accounts, no cloud spend.
# Usage: fetch-arm64-images.sh <dir>   (dir gets fedora.qcow2 + debian.qcow2)
set -eu
d=$1
mkdir -p "$d"
cd "$d"
fed=https://archives.fedoraproject.org/pub/archive/fedora/linux/releases/41/Cloud/aarch64/images
fimg=Fedora-Cloud-Base-Generic-41-1.4.aarch64.qcow2
deb=https://cloud.debian.org/images/cloud/trixie/latest
dimg=debian-13-genericcloud-arm64.qcow2
if [ ! -s fedora.qcow2 ]; then
	curl -fL -o "$fimg.part" "$fed/$fimg"
	curl -fsL -o fedora.CHECKSUM "$fed/Fedora-Cloud-41-1.4-aarch64-CHECKSUM"
	want=$(awk -v f="($fimg)" '$1=="SHA256" && $2==f {print $4}' fedora.CHECKSUM)
	[ -n "$want" ] && [ "$(sha256sum "$fimg.part" | cut -d' ' -f1)" = "$want" ] || { echo "fedora checksum mismatch" >&2; exit 1; }
	mv "$fimg.part" fedora.qcow2
fi
if [ ! -s debian.qcow2 ]; then
	curl -fL -o "$dimg.part" "$deb/$dimg"
	curl -fsL -o debian.SHA512SUMS "$deb/SHA512SUMS"
	want=$(awk -v f="$dimg" '$2==f {print $1}' debian.SHA512SUMS)
	[ -n "$want" ] && [ "$(sha512sum "$dimg.part" | cut -d' ' -f1)" = "$want" ] || { echo "debian checksum mismatch" >&2; exit 1; }
	mv "$dimg.part" debian.qcow2
fi
echo "images ok in $d"

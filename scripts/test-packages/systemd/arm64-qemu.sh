#!/bin/bash
# Runs INSIDE a throwaway amd64 Debian container with qemu-user-static and rpm
# installed (no binfmt needed): the real rpm/dpkg tools unpack the arm64
# packages, then the packaged arm64 binary is executed under qemu-aarch64 and
# serves a controller. Usage: arm64-qemu.sh <aarch64.rpm> <arm64.deb>
set -uo pipefail
rpmf=$1 debf=$2
fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }
q=qemu-aarch64-static

rpm -qp --qf '%{ARCH} %{VERSION}\n' "$rpmf" | grep -q '^aarch64 ' || fail "rpm arch"
rpm -K --nosignature "$rpmf" >/dev/null || fail "rpm digest check"
rpm -i --ignorearch --nodeps --noscripts --root /tmp/rpmroot --dbpath /var/lib/rpm "$rpmf" 2>/tmp/rpmi.err || { cat /tmp/rpmi.err; fail "rpm -i aarch64"; }
rpm --root /tmp/rpmroot -V --nodeps meridian || fail "rpm -V"
ok "real rpm installs + verifies aarch64 package (ignorearch, chroot db)"
[ "$(dpkg-deb -f "$debf" Architecture)" = arm64 ] || fail "deb arch"
dpkg-deb -x "$debf" /tmp/debroot || fail "dpkg-deb -x"
ok "dpkg-deb unpacks arm64 package"

for root in /tmp/rpmroot /tmp/debroot; do
	b=$root/usr/bin/meridian
	file -b "$b" | grep -q 'ARM aarch64' || fail "$b not aarch64: $(file -b "$b")"
	v=$($q "$b" version 2>&1 | head -n1) || fail "exec $b"
	rm -rf /var/lib/meridian
	$q "$b" config example --role controller >/tmp/c.json || fail "config example"
	$q "$b" config validate --config /tmp/c.json >/dev/null || fail "config validate"
	$q "$b" run --config /tmp/c.json >/tmp/run.log 2>&1 &
	pid=$!
	up=no
	for _ in $(seq 300); do
		[ "$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:7400/healthz)" = 200 ] && { up=yes; break; }
		sleep 0.2
	done
	[ $up = yes ] || { tail -n 20 /tmp/run.log; fail "arm64 controller not serving"; }
	curl -s http://127.0.0.1:7400/api/v1/setup | grep -q '"bootstrapped":false' || fail "setup status"
	kill -TERM $pid; wait $pid || fail "arm64 unclean exit"
	ok "arm64 binary from $(basename $root) runs under qemu: $v; controller served /healthz and exited cleanly"
done
echo "ALL PASSED (arm64 qemu-user)"

#!/bin/bash
# Runs INSIDE the arm64 guest (transient unit started by cloud-init, see
# arm64-vm.sh): host-test.sh and/or host-upgrade.sh against the native arm64
# kernel/systemd, output to the virtio console, then power off so qemu exits.
# Each suite starts with a "SUITE <name>" line so run.sh can split the log.
out=/dev/virtio-ports/eridian.result
for _ in $(seq 100); do [ -e $out ] && break; sleep 0.3; done
[ -e $out ] || out=/dev/ttyAMA0
exec >$out 2>&1
kind=$(cat /root/t/kind)
suites=$(cat /root/t/suites 2>/dev/null || echo lifecycle)
v1ver=$(cat /root/t/v1ver 2>/dev/null || echo 0.9.0)
v2ver=$(cat /root/t/v2ver 2>/dev/null || echo 0.9.1)
echo "guest: $(uname -srm); seccomp actions: $(cat /proc/sys/kernel/seccomp/actions_avail 2>/dev/null)"
command -v getenforce >/dev/null && echo "selinux: $(getenforce)"
# Same places as run.sh mounts them on amd64.
install -D -m 0644 /root/t/ns-lib.sh /t/ns-lib.sh
[ ! -f /root/t/nsdrill ] || install -D -m 0755 /root/t/nsdrill /nsd/nsdrill
rc=0
for s in $suites; do
	echo "SUITE $s"
	echo "guest: $(uname -srm)"
	case $s in
	lifecycle) bash /root/t/host-test.sh "$kind" /root/t/v1/* /root/t/v2/* "$v2ver" ;;
	upgrade) bash /root/t/host-upgrade.sh "$kind" /root/t/v1/* /root/t/v2/* "$v1ver" "$v2ver" ;;
	*) echo "FAIL: unknown suite $s"; false ;;
	esac
	src=$?
	echo "RESULT $s rc=$src"
	[ $src = 0 ] || rc=$src
	if [ $src != 0 ] && [ "$kind" = rpm ]; then
		echo "diag: $(rpm -q dnf5 rpm)"
		awk '/Open http|setup token/ {print "diag dnf5.log: " $0}' /var/log/dnf5.log* 2>/dev/null | tail -n 3
	fi
	# Next suite needs a host without Eridian.
	systemctl stop eridian >/dev/null 2>&1
	case $kind in
	rpm) rpm -e eridian >/dev/null 2>&1 ;;
	deb) DEBIAN_FRONTEND=noninteractive apt-get -y -q purge eridian >/dev/null 2>&1 ;;
	esac
	rm -rf /etc/eridian /var/lib/eridian
	userdel eridian >/dev/null 2>&1; groupdel eridian >/dev/null 2>&1
done
echo "RESULT rc=$rc"
sync
systemctl poweroff

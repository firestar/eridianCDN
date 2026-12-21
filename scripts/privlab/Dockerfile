# PD6 private-controller lab host image: Debian with systemd as PID 1
# (real .deb installs + eridian.service), sshd (cloud VMs are installed
# over SSH by the controller), iptables/iproute2 (router NAT + drop
# counters, routes) and tcpdump-free tools for probes.
FROM debian:trixie
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      systemd systemd-sysv procps curl ca-certificates openssh-server sudo iproute2 iptables nftables \
      netcat-openbsd dnsutils jq \
 && rm -rf /var/lib/apt/lists/* \
 && systemctl mask systemd-logind.service getty.target console-getty.service systemd-firstboot.service \
 && systemctl disable ssh.service ssh.socket || true \
 && rm -f /etc/ssh/ssh_host_* \
 && systemctl set-default multi-user.target
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]

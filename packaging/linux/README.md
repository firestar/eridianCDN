# Eridian on Linux

Packages: `eridian_<version>_<amd64|arm64>.deb`, `eridian-<version>.<x86_64|aarch64>.rpm`.
A pre-release `1.0.0-rc.1` carries Debian version `1.0.0~rc.1` (orders before
`1.0.0`) and RPM `Version 1.0.0, Release rc.1`. Release candidates, SBOM and
signatures: `docs/release.md`.
They carry one binary, a systemd unit and maintainer scripts. No Docker, Node
runtime or database is needed.

## Install

Interactive default is a controller:

    sudo apt install ./eridian_*.deb      # or: sudo dnf install ./eridian-*.rpm

The installer creates the `eridian` system user, `/etc/eridian/eridian.json`
(mode 0640 root:eridian), `/var/lib/eridian` (0750 eridian), enables and
starts `eridian.service`, then prints the setup URL, for example
`http://host:7400/`. The one-time owner token is in
`/var/lib/eridian/controller/bootstrap-token` (readable by root). By default
the console listens on `127.0.0.1:7400`; use an SSH tunnel or set
`controller.listen`. Print the URL again with `eridian setup-url`.

## Unattended / role selection

Variables are read only when `/etc/eridian/eridian.json` does not exist yet.

    sudo ERIDIAN_ROLES=controller ERIDIAN_LISTEN=0.0.0.0:7400 apt-get install -y ./eridian_*.deb
    sudo ERIDIAN_ROLES=agent,edge ERIDIAN_CONTROLLER_URL=https://ctl.example:7404 \
         apt-get install -y ./eridian_*.deb

| Variable | Meaning |
| --- | --- |
| `ERIDIAN_ROLES` | comma list of `controller,agent,lookup,edge` (default `controller`) |
| `ERIDIAN_CONTROLLER_URL` | https node listener, for node-only roles |
| `ERIDIAN_LISTEN` | controller console/API `host:port` |
| `ERIDIAN_NO_START=1` | enable but do not start |

A fresh node-only install without `ERIDIAN_CONTROLLER_URL` is enabled but left
stopped. Enroll with an invitation, preferably as the service user:

    sudo -u eridian env ERIDIAN_ENROLL_TOKEN=... eridian enroll

then `systemctl start eridian`. Enrolling as root also works: `eridian enroll`
hands `/var/lib/eridian/node` (identity and key) to the owner of the data
directory (`eridian`). To change roles later edit `roles` in the
config and `systemctl restart eridian`.

## Least privilege

The service runs as `eridian` with one capability, `CAP_NET_BIND_SERVICE`
(binding ports below 1024, so a server whose nameserver is turned on can
answer DNS on port 53 over UDP and TCP; it grants nothing else), plus
`NoNewPrivileges`, a read-only system (`ProtectSystem=strict`), private /tmp
and devices, a syscall filter and restricted address families. It can write
only `/var/lib/eridian` and `/srv/eridian` (created by the package, owned by
`eridian`; put share folders below it). For share roots elsewhere add a
drop-in:

    sudo systemctl edit eridian
    # in the editor:
    [Service]
    ReadWritePaths=/data/shares
    # then:
    sudo chown eridian:eridian /data/shares
    sudo systemctl restart eridian

List several folders separated by spaces, or one `ReadWritePaths=` line
each. The folder must exist (or start the entry with `-` to ignore a missing
one) and belong to, or be writable by, the `eridian` user. Without the
drop-in, writes outside the writable paths fail with "read-only file system"
(EROFS) although the folder looks writable from a shell. The agent reports,
for every share folder, whether its mount is writable for the service and
which mount holds it; the console marks members outside the writable paths
on the share page ("Not writable for the service") with this fix.

## Port 53 (nameserver)

A server answers DNS only when its nameserver is turned on in the console
(node setting `nameserver.enabled`); it then listens on
`nameserver.listen` (default `:53`, UDP and TCP). Check the port before
turning it on:

    sudo ss -ulpn 'sport = :53'; sudo ss -tlpn 'sport = :53'

systemd-resolved's stub listener holds `127.0.0.53:53` on most
distributions. From 1.5.0 the default `:53` works beside it (the nameserver
binds each of the server's addresses; the unit allows `AF_NETLINK` so it can
list them). Setting `nameserver.listen` to one address (for example
`203.0.113.5:53`) stays possible and is needed up to 1.4.3. Stop
other DNS servers (bind/named, dnsmasq, unbound) on that address. Open UDP
and TCP 53 in the host firewall (`firewall-cmd --permanent
--add-port=53/udp --add-port=53/tcp && firewall-cmd --reload`, or `ufw allow
53/udp && ufw allow 53/tcp`) and in any network firewall in front of the
server. A drop-in that clears `AmbientCapabilities=` or
`CapabilityBoundingSet=` makes binding fail with "permission denied"; the
console shows either failure as a nameserver problem. Replacing a nameserver
server: `docs/nameserver-servers.md`.

## Upgrade, remove, purge
Upgrades keep configuration and state and restart the service. Run
`eridian upgrade check` with the new binary first, and take a backup
(`docs/backup-upgrade-recovery.md`). `remove` and `purge` stop and disable the
service but **retain** `/etc/eridian`, `/var/lib/eridian` and the `eridian`
user, so reinstalling resumes the same cluster identity and database. Delete
those by hand to discard all state.

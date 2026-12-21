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

The service runs as `eridian` with no capabilities, `NoNewPrivileges`, a
read-only system (`ProtectSystem=strict`), private /tmp and devices, a syscall
filter and restricted address families. It can write only `/var/lib/eridian`
and `/srv/eridian` (created by the package, owned by `eridian`; put share
folders below it). For share roots elsewhere add a drop-in:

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

## Upgrade, remove, purge

Upgrades keep configuration and state and restart the service. Run
`eridian upgrade check` with the new binary first, and take a backup
(`docs/backup-upgrade-recovery.md`). `remove` and `purge` stop and disable the
service but **retain** `/etc/eridian`, `/var/lib/eridian` and the `eridian`
user, so reinstalling resumes the same cluster identity and database. Delete
those by hand to discard all state.

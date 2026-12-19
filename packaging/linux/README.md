# Meridian on Linux

Packages: `meridian_<version>_<amd64|arm64>.deb`, `meridian-<version>.<x86_64|aarch64>.rpm`.
A pre-release `1.0.0-rc.1` carries Debian version `1.0.0~rc.1` (orders before
`1.0.0`) and RPM `Version 1.0.0, Release rc.1`. Release candidates, SBOM and
signatures: `docs/release.md`.
They carry one binary, a systemd unit and maintainer scripts. No Docker, Node
runtime or database is needed.

## Install

Interactive default is a controller:

    sudo apt install ./meridian_*.deb      # or: sudo dnf install ./meridian-*.rpm

The installer creates the `meridian` system user, `/etc/meridian/meridian.json`
(mode 0640 root:meridian), `/var/lib/meridian` (0750 meridian), enables and
starts `meridian.service`, then prints the setup URL, for example
`http://host:7400/`. The one-time owner token is in
`/var/lib/meridian/controller/bootstrap-token` (readable by root). By default
the console listens on `127.0.0.1:7400`; use an SSH tunnel or set
`controller.listen`. Print the URL again with `meridian setup-url`.

## Unattended / role selection

Variables are read only when `/etc/meridian/meridian.json` does not exist yet.

    sudo MERIDIAN_ROLES=controller MERIDIAN_LISTEN=0.0.0.0:7400 apt-get install -y ./meridian_*.deb
    sudo MERIDIAN_ROLES=agent,edge MERIDIAN_CONTROLLER_URL=https://ctl.example:7404 \
         apt-get install -y ./meridian_*.deb

| Variable | Meaning |
| --- | --- |
| `MERIDIAN_ROLES` | comma list of `controller,agent,lookup,edge` (default `controller`) |
| `MERIDIAN_CONTROLLER_URL` | https node listener, for node-only roles |
| `MERIDIAN_LISTEN` | controller console/API `host:port` |
| `MERIDIAN_NO_START=1` | enable but do not start |

A fresh node-only install without `MERIDIAN_CONTROLLER_URL` is enabled but left
stopped. Enroll with an invitation, preferably as the service user:

    sudo -u meridian MERIDIAN_ENROLL_TOKEN=... meridian enroll

then `systemctl start meridian`. Enrolling as root also works: `meridian enroll`
hands `/var/lib/meridian/node` (identity and key) to the owner of the data
directory (`meridian`). To change roles later edit `roles` in the
config and `systemctl restart meridian`.
config and `systemctl restart meridian`.

## Least privilege

The service runs as `meridian` with no capabilities, `NoNewPrivileges`, a
read-only system (`ProtectSystem=strict`), private /tmp and devices, a syscall
filter and restricted address families. It can write only `/var/lib/meridian`
and `/srv/meridian`. For share roots elsewhere add a drop-in:

    systemctl edit meridian    # [Service]\nReadWritePaths=/data/shares

## Upgrade, remove, purge

Upgrades keep configuration and state and restart the service. `remove` and
`purge` stop and disable the service but **retain** `/etc/meridian`,
`/var/lib/meridian` and the `meridian` user, so reinstalling resumes the same
cluster identity and database. Delete those by hand to discard all state.

---
id: workflow-first-install
title: First install on one host
category: workflow
summary: Install the package, reach the console, create the owner and run the setup wizard on a single controller host.
keywords: install, quick start, getting started, setup, wizard, deb, rpm, apt, dnf, bootstrap token, setup-url, owner, first run
related: env.ERIDIAN_ROLES, env.ERIDIAN_LISTEN, env.ERIDIAN_NO_START, controller.listen, accounts-access, workflow-enroll-node
sources: docs/operator-guide.md, packaging/linux/README.md, packaging/linux/postinst.sh
---
```sh
sudo apt install ./eridian_<version>_amd64.deb        # or: sudo dnf install ./eridian-<version>.x86_64.rpm
sudo cat /var/lib/eridian/controller/bootstrap-token  # one-time owner token (root only)
eridian setup-url                                      # e.g. http://host:7400/
```

1. The console listens on `127.0.0.1:7400`. From your workstation:
   `ssh -L 7400:127.0.0.1:7400 user@host`, then open `http://127.0.0.1:7400/`.
   To listen elsewhere, use **Settings › Listen addresses** once you are
   signed in (`listen-recovery`), or `ERIDIAN_LISTEN` at install time (below).
   After the first start, editing `controller.listen` in the file has no effect.
2. Create the owner with the bootstrap token (24 h, single use; passwords
   need 12+ characters).
3. Setup wizard: cluster name → join the first server (`single_host` for
   this machine, or an invitation for another) → approve its fingerprint →
   first share → finish.

**Unattended installs:** `ERIDIAN_ROLES` (default `controller`),
`ERIDIAN_LISTEN`, `ERIDIAN_CONTROLLER_URL`, `ERIDIAN_NO_START=1`. They are
read only when `/etc/eridian/eridian.json` does not exist. Example:

```sh
sudo ERIDIAN_ROLES=controller ERIDIAN_LISTEN=0.0.0.0:7400 apt-get install -y ./eridian_*.deb
```

**Check:** `eridian version`, `eridian config validate`,
`systemctl status eridian`.

**Next:** connect an AI client (`mcp-stdio-setup`) and publish
(`workflow-mcp-publish`).

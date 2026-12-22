---
id: remote-enrollment
title: Eridian-initiated enrollment (SSH, WinRM, preinstalled agents)
category: feature
summary: Let the controller install and enroll listed hosts over SSH or WinRM, or push an invitation to a preinstalled agent.
keywords: remote enroll, ssh, winrm, install, push, preinstalled, target, host key, fingerprint, signed package, sudo, accept_enrollment, control listener, network, lan, remote, private controller
related: controller.remote_enroll, controller.remote_enroll.targets, controller.remote_enroll.credentials, accept_enrollment, accept_enrollment.controller_ca, control_listener, workflow-enroll-node
sources: internal/config/remote.go, docs/architecture.md, docs/operator-guide.md
---
Eridian enrolls only hosts listed in the setting `remote.targets`; an enrollment
is started by target name, never by address.

**Over MCP:**

1. Store the login: `eridian_credential_change`, kind `remote.ssh_key`,
   `remote.ssh_password` or `remote.winrm_basic`.
2. `eridian_settings_set` with `remote.targets`, `remote.package_dir` and
   `remote.trusted_keys`. They need `credentials.secret_write`. `remote.targets`
   is a complete list: include the targets already there.
3. `eridian_remote_enrollments` lists targets and attempts.
   `eridian_remote_enrollment_change` starts, cancels or retries one.
4. Approve and release the server (`workflow-enroll-node`).

Console: **Settings › Remote enrollment**. The file section
`controller.remote_enroll` is only imported once.

| Transport | Installs | Credential | Host key pin |
| --- | --- | --- | --- |
| `ssh` | `.deb`/`.rpm` from `package_dir` (Linux) | `ssh_key` or `ssh_password` | OpenSSH `SHA256:<base64>` |
| `winrm` | `.msi` (Windows, HTTPS only) | `winrm_basic` | `sha256:<hex>` of the HTTPS certificate |
| `agent` | nothing (already installed) | none | node key `sha256:<hex>` from `eridian identity` |

The controller is private and only dials out, so nothing calls back to it
(card PD4; there is no callback URL). An ssh or winrm install configures
the host's **control listener** (`control_listener`, default port 7405,
pinned to the cluster CA) instead of a controller URL, prints the node key
and starts the service; no invitation token goes to the host. The
controller then dials that listener (`control_listen`, default the target
address's host with port 7405), pinned to the node key the host printed
over the verified SSH/WinRM session, and the node enrolls over that
connection. The server's reach becomes `controller_dials` with that address,
recorded as LAN or public by the target's `network` (`lan`, default, or
`remote` for servers elsewhere). The host's firewall must let the
controller reach the control port; the controller needs no inbound port.

For ssh and winrm targets you need `package_dir` with signed packages
(`<name>` + `<name>.sig`) and at least one `trusted_keys` entry
(`ed25519:<base64>`). `become: "sudo"` runs the installer with
non-interactive sudo for non-root SSH users. `roles` defaults to agent.
Use stored credentials. Credentials that are still files on the controller
(`key_file`, `passphrase_file`, `password_file`) keep working; move them with
`eridian_credential_change` `action: "import_file"`. They are read when an
attempt runs and never returned.
stored or returned.

`agent` targets on the LAN: the node's own file needs `accept_enrollment`
with `listen` (mutual TLS) and `controller_ca` (the cluster CA pin), so
only that controller can push an invitation; the agent then enrolls
through its LAN `controller_url`. `agent` targets with `network: remote`
are never pushed an invitation (that would make them dial the
controller): their `address` is their `control_listener` and the
controller enrolls them over its own connection, pinned to `host_key`.

`remote.concurrency` sets how many enrollments run at once (default 4, max 64).
Enrolled hosts start held like any other node.

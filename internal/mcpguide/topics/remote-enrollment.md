---
id: remote-enrollment
title: Eridian-initiated enrollment (SSH, WinRM, preinstalled agents)
category: feature
summary: Let the controller install and enroll listed hosts over SSH or WinRM, or push an invitation to a preinstalled agent.
keywords: remote enroll, ssh, winrm, install, push, preinstalled, target, host key, fingerprint, signed package, sudo, accept_enrollment
related: controller.remote_enroll, controller.remote_enroll.targets, controller.remote_enroll.credentials, accept_enrollment, accept_enrollment.controller_ca, workflow-enroll-node
sources: internal/config/remote.go, docs/architecture.md, docs/operator-guide.md
---
Only hosts listed in `controller.remote_enroll.targets` can be enrolled; the
API starts an enrollment by target name and never accepts an address.

| Transport | Installs | Credential | Host key pin |
| --- | --- | --- | --- |
| `ssh` | `.deb`/`.rpm` from `package_dir` (Linux) | `ssh_key` or `ssh_password` | OpenSSH `SHA256:<base64>` |
| `winrm` | `.msi` (Windows, HTTPS only) | `winrm_basic` | `sha256:<hex>` of the HTTPS certificate |
| `agent` | nothing (already installed) | none | node key `sha256:<hex>` from `eridian identity` |

For ssh and winrm targets you also need `callback_url` (https URL of
`controller.node_listen` reachable from the target), `package_dir` with
signed packages (`<name>` + `<name>.sig`) and at least one `trusted_keys`
entry (`ed25519:<base64>`). `become: "sudo"` runs the installer with
non-interactive sudo for non-root SSH users. `roles` defaults to agent.

Credentials are files on the controller (`key_file`, `passphrase_file`,
`password_file`), read when an attempt runs, never stored or returned.

For `agent` targets, the node's own file needs `accept_enrollment` with
`listen` (mutual TLS, conventionally 7405) and `controller_ca` (the cluster
CA pin, the last part of an invitation token), so only that controller can
push an invitation.

Concurrency: `controller.remote_enroll.concurrency` (default 4, max 64).
Enrolled hosts start held like any other node.

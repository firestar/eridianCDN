---
id: workflow-enroll-node
title: Enroll and approve a server
category: workflow
summary: Create an invitation, enroll a node with its token, verify the fingerprint and approve it so it can receive content.
keywords: enroll, enrollment, invitation, token, join, node, server, approve, approval, fingerprint, held, pending, identity, node status
related: controller_url, controller.node_listen, env.ERIDIAN_ENROLL_TOKEN, remote-enrollment, troubleshoot-enrollment
sources: docs/operator-guide.md, internal/cli/cli.go, docs/architecture.md
---
**Over MCP:** `eridian_invitation_change` creates the invitation (the token is
shown once), the user runs `eridian enroll` on the server,
`eridian_enrollment_status` shows it waiting, and `eridian_fleet_action` approves
and then releases it. `eridian_invitations` lists invitations.

This is for a server on the controller's network. For a server elsewhere, which
the controller dials, see `reachability`; for new cloud servers,
`cloud-provisioning`.

1. **Node configuration.** Install the package with node roles and the
   controller's node listener URL, without starting:

   ```sh
   sudo ERIDIAN_NO_START=1 ERIDIAN_ROLES=agent,edge \
        ERIDIAN_CONTROLLER_URL=https://ctl.example.net:7404 apt-get install -y ./eridian_<version>_amd64.deb
   sudo eridian config validate
   ```

   On Windows use the MSI (service `EridianNode`).
2. **Invitation.** Create an invitation (console: Add server) and copy its token.
3. **Enroll** as the service user, keeping the token out of shell history:

   ```sh
   sudo -u eridian env ERIDIAN_ENROLL_TOKEN='<token>' eridian enroll --name sfo1
   sudo systemctl start eridian
   sudo -u eridian eridian node status   # "pending approval"
   ```

   `--token-file FILE` also works; avoid `--token`. `--force` discards an
   existing identity and enrolls with a new key.
4. **Approve.** A new node is **held**: it receives no content or service.
   Compare the fingerprint shown in the console with `eridian node status`
   on the node, then approve. `eridian node status` exits 0 once approved
   and ready.
5. **Release.** An approved node replicates files, but serves no clients until
   you release it.
6. Optional: `eridian_node_rename`, `eridian_sites` and `eridian_groups` to name
   and place it; `eridian_node_get` shows the result.

Remotely enrolled hosts wait for approval the same way. Cloud servers do too,
unless they were created with `approval: auto`: Eridian then approves them with
the fingerprint it read during the install. They still need to be released.

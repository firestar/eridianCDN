---
id: workflow-enroll-node
title: Enroll and approve a server
category: workflow
summary: Create an invitation, enroll a node with its token, verify the fingerprint and approve it so it can receive content.
keywords: enroll, enrollment, invitation, token, join, node, server, approve, approval, fingerprint, held, pending, identity, node status
related: controller_url, controller.node_listen, env.ERIDIAN_ENROLL_TOKEN, remote-enrollment, troubleshoot-enrollment
sources: docs/operator-guide.md, internal/cli/cli.go, docs/architecture.md
---
1. **Node configuration.** Install the package with node roles and the
   controller's node listener URL, without starting:

   ```sh
   sudo ERIDIAN_NO_START=1 ERIDIAN_ROLES=agent,edge \
        ERIDIAN_CONTROLLER_URL=https://ctl.example.net:7404 apt-get install -y ./eridian_<version>_amd64.deb
   sudo eridian config validate
   ```

   On Windows use the MSI (service `EridianNode`).
2. **Invitation.** In the console create an invitation and copy its token.
3. **Enroll** as the service user, keeping the token out of shell history:

   ```sh
   sudo -u eridian env ERIDIAN_ENROLL_TOKEN='<token>' eridian enroll --name sfo1
   sudo systemctl start eridian
   sudo -u eridian eridian node status   # "pending approval"
   ```

   `--token-file FILE` also works; avoid `--token`. `--force` discards an
   existing identity and enrolls with a new key.
4. **Approve.** The node is **held**: it receives no content or service.
   Compare the fingerprint shown in the console with `eridian node status`
   on the node, then approve. `eridian node status` exits 0 once approved
   and ready.

Cloud-provisioned servers and remotely enrolled hosts are held the same way
and are never auto-approved.

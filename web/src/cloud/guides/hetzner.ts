// Hetzner Cloud setup guide (card B1, contract v49): one project API token
// with Read & Write permission, in a project used only by Eridian.
// permissions = internal/cloud/hetzner RequiredPermissions (fixture for
// permissions.json: docs/evidence/b1-hetzner/permissions-fixture.json; card
// B6 adds it to permissions.json and GUIDES).

import type { ProviderGuide } from "./types";

export const HETZNER_PERMISSIONS = ["Read & Write"];

/** Managed firewalls Eridian creates (kept when servers are deleted). */
export const HETZNER_FIREWALLS = [
  { name: "eridian-control", rules: "tcp 22 and 7405 from the controller's egress addresses only" },
  { name: "eridian-roles-<roles>", rules: "tcp 7401 (agent peer; lookups too), 7402 (lookup), 7403 (edge) from anywhere, IPv4 and IPv6" },
  { name: "eridian-web", rules: "tcp 80 and 443 from anywhere, edges that asked for it only" },
  { name: "eridian-dns", rules: "udp and tcp 53 from anywhere, only while a server's nameserver switch is on" },
];

const check = `#!/usr/bin/env bash
# Eridian: check a Hetzner Cloud API token before pasting it.
# The token needs the "Read & Write" permission. It is read from the
# terminal (not stored in your shell history) and never printed.
set -euo pipefail
read -rsp "Hetzner Cloud API token: " HCLOUD_TOKEN; echo
curl -fsS -o /dev/null -w "pricing: HTTP %{http_code}\\n" \\
  -H "Authorization: Bearer $HCLOUD_TOKEN" https://api.hetzner.cloud/v1/pricing
# A read-only token answers 200 here too; Eridian's access check proves
# "Read & Write" by creating its free SSH key eridian-no-root-login.
unset HCLOUD_TOKEN`;

export const hetzner: ProviderGuide = {
  identity: "a project API token with Read & Write permission",
  steps: [
    "In the Hetzner Console create a new project for Eridian only (a token reaches exactly one project, and Eridian then sees and touches nothing else).",
    "Open the project, Security > API tokens > Generate API token, name it eridian, choose Read & Write, and copy the token (it is shown once).",
    'Optional: run the "Token check" below to see that the token works.',
    "Paste the token on the next step. Prices are shown in the currency of the project owner's account (net); set its USD rate under Settings > Cloud provisioning > Currency rates before provisioning.",
  ],
  permissions: HETZNER_PERMISSIONS,
  copyBlocks: [
    {
      id: "hetzner-check",
      label: "Token check",
      language: "shell",
      text: check,
      hint: "Reads the token from the terminal and calls GET /v1/pricing; needs a Read & Write token for provisioning.",
    },
  ],
  notes: [
    `Inbound firewall: every server is created powered off with Eridian's firewalls and powered on only once Hetzner reports each applied, so it is never reachable unfiltered. Firewalls: ${HETZNER_FIREWALLS.map(
      (f) => `${f.name} (${f.rules})`,
    ).join("; ")}. Everything else inbound is dropped, IPv4 and IPv6. Firewalls with these names that Eridian did not create are used as they are.`,
    "The access check creates one free SSH key, eridian-no-root-login, whose private key was thrown away: servers get it so Hetzner does not set a root password. Nothing billable is created by the check.",
    "Each server gets a primary IPv4 and IPv6 (billed by Hetzner on top of the server type; the estimate includes them) and is deleted with them. For nameserver servers give the server a Primary IP with auto_delete off: Eridian then reports the address as fixed and never deletes it.",
    "Project limits (servers, cores, primary IPs) are not readable over the API: a reached limit shows only when a server is created. Ask Hetzner to raise them in the Console if needed.",
    "Linux only: Hetzner has no Windows images.",
  ],
};

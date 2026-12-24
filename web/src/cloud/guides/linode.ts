// Akamai Linode setup guide (card B4): one personal access token with the
// smallest scopes. permissions = internal/cloud/linode RequiredScopes
// (card B6 adds it to permissions.json / guides/index.ts).

import type { ProviderGuide } from "./types";

export const LINODE_SCOPES = ["linodes:read_write", "firewall:read_write", "images:read_only"];

/** Global grants a restricted Linode user needs (Account > Users & Grants). */
export const LINODE_GRANTS = ["add_linodes", "add_firewalls"];

/** Rules of the Cloud Firewall Eridian creates for each server (inbound policy DROP, IPv4 and IPv6). */
export const LINODE_FIREWALL_RULES = [
  { rule: "eridian-control", ports: "TCP 22, 7405", from: "the controller's egress addresses only" },
  { rule: "eridian-peer", ports: "TCP 7401", from: "anywhere (agent)" },
  { rule: "eridian-lookup", ports: "TCP 7402", from: "anywhere (lookup)" },
  { rule: "eridian-edge", ports: "TCP 7403", from: "anywhere (edge)" },
  { rule: "eridian-web", ports: "TCP 80, 443", from: "anywhere (edges with open web)" },
  { rule: "eridian-dns-udp / eridian-dns-tcp", ports: "UDP and TCP 53", from: "anywhere, only while the nameserver switch is on" },
];

const cli = `#!/usr/bin/env bash
# Eridian: a personal access token with the smallest scopes, made with the
# Linode CLI (linode-cli configure first, as a user allowed to create
# Linodes and firewalls). Paste the printed token on the next step.
set -euo pipefail
linode-cli profile token-create \\
  --label eridian-provisioner \\
  --scopes "${LINODE_SCOPES.join(" ")}" \\
  --expiry "$(date -u -d '+1 year' +%Y-%m-%dT%H:%M:%S)" \\
  --text --no-headers --format token`;

export const linode: ProviderGuide = {
  identity: "a personal access token with Linodes and Firewalls read/write and Images read-only",
  steps: [
    "Sign in to Akamai Cloud Manager as a user allowed to create Linodes and firewalls (an unrestricted user, or a restricted one with the global grants add_linodes and add_firewalls).",
    'Open your profile → API Tokens → Create a Personal Access Token. Label it eridian-provisioner, pick an expiry, and set Linodes to Read/Write, Firewalls to Read/Write and Images to Read Only; set every other scope to No Access. Or run the "Linode CLI script" below.',
    "Copy the token (64 hex digits; it is shown only once) and paste it on the next step.",
    "Connecting checks the token's scopes, the user's grants, and makes and deletes one empty Cloud Firewall (free). Creating a Linode cannot be tried without paying for it: account limits, plan availability and payment verification stay unverified until the first server is created.",
  ],
  permissions: LINODE_SCOPES,
  copyBlocks: [
    {
      id: "linode-cli",
      label: "Linode CLI script",
      language: "shell",
      text: cli,
      hint: "Creates the token with exactly these scopes: " + LINODE_SCOPES.join(", ") + ".",
    },
  ],
  notes: [
    "Regions: Eridian offers core regions with the Linodes, Metadata and Cloud Firewall capabilities; first-boot data goes through the Metadata service, so images without cloud-init are not offered.",
    `Inbound firewall: each server gets its own Cloud Firewall (a Linode can have only one) named eridian-<hash of the server>, attached in the create request so the server is never reachable unfiltered, and deleted with the server. Rules: ${LINODE_FIREWALL_RULES.map(
      (r) => `${r.rule} ${r.ports} from ${r.from}`,
    ).join("; ")}.`,
    "Root: the API needs a root credential, so Eridian sends a random root password it never stores and the first-boot data locks it. The controller logs in with a one-time key for a bootstrap user and pins the SSH host key it made for the server.",
    "Nameservers: a server's address is fixed only when it is a reserved IP; the address a Linode gets when it is created is ephemeral.",
    "Plans include their disk and a monthly transfer allowance that adds to the account's pool; prices are in USD, with region-specific prices where Akamai sets them.",
    "Revoke the token in Cloud Manager when you remove the cloud account.",
  ],
};

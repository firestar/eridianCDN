// OVHcloud Public Cloud setup guide (card B5, contract v49): an OpenStack
// user of the project with the Compute, Network, Network Security and Image
// Operator roles (or Administrator), and the account's OVHcloud
// subsidiary for prices.
// permissions = internal/cloud/ovh RequiredPermissions (fixture for
// permissions.json: docs/evidence/b5-ovh/permissions-fixture.json; card B6
// adds it to permissions.json, GUIDES and the credential form's
// subsidiary <select> from OVH_SUBSIDIARIES).

import type { ProviderGuide } from "./types";

export const OVH_PERMISSIONS = ["Compute Operator", "Network Operator", "Network Security Operator", "Image Operator"];

/**
 * Subsidiaries for the credential's optional "subsidiary" field (small,
 * fixed set: a <select>). Same list as apiv1.OVHSubsidiaries. "US" only for
 * OVHcloud US users (auth.cloud.ovh.us), the others only for OVHcloud
 * Europe/Canada/APAC users (auth.cloud.ovh.net).
 */
export const OVH_SUBSIDIARIES: { id: string; label: string; us?: boolean }[] = [
  { id: "CZ", label: "Czech Republic" },
  { id: "DE", label: "Germany" },
  { id: "ES", label: "Spain" },
  { id: "EU", label: "Europe (other)" },
  { id: "FI", label: "Finland" },
  { id: "FR", label: "France" },
  { id: "GB", label: "United Kingdom" },
  { id: "IE", label: "Ireland" },
  { id: "IT", label: "Italy" },
  { id: "LT", label: "Lithuania" },
  { id: "MA", label: "Morocco" },
  { id: "NL", label: "Netherlands" },
  { id: "PL", label: "Poland" },
  { id: "PT", label: "Portugal" },
  { id: "SN", label: "Senegal" },
  { id: "TN", label: "Tunisia" },
  { id: "ASIA", label: "Asia" },
  { id: "AU", label: "Australia" },
  { id: "CA", label: "Canada (English)" },
  { id: "IN", label: "India" },
  { id: "QC", label: "Canada (Quebec)" },
  { id: "SG", label: "Singapore" },
  { id: "WE", label: "World (English)" },
  { id: "WS", label: "World (Spanish)" },
  { id: "US", label: "United States (OVHcloud US)", us: true },
];

/** Security groups Eridian creates per region (kept when servers are deleted). */
export const OVH_SECURITY_GROUPS = [
  { name: "eridian-control", rules: "tcp 22 and 7405 from the controller's egress addresses only" },
  { name: "eridian-roles-<roles>", rules: "tcp 7401 (agent peer; lookups too), 7402 (lookup), 7403 (edge) from anywhere, IPv4 and IPv6" },
  { name: "eridian-web", rules: "tcp 80 and 443 from anywhere, edges that asked for it only" },
  { name: "eridian-dns", rules: "udp and tcp 53 from anywhere, only while a server's nameserver switch is on" },
];

const check = `#!/usr/bin/env bash
# Eridian: check an OVHcloud OpenStack user before pasting it.
# The user needs these roles (Public Cloud > Users & Roles):
#   Compute Operator, Network Operator, Network Security Operator, Image Operator
# (or Administrator). The password is read from the terminal (not stored in
# your shell history) and never printed; the token is not printed either.
set -euo pipefail
read -rp "OpenStack user name (user-...): " OS_USERNAME
read -rp "Project ID (32 hex digits): " OS_PROJECT_ID
read -rsp "Password: " OS_PASSWORD; echo
AUTH_URL=\${AUTH_URL:-https://auth.cloud.ovh.net/v3}   # OVHcloud US: https://auth.cloud.ovh.us/v3
out=$(mktemp)
# The body goes through stdin (-d @-), so the password is not on a command line.
printf '{"auth":{"identity":{"methods":["password"],"password":{"user":{"name":"%s","domain":{"id":"default"},"password":"%s"}}},"scope":{"project":{"id":"%s"}}}}' \\
  "$OS_USERNAME" "$OS_PASSWORD" "$OS_PROJECT_ID" |
  curl -fsS -o "$out" -w "login: HTTP %{http_code}\\\\n" -H "Content-Type: application/json" -d @- "$AUTH_URL/auth/tokens"
# Roles and regions of the token (no secret in this output):
python3 -c 'import json,sys;t=json.load(open(sys.argv[1]))["token"];print("roles:",", ".join(sorted(r["name"] for r in t["roles"])));print("regions:",", ".join(sorted({e["region_id"] for s in t["catalog"] if s["type"]=="compute" for e in s["endpoints"]})))' "$out"
rm -f "$out"
unset OS_PASSWORD`;

export const ovh: ProviderGuide = {
  identity: "an OpenStack user of the Public Cloud project (user name, password, project ID)",
  steps: [
    "In the OVHcloud Control Panel create a Public Cloud project for Eridian only (an OpenStack user reaches exactly one project, and Eridian then sees and touches nothing else).",
    "Open the project, Settings > Users & Roles > Add user, give it the roles Compute Operator, Network Operator, Network Security Operator and Image Operator (or Administrator), and save the generated password (it is shown once).",
    "Copy the user name (user-…) and the project ID (Project settings, 32 hex digits).",
    'Optional: run the "User check" below to see that the login works and which roles and regions the user has.',
    "On the next step paste the user name, password and project ID, and pick the OVHcloud subsidiary of your account (Ireland, France, Canada, US …): prices come from OVHcloud's public catalog of that subsidiary. Set the USD rate of its currency under Settings > Cloud provisioning > Currency rates before provisioning.",
  ],
  permissions: OVH_PERMISSIONS,
  copyBlocks: [
    {
      id: "ovh-check",
      label: "User check",
      language: "shell",
      text: check,
      hint: "Logs in to Keystone with the user and prints its roles and regions; needs curl and python3.",
    },
  ],
  notes: [
    `Inbound filtering: every server gets Eridian's security groups at create, on its public port, and never the project's "default" group (OVHcloud opens it to everyone); Eridian checks the port and refuses a server that is not filtered. Groups: ${OVH_SECURITY_GROUPS.map(
      (g) => `${g.name} (${g.rules})`,
    ).join("; ")}. Everything else inbound is dropped, IPv4 and IPv6. Groups with these names that Eridian did not create are used as they are.`,
    "The access check creates and at once deletes one security group and one SSH keypair (both free); nothing billable is created. Creating servers, quotas and flavor stock can only be shown by a real create and are listed as unverified.",
    "Prices are OVHcloud's hourly list prices without tax, × 730 hours; a flavor without one clear hourly price shows no price (never zero). Monthly commitments are not used. Outbound traffic is not metered in most regions, so no included traffic is shown.",
    "Local Zones are not offered: OVHcloud does not document that security groups filter their public network. Regions whose network service has no security groups are not offered either.",
    "Each server's public IPv4/IPv6 belongs to the port Nova creates and is deleted with the server: it is never reported as fixed. For nameserver servers route an Additional IP or Floating IP to the instance yourself.",
    "Host keys are read from the server's console log (os-getConsoleOutput), as on AWS and Google Cloud.",
    "Linux only: Windows flavors (win-…) and Windows images are not offered.",
  ],
};

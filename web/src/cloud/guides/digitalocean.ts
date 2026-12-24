// DigitalOcean setup guide (card B2, contract v49): one personal access
// token with custom scopes. DIGITALOCEAN_SCOPES = internal/cloud/digitalocean
// RequiredScopes(), DIGITALOCEAN_OPTIONAL_SCOPES = OptionalScopes()
// (internal/cloud/digitalocean/guide_test.go checks both against this file;
// B6 wires the guide into index.ts and permissions.json).

import type { ProviderGuide } from "./types";

export const DIGITALOCEAN_SCOPES = [
  "account:read",
  "regions:read",
  "sizes:read",
  "image:read",
  "vpc:read",
  "ssh_key:read",
  // Once: the no-password key, so DigitalOcean sets and mails no root password.
  "ssh_key:create",
  "tag:read",
  "tag:create",
  "tag:delete",
  "firewall:read",
  "firewall:create",
  // The controller access firewall follows the controller's egress address.
  "firewall:update",
  "droplet:read",
  "droplet:create",
  "droplet:delete",
];

export const DIGITALOCEAN_OPTIONAL_SCOPES = [
  { permission: "droplet:update", neededFor: "nameserver servers (adds and removes the eridian-dns tag that opens port 53)" },
  { permission: "reserved_ip:read", neededFor: "nameserver servers (tells whether the address is a fixed reserved IP)" },
];

/** Cloud firewalls Eridian creates, each bound to one tag (docs/operator-guide.md "Ports"). */
export const DIGITALOCEAN_FIREWALLS = [
  { firewall: "eridian-control", tag: "eridian-node", ports: "TCP 22 and 7405 from the controller's egress addresses; all outbound" },
  { firewall: "eridian-peer", tag: "eridian-agent", ports: "TCP 7401 from anywhere (IPv4 and IPv6)" },
  { firewall: "eridian-lookup", tag: "eridian-lookup", ports: "TCP 7402 from anywhere" },
  { firewall: "eridian-edge", tag: "eridian-edge", ports: "TCP 7403 from anywhere" },
  { firewall: "eridian-web", tag: "eridian-web", ports: "TCP 80 and 443 from anywhere (edges that serve the web)" },
  { firewall: "eridian-dns", tag: "eridian-dns", ports: "UDP and TCP 53 from anywhere (nameserver switch on)" },
];

const scopeList = (scopes: string[]) => scopes.map((s) => `- ${s}`).join("\n");

export const digitalocean: ProviderGuide = {
  identity: "A personal access token with custom scopes, made in the DigitalOcean team that will pay for the Droplets.",
  steps: [
    "Sign in to the DigitalOcean control panel and switch to the team the servers belong to.",
    "Open API > Tokens and choose Generate New Token. Name it eridian-controller and pick an expiry you will renew.",
    "Choose Custom Scopes and tick exactly the scopes in \"Token scopes\" below (add the optional ones if servers will be nameservers).",
    "Generate the token and copy it at once: DigitalOcean shows it only once. It starts with dop_v1_.",
    "Paste the token into the API token field here. Eridian checks each scope without creating anything you pay for.",
  ],
  permissions: DIGITALOCEAN_SCOPES,
  optionalPermissions: DIGITALOCEAN_OPTIONAL_SCOPES,
  copyBlocks: [
    {
      id: "digitalocean-scopes",
      label: "Token scopes",
      language: "yaml",
      text: scopeList(DIGITALOCEAN_SCOPES),
      hint: "Tick these under Custom Scopes when you generate the token.",
    },
    {
      id: "digitalocean-optional-scopes",
      label: "Optional scopes for nameserver servers",
      language: "yaml",
      text: scopeList(DIGITALOCEAN_OPTIONAL_SCOPES.map((o) => o.permission)),
      hint: "Only needed when servers answer DNS (nameserver switch on).",
    },
  ],
  notes: [
    "The access check reads with each read scope and creates the free eridian-node tag; it cannot prove the other write scopes without creating something, so it lists them as unverified until the first server is made.",
    "Eridian creates Linux Droplets only, with the plan's own disk; the size's price includes the disk and the monthly transfer shown (pooled across the team by DigitalOcean).",
    "Every Droplet gets the SSH key eridian-no-password-login. Its private key was thrown away when it was made: it lets nobody in, but with it DigitalOcean sets no root password and mails none.",
    "Cloud firewalls named eridian-* are created once per team, bound to tags, and kept when servers are deleted. The firewalls and tags exist before a Droplet is created, and the Droplet is created with its tags.",
    "Deleting a server deletes its Droplet (with its disk) and its own eridian-token tag, nothing else.",
    "A Droplet's address is not fixed: DigitalOcean says Droplets do not have a dedicated IP address. Assign a reserved IP to a nameserver Droplet to keep its address.",
    "The token is sent only to api.digitalocean.com; redirects are refused.",
  ],
};

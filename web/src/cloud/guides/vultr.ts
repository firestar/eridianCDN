// Vultr setup guide (card B3, contract v49). Vultr API keys have no scopes:
// a key acts with its user's permissions (ACLs) and is accepted only from
// the addresses in its Access Control list. permissions = internal/cloud/vultr
// RequiredPermissions (checked by guides.test.ts against permissions.json once
// card B6 adds this guide to index.ts and regenerates permissions.json).

import type { ProviderGuide } from "./types";

/** Vultr user ACLs the API key's user needs (account owner: all). */
export const VULTR_PERMISSIONS = ["subscriptions_view", "subscriptions", "provisioning", "firewall"];

/** Firewall group rules Eridian keeps (docs/operator-guide.md "Ports"). */
export const VULTR_FIREWALL_RULES = [
  { port: 7401, role: "agent (peer transfers); lookups without the agent role too" },
  { port: 7402, role: "lookup" },
  { port: 7403, role: "edge" },
];

const permissionsBlock = [
  "# Vultr > Account > Users > (user) > Permissions",
  "# Tick exactly these for the user whose API key Eridian uses.",
  "# The account owner (and Manage Users) already has all of them.",
  ...VULTR_PERMISSIONS.map((p) => {
    const what: Record<string, string> = {
      subscriptions_view: "read servers and reserved IPs",
      subscriptions: "change and delete servers",
      provisioning: "deploy servers",
      firewall: "create and edit firewall groups",
    };
    return `${p}  # ${what[p]}`;
  }),
].join("\n");

const accessControl = `# Vultr > Account > API > Access Control
# Allow ONLY the controller's egress address (shown in Accounts > Cloud
# settings > Controller egress). Add the IPv6 address too if the controller
# reaches the internet over IPv6.
<controller egress IPv4>/32
# <controller egress IPv6>/128`;

const credential = `{"api_token": "<the 36-character API key>"}`;

export const vultr: ProviderGuide = {
  identity: "an API key of a Vultr user, limited to the controller's address",
  steps: [
    "Sign in to my.vultr.com as the account owner. Use the owner's own key, or better a dedicated user (Account > Users > Add user, e.g. eridian-provisioner) with only the permissions in \"User permissions\" below.",
    "Account > API (as that user): enable the API. Vultr shows one API key per user; regenerating it invalidates the previous one.",
    'Under Access Control on the same page, remove "Allow all IPv4" / "Allow all IPv6" and add only the controller\'s egress address ("Access Control entry"). Requests from anywhere else are refused, so a leaked key cannot be used elsewhere.',
    'Paste the key as "Credential" on the next step. Eridian checks it from the controller: a refusal that names an IP address means the Access Control list does not include the controller\'s egress address.',
  ],
  permissions: VULTR_PERMISSIONS,
  copyBlocks: [
    {
      id: "vultr-permissions",
      label: "User permissions",
      language: "yaml",
      text: permissionsBlock,
      hint: "Account > Users > the key's user > Permissions.",
    },
    {
      id: "vultr-access-control",
      label: "Access Control entry",
      language: "shell",
      text: accessControl,
      hint: "Account > API > Access Control: the only addresses the key works from.",
    },
    {
      id: "vultr-credential",
      label: "Credential",
      language: "json",
      text: credential,
      hint: "The stored credential (kind cloud.vultr).",
    },
  ],
  notes: [
    "The access check proves the key works from the controller and can write by creating and deleting an empty firewall group (free). Deploying a server cannot be tested without paying for one, so it shows as unverified until the first provision.",
    `Inbound firewall: every server is created with an Eridian firewall group attached (it is never running without one). Groups are named "eridian-nodes <roles>[ web][ dns]", shared by servers with the same needs, and kept when servers are deleted. Rules: tcp 22 and 7405 only from the controller's egress addresses; ${VULTR_FIREWALL_RULES.map((r) => `tcp ${r.port} (${r.role})`).join(", ")} from anywhere; tcp 80/443 for edges with open web; udp and tcp 53 only while a server's nameserver switch is on. Each rule exists for IPv4 and IPv6. Rules you add to these groups are left alone.`,
    "Vultr returns a server's first-boot data to anyone holding an API key of the account. Eridian replaces it once the bootstrap credential is revoked and the server's SSH host key is replaced, so nothing in it is usable afterwards.",
    "Nameservers: a Vultr server keeps its address while it exists but loses it when replaced. Attach a reserved IP to nameserver servers; Eridian then reports the address as fixed.",
    "Vultr bills hourly up to the monthly price shown. Plans include their disk and monthly traffic; Eridian does not offer the free plan, IPv6-only plans, GPU or block-storage plans.",
  ],
};

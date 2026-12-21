// Azure setup guide: a service principal with a client secret and two
// custom roles, one on the resource group servers live in and one on the
// subscription. permissions = internal/cloud/azure RequiredPermissions
// (checked by guides.test.ts against permissions.json), in the same order:
// the resource group role's actions, then the subscription role's. Card
// CS3 added the managed inbound firewall (network security groups), the
// full catalog (image listing, galleries, marketplace terms) and the
// operation polls.

import type { ProviderGuide } from "./types";

/** Actions on the resource group that holds every server resource. */
export const AZURE_GROUP_PERMISSIONS = [
  "Microsoft.Resources/subscriptions/resourceGroups/read",
  "Microsoft.Resources/deployments/read",
  "Microsoft.Resources/deployments/write",
  "Microsoft.Resources/deployments/delete",
  "Microsoft.Resources/deployments/cancel/action",
  "Microsoft.Compute/virtualMachines/read",
  "Microsoft.Compute/virtualMachines/write",
  "Microsoft.Compute/virtualMachines/delete",
  "Microsoft.Compute/virtualMachines/extensions/write",
  "Microsoft.Compute/disks/read",
  "Microsoft.Compute/disks/write",
  "Microsoft.Compute/disks/delete",
  "Microsoft.Network/networkInterfaces/read",
  "Microsoft.Network/networkInterfaces/write",
  "Microsoft.Network/networkInterfaces/delete",
  "Microsoft.Network/networkInterfaces/join/action",
  "Microsoft.Network/networkSecurityGroups/read",
  "Microsoft.Network/networkSecurityGroups/write",
  "Microsoft.Network/networkSecurityGroups/delete",
  "Microsoft.Network/networkSecurityGroups/join/action",
  "Microsoft.Network/publicIPAddresses/read",
  "Microsoft.Network/publicIPAddresses/write",
  "Microsoft.Network/publicIPAddresses/delete",
  "Microsoft.Network/publicIPAddresses/join/action",
];

/**
 * Subscription-wide reads for the catalog (locations, sizes, marketplace,
 * own and gallery images, marketplace terms, virtual networks), polling
 * deletes, and joining subnets of existing virtual networks in any
 * resource group.
 */
export const AZURE_SUBSCRIPTION_PERMISSIONS = [
  "Microsoft.Resources/subscriptions/read",
  "Microsoft.Resources/subscriptions/locations/read",
  "Microsoft.Compute/skus/read",
  "Microsoft.Compute/images/read",
  "Microsoft.Compute/galleries/read",
  "Microsoft.Compute/galleries/images/read",
  "Microsoft.Compute/galleries/images/versions/read",
  "Microsoft.Compute/locations/publishers/artifacttypes/offers/read",
  "Microsoft.Compute/locations/publishers/artifacttypes/offers/skus/read",
  "Microsoft.Compute/locations/publishers/artifacttypes/offers/skus/versions/read",
  "Microsoft.Compute/locations/operations/read",
  "Microsoft.Compute/locations/diskOperations/read",
  "Microsoft.Network/locations/operations/read",
  "Microsoft.Resources/subscriptions/operationresults/read",
  "Microsoft.MarketplaceOrdering/offerTypes/publishers/offers/plans/agreements/read",
  "Microsoft.Network/virtualNetworks/read",
  "Microsoft.Network/virtualNetworks/subnets/join/action",
];

export const AZURE_PERMISSIONS = [...AZURE_GROUP_PERMISSIONS, ...AZURE_SUBSCRIPTION_PERMISSIONS];

export const GROUP_ROLE = "Eridian provisioner (resource group)";
export const SUBSCRIPTION_ROLE = "Eridian catalog reader (subscription)";

export const azureRole = (name: string, description: string, actions: string[], scope: string) =>
  JSON.stringify({ Name: name, IsCustom: true, Description: description, Actions: actions, NotActions: [], AssignableScopes: [scope] }, null, 2);

const groupRole = azureRole(
  GROUP_ROLE,
  "Lets Eridian create and delete its servers, disks, network interfaces, network security groups and public IPs in one resource group.",
  AZURE_GROUP_PERMISSIONS,
  "/subscriptions/<SUBSCRIPTION_ID>/resourceGroups/<RESOURCE_GROUP>",
);
const subscriptionRole = azureRole(
  SUBSCRIPTION_ROLE,
  "Lets Eridian list locations, sizes, images and virtual networks, read marketplace terms, follow deletes and attach servers to existing subnets.",
  AZURE_SUBSCRIPTION_PERMISSIONS,
  "/subscriptions/<SUBSCRIPTION_ID>",
);

const heredoc = (file: string, json: string) =>
  `cat >${file} <<EOF\n${json.replace("<SUBSCRIPTION_ID>", "$SUB").replace("<RESOURCE_GROUP>", "$RG")}\nEOF`;

/** The command that accepts a marketplace plan's terms (Rocky, AlmaLinux marketplace images). */
export const TERMS_EXAMPLE = "az vm image terms accept --publisher resf --offer rockylinux-x86_64 --plan 9-base";

/** How to create a virtual network with a subnet servers can join. */
export const VNET_EXAMPLE =
  "az network vnet create -g eridian-nodes -n eridian-vnet -l westeurope --address-prefixes 10.42.0.0/16 --subnet-name servers --subnet-prefixes 10.42.0.0/24";

const cli = `#!/usr/bin/env bash
# Eridian: service principal eridian-provisioner with the two custom roles.
# Run in Azure Cloud Shell (bash) or after az login, as a user who may
# create roles and app registrations. Change RG and LOCATION first.
set -euo pipefail
RG=eridian-nodes
LOCATION=westeurope
SUB=$(az account show --query id -o tsv)
az group create --name "$RG" --location "$LOCATION" -o none
# Servers join an existing subnet; skip this if you have a virtual network
# (it may live in another resource group).
az network vnet create -g "$RG" -n eridian-vnet -l "$LOCATION" --address-prefixes 10.42.0.0/16 \\
  --subnet-name servers --subnet-prefixes 10.42.0.0/24 -o none
${heredoc("eridian-provisioner-rg.json", groupRole)}
${heredoc("eridian-catalog-reader.json", subscriptionRole)}
az role definition create --role-definition @eridian-provisioner-rg.json -o none
az role definition create --role-definition @eridian-catalog-reader.json -o none
# New custom roles take 5-10 minutes to propagate: retry until Azure knows them.
for i in $(seq 1 20); do
  OUT=$(az ad sp create-for-rbac --name eridian-provisioner --years 1 \\
    --role "${GROUP_ROLE}" --scopes "/subscriptions/$SUB/resourceGroups/$RG" \\
    --query "[appId, password, tenant]" -o tsv 2>/dev/null) && break
  echo "waiting for the new roles to propagate ($i/20)..."; sleep 30
done
read -r APP_ID SECRET TENANT <<<"$(echo $OUT)"
for i in $(seq 1 20); do
  az role assignment create --assignee "$APP_ID" --role "${SUBSCRIPTION_ROLE}" --scope "/subscriptions/$SUB" -o none && break
  echo "waiting for the new roles to propagate ($i/20)..."; sleep 30
done
# Marketplace images sold under a plan (Rocky Linux, some AlmaLinux) need
# their terms accepted once per subscription, for example:
#   ${TERMS_EXAMPLE}
echo "Directory (tenant) ID:   $TENANT"
echo "Application (client) ID: $APP_ID"
echo "Client secret value:     $SECRET"
echo "Subscription ID:         $SUB"
echo "Resource group:          $RG"`;

export const azure: ProviderGuide = {
  identity: "a service principal (app registration) with a client secret",
  steps: [
    "Create (or pick) the resource group servers will live in, for example eridian-nodes, and a virtual network with a subnet in each location you will use (it may live in another resource group).",
    "In Microsoft Entra ID open App registrations → New registration; note the Application (client) ID and Directory (tenant) ID. Under Certificates & secrets add a client secret and copy its Value (shown once) — not the Secret ID next to it.",
    `Open the subscription → Access control (IAM) → Add → Add custom role → Start from JSON, and create one role from each block below: "Resource group role (JSON)" (${GROUP_ROLE}) and "Subscription role (JSON)" (${SUBSCRIPTION_ROLE}). Replace <SUBSCRIPTION_ID> and <RESOURCE_GROUP> first.`,
    `Assign "${GROUP_ROLE}" to the app on the resource group and "${SUBSCRIPTION_ROLE}" on the subscription. New roles and assignments take 5–10 minutes to take effect; test the credentials after that.`,
    'Prefer the command line? The "Azure CLI script" below does steps 1–4 with az ad sp create-for-rbac (retrying while the roles propagate) and prints the values to enter on the next step.',
  ],
  permissions: AZURE_PERMISSIONS,
  copyBlocks: [
    {
      id: "azure-role-group",
      label: "Resource group role (JSON)",
      filename: "eridian-provisioner-rg.json",
      language: "json",
      text: groupRole,
      hint: "Assign on the resource group that holds the servers.",
    },
    {
      id: "azure-role-subscription",
      label: "Subscription role (JSON)",
      filename: "eridian-catalog-reader.json",
      language: "json",
      text: subscriptionRole,
      hint: "Assign on the subscription. It also lets servers join subnets of virtual networks in other resource groups.",
    },
    {
      id: "azure-cli",
      label: "Azure CLI script",
      language: "shell",
      text: cli,
      hint: "Creates the group, a virtual network, both roles, the service principal with a secret (az ad sp create-for-rbac) and the assignments.",
    },
  ],
  notes: [
    "Paste the client secret's Value, not its Secret ID: the portal shows both, and the Value only once, right after you add the secret.",
    "Role definitions and assignments take 5–10 minutes to propagate; a check right after creating them may still report missing permissions.",
    "Joining a virtual network in another resource group needs Microsoft.Network/virtualNetworks/subnets/join/action there: the subscription role covers every group; with a narrower setup assign Network Contributor (or a role with that action) on the virtual network's resource group.",
    "Each server gets its own network security group allowing its roles' ports (7401 peer, 7402 lookup, 7403 edge) from anywhere and, in rule eridian-controller, SSH 22 / WinRM 5986 and the node control listener 7405 only from the controller's egress address (the controller dials the server; nothing calls back). It is deleted with the server.",
    "Azure's console output is not read: a Linux server's SSH host key is trusted on first use and shown on the server for you to compare; a Windows server's WinRM certificate is made by the controller and pinned. No extra permission is needed.",
    `Marketplace images sold under a plan (Rocky Linux, some AlmaLinux images) are listed as "accept terms first" until the subscription accepts their terms once, for example: ${TERMS_EXAMPLE}`,
    `No subnet yet? Create a virtual network first, for example: ${VNET_EXAMPLE}`,
    "The subscription ID may be left empty when the principal sees exactly one enabled subscription. Tenant domains are case-insensitive.",
    "Built-in alternative: Virtual Machine Contributor plus Network Contributor on the resource group, Reader on the subscription, and Network Contributor on each virtual network's resource group (Reader cannot join subnets) — with more access than needed.",
    "Client secrets expire (the script uses one year); rotate the credential in Eridian before then.",
  ],
};

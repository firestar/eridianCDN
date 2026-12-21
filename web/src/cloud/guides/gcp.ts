// Google Cloud setup guide (CS4): a service account with a JSON key and a
// custom project role, set up with gcloud first. permissions/services =
// internal/cloud/gcp RequiredPermissions/RequiredServices (checked by
// guides.test.ts against permissions.json).

import type { ProviderGuide } from "./types";

export const GCP_PERMISSIONS = [
  "compute.projects.get",
  "compute.zones.list",
  "compute.machineTypes.list",
  "compute.images.list",
  "compute.images.get",
  "compute.images.getFromFamily",
  "compute.images.useReadOnly",
  "compute.subnetworks.list",
  "compute.subnetworks.get",
  "compute.subnetworks.use",
  "compute.subnetworks.useExternalIp",
  "compute.firewalls.get",
  "compute.firewalls.create",
  // Card PD2: the controller access rule follows the egress address.
  "compute.firewalls.update",
  "compute.networks.updatePolicy",
  "compute.instances.create",
  "compute.instances.get",
  "compute.instances.delete",
  "compute.instances.setMetadata",
  // Card PD2: new servers' SSH host keys are read from serial port 1.
  "compute.instances.getSerialPortOutput",
  "compute.instances.setLabels",
  "compute.instances.setTags",
  "compute.disks.create",
  "compute.disks.setLabels",
  "compute.zoneOperations.get",
];

export const GCP_SERVICES = ["compute.googleapis.com", "cloudresourcemanager.googleapis.com", "cloudbilling.googleapis.com"];

/** Role ports Eridian opens with its managed firewall rules (docs/operator-guide.md "Ports"). */
export const GCP_FIREWALL_RULES = [
  { rule: "eridian-peer-<network>", port: 7401, tag: "eridian-agent", role: "agent (peer transfers)" },
  { rule: "eridian-lookup-<network>", port: 7402, tag: "eridian-lookup", role: "lookup" },
  { rule: "eridian-edge-<network>", port: 7403, tag: "eridian-edge", role: "edge" },
];

const ROLE_ID = "eridianProvisioner";
const ACCOUNT = "eridian-provisioner";

export const gcpRoleYaml = (perms: string[] = GCP_PERMISSIONS) =>
  [
    "title: Eridian provisioner",
    "description: Lets Eridian create and delete its own Compute Engine servers and their firewall rules.",
    "stage: GA",
    "includedPermissions:",
    ...perms.map((p) => `- ${p}`),
  ].join("\n");

const cli = `#!/usr/bin/env bash
# Eridian: service account ${ACCOUNT} with a custom role and a JSON key.
# Run in Cloud Shell (or after gcloud auth login) as a project owner, with
# the role saved as eridian-provisioner-role.yaml in this directory.
set -euo pipefail
PROJECT=$(gcloud config get-value project)
# Billing account ID (gcloud billing accounts list); leave empty when the
# project already has billing linked.
BILLING_ACCOUNT=""
SA="${ACCOUNT}@\${PROJECT}.iam.gserviceaccount.com"

# 1. Link billing first: compute.googleapis.com cannot be enabled without it.
if [ -n "$BILLING_ACCOUNT" ]; then
  gcloud billing projects link "$PROJECT" --billing-account "$BILLING_ACCOUNT"
fi

# 2. Enable the APIs. With a project override in the key file ("project"),
#    run this for the target project and for the key's own project.
gcloud services enable ${GCP_SERVICES.join(" ")} --project "$PROJECT"

# 3. Custom role, service account and role binding on the project.
gcloud iam roles create ${ROLE_ID} --project "$PROJECT" --file eridian-provisioner-role.yaml
gcloud iam service-accounts create ${ACCOUNT} --project "$PROJECT" --display-name "Eridian provisioner"
gcloud projects add-iam-policy-binding "$PROJECT" --member "serviceAccount:$SA" \\
  --role "projects/$PROJECT/roles/${ROLE_ID}" --condition None

# 4. JSON key: paste the whole file on the next step, then delete it.
#    Refused with "Key creation is not allowed"? See "Key creation exception".
gcloud iam service-accounts keys create eridian-key.json --iam-account "$SA"`;

const keyException = `#!/usr/bin/env bash
# The organization policy iam.disableServiceAccountKeyCreation (or its
# managed form iam.managed.disableServiceAccountKeyCreation) blocks JSON keys.
# An organization policy administrator (roles/orgpolicy.policyAdmin) can
# allow keys for this project only; the rest of the organization keeps it.
set -euo pipefail
PROJECT=$(gcloud config get-value project)
cat > eridian-key-policy.yaml <<EOF
name: projects/\${PROJECT}/policies/iam.disableServiceAccountKeyCreation
spec:
  rules:
  - enforce: false
EOF
gcloud org-policies set-policy eridian-key-policy.yaml
# Managed constraint instead? Use
#   name: projects/\${PROJECT}/policies/iam.managed.disableServiceAccountKeyCreation
# Then run step 4 of the "gcloud script" again.`;

export const gcp: ProviderGuide = {
  identity: "a service account with a JSON key and a custom role",
  steps: [
    'Open Cloud Shell as a project owner, save the "Custom role (YAML)" below as eridian-provisioner-role.yaml, set BILLING_ACCOUNT if the project has no billing account yet, and run the "gcloud script". It links billing, enables the APIs, creates the role, the eridian-provisioner service account and its JSON key.',
    "Billing comes first: Compute Engine (compute.googleapis.com) can only be enabled on a project with a linked billing account (gcloud billing projects link PROJECT --billing-account BILLING_ACCOUNT_ID).",
    `If the key file sets "project" to another project, enable the APIs (${GCP_SERVICES.join(", ")}) on both projects and run the role steps on the target project.`,
    'If the key step fails with "Key creation is not allowed", an organization policy administrator runs the "Key creation exception" for this project, then the key step again.',
    "Paste the whole downloaded eridian-key.json on the next step, then delete the file.",
    `Console instead of gcloud: Billing → link an account; APIs & Services → enable ${GCP_SERVICES.join(", ")}; IAM & Admin → Roles → Create role "Eridian provisioner" with the permissions listed below; Service accounts → create eridian-provisioner, grant it that role on the project; Keys → Add key → JSON.`,
  ],
  permissions: GCP_PERMISSIONS,
  services: GCP_SERVICES,
  copyBlocks: [
    {
      id: "gcp-role",
      label: "Custom role (YAML)",
      filename: "eridian-provisioner-role.yaml",
      language: "yaml",
      text: gcpRoleYaml(),
      hint: "For gcloud iam roles create --file.",
    },
    {
      id: "gcp-cli",
      label: "gcloud script",
      language: "shell",
      text: cli,
      hint: "Links billing, enables the APIs, creates the role, the service account and its key.",
    },
    {
      id: "gcp-key-policy",
      label: "Key creation exception",
      language: "shell",
      text: keyException,
      hint: "Only when the organization policy iam.disableServiceAccountKeyCreation blocks the key; needs an organization policy administrator.",
    },
  ],
  notes: [
    `Inbound firewall: Eridian adds the network tag eridian-node plus one per role to every server and creates one ingress rule per role port on the subnetwork's network: ${GCP_FIREWALL_RULES.map(
      (r) => `${r.rule} (tcp ${r.port} to tag ${r.tag})`,
    ).join(", ")}. Rules that already exist are reused and never changed or deleted, and your own rules are left alone.`,
    "Controller access (nothing calls back to the controller): every server also gets the tag eridian-control and the rule eridian-control-<network> opens tcp 22, 5986 and 7405 only to the controller's egress address; Eridian keeps that rule's sources in step with the address (compute.firewalls.update). The controller reads the new server's SSH host key from serial port 1 (compute.instances.getSerialPortOutput) and removes the startup script after installing (compute.instances.setMetadata).",
    "Servers created without an external IP (no_external_ip) are reachable only if the controller routes to the subnetwork (VPN or Interconnect): the controller dials them; they never need to reach the controller or download anything.",
    "Shared VPC subnetworks: grant compute.subnetworks.use and compute.subnetworks.useExternalIp on the host project too; firewall rules there are left to the host project's administrators.",
    "Delete the downloaded key file after saving; the controller keeps its own encrypted copy.",
  ],
};

// AWS setup guide: an IAM user with an access key and a customer-managed
// policy. permissions = internal/cloud/aws RequiredPermissions (checked by
// guides.test.ts against permissions.json).

import type { OptionalPermission, ProviderGuide } from "./types";

export const AWS_PERMISSIONS = [
  "ec2:DescribeRegions",
  "ec2:DescribeImages",
  "ec2:DescribeInstanceTypes",
  "ec2:DescribeInstanceTypeOfferings",
  "ec2:DescribeSubnets",
  "ec2:DescribeRouteTables",
  "ec2:DescribeSecurityGroups",
  "ec2:CreateSecurityGroup",
  "ec2:AuthorizeSecurityGroupIngress",
  // Card PD2: the controller access group follows the egress address;
  // new servers' SSH host keys are read from their console output.
  "ec2:RevokeSecurityGroupIngress",
  "ec2:DescribeInstances",
  "ec2:GetConsoleOutput",
  "ec2:RunInstances",
  "ec2:CreateTags",
  "ec2:TerminateInstances",
  "ssm:GetParameters",
  "pricing:GetProducts",
];

// Optional (permissions.json "optional" = internal/cloud/aws
// NameserverPermissions, card D5): attaches the managed group
// eridian-nodes-dns to a server's network interface while its nameserver
// switch is on. The access check does not look for it.
export const AWS_OPTIONAL_PERMISSIONS: OptionalPermission[] = [
  { permission: "ec2:ModifyNetworkInterfaceAttribute", neededFor: "needed for nameserver servers" },
];

const POLICY_NAME = "eridian-provisioner";

export const awsPolicy = (actions: string[] = AWS_PERMISSIONS, optional: OptionalPermission[] = AWS_OPTIONAL_PERMISSIONS) =>
  JSON.stringify(
    {
      Version: "2012-10-17",
      Statement: [
        { Sid: "EridianProvisioning", Effect: "Allow", Action: actions, Resource: "*" },
        ...(optional.length
          ? [{ Sid: "EridianNameserver", Effect: "Allow", Action: optional.map((o) => o.permission), Resource: "*" }]
          : []),
      ],
    },
    null,
    2,
  );

const cli = `#!/usr/bin/env bash
# Eridian: IAM user ${POLICY_NAME} with the policy above and an access key.
# Run where the AWS CLI is signed in as an administrator (for example
# AWS CloudShell), after saving the policy as ${POLICY_NAME}.json.
set -euo pipefail
ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text)
aws iam create-policy --policy-name ${POLICY_NAME} --policy-document file://${POLICY_NAME}.json
aws iam create-user --user-name ${POLICY_NAME}
aws iam attach-user-policy --user-name ${POLICY_NAME} \\
  --policy-arn "arn:aws:iam::\${ACCOUNT_ID}:policy/${POLICY_NAME}"
# Prints AccessKeyId and SecretAccessKey once; enter both on the next step.
aws iam create-access-key --user-name ${POLICY_NAME} \\
  --query 'AccessKey.[AccessKeyId,SecretAccessKey]' --output text`;

export const aws: ProviderGuide = {
  identity: "an IAM user with an access key",
  steps: [
    "In the AWS console open IAM → Policies → Create policy, choose JSON, replace the editor content with the \"IAM policy\" below and name it eridian-provisioner.",
    "Open IAM → Users → Create user (no console access), choose \"Attach policies directly\" and select eridian-provisioner.",
    "Open the user → Security credentials → Create access key → \"Application running outside AWS\".",
    "Copy the access key ID and secret access key (AWS shows the secret only once) and enter them on the next step.",
    "Prefer the command line? Save the policy as eridian-provisioner.json and run the \"AWS CLI script\" below instead of steps 1–4.",
  ],
  permissions: AWS_PERMISSIONS,
  optionalPermissions: AWS_OPTIONAL_PERMISSIONS,
  copyBlocks: [
    {
      id: "aws-policy",
      label: "IAM policy",
      filename: `${POLICY_NAME}.json`,
      language: "json",
      text: awsPolicy(),
      hint: "Customer-managed policy limited to the actions Eridian uses.",
    },
    { id: "aws-cli", label: "AWS CLI script", language: "shell", text: cli, hint: "Creates the policy, the user and its access key." },
  ],
  notes: [
    "Firewall: Eridian creates (or reuses) security groups eridian-nodes-agent (TCP 7401, peer transfers), eridian-nodes-lookup (TCP 7402) and eridian-nodes-edge (TCP 7403) in each VPC it launches into, open to 0.0.0.0/0 and ::/0, and attaches those of each server's roles. They are kept when servers are deleted; Eridian never edits or deletes security groups it did not create, and keeps a narrower source you set on its own groups.",
    "Controller access (no callback): eridian-nodes-control opens SSH 22 (Linux) or WinRM 5986 (Windows) and the node control listener 7405 only to the controller's egress address; Eridian moves its rules when that address changes (ec2:RevokeSecurityGroupIngress). The controller reads each new server's SSH host key from its console output (ec2:GetConsoleOutput) before it connects.",
    "Subnets are listed as public (internet gateway route: servers get a public IPv4 address, billed by AWS per hour) or private. The controller dials new servers, so a private subnet works only if the controller routes to it (VPN or Direct Connect); the cost review warns about it.",
    "sts:GetCallerIdentity, used to show which AWS account the keys reach, needs no permission and is not in the policy.",
    "Prices come from the AWS Price List API, which runs only in us-east-1 (whatever region you provision in). A service control policy that denies us-east-1 also blocks pricing; exempt pricing:GetProducts there.",
    "Nameserver servers (optional): while a server's nameserver switch is on, Eridian adds the security group eridian-nodes-dns (UDP and TCP 53 from 0.0.0.0/0 and ::/0) to its network interface and removes it when the switch is turned off; this needs ec2:ModifyNetworkInterfaceAttribute (statement EridianNameserver in the policy). No server will answer DNS? Delete that statement; the access check does not need it.",
    "Official images (Ubuntu, Debian, Amazon Linux, Windows Server) are found through AWS's public SSM parameters (ssm:GetParameters); RHEL, Rocky, AlmaLinux and SUSE through their publishers' AMI owner IDs.",
    "AWS Marketplace AMIs launch only after this AWS account subscribes to the product in AWS Marketplace; without it provisioning stops with a clear error and nothing is billed.",
    "Boot disks are encrypted gp3 volumes. If the account's default EBS encryption uses a customer-managed KMS key, the key policy must let this IAM user use it (kms:CreateGrant, kms:Decrypt, kms:GenerateDataKeyWithoutPlaintext, kms:ReEncrypt*, kms:DescribeKey), or instances fail to start.",
    "ec2:CreateTags is only used to tag on create; a policy that allows it only with the condition ec2:CreateAction = RunInstances works (security groups are then created untagged).",
    "Temporary keys (ASIA…) need the session token and stop working when they expire; prefer a dedicated IAM user (AKIA…). Assuming a role is not supported yet.",
    "Resource \"*\" is required by the EC2 describe and pricing actions; Eridian only terminates instances it created (tagged eridian-provision).",
  ],
};

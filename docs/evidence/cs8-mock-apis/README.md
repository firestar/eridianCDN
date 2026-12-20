# CS8: real adapters against in-process mock cloud APIs (2026-12-20)

Fixture: `go run ./tools/cloudfixture -dir .fixture/cloud-cs8mock -listen
127.0.0.78:7591 -node-listen 127.0.0.78:7595 -mock-apis`. The real AWS,
Azure and GCP adapters talked to `awsmock`, `azuremock` and `gcpmock` on
127.0.0.1 listeners; nothing left the machine, no real credentials, no
spend. Request log: `.fixture/cloud-cs8mock/requests.jsonl` (not kept in
the repo; excerpts below come from it via `jq`).

## Walkthrough

Desktop (1280x720), Provisioning → Provision <provider> → Review → Provision:

| Provider | Screens | Result |
| --- | --- | --- |
| AWS (AWS Sandbox, eu-central-1, fra-a, t3.medium, AlmaLinux 9) | `aws-desktop-review.png`, `aws-desktop-enrolled.png` | review: Create security groups eridian-nodes-agent (7401) and eridian-nodes-edge (7403) in vpc-0b200001; fra-edge-01 `i-0000000000000001` enrolled, awaiting approval, delivery held |
| Azure (Azure Dev, East US, vnet-us/default, gallery eridian-node 1.10.0) | `azure-desktop-review.png`, `azure-desktop-enrolled.png` | review: Create NSG `mrd-<token>-nsg` rules eridian-peer/eridian-edge; use-az-01 enrolled |
| GCP (GCP Demo, europe-west4-a, edge-eu, eridian-agent-v3) | `gcp-desktop-review.png`, `gcp-desktop-enrolled.png` | review: Create firewall rules eridian-peer-eridian / eridian-edge-eridian; ams-gce-01 enrolled |

Mobile (375x812), same flow, one more server per provider:
`aws-mobile-review-reuse.png` (Reuse sg-0000000000000003/4, read back with
DescribeSecurityGroups), `azure-mobile-review.png` (per-server NSG, Create),
`gcp-mobile-review-reuse.png` (Reuse both rules via firewalls.get),
`mobile-jobs-enrolled.png`. Final status: 0 running, 6 servers awaiting
approval, 0 failed.

## Recorded provider requests (excerpts)

AWS (non-DryRun):

```
137 CreateSecurityGroup  GroupName=eridian-nodes-agent VpcId=vpc-0b200001
138 AuthorizeSecurityGroupIngress GroupId=sg-0000000000000003 FromPort=7401 CidrIp=0.0.0.0/0 CidrIpv6=::/0
139 CreateSecurityGroup  GroupName=eridian-nodes-edge VpcId=vpc-0b200001
140 AuthorizeSecurityGroupIngress GroupId=sg-0000000000000004 FromPort=7403 ...
141 RunInstances ImageId=ami-0a1a900000000a191 InstanceType=t3.medium SubnetId(NI)=subnet-0b20000001
    NetworkInterface.1.SecurityGroupId.1=sg-0000000000000003 NetworkInterface.1.SecurityGroupId.2=sg-0000000000000004
    UserData=[redacted 4580 bytes]
```

Account checks also show the DryRun probes (`DryRun=true`, answered 412
DryRunOperation) for DescribeRegions … CreateSecurityGroup,
AuthorizeSecurityGroupIngress, RunInstances, TerminateInstances; AWS
Legacy's rotated secret gets 401 AuthFailure.

Azure (`PUT Microsoft.Resources/deployments`, seq 240), template resources:

```
Microsoft.Network/networkSecurityGroups  …-1-nsg  rules eridian-peer 7401 src *, eridian-edge 7403 src *
Microsoft.Network/publicIPAddresses      …-1-ip
Microsoft.Network/networkInterfaces      …-1-nic  networkSecurityGroup.id = …/networkSecurityGroups/…-1-nsg
Microsoft.Compute/virtualMachines        …-1      networkProfile.networkInterfaces = …/networkInterfaces/…-1-nic
parameters: customData = [redacted 3878 bytes]
```

GCP:

```
275 firewalls.insert eridian-peer-eridian network projects/eridian-test-1/global/networks/eridian src 0.0.0.0/0 targetTags [eridian-agent] tcp 7401
277 firewalls.insert eridian-edge-eridian … targetTags [eridian-edge] tcp 7403
278 instances.insert cprv-…-1 tags.items [eridian-node, eridian-agent, eridian-edge]
    metadata startup-script = [redacted 3867 bytes]
```

## Redaction check

324 calls (aws 155, azure 118, gcp 51); a `jq` scan of every line for
`erdn1.`, `ERIDIAN_TOKEN`, `PRIVATE KEY`, `ya29.`, the mock access token,
the mock AWS/Azure secrets, `Bearer` and `AWS4-HMAC` found 0 matches.
Headers are never logged; user data, customData, adminPassword,
client_secret, JWT assertions and startup scripts are replaced by
`[redacted N bytes]`. Non-2xx answers besides DryRun 412: the rotated AWS
Legacy key (401) and existence checks (404 deployment / firewalls.get
before create), all expected.

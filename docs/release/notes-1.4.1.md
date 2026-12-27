## Eridian 1.4.1 (draft)

1.4.1 upgrades 1.4.0 in place. Controllers and nodes keep their data; the
database needs no migration. Upgrade the controller first. Servers created
before keep their firewall as it is.

## OVHcloud projects without room for security groups

Many new OVHcloud Public Cloud projects may create servers but no security
groups: their security group quota is 0 in every region (tested on a real
project). Until now Eridian could not create a server there.

- **Such regions now work.** The server gets the project's default
  security group unchanged (Eridian never changes it) and the same inbound
  rules in its own firewall: nftables rules loaded from the first-boot data
  before the controller connects, and again at every boot before the
  network comes up. SSH and the node control port accept only the
  controller; the role ports (and 80/443 for edges that asked) are open as
  before; everything else is dropped, IPv4 and IPv6.
- **Weaker, and Eridian says so.** The estimate, the review dialog, the job
  and server detail, the MCP preview and the guide say plainly that the
  provider filters nothing for these servers: traffic reaches the server
  before it is filtered, root on the server can turn the rules off, and at
  first boot there is a moment before the rules load (only SSH, key-only,
  can listen then; in the test nothing did). A server whose rules do not
  load powers off and is deleted.
- **Port 53 follows the nameserver switch** on these servers too, through a
  root-only unit; the node service gets no firewall rights.
- **Eridian's own security groups stay the first choice** whenever the
  project has room. The quota is read just before the estimate and the
  create, so the plan you review is the plan used.
- **Clearer credential check.** It names the security group quota of each
  region instead of reporting a missing role, and no longer suggests
  deleting resources. OVHcloud support can raise the quota; the
  Control Panel's quota upgrade does not include security groups.

## Fixes

- OVHcloud: a security group rule refused by the rule quota was taken for a
  rule that already exists, so a server could get a group without all its
  rules; the create now fails with the quota message.

## Tested

- One real OVHcloud server (CA, GRA11, d2-2, Ubuntu 24.04) with the host
  firewall: enrolled, nameserver switch on and off, reboot, removal; the
  project was left exactly as before. Details:
  `docs/evidence/b11-ovh-live/README.md`.

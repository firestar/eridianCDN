## Eridian 1.4.1

1.4.1 upgrades 1.4.0 (and 1.3.0) in place. Controllers and nodes keep their
data; the database needs no migration. Upgrade the controller first; nodes
can follow later. Servers created before keep their firewall as it is.

Make a backup before you upgrade. To go back, restore the backup and
install the older package.

## OVHcloud projects that cannot create security groups

Many new OVHcloud Public Cloud projects may create servers but no security
groups: their security group quota is 0 in every region (seen on a real
project; it looks like OVHcloud's lock on new projects). Until now Eridian
could not create a server there.

- **Such regions now work, with the firewall on the server itself.** The
  server gets the project's default security group unchanged (Eridian never
  changes it) and the same inbound rules in its own firewall: nftables
  rules loaded from the first-boot data before the controller connects,
  and again at every boot before the network comes up. SSH and the node
  control port accept only the controller; the role ports (and 80/443 for
  edges that asked) are open as before; everything else is dropped, IPv4
  and IPv6.
- **This is weaker than a provider firewall, and Eridian says so.** The
  provider filters nothing for these servers, so all traffic reaches the
  server before it is filtered; anyone with root on the server can turn
  the rules off; and at first boot there is a short moment between the
  network coming up and the rules loading (in the test nothing listened
  then, not even SSH). A server whose rules do not load powers off and is
  deleted. The estimate, the review dialog, the job and server detail, the
  MCP preview (`WEAKER FIREWALL`) and the guide all say this.
- **Port 53 follows the nameserver switch** on these servers too, through
  a root-only unit; the node service gets no firewall rights. The DNS page
  and MCP no longer tell you to open a cloud security group for them; on
  Ubuntu, where systemd-resolved holds 127.0.0.53:53, they point you at
  `nameserver.listen` with the server's public address.
- **Eridian's own security groups stay the first choice** whenever the
  project has room. The quota is read just before the estimate and the
  create, so the plan you review is the plan used.
- **Clearer credential check.** It names the security group quota of each
  region instead of reporting a missing role, and no longer suggests
  deleting resources. OVHcloud support can raise the quota; the Control
  Panel's quota upgrade does not include security groups.

## Fixes

- OVHcloud: a security group rule refused by the rule quota was taken for a
  rule that already exists, so a server could get a group without all its
  rules; the create now fails with the quota message.

## What was and was not tested

- **OVHcloud was tested with one real server** (CA account, GRA11, d2-2,
  Ubuntu 24.04, agent role) using the host firewall: create, firewall
  loaded, enroll, nameserver switch on and off, reboot (no unfiltered
  moment after a reboot), removal; the project was left exactly as before.
  A first run found a boot hang that is fixed in this release. Details:
  `docs/evidence/b11-ovh-live/README.md`.
- **Not covered at OVHcloud:** a project that has room for security groups
  (Eridian's own groups were tested against a simulated API only); other
  regions, sizes and images; the edge and lookup roles; IPv6 (not probed);
  the controller and role ports from an address other than the
  controller's (checked by tests only); more than one server at a time.
- **Hetzner Cloud is still tested against a simulated API only:** no real
  server was created there.
- DigitalOcean, Akamai Linode and Vultr: unchanged since 1.4.0 (tested with
  one real server each for 1.4.0).

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: no 1.4.1 Windows download. The Windows download stays on
  1.2.1 until a newer MSI has been tested on a Windows device; 1.2.1 nodes
  work with a 1.4.1 controller but cannot be DNS nameservers.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`.

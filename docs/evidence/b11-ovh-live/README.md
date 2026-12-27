# B11: real OVHcloud test, one server, host firewall fallback

Card B11, 2026-12-26/27. Separate test controller on a private machine
(not meridian-01), console over TLS on a Tailscale address only, login
required. First the released 1.4.0 build (loopback copy of the 1.4.0 feed,
signed by the release key); for the runs, builds of branch r17-ovhlive
(`1.4.1-b11` at dd3678d, `1.4.1-b11.2` at 7f4bf14) from a loopback feed
signed with a throwaway Ed25519 key. Currency rates: ECB reference rates of
2026-12-24 (EUR 1.0695 USD; CAD 0.696198 USD = 1.0695 / 1.5362). The
account is the owner's live OVHcloud CA project (named "Prod" in the
console). Read-only inventories (Keystone login plus GET only) before and
after; only resources this test created were deleted. No logins, account
IDs or public addresses in this file.

## What the project allows

Read per region (all 9: BHS5, DE1, EU-SOUTH-MIL, EU-WEST-PAR, GRA11, RBX-A,
SBG5, UK1, WAW1) from Neutron (`GET /v2.0/quotas/{project}/details.json`)
and Nova (`GET /limits`):

| Quota | Every region |
|---|---|
| Neutron security_group | limit **0**, used 1 (the `default` group) |
| Neutron security_group_rule | limit **0**, used 20 (the default group's rules) |
| Nova instances / cores / RAM | 3 / 6 / 25000 MB (GRA11: 8 / 34 / 92160 MB), none used |
| ports / floating IPs / networks | 40 / 4 / 3 (GRA11: 40 / 15 / 20) |

The credential check's free write (`POST /security-groups`) got HTTP 409
"Quota exceeded for resources: ['security_group']", which matches the
Neutron limit; Nova's legacy `maxSecurityGroups` (10) is a nova-network
figure Neutron does not use. So the project can create servers (not in
discovery mode: compute quotas are above 0) but cannot create security
groups or rules. The default group allows all inbound traffic (IPv4 and
IPv6) and all outbound traffic except TCP and UDP 25, 465 and 587. This
looks like OVHcloud's anti-spam lock on new projects: OVHcloud documents
that port 25 is blocked by default on Public Cloud instances "to prevent
abuse"; with no room for groups the mail ports cannot be opened either.
The quota guide (Public Cloud > Project Management > Quotas, "Increase
your quotas") sells instance tiers that list no security groups; OVHcloud
documents no firewall service for Public Cloud instance addresses ("OVHcloud
doesn't provide a built-in firewall-as-a-service"), so there is no better
network-level filter to use.

## The fallback (r17-ovhlive)

When a region has no room for Eridian's own groups (`eridian-control`,
`eridian-roles-*`), the firewall plan (estimate and review) and Create both
read the quota just before and switch to the host firewall:

- the server gets the project's **default group, unchanged** (Eridian never
  adds, changes or deletes its rules) and server metadata
  `eridian-filter=host`;
- the first-boot data becomes multipart: a cloud-config `bootcmd` writes
  `/etc/eridian-hostfw/{rules.nft,apply}` and loads nftables table
  `inet eridian`: inbound policy drop (IPv4 and IPv6), loopback,
  established/related, needed ICMP/ICMPv6 (neighbour discovery, router
  adverts, packet too big, unreachable, time exceeded, parameter problem,
  echo), DHCPv4/DHCPv6 replies, SSH and 7405 only from the controller's
  egress addresses, role ports (and 80/443 for edges that asked) from
  anywhere, UDP/TCP 53 only while the nameserver switch is on;
- `eridian-hostfw.service` (DefaultDependencies=no, before
  network-pre.target and ssh, `FailureAction=poweroff`) loads it on every
  later boot before the network; if the rules cannot be loaded at first
  boot, sshd is stopped and masked and the server powers off; the engine
  then deletes it;
- port 53 follows the switch without giving the node service any firewall
  right: the nameserver engine writes `on`/`off` to
  `/var/lib/eridian/node/hostfw-dns`; the root-only path unit
  `eridian-hostfw-dns.path` runs `apply dns`, which only adds 53 to or
  empties the set `dns_ports` (a compromised node service can at most open
  or close 53, where it may already listen);
- the installer checks the table is loaded (else the install fails and the
  server is deleted) and records `host_firewall: eridian-nftables`;
- the estimate, review dialog, job detail and server detail, the MCP
  preview (warning `WEAKER FIREWALL`) and the guide say plainly that the
  provider filters nothing and why the server's own firewall is weaker.
  Eridian's own groups stay the preferred way whenever the quota allows;
  regions with quota 0 stay offered.

## Runs (GRA11, d2-2, Ubuntu 24.04, role agent, approval manual)

Estimate shown: CAD 12.19 per month (USD 8.49), firewall plan
`host_only` with 2 entries of kind `host_firewall` (22/7405 from the egress
address, 7401 public) and the warning. OVHcloud's public CA catalog prices
`d2-2.consumption` at CAD 0.0167 per hour (12.191 = 0.0167 x 730).

Probe method as in B8: from the moment the controller knows the address,
TCP connects every second to 9999 (no rule allows it), 22, 7405 (egress
only; the probe runs from the egress address) and 7401 (public); a TCP and
a UDP DNS query to 53 for the nameserver steps. `refused` = the host
answered, `timeout` = dropped or not up.

### Run 1 (1.4.1-b11): failed, found a boot deadlock

Created; address at +84 s; the rules loaded (console: "eridian host
firewall: loaded (port 53 off)"); 9999 dropped from +108 s. Then the boot
stopped: sshd never listened (22 refused for 2.5 minutes). Cause: `bootcmd`
runs in cloud-init's network stage, which is ordered before
sysinit.target; the blocking `systemctl start eridian-hostfw-dns.path`
(a path unit is ordered after sysinit.target) waited for itself. The mock
and the unit tests stub systemctl, so they could not see it. Canceled; the
controller deleted the server; inventory equal to before. Fix 7f4bf14:
`systemctl --no-block start`, and a test that no systemctl start/restart
in the first-boot data blocks.

### Run 2 (1.4.1-b11.2): passed

Times from the create call:

- address known +78 s; host first answered +88 s;
- **unfiltered window**: 9999 answered `refused` on 5 probes (+88..90 s and
  +99..100 s; the host brings the network up twice) while 22, 7405 and 7401
  were refused as well: **nothing listened**, not even sshd. From +101 s
  9999 timed out for the rest of the run (450 probes);
- SSH open +105 s, install from +113 s, host firewall result
  `eridian-nftables`, 7405 and 7401 open +123 s, enrolled +132 s; host key
  `console_output` (Nova console log), bootstrap revoked, node pending with
  delivery held, version 1.4.1-b11.2;
- nameserver (node approved, delivery held): before the switch TCP and UDP
  53 timed out; on: the host firewall opened 53 within seconds (TCP turned
  from timeout to refused); the node could not bind `:53`
  (systemd-resolved holds 127.0.0.53:53, known and reported in the DNS
  page); with `nameserver.listen` set to the public address TCP 53 opened
  and UDP 53 answered (REFUSED for `.`, as expected); off: TCP and UDP 53
  timed out again within 10 s;
- **reboot** (switch on, Nova soft reboot): down +428..443 s; back at
  +444 s with 9999 already dropped (**no unfiltered window after a
  reboot**: the unit loads the rules before the network); 53 refused, then
  open and answering once the node service was up (the switch file
  survived the reboot); the node reconnected;
- switch off (53 dropped), node revoked, server removed: deleted 13 s
  after the request; the provision ended `canceled` ("every server
  removed").

### Inventory after both runs

Equal to the inventory before run 1 in every region and every kind
(servers, keypairs, ports, floating IPs, security groups with all rules,
volumes): no server, port, volume or keypair of ours; no group created;
the default groups unchanged. The only other difference (review): Nova's
GRA11 compute limit counter `totalSecurityGroupsUsed` went from 0 to 1,
with the Neutron group list itself unchanged; it counts the existing
default group once a server used it, not a group of ours.

Cost: 2 servers, about 4.5 and 10 minutes, at CAD 0.0167 per hour; OVHcloud
bills started hours: at most CAD 0.04.

## Differences from the mock, and fixes (r17-ovhlive)

| # | Real behaviour | Mock before | Fix | Test |
|---|---|---|---|---|
| 1 | security_group and security_group_rule quota 0 in every region; group create answers 409 "Quota exceeded for resources: ['security_group']" | no group or rule quota | dd3678d: fallback above; credential check names the quota per region (no "role missing", no "delete unused resources") | mock `Region.GroupQuota/RuleQuota`, quota details, 409s; `quota_test.go`, `engine_b11_test.go` |
| 2 | a rule create over quota answers 409, like an existing rule | rules never over quota | dd3678d: a quota 409 on a rule create fails the create (before, a group without its rules would have been attached) | `TestCreateWithFullRuleQuota` (fails without the fix) |
| 3 | default group allows all inbound and outbound but mail ports | default group open inbound | mock: servers attached to it on purpose (`eridian-filter=host` + nftables in the user data) are `HostFirewall`, others still `UnfilteredBoot` | `TestCreateWithZeroGroupQuotaUsesHostFirewall` |
| 4 | blocking `systemctl start` in bootcmd deadlocks the boot | systemctl stubbed | 7f4bf14: `--no-block` | `TestHostFirewallBoot` |

Other tests: `hostfw_test.go` (rules for IPv4/IPv6, multipart and YAML
shape, first boot, reboot, switch on/off, symlinked flag, failed load and
missing nft power off), `TestHostFirewallFollowsSwitch` (nameserver),
`TestHostFirewallFlag` (roles), `TestHostFirewallEridian*` (installer),
web `firewall.test.ts` (warning and summary). The cloud-config was also
parsed with PyYAML.

## Open points

- The DNS page's generic "to open the port ... cloud security group"
  advice also shows for host-firewall servers while 53 is refused (no
  listener); the cloud firewall line next to it is correct.
- Controller and role ports from a source other than the egress address
  were not probed (the probe machine is the egress); the rules are checked
  by tests and the drop policy by port 9999.
- IPv6 was not probed (no IPv6 at the test machine); the ruleset covers it.
- Between DHCP and the rules loading at first boot the provider filters
  nothing; in the run nothing listened then.

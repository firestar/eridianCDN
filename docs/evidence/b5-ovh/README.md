# B5 OVHcloud adapter (OpenStack): evidence

Branch `r17-ovh` (from `r17-cloud` f8045e8), worktree `wt/r17-ovh`.
Contract v49 (`docs/budget-clouds-contract.md`). Mocks only: no real
account, no credential, no spend. The only real network calls were
unauthenticated reads of OVHcloud's public order catalog and API schema
and of the public OVHcloud docs (github.com/ovh/docs), on 2026-12-24.

## Provider facts checked

| Fact | Source (2026-12-24) | Adapter |
|---|---|---|
| OVH REST API has no security group resource | api.ovh.com/1.0/cloud.json (card) | everything through OpenStack |
| Keystone v3 password login scoped to the project; token valid 24 h; X-Subject-Token; catalog with `region_id`, `interface`, `url`; roles like `objectstore_operator` | docs `managing_tokens` | token in memory only, renewed 5 min before `expires_at` and after any 401; public endpoints only |
| Endpoint hosts `*.cloud.ovh.net` (US `*.cloud.ovh.us`) | docs `managing_tokens` | only `https` on `*.ovh.net`/`*.ovh.us`/`*.ovh.ca`, default port, no user info/query; others ignored and reported unverified |
| "default" security group allows all in/out; do not change it; reset by automated tasks; a new group allows only egress | docs `setup_security_group` | default group never attached; ports checked after create (stop + permanent error if a port carries it, has no group or port security off) |
| Every instance gets an IPv4 and an IPv6 (Public Mode) | docs `configuration-02-how-to-configure-ipv6` | rules for IPv4 and IPv6; public network `Ext-Net` |
| Local Zones: no Floating/Additional IP, no Windows images; **security groups not mentioned** | docs `local-zones-capabilities-limitations` (updated 2026-01-16) | Local Zones listed unavailable (`restricted`), refused in RegionCatalog/Create/FirewallPlan |
| Price catalog: `GET https://<area>/v1/order/catalog/public/cloud?ovhSubsidiary=X`, no login, 8.1 MB (IE), `locale.currencyCode`, prices 1e-8 units without tax | downloaded IE, GB, CA, ASIA, US | streamed, reduced to hourly instance plans, cached 1 h per subsidiary |
| Instance plan codes `<flavor>.consumption` (1-AZ), `.consumption.3AZ`, `.consumption.LZ.{EU,EUROZONE,AF}`, `.monthly.postpaid`; US: `.consumption.US-EAST-LZ-DAL-A`; IE b3-8 hourly 5120000 = 0.0512 EUR | catalog IE/US | 1-AZ and 3-AZ matched by region kind; unknown kind or no single hourly price = unavailable, never zero; monthly never used |
| Hourly pricing: type/capacity `consumption`, commitment 0, `intervalUnit` `hour`+1 (EU) or `none` with blob price interval `PT1H` (US) | catalog IE/US | both forms accepted, nothing else |
| Windows flavors `win-…`, `blobs.technical.os.family` windows | catalog | not offered |
| Subsidiaries per area | `nichandle.OvhSubsidiaryEnum` of eu/ca/us `/1.0/order.json`; eu refuses `CA` ("invalid ovhSubsidiary") | `apiv1.OVHSubsidiaries` with price host |

## Design decisions

- **Subsidiary**: new optional, non-secret field `subsidiary` in
  `CloudOVHSecret` (additive contract change in the B0 file
  `api/v1/cloud_providers.go`: field + one validate call; list and checks in
  `api/v1/cloud_provider_ovh.go`). Empty = `US` for auth.cloud.ovh.us users,
  else prices unavailable (Validate reports it unverified). `US` only with
  the US auth URL and vice versa.
- **Idempotency** (`servers.go`): Nova has no client token and no unique
  names. Guarantee = per-process mutex per token + lookup (name filter
  `^<serverName(token)>$`, metadata `eridian-token` decides) + Nova keypair
  `eridian-lock-<name>` created before the server (keypair names are unique
  per user: 409) and deleted once the server is listed; its public key is
  derived from a per-process secret so a lost answer is recognised; a lock
  older than 15 min without a server is taken over. Lost create answers are
  looked up before anything is resent. What the provider really guarantees:
  only keypair-name uniqueness; the rest is the adapter. Residual risk: two
  controller processes on one credential both taking over the same stale
  lock at once. The keypair is never given to a server.
- **Firewall**: Neutron groups per region, kept: `eridian-control`
  (22 + 7405 from egress, synced), `eridian-roles-<roles>` (7401/7402/7403
  from 0.0.0.0/0 and ::/0), `eridian-web` (80/443, edges with open_web),
  `eridian-dns` (udp+tcp 53, port update while the nameserver switch is
  on). Attached at create via Nova `security_groups` (applied to the port
  Nova makes before boot). Region refused when Neutron lacks the
  `security-group` extension or Ext-Net has `port_security_enabled: false`.
- **Fixed address**: never claimed (`AddressLost: replaced`): the Ext-Net
  address belongs to the Nova-created port; no doc proves it survives.
- **Host keys**: console path kept (`HostKeyReader`, Nova
  `os-getConsoleOutput` length 2000); registry stays `console_output`.
- **Delete**: server, then ports left with its device ID, then its lock.
  No volumes (flavor local disk is the boot disk) and no per-server groups
  are created, so none to delete. Missing server succeeds.
- **Errors**: Keystone 401 → permanent failed_precondition "refused the
  login"; 403 → permanent permission_denied naming the OVHcloud role;
  "Quota exceeded" → permanent resource_exhausted; ERROR "No valid host" at
  create → failed server deleted, permanent resource_exhausted "sold out";
  429 → retryable (restapi honours Retry-After, also for POST); 409 →
  retryable. Password and tokens are in every client's redaction list; Nova's
  `adminPass` is discarded.
- **Streaming**: `catalogFilter` transport under restapi decodes the
  catalog token by token (64 MiB bound) and hands restapi a small JSON.
  Keystone's X-Subject-Token is captured by a per-login transport. Both use
  restapi (no redirects, retries, redaction).

## Not provable without a real account (reported, not passed)

- That security groups really filter Ext-Net in 1-AZ and 3-AZ regions (docs
  say groups apply to instances; the adapter also checks the extension,
  `port_security_enabled` and each port). Local Zones not offered.
- Exact OVHcloud role names in Keystone (`compute_operator` …): Validate
  does not rely on them, it probes reads and two free writes.
- Nova keypair 409 and `created_at` format on OVHcloud; name filter regex
  support; that a server is listed right after the 202.
- That `os-getConsoleOutput` returns cloud-init output on OVHcloud images
  (Horizon shows a "Log" tab); if not, the engine trusts the first key seen
  (logged) and B5's spec would need `generated`.
- The fault text of a sold-out flavor and the quota message wording.
- 3-AZ region names beyond EU-WEST-PAR and EU-SOUTH-MIL (others: no price),
  CA-EAST-TOR/AP-SOUTH-MUM kinds (no price until known).
- Whether 3-AZ regions give instances Public Mode addresses on Ext-Net.

## Tests (all against `ovhmock`)

`go test -race ./internal/cloud/ovh/...`: TestMockMatchesAdapter,
TestCredentialShape, TestEndpointAllowList, TestValidate (good, missing
Network Security Operator, read-only, no subsidiary, bad password; access
check leaves nothing), TestRegionsAndNetworkChecks (LZ restricted, foreign
endpoints dropped, no SG extension / port security off refused),
TestCatalogAndPrices (EUR/GBP/CAD, 730 h, 3-AZ plan, ambiguous and
monthly-only = unavailable, Windows/disabled/private skipped, GPU, image
families, two Glance pages, catalog fetched once), TestHourlyPlanRules,
TestCreateIdempotent (lost answer, retry, 16 concurrent calls on 2 tokens →
2 servers, second process, busy lock, stale lock, foreign metadata),
TestCreateGroupsAndFiltering (rules IPv4+IPv6, egress change synced,
default group → stopped + permanent), TestCreateErrors (429, quota, sold
out deleted, Windows image/flavor, LZ, no-SG region, no egress, missing
role, token expiry → relogin), TestDelete (left port, lock, missing,
groups kept), TestFirewallPlanAndNameserver, TestHostKeysFromConsole,
TestNoSecretInLogsOrErrors, TestProvisionThroughEngine (connect → EUR/USD
estimate 74.752 EUR / 82.2272 USD, disk 50 GiB included, traffic absent →
create with 429 + lost answer → console host key pinned → enrolled, bootstrap
revoked → cancel → deleted, no ports/locks left → quota provision failed
permanently and cleaned up; no secret in store/events/jobs).

`go list -deps ./cmd/eridian`: `internal/cloud/ovh` yes, `ovhmock` no.
Web: `tsc --noEmit` and `vitest run src/cloud` (101 tests) green.

## Handoffs (files owned by other cards, contract section 10)

- B6: add `ovh` to `web/src/cloud/guides/index.ts` `GUIDES` and to
  `permissions.json` (`permissions-fixture.json`; generator gets
  `ovh.RequiredPermissions()`); the OVH credential form gets a `<select>`
  for `subsidiary` from `OVH_SUBSIDIARIES` (`guides/ovh.ts`), "US" only with
  the US auth URL.
- B7: wire `ovhmock` into `tools/cloudfixture -mock-apis`: `ovhmock.New()`,
  serve, set `Server.URL`, adapter `ovh.Options{AuthURL: ovhmock.AuthURL(url),
  AllowLoopback: true, PriceBaseURL: ovhmock.PriceBaseURL(url)}`,
  `OnRun` boots the VM from `Srv.UserData` and returns its console.
  Credential data: `ovhmock.User`/`Password`/`ProjectID`, subsidiary `IE`.
- B0 owner: note the additive `subsidiary` field in the contract (§3.2).

## B0 files touched

- `api/v1/cloud_providers.go`: `CloudOVHSecret.Subsidiary` + validate call.
- Built-flag-aware tests copied verbatim from `r17-hetzner` (identical
  content, merges cleanly): `api/v1/cloud_providers_test.go`,
  `internal/cloud/budget_test.go`,
  `internal/roles/controller/cloud_adapters_test.go`.

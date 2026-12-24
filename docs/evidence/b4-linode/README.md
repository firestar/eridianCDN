# B4 Akamai Linode adapter: evidence

Card B4 (contract v49, `docs/budget-clouds-contract.md`). Branch
`r17-linode` from `r17-cloud`, worktree `wt/r17-linode`. Mocks only: no
real API call with a credential, nothing created, nothing spent. The only
network reads were the public documentation and the public, unauthenticated
`GET /v4/regions`, `/v4/linode/types`, `/v4/images` (2026-12-24) to confirm
response shapes.

## Changed paths

```
internal/cloud/linode/{linode,validate,catalog,instances,firewall,errors}.go
internal/cloud/linode/{mock,linode,engine}_test.go
internal/cloud/linode/linodemock/linodemock.go
api/v1/cloud_provider_linode.go        (Built = true, lifetime deleted_with_server, fixed-address hint)
internal/roles/controller/cloud_linode.go (registerCloudAdapter)
web/src/cloud/guides/linode.ts
docs/evidence/b4-linode/README.md
```

Not edited (owned by other cards, contract §10): `tools/cloudfixture/**`
(B7 wires `linodemock.New()` into `-mock-apis`; `Server.OnCreate` gives
the decoded user data for booting), `web/src/cloud/guides/{index.ts,
permissions.json}` and `internal/cloud/guides_test.go` (B6 adds
`linode.RequiredScopes()` / `LINODE_SCOPES`).

## Provider facts checked against the docs

Source: techdocs.akamai.com/linode-api/reference (`.md` pages), fetched
2026-12-24.

| Fact | Doc | Result in the adapter |
|---|---|---|
| Regions public, `capabilities`, `status`, `site_type` | List regions (live `GET /v4/regions`) | offered: `site_type core`, `status ok`, capabilities `Linodes` + `Metadata` + `Cloud Firewall`; other core regions listed unavailable (`restricted`, detail names what is missing); distributed sites left out |
| Plan availability per region | List regions' availability (public) | `GET /regions/{id}/availability`; unavailable plans listed `disabled`, reason `unavailable`; failure to read = nothing marked |
| Types: `memory`/`disk` MB, `transfer` GB, `price.monthly` USD, `region_prices[]` | List types (live) | disk GiB = MB/1024 (25600 MB sold as 25 GB), traffic bytes = GB × 10^9 (1000 GB sold as 1 TB, pooled per account), region price wins; GPU plans only where `GPU Linodes`, premium only where `Premium Plans`; x86-64 only (amd64) |
| Images need `cloud-init` capability for user data | Create a Linode ("Use cloud-init") | images without it are listed disabled (`unsupported`) and refused at create |
| User data: base64, "Unencoded data can't exceed 65535 bytes when encoded"; shell scripts accepted | Create a Linode; Metadata service overview ("cloud-config scripts, shell scripts") | base64 text kept ≤ 65535 bytes (stricter reading); `cloud.LinuxUserData` shell script |
| Root credential: one of `root_pass`, `authorized_keys`, `authorized_users` required; `root_pass` 11-128 chars, no `\` or `"` | Create a Linode | **root_pass is not strictly required** (keys would do), but keys would land in root's authorized_keys and outlive the bootstrap revoke; the adapter sends a random 40-char password (never stored, logged, tagged or returned; redacted from errors via restapi Secrets) and the first-boot data locks it (`passwd -l root`) |
| Firewall at create, legacy interfaces | Create a Linode: `firewall_id` "for Linodes using VLAN and legacy configuration profile interfaces only" | `firewall_id` = the server's firewall |
| Firewall at create, Linode Interfaces | Create a Linode: `interfaces[].firewall_id`; "If no default firewall is available and -1 is not specified, the request fails" | public interface with `firewall_id`; generation `legacy_config` first, `linode` on a 400 naming interfaces (remembered per credential) |
| One firewall per Linode | Create a firewall: "A service can have one assigned firewall enabled at a time" | **one firewall per server** (nameserver switch changes its rules); lifetime changed to `deleted_with_server` |
| Firewall label 3-32, starts with letter, unique; ≤25 rules; ≤255 addresses per rule; ports ≤15 pieces | Create a firewall | label `eridian-<20 hex of token hash>`; control rule split per 255 addresses |
| Linode label 3-64, alnum ends, `[A-Za-z0-9._-]`, no `--`/`__`/`..` | Create a Linode | `<node name>-<8 hex of token>`; uniqueness **not documented** |
| Tags need read-write Linodes **and Tags** for restricted users | Create a Linode | token tag `eridian-t-<hash>`; guide asks for an unrestricted user or the grants |
| Scopes per call; `X-OAuth-Scopes` response header | each operation's "Permissions and scopes"; Response headers | Validate reads the header on `GET /profile` |
| PAT scopes space-separated | Create a personal access token | guide CLI script |
| Smallest scopes | per operation | `linodes:read_write`, `firewall:read_write`, `images:read_only` (regions/types/availability are public) |
| Rate limits: 429 + `Retry-After`; create 20 per 15 s | Rate limits | restapi retries 429 (any method) honoring Retry-After; mapped `resource_exhausted`, retryable |
| 401 invalid/expired token; 403 restricted | Errors 401/403 | see error mapping |
| Reserved IP is "a persistent, static address" | Get networking information | `AddressFixed` only when `ipv4.public[0].reserved`; else lost when `replaced` |

## Idempotency: what the provider guarantees and what the adapter adds

Linode has **no client token** and does not document Linode labels as
unique. Guarantee "never two servers for one token" is built from:

1. per-token mutex in the controller process (concurrent calls wait and then
   find the first call's server) — `TestCreateIdempotent` (6 goroutines);
2. lookup of tag `eridian-t-<hash>` before every create (retry, lost answer)
   — `TestCreateIdempotent` (lost 502 answer, retry: 1 create call);
3. lookup again after a retryable error or a "label must be unique" refusal;
4. lookup after create: if another controller process created one too, keep
   the lowest ID, delete the rest — `TestCreateIdempotent` (two adapters,
   labels not unique at the mock, 50 ms create delay: 1 server, 1 firewall).

Relies on: IDs growing with creation and the list reflecting the create
(not documented as strongly consistent → **unverified**). Firewall labels
are documented unique, so the firewall is never duplicated.

## Server never unfiltered

Firewall is created (or brought in step) first, then named in the create
request. After create (legacy) the adapter checks
`GET /linode/instances/{id}/firewalls`; a missing one is attached
(`POST /networking/firewalls/{id}/devices`), and if that fails the server is
deleted — `TestCreateAttachesForgottenFirewall`. A server found without its
firewall is deleted. A disabled firewall is re-enabled. Inbound policy
`DROP` covers IPv4 and IPv6; every rule lists IPv4 and IPv6 sources.

## Error mapping (`errors.go`)

| Case | Code | Retry |
|---|---|---|
| bad token (401) | failed_precondition "token was rejected" | permanent |
| missing scope (401 "not authorized to use this endpoint") | permission_denied, names the scopes | permanent |
| restricted user (403) | permission_denied, names the grants | permanent |
| account limit (400, keyword limit/quota) | resource_exhausted | permanent |
| sold-out plan (400, keyword sold out/not available in) | resource_exhausted | permanent |
| rate limit (429) | resource_exhausted | retryable |
| 5xx / network | unavailable | retryable |

No error carries the token, root password or user data (tests check).

## Tests (all green)

`go test ./internal/cloud/linode/...`: `TestMockMatchesAdapter`,
`TestValidate`, `TestValidateBadTokenAndCredential`, `TestRegions`,
`TestRegionCatalog`, `TestResolveImage`,
`TestCreateFirewallAttachedAtCreate`, `TestCreateIdempotent`,
`TestCreateLinodeInterfaces`, `TestCreateErrors`,
`TestCreateAttachesForgottenFirewall`, `TestGetDelete`,
`TestFirewallPlan`, `TestControlRulesSplit`, `TestNameserverFirewall`,
`TestEgressChangeSyncsRules`, `TestProvisionThroughEngine` (connect → estimate
2 × $24 with included 80 GiB disk and 4000 GB transfer → create with 429 and
a lost answer → boot → generated host key pinned → enrolled held/pending →
host key replaced → bootstrap revoked → cancel → every Linode and firewall
deleted → sold-out provision fails permanently, nothing left → no token,
root password or private key in events, jobs or resources).

`go list -deps ./cmd/eridian`: adapter included, `linodemock` not (CS8).

## Only a real account can prove (unverified)

- exact texts of the account-limit and sold-out 400 reasons (keywords);
- the 400 text when `interface_generation` is not allowed for the account;
- whether `GET /linode/instances/{id}/firewalls` lists firewalls of Linodes
  on Linode Interfaces (the adapter checks only legacy servers);
- IPv6 on a Linode Interfaces public interface without explicit ranges
  (SLAAC assumed; the firewall covers IPv6 either way);
- list-after-create consistency (idempotency step 4);
- whether Linode labels are unique per account (adapter does not rely on it);
- Akamai Identity and Access (RBAC) roles beyond scopes and grants
  (`create_linode`, `create_firewall`): reported unverified by Validate;
- that `passwd -l root` runs before anything can use the password on every
  offered image (cloud-init runs user data late in boot; Lish/SSH password
  login is possible until then, and the password is random and unknown);
- the account's firewall count limit at 500+ servers (one per server).

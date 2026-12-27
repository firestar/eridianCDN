# Budget cloud providers: shared contract (v49)

Card B0 of the approved plan "Budget cloud providers" (user, 2026-12-24).
Target release **1.4.0**. Adds Hetzner Cloud, DigitalOcean, Vultr, Akamai
Linode and OVHcloud next to AWS, Azure and GCP. The new five provision
**Linux servers only**.

- Branch `r17-cloud`, worktree `wt/r17-cloud`.
- **Base commit:** `1edfe99068df8006f74ecd27bfc2f86c5b624fe0`
  ("Website: Eridian 1.3.0 downloads", tip of `feature/mcp`). It contains the
  1.3.0 release (`2bbb9f5` merge of DNS, `5e082d6` release notes) plus the
  website; the Go/web code is the code released as 1.3.0. No tag exists in
  the repository.
- Contract number **v49** (v48 is the DNS contract, `docs/dns-contract.md`).
- Everything is **additive**: every new JSON field is `omitempty` (or a
  pointer), no field changed meaning, 1.3.0 clients keep decoding, and a
  1.3.0 database needs **no migration** (new data is only written by new
  code; absent fields mean "as before").

Cards B1-B7 build on this branch. B1-B6 can run in parallel: each owns a
disjoint set of files (section 10).

---

## 1. Decisions

| # | Decision |
|---|---|
| D1 | One provider **registry** in `api/v1/cloud_providers.go`; every provider is one `CloudProviderSpec` (label, region word, kind, secret type, capabilities, `Built`). No code outside adapters switches over provider IDs any more. |
| D2 | Each budget provider has its spec in its **own file** `api/v1/cloud_provider_<id>.go` with a `<id>Built` constant (`false` in B0). Its adapter card flips only that constant and adds `internal/roles/controller/cloud_<id>.go`. |
| D3 | An unbuilt provider is **never offered**: no stored-credential kind, no MCP enum value, no adapter wired, absent from `GET /api/v1/cloud-providers` items. |
| D4 | Token providers (Hetzner, DigitalOcean, Vultr, Linode) store **one API token** (`CloudTokenSecret{api_token}`); OVHcloud stores an **OpenStack user** (`CloudOVHSecret{user_name,password,project_id,auth_url}`), `auth_url` restricted to OVHcloud Keystone hosts. |
| D5 | **Plan-sized disks**: a size may include its boot disk (`included_disk_gib`); `disk_gib` then follows the size and the estimate adds no disk cost. |
| D6 | **Included traffic** per size is optional (`included_traffic_bytes`); absent = unknown, never "zero included". |
| D7 | **Currency**: catalogs/estimates carry the provider's native currency and amounts next to USD. All `*_usd_micros` stay USD and keep driving the high-cost threshold, limits and cost confirmation. The USD rate per currency is a runtime setting (`currency_rates` in the cloud settings; console + MCP). No outside rate service. No rate: native price shown, creation refused naming the setting. A changed rate after review invalidates the confirmation (`confirm_currency_rate`). |
| D8 | **SSH host keys**: providers without a readable console use mode `generated`: the controller makes the server's first ed25519 host key, puts it in the first-boot data, pins it **before** connecting, and when revoking the bootstrap has the server make a new key, verifies it over the pinned connection plus a fresh probe, and re-pins it. AWS/GCP console path unchanged. |
| D9 | **Azure stays `first_use`** in 1.4.0 (section 7.4). |
| D10 | Shared HTTP client `internal/cloud/restapi` for every token API (and OVH's OpenStack APIs after Keystone). |
| D11 | **OVHcloud** uses the console path (Nova `os-getConsoleOutput`), like AWS/GCP; B5 may switch its spec to `generated` only if the console log proves unreadable. |

---

## 2. Registry (`api/v1/cloud_providers.go`)

```go
type CloudProviderSpec struct {
    ID              CloudProvider
    Label           string            // "Hetzner Cloud"
    Region, Regions string            // "location", "locations"
    CredentialKind  string            // "cloud.<id>", "" for none
    NewSecret       func() CloudSecret
    Caps            CloudProviderCaps
    Built           bool              // adapter finished: offered
    Test            bool              // fake only
    LegacyRegionKey, LegacySizeKey string // 1.1.1 allow-lists (aws/azure/gcp)
    FixedAddressHint string           // nameserver servers (card D5)
}
type CloudProviderCaps struct {
    Windows           bool              `json:"windows"`
    HostKey           string            `json:"host_key"`       // console_output | generated | first_use
    IncludedDisk      bool              `json:"included_disk,omitempty"`
    IncludedTraffic   bool              `json:"included_traffic,omitempty"`
    Currency          string            `json:"currency"`       // usual billing currency
    FirewallKind      CloudFirewallKind `json:"firewall_kind,omitempty"`
    FirewallLifetime  string            `json:"firewall_lifetime,omitempty"`
    CredentialOptions bool              `json:"credential_options,omitempty"` // Azure
}
```

Functions: `CloudProviderSpecs()` (display order), `CloudProviderSpecOf(p)`,
`OfferedCloudProviders(tests bool)`, `CloudProviderLabel(p)`,
`CloudRegionWords(p)`, `CloudCredentialKind(p)` (now registry-backed; ""
while unbuilt), `CloudProviderOfKind(kind)`, `NewCloudSecret(p)`,
`OverrideCloudProviderBuilt(p, built) restore` (tests/fixtures only; it
mutates a package-level map, do not use from parallel tests).

| ID | Label | Region word | Kind | Host key | Disk incl. | Currency | Firewall object | Built (B0) |
|---|---|---|---|---|---|---|---|---|
| `aws` | Amazon Web Services | region | cloud.aws | console_output | no | USD | security_group (kept) | yes |
| `azure` | Microsoft Azure | location | cloud.azure | first_use | no | USD | nsg (deleted with server) | yes |
| `gcp` | Google Cloud | zone | cloud.gcp | console_output | no | USD | firewall_rule (kept) | yes |
| `hetzner` | Hetzner Cloud | location | cloud.hetzner | generated | yes | EUR | cloud_firewall (kept) | **no** |
| `digitalocean` | DigitalOcean | region | cloud.digitalocean | generated | yes | USD | cloud_firewall (kept) | **no** |
| `vultr` | Vultr | region | cloud.vultr | generated | yes | USD | cloud_firewall (kept) | **no** |
| `linode` | Akamai Linode | region | cloud.linode | generated | yes | USD | cloud_firewall (kept) | **no** |
| `ovh` | OVHcloud | region | cloud.ovh | console_output | yes | EUR | security_group (kept) | **no** |
| `fake` | Fake cloud (tests) | region | – | console_output | no | USD | security_group | yes (test) |

`CloudFirewallKind` gains `cloud_firewall` (`CloudFirewallObject`): a
provider firewall object attached to servers.

`GET /api/v1/cloud-providers` items gain `label`, `region_word` and
`capabilities` (absent from 1.3.0 controllers).

**Wiring.** `internal/roles/controller/cloud_adapters.go`:
`registerCloudAdapter(id, factory)` (init time) and
`budgetCloudAdapters(log)` (adapters whose spec is Built, in registry
order) are appended after AWS/Azure/GCP in `controller.go`. A Built spec
without a registered factory fails `TestBudgetCloudAdaptersBehindBuiltFlag`.

Replaced switches: `api/v1.CloudCredentialKind`, `internal/cloud`
`registerKinds`/`renderSecret`/`errRegionsMoved`/`providerOfKind`
(credentials.go), `secretData` (fileimport.go), `legacyKeys`
(legacyallow.go), `fixedHint` (nameserver.go), `fake/firewall.go` (now by
firewall kind), `mcpdelivery.cloudProviders` and the Azure-only options
checks (`hasCredentialOptions`, capability `credential_options`).

---

## 3. Credentials

Stored-credential kinds `cloud.hetzner`, `cloud.digitalocean`,
`cloud.vultr`, `cloud.linode`, `cloud.ovh` are registered with
`internal/secrets` **only when Built** (the three existing kinds keep their
order). Data is decoded strictly (unknown fields refused, field `data`),
validated, and stored as the data object (adapter file format = data).

### 3.1 Token providers (`CloudTokenSecret`)

`{"api_token": "<token>"}`, trimmed, 1-512 characters without spaces, plus
the documented shape (error names the field `data.api_token`, never the
value):

| Provider | Shape | Where it is made |
|---|---|---|
| Hetzner | 64 letters/digits | Cloud Console > project > Security > API tokens (Read & Write) |
| DigitalOcean | `dop_v1_` + 64 hex (legacy: 64 hex) | Control panel > API > Tokens (custom scopes) |
| Vultr | 36 uppercase letters/digits | Account > API (enable API; **Access Control** IP list must include the controller's egress) |
| Linode | 64 hex | Cloud Manager > API Tokens (personal access token) |

### 3.2 OVHcloud (`CloudOVHSecret`)

`{"user_name":"user-…","password":"…","project_id":"<32 hex>","auth_url":"…"}`

- `user_name` `^user-[A-Za-z0-9]{6,64}$`; `password` 8-256 characters, one
  line; `project_id` 32 hex (OpenStack tenant ID).
- `auth_url` optional; default `https://auth.cloud.ovh.net/v3` (stored as
  empty). The **only** accepted values are `OVHAuthURLs`:
  `https://auth.cloud.ovh.net/v3` and `https://auth.cloud.ovh.us/v3`
  (exact match after trimming one trailing `/`). Anything else (http, other
  hosts, look-alike hosts, user info, queries) is refused (`data.auth_url`)
  so the password cannot be sent elsewhere. B5 must also refuse Keystone
  service-catalog endpoints outside `*.ovh.net` / `*.ovh.us` / `*.ovh.ca`
  (decided in B5 against the real catalog shape; mocks only).

### 3.3 Redaction

Event data already redacts `api_token` (`token`) and `password`; `user_name`
and `project_id` stay (`TestBudgetRenderSecret`). Errors never contain
values (unit tests). `restapi` removes the token and any `Options.Secrets`
from every error.

Legacy allow-lists do not exist for the new providers; `withoutLegacyLists`
leaves their data alone.

---

## 4. Plan-sized disks and included traffic

`CloudSize` (catalog v1 and v2) gains:

```json
"included_disk_gib": 40,               // 0/absent: disk priced by CloudDisk
"included_traffic_bytes": 21990232555520 // absent: unknown
```

Engine (`internal/cloud/provision.go estimate`, `catalog2.go selection`):

- size with `included_disk_gib > 0`: the request's `disk_gib` is ignored
  (still validated 1-65536), the disk min/max and price checks are skipped,
  `disk_usd_micros = 0`; the estimate sets `disk_gib` and
  `disk_included: true`; the provision records `disk_gib` = included size
  and `CreateRequest.DiskGiB` carries it to the adapter.
- a region catalog is not marked "no disk list price" when every size
  includes its disk (`needsDiskPrice`).
- estimate `included_traffic_bytes` per server (copied from the size), and
  its note says "excluding traffic beyond what the size includes".

Adapters convert provider units to bytes (TB/GB/GiB as documented by the
provider; say in the adapter which). Pooled traffic (DigitalOcean, Linode
pool across an account) is still reported per size. Unlimited traffic
(OVHcloud in most regions) is left absent in 1.4.0 and described in the
size name; a later contract may add a flag.

---

## 5. Currency

### 5.1 Adapter side (`internal/cloud/regional.go`)

`RegionOffer.Currency` is the provider's billing currency (default USD).
When it is not USD:

- `PricesIncluded` offers put the price in `CloudSize.MonthlyNativeMicros`
  and disk prices in `CloudDisk.MonthlyNativeMicrosPerGiB` /
  `CloudDiskTier.MonthlyNativeMicros` (USD fields are ignored);
- `RegionPrices` values (`Sizes`, `DiskPerGiB`, `DiskTiers`) are in the
  offer's currency.

Adapters never convert currencies and never fetch rates.

### 5.2 Engine (`catalog2.go applyCurrency`, read per request)

- `currency` of `CloudRegionCatalog`, `CloudCatalog` and `CloudEstimate` is
  always **USD** (the unit of `*_usd_micros`);
- new: `native_currency`, `currency_rate` (the decimal string used),
  `currency_rate_missing`;
- sizes: `native_currency`, `monthly_native_micros`, and
  `monthly_usd_micros = round(native × rate)` (half away from zero,
  `apiv1.ConvertToUSDMicros`, big-int, overflow refused);
- no rate: USD amounts 0, size `price_state: unavailable` with
  `currency_rate_missing: true` (1.3.0 clients just see an unavailable
  price, never a free one).

Estimate fields: `native_currency`, `compute_native_micros`,
`disk_native_micros`, `per_server_native_micros`, `monthly_native_micros`,
`currency_rate`, `currency_rate_missing`. With the rate missing the
estimate still answers (native amounts, USD 0, `high_cost: false`) and
carries warning `currency_rate_missing` (field `currency_rates`).

### 5.3 Setting

`CloudSettings.currency_rates` (`eridian.cloud_settings/v1`, additive):
`{"EUR": "1.08"}` = USD per 1 unit; keys ISO-4217-shaped, not USD, at most
32; values decimal with at most 6 fractional digits, `>0` and `≤1,000,000`
(`ParseCurrencyRate`). **PUT without `currency_rates` keeps the stored
rates** (1.3.0 consoles and MCP clients), `{}` clears them. The change is
audited (summary "USD rates EUR 1.08", event data `currency_rates`).

- Console: Accounts > Cloud accounts > Cloud settings > "USD rates of
  billing currencies" (currency `<select>`, rate input, review dialog).
- MCP: `eridian_cloud_settings` `currency_rates` (merged; `""` removes a
  currency), preview/summary show the change.

### 5.4 Creation

`CloudProvisionRequest.confirm_currency_rate` (new) repeats the estimate's
`currency_rate`. `CreateProvision`:

1. rate missing → `failed_precondition`, reason `currency_rate_missing`,
   field `currency_rates`, details `currency`, `setting`; the message names
   the setting (also when `confirm_monthly_usd_micros` is omitted);
2. native currency and `confirm_currency_rate != currency_rate` →
   `failed_precondition`, reason `currency_rate_changed`, field
   `confirm_currency_rate` (even when the USD amount happens to match);
3. then the existing `cost_changed` and `high_cost_unconfirmed` checks in
   USD.

`confirm_currency_rate` is excluded from the idempotency hash (like the
other confirmations). The console and MCP pass it automatically.

---

## 6. Shared REST client (`internal/cloud/restapi`)

`restapi.New(Options{Provider, BaseURL, Token | Auth, Secrets, HTTPClient,
Timeout, Retries, Backoff, MaxBody, UserAgent, ErrorMessage, Sleep})`.

- https base URL only (plain http only on loopback, for mocks); paths must
  be absolute, without `//`, query or fragment; the host never changes.
- **No redirects**: `CheckRedirect` returns the 3xx as an error ("not
  followed so the credential stays with <host>").
- Timeout per request (30 s), body limit (32 MiB; 64 KiB for errors).
- Retries (4, backoff 0.5 s doubling to 30 s): network errors, 408, 423,
  429, 5xx except 501; **only for idempotent methods**, except 429 which is
  retried for any method; `Retry-After` (seconds or HTTP date, capped at
  2 min) wins over the backoff.
- `*restapi.Error{Status, Message, RetryAfter}` → `Code()`: 400/422
  invalid_argument, 401 failed_precondition (credential rejected), 403
  permission_denied, 404 not_found, 409 conflict, 429
  resource_exhausted, 408/5xx unavailable; `API()` returns an
  `*apiv1.Error` wrapped with `cloud.Permanent` unless retryable.
- Error bodies of every provider are understood by `Message`
  (Hetzner `{"error":{"code","message"}}`, DigitalOcean `{"message"}`,
  Vultr `{"error":"…"}`, Linode `{"errors":[{"field","reason"}]}`,
  OpenStack `{"<kind>":{"message"}}`).
- Paging: `Pages(ctx, max, fetch(page))` and `Cursor(ctx, max,
  fetch(cursor))` (default 1000 pages; repeated cursor = error).

Adapters use it for every call; they must not build their own clients or
log request/response bodies (user data carries the bootstrap key and the
generated host key).

---

## 7. SSH host key pinning

### 7.1 Modes

`hostKeyMode(provider)`: an adapter may override with `HostKeyModer`
(`HostKeyMode() string`); else the registry's `generated`; else
`console_output` if it implements `HostKeyReader`; else `first_use`.
Only `generated` changes behaviour; AWS/GCP (console) and Azure (first
use) run exactly as in 1.3.0 (`TestConsolePathUnchangedForAWSStyle`,
existing AWS/Azure/GCP engine tests unchanged).

### 7.2 Generated mode

1. `bootSecret` gains `host_key` (OpenSSH ed25519 private key PEM) and
   `host_key_fp`; it lives only in the 0600 bootstrap vault, like the
   bootstrap SSH key.
2. `Bootstrap.SSHHostKey` carries it to the adapter; `LinuxUserData` adds
   a block (before the bootstrap user is created) that removes every other
   host key, writes `/etc/ssh/ssh_host_ed25519_key` (+ `.pub`), drops
   `HostKey` lines from `sshd_config`, adds
   `sshd_config.d/00-eridian-hostkey.conf` (or `HostKey` in `sshd_config`
   without an Include) and restarts sshd. The key is validated
   (`BEGIN/END OPENSSH PRIVATE KEY`, no heredoc terminator, no shell
   metacharacters).
3. `connect`: the pin is known before the first connection. A different
   key (the image's own before the script ran, or a man in the middle) is
   waited out without sending any credential and becomes a permanent
   `HostKeyMismatch` at `cloud.reach_timeout`.
   `host_key_source: generated`.
4. `revokeBootstrap` (after enroll/setup/approve, before removing the
   bootstrap user): `Installer` implementing `HostKeyRotator`
   (`RotateHostKey(ctx, target)`) runs over the connection pinned to the
   generated key: `ssh-keygen -t ed25519` → replace → reload sshd → print
   the new fingerprint. The engine probes again and pins the new key only
   if the server presents exactly the reported one; `host_key_rotation:
   replaced`, event `cloud_provision.host_key_replaced` (public
   fingerprints only). Otherwise `host_key_rotation: failed`, event
   `cloud_provision.host_key_replace_failed`, the old pin stays and the
   bootstrap revoke is not sent to an unverified key (`revoke_failed`).
5. The private key is never logged, tagged, stored in the database, job
   payloads or events, nor returned (`assertNoSecrets` covers "PRIVATE
   KEY"). Adapters must not log or echo user data, and should not expose
   it through tags/labels.

Implemented by `internal/enroll/remote.CloudInstaller.RotateHostKey` and
the test simulator `cloudtest.VMs.RotateHostKey` (`RotateLies`,
`RotateFails`, `PresentKey` for MITM).

Host firewall (B8 fix, B9): after a Linux install the installer opens the
control port, the role ports and UDP/TCP 53 in an active ufw and/or
firewalld (never closed there; the provider firewall follows the
nameserver switch) and `InstallResult.HostFirewall` is stored as
`CloudServer.host_firewall` (additive, omitempty): `none`, `ufw`,
`firewalld`, `ufw firewalld`, or `windows` (MSI rules). Absent = installed
before 1.4.0; with the switch on, `NameserverProblems` adds a problem
starting `host firewall: ` with the commands to run, which
`dnsports.Checker.Problems` drops while the port check gets UDP and TCP
answers at every address.

Host firewall `eridian-nftables` (1.4.1, B11 and its DNS page gap): the
server's only filter is Eridian's nftables table; `DNSNameserver` gains
`host_firewall` (additive, omitempty, copied from `CloudServer` by
`dnsports.HostFirewalls`). For such a server a failed port check ends with
`dnsports.HostFirewallSteps` (no cloud rule; `nameserver.listen` when
systemd-resolved holds 127.0.0.53:53) instead of `ManualSteps`; the
console (`portAdvice` in web/src/dns/model.ts) and MCP
`eridian_dns_nameserver_change` enable warning use the same wording.

### 7.3 Per provider

| Provider | Console text via API? | Mode | Note for the adapter card |
|---|---|---|---|
| Hetzner | no (VNC console only) | generated | user data is not returned by the API; still rotated |
| DigitalOcean | no | generated | — |
| Vultr | no | generated | `GET /instances/{id}/user-data` returns the user data to any API key holder: rotation matters; B3 evaluates clearing user data after revoke (`BootstrapClearer`) |
| Linode | no (Lish only) | generated | user data via Metadata service; only in regions with the `Metadata` capability (B4 marks others unavailable) |
| OVHcloud | yes: Nova `os-getConsoleOutput` | console_output | implement `HostKeyReader`; fall back to generated only with evidence |

### 7.4 Azure decision: stays `first_use`

Azure is not changed in 1.4.0:

- the requirement is "do not change the AWS/GCP console path" and "existing
  AWS/Azure/GCP tests unchanged"; Azure's engine test asserts
  `first_use`;
- Azure can read the serial log through boot diagnostics
  (`retrieveBootDiagnosticsData`), which needs an extra permission and a
  storage setting; the better upgrade is a console path
  (`HostKeyReader`), not an injected key, because Azure keeps
  `customData` in the VM's OVF environment on disk and in deployment
  history;
- Windows on Azure is already pinned (`generated` WinRM certificate).

Follow-up (not in 1.4.0 scope): Azure `HostKeyReader` over boot
diagnostics with the permission marked optional.

---

## 8. Fake provider

`internal/cloud/fake/budget.go`:

- `fake.NewBudget(secret, apiv1.CloudHetzner)`: a v2 fake registered as a
  budget provider (regions `fsn1`, `nbg1`), `BudgetOffer` with EUR prices
  included, sizes `cx22` (40 GiB disk, 20 TiB), `cax21` (arm64, 80 GiB,
  20 TiB), `cx-unknown` (20 GiB, traffic unknown), Linux images and one
  Windows image (refused: Linux only), network `public`;
- `SetNativePrice(region, size, micros)`;
- `Provider.HostKeyModeValue` / `HostKeyMode()` to force a mode;
- generated host key: the fake renders `LinuxUserData` with the key;
  `cloudtest.VMs.Boot` installs it (`VM.GeneratedHostKey`) and
  `RotateHostKey` replaces it.

---

## 9. Validation

Engine tests `internal/cloud/budget_test.go`:
`TestBudgetEstimateIncludedDiskTrafficEUR`,
`TestBudgetCurrencyRateMissingAndChanged`, `TestBudgetRefusesWindows`,
`TestBudgetGeneratedHostKeyPinnedAndReplaced`,
`TestBudgetGeneratedHostKeyMITM`, `TestBudgetHostKeyReplacementVerified`,
`TestConsolePathUnchangedForAWSStyle`, `TestBudgetKindsFollowBuiltFlag`;
`credentials_budget_internal_test.go` (secrets, import, redaction, user
data); `api/v1/cloud_providers_test.go` (registry, tokens, OVH auth URL,
rates); `internal/cloud/restapi/restapi_test.go`;
`internal/roles/controller/cloud_adapters_test.go`;
`web/src/cloud/currencyRates.test.ts`.

---

## 10. File ownership

Shared files changed by B0 (above) are **frozen** for B1-B5: if an adapter
needs a contract change, it asks B0's owner / files a card; it does not edit
them.

| Card | Owns (creates/edits only these) |
|---|---|
| **B1 Hetzner** | `internal/cloud/hetzner/**` (adapter, `hetznermock/`, tests), `api/v1/cloud_provider_hetzner.go` (Built flag, caps if evidence demands), `internal/roles/controller/cloud_hetzner.go`, `web/src/cloud/guides/hetzner.ts`, `docs/evidence/b1-hetzner/**` |
| **B2 DigitalOcean** | `internal/cloud/digitalocean/**`, `api/v1/cloud_provider_digitalocean.go`, `internal/roles/controller/cloud_digitalocean.go`, `web/src/cloud/guides/digitalocean.ts`, `docs/evidence/b2-digitalocean/**` |
| **B3 Vultr** | `internal/cloud/vultr/**`, `api/v1/cloud_provider_vultr.go`, `internal/roles/controller/cloud_vultr.go`, `web/src/cloud/guides/vultr.ts`, `docs/evidence/b3-vultr/**` |
| **B4 Linode** | `internal/cloud/linode/**`, `api/v1/cloud_provider_linode.go`, `internal/roles/controller/cloud_linode.go`, `web/src/cloud/guides/linode.ts`, `docs/evidence/b4-linode/**` |
| **B5 OVHcloud** | `internal/cloud/ovh/**` (Keystone, Nova, Neutron, Glance, public price catalog), `api/v1/cloud_provider_ovh.go`, `internal/roles/controller/cloud_ovh.go`, `web/src/cloud/guides/ovh.ts`, `docs/evidence/b5-ovh/**` |
| **B6 Console** | `web/src/cloud/**` except the guide files above: `credentials.ts` (secret forms for token/OVH kinds, `SECRET_PROVIDERS` from `/cloud-providers`), `guides/index.ts`, `guides/types.ts`, `guides/permissions.json` + `internal/cloud/guides_test.go` (regenerated from the adapters' exported permission/scope lists), `AddCloudAccount.tsx`, `CloudAccounts.tsx`, `ProvisioningPage.tsx` (native price, included disk/traffic, rate missing banner linking the setting), `model.ts` (region word from `region_word`), `nav.ts` keywords, rebuilt `internal/console/dist`. Desktop + mobile browser evidence `docs/evidence/b6-console/**`. |
| **B7 Integration** (after B1-B6) | `tools/cloudfixture/**` (budget fakes and `-mock-apis` wiring of the five mocks), `internal/mcpguide/topics/**`, `docs/mcp-*.md`, `docs/architecture.md`, `internal/mcpdelivery/**` descriptions, flow tests (`tools/flowtest*`), release notes `docs/release/notes-1.4.0.md`, site downloads. |

Each adapter package:

- implements `cloud.Provider` + `cloud.RegionalProvider` (prices in the
  offer's currency, `PricesIncluded` when the catalog carries them),
  `cloud.FirewallPlanner` (kind `cloud_firewall` / `security_group`),
  `cloud.NameserverFirewall` (card D5) and, OVH only, `cloud.HostKeyReader`;
- uses `restapi` for every HTTP call, `cloud.CredentialError` for unusable
  credential data, `cloud.Permanent` via `restapi.Error.API()`;
- renders first-boot data with `cloud.LinuxUserData(req.Bootstrap)`
  (never Windows; refuse Windows images with `unsupported`);
- marks sizes with `IncludedDiskGiB`/`IncludedTrafficBytes`;
- exports `RequiredScopes()`/`RequiredPermissions()` for B6's guide;
- has a mock package `<id>mock` that does **not** import the adapter and is
  never reachable from `./cmd/eridian` (CS8 rule), and a
  `TestMockMatchesAdapter`;
- runs no real account, spends nothing, publishes nothing.

---

## 11. Provider facts (for B1-B5; verify against the docs, mocks only)

Facts as documented by the providers at the time of writing (2026-12);
adapter cards confirm each against the linked documentation and record
the result in their evidence folder.

### Hetzner Cloud

- API `https://api.hetzner.cloud/v1`, `Authorization: Bearer <token>`;
  tokens are per project. Docs: https://docs.hetzner.cloud/
- Locations (`fsn1`, `nbg1`, `hel1`, `ash`, `hil`, `sin`); server types
  carry `cores`, `memory`, `disk` (GB, local), `architecture`
  (`x86`/`arm`), `deprecation`, and `prices[]` per location with
  `price_monthly.net`/`.gross` as decimal strings in **EUR**, and
  `included_traffic` (bytes) per location.
- Paging `page`/`per_page` (max 50), `meta.pagination.next_page`. Rate
  limit per project (3600 requests/hour) with `RateLimit-Limit`,
  `RateLimit-Remaining`, `RateLimit-Reset`; 429 on excess.
- `POST /servers` with `user_data` (cloud-init, 32 KiB), `firewalls`,
  `labels` (tagging: `eridian-provision` …), `public_net`; Firewalls API;
  Primary IPs for fixed addresses. No serial console text over the API.
- Idempotency: no client token; find by label `eridian-token=<token>`
  before creating (Find/Create contract).

### DigitalOcean

- API `https://api.digitalocean.com/v2`, Bearer token (custom scopes
  possible). Docs: https://docs.digitalocean.com/reference/api/digitalocean/
- `GET /v2/sizes`: `slug`, `vcpus`, `memory` (MB), `disk` (GB), `transfer`
  (TB), `price_monthly` (**USD**), `regions`; `GET /v2/regions`.
- Paging `page`/`per_page` (max 200), `links.pages.next`; rate limits
  5,000/hour and 250/minute, `ratelimit-*` headers, 429.
- Droplet create with `user_data` (64 KiB), `tags`, `vpc_uuid`; Cloud
  Firewalls by tag; Reserved IPs. No console text API.

### Vultr

- API `https://api.vultr.com/v2`, Bearer API key; the key has an
  **access control list of source IPs** (guide must say to add the
  controller's egress). Docs: https://www.vultr.com/api/
- `GET /v2/plans`: `vcpu_count`, `ram` (MB), `disk` (GB), `bandwidth`
  (GB), `monthly_cost` (**USD**), `locations`; `GET /v2/regions`.
- Cursor paging `per_page` + `cursor`, `meta.links.next`; rate limit about
  30 requests/second, 429.
- `POST /v2/instances` with base64 `user_data`, `tags`, `firewall_group_id`;
  Firewall groups; Reserved IPs. User data is readable back through the
  API (section 7.3).

### Akamai Linode

- API `https://api.linode.com/v4`, Bearer personal access token (scoped).
  Docs: https://techdocs.akamai.com/linode-api/reference/api
- `GET /v4/linode/types`: `vcpus`, `memory` (MB), `disk` (MB), `transfer`
  (GB, monthly pool contribution), `price.monthly` (**USD**) and
  `region_prices[]` overrides; `GET /v4/regions` with `capabilities`
  (`Metadata` needed for user data).
- Paging `page`/`page_size` (max 500), `pages`; 429 with `Retry-After`.
- `POST /v4/linode/instances` needs `root_pass` (generate, never store or
  return; the bootstrap user is used), `metadata.user_data` (base64),
  `tags`, `firewall_id`; Cloud Firewalls. Lish only, no console text API.

### OVHcloud Public Cloud

- OpenStack: Keystone v3 `https://auth.cloud.ovh.net/v3` (OVHcloud US:
  `https://auth.cloud.ovh.us/v3`), password auth scoped to the project;
  service catalog gives per-region Nova, Neutron, Glance endpoints. Docs:
  https://help.ovhcloud.com/csm/en-public-cloud-compute-getting-started and
  https://docs.openstack.org/api-ref/
- Regions are OpenStack regions (for example `GRA11`, `SBG5`, `BHS5`,
  `DE1`, `UK1`, `WAW1`); flavors carry `vcpus`, `ram` (MB), `disk` (GB).
- Prices are **not** in OpenStack: the public order catalog
  `https://eu.api.ovh.com/v1/order/catalog/public/cloud?ovhSubsidiary=<FR|…>`
  (no authentication) lists hourly/monthly prices per flavor in the
  subsidiary's currency (EUR for FR/DE/…, USD for US, CAD, GBP …);
  B5 decides how the subsidiary is chosen (an optional non-secret field
  later, additive) and reports `RegionOffer.Currency` accordingly.
- Traffic: public outbound traffic is not metered in most regions (leave
  `included_traffic_bytes` absent, section 4).
- Console: Nova `os-getConsoleOutput` returns the boot log → console path.
- Firewalls: Neutron security groups (kind `security_group`).
- Idempotency: server metadata `eridian-token`, look up before create.

---

## 12. Changed paths (B0)

```
api/v1/cloud.go                      api/v1/cloud_catalog.go
api/v1/cloud_firewall.go             api/v1/cloud_providers.go (+_test)
api/v1/cloud_provider_{hetzner,digitalocean,vultr,linode,ovh}.go
internal/cloud/{bootcreds,bootstrap,catalog2,credentials,currency,fileimport,
  install,legacyallow,nameserver,provider,provision,run,service,settings}.go
internal/cloud/{budget_test,credentials_budget_internal_test}.go
internal/cloud/cloudtest/cloudtest.go
internal/cloud/fake/{budget,fake,firewall}.go
internal/cloud/restapi/restapi.go (+_test)
internal/enroll/remote/cloud.go
internal/mcpdelivery/{cloud,cloud_catalog,cloud_options}.go
internal/roles/controller/{controller,cloud_adapters(+_test)}.go
internal/roles/controller/cloud_{hetzner,digitalocean,vultr,linode,ovh}.go
web/src/cloud/{api,catalogModel,CloudSettings,ProvisioningPage,firewall}.ts(x)
web/src/cloud/currencyRates.test.ts
internal/console/dist/** (rebuilt)
docs/budget-clouds-contract.md
```

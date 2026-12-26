# B2 DigitalOcean adapter: evidence (contract v49)

Branch `r17-digitalocean` (from `r17-cloud` f8045e8), worktree `wt/r17-digitalocean`.
No real account was used: every test runs against `internal/cloud/digitalocean/digitaloceanmock`
on 127.0.0.1. No credential, no spend, nothing published.

## Delivered

| Path | What |
|---|---|
| `internal/cloud/digitalocean/digitalocean.go` | Provider, options, token parsing, error mapping, Validate, scope lists |
| `internal/cloud/digitalocean/catalog.go` | Regions, RegionCatalog (prices included, USD), RegionPrices, ResolveImage, v1 Catalog |
| `internal/cloud/digitalocean/droplets.go` | Create (idempotent by token), Find, Get, Delete, no-password SSH key |
| `internal/cloud/digitalocean/firewall.go` | Tag-bound cloud firewalls, FirewallPlan, NameserverFirewall |
| `internal/cloud/digitalocean/digitaloceanmock/` | API mock (scope-checked endpoints, failure injection, fixtures) |
| `internal/cloud/digitalocean/*_test.go` | unit, mock, guide and engine tests |
| `internal/roles/controller/cloud_digitalocean.go` | `registerCloudAdapter` |
| `api/v1/cloud_provider_digitalocean.go` | `digitaloceanBuilt = true` |
| `web/src/cloud/guides/digitalocean.ts` | setup guide (`digitalocean` export; B6 adds it to `index.ts`) |

Not changed (contract section 10 ownership): `tools/cloudfixture/**` (B7 wires `-mock-apis`),
`web/src/cloud/guides/{index.ts,permissions.json}` and `internal/cloud/guides_test.go` (B6).
Not changed (contract section 10 ownership): `tools/cloudfixture/**` (B7 wires `-mock-apis`),
`web/src/cloud/guides/{index.ts,permissions.json}` and `internal/cloud/guides_test.go` (B6).

B0 test files touched because flipping a Built flag breaks their "nothing built" assertions
(identical override block at the top of each test, so other adapter cards can copy it verbatim):
`api/v1/cloud_providers_test.go` (TestCloudProviderRegistry), `internal/cloud/budget_test.go`
(TestBudgetKindsFollowBuiltFlag), `internal/roles/controller/cloud_adapters_test.go`
(TestBudgetCloudAdaptersBehindBuiltFlag: the "built but no factory" check now runs on the real state
first). New: `internal/roles/controller/cloud_digitalocean_test.go` (TestDigitalOceanWired).

For B7 (`-mock-apis`): serve `digitaloceanmock.New()` on a loopback listener, adapter
`digitalocean.New(digitalocean.Options{BaseURL: url + "/v2", HTTPClient: hc})`, boot with
`m.OnCreate = func(d digitaloceanmock.Droplet){ boot(d.IPv4, "linux", d.UserData, nil) }`, action names
from `digitaloceanmock.Route`, credential file `{"api_token": digitaloceanmock.Token}`; redact the
`user_data` body field in requests.jsonl.

| Fact | Source | Result |
|---|---|---|
| Scopes list | docs.digitalocean.com/reference/api/scopes | granular scopes as listed in the card exist |
| `POST /v2/droplets` needs `droplet:create`; `image` needs `image:read`, `ssh_keys` `ssh_key:read`, `tags` `tag:create`, `vpc_uuid` `vpc:read` | OpenAPI `droplets_create.yml`, `droplet_create.yml` | confirmed |
| user data limit | `droplet_create.yml`: "may not exceed 64 KiB" | adapter refuses > 64 KiB |
| tags "applied to the Droplet after it is created" | `droplet_create.yml` | see firewall window below |
| `GET /v2/droplets?tag_name=` and `?name=`, `droplet:read` | `droplets_list.yml` | used by Find/Create |
| firewall create `firewall:create`, at least one rule | `firewalls_create.yml` | confirmed |
| firewall `tags` "Requires tag:read", tags must exist | `firewall.yml` (existing_tags_array) | tags created first; `tag:read` in the list |
| rule ports: one port, a range or `"0"` for all; protocols tcp/udp/icmp | `firewall_rule.yml` | outbound rules use `"0"` |
| firewall status `waiting`/`succeeded`, `pending_changes` per Droplet | `firewall.yml` | application to Droplets is asynchronous |
| untag needs `tag:delete` and `droplet:update` | `tags_unassign_resources.yml` | `droplet:update` optional (nameserver only) |
| firewalls: 10 Droplets and 5 tags per firewall, 50 rules, all traffic blocked unless allowed | products/networking/firewalls/details/limits | one tag per firewall; outbound allow rules on eridian-control |
| at most 10 Droplets created at the same time | products/droplets/details/limits | engine creates one per call |
| "Droplets do not have a dedicated IP address"; reserved IPs are static | products/networking/reserved-ips | `AddressFixed` only with a reserved IP |
| root password mailed when no SSH key | not found in the current pages fetched | adapter always attaches `eridian-no-password-login` (public key only; private key discarded), so no password is set either way |

## Smallest scope set (exported `RequiredScopes`, listed in the guide)

`account:read regions:read sizes:read image:read vpc:read ssh_key:read ssh_key:create tag:read tag:create tag:delete firewall:read firewall:create firewall:update droplet:read droplet:create droplet:delete`

Optional (`OptionalScopes`, nameserver servers): `droplet:update` (tag eridian-dns on/off),
`reserved_ip:read` (fixed address answer). `actions:read` is not needed (Droplet status is polled).

## Validate

Read scopes are checked with harmless reads; `tag:create` by creating the free tag `eridian-node`.
The other write scopes are probed with requests DigitalOcean refuses without changing anything
(empty bodies, Droplet ID 0, the nil firewall UUID, a tag that never exists): 403 = missing; any
other refusal = **unverified** (DigitalOcean does not document that scopes are checked before the
body). `TestValidate` asserts the six write scopes come back unverified, never passed.

## Idempotency: what DigitalOcean guarantees

Nothing: no idempotency key, and names need not be unique. The adapter serializes Create per token
in the process, looks up by tag `eridian-token:<token>` and by name before creating, looks again after
a lost answer (network error/5xx), and after creating deletes all but the oldest Droplet with the
token tag. Tests: lost response, 429 retry, 8 concurrent calls (one Droplet), and a duplicate made by
a second adapter instance (removed, oldest kept).

## Firewall window (needs a real account)

Tags and firewalls exist before `POST /v2/droplets`, and the request carries the tags, so the
Droplet is never created outside its firewall's tag. DigitalOcean documents tags as applied "after
it is created" and firewalls update Droplets asynchronously (`pending_changes`). How long a new
Droplet is reachable before its firewall applies cannot be measured with mocks. Mitigations in place
regardless: no root password, bootstrap user accepts only the controller's key from its egress
addresses, no Eridian listener until install.

## Only a real account can prove

1. The firewall-application delay above (and that a tagged Droplet is filtered from first packet).
2. That write-scope probes answer 422/404 (not 403) when the scope is granted.
3. Exact error texts for droplet limit (`will exceed your droplet limit`) and sold-out sizes
   (`Size is not available in this region`) — the adapter matches on these substrings.
4. That `POST /v2/tags` answers success for an existing tag.
5. Whether `transfer` "TB" equals 1,000 GiB in billing (taken from DigitalOcean's 0.5 TB = 500 GiB plan).
6. That a public IPv4 survives power off (adapter reports `stopped or replaced` to be safe).
7. Root password e-mail behaviour without an SSH key (avoided, not tested).

## Test results

See the card's finish summary (go test ./internal/cloud/digitalocean/... and ./...).

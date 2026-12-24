# B1 Hetzner Cloud adapter: evidence

Branch `r17-hetzner` (from `r17-cloud`), worktree `wt/r17-hetzner`.
Contract v49 (`docs/budget-clouds-contract.md`). Mocks only: no real
account, no token, no spend.

## Spec facts checked (https://docs.hetzner.cloud/cloud.spec.json, 2026-12-24)

| Fact | Spec says | Adapter |
|---|---|---|
| Token scope | "A token is bound to a Project"; Console > project > Security > API tokens | guide: separate project for Eridian; Read & Write |
| Server name | `POST /servers` name "must be unique per Project and a valid hostname as per RFC 1123" | name derived from the idempotency token -> the project refuses a 2nd server per token (409 `uniqueness_error`) |
| Labels | key/value <= 63 chars `[a-zA-Z0-9._-]`, `hetzner.cloud/` reserved; `label_selector` `k==v` | `eridian-token` looked up before every create, then by name |
| Firewall at create | `firewalls`: "applied on the Server's public network interface at creation time"; server shows `public_net.firewalls[].status` `applied`/`pending` | `start_after_create: false`; power on only when every firewall is `applied` (label `eridian-held`); a held server without firewall is never started |
| Firewall default | "no `in` rule: all inbound traffic dropped"; `source_ips` IPv4/IPv6 CIDR, max 100; 50 rules/firewall | rules carry `0.0.0.0/0` + `::/0` where public; controller egress only for 22/7405 |
| Root password | "If you do not specify any `ssh_keys` we will generate a root password … and return it" | every server gets SSH key `eridian-no-root-login` (private key discarded) -> no root password |
| User data | "limited to 32KiB"; "stored in our systems" | refused above 32 KiB; generated host key is rotated after install (contract 7.3) |
| Prices | "displayed in the currency of the project owner's account"; `/pricing` `currency`; net + gross; per location | net, currency from `/pricing` (never assumed EUR); price per location |
| Primary IPs | "billed on an hourly basis"; auto-created when omitted; `auto_delete`: deleted with the assigned resource; unassign only while powered off | estimate adds primary IPv4+IPv6 monthly net of the location; Delete removes leftover auto_delete IPs, keeps auto_delete=false |
| Fixed address | primary IP stays assigned until unassigned (server off); `auto_delete` false survives server deletion | `AddressFixed` only for IPv4 primary IP with `auto_delete` false; otherwise lost on "replaced" |
| Limits | error `403 resource_limit_exceeded`; no limits endpoint in the spec | permanent `resource_exhausted`; Validate lists limits as **unverified** |
| Sold out | `412 resource_unavailable`; server type `locations[].available` false = temporarily unavailable | permanent `resource_exhausted` "sold out"; catalog lists the size disabled (`unavailable`) |
| Deprecated types | `locations[].deprecation.unavailable_after`; top-level `deprecation` deprecated | past date: not offered; future: detail "deprecated" |
| Rate limit | 3600 req/h per project, `429 rate_limit_exceeded`, `RateLimit-*` headers | retryable `resource_exhausted` (restapi retries 429, Retry-After) |
| Paging | `page`/`per_page` max 50, `meta.pagination.next_page` | `restapi.Pages`, per_page 50 |
| Errors | `{"error":{"code","message"}}`; codes table | mapped in `classify` (hetzner.go) |
| Console | no serial console text endpoint (VNC `request_console` only) | host key mode `generated` (registry) |

## Not provable without a real account (reported, not passed)

- Whether a firewall given at create can be `pending` while the server is
  off and how long `applied` takes (the adapter waits either way).
- Real units of `memory`/`disk` ("GB" in the spec; Hetzner sells GiB-sized
  plans): taken as the plan figure.
- Whether listing by label right after a 409 is immediately consistent
  (adapter: retryable error, the next attempt finds the server).
- Firewalls per server limit (4 used at most) and the exact 403 body of a
  read-only token on `POST /ssh_keys` (spec: `403 forbidden`).
- Server/core/primary-IP limits of a given project.

## Tests (all against `hetznermock`)

`go test ./internal/cloud/hetzner/...` (also `-race`): TestMockMatchesAdapter,
TestCredentialShape, TestValidate, TestCatalog, TestDecimalMicros,
TestCreateHeldUntilFirewallsApplied, TestHeldServerWithoutFirewallStaysOff,
TestCreateIdempotent (lost response, retry, 8 concurrent calls -> 1 server,
foreign name), TestCreateErrors (limit, sold out, read-only, 429, maintenance,
invalid), TestDelete, TestControlFirewallFollowsEgress, TestFirewallPlan,
TestNameserverFirewall, TestNoTokenInLogsOrErrors, TestProvisionThroughEngine
(connect -> estimate EUR/USD -> create with 429 + lost response + late
firewalls -> enrolled, generated host key pinned and replaced, bootstrap
revoked -> cancel -> deleted incl. primary IPs; project limit -> failed
permanently, cleaned up; no secret in store/events/jobs).

`go list -deps ./cmd/eridian`: `internal/cloud/hetzner` yes, `hetznermock` no.

## Handoffs (files owned by other cards, contract section 10)

- B6: add `hetzner` to `web/src/cloud/guides/index.ts` `GUIDES` and to
  `permissions.json` (entry in `permissions-fixture.json`; generator
  `internal/cloud/guides_test.go` gets `hetzner.RequiredPermissions()`).
- B7: wire `hetznermock` into `tools/cloudfixture -mock-apis`
  (`hetznermock.New()`, serve, `Endpoint(url)` as `hetzner.Options.BaseURL`,
  `OnRun` boots the VM from `Srv.UserData`).

## B0 tests touched (outside B1 ownership, needed to flip Built)

Three B0 tests hard-coded "no budget adapter built" and fail as soon as any
adapter card flips its flag. They now derive the expectation from the Built
flags (same checks otherwise), so B2-B5 will not hit this:

- `api/v1/cloud_providers_test.go` TestCloudProviderRegistry
- `internal/cloud/budget_test.go` TestBudgetKindsFollowBuiltFlag
- `internal/roles/controller/cloud_adapters_test.go` TestBudgetCloudAdaptersBehindBuiltFlag

Full suite `go test ./...` in `wt/r17-hetzner`: exit 0 (2026-12-24).

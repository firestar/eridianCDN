# B3 Vultr adapter: evidence

Branch `r17-vultr` (from `r17-cloud`), worktree `wt/r17-vultr`. Contract v49
(`docs/budget-clouds-contract.md`). No Vultr account was used: every test runs
against `internal/cloud/vultr/vultrmock`. The only requests to Vultr were
unauthenticated GETs of public lists (`/v2/plans`, `/v2/regions`, `/v2/os`,
`/v2/regions/sao/availability`, 2026-12-24), saved as the mock's data
(`vultrmock/data/*.json`). No key, no spend, nothing published.

## Changed paths

```
internal/cloud/vultr/{vultr,catalog,instance,firewall}.go
internal/cloud/vultr/{mock,vultr,engine}_test.go
internal/cloud/vultr/vultrmock/vultrmock.go, data/{plans,regions,os}.json
api/v1/cloud_provider_vultr.go            (vultrBuilt = true)
internal/roles/controller/cloud_vultr.go  (registerCloudAdapter)
web/src/cloud/guides/vultr.ts
docs/evidence/b3-vultr/README.md
B0 tests made independent of which budget adapters are built (they asserted "none built"):
  api/v1/cloud_providers_test.go (TestCloudProviderRegistry)
  internal/cloud/budget_test.go (TestBudgetKindsFollowBuiltFlag)
  internal/roles/controller/cloud_adapters_test.go (TestBudgetCloudAdaptersBehindBuiltFlag)
```

Not done here (owned by other cards, contract §10): `tools/cloudfixture -mock-apis`
wiring (B7), `web/src/cloud/guides/index.ts` + `permissions.json` +
`internal/cloud/guides_test.go` (B6). Wiring for B7:

```go
v := vultrmock.New()                          // serve at http://127.0.0.1:N
p := vultr.New(vultr.Options{BaseURL: url + "/v2", HTTPClient: hc})
v.OnActive = func(in vultrmock.Inst) { boot(in.MainIP, "linux", in.UserData, nil) }
// request log action: vultrmock.Route(r.Method, r.URL.Path)
// credential file: {"api_token": vultrmock.Key}
```

## Sources checked

| Fact | Source | Result |
|---|---|---|
| `POST /v2/instances` fields `firewall_group_id`, `tags []string`, `user_data`, `enable_ipv6`, `label`, `hostname`, `backups` | govultr `instance.go` (InstanceCreateReq) | confirmed |
| user data is base64 (standard encoding) | terraform-provider-vultr `resource_vultr_instance.go` (`base64.StdEncoding` on create/update, decode on read); govultr GetUserData "returned in base64" | confirmed |
| `GET /instances/{id}/user-data` returns user data to key holders | govultr `GetUserData` | confirmed → adapter implements `BootstrapClearer` |
| `PATCH /instances/{id}` changes `user_data`, `firewall_group_id` in place | govultr InstanceUpdateReq; terraform: no ForceNew on either | confirmed (API shape); **unverified**: whether Vultr reboots for a user_data change |
| hostname change reinstalls the OS | terraform docs/schema ("Issuing an update to the hostname ... issues a reinstall") | confirmed → adapter never sends hostname on PATCH |
| firewall groups/rules: `/v2/firewalls`, rule `ip_type v4/v6`, `protocol`, `port` string, `subnet`, `subnet_size`, `notes`; group `max_rule_count` | govultr `firewall_group.go`, `firewall_rule.go` | confirmed |
| error body `{"error": "...", "status": n}` | govultr `apiError` | confirmed |
| plans: `monthly_cost`, `location_cost`, `bandwidth`, `disk`, `deploy_ondemand`, `-free`, `-v6`, GPU (`gpu_brand`), `storage_type` | live public `GET /v2/plans` | confirmed (158 plans; no arm plan; all OS images x64) |
| per-region stock | live public `GET /v2/regions/{id}/availability` | confirmed |
| cursor paging `per_page`/`cursor`/`meta.links.next` | live responses, terraform loop | confirmed |
| docs page https://www.vultr.com/api/ | blocked (403 / Cloudflare challenge) for fetch and headless browser | could not read |

## What cannot be confirmed without a real account (unverified, never "passed")

1. **Firewall attach at create is effective before the first packet.** The API
   takes `firewall_group_id` at create (confirmed); whether Vultr applies the
   group before the server's network comes up is not documented in reachable
   sources. Group default policy (drop what no rule accepts, v4 and v6) is
   Vultr's described behaviour but the docs page could not be read.
2. **Moving a server between firewall groups** (nameserver switch) is atomic.
   Both groups carry identical non-53 rules, so either state is filtered.
3. **Error wording**: "Unauthorized IP address", "Invalid API token", account
   limit, sold-out texts are matched loosely by substring; status codes
   (401/403/429/400) drive the mapping first.
4. **Key access control**: the guide tells users to allow only the controller's
   egress in Account > API > Access Control. That keys cannot be scoped beyond
   the user's ACLs (`subscriptions_view`, `subscriptions`, `provisioning`,
   `firewall`) is from Vultr's user-permission model; ACL names come from the
   account API's `acls` field and are not confirmed against the docs.
5. **Units**: bandwidth/disk "GB" read as binary (1024 GB sold as 1 TB).
6. **Deploy permission**: Validate reports `instances.create` unverified
   (cannot test without deploying). Write is proven by creating and deleting
   an empty firewall group (free).
7. **List consistency after create**: Vultr has no idempotency key. The
   adapter (a) serializes per token in the controller, (b) looks the
   `eridian-token=<token>` tag up before creating and after a lost answer,
   (c) after creating, if another instance carries the token, keeps the oldest
   and deletes its own. A duplicate can still exist briefly if Vultr's list
   lags past all three checks; Vultr guarantees nothing here.
8. **User data size limit**: not documented in reachable sources; adapter caps
   at 64 KiB.
9. **Fixed address**: reported fixed only when a reserved IP of the account is
   attached as the main IP; otherwise "lost when replaced".
10. **Startup**: whether cloud-init on Vultr's images runs the user data on
    first boot is assumed (terraform: "consumed once after launch").

## Tests (all against the mock)

```
go test ./internal/cloud/vultr/... -count=1          ok
  TestCredential, TestValidate (ok / missing ACLs / no ACL list / firewall denied /
  IP refused / bad key / no key in errors or logs), TestRegionCatalog (filters,
  location_cost, sold out disabled, images & families, v1 catalog),
  TestCreateFirewallAttachedAtCreate (rules v4+v6, web only for edges, egress
  change keeps operator rule), TestCreateIdempotentByToken (retry, lost answer,
  lost answer + list lag, 8 concurrent, other-process duplicate removed),
  TestCreateErrors (sold out before/at create, account limit, 429 once/always,
  500, bad input), TestGetDeleteClear, TestNameserverFirewall, TestFirewallPlan,
  TestMockMatchesAdapter
  TestProvisionThroughEngine: connect refused by IP, connect, estimate
  (2 x $10, disk 55 GiB included, 2 TiB), create with 429 + lost answer,
  generated host key pinned and replaced, enrolled (pending, held), user data
  cleared without reinstall, cancel -> both deleted, sold-out provision fails,
  no secret in store/events/jobs/log
go list -deps ./cmd/eridian: vultr yes, vultrmock no
```

# B7 budget clouds: integration, end-to-end, upgrade, browser, security review

Card B7, branch `r17-cloud` (worktree `wt/r17-cloud`), release 1.4.0
(prepared, **not** published). Everything here ran against mocks and
simulated servers on 127.0.0.1. **No real provider account was called, no
money spent, nothing deployed.**

## 1. Merge

`r17-hetzner`, `r17-digitalocean`, `r17-vultr`, `r17-linode`, `r17-ovh`,
`r17-console` merged into `r17-cloud` (merge commits 5fe9783 … 0251fc0 and
the console merge; a parallel B5/B6 integration card merged r17-console
c8f2928 and rebuilt dist, b4bf5c8/cb06a44). Conflicts were only in the
shared Built-flag tests; they now assert the 1.4.0 state (all five built,
bde0623). All five providers are offered (`GET /cloud-providers`, console
picker, MCP enum).

## 2. Tests and results

| Suite | Result |
|---|---|
| `go test ./...` after merge | green except `internal/nameserver TestNodeListenChangesAndBindErrors` (port already in use under parallel load; green on rerun) and the Built-flag test order (fixed) |
| `go test ./internal/cloud/... ./api/... ./internal/roles/controller/` | ok |
| `go test ./internal/mcpdelivery/... ./internal/mcpmodules/... ./internal/mcpfleet/... ./internal/mcpguide/... ./internal/mcpremote/...` | ok (tool count unchanged: 133) |
| `TestBudgetProvidersOverMCP` (new) | ok: enum has all 8 providers; catalog/settings/connect descriptions; preview shows EUR + rate, included disk, traffic; confirmed create refused `currency_rate_missing` without a rate; with rate creates |
| `vitest src/cloud` | 121 passed |
| `TestBudgetCloudsEndToEnd` (new, `tools/cloudfixture/budget_e2e_test.go`) | see section 3 |
| `TestUpgradeFrom130` (new, `tools/cloudfixture/upgrade130_test.go`) | PASS on a real 1.3.0 data directory (section 4) |
| `go test ./internal/cloud/hetzner/` | ok incl. new `TestCreateLostAnswerFindsServer` |

## 3. End-to-end through the real controller (`TestBudgetCloudsEndToEnd`)

`controller.ServicesExtra` with the five **real adapters** pointed at their
mocks (`tools/cloudfixture/budgetmocks.go`, also used by
`go run ./tools/cloudfixture -mock-apis`), simulated servers
(`cloudtest.VMs`), every step over the HTTP API:

- store the token / OVH user as a stored credential (password re-auth),
  connect the account;
- **no currency rate**: EUR providers (Hetzner, OVH) estimate with
  `currency_rate_missing`, create refused, nothing created at the mock;
  USD providers unaffected; then EUR rate 1.08 set;
- per provider: estimate (native currency, rate, included disk, included
  traffic except OVH, firewall plan), **lost create answer** (mock performs
  the create and drops the answer), exactly one server, **pinned SSH host
  key** (generated + replaced for Hetzner/DO/Vultr/Linode, console for
  OVH), install, enroll, approval auto, bootstrap revoked, **nameserver
  switch on/off** via `PUT /nodes/{id}/agent-settings` (UDP/TCP 53 appear
  and disappear at the mock: Hetzner/DO firewall `eridian-dns`, Vultr group
  with `dns`, Linode `eridian-dns-*` rules, OVH group on the port),
  revoke node, **delete**, no server or per-server resource left;
- **wrong host key** (`mitm-*` node presents another key): refused with
  "not the pinned … not sending credentials", nothing installed, server
  deleted (generated mode waits until `cloud.reach_timeout`, set to 1m in
  the test, because the image's own key shows before cloud-init installs
  ours);
- **controller restart in the middle of a create**, per provider: the job
  resumes ("interrupted by controller shutdown; will resume"), one server
  only;
- accounts deleted (stored credentials go with them), request log has
  calls for all five and no token, password, boot data or private key.

Result (2026-12-25, commit 5288656): **PASS, 10/10 subtests, 583 s**.
flow: hetzner 121 s, digitalocean 123 s, vultr 115 s, linode 120 s, ovh
60 s (each includes the 1 min wrong-host-key wait except OVH); restart:
all five ~8 s, one server each; 462 provider calls logged. Earlier runs
found the restart bug (section 6, item 3) and the harness address-reuse
issue; both fixed before this run.

## 4. Upgrade from 1.3.0 (`TestUpgradeFrom130`)

Source: the 1.3.0 code (commit 1edfe99, worktree `wt/up130`) ran
`tools/cloudfixture` and was seeded (`.b7tmp/seed130.py`): 5 accounts
(AWS ×3, Azure, GCP), 3 provisions / 4 servers (AWS awaiting approval with
one approved + one enrolled node, Azure failed/deleted, GCP **mid-enroll
when 1.3.0 stopped**), 2 nodes. Snapshot `before.json` taken while it ran,
then stopped. The 1.4.0 controller started on a copy:

- store opens (schema 15), no migration, interrupted job recovered;
- every account, provision, server (instance ID, node, host key and
  source), node (membership, fingerprint) unchanged; estimates have no
  currency fields; the in-flight GCP provision resumed and failed cleanly
  (its simulated server died with the 1.3.0 process) with cleanup done;
- old accounts still check and estimate; `currency_rates` empty;
- 8 providers available; EUR rate set; a Hetzner account connects and
  estimates in EUR next to the old accounts.

Notes: the 1.3.0 database's console-set listen address wins over the file
(by design, ST5); copied credential files must stay 0600.

## 5. Browser (desktop 1280×720 and mobile 375×812)

`go run ./tools/cloudfixture -dir .fixture/b7 -listen 127.0.0.3:7592
-mock-apis` (real adapters vs mocks; 127.0.0.3 because the shared headless
browser keeps one cookie jar per host and other workers' fixtures on
127.0.0.1 overwrote the session). Checked with the Peckboard browser tools:

- Desktop: picker lists all 8 providers; Hetzner token → Test connection
  works (real adapter vs mock) → password → saved; Provisioning shows EUR
  price, included 80 GiB disk, 1 TiB traffic, "No USD rate for EUR" banner,
  review disabled; link to Settings › Currency rates, rate 1.08 saved;
  review dialog lists the firewalls and "powered on only once Hetzner
  reports every firewall applied"; create → Completed, host key "made by
  the controller", bootstrap removed, approved, delivery held; decommission
  node → Remove server → Deleted, cleanup finished.
- Mobile: OVHcloud user/password/project + subsidiary list → saved;
  estimate €40.88 ≈ $44.15, disk included, traffic unknown; review dialog
  fits; create → host key "from the server's console"; remove → Deleted;
  both accounts deleted.

## 6. Security review of the r17 diff

Fixed here:

1. **Hetzner lost create answer** failed the attempt (no duplicate, but a
   `max_attempts: 1` provision failed and its server was deleted). Now the
   adapter looks the server up by its token after a transport error or 5xx
   (`internal/cloud/hetzner/servers.go`), like the other four.
2. **OVH subsidiary not sent by the console** (EU accounts had no prices):
   fixed by the parallel B5/B6 card (c8f2928), verified in the browser.
3. **Controller restart during the last attempt left a live server behind
   a dead job** (all providers; found by the e2e restart case). A shutdown
   counted as an attempt: with `max_attempts: 1`, `RecoverJobs` failed the
   job while the provision said "will resume" and its server kept running.
   Now the worker hands the job back without spending the attempt
   (`store.Release`, `internal/store/jobs.go`; called from the shutdown
   branches of `processProvision` and `processCleanup` in
   `internal/cloud/run.go`), workers stop claiming once shutdown starts,
   and on start `reconcileEnded` (`internal/cloud/reconcile.go`) fails and
   cleans any provision whose job already ended (crash with no release).
   Test: `internal/store/release_test.go`, e2e restart ×5.

Test harness fix: the budget mocks reuse 203.0.113.x addresses and the
simulated node's state dir is keyed by address, so a reused address kept
the old node identity and enrollment stalled (Vultr). The boot hook now
stops the old simulated node and wipes its dir (`startBudgetMocks` new
`vmDir` argument).

Checked, no change needed:

- Tokens/passwords: stored credentials only (sealed, never returned);
  `restapi` sends the bearer token only to the adapter's fixed base URL,
  https only (http only on loopback for mocks), **never follows
  redirects**, joins only absolute paths on the base host, redacts the
  token in every error. The e2e request log shows no token, password, user
  data or key. OVH: the password goes only to an allow-listed OVHcloud
  Keystone URL; service-catalog endpoints must be https on `*.ovh.net`,
  `*.ovh.us`, `*.ovh.ca` (default port, no user info/query); `AllowLoopback`
  and URL overrides exist only in `Options` (production wiring
  `internal/roles/controller/cloud_<id>.go` passes none).
- Host key handover: the controller-made key is pinned before the first
  dial; a different key means no credential is sent and the server is
  deleted (e2e, all five); the key is replaced over the pinned connection
  before the bootstrap is revoked.
- Firewall before traffic: Hetzner creates servers off and powers on only
  when every firewall reports applied; Vultr attaches the group in the
  create request; Linode attaches the per-server Cloud Firewall at create
  (`inbound_policy: DROP`); OVH puts the security groups on the port and
  refuses/stops a server whose port is unfiltered or carries `default`.
- IPv6: enabled on all five; every rule set covers `::/0` only for public
  role ports; SSH and the control port are open only to the controller's
  egress (IPv4), so they are closed on IPv6.
- Cleanup scope: deletes use the instance IDs recorded at create; Hetzner
  keeps primary IPs with auto-delete off (fixed addresses) or assigned
  elsewhere; Linode deletes only the firewall labelled/tagged for that
  server and only when no other device uses it; DigitalOcean deletes only
  the server's own `eridian-token:` tag; shared `eridian-*` firewalls and
  groups are kept by design.
- Linode `root_pass`: 40 random characters from crypto/rand, never stored
  or returned; port 22 is open only to the controller.

Residual risks (accepted, documented):

- **DigitalOcean firewall-by-tag is asynchronous**: until the tag's
  firewalls reach a new Droplet it is unfiltered. During that window sshd
  accepts only the bootstrap key from the controller's egress (`from=`), no
  password, no Eridian listener runs. The window was not measured (needs a
  real account; runbook).
- The generated host private key is in the first-boot data, readable from
  the provider metadata service inside the server and (Vultr) through the
  API with the same token, until it is replaced at bootstrap revoke. A
  failed replacement is shown (`host_key_rotation: failed`).
- Hetzner's access check creates the no-login SSH key `eridian-no-root-login`
  (public key only) as its write probe; it stays in the project.
- `*.ovh.net` also covers OVHcloud web-hosting customer host names; only
  the Keystone catalog (from an allow-listed Keystone) supplies endpoints.
- Deletes by recorded ID do not re-check the token label (IDs only come
  from Eridian's own creates).

## 7. Open gaps

- No real-provider run (runbook `docs/budget-clouds-runbook.md`, needs user
  approval and accounts).
- Mock-only quirks: Hetzner mock reports every location in country DE
  (console shows "ASH (DE)"); Hetzner, DigitalOcean and Vultr mocks share
  203.0.113.0/24, so the e2e runs providers one after the other.
- Simulated nodes report version 0.0.0-test, so the console's nameserver
  panel says "upgrade first"; the switch was exercised through the API.
- After decommission + remove, the provision card still says "Awaiting
  approval" and the node "Rejected" (pre-existing wording).
- Windows MSI for 1.3.0/1.4.0 nameserver still pending (unchanged).
- The fixture controller still tries its egress probe
  (`https://checkip.amazonaws.com`); unreachable from the test host, logged
  as a warning (pre-existing; no provider API involved).

## 8. Review (2026-12-25)

- Reviewer reran `go test ./... -count=1 -timeout 40m` at c7f7f73: all ok,
  `tools/cloudfixture` 575 s (budget e2e incl.); `TestUpgradeFrom130` on
  `wt/up130/.fixture/up130` ok; vitest 52 files / 561 tests passed.
- The embedded dist still had the old DigitalOcean guide copy; rebuilt
  (`npm run build`, 26a6f9c) and checked in the browser at 1280 and 375
  width (Add cloud account picker shows the new copy).

# B6 Console for budget clouds: evidence (branch r17-console, 2026-12-24)

Run against `tools/cloudfixture -budget hetzner,ovh` (new flag, `tools/cloudfixture/budget.go`:
`fake.NewBudget` registered as Hetzner Cloud and OVHcloud with their Built flag forced on for the
fixture process; EUR prices, sizes `cx22` 40 GiB disk + 20 TiB traffic, `cax21`, `cx-unknown`
20 GiB disk + traffic not listed). Everything on 127.0.0.1, fake providers, no real account, no spend.

    go run ./tools/cloudfixture -dir .fixture/b6 -listen 127.0.0.1:7496 -budget hetzner,ovh
    python3 docs/evidence/b6-console/walkthrough.py http://127.0.0.1:7496 desktop   # 1280x900
    python3 docs/evidence/b6-console/walkthrough.py http://127.0.0.1:7499 mobile    # 375x812, fresh fixture

`walkthrough.py` (Playwright, Chrome) drives the console and asserts each step; `desktop-run.json`
and `mobile-run.json` list every check and screenshot. Both passes: 32 entries, all ok.

| Screenshot (`desktop-` / `mobile-`) | What it shows |
|---|---|
| 01-provider-picker | Only the providers the controller lists (AWS, Azure, Google Cloud, Hetzner Cloud, OVHcloud), registry order, "Linux only · bills in EUR"; grid on desktop, one column on phones. Selected with ArrowDown x3 + Enter (keyboard). |
| 02-guide | Hetzner guide (generic fallback: B1's `guides/hetzner.ts` is not on this branch yet) |
| 03-token-shape-error | Malformed token: shape error on the API token input (`aria-invalid`) |
| 04-wrong-token | Well-shaped token the provider rejects: "Connection failed", Save stays disabled |
| 05-account-saved | Good token, password confirm, account connected |
| 06-ovh-form-errors | OVHcloud: OpenStack user, password, project ID, subsidiary searchable list; errors on each input |
| 07-missing-rate | Provisioning Hetzner without an EUR rate: "No USD rate for EUR" alert with link to the setting, Review disabled; Linux-only image filter |
| 08-rate-error / 09-rate-review / 10-rates-saved | Settings > Provisioning > Currency rates (`/settings/currency?currency=EUR` from the alert): bad rate refused on its input, review dialog, saved |
| 11-traffic-unknown | Preselected `cx-unknown`: disk 20 GiB read-only, "Included traffic: unknown" |
| 12-size-list | Size list: EUR price first + ≈ USD, included disk and traffic per size, sorted by price (USD), price filter |
| 13-eur-estimate | `cx22`: disk 40 GiB read-only with reason, €4.59 per month, ≈ $4.96 at 1 EUR = 1.08 USD + link to the rate setting, 20 TiB traffic |
| 14-review | Review dialog: "40 GiB disk included with the size", included traffic, monthly estimate in EUR with USD and rate; confirm button in EUR |
| 15-created | Provision queued |
| 16-job-running / 17-server-deleted | Job line "€4.59/mo (≈ $4.96)"; cancel → cleanup deletes the instance |
| 18-account-deleted | Account deleted (Confirm delete) |
| 19-aws-unchanged | AWS request: USD only, no currency line, editable gp3 disk (1.3.0 behaviour) |

Known, not console: the budget fake's server is created, the controller connects with the
generated host key and installs it ("installed; the controller dials the control listener"), but
enroll never completes in the fixture (AWS seed provision in the same fixture enrolls). Cancel and
cleanup work, so "delete" was exercised through cancel → instance deleted → account deleted. Belongs
to the engine/fixture wiring (B0/B7).

Not done here (needs adapter branches): `guides/permissions.json` + `internal/cloud/guides_test.go`
regeneration from the budget adapters' exported permission lists — the adapters are not on this
branch. `guides/index.ts` now collects every `guides/<id>.ts` module automatically, and
`guides.test.ts` fails if a guide module has no `permissions.json` entry, so B7 must add the
adapters to `guides_test.go` and regenerate when merging B1-B5.

OVHcloud subsidiary: contract v49 `CloudOVHSecret` has no subsidiary field (strict decoding), so
the console's subsidiary list only chooses `auth_url` (United States → `https://auth.cloud.ovh.us/v3`,
others → default). If B5 needs it for prices, add an optional `subsidiary` field to the contract;
the form field `ovhSubsidiary` already exists.

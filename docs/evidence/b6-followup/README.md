# B6 follow-up: estimate overflow, price order without a rate, OVH default region (2026-12-25)

Origin: docs/evidence/b5b6-integration "Found, not fixed here".
Fixture: `go run ./tools/cloudfixture -dir "$PWD/.fixture/b6fu" -listen 127.0.0.1:7400 -mock-apis`
(OVH mock credential `ovh-mock`, subsidiary IE, EUR prices; 127.0.0.1 only, no spend).
Use an absolute `-dir`: with a relative one the controller intermittently failed
"lock controller database: unable to open database file (14)".
Browser walk: `python3 docs/evidence/b6-followup/walk.py http://127.0.0.1:7400 desktop|mobile`
(Playwright, Chrome; 1280x720 and 375x812, each on a fresh fixture so the EUR rate starts unset).
Both runs: 7 checks, all ok (`desktop-run.json`, `mobile-run.json`).

## 1. Estimated cost panel overflow

Cause: `servers.css` keeps estimate values on one line (`.sv-estimate .sv-pair dd { white-space: nowrap }`),
fine for "$41.13" but not for "€7.23 · ≈ $7.81" or "included with the size".
Fix (`web/src/cloud/cloud.css`): inside `.sv-request .sv-estimate` the pair rows wrap, values wrap
right-aligned, the panel has `min-width: 0` and `overflow-wrap: anywhere`.
Check: after setting EUR = 1.08 and picking eridian-node 1.4.0 in GRA11 (d2-2, disk included):
`document.documentElement.scrollWidth - clientWidth = 0`, aside scrollWidth = clientWidth, no descendant
right of the aside, on desktop and mobile (`*-04-estimate.png`, `*-05-estimate-full.png`).

## 2. "Sorted by monthly price" without a USD rate

Cause: without a rate the controller marks sizes `price_state unavailable` + `currency_rate_missing`, and
`sortSizes` (internal/cloud/catalog2.go) sorted unknown prices by ID.
Fix: sizes with a native price and a missing rate sort by `monthly_native_micros` (one region = one currency).
Test: `TestBudgetCurrencyRateMissingAndChanged` asserts native price order (fake IDs cax21, cx-unknown, cx22
are not in price order). Browser: GRA11 flavors €7.23, €32.85, €37.38, €74.75, €547.50 (`*-03-flavors-no-rate.png`).

## 3. OVH form opened on BHS5 ("not offered")

Cause: `ovh.Provider.Regions` listed every catalog region available; the security-group check ran only in
`RegionCatalog`, and the console preselects the first available region by name (Beauharnois).
Fix (internal/cloud/ovh/catalog.go): `Regions` runs `publicNetwork` per non-Local-Zone region (8 at a time;
the engine caches the region list, `publicNetwork` caches good networks) and lists regions it refuses for
good (no security-group extension, port security off, no single Ext-Net) unavailable, reason `restricted`,
detail = the check's message. Other errors (role missing, transient) leave the region available so its
catalog shows the real error.
Test: `TestRegionsAndNetworkChecks` asserts BHS5 unavailable. Browser: form opens on EU-WEST-PAR, BHS5
option disabled with its reason (`*-01-region-list.png`).

## 4. eridian-node 1.4.0: "No size runs this image here." before the rate

Cause: the console's `defaultSize` (web/src/cloud/catalogModel.ts) preselected only sizes with a known
price; without a rate every flavor is `unavailable`, so no size was chosen and `formProblems` showed
"No size runs this image here.". After the rate was set prices were known and d2-2 was preselected.
Ubuntu behaved the same; the report only noticed it on the own image.
Fix: `pricedSize()` (known, or native price with the rate missing) used by `defaultSize`; the estimate is
already priced natively in that case (v49) and Review stays blocked by the missing rate.
Test: catalogModel.test.ts "preselects a size priced in its own currency while no USD rate is set".
Browser: d2-2 preselected without a rate (`*-02-own-image-no-rate.png`).

## Results

- `go test ./internal/cloud/... ./internal/mcpdelivery/...` ok.
- web: `vitest run src/cloud` 9 files / 122 tests passed; `tsc --noEmit` clean (via `npm run build`).
- `internal/console/dist` rebuilt.

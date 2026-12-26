# B5/B6 integration on r17-cloud (2026-12-24)

Card "B5/B6 integration: ovh in guides permissions.json + OVH IE EUR prices
via cloudfixture -mock-apis".

## 1. Guide permissions fixture covers every budget provider

- `internal/cloud/guides_test.go` TestGuidePermissionsFixture now also lists
  hetzner (RequiredPermissions), digitalocean (RequiredScopes + optional
  OptionalScopes), vultr (RequiredPermissions), linode (RequiredScopes), ovh
  (RequiredPermissions).
- `web/src/cloud/guides/permissions.json` regenerated with
  `go test ./internal/cloud -run TestGuidePermissionsFixture -args -update-guides`.
  The ovh entry equals docs/evidence/b5-ovh/permissions-fixture.json.
- `web/src/cloud/guides/guides.test.ts` registry test also compares each
  guide's optionalPermissions with the fixture's `optional` and requires all
  five budget providers in the fixture.

Results: `go test ./internal/cloud/...` all ok; web `vitest run` 52 files /
558 tests passed (before the guides.test.ts addition), guides tests 44 passed
after it; `tsc --noEmit` clean.

## 2. Merge order

r17-ovh (0251fc0) was merged before r17-console (c420921) on r17-cloud, so
the OVH credential form's `data.subsidiary` is accepted. Verified in item 3:
the account connected with "prices of subsidiary IE".

## 3. OVH IE EUR prices in Provisioning (browser)

Fixture: `cloudfixture -mock-apis` built from r17-cloud including B7's
uncommitted `tools/cloudfixture/budgetmocks.go` (ovhmock wired, credential
file ovh-mock with subsidiary IE). The budget credential files are not
auto-connected by the fixture yet (B7 work in progress); the account was
added in the console through Accounts > Use credentials from controller
configuration > Provider OVHcloud > ovh-mock.

Desktop 1280x720:
- Accounts: "OVH IE mock" connected, account text "... OpenStack user
  user-MockOvh01, prices of subsidiary IE".
- Provisioning > OVHcloud, region GRA11, image Ubuntu 24.04: flavors priced
  in EUR, e.g. d2-2 "€7.23/mo · no USD rate", b3-8 "€37.38/mo", c3-4 "no
  list price"; alert "No USD rate for EUR" with link to
  /settings/currency?currency=EUR; Review disabled.
- Settings > Currency rates: EUR = 1.08 saved. Provisioning again: flavor
  "d2-2 · €7.23/mo · ≈ $7.81"; Estimated cost "€7.23 per month, ≈ $7.81 at
  1 EUR = 1.08 USD".

Mobile 375x812: flavor list shows "€7.23/mo · ≈ $7.81" etc., sorted by price.

## Found, not fixed here (follow-up card)

- Estimated cost panel overflows horizontally for budget sizes: desktop 1280
  clips "included with the size" and the rate sentence at the right edge;
  on 375 px the whole page scrolls sideways.
- Without a USD rate the flavor list says "sorted by monthly price" but is
  in name order (b3-16, b3-8, c3-4, d2-2 ...).
- BHS5 is the default region although it is "not offered" (mock: no
  security-group extension); the form opens on an unusable region.
- Fixture start intermittently failed at 23:46-23:51 with
  "lock controller database: unable to open database file (14)" (also seen
  by the B6-gap worker on r17-console); the same binary started fine at
  23:52 and under strace. Not reproduced since.

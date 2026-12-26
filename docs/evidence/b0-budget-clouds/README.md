# B0 budget clouds: evidence (contract v49)

Isolated fixture only (`go run ./tools/cloudfixture -dir .fixture/cloud-b0
-listen 127.0.0.71:7591`); no real accounts, no spend.

- `desktop-rates-review.png` (1280x720): Accounts > Cloud accounts > Cloud
  settings > Edit; one EUR rate 1.08 added; review dialog lists "USD rates
  none → EUR 1.08" and the rate impact. Saving showed "Cloud settings
  saved." and "USD rates: EUR 1.08" (revision 1).
- `mobile-rates-duplicate-error.png` (375x812): the same form on a phone;
  a second EUR row shows "EUR is listed twice." (Review stays disabled).
  "1,08" showed "EUR: enter the USD value of 1 EUR, for example 1.08 …".

Found while verifying: the console's `saveSettings` sent only the three
1.3.0 fields, so the first save dropped the rate (the server's "absent
keeps the stored rates" rule meant nothing was lost). Fixed in
`web/src/cloud/api.ts`; re-verified as above.

Unit/engine tests: see `docs/budget-clouds-contract.md` section 9.

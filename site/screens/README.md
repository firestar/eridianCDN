# Eridian site screenshots

Real captures of the current Eridian console (`internal/console/dist`, the
build embedded in `eridian run`), taken with the headless browser tools
against two isolated, disposable fixtures on loopback. No preview mockups
and no customer data.

`manifest.json` lists every image with its size, alt text, caption, the
fixture and console route it came from, and which product-page slot
(`data-slot` in `site/index.html`: `fleet`, `placement`, `delivery`,
`route-test`) it is the primary image for.

## Reproduce

From `meridianCDN/`, start the fixtures (each wipes and recreates its
directory; use distinct loopback hosts because browser cookies ignore ports):

    go run ./tools/fleetfixture -dir .fixture/web2-fleet -n 500 -online 300 \
        -listen 127.0.0.5:7480 -node-listen 127.0.0.5:7484
    go run ./tools/routefixture -dir .fixture/web2-route -host 127.0.0.6 -publish

Fixture-only owners: `owner@fleet.test` / `fleet-fixture-password` and
`owner@route.test` / `route-fixture-password`.

Captures (desktop viewport 1440 wide, mobile 390×844):

- Fleet console `http://127.0.0.5:7480`: `/` (after ~1 h of fixture
  telemetry so the charts have history), `/servers#inventory`, `/shares`,
  `/shares/<media>#placement`, `/network`.
- Route console `http://127.0.0.6:7490`: `/delivery#services` (Create
  service filled for a second service `docs`, then published),
  `/zones#zones` (Check → Check every lookup `/docs/guide.txt`),
  `/zones#test` (path `/assets/app.css`, scenario Normal, then All local
  edges unavailable), mobile route test `/downloads/big.bin`. The old
  `/delivery#zones` and `/delivery#test` routes redirect to these.

Capture Zones at 1440×1100 scrolled to the bottom. For the redundancy check, use 1440×1640. Capture both desktop route tests at 1440×2160.

Save the raw PNGs as `.fixture/web2-raw/<name>.png`, then crop and optimize:

    go run ./site/screens/_tools/shotprep -raw .fixture/web2-raw \
        -out site/screens -spec site/screens/_tools/shotprep/shots.json
    go test ./site/screens/_tools/shotprep/

`shotprep` only crops and re-encodes (8-bit palette: the 128 most common
colours exact, median cut for the rest, no dithering, best compression). It
prints the mean per-channel error of each output (all ≤ 0.3 of 255). The
leading `_` keeps `_tools/` out of `./...` builds; it is not site content and
should not be published.

## Privacy check

Every image was inspected after capture. Visible data is fixture-generated
only: `*.test` domains and emails, `127.0.0.x` loopback addresses, generated
node/share/site IDs, fixture hostnames (`ams-edge-004`, `sfo-edge-01`),
synthetic telemetry. No tokens, passwords, certificates, private keys, real
hostnames, user names or home-directory paths appear (share member paths,
which contain the local checkout path, are on the Members tab and were not
captured). The console version reads `0.0.0-dev` (unreleased build).

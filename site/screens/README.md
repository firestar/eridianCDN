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

Captures are viewport screenshots (never full-page). The viewport height is
chosen per shot so the sidebar is whole and no crop is needed; only the route
tests are cropped to the content column.

Fleet console `http://127.0.0.5:7480`:

- `fleet-overview.png`: `/overview` at 1440×880, range **1h**, after ~1 h of
  fixture telemetry so the Performance chart has history.
- `fleet-servers.png`: `/servers` at 1440×1000.
- `mobile-servers.png`: `/servers` at 390×844.
- `fleet-network.png`: `/network` (Routes tab, outbound from FRA) at 1440×1000.
- `shares-list.png`: `/shares` at 1440×720.
- `share-placement.png`: `/shares` → `media` → Placement tab at 1440×1000
  (the tab scrolls the Placement section to the top).

Route console `http://127.0.0.6:7490`:

- `delivery-publish.png`: `/delivery` at 1440×1000 → Create service: name
  `docs`, description `Product documentation`, domain `docs.route.test` →
  Continue → share `web-assets`, subfolder `docs` → Continue → target sites
  `LAX` and `SFO` → Review and publish. Capture the review dialog, then
  Publish.
- `delivery-services.png`: `/delivery` at 1440×720, after publishing `docs`
  and running the route tests below (so `www.route.test` reports traffic).
- `zones.png` (→ `delivery-zones.png`): `/zones` at 1440×720.
- `zone-redundancy.png`: `/zones` at 1440×800 → Check → path
  `/docs/guide.txt` → Check every lookup.
- `route-test-tall.png`: `/zones#test` at 1440×2000, request URL
  `http://sfo.cdn.route.test/assets/app.css`, scenario Normal → Run test.
- `route-test-fallback-tall.png`: the same with scenario All local edges
  unavailable → Run simulated test.
- `mobile-route-test-tall.png`: `/zones#test` at 390×2100, request URL
  `http://sfo.cdn.route.test/downloads/big.bin`, scenario Normal → Run test.

The old `/delivery#zones` and `/delivery#test` routes redirect to `/zones`.

Save the raw PNGs as `.fixture/shots-raw/<name>.png`, then crop and optimize:

    go run ./site/screens/_tools/shotprep -raw .fixture/shots-raw \
        -out site/screens -spec site/screens/_tools/shotprep/shots.json
    go test ./site/screens/_tools/shotprep/

`shotprep` only crops and re-encodes (8-bit palette: the 128 most common
colours exact, median cut for the rest, no dithering, best compression). It
prints the mean per-channel error of each output (all ≤ 0.3 of 255). The
leading `_` keeps `_tools/` out of `./...` builds; it is not site content and
should not be published.

When the images change, update the sizes, alt text and captions in
`manifest.json`, `index.html` (gallery) and `../index.html` (console tours);
`go test ./site/` fails until they match.

## Privacy check

Every image was inspected after capture. Visible data is fixture-generated
only: `*.test` domains and emails, `127.0.0.x` loopback addresses, fixture
hostnames (`ams-edge-004`, `sfo-edge-01`), synthetic telemetry. No tokens,
passwords, certificates, private keys, real hostnames, user names,
home-directory paths or generated object IDs appear. Two places show the local
checkout path and were kept out of frame: the Target readiness table on a
service's detail page (`/delivery/<service>`, share folder column) on the route
fixture, and any share member list there. The fleet fixture's member paths are
synthetic (`/srv/eridian/...`). The controller version (`0.0.0-dev`,
unreleased build) is on the Overview's Controller card, below the captured
area; the `1.4.x` values in the Servers table are the fixture's synthetic
agent versions.

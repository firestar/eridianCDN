# Eridian site screenshots

Real captures of the current Eridian console (`internal/console/dist`, the
build embedded in `eridian run`), taken with the headless browser tools
against isolated, disposable fixtures on loopback. No preview mockups, no
customer data, no real server and no real cloud account.

`manifest.json` lists every image with its size, alt text, caption, the
fixture and console route it came from, and its group (`slot`): `fleet`,
`placement`, `delivery`, `route-test`, `provisioning`, `settings`, and
`access` for the protection and log screens. `fleet`, `placement`, `delivery`
and `route-test` are also the product-page slots (`data-slot` in
`site/index.html`).

## Reproduce

Start the fixtures (each wipes and recreates its directory under the
git-ignored `.fixture/`; use distinct loopback hosts because browser cookies
ignore ports). `V` stamps the release version the normal way, so the console
does not report a development build:

    V='-X eridian/internal/buildinfo.version=1.1.13'
    go run -ldflags "$V" ./tools/fleetfixture -dir .fixture/r13-fleet -n 500 -online 300 \
        -listen 127.0.0.5:7480 -node-listen 127.0.0.5:7484
    go run -ldflags "$V" ./tools/routefixture -dir .fixture/r13-route -host 127.0.0.6 \
        -publish -cacheshare -geo
    go run -ldflags "$V" ./tools/mcpfixture -dir .fixture/r13-mcp -listen 127.0.0.7:7590 \
        -node-listen 127.0.0.7:7594
    go run -ldflags "$V" ./tools/acmefixture -dir .fixture/r13-acme -listen 127.0.0.81:7591
    go run ./tools/cloudfixture -dir .fixture/r13-cloud -listen 127.0.0.8:7490 -mock-apis

The cloud fixture is deliberately not stamped: a release-stamped controller
asks the public release feed for first-boot packages, and a capture must not
leave loopback. Its two images show no version. If a fixture exits at start
with `lock controller database` (seen once when three were started within
seconds of each other), run it again.

Fixture-only owners: `owner@fleet.test` / `fleet-fixture-password`,
`owner@route.test` / `route-fixture-password`, `owner@mcp.test` /
`mcp-fixture-password`, `owner@acme.test` / `acme-fixture-password`,
`owner@cloud.test` / `cloud-fixture-password`.

Captures are viewport screenshots (never full-page). The viewport height is
chosen per shot so the page ends on a card or row boundary; shots marked
*crop* are cut to the content column in `shots.json`.

Fleet console `http://127.0.0.5:7480`:

- `fleet-servers.png`: `/servers` at 1440×981.
- `mobile-servers.png`: `/servers` at 390×844.
- `fleet-network.png`: `/network` (Routes tab, outbound from FRA) at 1440×1000.
- `shares-list.png`: `/shares` at 1440×720.
- `share-placement-tall.png` (*crop*): `/shares` → `media` → Placement at
- `share-placement-tall.png` (*crop*): `/shares` → `media` → Placement at
  1440×1000, then viewport 1440×1180 (ends on the `2 copies` row).
  Take it right after `shares-list.png`: the fixture's share sizes grow, and
  the two images should show the same figures for `media`.
  the chart needs 15 minutes of fixture telemetry (about 45 for the 1h range).

Route console `http://127.0.0.6:7490`:

- `service-access-tall.png` (*crop*) and `delivery-publish.png`: `/delivery`
  at 1440×1000 → Create service: name `downloads`, description
  `Customer downloads`, domain `downloads.example.net` → Continue → share
  `web-assets` (whole share). Open **Access**: tick *Serve only links signed
  with a key* → Create a key, name `downloads-links` (the key is shown once;
  never capture that dialog), block the address `203.0.113.0/24`, tick the
  rate limit (600 per minute). Open **Logs** and tick *Write an access log on
  each server*. Set the viewport to 1440×1900 and capture the form. Back at
  1440×1000: Continue → target sites `LAX` and `SFO` → Review and publish.
  Capture the review dialog, then Publish. Leave country rules off: they make
  every server load a country database.
- `zones.png` (→ `delivery-zones.png`): `/zones` at 1440×1250.
- `zone-redundancy.png`: `/zones` at 1440×800 → Check on `sfo.cdn.route.test`
- `route-test-tall.png` (*crop*): `/zones#test` at 1440×2000, request URL
  `http://sfo.cdn.route.test/assets/app.css`, scenario Normal → Run test.
  The tab opens at the page title, so the crops start there.
- `route-test-fallback-tall.png` (*crop*): the same with scenario All local
  edges unavailable → Run simulated test, viewport 1440×2160.
- `route-test-global-tall.png` (*crop*): scenario Normal, request URL
  `http://global.cdn.route.test/assets/app.css`, Client `IP address`
  `198.51.100.24` → Run test, viewport 1440×2160.
- `mobile-route-test-tall.png` (*crop*): the same state at 390×2100, scrolled
  to the top.
- `mobile-route-test-tall.png` (*crop*): the same state at 390×2100.
- `service-create-link.png`: `downloads.example.net/` at 1440×1000 → Create
  link, path `/docs/guide.txt` → Create link. Then request the link from the
  two released edges a few times, with and without its signature, so the log
  has lines (replace the link, and the ports if the fixture uses others):
  `curl -H 'Host: downloads.example.net' 'http://127.0.0.6:7493/docs/guide.txt?eri_exp=…&eri_sig=…'`.
- `service-check-tall.png` (*crop*): the same page at 1440×1300 → Check a
  request, address `http://downloads.example.net/docs/guide.txt`, visitor
  address `198.51.100.24` → Check.
- `service-access-log-tall.png` (*crop*): the same page at 1440×1300 →
  Access log, server `sfo-edge-01` → Show latest lines.
- `delivery-protected.png` (*crop*): `downloads.example.net/` at 1440×1024.
  The viewport ends above the Target readiness table on purpose: for a share
  service it shows the servers' share folders, which are local checkout
  paths. The crop starts at the Route & transport card, so the gallery frame
  shows the Delivery & access card. The three dialog captures above are
  cropped to the dialog because the page behind them shows those paths.
- `delivery-services.png`: `/delivery` at 1440×720, after publishing
  `downloads` and sending the requests.
- `delivery-cache-share.png`: `/delivery` → `media.route.test/` at 1440×920,
  a few minutes after start so the cache-to-share counters have moved.
- `share-files-tall.png` (*crop*): `/shares` → `web-assets` → Files, folder
  `assets`, upload two small files (`hero.svg`, `release-notes.txt`), wait
  20 s for the three members to report them, viewport 1440×1120.
- `settings-listen.png`: `/settings/listen` at 1440×1400.

MCP console `http://127.0.0.7:7590`:

- `settings-mcp.png`: `/settings/mcp` at 1440×1400.
- `account-api-credential-tall.png` (*crop*): My account (`/me`) at
- `account-api-credential-tall.png` (*crop*): My account (`/me`) at
  1440×2160 → New API credential, name `ops-assistant`, untick team and
  customer read; leave `Read the contents of share files` unticked (it is
  never preselected) and the password empty, and do not create it.

ACME console `http://127.0.0.81:7591`:

- `certificates-dns01.png` (→ `delivery-certificates.png`): `/delivery` →
  Domains at 1440×1560, delete the `www` certificate (its HTTP-01 order fails
  on purpose in this fixture: no edge is enrolled), then open
  `/delivery#domains` again so the page starts at its title.

Cloud console `http://127.0.0.8:7490`:

- `cloud-review.png`: `/provisioning` at 1440×1400 → Provision AWS → account
  `AWS Sandbox`, quantity `2`, name prefix `fra-edge`, tick Open HTTP 80 and
  HTTPS 443, site `FRA` → Review provisioning. Capture, then provision and
  Approve all 2.
- `server-reachability.png`: `/servers` → `fra-edge-01` at 1440×1076.

Opening `/provisioning` on the cloud fixture leaves loopback once more: the
page asks for the provisioning readiness, and its egress check has the
controller look up its own public address at `cloud.egress_probe_url`
(default `https://checkip.amazonaws.com`), even though `-egress` already sets
`cloud.egress_addresses`. The fixture has no flag for the probe. To keep a
capture on loopback, clear the probe URL first (Settings → Cloud
provisioning → Egress probe URL, or `cloud.egress_probe_url` set to an empty
value; empty turns detection off and the `-egress` address is used), and only
then open `/provisioning`. That route is from the setting's own description
and has not been tried for a capture. The retake after the 1.1.13 console
fixes did not start the cloud fixture: `cloud-review.png` and
`server-reachability.png` are the earlier captures (both servers of that
fixture are approved, so its header count is the same before and after).

Save the raw PNGs as `.fixture/raw/<name>.png`, then crop and optimize:

    go run ./site/screens/_tools/shotprep -raw .fixture/raw \
        -out site/screens -spec site/screens/_tools/shotprep/shots.json
    go test ./site/screens/_tools/shotprep/

`shotprep` only crops and re-encodes (8-bit palette: the 128 most common
colours exact, median cut for the rest, no dithering, best compression). It
prints the mean per-channel error of each output (all ≤ 0.2 of 255). The
leading `_` keeps `_tools/` out of `./...` builds; it is not site content and
should not be published.

When the images change, update the sizes, alt text and captions in
`manifest.json`, `index.html` (gallery) and `../index.html` (console tours);
`go test ./site/` fails until they match.

## Privacy check

Every image was inspected after capture. Visible data is fixture-generated
only: `*.test`, `example.test` and `example.net` domains and emails,
`127.0.0.x` loopback addresses, documentation networks (`198.51.100.x`,
`203.0.113.x`), fixture hostnames (`ams-edge-004`, `sfo-edge-01`,
`fra-edge-01`), synthetic telemetry and an invented AWS account. No tokens,
passwords, private keys, real hostnames, user names or home-directory paths
appear, with one exception that is shown on purpose: `service-create-link.png`
shows a signed link. It opened one sample file of the fixture for an hour, and
its signing key was deleted with the fixture; the key itself was never
captured. Kept out of frame on purpose: a share's Members list on the route
fixture (local checkout paths), a share service's Target readiness table
(the same paths), the cloud provisioning job list (host key and
node fingerprints) and the server page below the Reachability card (node ID
and fingerprint). `delivery-certificates.png` shows two stored-credential
IDs (`scred_…`), which are references, not secrets. The controller version
(1.1.13) is on the Overview's Controller card, below the captured area; see
`version_notes` in `manifest.json` for the synthetic `1.4.x` agent versions
and the unstamped cloud fixture.

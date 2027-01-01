# Eridian product site

Static site for eridian.cloud. It is plain HTML, CSS and JS, with no build step, no external fonts or scripts, and no dependency on the controller. Open `site/index.html` from any static file server or straight from disk.

| Path | Contents |
| --- | --- |
| `index.html` | Homepage: delivery world with failover, sync, publish, the uses ("What people put behind it"), hosted DNS and console tours (all simulated in the browser), Download call to action |
| `playground/` | Eight simulated experiments: routing, failover, conflicts, proxy cache, rollout, storage, reconnection, own nameservers |
| `download/` | Download page (packages, checksums, install commands) and its own test |
| `assets/` | `ui.css` (design system) and `world.js` (drawing parts), see below; `home.css` / `home.js` (homepage); `playground.css` / `playground.js`; `site.css` / `site.js` (screenshots page: group navigation, viewer); `logo.svg` |
| `screens/` | Screenshot gallery, `manifest.json`, the PNGs |
| `guide/` | Tutorial, "Add Eridian to your site" (`your-site.html`), usage reference, AI assistant (MCP) page `mcp.html`, rehearsal evidence |
| `site_test.go`, `gallery_test.go`, `screens_test.go` | Check the pages against the source and the manifests (see below) |
| `_tools/preview/` | Builds a single self-contained HTML preview (not site content) |

Canonical addresses: `https://eridian.cloud/`, `/playground/`, `/download/`, `/screens/`, `/guide/`, `/guide/your-site.html`, `/guide/reference.html` and `/guide/mcp.html`. Every page declares its own with `<link rel="canonical">`. Links between pages are relative and name `index.html`, so the site also works from `file://`.

Every page links Home and Download (`TestSiteNav`).

## Design system

Every page is built on two shared files and adds its own stylesheet (`home.css`, `playground.css`, `guide/guide.css`, `site.css` for the screenshots, `download/download.css`):

- **`assets/ui.css`** holds everything a page needs before its own styles. Tokens: ink `#0b1b26`, text `#243540`, muted `#51626d`, hairlines `--line` / `--line2`, wash `#f5f7f8`, one accent, emerald `#0a7a55` (`--acc`, `--acc-d`, `--acc-w`), system sans and mono stacks, radii `--r` / `--r-lg`, page width `--wrap`. Components: `.wrap`, `.skip`, `.sr-only`; header `.top` > `.wrap.bar` with `.brand` and `.nav` (`aria-current="page"` on the current link, `.btn` for Download); `.btn` (`.quiet`, `.big`), `.link`; forms `.field`, `select`, `.input`, `.check`, `.switch` (a `role="switch"` button), `.hint`; `.panel` (`.lift`), `.p-head`, `.sim`; tables `.table-wrap` > `table.tbl` (`.num` cells); `code`, `pre`; `.note` (`.warn`), `.fine`; sections `.sec`, `.head` (heading left, lede right), `.sec-n`; footer `.foot`. Load it first, then the page's stylesheet.
- **`assets/world.js`** defines `window.EridianWorld`, the parts of the small-world drawings as functions that return SVG markup: `island`, `house` (`lit`, `flag`), `tree`, `file`, `server` (island + house + file), `boat`, `visitor`, `harbour` (quay, basin and gate), `label`, `waves`, the props `crate`, `signpost`, `lighthouse`, `bird` and `buoy`, and the isometric helpers `P`, `box`, `onWall`. Its palette (`C`) is the one in `ui.css`: soft sea, a land green related to the emerald, emerald roofs, and one warm colour, amber, for lit windows, files and small signal marks. Light comes from the upper left and every solid has the same 0.8 ink outline. Put a drawing in `<svg class="w-scene" role="img">` with a `<title>`; `ui.css` styles `.w-label`, `.w-lane`, `.w-route`, `.w-land` and the moving parts.
- **`.exps`** (in `ui.css`) is the hairline grid that offers the playground experiments, each with a small drawing, a number (`.n`), a name and an action (`.do`); `data-n="8"` sets eight columns on wide screens. The homepage's Playground section uses it; its drawings are in `home.js`.

Every page builds on these class and function names: add to them, do not rename them. Do not write a version number in the shared header or footer or on the homepage ("Download", not "Download x.y.z"): the release script only updates `download/` and `guide/index.html`.

Rules for the drawings: they appear only where they explain something, and every detail shows a real state of the demo next to it. A server that is offline has dark windows, the serving server flies the flag, an island that holds a copy shows a paper, a published folder has its harbour gate open, the visitor waves when the file has arrived, and the controller is drawn as a lighthouse. The same state is always given as text (labels in the drawing, a status line or table beside it). Motion runs only while the drawing is on screen (class `w-live`, set by `home.js`) and stops under `prefers-reduced-motion` or the Reduce motion control (`body.still`), leaving a complete picture. In the playground, `EridianPlay` (`playground.js`) redraws each picture from the experiment state and keeps its `aria-label` current; the storage map is a canvas.

## Homepage and playground

Each homepage section keeps its own CSS prefix (`#atlas`, `#sync .v22s-*`, `#publish .e22p-*`, `#uses .huse-*`, `#dns .hdns-*`, `#console .eck-*`), each experiment its own (`#pg-routes`, `#pg-outage`, ..., `#pg-dns .pgdns-*`). In `home.js` the demo logic and the drawing code are separate: the delivery world places the nine server islands at their cities' map positions (on narrow screens it shows the part of the world the delivery happens in, with a locator), sync shows one boat per member beside the progress table, publish shows one harbour per folder, the DNS section draws the resting state of a hosted domain (two nameservers with the same copy, the resolver that picks one, the controller that only delivers copies). The console tours use framed screenshots and no drawings.
The homepage keeps the visitor's demo choices (city, offline edge, file version, share members, publish switches, chosen use, reduced motion, scroll position) in `sessionStorage` under `eridian.home`. The playground's Home links (`data-home`) set `back`, so returning shows the homepage as it was left and puts focus back on its Playground link (`#open-pg`). Nothing is sent anywhere.

### The uses section (`#uses`)

Section 03, "What people put behind it", says how Eridian is added to a site that already exists: a hairline grid of uses (`.huse-grid`, buttons with `aria-pressed`) and one recipe per use (`.huse-recipe`: title, one sentence, four points, a caption, a sample, a line on what to know, and a button to the matching section of `guide/your-site.html`). The small pictures are plain line icons, not small-world drawings: they show no state.

- The recipes are written in `index.html`. Without JavaScript the buttons stay disabled and all recipes are listed one under another. With it, `home.js` shows the chosen one in `#huse-panel` (`aria-live="polite"`).
- Each recipe has the id `uses/<id>` (`img`, `assets`, `dl`, `priv`, `site`), so `index.html#uses/dl` opens that use, with or without the script. Choosing a use puts its address in the address bar without adding a history entry.
- **Site mode switch.** The fifth use, "Whole site", describes site delivery (contract v51), which is not released. `data-site-mode="off"` on `<section id="uses">` leaves it out: `home.css` hides its button and recipe and sets four columns, `home.js` never chooses it, and `#uses/site` falls back to the first use. Its claims carry `data-src-pending` (the contract is not on this branch, so nothing can check them) and its guide button has no section to open. The release that ships site delivery sets `data-site-mode="on"`, renames each `data-src-pending` to a `data-src` that `go test ./site/` can check, adds a "Whole site" section to `guide/your-site.html` and links the recipe to it. `TestHomeUses` fails until all of that is done.
- Copy rules: every claim cites a source, samples use `example.com` names only, and no version number appears (so no `a.b.c` file names and no IPv4 addresses in samples: the version check reads them as versions). Pictures are served as stored; the section says so.

## Content

The pages explain what Eridian does and how to use it: syncing folders between servers, choosing which servers keep replicas, publishing a share as a separate explicit step, and routing requests through lookups to edges. Commands use the `eridian` CLI, `ERIDIAN_*` environment variables, `/etc/eridian/eridian.json`, `/var/lib/eridian`, `/srv/eridian`, the `eridian` service and `eridian_*` MCP tools. Format identifiers such as `eridian.config/v1` are compatibility contracts and are shown verbatim; nothing else may use another product name (`TestProductName`).

## Integration

- **Screenshots.** The homepage console tours show files from `screens/` (never inlined data) with the size and alt text of `screens/manifest.json`. `screens/index.html` shows all of them. Nothing is fetched at run time. When the manifest changes, update both pages; `go test ./site/` fails until they match.
- **Zoom.** Each screenshot is a `<figure>` whose image is a plain link to its PNG, inside a `[data-gallery]` element. Without JavaScript the link opens the image. With it, `site.js` opens a modal `<dialog>`: fit to screen or actual size (button or click on the image; the stage scrolls and takes keyboard focus), Previous/Next and the arrow keys within the group, Escape or Close returns focus to the image of the image last shown. The homepage tours have their own Zoom in button.
- **Tutorial.** `guide/manifest.json` lists the chapters (`{href, title, summary}`, relative to `guide/`); `site/guide/guide_test.go` checks that they resolve.

## Facts and verification

Each claim on the homepage that is taken from the code carries `data-src="<path>|<text>"`. `go test ./site/...` checks that:

- every cited file still contains its text;
- local links resolve (with fragments, across all public pages), and the pages use no external resources other than their canonical address. Release files next to the download page (`download/<version>/…`, the signing key) are uploaded at release time and checked by `download/download_test.go`;
- the homepage has no direct package links (it sends visitors to `download/`);
- each `eridian <command>` shown is dispatched by `internal/cli/cli.go`;
- the status codes and the error message of the publish demo are written by `internal/routing/lookup.go`;
- the homepage loads `ui.css` and `world.js`, has every demo control, and each drawing has a text alternative (`TestHomeDesignSystem`); the same holds for the playground (`TestPlaygroundDesignSystem`), the screenshots page (`TestScreensPage`) and the download page, which must also stay readable for the release script (`TestDesignAndReleaseScript`);
- every page links Home and Download, the homepage hero offers the download, the playground has its eight experiments, and the state hand-off is wired;
- the numbered sections and the page rail agree (`TestHomeSections`); the uses section has its five uses, each with a complete recipe whose claims cite a source and whose button opens its guide section, the signed link sample shows the parameters of `internal/urlsign`, and the site mode switch is honoured by `home.css` and `home.js` (`TestHomeUses`);
- the DNS section cites a source for each point and each limit and states the limits (`TestHomeDNS`), and the code the nameserver experiment follows still has the rules it copies (`TestDNSScenarioSources`);
- no page or script calls an API or controller, links to a private address, or shows a local path (`/home/YOU/` is the documented placeholder of the MCP client samples);
- every visible text uses the product name Eridian;
- every page that mentions MCP links to `guide/mcp.html`, and on that page (`site/guide/guide_test.go` `TestMCPExamples`) every `<pre data-tool>` argument block passes the tool's live input schema with the right read-only mark, every `<pre data-sample>` block equals its file in `docs/mcp-clients/`, the tool count is the registry's, and nothing secret-shaped appears. Use placeholder IDs and `https://eridian.example.net` only.

The demos are illustrations. Where they show real behaviour (307 redirect to an edge that holds the file, 404 for an unpublished address, fallback to one site) they follow `internal/routing/lookup.go`, `api/v1/placement.go` and `api/v1/service.go`; if that logic changes, update `assets/home.js` and `assets/playground.js`.

The nameserver experiment (`#play/dns`) follows `internal/nameserver` (every nameserver answers from its own copy, the same answer for every client; after a restart the stored copy answers at once, then the new one is fetched; SERVFAIL only after the SOA expire time without contact), `internal/dnshost` (next serial per change, an undo is a new change) and `internal/dnsrecords/desired.go` (a zone's hostname lists every approved lookup). Which nameserver is asked is the visitor's resolver's choice, so the experiment lets the visitor pick it and never claims that Eridian sends a resolver to the nearest nameserver: a nearby edge is chosen later, by the zone's lookup. The comment above the experiment in `playground.js` lists the rules.

## Preview

    go run ./site/_tools/preview -site site -out dist/site/eridian-site-preview.html
    go test ./site/_tools/preview/

One HTML file with every page in an iframe `srcdoc`, CSS, JS and images inlined. Links between pages switch tabs; nothing is fetched (release files on the download page keep their public eridian.cloud address). The leading `_` keeps the tool out of `./...`; do not publish it.

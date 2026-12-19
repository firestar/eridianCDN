# Eridian product site

Static site for eridian.cloud. It is plain HTML, CSS and JS, with no build step, no external fonts or scripts, and no dependency on the controller. Open `site/index.html` from any static file server or straight from disk.

| Path | Contents |
| --- | --- |
| `index.html` | Homepage: delivery map with failover, sync, publish and console tours (all simulated in the browser), Download call to action |
| `playground/` | Seven simulated experiments: routing, failover, conflicts, proxy cache, rollout, storage, reconnection |
| `download/` | Download page (packages, checksums, install commands) and its own test |
| `assets/` | `home.css` / `home.js` (homepage), `playground.css` / `playground.js`, `site.css` / `site.js` (content pages: nav toggle, screenshot viewer), `logo.svg` |
| `screens/` | Screenshot gallery, `manifest.json`, the PNGs |
| `guide/` | Tutorial, usage reference, AI assistant (MCP) page `mcp.html`, rehearsal evidence |
| `site_test.go`, `gallery_test.go` | Check the pages against the source and the manifests (see below) |
| `_tools/preview/` | Builds a single self-contained HTML preview (not site content) |

Canonical addresses: `https://eridian.cloud/`, `/playground/`, `/download/`, `/screens/`, `/guide/`, `/guide/reference.html` and `/guide/mcp.html`. Every page declares its own with `<link rel="canonical">`. Links between pages are relative and name `index.html`, so the site also works from `file://`.

All pages share the transit-map theme: paper `#fbf8ef`, navy `#112948`, cobalt `#234deb`, orange `#ff6026`, Arial. Every page links Home and Download (`TestSiteNav`).

## Homepage and playground

`index.html` and `playground/index.html` were generated once from the approved previews by `previews/v24-integrate.py` (outside this module) and are now maintained here. Each homepage section keeps its own CSS prefix (`#atlas`, `#sync .v22s-*`, `#publish .e22p-*`, `#console .eck-*`), each experiment its own (`#pg-routes`, `#pg-outage`, ...).

The homepage keeps the visitor's demo choices (city, offline edge, file version, share members, publish switches, reduced motion, scroll position) in `sessionStorage` under `eridian.home`. The playground's Home links (`data-home`) set `back`, so returning shows the homepage as it was left and puts focus back on Open Playground. Nothing is sent anywhere.
## Content

The pages explain what Eridian does and how to use it: syncing folders between servers, choosing which servers keep replicas, publishing a share as a separate explicit step, and routing requests through lookups to edges. Commands use the `eridian` CLI, `ERIDIAN_*` environment variables, `/etc/eridian/eridian.json`, `/var/lib/eridian`, `/srv/eridian`, the `eridian` service and `eridian_*` MCP tools. Format identifiers such as `eridian.config/v1` are compatibility contracts and are shown verbatim; nothing else may use another product name (`TestProductName`).

## Integration

- **Screenshots.** The product page shows the `primary` image of each slot in `screens/manifest.json` (`fleet`, `placement`, `delivery`, `route-test`) as static HTML, with the manifest's alt text, size and caption. `screens/index.html` shows all of them. Nothing is fetched at run time, so the pages also work from `file://`. When the manifest changes, update both pages; `go test ./site/` fails until they match.
- **Screenshots.** The homepage console tours show files from `screens/` (never inlined data) with the size and alt text of `screens/manifest.json`. `screens/index.html` shows all of them. Nothing is fetched at run time. When the manifest changes, update both pages; `go test ./site/` fails until they match.
- **Zoom.** Each gallery thumbnail is `<a class="frame zoom" href="<png>"><img src="<png>" …></a>` inside a `[data-gallery]` element. Without JavaScript the link opens the image. With it, `site.js` opens a modal `<dialog>`: fit to screen or actual size (button or click on the image; the stage scrolls and takes keyboard focus), Previous/Next and the arrow keys within the group, Escape or Close returns focus to the thumbnail of the image last shown. The homepage tours have their own Zoom in button.
- **Tutorial.** `guide/manifest.json` lists the chapters (`{href, title, summary}`, relative to `guide/`); `site/guide/guide_test.go` checks that they resolve.
- Content pages may reuse `assets/site.css`. The main building blocks are `.wrap`, `.top` / `.nav` (`.nav-cta` for the Download button), `.card`, `.btn`, `.btn-line`, `.shots`, `.table-wrap` and `table.stack` (stacked on phones).
## Facts and verification

Each claim on the page that is taken from the code carries `data-src="<path>|<text>"`. `go test ./site/...` checks that:
Each claim on the homepage that is taken from the code carries `data-src="<path>|<text>"`. `go test ./site/...` checks that:

- every cited file still contains its text;
- local links resolve (with fragments, across all public pages), and the pages use no external resources other than their canonical address. Release files next to the download page (`download/<version>/…`, the signing key) are uploaded at release time and checked by `download/download_test.go`;
- the homepage has no direct package links (it sends visitors to `download/`);
- each `eridian <command>` shown is dispatched by `internal/cli/cli.go`;
- the status codes and the error message of the publish demo are written by `internal/routing/lookup.go`;
- the screenshots on the homepage and the gallery match `screens/manifest.json` and the PNG files, and every gallery thumbnail opens its own image;
- every page links Home and Download, the homepage hero offers the download, the playground has its seven experiments, and the state hand-off is wired;
- no page or script calls an API or controller, links to a private address, or shows a local path (`/home/YOU/` is the documented placeholder of the MCP client samples);
- every visible text uses the product name Eridian;
- every page that mentions MCP links to `guide/mcp.html`, and on that page (`site/guide/guide_test.go` `TestMCPExamples`) every `<pre data-tool>` argument block passes the tool's live input schema with the right read-only mark, every `<pre data-sample>` block equals its file in `docs/mcp-clients/`, the tool count is the registry's, and nothing secret-shaped appears. Use placeholder IDs and `https://eridian.example.net` only.

The demos are illustrations. Where they show real behaviour (307 redirect to an edge that holds the file, 404 for an unpublished address, fallback to one site) they follow `internal/routing/lookup.go`, `api/v1/placement.go` and `api/v1/service.go`; if that logic changes, update `assets/home.js` and `assets/playground.js`.
## Preview

    go run ./site/_tools/preview -site site -out dist/site/eridian-site-preview.html
    go test ./site/_tools/preview/

One HTML file with every page in an iframe `srcdoc`, CSS, JS and images inlined. Links between pages switch tabs; nothing is fetched (release files on the download page keep their public eridian.cloud address). The leading `_` keeps the tool out of `./...`; do not publish it.

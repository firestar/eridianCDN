package site

// Checks for the integrated site: the homepage's console tours and the
// screenshot gallery show captures listed in screens/manifest.json with the
// manifest's size and alt text, every gallery thumbnail opens its own
// full-size image, every public page has its eridian.cloud canonical address
// and the shared navigation, nothing on the site talks to a controller, and
// MCP is described only by the checked guide page (examples verified in
// site/guide/guide_test.go).

import (
	"encoding/json"
	"html"
	"image"
	_ "image/png"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// publicPages are the HTML pages published at eridian.cloud, with the
// canonical URL each must declare.
var publicPages = map[string]string{
	"index.html":            "https://eridian.cloud/",
	"playground/index.html": "https://eridian.cloud/playground/",
	"download/index.html":   "https://eridian.cloud/download/",
	"screens/index.html":    "https://eridian.cloud/screens/",
	"guide/index.html":      "https://eridian.cloud/guide/",
	"guide/your-site.html":  "https://eridian.cloud/guide/your-site.html",
	"guide/reference.html":  "https://eridian.cloud/guide/reference.html",
	"guide/mcp.html":        "https://eridian.cloud/guide/mcp.html",
}

// publicScripts are the scripts those pages load.
var publicScripts = []string{"assets/site.js", "assets/world.js", "assets/home.js", "assets/playground.js", "guide/guide.js", "download/download.js"}

type shot struct {
	ID, File, Slot, Alt, Caption string
	Width, Height                int
	Primary                      bool
}

func screens(t *testing.T) []shot {
	t.Helper()
	var doc struct {
		Schema string `json:"schema"`
		Slots  []string
		Shots  []shot
	}
	if err := json.Unmarshal([]byte(read(t, "screens/manifest.json")), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Schema != "eridian.screens/v1" || len(doc.Shots) == 0 {
		t.Fatalf("screens/manifest.json: schema %q, %d shots", doc.Schema, len(doc.Shots))
	}
	return doc.Shots
}

// thumbRE matches one zoomable thumbnail: a link to the full image wrapping
// the same image with its size and alt text.
var thumbRE = regexp.MustCompile(`<a class="frame(?: tall)? zoom" href="([^"]+)"><img src="([^"]+)" width="(\d+)" height="(\d+)" loading="lazy" alt="([^"]*)">`)

type thumb struct {
	href, src, alt string
	w, h           int
}

func thumbs(page string) []thumb {
	var out []thumb
	for _, m := range thumbRE.FindAllStringSubmatch(page, -1) {
		w, _ := strconv.Atoi(m[3])
		h, _ := strconv.Atoi(m[4])
		out = append(out, thumb{m[1], m[2], html.UnescapeString(m[5]), w, h})
	}
	return out
}

func checkThumb(t *testing.T, where string, th thumb, s shot, prefix string) {
	t.Helper()
	if th.href != prefix+s.File || th.src != prefix+s.File {
		t.Errorf("%s: %s: link %q / img %q, want %q for both", where, s.ID, th.href, th.src, prefix+s.File)
	}
	if th.w != s.Width || th.h != s.Height {
		t.Errorf("%s: %s: size %dx%d, manifest %dx%d", where, s.ID, th.w, th.h, s.Width, s.Height)
	}
	if th.alt != s.Alt || strings.TrimSpace(s.Alt) == "" {
		t.Errorf("%s: %s: alt text differs from the manifest (or is empty)", where, s.ID)
	}
}

// TestScreenshotFiles: every manifest image exists and is the size it claims.
func TestScreenshotFiles(t *testing.T) {
	for _, s := range screens(t) {
		f, err := os.Open(filepath.Join("screens", s.File))
		if err != nil {
			t.Errorf("%s: %v", s.ID, err)
			continue
		}
		cfg, _, err := image.DecodeConfig(f)
		f.Close()
		if err != nil {
			t.Errorf("%s: %v", s.ID, err)
			continue
		}
		if cfg.Width != s.Width || cfg.Height != s.Height {
			t.Errorf("%s: %s is %dx%d, manifest says %dx%d", s.ID, s.File, cfg.Width, cfg.Height, s.Width, s.Height)
		}
	}
}

// TestHomeScreenshots: the console tours on the homepage show real files from
// screens/ (never inlined data), each with the manifest's size and alt text,
// and every tour image is marked as a real screenshot.
func TestHomeScreenshots(t *testing.T) {
	page := read(t, "index.html")
	if strings.Contains(page, "data:image") {
		t.Error("index.html inlines an image; reference the file under screens/")
	}
	byFile := map[string]shot{}
	for _, s := range screens(t) {
		byFile[s.File] = s
	}
	imgRE := regexp.MustCompile(`<img src="([^"]+)" width="(\d+)" height="(\d+)"(?: loading="lazy")? alt="([^"]*)">`)
	imgs := imgRE.FindAllStringSubmatch(page, -1)
	if n := strings.Count(page, "<img "); n != len(imgs) || n < 4 {
		t.Fatalf("index.html: %d images, %d in the checked form (need at least 4)", n, len(imgs))
	}
	seen := map[string]bool{}
	for _, m := range imgs {
		file, ok := strings.CutPrefix(m[1], "screens/")
		s, known := byFile[file]
		if !ok || !known {
			t.Errorf("index.html: image %q is not in screens/manifest.json", m[1])
			continue
		}
		seen[file] = true
		w, _ := strconv.Atoi(m[2])
		h, _ := strconv.Atoi(m[3])
		if w != s.Width || h != s.Height {
			t.Errorf("index.html: %s: size %dx%d, manifest %dx%d", file, w, h, s.Width, s.Height)
		}
		if html.UnescapeString(m[4]) != s.Alt || strings.TrimSpace(s.Alt) == "" {
			t.Errorf("index.html: %s: alt text differs from the manifest (or is empty)", file)
		}
	}
	if n := strings.Count(page, "Real screenshot"); n != len(imgs) {
		t.Errorf("index.html: %d images, %d marked as real screenshots", len(imgs), n)
	}
	// One tour image per product area.
	slots := map[string]bool{}
	for file := range seen {
		slots[byFile[file].Slot] = true
	}
	for _, slot := range []string{"fleet", "placement", "route-test"} {
		if !slots[slot] {
			t.Errorf("index.html shows no %q screenshot", slot)
		}
	}
}

// TestGallery: screens/index.html shows every manifest image exactly once.
func TestGallery(t *testing.T) {
	page := read(t, "screens/index.html")
	got := map[string]thumb{}
	for _, th := range thumbs(page) {
		if _, dup := got[th.href]; dup {
			t.Errorf("gallery shows %s twice", th.href)
		}
		got[th.href] = th
	}
	all := screens(t)
	for _, s := range all {
		th, ok := got[s.File]
		if !ok {
			t.Errorf("gallery is missing %s", s.File)
			continue
		}
		checkThumb(t, "screens/index.html", th, s, "")
	}
	if len(got) != len(all) {
		t.Errorf("gallery shows %d images, manifest lists %d", len(got), len(all))
	}
	if n := strings.Count(page, "<figcaption>"); n != len(all) {
		t.Errorf("gallery has %d captions for %d images", n, len(all))
	}
	if !strings.Contains(read(t, "index.html"), `href="screens/index.html"`) {
		t.Error("index.html does not link to the gallery")
	}
}

// TestZoomWired: the gallery loads site.js, whose viewer handles a.zoom
// inside a [data-gallery] group with a modal dialog.
func TestZoomWired(t *testing.T) {
	js := read(t, filepath.Join("assets", "site.js"))
	for _, want := range []string{`querySelectorAll("a.zoom")`, "showModal", `closest("[data-gallery]")`, `"ArrowLeft"`, `"ArrowRight"`, "aria-pressed", "opener.focus()"} {
		if !strings.Contains(js, want) {
			t.Errorf("site.js viewer lacks %s", want)
		}
	}
	page := read(t, "screens/index.html")
	if !strings.Contains(page, `<script src="../assets/site.js" defer></script>`) {
		t.Error("screens/index.html does not load ../assets/site.js")
	}
	if !strings.Contains(page, "data-gallery=") {
		t.Error("screens/index.html: thumbnails are not inside a data-gallery group")
	}
	if n, z := len(thumbs(page)), strings.Count(page, `class="zoom-hint"`); n == 0 || n != z {
		t.Errorf("screens/index.html: %d thumbnails, %d Enlarge labels", n, z)
	}
}

// TestCanonical: each public page names its own eridian.cloud address once.
func TestCanonical(t *testing.T) {
	re := regexp.MustCompile(`<link rel="canonical" href="([^"]+)">`)
	for p, want := range publicPages {
		ms := re.FindAllStringSubmatch(read(t, filepath.FromSlash(p)), -1)
		if len(ms) != 1 || ms[0][1] != want {
			t.Errorf("%s: canonical %v, want exactly %q", p, ms, want)
		}
	}
}

// linkTarget resolves a local href on page p to a site-relative file; a link
// to a directory ("../", "./", "../guide/") means its index.html.
func linkTarget(p, href string) (target, frag string) {
	file, frag, _ := strings.Cut(href, "#")
	if file == "" {
		return p, frag
	}
	target = path.Clean(path.Join(path.Dir(p), file))
	if strings.HasSuffix(file, "/") {
		target = path.Join(target, "index.html")
	}
	return target, frag
}

// anchorID is the id a fragment needs in its page. The playground's
// addresses #play/<experiment> are routes of assets/playground.js, each
// showing the screen pg-screen-<experiment>.
func anchorID(frag string) string {
	if x, ok := strings.CutPrefix(frag, "play/"); ok {
		return "pg-screen-" + x
	}
	return frag
}

var (
	hrefRE = regexp.MustCompile(`\shref="([^"]+)"`)
	idsRE  = regexp.MustCompile(`id="([^"]+)"`)
	// releaseFileRE matches the files a release uploads next to the download
	// page (download/<version>/<file> and the signing key). They are not in
	// the source tree; site/download/download_test.go checks those links.
	releaseFileRE = regexp.MustCompile(`^download/(?:[0-9]+\.[0-9]+\.[0-9]+/[^/]+|[^/]+\.(?:pub|pem))$`)
)

// TestPageLinks: links between public pages resolve, including fragments.
func TestPageLinks(t *testing.T) {
	for p := range publicPages {
		for _, m := range hrefRE.FindAllStringSubmatch(read(t, filepath.FromSlash(p)), -1) {
			u := m[1]
			if strings.Contains(u, "://") {
				continue // canonical; external links are rejected elsewhere
			}
			target, frag := linkTarget(p, u)
			if strings.HasPrefix(target, "..") {
				t.Errorf("%s: link %q leaves the site", p, u)
				continue
			}
			if releaseFileRE.MatchString(target) {
				continue
			}
			if _, err := os.Stat(filepath.FromSlash(target)); err != nil {
				t.Errorf("%s: broken link %q", p, u)
				continue
			}
			if frag != "" && strings.HasSuffix(target, ".html") {
				found := false
				for _, id := range idsRE.FindAllStringSubmatch(read(t, filepath.FromSlash(target)), -1) {
					found = found || id[1] == anchorID(frag)
				}
				if !found {
					t.Errorf("%s: link %q: no id %q in %s", p, u, frag, target)
				}
			}
		}
	}
}

// TestSiteNav: every public page links to the homepage and to the download
// page, the homepage offers the download in its hero and opens the
// playground, and the playground's way back is marked so the homepage can
// restore the visitor's demo state (assets/home.js, assets/playground.js).
func TestSiteNav(t *testing.T) {
	for p := range publicPages {
		links := map[string]bool{}
		for _, m := range hrefRE.FindAllStringSubmatch(read(t, filepath.FromSlash(p)), -1) {
			if strings.Contains(m[1], "://") {
				continue
			}
			target, _ := linkTarget(p, m[1])
			links[target] = true
		}
		for _, want := range []string{"index.html", "download/index.html"} {
			if want != p && !links[want] {
				t.Errorf("%s: no link to %s", p, want)
			}
		}
	}
	home := read(t, "index.html")
	if !regexp.MustCompile(`(?s)<p class="hero-cta">.*?href="download/index\.html"`).MatchString(home) {
		t.Error("index.html: no Download call to action in the hero")
	}
	if !strings.Contains(home, `<a id="open-pg" href="playground/index.html">`) {
		t.Error("index.html: no Open Playground link")
	}
	pg := read(t, "playground/index.html")
	if !strings.Contains(pg, `href="../index.html" data-home`) {
		t.Error("playground/index.html: the Home link is not marked data-home")
	}
	if n := strings.Count(pg, `class="pg-screen"`); n != 8 {
		t.Errorf("playground/index.html: %d experiments, want 8", n)
	}
	for file, wants := range map[string][]string{
		"assets/home.js":       {`"eridian.home"`, "sessionStorage", "home.state.back"},
		"assets/playground.js": {`"eridian.home"`, "sessionStorage", "[data-home]", "back:true"},
	} {
		js := strings.ReplaceAll(read(t, filepath.FromSlash(file)), "'", `"`)
		for _, want := range wants {
			if !strings.Contains(js, want) {
				t.Errorf("%s: state hand-off lacks %s", file, want)
			}
		}
	}
}

// TestIndependentAndPublic: the public pages never call a controller or any
// API, link to loopback or private hosts, or show local paths, and every page
// that mentions MCP links to the verified guide page (guide/mcp.html), which
// is the only place MCP setup and examples are described.
func TestIndependentAndPublic(t *testing.T) {
	files := append([]string{"screens/manifest.json", "guide/manifest.json", "guide/EVIDENCE.md"}, publicScripts...)
	for p := range publicPages {
		files = append(files, p)
	}
	mcp := regexp.MustCompile(`\bMCP\b|(?i:model context protocol)`)
	for _, f := range files {
		body := read(t, filepath.FromSlash(f))
		if strings.HasSuffix(f, ".html") && f != "guide/mcp.html" && mcp.MatchString(body) {
			linked := false
			for _, m := range hrefRE.FindAllStringSubmatch(body, -1) {
				target, _ := linkTarget(f, m[1])
				linked = linked || (!strings.Contains(m[1], "://") && target == "guide/mcp.html")
			}
			if !linked {
				t.Errorf("%s mentions MCP without linking to the verified page guide/mcp.html", f)
			}
		}
		// "/home/YOU/" is the documented placeholder in the shipped MCP
		// client samples, not somebody's real home directory.
		clean := strings.ReplaceAll(body, "/home/YOU/", "")
		for _, bad := range []string{"/home/", "/Users/", `C:\Users`} {
			if strings.Contains(clean, bad) {
				t.Errorf("%s contains a local path (%s)", f, bad)
			}
		}
		if strings.HasSuffix(f, ".js") {
			for _, bad := range []string{"fetch(", "XMLHttpRequest", "WebSocket", "EventSource", "sendBeacon", "/api/"} {
				if strings.Contains(body, bad) {
					t.Errorf("%s uses %s: the public site must not depend on a controller", f, bad)
				}
			}
		}
		if strings.HasSuffix(f, ".html") {
			if m := regexp.MustCompile(`(?:href|src)="https?://(?:127\.|localhost|10\.|192\.168\.)[^"]*"`).FindString(body); m != "" {
				t.Errorf("%s links to a private host: %s", f, m)
			}
		}
	}
}

// TestProductName: everything a visitor can read names the software
// Eridian. The retired name is spelled in pieces so this file does not
// contain it.
func TestProductName(t *testing.T) {
	files := append([]string{"screens/manifest.json", "guide/manifest.json", "guide/EVIDENCE.md"}, publicScripts...)
	for p := range publicPages {
		files = append(files, p)
	}
	other := regexp.MustCompile(`(?i)m` + `eridian`)
	for _, f := range files {
		body := read(t, filepath.FromSlash(f))
		for _, loc := range other.FindAllStringIndex(body, -1) {
			from, to := max(loc[0]-30, 0), min(loc[1]+30, len(body))
			t.Errorf("%s: %q: use the product name Eridian", f, body[from:to])
		}
	}
}

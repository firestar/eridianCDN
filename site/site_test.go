// Package site checks the static Eridian site (homepage site/index.html,
// playground, screenshots, guide, download): every fact the homepage cites
// must still be in the source it names, local links must resolve, and the
// pages must work without a controller. More checks: gallery_test.go. The
// site itself has no Go code.
package site

import (
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestCitedFactsExist: data-src="<module path>|<token>" must name a file
// whose text contains token.
func TestCitedFactsExist(t *testing.T) {
	page := read(t, "index.html")
	re := regexp.MustCompile(`data-src="([^"]+)"`)
	ms := re.FindAllStringSubmatch(page, -1)
	if len(ms) < 10 {
		t.Fatalf("only %d cited facts; the walkthrough should cite its sources", len(ms))
	}
	for _, m := range ms {
		ref := html.UnescapeString(m[1])
		file, token, ok := strings.Cut(ref, "|")
		if !ok || token == "" {
			t.Errorf("data-src %q: want path|token", ref)
			continue
		}
		body, err := os.ReadFile(filepath.Join("..", filepath.FromSlash(file)))
		if err != nil {
			t.Errorf("data-src %q: %v", ref, err)
			continue
		}
		if !strings.Contains(string(body), token) {
			t.Errorf("data-src %q: %s no longer contains %q", ref, file, token)
		}
	}
}

// TestLocalLinks: local href/src targets exist, including the screenshot
// gallery and the guide (fragments into other pages: TestPageLinks).
func TestLocalLinks(t *testing.T) {
	page := read(t, "index.html")
	re := regexp.MustCompile(`\s(?:href|src)="([^"#]+)(?:#[^"]*)?"`)
	for _, m := range re.FindAllStringSubmatch(page, -1) {
		u := m[1]
		switch {
		case strings.HasPrefix(u, "https://eridian.cloud/"):
			continue
		case strings.Contains(u, "://"), strings.HasPrefix(u, "//"):
			t.Errorf("external reference %q: the site must work offline", u)
			continue
		}
		if _, err := os.Stat(filepath.FromSlash(u)); err != nil {
			t.Errorf("broken local reference %q", u)
		}
	}
	for _, id := range regexp.MustCompile(`href="#([^"]+)"`).FindAllStringSubmatch(page, -1) {
		if !strings.Contains(page, `id="`+id[1]+`"`) {
			t.Errorf("anchor #%s has no target", id[1])
		}
	}
}

// TestDownloadsViaDownloadPage: packages are published on the download page
// (site/download/, checked by its own test). The homepage and the playground
// send visitors there and never link to a package file themselves.
func TestDownloadsViaDownloadPage(t *testing.T) {
	re := regexp.MustCompile(`href="[^"]*\.(?:deb|rpm|msi|exe|zip|tar\.gz)"`)
	for p, link := range map[string]string{"index.html": "download/index.html", "playground/index.html": "../download/index.html"} {
		page := read(t, filepath.FromSlash(p))
		if m := re.FindString(page); m != "" {
			t.Errorf("%s: direct download link %s: link to the download page instead", p, m)
		}
		if !strings.Contains(page, `href="`+link+`"`) {
			t.Errorf("%s: no link to %s", p, link)
		}
	}
}

// TestCommandsExist: every `eridian <cmd>` on the homepage (inline code or a
// "$ eridian ..." terminal line) is a command the CLI dispatches. The full
// command table is on guide/reference.html and is checked by
// site/guide/guide_test.go.
func TestCommandsExist(t *testing.T) {
	page := read(t, "index.html")
	cli := read(t, filepath.Join("..", "internal", "cli", "cli.go"))
	re := regexp.MustCompile(`(?:<code>|<b>\$</b> )eridian ([a-z-]+)`)
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(page, -1) {
		seen[m[1]] = true
	}
	if len(seen) == 0 {
		t.Fatal("no commands shown")
	}
	for c := range seen {
		if !strings.Contains(cli, `case "`+c+`"`) && !strings.Contains(cli, `case "`+c+`",`) {
			t.Errorf("eridian %s: not dispatched by internal/cli/cli.go", c)
		}
	}
}

// TestDemoStatuses: the answers the homepage's publish demo shows are ones
// the lookup really writes.
func TestDemoStatuses(t *testing.T) {
	lookup := read(t, filepath.Join("..", "internal", "routing", "lookup.go"))
	js := read(t, filepath.Join("assets", "home.js"))
	for shown, name := range map[string]string{
		"A lookup answers 307": "StatusTemporaryRedirect", "404 Not Found": "StatusNotFound",
	} {
		if !strings.Contains(js, shown) {
			t.Errorf("home.js no longer shows %q", shown)
		}
		if !strings.Contains(lookup, "http."+name) {
			t.Errorf("%s (%s) not written by internal/routing/lookup.go", shown, name)
		}
	}
	const msg = "no zone route for this host and path"
	if !strings.Contains(js, msg) || !strings.Contains(lookup, msg) {
		t.Errorf("%q must be shown by home.js and written by lookup.go", msg)
	}
}

// TestHomeDesignSystem: the homepage is built on the shared stylesheet and
// drawing parts (README, "Design system"), every demo control is present,
// and each drawing has a text alternative.
func TestHomeDesignSystem(t *testing.T) {
	page := read(t, "index.html")
	for _, want := range []string{
		`<link rel="stylesheet" href="assets/ui.css">`,
		`<script src="assets/world.js" defer></script>`,
		`id="place"`, `id="play"`, `id="toggle"`, `id="still-mode"`, `id="republish"`,
		`id="v22s-change"`, `id="v22s-set"`, `id="v22s-rows"`, `id="v22s-delta"`,
		`data-e22p-switch="atlas"`, `data-e22p-switch="notes"`, `data-e22p-test="atlas"`, `data-e22p-test="notes"`, `data-e22p-result`,
		`data-eck-do="preview"`, `data-eck-do="approve"`, `data-eck-do="decline"`, `data-eck-do="reset"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html lacks %s", want)
		}
	}
	if i, j := strings.Index(page, `src="assets/world.js"`), strings.Index(page, `src="assets/home.js"`); i < 0 || j < i {
		t.Error("index.html must load assets/world.js before assets/home.js")
	}
	for what, n := range map[string]int{`role="tab"`: 3, `class="eck-step"`: 9, `class="eck-zoom"`: 6, `data-eck-tool=`: 5} {
		if got := strings.Count(page, what); got != n {
			t.Errorf("index.html: %d of %s, want %d", got, what, n)
		}
	}
	drawings := regexp.MustCompile(`<svg[^>]*role="img"[^>]*>`).FindAllString(page, -1)
	if len(drawings) < 4 {
		t.Errorf("index.html: %d named drawings, want the delivery world, the sync scene, the file preview and the harbours", len(drawings))
	}
	for _, tag := range drawings {
		if !strings.Contains(tag, "aria-label") {
			t.Errorf("drawing without a text alternative: %s", tag)
		}
	}
	world := read(t, filepath.Join("assets", "world.js"))
	js := read(t, filepath.Join("assets", "home.js"))
	for _, part := range []string{"server", "boat", "visitor", "harbour", "label"} {
		if !strings.Contains(world, "function "+part+"(") || !strings.Contains(js, "."+part+"(") {
			t.Errorf("drawing part %s must be defined in world.js and used by home.js", part)
		}
	}
	css := read(t, filepath.Join("assets", "ui.css"))
	for _, rule := range []string{":root{", ".top{", ".nav{", ".btn{", ".panel{", ".tbl{", ".note{", ".foot{", ".w-scene{", "prefers-reduced-motion"} {
		if !strings.Contains(css, rule) {
			t.Errorf("ui.css lacks %s", rule)
		}
	}
	if regexp.MustCompile(`url\(["']?https?:|@import|@font-face`).MatchString(css + read(t, filepath.Join("assets", "home.css"))) {
		t.Error("stylesheets must not load fonts or other files from elsewhere")
	}
}

// TestHomePlaygroundStrip: the homepage offers the playground's eight
// experiments, each linked to its own experiment, and the shared header, footer
// and homepage carry no version number (the release script does not update
// them; console screenshots' alt texts may quote what they show).
func TestHomePlaygroundStrip(t *testing.T) {
	page := read(t, "index.html")
	strip := regexp.MustCompile(`(?s)<ol class="exps"[^>]*>(.*?)</ol>`).FindStringSubmatch(page)
	if strip == nil {
		t.Fatal("index.html: no playground strip (ol.exps)")
	}
	links := regexp.MustCompile(`<li><a href="playground/index\.html#play/([a-z]+)">`).FindAllStringSubmatch(strip[1], -1)
	if len(links) != 8 {
		t.Errorf("playground strip: %d experiments linked to the playground, want 8", len(links))
	}
	for _, l := range links {
		if !strings.Contains(read(t, filepath.Join("playground", "index.html")), `id="`+anchorID("play/"+l[1])+`"`) {
			t.Errorf("playground strip links to experiment %q, which the playground does not offer", l[1])
		}
	}
	pg := read(t, filepath.Join("assets", "playground.js")) + read(t, filepath.Join("playground", "index.html"))
	for _, m := range regexp.MustCompile(`<b>([^<]+)</b><span class="do">([^<]+)</span>`).FindAllStringSubmatch(strip[1], -1) {
		if !strings.Contains(pg, m[1]) || !strings.Contains(pg, m[2]) {
			t.Errorf("playground strip: %q / %q is not what the playground calls it", m[1], m[2])
		}
	}
	text := regexp.MustCompile(`\salt="[^"]*"`).ReplaceAllString(page, "")
	if m := regexp.MustCompile(`\b\d+\.\d+\.\d+\b`).FindString(text); m != "" {
		t.Errorf("index.html mentions version %s; only download/ and guide/index.html are updated at release", m)
	}
}

// TestPlaygroundDesignSystem: the playground is built on the shared stylesheet
// and drawing parts, keeps every control of its eight experiments under the
// ID the script (and the homepage's links) use, and each drawing has a text
// alternative.
func TestPlaygroundDesignSystem(t *testing.T) {
	page := read(t, filepath.Join("playground", "index.html"))
	js := read(t, filepath.Join("assets", "playground.js"))
	for _, want := range []string{
		`<link rel="stylesheet" href="../assets/ui.css">`,
		`<header class="top">`, `<footer class="foot">`, `aria-current="page">Playground</a>`,
		`id="pg-select"`, `id="pg-count"`, `id="pg-heading"`, `id="pg-next"`, `id="pg-motion"`,
		`id="pgr-burst"`, `id="pgr-focus"`, `id="pgr-next"`, `id="pgr-all"`, `id="pgr-reset"`, `id="pgr-edges"`, `id="pgr-status"`,
		`data-pgo-switch="sfo"`, `data-pgo-switch="lax"`, `data-pgo-act="send"`, `data-pgo-act="reset"`, `id="pgo-result"`,
		`id="pgconflict-val-osl"`, `id="pgconflict-val-lis"`, `id="pgconflict-save-osl"`, `id="pgconflict-save-lis"`, `id="pgconflict-sync"`,
		`id="pgconflict-res"`, `id="pgconflict-resolve"`, `id="pgconflict-ver"`, `id="pgconflict-restore"`, `id="pgconflict-reset"`, `id="pgconflict-status"`,
		`id="pgc-mode"`, `id="pgc-path"`, `id="pgc-scope"`, `id="pgc-send"`, `id="pgc-edit"`, `id="pgc-purge"`, `id="pgc-reset"`, `id="pgc-text"`,
		`id="pgrollout-plan"`, `id="pgrollout-mode"`, `id="pgrollout-fault"`, `id="pgrollout-max"`, `id="pgrollout-go"`, `id="pgrollout-back"`, `id="pgrollout-reset"`, `id="pgrollout-status"`,
		`id="pg-storage-fleet"`, `id="pg-storage-sites"`, `id="pg-storage-copies"`, `id="pg-storage-size"`, `id="pg-storage-reset"`, `id="pg-storage-canvas"`, `id="pg-storage-result"`,
		`id="pgrc-pick"`, `id="pgrc-toggle"`, `id="pgrc-edit"`, `id="pgrc-reset"`, `id="pgrc-status"`,
		`data-pgdns-switch="ns1"`, `data-pgdns-switch="ns2"`, `data-pgdns-switch="ctl"`, `id="pgdns-q"`, `id="pgdns-first"`, `id="pgdns-ask"`,
		`id="pgdns-to"`, `id="pgdns-preview"`, `id="pgdns-apply"`, `id="pgdns-undo"`, `id="pgdns-reset"`, `id="pgdns-status"`, `id="pgdns-answer"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("playground/index.html lacks %s", want)
		}
	}
	if i, j := strings.Index(page, `src="../assets/world.js"`), strings.Index(page, `src="../assets/playground.js"`); i < 0 || j < i {
		t.Error("playground/index.html must load ../assets/world.js before ../assets/playground.js")
	}
	for _, id := range []string{"routes", "outage", "conflict", "cache", "rollout", "storage", "reconnect", "dns"} {
		if !strings.Contains(page, `id="pg-screen-`+id+`"`) || !strings.Contains(page, `<section id="pg-`+id+`"`) {
			t.Errorf("playground/index.html: experiment %s is missing", id)
		}
		// The homepage and the experiment list link to #play/<id>.
		if !strings.Contains(js, `"`+id+`"`) {
			t.Errorf("playground.js does not route #play/%s", id)
		}
	}
	if !strings.Contains(js, `'#play/'+id`) {
		t.Error("playground.js no longer opens an experiment from the #play/<id> fragment")
	}
	drawings := regexp.MustCompile(`<(?:svg|canvas)[^>]*role="img"[^>]*>`).FindAllString(page, -1)
	if len(drawings) != 8 {
		t.Errorf("playground/index.html: %d drawings, want one per experiment", len(drawings))
	}
	for _, tag := range drawings {
		if !strings.Contains(tag, "aria-label") {
			t.Errorf("drawing without a text alternative: %s", tag)
		}
	}
	for _, part := range []string{"server", "island", "house", "boat", "visitor", "crate", "signpost", "lighthouse", "bird", "buoy", "label"} {
		if !strings.Contains(js, "W."+part+"(") {
			t.Errorf("playground.js does not use the shared drawing part %s", part)
		}
	}
	if regexp.MustCompile(`url\(["']?https?:|@import|@font-face`).MatchString(read(t, filepath.Join("assets", "playground.css"))) {
		t.Error("playground.css must not load fonts or other files from elsewhere")
	}
	if m := regexp.MustCompile(`\b\d+\.\d+\.\d+\b`).FindString(page); m != "" {
		t.Errorf("playground/index.html mentions version %s", m)
	}
}

// TestHomePublishPoints: the publish section lists its points in order,
// each with a cited source, and the one about protection and delivery
// settings sends readers to the guide, which states the limits
// (site/guide/guide_test.go TestEdgeFeatures).
func TestHomePublishPoints(t *testing.T) {
	page := read(t, "index.html")
	list := regexp.MustCompile(`(?s)<ul class="e22p-points">(.*?)</ul>`).FindStringSubmatch(page)
	if list == nil {
		t.Fatal("index.html: no list of points in the publish section")
	}
	items := regexp.MustCompile(`<li data-src="[^"]+"><b aria-hidden="true">(\d)</b><span><strong>`).FindAllStringSubmatch(list[1], -1)
	if len(items) != 4 || strings.Count(list[1], "<li") != len(items) {
		t.Fatalf("publish section: %d points in the checked form, want 4", len(items))
	}
	for i, it := range items {
		if it[1] != string(rune('1'+i)) {
			t.Errorf("point %d is numbered %s", i+1, it[1])
		}
	}
	for _, want := range []string{"signed links", "addresses and countries", "access log", `href="guide/index.html#edge"`} {
		if !strings.Contains(list[1], want) {
			t.Errorf("publish section: the points lack %s", want)
		}
	}
}

// homeUses are the uses of the homepage section "What people put behind
// it", in page order, each with its section of guide/your-site.html ("" for
// the use that is not released, see TestHomeUses).
var homeUses = []struct{ id, name, guide string }{
	{"img", "Image hosting", "images"},
	{"assets", "Site files", "site-files"},
	{"dl", "Downloads", "downloads"},
	{"priv", "Private files", "private-files"},
	{"site", "Whole site", ""},
}

// TestHomeSections: the numbered sections come in order, and the page rail
// links each one under the same number.
func TestHomeSections(t *testing.T) {
	page := read(t, "index.html")
	var got []string
	for _, m := range regexp.MustCompile(`(?s)<section id="([a-z]+)" class="sec"[^>]*>.*?<p class="sec-n">(\d\d)</p>`).FindAllStringSubmatch(page, -1) {
		got = append(got, m[2]+" "+m[1])
	}
	want := []string{"01 sync", "02 publish", "03 uses", "04 dns", "05 console"}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("numbered sections %v, want %v", got, want)
	}
	rail := regexp.MustCompile(`(?s)<nav class="rail"[^>]*>(.*?)</nav>`).FindStringSubmatch(page)
	if rail == nil {
		t.Fatal("index.html: no page rail (nav.rail)")
	}
	got = nil
	for _, m := range regexp.MustCompile(`<a href="#([a-z]+)"><b>(\d\d)</b>`).FindAllStringSubmatch(rail[1], -1) {
		got = append(got, m[2]+" "+m[1])
	}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("page rail %v, want %v", got, want)
	}
}

// TestHomeUses: the section "What people put behind it" offers its uses as
// buttons, each with a recipe (title, one sentence, four points, a caption
// and a sample) that is in the page itself, so it reads without JavaScript.
// Every claim of a released use cites a source (TestCitedFactsExist checks
// the text) and each recipe links its section of the guide. The samples show
// what the product really uses: the signed link has the parameters of
// internal/urlsign, hosts are example names, and no version number appears.
//
// The fifth use, "Whole site", is site delivery (contract v51). The section's
// data-site-mode says whether it is offered. While "off" it is hidden by
// home.css and skipped by home.js, and its claims carry data-src-pending,
// which nothing checks. Turning it "on" needs every one of them as a checked
// data-src and a guide section for the recipe.
func TestHomeUses(t *testing.T) {
	page := read(t, "index.html")
	sec := regexp.MustCompile(`(?s)<section id="uses" class="sec"[^>]*>.*?</section>`).FindString(page)
	if sec == "" {
		t.Fatal("index.html: no uses section (section#uses)")
	}
	if i, j, k := strings.Index(page, `<section id="publish"`), strings.Index(page, `<section id="uses"`), strings.Index(page, `<section id="dns"`); i < 0 || j < i || k < j {
		t.Error("the uses section must stand between the publish and the DNS section")
	}
	mode := regexp.MustCompile(`<section id="uses"[^>]* data-site-mode="([^"]*)"`).FindStringSubmatch(sec)
	if mode == nil || (mode[1] != "off" && mode[1] != "on") {
		t.Fatalf("section#uses needs data-site-mode=\"off\" or \"on\", got %v", mode)
	}
	siteOn := mode[1] == "on"
	for _, want := range []string{`<p class="sec-n">03</p>`, `id="huse-panel" aria-live="polite"`, "Served as stored: no resizing or converting"} {
		if !strings.Contains(sec, want) {
			t.Errorf("uses section lacks %s", want)
		}
	}

	// The buttons, in order.
	btns := regexp.MustCompile(`<li data-huse="([a-z]+)"><button type="button" class="huse-pick" data-huse-pick="([a-z]+)" aria-pressed="false" aria-controls="huse-panel" disabled><svg [^>]*aria-hidden="true">.*?</svg><span class="n">(\d\d)</span><b>([^<]+)</b><span class="do">[^<]+</span></button></li>`).FindAllStringSubmatch(sec, -1)
	if len(btns) != len(homeUses) || strings.Count(sec, "<button") != len(homeUses) {
		t.Fatalf("uses section: %d buttons in the checked form, want %d", len(btns), len(homeUses))
	}
	for i, b := range btns {
		u := homeUses[i]
		if b[1] != u.id || b[2] != u.id || b[4] != u.name || b[3] != "0"+string(rune('1'+i)) {
			t.Errorf("button %d is %s %q numbered %s, want %s %q", i+1, b[2], b[4], b[3], u.id, u.name)
		}
	}

	// One recipe per use.
	guide := read(t, filepath.Join("guide", "your-site.html"))
	starts := regexp.MustCompile(`<div class="huse-recipe" id="uses/([a-z]+)" data-huse="([a-z]+)">`).FindAllStringSubmatchIndex(sec, -1)
	if len(starts) != len(homeUses) {
		t.Fatalf("uses section: %d recipes, want %d", len(starts), len(homeUses))
	}
	claimRE := regexp.MustCompile(`<(?:p class="huse-say"|li|p class="fine")( data-src="[^"]+"| data-src-pending="[^"]+")?>`)
	for i, s := range starts {
		u, end := homeUses[i], len(sec)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		r := sec[s[0]:end]
		if id := sec[s[2]:s[3]]; id != u.id || sec[s[4]:s[5]] != u.id {
			t.Errorf("recipe %d is %q, want %q", i+1, id, u.id)
			continue
		}
		for what, n := range map[string]int{"<h3>": 1, `<p class="huse-say"`: 1, "<li": 4, `<p class="huse-cap">`: 1, "<pre": 1, `<a class="btn" href="guide/your-site.html`: 1} {
			if got := strings.Count(r, what); got != n {
				t.Errorf("recipe %s: %d of %s, want %d", u.id, got, what, n)
			}
		}
		live := u.id != "site" || siteOn
		for _, c := range claimRE.FindAllStringSubmatch(r, -1) {
			switch {
			case c[1] == "":
				t.Errorf("recipe %s: a claim cites no source: %s", u.id, c[0])
			case live && strings.HasPrefix(c[1], " data-src-pending"):
				t.Errorf("recipe %s is offered, so its claims need a checked data-src: %s", u.id, c[0])
			}
		}
		link := regexp.MustCompile(`<a class="btn" href="guide/your-site\.html(?:#([a-z-]+))?">Read the five minute guide<span class="sr-only">`).FindStringSubmatch(r)
		switch {
		case link == nil:
			t.Errorf("recipe %s: no guide button in the checked form", u.id)
		case live && (link[1] == "" || !strings.Contains(guide, `<h2 id="`+link[1]+`">`)):
			t.Errorf("recipe %s: the guide button must open its section of guide/your-site.html, got %q", u.id, link[1])
		case u.guide != "" && link[1] != u.guide:
			t.Errorf("recipe %s links guide section %q, want %q", u.id, link[1], u.guide)
		}
		for _, h := range regexp.MustCompile(`https://([a-z0-9.-]+)`).FindAllStringSubmatch(r, -1) {
			if h[1] != "example.com" && !strings.HasSuffix(h[1], ".example.com") {
				t.Errorf("recipe %s names the host %s: use example.com names", u.id, h[1])
			}
		}
	}

	// The signed link shown is the shape the edges check.
	sign := read(t, filepath.Join("..", "internal", "urlsign", "urlsign.go"))
	for _, p := range []string{"eri_exp", "eri_sig"} {
		if !strings.Contains(sec, "<i>"+p+"</i>=") || !strings.Contains(guide, p+"=") {
			t.Errorf("the signed link sample (homepage and guide) must show the parameter %s", p)
		}
		if !strings.Contains(sign, `"`+p+`"`) {
			t.Errorf("internal/urlsign/urlsign.go no longer names the parameter %s: update the samples", p)
		}
	}
	if n := strings.Count(guide, "eri_sig="); n != 1 {
		t.Errorf("guide/your-site.html shows the signed link %d times, want once", n)
	}

	// The switch: one attribute, honoured by the stylesheet and the script.
	css, js := read(t, filepath.Join("assets", "home.css")), read(t, filepath.Join("assets", "home.js"))
	for _, rule := range []string{`#uses[data-site-mode="off"] [data-huse="site"]{display:none}`, `#uses[data-site-mode="off"] .huse-grid{grid-template-columns:repeat(4,`} {
		if !strings.Contains(css, rule) {
			t.Errorf("home.css lacks %s", rule)
		}
	}
	for _, want := range []string{"getAttribute('data-site-mode')==='on'", "'#uses/'+id", "home.save({use:id})"} {
		if !strings.Contains(js, want) {
			t.Errorf("home.js lacks %s", want)
		}
	}
	if siteOn && strings.Contains(page, "data-src-pending") {
		t.Error("site mode is on, but claims still carry data-src-pending")
	}

	// The guide covers the four released uses, and the tutorial lists it.
	for _, u := range homeUses {
		if u.guide != "" && !strings.Contains(guide, `<li><a href="#`+u.guide+`">`) {
			t.Errorf("guide/your-site.html: contents list lacks #%s", u.guide)
		}
	}
	if !strings.Contains(read(t, filepath.Join("guide", "manifest.json")), `"href": "your-site.html"`) {
		t.Error("guide/manifest.json does not list your-site.html")
	}
}

// TestHomeDNS: the DNS section says what hosted DNS does, cites a source for
// each point and each limit, states the limits the product has, and links
// the playground's nameserver experiment.
func TestHomeDNS(t *testing.T) {
	page := read(t, "index.html")
	sec := regexp.MustCompile(`(?s)<section id="dns".*?</section>`).FindString(page)
	if sec == "" {
		t.Fatal("index.html: no DNS section (section#dns)")
	}
	if !strings.Contains(page, `href="#dns"`) {
		t.Error("the page rail does not link the DNS section")
	}
	for _, list := range []string{`(?s)<ul class="hdns-points">(.*?)</ul>`, `(?s)<div class="hdns-limits note warn">.*?<ul>(.*?)</ul>`} {
		m := regexp.MustCompile(list).FindStringSubmatch(sec)
		if m == nil {
			t.Fatalf("DNS section: no list %s", list)
		}
		if n, cited := strings.Count(m[1], "<li"), strings.Count(m[1], `<li data-src="`); n < 4 || n != cited {
			t.Errorf("DNS section: %d items, %d with a cited source; want at least 4, all cited", n, cited)
		}
	}
	for _, want := range []string{"No DNSSEC signing", "No DDoS protection", "at least two nameservers", "at your registrar yourself",
		"Servers on 1.2.x and Windows servers cannot be nameservers yet", "No secondary nameservers", `href="playground/index.html#play/dns"`} {
		if !strings.Contains(sec, want) {
			t.Errorf("DNS section lacks %q", want)
		}
	}
	// The limits the section states are the product's.
	notes := read(t, filepath.Join("..", "docs", "release", "notes-1.4.1.md"))
	if !strings.Contains(notes, "cannot be DNS nameservers") {
		t.Error("docs/release/notes-1.4.1.md no longer says Windows servers cannot be nameservers; update the DNS section")
	}
}

// TestDNSScenarioSources: the playground's nameserver experiment follows
// rules of the product (see the comment above it in playground.js). If one
// of these changes, update the experiment and this list.
func TestDNSScenarioSources(t *testing.T) {
	js := read(t, filepath.Join("assets", "playground.js"))
	for file, token := range map[string]string{
		"internal/nameserver/node.go":     "the stored copy answers at once, also when it",
		"internal/nameserver/answer.go":   "func (t *table) answer(resp *dns.Msg, qname string, qtype uint16, alias aliasLookup)",
		"internal/dnshost/zone.go":        "func nextSerial(",
		"internal/dnshost/changes.go":     "apiv1.HistoryUndo",
		"internal/dnsrecords/desired.go":  "hostname gets every lookup's address",
		"api/v1/dns.go":                   "DefaultSOAExpire     = 1209600 // 14 days",
		"api/v1/zone_dns.go":              "const DefaultZoneDNSTTL = 300",
	} {
		if !strings.Contains(js, file) {
			t.Errorf("playground.js does not name %s, which the nameserver experiment follows", file)
		}
		if !strings.Contains(read(t, filepath.Join("..", filepath.FromSlash(file))), token) {
			t.Errorf("%s no longer contains %q: check the nameserver experiment", file, token)
		}
	}
	for _, want := range []string{"14 days", "300   IN  A", "3600  IN  A"} {
		if !strings.Contains(js+read(t, filepath.Join("playground", "index.html")), want) {
			t.Errorf("nameserver experiment no longer shows %q", want)
		}
	}
}
package site

// Checks for the screenshots page on the shared design system: it loads
// ui.css before its own stylesheet, the group navigation reaches every group,
// every picture carries the manifest's caption and a list of things to
// notice, and the shared header and footer name no version.

import (
	"html"
	"regexp"
	"strings"
	"testing"
)

func TestScreensPage(t *testing.T) {
	page := read(t, "screens/index.html")
	ui, own := strings.Index(page, `<link rel="stylesheet" href="../assets/ui.css">`), strings.Index(page, `<link rel="stylesheet" href="../assets/site.css">`)
	if ui < 0 || own < ui {
		t.Error("screens/index.html must load ../assets/ui.css, then ../assets/site.css")
	}
	if regexp.MustCompile(`url\(["']?https?:|@import|@font-face`).MatchString(read(t, "assets/site.css")) {
		t.Error("site.css must not load fonts or other files from elsewhere")
	}

	// Group navigation: one link per group, in page order, each to a section.
	nav := regexp.MustCompile(`(?s)<nav class="sc-nav"[^>]*>(.*?)</nav>`).FindStringSubmatch(page)
	if nav == nil {
		t.Fatal("no group navigation (nav.sc-nav)")
	}
	var linked []string
	for _, m := range regexp.MustCompile(`<a href="#([^"]+)">`).FindAllStringSubmatch(nav[1], -1) {
		linked = append(linked, m[1])
	}
	var groups []string
	for _, m := range regexp.MustCompile(`<section class="sec grp" id="([^"]+)"`).FindAllStringSubmatch(page, -1) {
		groups = append(groups, m[1])
	}
	want := "fleet placement delivery route-test provisioning settings phone" // ids other pages link to
	if got := strings.Join(groups, " "); got != want {
		t.Errorf("groups %q, want %q", got, want)
	}
	if got := strings.Join(linked, " "); got != want {
		t.Errorf("group navigation links %q, want %q", got, want)
	}

	// Every figure: the manifest's caption, word for word, and what to notice.
	byFile := map[string]shot{}
	for _, s := range screens(t) {
		byFile[s.File] = s
	}
	tags := regexp.MustCompile(`<[^>]+>`)
	figs := regexp.MustCompile(`(?s)<figure class="shot[^"]*">.*?</figure>`).FindAllString(page, -1)
	if len(figs) != len(byFile) {
		t.Fatalf("%d figures for %d manifest images", len(figs), len(byFile))
	}
	leads := 0
	for _, fig := range figs {
		href := regexp.MustCompile(`<a class="frame(?: tall)? zoom" href="([^"]+)"`).FindStringSubmatch(fig)
		cap := regexp.MustCompile(`(?s)<figcaption><span class="cap">(.*?)</span>`).FindStringSubmatch(fig)
		if href == nil || cap == nil {
			t.Errorf("figure without a zoom link or caption: %.80s", fig)
			continue
		}
		s := byFile[href[1]]
		if got := html.UnescapeString(tags.ReplaceAllString(cap[1], "")); got != s.Caption || s.Caption == "" {
			t.Errorf("%s: caption %q, manifest %q", href[1], got, s.Caption)
		}
		if n := strings.Count(fig, "<li>"); !strings.Contains(fig, `<ul class="facts" aria-label="What to notice">`) || n < 2 {
			t.Errorf("%s: %d things to notice, want at least 2", href[1], n)
		}
		if strings.HasPrefix(fig, `<figure class="shot lead`) {
			leads++
			if !s.Primary {
				t.Errorf("%s leads its group but is not a primary image in the manifest", href[1])
			}
		}
	}
	if leads != 6 {
		t.Errorf("%d lead images, want one for each of the six console groups", leads)
	}

	// The shared header and footer carry no version number.
	for _, part := range []string{`(?s)<header class="top">.*?</header>`, `(?s)<footer class="foot".*?</footer>`} {
		m := regexp.MustCompile(part).FindString(page)
		if m == "" {
			t.Errorf("screens/index.html: no match for %s", part)
		}
		if v := regexp.MustCompile(`\d+\.\d+\.\d+`).FindString(m); v != "" {
			t.Errorf("screens/index.html: version %s in the shared header or footer", v)
		}
	}
}

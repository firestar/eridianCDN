package site

// Checks for the screenshots page on the shared design system: it loads
// ui.css before its own stylesheet, the group navigation reaches every group,
// every picture carries the manifest's caption and a list of things to
// notice, and the shared header and footer name no version.

import (
	"html"
	"regexp"
	"strconv"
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
	want := "fleet placement delivery access route-test provisioning settings phone" // ids other pages link to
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
	if leads != 7 {
		t.Errorf("%d lead images, want one for each of the seven console groups", leads)
	}

	// The heading counts the images, and each group its own.
	if n := regexp.MustCompile(`in (\d+) screenshots`).FindStringSubmatch(page); n == nil || n[1] != strconv.Itoa(len(byFile)) {
		t.Errorf("heading says %v screenshots, the manifest lists %d", n, len(byFile))
	}
	secs := regexp.MustCompile(`(?s)<section class="sec grp" id="([^"]+)".*?</section>`).FindAllStringSubmatch(page, -1)
	for i, sec := range secs {
		m := regexp.MustCompile(`<p class="sec-n">(\d\d) &#183; (\d+) screenshots?</p>`).FindStringSubmatch(sec[0])
		if m == nil {
			t.Errorf("group %s: no number and count", sec[1])
			continue
		}
		if want := strconv.Itoa(i + 1); strings.TrimLeft(m[1], "0") != want {
			t.Errorf("group %s is numbered %s, want %s", sec[1], m[1], want)
		}
		if got := strings.Count(sec[0], `<figure class="shot`); strconv.Itoa(got) != m[2] {
			t.Errorf("group %s says %s screenshots and shows %d", sec[1], m[2], got)
		}
		if !strings.Contains(nav[1], `<a href="#`+sec[1]+`"><b>`+m[1]+`</b>`) {
			t.Errorf("group navigation does not number %s as %s", sec[1], m[1])
		}
	}

	// The protection group shows what it claims: every image of the manifest's
	// access slot, and the limits the console states next to the settings.
	access := ""
	for _, sec := range secs {
		if sec[1] == "access" {
			access = sec[0]
		}
	}
	for _, s := range screens(t) {
		if (s.Slot == "access") != strings.Contains(access, `href="`+s.File+`"`) {
			t.Errorf("%s (slot %s): wrong group on the screenshots page", s.File, s.Slot)
		}
	}
	for _, want := range []string{"not DDoS protection", "Anyone who has", "personal data"} {
		if !strings.Contains(html.UnescapeString(access), want) {
			t.Errorf("the protection group must say %q", want)
		}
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

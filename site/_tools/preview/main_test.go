package main

import (
	"html"
	"regexp"
	"strings"
	"testing"
)

// TestBundleIsSelfContained: the preview of the real site/ references nothing
// outside itself, and every cross-page link targets a bundled page and an id
// that exists there.
func TestBundleIsSelfContained(t *testing.T) {
	out, err := Bundler{Root: "../.."}.Bundle("test")
	if err != nil {
		t.Fatal(err)
	}
	frameRE := regexp.MustCompile(`<iframe data-page="([^"]+)" title="[^"]*" srcdoc="([^"]*)"></iframe>`)
	frames := frameRE.FindAllStringSubmatch(string(out), -1)
	if len(frames) != len(Pages) {
		t.Fatalf("%d frames, want %d", len(frames), len(Pages))
	}
	docs := map[string]string{}
	for _, f := range frames {
		docs[f[1]] = html.UnescapeString(f[2])
	}
	idRE := regexp.MustCompile(`id="([^"]+)"`)
	for page, doc := range docs {
		for _, m := range attrRE.FindAllStringSubmatch(doc, -1) {
			u := m[2]
			switch {
			case u == "#", strings.HasPrefix(u, "#"), strings.HasPrefix(u, "data:"):
			case m[1] == "href" && strings.HasPrefix(u, "https://eridian.cloud/"):
			default:
				t.Errorf("%s: unbundled %s=%q", page, m[1], u)
			}
		}
		for _, bad := range []string{`<link rel="stylesheet"`, `<script src=`} {
			if strings.Contains(doc, bad) {
				t.Errorf("%s: %s not inlined", page, bad)
			}
		}
		for _, m := range regexp.MustCompile(`data-goto="([^"]+)"`).FindAllStringSubmatch(doc, -1) {
			target, frag, _ := strings.Cut(html.UnescapeString(m[1]), "#")
			tdoc, ok := docs[target]
			if !ok {
				t.Errorf("%s: link to unbundled page %q", page, target)
				continue
			}
			if x, ok := strings.CutPrefix(frag, "play/"); ok {
				frag = "pg-screen-" + x // playground route, see site/gallery_test.go
			}
			if frag != "" {
				found := false
				for _, id := range idRE.FindAllStringSubmatch(tdoc, -1) {
					found = found || id[1] == frag
				}
				if !found {
					t.Errorf("%s: link %q: no id %q", page, m[1], frag)
				}
			}
		}
	}
	if !strings.Contains(docs["index.html"], "data:image/png;base64,") {
		t.Error("product page screenshots not inlined")
	}
}

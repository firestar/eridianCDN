// Command preview bundles the static Eridian site (site/) into one
// self-contained HTML file for review: every page is embedded as an iframe
// srcdoc with its stylesheets, scripts and images inlined (data: URIs), and
// links between pages switch the visible frame instead of navigating. The
// output makes no network requests and needs no server.
//
//	go run ./site/_tools/preview -site site -out dist/site/eridian-site-preview.html
//
// The leading "_" keeps this tool out of ./... builds; it is not site content.
package main

import (
	"bytes"
	"encoding/base64"
	"flag"
	"fmt"
	"html"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Page is one document in the bundle.
type Page struct {
	Path  string // site-relative, slash separated
	Label string
	HTML  bool // false: shown as preformatted text
}

// Pages are the documents bundled, in tab order.
var Pages = []Page{
	{"index.html", "Home", true},
	{"playground/index.html", "Playground", true},
	{"download/index.html", "Download", true},
	{"screens/index.html", "Screenshots", true},
	{"guide/index.html", "Tutorial", true},
	{"guide/your-site.html", "Your site", true},
	{"guide/reference.html", "Usage reference", true},
	{"guide/mcp.html", "AI assistants", true},
}

var mimeByExt = map[string]string{".png": "image/png", ".svg": "image/svg+xml"}

var (
	attrRE   = regexp.MustCompile(`\s(href|src)="([^"]*)"`)
	styleRE  = regexp.MustCompile(`<link rel="stylesheet" href="([^"]+)">`)
	scriptRE = regexp.MustCompile(`<script src="([^"]+)"(?: defer)?></script>`)
	// releaseRE matches the files a release uploads next to the download page;
	// they are not in the source tree, so the preview links to their public
	// address instead of bundling them.
	releaseRE = regexp.MustCompile(`^download/(?:[0-9]+\.[0-9]+\.[0-9]+/[^/]+|[^/]+\.(?:pub|pem))$`)
)

func isPage(p string) bool {
	for _, pg := range Pages {
		if pg.Path == p {
			return true
		}
	}
	return false
}

// Bundler reads files below Root.
type Bundler struct{ Root string }

func (b Bundler) read(p string) ([]byte, error) {
	return os.ReadFile(filepath.Join(b.Root, filepath.FromSlash(p)))
}

// Inline returns page p with every local reference resolved: images become
// data: URIs, stylesheets and scripts are inlined, and links to other
// bundled pages become data-goto="<page>[#fragment]".
func (b Bundler) Inline(p string) (string, error) {
	src, err := b.read(p)
	if err != nil {
		return "", err
	}
	dir := path.Dir(p)
	var firstErr error
	fail := func(e error) {
		if firstErr == nil {
			firstErr = e
		}
	}
	out := attrRE.ReplaceAllStringFunc(string(src), func(m string) string {
		sm := attrRE.FindStringSubmatch(m)
		attr, u := sm[1], sm[2]
		if u == "" || strings.HasPrefix(u, "#") || strings.Contains(u, "://") || strings.HasPrefix(u, "data:") {
			return m
		}
		file, frag, _ := strings.Cut(u, "#")
		target := path.Clean(path.Join(dir, file))
		if attr == "href" && strings.HasSuffix(file, "/") {
			target = path.Join(target, "index.html") // a link to a directory is its index page
		}
		switch ext := path.Ext(target); {
		case attr == "href" && releaseRE.MatchString(target):
			return ` href="https://eridian.cloud/` + target + `"`
		case ext == ".css" || ext == ".js":
			return m // inlined below with its tag
		case attr == "href" && ext == ".png":
			// A zoom link to a screenshot: the viewer in site.js shows the
			// thumbnail's own (full-size) src, so do not embed it twice.
			if _, err := b.read(target); err != nil {
				fail(fmt.Errorf("%s: %s: %w", p, u, err))
			}
			return ` href="#"`
		case mimeByExt[ext] != "":
			data, err := b.read(target)
			if err != nil {
				fail(fmt.Errorf("%s: %s: %w", p, u, err))
				return m
			}
			return fmt.Sprintf(` %s="data:%s;base64,%s"`, attr, mimeByExt[ext], base64.StdEncoding.EncodeToString(data))
		case attr == "href" && isPage(target):
			goto_ := target
			if frag != "" {
				goto_ += "#" + frag
			}
			return fmt.Sprintf(` href="#" data-goto="%s"`, html.EscapeString(goto_))
		}
		fail(fmt.Errorf("%s: %s=%q: not bundled (add it to Pages or mimeByExt)", p, attr, u))
		return m
	})
	inline := func(re *regexp.Regexp, open, close string) {
		out = re.ReplaceAllStringFunc(out, func(m string) string {
			target := path.Clean(path.Join(dir, re.FindStringSubmatch(m)[1]))
			data, err := b.read(target)
			if err != nil {
				fail(fmt.Errorf("%s: %s: %w", p, target, err))
				return m
			}
			if bytes.Contains(bytes.ToLower(data), []byte("</"+strings.Trim(open, "<>"))) {
				fail(fmt.Errorf("%s: %s contains a closing %s tag", p, target, open))
			}
			return open + "\n" + string(data) + "\n" + close
		})
	}
	inline(styleRE, "<style>", "</style>")
	inline(scriptRE, "<script>", "</script>")
	return out, firstErr
}

// Text wraps a non-HTML file as a small readable document.
func (b Bundler) Text(p string) (string, error) {
	data, err := b.read(p)
	if err != nil {
		return "", err
	}
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">` +
		`<title>` + html.EscapeString(p) + `</title><style>body{margin:0;font:15px/1.55 ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;color:#0f1b2d;background:#fff}` +
		`pre{margin:0;padding:20px;white-space:pre-wrap;overflow-wrap:anywhere}</style></head><body><main><pre>` +
		html.EscapeString(string(data)) + `</pre></main></body></html>`, nil
}

const shellHead = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Eridian site preview</title>
<style>
  html, body { margin: 0; height: 100%; }
  body { display: flex; flex-direction: column; font: 14px/1.4 system-ui, -apple-system, "Segoe UI", sans-serif; background: #0c1626; color: #e6edf7; }
  .pv-bar { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 10px; padding: 6px 10px; border-bottom: 1px solid #2b3a52; }
  .pv-bar strong { margin-right: 4px; }
  .pv-bar nav { display: flex; flex-wrap: wrap; gap: 6px; }
  .pv-bar button { font: inherit; min-height: 36px; padding: 4px 12px; border-radius: 6px; border: 1px solid #3b5374; background: transparent; color: #e6edf7; cursor: pointer; }
  .pv-bar button[aria-current="page"] { background: #e0661a; border-color: #e0661a; color: #1a0d03; font-weight: 600; }
  .pv-bar button:focus-visible { outline: 3px solid #ffb27a; outline-offset: 2px; }
  .pv-note { color: #9fb0c8; font-size: 12px; }
  .pv-frames { flex: 1; min-height: 0; position: relative; background: #fff; }
  .pv-frames iframe { position: absolute; inset: 0; width: 100%; height: 100%; border: 0; display: none; }
  .pv-frames iframe.on { display: block; }
  @media (max-width: 640px) { .pv-note { display: none; } .pv-bar button { padding: 4px 8px; } }
</style>
</head>
<body>
<div class="pv-bar">
  <strong>Eridian site preview</strong>
  <nav aria-label="Preview pages">
`

const shellScript = `<script>
(function () {
  "use strict";
  var frames = Array.prototype.slice.call(document.querySelectorAll("iframe[data-page]"));
  var buttons = Array.prototype.slice.call(document.querySelectorAll("button[data-page]"));
  var scrollTo = function (f, frag) {
    var d = f.contentDocument;
    if (!d) return;
    if (/^play\//.test(frag || "")) { f.contentWindow.location.hash = frag; return; } // playground route
    var t = frag && d.getElementById(frag);
    if (t) t.scrollIntoView(); else f.contentWindow.scrollTo(0, 0);
  };
  var go = function (page, frag) {
    var f = frames.filter(function (x) { return x.getAttribute("data-page") === page; })[0];
    if (!f) return;
    frames.forEach(function (x) { x.classList.toggle("on", x === f); });
    buttons.forEach(function (b) {
      if (b.getAttribute("data-page") === page) b.setAttribute("aria-current", "page"); else b.removeAttribute("aria-current");
    });
    scrollTo(f, frag);
    history.replaceState(null, "", "#" + page + (frag ? "#" + frag : ""));
  };
  frames.forEach(function (f) {
    f.addEventListener("load", function () {
      f.contentDocument.addEventListener("click", function (e) {
        var a = e.target.closest && e.target.closest("a[href]");
        if (!a) return;
        var g = a.getAttribute("data-goto"), h = a.getAttribute("href");
        if (g) {
          e.preventDefault();
          var i = g.indexOf("#");
          go(i < 0 ? g : g.slice(0, i), i < 0 ? "" : g.slice(i + 1));
        } else if (h.charAt(0) === "#" && h.length > 1) {
          // Same-page anchors inside a srcdoc frame.
          e.preventDefault();
          var t = f.contentDocument.getElementById(h.slice(1));
          if (t) { t.scrollIntoView(); if (t.tabIndex < 0 && /^(main|section|h[1-6])$/i.test(t.tagName)) { t.tabIndex = -1; t.focus({ preventScroll: true }); } }
        }
      }, true);
    });
  });
  buttons.forEach(function (b) { b.addEventListener("click", function () { go(b.getAttribute("data-page"), ""); }); });
  var h = location.hash.slice(1), i = h.indexOf("#");
  var start = i < 0 ? h : h.slice(0, i);
  go(frames.some(function (f) { return f.getAttribute("data-page") === start; }) ? start : frames[0].getAttribute("data-page"), i < 0 ? "" : h.slice(i + 1));
  frames.forEach(function (f) {
    if (f.classList.contains("on") && i >= 0) f.addEventListener("load", function () { scrollTo(f, h.slice(i + 1)); }, { once: true });
  });
})();
</script>
`

// Bundle renders the whole preview.
func (b Bundler) Bundle(note string) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(shellHead)
	for _, pg := range Pages {
		fmt.Fprintf(&buf, "    <button type=\"button\" data-page=\"%s\">%s</button>\n", pg.Path, html.EscapeString(pg.Label))
	}
	fmt.Fprintf(&buf, "  </nav>\n  <span class=\"pv-note\">%s</span>\n</div>\n<div class=\"pv-frames\">\n", html.EscapeString(note))
	for _, pg := range Pages {
		var doc string
		var err error
		if pg.HTML {
			doc, err = b.Inline(pg.Path)
		} else {
			doc, err = b.Text(pg.Path)
		}
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&buf, "<iframe data-page=\"%s\" title=\"%s\" srcdoc=\"%s\"></iframe>\n", pg.Path, html.EscapeString(pg.Label), html.EscapeString(doc))
	}
	buf.WriteString("</div>\n")
	buf.WriteString(shellScript)
	buf.WriteString("</body>\n</html>\n")
	return buf.Bytes(), nil
}

func main() {
	site := flag.String("site", "site", "site directory")
	out := flag.String("out", "dist/site/eridian-site-preview.html", "output file")
	note := flag.String("note", "Self-contained snapshot of site/. Links between pages switch tabs; nothing is fetched.", "text shown in the preview bar")
	flag.Parse()
	data, err := Bundler{Root: *site}.Bundle(*note)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, data, 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s: %d bytes, %d pages\n", *out, len(data), len(Pages))
}

package console

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

func get(t *testing.T, h http.Handler, method, target string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

var refRe = regexp.MustCompile(`(?:src|href)="([^"]+)"`)

// TestEmbeddedBuildComplete proves the binary carries a usable console: the
// entry page exists and every asset it references is embedded.
func TestEmbeddedBuildComplete(t *testing.T) {
	h := MustNew()
	idx := string(h.index.data)
	if !strings.Contains(idx, `<div id="root">`) {
		t.Fatal("index.html lacks #root mount")
	}
	refs := refRe.FindAllStringSubmatch(idx, -1)
	var js, css int
	for _, m := range refs {
		ref := m[1]
		if !strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, "//") {
			t.Errorf("index.html references non-local %q", ref)
			continue
		}
		if _, ok := h.files[ref]; !ok {
			t.Errorf("index.html references %q, not embedded", ref)
		}
		switch {
		case strings.HasSuffix(ref, ".js"):
			js++
		case strings.HasSuffix(ref, ".css"):
			css++
		}
	}
	if js == 0 || css == 0 {
		t.Fatalf("index.html must load a script and a stylesheet, got js=%d css=%d", js, css)
	}
}

// TestOfflineAssets fails if any embedded asset would fetch from another
// origin (CDN script, web font, remote stylesheet or dynamic import).
func TestOfflineAssets(t *testing.T) {
	ext := regexp.MustCompile(`(?i)(?:url\(\s*['"]?(?:https?:)?//|@import\s|import\(\s*['"]https?:|from\s*['"]https?:|import\s*['"]https?:)`)
	err := fs.WalkDir(Assets(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(Assets(), p)
		if err != nil {
			return err
		}
		if loc := ext.FindIndex(b); loc != nil {
			t.Errorf("%s loads external resource: %q", p, b[loc[0]:min(loc[1]+40, len(b))])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRouting(t *testing.T) {
	h := MustNew()
	var asset string
	for p := range h.files {
		if strings.HasPrefix(p, "/assets/") && strings.HasSuffix(p, ".js") {
			asset = p
		}
	}
	if asset == "" {
		t.Fatal("no embedded JS asset")
	}

	cases := []struct {
		method, path string
		status       int
		ctype        string
		cache        string
		index        bool
	}{
		{"GET", "/", 200, "text/html; charset=utf-8", "no-cache", true},
		{"GET", "/overview", 200, "text/html; charset=utf-8", "no-cache", true},
		{"GET", "/servers/node_abc/details", 200, "text/html; charset=utf-8", "no-cache", true},
		{"GET", "/index.html", 200, "text/html; charset=utf-8", "no-cache", true},
		{"GET", "/favicon.svg", 200, "image/svg+xml", "no-cache", false},
		{"GET", asset, 200, "text/javascript; charset=utf-8", "public, max-age=31536000, immutable", false},
		{"GET", "/../../etc/passwd", 200, "text/html; charset=utf-8", "no-cache", true}, // cleaned to an SPA route, never the host file
		{"GET", "/../assets/../../index-missing.js", 404, "", "no-store", false},
		{"GET", "/assets/index-missing.js", 404, "", "no-store", false},
		{"GET", "/assets", 404, "", "no-store", false},
		{"GET", "/robots.txt", 404, "", "no-store", false},
		{"GET", "/api/v1/unknown", 404, "", "no-store", false},
		{"GET", "/healthz", 404, "", "no-store", false},
		{"HEAD", "/overview", 200, "text/html; charset=utf-8", "no-cache", false},
		{"POST", "/overview", 405, "", "", false},
	}
	for _, c := range cases {
		w := get(t, h, c.method, c.path, nil)
		if w.Code != c.status {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, w.Code, c.status)
			continue
		}
		if got := w.Header().Get("Content-Security-Policy"); got != ContentSecurityPolicy {
			t.Errorf("%s %s CSP = %q", c.method, c.path, got)
		}
		if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s %s missing security headers", c.method, c.path)
		}
		if c.ctype != "" && w.Header().Get("Content-Type") != c.ctype {
			t.Errorf("%s %s content-type %q, want %q", c.method, c.path, w.Header().Get("Content-Type"), c.ctype)
		}
		if c.cache != "" && w.Header().Get("Cache-Control") != c.cache {
			t.Errorf("%s %s cache-control %q, want %q", c.method, c.path, w.Header().Get("Cache-Control"), c.cache)
		}
		if c.index && w.Body.String() != string(h.index.data) {
			t.Errorf("%s %s did not return index.html", c.method, c.path)
		}
		if c.method == "HEAD" && w.Body.Len() != 0 {
			t.Errorf("HEAD returned a body")
		}
		if c.status == 405 && w.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("405 without Allow")
		}
	}
}

func TestConditionalGet(t *testing.T) {
	h := MustNew()
	w := get(t, h, "GET", "/overview", nil)
	etag := w.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	w = get(t, h, "GET", "/overview", map[string]string{"If-None-Match": etag})
	if w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Fatalf("revalidation = %d with %d bytes, want 304 empty", w.Code, w.Body.Len())
	}
}

func TestNewRequiresIndex(t *testing.T) {
	if _, err := New(fstest.MapFS{"assets/a.js": {Data: []byte("x")}}); err == nil {
		t.Fatal("want error without index.html")
	}
	h, err := New(fstest.MapFS{"index.html": {Data: []byte("<html></html>")}, "assets/a.css": {Data: []byte("a{}")}})
	if err != nil {
		t.Fatal(err)
	}
	if w := get(t, h, "GET", "/assets/a.css", nil); w.Header().Get("Content-Type") != "text/css; charset=utf-8" {
		t.Fatalf("css content-type %q", w.Header().Get("Content-Type"))
	}
}

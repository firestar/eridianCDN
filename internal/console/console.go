package console

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed all:dist
var embedded embed.FS

// Assets returns the embedded production build rooted at dist/.
func Assets() fs.FS {
	sub, err := fs.Sub(embedded, "dist")
	if err != nil {
		panic(err) // dist is compiled in; cannot happen
	}
	return sub
}

// ContentSecurityPolicy allows only same-origin resources: no inline script,
// no third-party hosts, no framing. API calls go to the same origin.
const ContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"font-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

type file struct {
	data []byte
	etag string
	mime string
}

// Handler serves the console. Hashed files under /assets/ are cached
// immutably; index.html and other root files revalidate. Paths without a file
// extension fall back to index.html so client-side routes survive reloads.
// Unknown assets get 404 rather than HTML, so a stale bundle fails loudly.
type Handler struct {
	files map[string]*file
	index *file
}

// New builds a Handler over fsys, which must contain index.html. Files are
// read once at startup.
func New(fsys fs.FS) (*Handler, error) {
	h := &Handler{files: map[string]*file{}}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		ct := mime.TypeByExtension(path.Ext(p))
		if ct == "" {
			ct = http.DetectContentType(b)
		}
		h.files["/"+p] = &file{data: b, etag: `"` + hex.EncodeToString(sum[:12]) + `"`, mime: ct}
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.index = h.files["/index.html"]
	if h.index == nil {
		return nil, fs.ErrNotExist
	}
	h.index.mime = "text/html; charset=utf-8"
	return h, nil
}

// MustNew is New over the embedded build; it panics if the build is missing,
// which only a broken source tree can cause.
func MustNew() *Handler {
	h, err := New(Assets())
	if err != nil {
		panic("console: embedded build missing index.html; run `npm --prefix web run build`")
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("Content-Security-Policy", ContentSecurityPolicy)
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("X-Frame-Options", "DENY")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("Cross-Origin-Opener-Policy", "same-origin")

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		hd.Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := path.Clean("/" + r.URL.Path)
	f, ok := h.files[p]
	if !ok {
		if !spaRoute(p) {
			hd.Set("Cache-Control", "no-store")
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		f = h.index
	}
	if f != h.index && strings.HasPrefix(p, "/assets/") {
		hd.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		hd.Set("Cache-Control", "no-cache")
	}
	hd.Set("Content-Type", f.mime)
	hd.Set("ETag", f.etag)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.data))
}

// spaRoute reports whether p is a client-side route that should load
// index.html: no file extension, not under /assets/, and never an API or
// health path (those belong to other handlers even if routing is misordered).
func spaRoute(p string) bool {
	if p == "/" {
		return true
	}
	for _, pre := range []string{"/assets/", "/api/", "/healthz"} {
		if strings.HasPrefix(p+"/", pre) {
			return false
		}
	}
	return path.Ext(p) == ""
}

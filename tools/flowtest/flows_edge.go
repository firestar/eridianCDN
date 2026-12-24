package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/andybalholm/brotli"

	apiv1 "eridian/api/v1"
)

// Flows 13 to 17: the edge features of contract v47 that change what an
// edge answers (docs/edge-features-contract.md sections 6, 7, 8, 11, 12).
// Protection (signed links, access rules, limits) is flow 18 of
// tools/flowtestnet, which has lookups, HTTPS and older servers.

// name is a service name (and first domain label) no earlier check used.
func (l *lab) name(kind string) string { return strings.TrimPrefix(l.path(kind), "/") }

// change writes the stored service of s back as edit leaves it and waits
// until its edges have it.
func (l *lab) change(s *service, query string, edit func(*apiv1.ServiceRequest)) error {
	var raw json.RawMessage
	must(l.c.do("GET", "/api/v1/services/"+s.id, nil, &raw, 0))
	var (
		sv  apiv1.Service
		req apiv1.ServiceRequest
	)
	must(json.Unmarshal(raw, &sv))
	must(json.Unmarshal(raw, &req))
	req.Schema = apiv1.SchemaServiceRequest
	edit(&req)
	if err := l.c.do("PUT", "/api/v1/services/"+s.id+query, req, nil, sv.Revision); err != nil {
		return err
	}
	l.synced(s)
	return nil
}

func gz(b []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	w.Write(b)
	must(w.Close())
	return out.Bytes()
}

func br(b []byte) []byte {
	var out bytes.Buffer
	w := brotli.NewWriter(&out)
	w.Write(b)
	must(w.Close())
	return out.Bytes()
}

// plain is the body of a as a client reads it, by its Content-Encoding.
func (a answer) plain() string {
	var r io.Reader = bytes.NewReader(a.body)
	switch enc := a.h.Get("Content-Encoding"); enc {
	case "":
	case "gzip":
		zr, err := gzip.NewReader(r)
		if err != nil {
			return "not gzip: " + err.Error()
		}
		r = zr
	case "br":
		r = brotli.NewReader(r)
	default:
		return "unknown encoding " + enc
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return "broken body: " + err.Error()
	}
	return string(b)
}

func (a answer) enc() string { return a.h.Get("Content-Encoding") }

func (a answer) reason() string {
	var env apiv1.ErrorEnvelope
	if json.Unmarshal(a.body, &env) != nil || env.Error == nil {
		return ""
	}
	return env.Error.Details["reason"]
}

// text is n bytes that compress well and differ by seed.
func text(seed string, n int) []byte {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "line %d of %s: the quick brown fox jumps over the lazy dog\n", i, seed)
	}
	return []byte(b.String()[:n])
}

func page(ctype, tag string, maxAge int, body []byte) reply {
	return reply{hdr: map[string]string{"Cache-Control": "max-age=" + strconv.Itoa(maxAge), "Etag": `"` + tag + `"`, "Content-Type": ctype}, body: body}
}

// tally collects what is wrong in a table of requests.
type tally struct {
	n   int
	bad []string
}

func (t *tally) want(ok bool, format string, args ...any) {
	t.n++
	if !ok {
		t.bad = append(t.bad, fmt.Sprintf(format, args...))
	}
}

func (t *tally) String() string {
	if len(t.bad) == 0 {
		return fmt.Sprintf("%d cases", t.n)
	}
	return fmt.Sprintf("%d of %d cases wrong: %s", len(t.bad), t.n, strings.Join(t.bad[:min(len(t.bad), 4)], "; "))
}

// ---- flow 13: compression ----

// variant asks until e answers path in coding (the edge makes variants in
// the background).
func (l *lab) variant(e edge, s *service, path, coding string) (a answer) {
	l.poll(15*time.Second, func() bool { a = l.get(e, s, path, "Accept-Encoding", coding); return a.enc() == coding })
	return a
}

func flowCompression(l *lab) {
	r, e, one := l.rep, l.a1, []edge{l.a1}
	spec := l.spec(l.name("comp"), one, &apiv1.CachePolicy{DefaultTTLSeconds: 600}, upstream("p", l.p, "", 30))
	spec.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzipBr}
	s := l.publish(spec, one)
	body := text("v1", 200_000)

	p := l.path("page.html")
	l.p.set(p, page("text/html", "v1", 600, body))
	a := l.get(e, s, p, "Accept-Encoding", "gzip, br")
	asked := l.p.last(p).header.Get("Accept-Encoding")
	b, g := l.variant(e, s, p, "br"), l.variant(e, s, p, "gzip")
	n := l.get(e, s, p)
	r.check(a.is("MISS", string(body)) && a.enc() == "" && b.cache() == "HIT" && b.plain() == string(body) && g.plain() == string(body) && n.is("HIT", string(body)) && n.enc() == "" &&
		len(b.body) < len(body)/4 && len(g.body) < len(body)/4 && l.p.count(p) == 1 && !strings.Contains(asked, "gzip") && !strings.Contains(asked, "br"),
		"text: first answer plain at once, then br and gzip variants of the same bytes, one origin request",
		"%d bytes; br %d %s, gzip %d %s, no Accept-Encoding %d; origin requests %d, asked with Accept-Encoding %q", len(body), len(b.body), b.cache(), len(g.body), g.cache(), len(n.body), l.p.count(p), asked)
	tags := []string{n.h.Get("Etag"), b.h.Get("Etag"), g.h.Get("Etag")}
	r.check(slices.Equal(tags, []string{`"v1"`, `"v1-br"`, `"v1-gzip"`}) && a.h.Get("Vary") == "Accept-Encoding" && b.h.Get("Vary") == "Accept-Encoding" && n.h.Get("Vary") == "Accept-Encoding",
		"every form has its own ETag, all say Vary: Accept-Encoding", "ETags %v; Vary %q %q %q", tags, a.h.Get("Vary"), b.h.Get("Vary"), n.h.Get("Vary"))

	t := &tally{}
	for _, x := range []struct{ accept, want string }{{"br;q=0, gzip", "gzip"}, {"gzip;q=1.0, br;q=0.5", "gzip"}, {"*", "br"}, {"gzip, *;q=0", "gzip"}, {"identity, gzip;q=0.5", ""},
		{"br;q=0, gzip;q=0", ""}, {"identity;q=1, *;q=0", ""}, {"deflate, zstd", ""}, {"GZIP", "gzip"}, {"gzip, deflate, br, zstd", "br"}} {
		a = l.get(e, s, p, "Accept-Encoding", x.accept)
		t.want(a.enc() == x.want && a.plain() == string(body), "%q got %q want %q", x.accept, a.enc(), x.want)
	}
	r.check(len(t.bad) == 0, "Accept-Encoding weights, * and unknown codings", "%s", t)

	inm := l.get(e, s, p, "Accept-Encoding", "br", "If-None-Match", tags[1])
	other := l.get(e, s, p, "Accept-Encoding", "br", "If-None-Match", tags[0])
	hd := l.do(e, s, "HEAD", p, "Accept-Encoding", "br")
	r.check(inm.status == 304 && len(inm.body) == 0 && inm.h.Get("Etag") == tags[1] && inm.h.Get("Vary") != "" && other.status == 200 && other.enc() == "br" &&
		hd.enc() == "br" && hd.h.Get("Content-Length") == strconv.Itoa(len(b.body)) && hd.h.Get("Etag") == tags[1],
		"conditional requests and HEAD speak of the form the client gets", "If-None-Match with the br tag %d, with the plain tag %d; HEAD %q Content-Length %s want %d",
		inm.status, other.status, hd.enc(), hd.h.Get("Content-Length"), len(b.body))
	rg := l.get(e, s, p, "Accept-Encoding", "br", "Range", "bytes=100-199")
	ifr := l.get(e, s, p, "Accept-Encoding", "br", "Range", "bytes=100-199", "If-Range", tags[1])
	r.check(rg.status == 206 && rg.enc() == "" && bytes.Equal(rg.body, body[100:200]) && ifr.status == 200 && ifr.plain() == string(body) && b.h.Get("Accept-Ranges") == "none",
		"ranges are of the plain body; If-Range with a variant's tag gives a whole answer", "Range %s %q; If-Range %d, %d bytes; variants say Accept-Ranges %q", rg, rg.enc(), ifr.status, len(ifr.body), b.h.Get("Accept-Ranges"))

	t = &tally{}
	for _, x := range []struct {
		name string
		rp   reply
	}{{"500 bytes", page("text/plain", "s", 600, body[:500])}, {"image/png", page("image/png", "i", 600, body)}, {"random text/plain", page("text/plain", "r", 600, randomBody(50_000))},
		{"no-transform", reply{hdr: map[string]string{"Cache-Control": "max-age=600, no-transform", "Content-Type": "text/plain"}, body: body}}} {
		q := l.path("never")
		l.p.set(q, x.rp)
		l.get(e, s, q, "Accept-Encoding", "gzip, br")
		time.Sleep(700 * time.Millisecond)
		a = l.get(e, s, q, "Accept-Encoding", "gzip, br")
		t.want(a.enc() == "" && bytes.Equal(a.body, x.rp.body) && a.cache() == "HIT", "%s: %s %q", x.name, a, a.enc())
	}
	r.check(len(t.bad) == 0, "small, binary, incompressible and no-transform bodies stay plain", "%s", t)

	// Purge: no form of the old body comes back.
	v2 := text("v2", 150_000)
	l.p.set(p, page("text/html", "v2", 600, v2))
	l.purge(s, apiv1.CachePurgeRequest{Paths: []string{p}})
	first := l.get(e, s, p, "Accept-Encoding", "br")
	b, g = l.variant(e, s, p, "br"), l.variant(e, s, p, "gzip")
	r.check(first.plain() == string(v2) && b.plain() == string(v2) && g.plain() == string(v2) && b.h.Get("Etag") == `"v2-br"`, "purge covers the plain body and its variants",
		"right after it %d %s; then br %s, gzip %s", first.status, first.cache(), b.h.Get("Etag"), g.h.Get("Etag"))

	flowDecoding(l, s)
	flowVariantSources(l)
}

// flowDecoding: origins that always compress (contract 6.4). on is a
// service with compression.
func flowDecoding(l *lab, on *service) {
	r, e, off := l.rep, l.a1, l.basic()
	body := text("encoded", 60_000)
	t := &tally{}
	for _, x := range []struct {
		name, path, ctype, label string
		stored                   []byte
		svc                      *service
		accept                   string // "-": no header
		decoded                  bool
	}{
		{"br, client names gzip", "a.js", "text/javascript", "br", br(body), off, "gzip, deflate", true},
		{"br, client takes br", "a.js", "text/javascript", "br", br(body), off, "gzip, br", false},
		{"br, no header", "a.js", "text/javascript", "br", br(body), off, "-", false},
		{"br, wget", "a.js", "text/javascript", "br", br(body), off, "identity", false},
		{"br, Chrome media", "a.js", "text/javascript", "br", br(body), off, "identity;q=1, *;q=0", false},
		{"gzip, client names br", "a.js", "text/javascript", "gzip", gz(body), off, "br", true},
		{"zstd", "a.js", "text/javascript", "zstd", []byte("not looked at"), off, "gzip", false},
		{"wrong label", "a.js", "text/javascript", "br", []byte("not really brotli"), off, "gzip", false},
		{"tar.gz, compression off", "a.tar.gz", "application/x-tar", "gzip", gz(body), off, "br", false},
		{"compression on: br, no header", "a.js", "text/javascript", "br", br(body), on, "-", true},
		{"compression on: br, wget", "a.js", "text/javascript", "br", br(body), on, "identity", true},
		{"compression on: br, client takes br", "a.js", "text/javascript", "br", br(body), on, "br", false},
		{"compression on: tar.gz, no header", "a.tar.gz", "application/x-tar", "gzip", gz(body), on, "-", false},
	} {
		for _, cc := range []string{"max-age=600", "no-store"} { // cached and relayed
			p := l.path("enc") + "/" + x.path
			l.p.set(p, reply{hdr: map[string]string{"Cache-Control": cc, "Content-Type": x.ctype, "Content-Encoding": x.label, "Etag": `"e"`}, body: x.stored})
			for range 2 {
				var hdr []string
				if x.accept != "-" {
					hdr = []string{"Accept-Encoding", x.accept}
				}
				a := l.get(e, x.svc, p, hdr...)
				if x.decoded {
					t.want(a.status == 200 && a.err == nil && a.enc() == "" && bytes.Equal(a.body, body) && a.h.Get("Vary") == "Accept-Encoding" && a.h.Get("Etag") == `"e-identity"`,
						"%s, %s: %d %q %d bytes Etag %s", x.name, cc, a.status, a.enc(), len(a.body), a.h.Get("Etag"))
				} else {
					t.want(a.status == 200 && a.err == nil && a.enc() == x.label && bytes.Equal(a.body, x.stored) && a.h.Get("Etag") == `"e"`,
						"%s, %s: %d %q %d bytes Etag %s", x.name, cc, a.status, a.enc(), len(a.body), a.h.Get("Etag"))
				}
			}
		}
	}
	r.check(len(t.bad) == 0, "origin that always compresses: decoded only for clients that need it, everything else byte for byte", "%s", t)

	// Uncached answers: the origin may compress, when compression is on.
	p := l.path("dynamic")
	l.p.on(p, func(q *http.Request) reply {
		rp := reply{hdr: map[string]string{"Cache-Control": "no-store", "Content-Type": "text/html"}, body: body}
		if strings.Contains(q.Header.Get("Accept-Encoding"), "br") {
			rp.hdr["Content-Encoding"], rp.body = "br", br(body)
		}
		return rp
	})
	nocache := l.spec(l.name("comp-nocache"), []edge{e}, nil, upstream("p", l.p, "", 30))
	nocache.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzipBr}
	rule := l.spec(l.name("comp-bypass"), []edge{e}, &apiv1.CachePolicy{DefaultTTLSeconds: 600}, upstream("p", l.p, "", 30))
	rule.Compression = nocache.Compression
	rule.Rules = []apiv1.PathRule{{Name: "all", Match: apiv1.PathMatch{Kind: apiv1.PathMatchPrefix, Path: "/"}, Cache: &apiv1.PathCache{Mode: apiv1.PathCacheBypass}}}
	t = &tally{}
	for name, s := range map[string]*service{"no cache policy": l.publish(nocache, []edge{e}), "bypass rule": l.publish(rule, []edge{e})} {
		a := l.get(e, s, p, "Accept-Encoding", "gzip, deflate, br;q=0.9")
		t.want(l.p.last(p).header.Get("Accept-Encoding") == "br, gzip" && a.enc() == "br" && a.plain() == string(body), "%s: origin saw %q, client got %q", name, l.p.last(p).header.Get("Accept-Encoding"), a.enc())
		a = l.get(e, s, p)
		t.want(l.p.last(p).header.Get("Accept-Encoding") == "" && a.is("BYPASS", string(body)), "%s, plain client: %s", name, a)
	}
	a := l.get(e, off, p, "Accept-Encoding", "gzip, deflate, br")
	t.want(l.p.last(p).header.Get("Accept-Encoding") == "" && a.is("BYPASS", string(body)), "compression off: %s", a)
	r.check(len(t.bad) == 0, "requests that pass the cache by: with compression on the origin chooses, off nothing changes", "%s", t)
	l.get(e, on, p, "Accept-Encoding", "gzip, deflate, br")
	a = l.get(e, on, p, "Accept-Encoding", "gzip, deflate, br")
	r.info("no-store page of a service with a cache policy", "compression on, second request: origin saw Accept-Encoding %q, client got %q, %d bytes (every request is a fill, and fills ask for the plain body)",
		l.p.last(p).header.Get("Accept-Encoding"), a.enc(), len(a.body))

	err := l.c.do("POST", "/api/v1/services", l.spec(l.name("keyae"), []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 60, KeyHeaders: []string{"Accept-Encoding"}},
		upstream("p", l.p, "", 30)), nil, 0)
	r.check(err != nil && strings.Contains(err.Error(), "key_headers"), "Accept-Encoding as a key header is refused", "%v", err)
}

// flowVariantSources: variants of share files, on an edge filled by cache
// sync, and across a restart.
func flowVariantSources(l *lab) {
	r, e, both := l.rep, l.a1, []edge{l.a1, l.a2}
	var shares apiv1.Page[apiv1.Share]
	must(l.c.do("GET", "/api/v1/shares", nil, &shares, 0))
	i := slices.IndexFunc(shares.Items, func(s apiv1.Share) bool { return s.Name == "web-assets" })
	spec := l.spec(l.name("comp-share"), both, nil)
	spec.Origin, spec.Compression = apiv1.ServiceOrigin{ShareID: shares.Items[i].ID}, &apiv1.Compression{Mode: apiv1.CompressionGzip}
	s := l.publish(spec, both)
	p := l.path("sheet") + ".css"
	file := filepath.Join(l.abs, "route", "sfo-edge-01-share", filepath.FromSlash(p))
	write := func(b []byte) {
		must(os.WriteFile(file, b, 0o644))
		old := time.Now().Add(-10 * time.Second)
		must(os.Chtimes(file, old, old))
	}
	v1, v2 := text("css one", 90_000), text("css two", 90_000)
	write(v1)
	a, b := l.get(e, s, p, "Accept-Encoding", "gzip, br"), l.variant(e, s, p, "gzip")
	time.Sleep(20 * time.Millisecond)
	write(v2)
	c := l.get(e, s, p, "Accept-Encoding", "gzip")
	d := l.variant(e, s, p, "gzip")
	r.check(a.enc() == "" && a.plain() == string(v1) && b.plain() == string(v1) && c.plain() == string(v2) && d.plain() == string(v2) && d.enc() == "gzip" && b.h.Get("Etag") != d.h.Get("Etag"),
		"share file: gzip variant, and a changed file never answers with the old one", "first %q, then %q %d bytes; after the change %q, then %q; mode gzip offers no br", a.enc(), b.enc(), len(b.body), c.enc(), d.enc())
	os.Remove(file)

	spec = l.spec(l.name("comp-sync"), both, &apiv1.CachePolicy{DefaultTTLSeconds: 600, Sync: &apiv1.CacheSync{Mode: apiv1.CacheSyncPush, MinTTLSeconds: 1}}, upstream("p", l.p, "", 30))
	spec.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzipBr}
	sy := l.publish(spec, both)
	p = l.path("synced.js")
	l.p.set(p, page("text/javascript", "v1", 600, v1))
	l.get(l.a1, sy, p, "Accept-Encoding", "br")
	l.wait(20*time.Second, "cache sync to push the fill", func() bool { return l.cached(l.a2, sy, p) })
	a, b = l.variant(l.a1, sy, p, "br"), l.variant(l.a2, sy, p, "br")
	n := l.get(l.a2, sy, p)
	r.check(a.plain() == string(v1) && b.plain() == string(v1) && a.enc() == "br" && b.enc() == "br" && a.h.Get("Etag") == b.h.Get("Etag") && b.h.Get("X-Cache-Fill") == "peer" && n.is("HIT", string(v1)) && l.p.gets(p) == 1,
		"cache sync carries the plain body; each edge compresses it, with the same ETag", "ETags %s %s, second edge fill %q, origin GETs %d", a.h.Get("Etag"), b.h.Get("Etag"), b.h.Get("X-Cache-Fill"), l.p.gets(p))

	spec = l.spec(l.name("comp-small"), []edge{l.small}, &apiv1.CachePolicy{DefaultTTLSeconds: 600}, upstream("p", l.p, "", 30))
	spec.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzipBr}
	sm := l.publish(spec, []edge{l.small})
	p = l.path("restart.js")
	l.p.set(p, page("text/javascript", "v1", 600, v1))
	l.get(l.small, sm, p, "Accept-Encoding", "br")
	l.variant(l.small, sm, p, "br")
	l.stopSmall(syscall.SIGKILL)
	l.startSmall()
	l.wait(30*time.Second, "the edge to serve again", func() bool { a = l.get(l.small, sm, p, "Accept-Encoding", "br"); return a.status == 200 })
	b = l.variant(l.small, sm, p, "br")
	r.check(a.cache() == "HIT" && a.plain() == string(v1) && b.plain() == string(v1) && b.enc() == "br" && l.p.count(p) == 1, "kill -9: cached body and variant serve again without the origin",
		"first answer %s %q, then %q; origin requests %d", a.cache(), a.enc(), b.enc(), l.p.count(p))
}

// ---- flow 14: headers and CORS ----

func flowHeaders(l *lab) {
	r, e, one := l.rep, l.a1, []edge{l.a1}
	security := map[string]string{"Content-Security-Policy": "default-src 'self'", "X-Frame-Options": "DENY", "Referrer-Policy": "no-referrer",
		"Permissions-Policy": "camera=()", "Cross-Origin-Opener-Policy": "same-origin", "Strict-Transport-Security": "max-age=1000; includeSubDomains"}
	origin := func(status int, cc string) reply {
		h := map[string]string{"Cache-Control": cc, "Content-Type": "text/html", "X-Robots-Tag": "noindex", "X-Custom": "secret", "Vary": "Origin", "Access-Control-Allow-Origin": "https://of-the-origin.example"}
		for k, v := range security {
			h[k] = v
		}
		return reply{status: status, hdr: h, body: []byte("page")}
	}
	basic := l.basic()
	p := l.path("sec")
	l.p.set(p, origin(200, "max-age=600"))
	a, b := l.get(e, basic, p), l.get(e, basic, p)
	leak := []string{}
	for k := range security {
		if a.h.Get(k)+b.h.Get(k) != "" {
			leak = append(leak, k)
		}
	}
	r.check(len(leak) == 0 && a.h.Get("X-Custom") == "" && b.h.Get("X-Robots-Tag") == "noindex" && b.h.Get("Access-Control-Allow-Origin") == "https://of-the-origin.example" && b.cache() == "HIT",
		"without header settings nothing changes: security headers dropped, the origin's CORS header passed", "sent anyway %v; %s then %s", leak, a.cache(), b.cache())

	spec := l.spec(l.name("hdr"), one, &apiv1.CachePolicy{DefaultTTLSeconds: 600}, upstream("p", l.p, "", 30))
	spec.Headers = &apiv1.HeaderRules{OriginSecurity: apiv1.OriginSecurityPass, HeaderEdits: apiv1.HeaderEdits{
		Set:    []apiv1.HeaderValue{{Name: "X-Site", Value: "service"}, {Name: "Cache-Control", Value: "public, max-age=30"}, {Name: "X-Frame-Options", Value: "SAMEORIGIN"}},
		Remove: []string{"X-Robots-Tag"}}}
	spec.Rules = []apiv1.PathRule{{Name: "downloads", Match: apiv1.PathMatch{Kind: apiv1.PathMatchPrefix, Path: "/dl/"},
		Headers: &apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "X-Site", Value: "rule"}}, Remove: []string{"Referrer-Policy"}}}}
	s := l.publish(spec, one)
	t := &tally{}
	for _, x := range []struct {
		path string
		site string
		ref  string
	}{{l.path("sec"), "service", "no-referrer"}, {"/dl" + l.path("sec"), "rule", ""}} {
		for _, cc := range []string{"max-age=600", "no-store"} {
			q := x.path + cc[:2]
			l.p.set(q, origin(200, cc))
			for range 2 {
				a = l.get(e, s, q)
				t.want(a.status == 200 && a.h.Get("X-Site") == x.site && a.h.Get("Referrer-Policy") == x.ref && a.h.Get("X-Frame-Options") == "SAMEORIGIN" && len(a.h.Values("X-Frame-Options")) == 1 &&
					a.h.Get("Content-Security-Policy") == security["Content-Security-Policy"] && a.h.Get("Permissions-Policy") != "" && a.h.Get("X-Robots-Tag") == "" && a.h.Get("X-Custom") == "" &&
					a.h.Get("Cache-Control") == "public, max-age=30" && a.h.Get("Strict-Transport-Security") == "", "%s %s: %v", q, a.cache(), a.h)
			}
		}
	}
	r.check(len(t.bad) == 0, "origin security headers, then service, then rule edits, cached or not; no HSTS over HTTP", "%s", t)
	p = l.path("gone")
	l.p.set(p, origin(404, "max-age=600"))
	a, b = l.get(e, s, p), l.do(e, s, "POST", p)
	r.check(a.status == 404 && a.h.Get("X-Site") == "service" && string(a.body) == "page" && b.status == 405 && b.h.Get("X-Site") == "", "custom headers are on the origin's error page, not on errors of the edge",
		"origin's 404 X-Site %q; edge's 405 X-Site %q", a.h.Get("X-Site"), b.h.Get("X-Site"))

	t = &tally{}
	for _, h := range []string{"Set-Cookie", "Content-Length", "Content-Encoding", "Vary", "Etag", "Location", "Access-Control-Allow-Origin", "Strict-Transport-Security", "X-Cache", "x-eridian-site", "Connection", "Transfer-Encoding", "bad name"} {
		bad := l.spec(l.name("badhdr"), one, nil, upstream("p", l.p, "", 30))
		bad.Headers = &apiv1.HeaderRules{HeaderEdits: apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: h, Value: "x"}}}}
		err := l.c.do("POST", "/api/v1/services", bad, nil, 0)
		t.want(err != nil && strings.Contains(err.Error(), "headers.set[0]"), "%s: %v", h, err)
	}
	bad := l.spec(l.name("badhdr"), one, nil, upstream("p", l.p, "", 30))
	bad.Headers = &apiv1.HeaderRules{HeaderEdits: apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "X-A", Value: "a\r\nSet-Cookie: x=1"}}}}
	err := l.c.do("POST", "/api/v1/services", bad, nil, 0)
	t.want(err != nil && strings.Contains(err.Error(), "headers.set[0]"), "line break in a value: %v", err)
	r.check(len(t.bad) == 0, "headers the edge owns, and line breaks, are refused with the field", "%s", t)

	flowCORS(l, origin)
}

func flowCORS(l *lab, origin func(int, string) reply) {
	r, e, one := l.rep, l.a1, []edge{l.a1}
	const app, app2, stranger = "https://app.example", "https://app2.example:8443", "https://evil.example"
	mk := func(name string, c *apiv1.CORS) *service {
		spec := l.spec(l.name(name), one, &apiv1.CachePolicy{DefaultTTLSeconds: 600}, upstream("p", l.p, "", 30))
		spec.CORS = c
		return l.publish(spec, one)
	}
	any := mk("cors-any", &apiv1.CORS{Origins: []string{"*"}})
	list := mk("cors-list", &apiv1.CORS{Origins: []string{app, app2}, AllowHeaders: []string{"X-Token", "Range"}, ExposeHeaders: []string{"Content-Range"}})
	acao := func(a answer) string { return strings.Join(a.h.Values("Access-Control-Allow-Origin"), "|") }

	p := l.path("cors")
	l.p.set(p, origin(200, "max-age=600"))
	t := &tally{}
	for i, x := range []struct {
		svc          *service
		origin, want string
	}{{any, app, "*"}, {any, "", "*"}, {list, app, app}, {list, app2, app2}, {list, stranger, ""}, {list, "null", ""}, {list, "", ""}, {list, "HTTPS://APP.EXAMPLE", ""}, {list, app, app}} {
		var hdr []string
		if x.origin != "" {
			hdr = []string{"Origin", x.origin}
		}
		a := l.get(e, x.svc, p, hdr...)
		t.want(a.status == 200 && acao(a) == x.want && strings.Contains(strings.Join(a.h.Values("Vary"), ","), "Origin") && a.h.Get("Access-Control-Allow-Credentials") == "" &&
			(a.cache() == "HIT") == (i != 0 && i != 2), "origin %q: allow %q want %q, Vary %v, %s", x.origin, acao(a), x.want, a.h.Values("Vary"), a.cache())
	}
	r.check(len(t.bad) == 0 && l.p.count(p) == 2, "* and origin list: right answer for each origin from one cached copy, though the origin says Vary: Origin", "%s; origin requests %d for 2 services", t, l.p.count(p))

	p = l.path("preflight")
	pre := func(s *service, origin, headers string) answer {
		h := []string{"Origin", origin, "Access-Control-Request-Method", "GET"}
		if headers != "" {
			h = append(h, "Access-Control-Request-Headers", headers)
		}
		return l.do(e, s, "OPTIONS", p, h...)
	}
	a, b, c, d := pre(list, app, "x-token, range"), pre(list, app, "x-token, x-other"), pre(list, stranger, ""), pre(l.basic(), app, "")
	opt := l.do(e, list, "OPTIONS", p, "Origin", app)
	r.check(a.status == 204 && acao(a) == app && a.h.Get("Access-Control-Allow-Methods") == "GET, HEAD" && a.h.Get("Access-Control-Allow-Headers") == "X-Token, Range" && a.h.Get("Access-Control-Max-Age") == "600" &&
		b.status == 204 && b.h.Get("Access-Control-Allow-Headers") == "" && c.status == 204 && acao(c) == "" && d.status == 405 && opt.status == 405 && l.p.count(p) == 0,
		"preflight: answered at the edge, headers all or none, never asked of the origin", "listed %d allow %q headers %q; one unknown header %q; stranger allow %q; service without cors %d; plain OPTIONS %d; origin requests %d",
		a.status, acao(a), a.h.Get("Access-Control-Allow-Headers"), b.h.Get("Access-Control-Allow-Headers"), acao(c), d.status, opt.status, l.p.count(p))

	l.p.set(p, reply{status: 404, hdr: map[string]string{"Cache-Control": "no-store"}, body: []byte("no")})
	a, b = l.get(e, list, p, "Origin", app), l.do(e, list, "DELETE", p, "Origin", app)
	l.p.stop()
	c = l.get(e, list, l.path("down"), "Origin", app)
	must(l.p.start())
	r.check(a.status == 404 && acao(a) == app && b.status == 405 && acao(b) == app && c.status == 502 && acao(c) == app, "errors have the CORS headers too, so a script can read them",
		"404 %q, 405 %q, 502 %q", acao(a), acao(b), acao(c))
	p = l.path("cors-range")
	l.p.set(p, origin(200, "max-age=600"))
	l.get(e, list, p)
	a = l.get(e, list, p, "Origin", app, "Range", "bytes=0-1")
	b = l.get(e, list, p, "Origin", app, "If-None-Match", `*`)
	r.check(a.status == 206 && acao(a) == app && a.h.Get("Access-Control-Expose-Headers") == "Content-Range" && b.status == 304 && acao(b) == app, "206 and 304 have the CORS headers",
		"206 allow %q expose %q; %d allow %q", acao(a), a.h.Get("Access-Control-Expose-Headers"), b.status, acao(b))
}

// ---- flow 15: negative cache ----

func flowNegative(l *lab) {
	r, e, one := l.rep, l.a1, []edge{l.a1}
	pol := func() *apiv1.CachePolicy {
		return &apiv1.CachePolicy{DefaultTTLSeconds: 600, Negative: &apiv1.NegativeCache{NotFoundTTLSeconds: 60, RedirectTTLSeconds: 60}}
	}
	spec := l.spec(l.name("neg"), one, pol(), upstream("p", l.p, "", 30))
	spec.Domains = append(spec.Domains, "alt-"+spec.Domains[0])
	s := l.publish(spec, one)
	five := func(s *service, p string) (last answer) {
		for range 5 {
			last = l.get(e, s, p)
		}
		return last
	}
	t, off := &tally{}, &tally{}
	for _, x := range []struct {
		status int
		cc     string
		cookie bool
		want   int // origin requests for 5 of clients
	}{{404, "", false, 1}, {410, "max-age=600", false, 1}, {301, "", false, 1}, {308, "max-age=600", false, 1}, {404, "no-store", false, 5}, {404, "private", false, 5}, {301, "no-store", false, 5}, {404, "", true, 5},
		{302, "max-age=600", false, 5}, {307, "max-age=600", false, 5}, {403, "max-age=600", false, 5}, {400, "max-age=600", false, 5}} {
		rp := reply{status: x.status, hdr: map[string]string{"Location": "/elsewhere"}, body: []byte("no")}
		if x.cc != "" {
			rp.hdr["Cache-Control"] = x.cc
		}
		if x.cookie {
			rp.cookies = []string{"a=b"}
		}
		p, q := l.path("status"), l.path("status")
		l.p.set(p, rp)
		l.p.set(q, rp)
		a, b := five(s, p), five(l.basic(), q)
		kept := x.want == 1
		t.want(a.status == x.status && string(a.body) == "no" && a.h.Get("Location") == "/elsewhere" && l.p.count(p) == x.want && (a.cache() == "HIT") == kept && (!kept || a.h.Get("Age") != ""),
			"%d %q cookie %t: %s, origin requests %d want %d", x.status, x.cc, x.cookie, a, l.p.count(p), x.want)
		off.want(b.status == x.status && l.p.count(q) == 5 && b.cache() == "BYPASS", "%d %q: %s, origin requests %d", x.status, x.cc, b, l.p.count(q))
	}
	r.check(len(t.bad) == 0, "404, 410, 301 and 308 are kept; no-store, private, cookies and other statuses are not", "%s", t)
	r.check(len(off.bad) == 0, "without the setting every such answer still comes from the origin", "%s", off)

	short := l.spec(l.name("neg-short"), one, pol(), upstream("p", l.p, "", 30))
	short.Cache.Negative.NotFoundTTLSeconds = 2
	ss := l.publish(short, one)
	p, q := l.path("setting"), l.path("maxage")
	l.p.set(p, reply{status: 404, hdr: map[string]string{"Cache-Control": "max-age=600"}})
	l.p.set(q, reply{status: 404, hdr: map[string]string{"Cache-Control": "max-age=1"}})
	five(ss, p)
	five(s, q)
	time.Sleep(2300 * time.Millisecond)
	five(ss, p)
	five(s, q)
	r.check(l.p.count(p) == 2 && l.p.count(q) == 2, "kept for the setting at most, shorter when the origin says so", "setting 2 s, origin 600 s: %d origin requests over 2.3 s; setting 60 s, origin 1 s: %d", l.p.count(p), l.p.count(q))

	// Purge: exact, folder, all; a new object appears.
	dir := l.path("purged")
	paths := []string{dir + "/a", dir + "/b", dir + "/c"}
	set := func(rp reply) {
		for _, p := range paths {
			l.p.set(p, rp)
		}
	}
	state := func() (out string) {
		for _, p := range paths {
			out += fmt.Sprint(l.get(e, s, p).status, " ")
		}
		return out
	}
	set(reply{status: 404, hdr: map[string]string{}})
	was := state()
	set(page("text/plain", "v1", 600, []byte("new")))
	still := state()
	l.purge(s, apiv1.CachePurgeRequest{Paths: slices.Clone(paths[:1])})
	afterOne := state()
	l.purge(s, apiv1.CachePurgeRequest{Prefixes: []string{dir + "/"}})
	afterDir := state()
	a := l.get(e, s, paths[1])
	r.check(was == "404 404 404 " && still == was && afterOne == "200 404 404 " && afterDir == "200 200 200 " && a.is("HIT", "new"), "purge reaches kept answers; the new object is then cached",
		"kept %s; object published %s; after purging one path %s; after the folder %s", was, still, afterOne, afterDir)

	// An object that existed: expired, then gone or moved.
	t = &tally{}
	for _, status := range []int{404, 410, 301, 308} {
		p := l.path("was-there")
		l.p.set(p, page("text/plain", "v1", 1, []byte("old")))
		l.get(e, s, p)
		time.Sleep(1300 * time.Millisecond)
		l.p.set(p, reply{status: status, hdr: map[string]string{"Location": "/elsewhere"}})
		n := l.p.count(p)
		a := five(s, p)
		t.want(a.status == status && l.p.count(p)-n == 1, "%d: last %s, %d origin requests for 5 of clients", status, a, l.p.count(p)-n)
	}
	r.check(len(t.bad) == 0, "an object that was cached and is gone or moved now: that answer is kept as well", "%s", t)

	// Host and scheme.
	p = l.path("host")
	l.p.on(p, func(q *http.Request) reply {
		return reply{status: 301, hdr: map[string]string{"Location": "http://" + q.Header.Get("X-Forwarded-Host") + "/x"}}
	})
	alt := &service{id: s.id, host: spec.Domains[1], edges: one}
	five(s, p)
	a, b := five(alt, p), l.get(e, s, p)
	r.check(a.h.Get("Location") == "http://"+alt.host+"/x" && b.h.Get("Location") == "http://"+s.host+"/x" && l.p.count(p) == 2, "a redirect is kept for each host on its own", "%s and %s; origin requests %d",
		b.h.Get("Location"), a.h.Get("Location"), l.p.count(p))

	p = l.path("crowd-404")
	l.p.set(p, reply{status: 404, body: []byte("no"), delay: 500 * time.Millisecond})
	ok := 0
	for _, a := range l.rush(crowd, e, s, p) {
		if a.status == 404 && string(a.body) == "no" {
			ok++
		}
	}
	r.check(ok == crowd && l.p.count(p) == 1, "many clients at once for a missing object: one origin request", "%d of %d answered 404, origin requests %d", ok, crowd, l.p.count(p))

	// A flood of junk paths.
	cache := filepath.Join(l.abs, "route", e.name, "edge", "cache")
	good := l.path("good")
	l.p.set(good, page("text/plain", "v1", 600, []byte("good")))
	l.get(e, s, good)
	before, files := dirBytes(cache), countFiles(cache)
	junk := l.path("junk")
	l.p.setDefault(func(*http.Request) reply { return reply{status: 404, body: bytes.Repeat([]byte("x"), 2000)} })
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			for i := range 250 {
				l.get(e, s, fmt.Sprintf("%s-%d-%d", junk, w, i))
			}
		})
	}
	wg.Wait()
	a = l.get(e, s, good)
	r.check(a.is("HIT", "good") && dirBytes(cache) == before && countFiles(cache) == files, "4000 junk paths: good objects stay, nothing is written to disk", "good object %s; cache %d bytes in %d files before and %d in %d after", a, before, files, dirBytes(cache), countFiles(cache))
	l.p.reset()

	// A rule that bypasses the cache also skips kept answers.
	must(l.change(s, "", func(q *apiv1.ServiceRequest) {
		q.Rules = []apiv1.PathRule{{Name: "live", Match: apiv1.PathMatch{Kind: apiv1.PathMatchPrefix, Path: "/live/"}, Cache: &apiv1.PathCache{Mode: apiv1.PathCacheBypass}}}
	}))
	p = "/live" + l.path("x")
	l.p.set(p, reply{status: 404, body: []byte("no")})
	a = five(s, p)
	r.check(a.status == 404 && a.cache() == "BYPASS" && l.p.count(p) == 5, "path rule with cache bypass: 404s are not kept", "%s, origin requests %d", a, l.p.count(p))
}

func countFiles(dir string) (n int) {
	filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// ---- flow 16: path rules and the request check ----

func flowRules(l *lab) {
	r, e, one := l.rep, l.a1, []edge{l.a1}
	spec := l.spec(l.name("rules"), one, &apiv1.CachePolicy{DefaultTTLSeconds: 600, Negative: &apiv1.NegativeCache{NotFoundTTLSeconds: 30}}, upstream("p", l.p, "", 30))
	set := func(v string) *apiv1.HeaderEdits {
		return &apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "X-Rule", Value: v}}}
	}
	match := func(k apiv1.PathMatchKind, p string) apiv1.PathMatch { return apiv1.PathMatch{Kind: k, Path: p} }
	redirect := func(to string, status int, rest, query bool) *apiv1.PathRedirect {
		return &apiv1.PathRedirect{To: to, Status: status, KeepRest: rest, KeepQuery: query}
	}
	spec.Headers = &apiv1.HeaderRules{HeaderEdits: apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "X-Rule", Value: "service"}, {Name: "X-All", Value: "1"}}}}
	spec.CORS = &apiv1.CORS{Origins: []string{"https://app.example"}}
	spec.Rules = []apiv1.PathRule{
		{Name: "one-page", Match: match(apiv1.PathMatchExact, "/docs/v1/special"), Headers: set("exact")},
		{Name: "old-docs", Match: match(apiv1.PathMatchPrefix, "/docs/v1/"), Redirect: redirect("/docs/v2/", 0, true, true)},
		{Name: "moved", Match: match(apiv1.PathMatchExact, "/moved"), Redirect: redirect("https://other.example/x?a=1", 302, false, true)},
		{Name: "gone-site", Match: match(apiv1.PathMatchPrefix, "/out/"), Redirect: redirect("https://other.example", 301, true, false)},
		{Name: "short", Match: match(apiv1.PathMatchPrefix, "/ttl/"), Cache: &apiv1.PathCache{Mode: apiv1.PathCacheTTL, TTLSeconds: 2}, Headers: set("ttl")},
		{Name: "live", Match: match(apiv1.PathMatchPrefix, "/live/"), Cache: &apiv1.PathCache{Mode: apiv1.PathCacheBypass}},
		{Name: "scripts", Match: match(apiv1.PathMatchSuffix, ".js"), Headers: set("suffix")},
		{Name: "never", Match: match(apiv1.PathMatchSuffix, "special.js"), Headers: set("second match")},
	}
	s := l.publish(spec, one)

	t := &tally{}
	for _, x := range []struct {
		path     string
		status   int
		loc      string
		rule     string // X-Rule of content
		location bool
	}{
		{"/docs/v1/special", 200, "", "exact", false},
		{"/docs/v1/a/b%20c?x=1&y=%2F", 308, "/docs/v2/a/b%20c?x=1&y=%2F", "", true},
		{"/docs%2Fv1/a", 308, "/docs/v2/a", "", true},
		{"/docs/v1/", 308, "/docs/v2/", "", true},
		{"/docs/V1/a", 200, "", "service", false},
		{"/docs/v1//evil.example/x", 307, "/docs/v1/evil.example/x", "", false},
		{"/docs/v1/%5Cevil.example", 404, "", "", false},
		{"/docs/v1/../x", 307, "/docs/x", "", false}, // the listener cleans paths before any rule
		{"/docs/v1/%2Fevil.example/x", 308, "/docs/v2/evil.example/x", "", true},
		{"/docs/v1/a%0d%0aSet-Cookie:x", 404, "", "", false},
		{"/moved?b=2", 302, "https://other.example/x?a=1&b=2", "", true},
		{"/out/.evil.example/x?q=1", 301, "https://other.example/.evil.example/x", "", true},
		{"/out/@evil.example", 301, "https://other.example/%40evil.example", "", true},
		{"/app/main.js", 200, "", "suffix", false},
		{"/app/special.js", 200, "", "suffix", false},
		{"/app/main.JS", 200, "", "service", false},
		{"/plain", 200, "", "service", false},
	} {
		a := l.get(e, s, x.path)
		loc := a.h.Get("Location")
		t.want(a.status == x.status && loc == x.loc && (x.status != 200 || a.h.Get("X-Rule") == x.rule) && (!x.location || a.h.Get("Cache-Control") == "max-age=300") && a.h.Get("Set-Cookie") == "",
			"%s: %d Location %q X-Rule %q want %d %q %q", x.path, a.status, loc, a.h.Get("X-Rule"), x.status, x.loc, x.rule)
	}
	r.check(len(t.bad) == 0, "first match wins; exact, prefix and suffix; redirects keep rest and query and never leave the target host", "%s", t)

	p, q, live := "/ttl"+l.path("long"), "/ttl"+l.path("nostore"), "/live"+l.path("x")
	l.p.set(p, etagged("v1", 3600, []byte("x")))
	l.p.set(q, reply{hdr: map[string]string{"Cache-Control": "no-store"}, body: []byte("x")})
	l.get(e, s, p)
	a := l.get(e, s, p)
	time.Sleep(2300 * time.Millisecond)
	b := l.get(e, s, p)
	l.get(e, s, q)
	c := l.get(e, s, q)
	l.get(e, s, live)
	d := l.get(e, s, live)
	r.check(a.cache() == "HIT" && b.cache() == "REVALIDATED" && c.cache() == "BYPASS" && d.cache() == "BYPASS" && l.p.count(live) == 2, "cache rules: ttl replaces the origin's time but not no-store; bypass never stores",
		"ttl 2 s, origin 3600 s: %s, after 2.3 s %s; no-store %s; bypass %s with %d origin requests", a.cache(), b.cache(), c.cache(), d.cache(), l.p.count(live))
	must(l.change(s, "", func(q *apiv1.ServiceRequest) {
		q.Rules[5].Cache = &apiv1.PathCache{Mode: apiv1.PathCacheTTL, TTLSeconds: 60}
	}))
	l.get(e, s, live)
	a = l.get(e, s, live)
	must(l.change(s, "", func(q *apiv1.ServiceRequest) { q.Rules[5].Cache = &apiv1.PathCache{Mode: apiv1.PathCacheBypass} }))
	b = l.get(e, s, live)
	r.check(a.cache() == "HIT" && b.cache() == "BYPASS", "a rule changed to bypass does not answer from the copy cached before", "with ttl %s, with bypass %s", a.cache(), b.cache())

	t = &tally{}
	for name, rules := range map[string][]apiv1.PathRule{
		"to itself":       {{Name: "a", Match: match(apiv1.PathMatchExact, "/a"), Redirect: redirect("/a", 0, false, false)}},
		"two rules":       {{Name: "a", Match: match(apiv1.PathMatchExact, "/a"), Redirect: redirect("/b", 0, false, false)}, {Name: "b", Match: match(apiv1.PathMatchExact, "/b"), Redirect: redirect("/a", 0, false, false)}},
		"below itself":    {{Name: "a", Match: match(apiv1.PathMatchPrefix, "/a/"), Redirect: redirect("/a/b/", 0, true, false)}},
		"through own URL": {{Name: "a", Match: match(apiv1.PathMatchPrefix, "/a/"), Redirect: redirect("http://loop.flow.test/a/", 0, false, false)}},
	} {
		bad := l.spec("loop", one, nil, upstream("p", l.p, "", 30))
		bad.Rules = rules
		err := l.c.do("POST", "/api/v1/services", bad, nil, 0)
		t.want(err != nil && strings.Contains(err.Error(), "redirect_loop") || name == "below itself" && err != nil && strings.Contains(err.Error(), "redirect.to"), "%s: %v", name, err)
	}
	r.check(len(t.bad) == 0, "redirects that lead back are refused", "%s", t)

	flowEdgeCheck(l, s)
}

// flowEdgeCheck compares POST edge-check with what the edge does.
func flowEdgeCheck(l *lab, s *service) {
	r, e := l.rep, l.a1
	t := &tally{}
	l.p.setDefault(func(*http.Request) reply {
		return reply{hdr: map[string]string{"Content-Type": "text/plain"}, body: []byte("x")}
	})
	seen := func() (n int) {
		l.p.mu.Lock()
		defer l.p.mu.Unlock()
		for _, q := range l.p.reqs {
			n += len(q)
		}
		return n
	}
	for _, x := range []struct{ method, path, origin string }{{"GET", "/plain", ""}, {"HEAD", "/plain", ""}, {"POST", "/plain", ""}, {"GET", "/docs/v1/a%20b?x=1", ""}, {"GET", "/docs%2Fv1/a", ""}, {"GET", "/docs/v1/%5Cx", ""},
		{"GET", "/docs/v1/special", ""}, {"GET", "/moved?b=2", ""}, {"GET", "/out/a?b", ""}, {"GET", "/ttl/x", ""}, {"GET", "/live/x", ""}, {"GET", "/app/special.js", ""}, {"GET", "/plain", "https://app.example"},
		{"GET", "/moved", "https://app.example"}, {"OPTIONS", "/plain", "https://app.example"}, {"OPTIONS", "/plain", "https://evil.example"}} {
		n := seen()
		var ck apiv1.EdgeCheck
		must(l.c.do("POST", "/api/v1/services/"+s.id+"/edge-check", apiv1.EdgeCheckRequest{Schema: apiv1.SchemaEdgeCheckRequest, URL: "http://" + s.host + x.path, Method: x.method, Origin: x.origin, ClientIP: "127.0.0.1"}, &ck, 0))
		quiet := seen() == n
		var hdr []string
		if x.origin != "" {
			hdr = []string{"Origin", x.origin}
			if x.method == "OPTIONS" {
				hdr = append(hdr, "Access-Control-Request-Method", "GET")
			}
		}
		a := l.do(e, s, x.method, x.path, hdr...)
		diff := []string{}
		for _, h := range ck.Headers {
			if h.Name != "Content-Length" && !slices.Contains(a.h.Values(h.Name), h.Value) {
				diff = append(diff, fmt.Sprintf("%s: %q, edge %q", h.Name, h.Value, a.h.Values(h.Name)))
			}
		}
		for _, k := range []string{"Access-Control-Allow-Origin", "Vary", "X-Rule", "X-All"} {
			if a.h.Get(k) != "" && !slices.ContainsFunc(ck.Headers, func(h apiv1.HeaderValue) bool { return h.Name == k }) {
				diff = append(diff, "check lacks "+k)
			}
		}
		t.want(quiet && ck.Status == a.status && ck.Location == a.h.Get("Location") && len(diff) == 0, "%s %s: check %d %q, edge %d %q, headers %v, origin left alone %t",
			x.method, x.path, ck.Status, ck.Location, a.status, a.h.Get("Location"), diff, quiet)
	}
	r.check(len(t.bad) == 0, "edge-check says what the edge does: status, location and headers", "%s", t)
	check := func(path string) (ck apiv1.EdgeCheck) {
		must(l.c.do("POST", "/api/v1/services/"+s.id+"/edge-check", apiv1.EdgeCheckRequest{Schema: apiv1.SchemaEdgeCheckRequest, URL: "http://" + s.host + path}, &ck, 0))
		return ck
	}
	ttl, live, first := check("/ttl/x"), check("/live/x"), check("/app/special.js")
	r.check(ttl.Cache != nil && ttl.Cache.TTLSeconds == 2 && ttl.Cache.TTLFrom == "rule" && ttl.Cache.NotFoundTTLSeconds == 30 && live.Cache != nil && live.Cache.Mode == apiv1.EdgeCheckBypass && first.Rule != nil && first.Rule.Name == "scripts" && first.Rule.Index == 6,
		"edge-check names the matched rule and the cache decision", "ttl %+v; live %+v; /app/special.js rule %+v", ttl.Cache, live.Cache, first.Rule)
}

// ---- flow 17: access logs ----

// tail reads the last lines of s's log on e through the controller.
func (l *lab) tail(e edge, s *service, n int) (out []apiv1.AccessLogLine, raw string) {
	res, err := l.c.hc.Get(l.c.base + "/api/v1/services/" + s.id + "/access-log/content?node_id=" + e.id + "&tail=" + strconv.Itoa(n))
	must(err)
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		return nil, fmt.Sprintf("%d %s", res.StatusCode, b)
	}
	for line := range strings.Lines(string(b)) {
		var x apiv1.AccessLogLine
		must(json.Unmarshal([]byte(line), &x))
		out = append(out, x)
	}
	return out, string(b)
}

func (l *lab) logList(s *service) (out apiv1.AccessLogList) {
	must(l.c.do("GET", "/api/v1/services/"+s.id+"/access-log", nil, &out, 0))
	return out
}

func flowLogs(l *lab) {
	r, e, both := l.rep, l.a1, []edge{l.a1, l.small}
	spec := l.spec(l.name("logs"), both, &apiv1.CachePolicy{DefaultTTLSeconds: 600}, upstream("p", l.p, "", 2))
	spec.AccessLog = &apiv1.AccessLog{Enabled: true}
	spec.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzipBr}
	spec.Rules = []apiv1.PathRule{{Name: "moved", Match: apiv1.PathMatch{Kind: apiv1.PathMatchPrefix, Path: "/old/"}, Redirect: &apiv1.PathRedirect{To: "/new/", KeepQuery: true}}}
	s := l.publish(spec, both)
	body := text("log", 50_000)
	p := l.path("page") + "/ä b.html"
	esc := (&url.URL{Path: p}).EscapedPath()
	l.p.set(p, page("text/html", "v1", 600, body))
	const canary = "canary-9f2c"
	hdr := []string{"User-Agent", "flow/1 " + strings.Repeat("u", 400), "Referer", "https://user:pw-" + canary + "@ref.example:8443/page?token=" + canary, "Cookie", "sid=" + canary, "Authorization", "Bearer " + canary, "X-Forwarded-For", "203.0.113.9"}
	q := "?token=" + canary
	l.get(e, s, esc+q, hdr...)
	l.variant(e, s, esc+q, "br")
	l.get(e, s, "/marker"+q)
	br := l.get(e, s, esc+q, append(hdr, "Accept-Encoding", "br")...)
	l.get(e, s, esc+q, append(hdr, "Range", "bytes=0-99")...)
	l.get(e, s, esc+q, append(hdr, "If-None-Match", `"v1"`)...)
	l.do(e, s, "HEAD", esc+q, hdr...)
	l.get(e, s, "/old/x"+q, hdr...)
	l.do(e, s, "POST", esc+q, hdr...)
	missing := l.path("missing")
	l.p.set(missing, reply{status: 404, body: []byte("nope")})
	l.get(e, s, missing+q, hdr...)
	l.p.set(l.path("x"), reply{})

	want := []struct {
		method, path, cache, enc, rng, rule, refused string
		status                                       int
		bytes                                        int64
	}{
		{"GET", p, "HIT", "br", "", "", "", 200, int64(len(br.body))},
		{"GET", p, "HIT", "", "bytes=0-99", "", "", 206, 100},
		{"GET", p, "HIT", "", "", "", "", 304, 0},
		{"HEAD", p, "HIT", "", "", "", "", 200, 0},
		{"GET", "/old/x", "", "", "", "moved", "", 308, 0},
		{"POST", p, "", "", "", "", "method", 405, -1},
		{"GET", missing, "BYPASS", "", "", "", "", 404, 4},
	}
	var lines []apiv1.AccessLogLine
	var raw string
	l.poll(15*time.Second, func() bool {
		lines, raw = l.tail(e, s, 200)
		i := slices.IndexFunc(lines, func(x apiv1.AccessLogLine) bool { return x.Path == "/marker" })
		if i < 0 {
			return false
		}
		lines = lines[i+1:]
		return len(lines) == len(want)
	})
	t := &tally{}
	t.want(len(lines) == len(want), "%d lines, want %d: %.300s", len(lines), len(want), raw)
	for i := range min(len(lines), len(want)) {
		x, w := lines[i], want[i]
		t.want(x.Method == w.method && x.Path == w.path && x.Cache == w.cache && x.Encoding == w.enc && x.Range == w.rng && x.Rule == w.rule && x.Refused == w.refused && x.Status == w.status && (w.bytes < 0 || x.Bytes == w.bytes) &&
			x.ServiceID == s.id && x.Host == s.host && x.ClientIP == "127.0.0.0" && x.RefererHost == "ref.example" && len(x.UserAgent) == 256 && x.Protocol == "HTTP/1.1" && x.TLS == "" && time.Since(x.Time) < time.Minute,
			"line %d: %+v want %+v", i, x, w)
	}
	r.check(len(t.bad) == 0, "one line per request with path, status, bytes, cache, encoding, range, rule and refusal", "%s", t)
	r.check(!strings.Contains(raw, canary) && !strings.Contains(raw, "203.0.113") && !strings.Contains(raw, "?"), "no query, cookie, authorization, full referer or X-Forwarded-For in any line", "%d bytes of log searched", len(raw))

	// Nothing lost, nothing double, on both edges under load.
	const workers, each = 8, 400
	load := l.path("load")
	start := time.Now()
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range each {
				l.get(both[i%2], s, load, "User-Agent", fmt.Sprintf("w%d-%d", w, i))
			}
		})
	}
	wg.Wait()
	took := time.Since(start)
	count := func() (n, dup int) {
		have := map[string]int{}
		for _, f := range []string{filepath.Join(l.abs, "route", e.name), filepath.Join(l.abs, "small")} {
			b, _ := os.ReadFile(filepath.Join(f, "edge", "logs", s.id, "current.jsonl"))
			for line := range strings.Lines(string(b)) {
				var x apiv1.AccessLogLine
				if json.Unmarshal([]byte(line), &x) == nil && x.Path == load {
					have[x.UserAgent]++
				}
			}
		}
		for _, c := range have {
			n += c
			if c > 1 {
				dup++
			}
		}
		return n, dup
	}
	var n, dup int
	l.poll(10*time.Second, func() bool { n, dup = count(); return n >= workers*each })
	r.check(n == workers*each && dup == 0, "every request under load has exactly one line", "%d requests in %s on two edges, %d lines, %d double", workers*each, took.Round(time.Millisecond), n, dup)

	// Files, a stopped server, a restart.
	ls := l.logList(s)
	ok := ls.Enabled && len(ls.Nodes) == 2
	name := ""
	for _, x := range ls.Nodes {
		ok = ok && x.State == apiv1.AccessLogNodeOK && x.Log != nil && len(x.Log.Files) >= 1 && x.Log.TotalBytes > 0 && x.Log.Dropped == 0
		if x.NodeID == e.id && x.Log != nil && len(x.Log.Files) > 0 {
			name = x.Log.Files[0].Name
		}
	}
	res, err := l.c.hc.Get(l.c.base + "/api/v1/services/" + s.id + "/access-log/content?node_id=" + e.id + "&file=" + name)
	must(err)
	whole, _ := io.ReadAll(res.Body)
	res.Body.Close()
	disk, _ := os.ReadFile(filepath.Join(l.abs, "route", e.name, "edge", "logs", s.id, "current.jsonl"))
	r.check(ok && res.StatusCode == 200 && bytes.Equal(whole, disk) && strings.HasPrefix(res.Header.Get("Content-Disposition"), "attachment"), "both servers list their files; a download is the file byte for byte",
		"%d servers; %s: %d, %d bytes, on disk %d", len(ls.Nodes), name, res.StatusCode, len(whole), len(disk))
	t = &tally{}
	for _, f := range []string{"../service.json", "service.json", "..%2F..%2Fsnapshot.json", "/etc/passwd", "20200101T000000Z.jsonl.gz", ""} {
		res, err := l.c.hc.Get(l.c.base + "/api/v1/services/" + s.id + "/access-log/content?node_id=" + e.id + "&file=" + f)
		must(err)
		res.Body.Close()
		t.want(res.StatusCode == 400 || res.StatusCode == 404 || res.StatusCode == 422, "%q: %d", f, res.StatusCode)
	}
	r.check(len(t.bad) == 0, "file names that are not in the list are refused", "%s", t)

	l.stopSmall(syscall.SIGKILL)
	state := apiv1.AccessLogNodeState("")
	took = l.poll(90*time.Second, func() bool {
		for _, x := range l.logList(s).Nodes {
			if x.NodeID == l.small.id {
				state = x.State
			}
		}
		return state == apiv1.AccessLogNodeOffline
	})
	l.startSmall()
	l.wait(30*time.Second, "the edge to serve again", func() bool { return l.get(l.small, s, "/after-kill").status == 200 })
	l.poll(30*time.Second, func() bool {
		lines, raw = l.tail(l.small, s, 1000)
		return len(lines) > 0 && lines[len(lines)-1].Path == "/after-kill"
	})
	r.check(state == apiv1.AccessLogNodeOffline && len(lines) == 1000 && lines[len(lines)-1].Path == "/after-kill", "a killed server is listed as offline; after its restart the log goes on",
		"state %q after %s; then %d lines, last %.60s", state, took.Round(time.Second), len(lines), strings.TrimSpace(raw[max(strings.LastIndex(strings.TrimSpace(raw), "\n"), 0):]))

	// Address forms, and off.
	t = &tally{}
	for mode, want := range map[apiv1.LogClientIP]string{apiv1.LogClientIPFull: "127.0.0.1", apiv1.LogClientIPNone: ""} {
		must(l.change(s, "", func(q *apiv1.ServiceRequest) { q.AccessLog.ClientIP = mode }))
		p := l.path("ip")
		l.get(e, s, p)
		l.poll(10*time.Second, func() bool { lines, _ = l.tail(e, s, 1); return len(lines) == 1 && lines[0].Path == p })
		t.want(len(lines) == 1 && lines[0].Path == p && lines[0].ClientIP == want, "%s: %+v", mode, lines)
	}
	must(l.change(s, "", func(q *apiv1.ServiceRequest) { q.AccessLog.Enabled = false }))
	p = l.path("off")
	l.get(e, s, p)
	time.Sleep(3 * time.Second)
	disk, _ = os.ReadFile(filepath.Join(l.abs, "route", e.name, "edge", "logs", s.id, "current.jsonl"))
	t.want(!bytes.Contains(disk, []byte(p)), "still written after it was turned off")
	r.check(len(t.bad) == 0, "client_ip full and none; turned off, nothing is written", "%s", t)

	var ev struct {
		Items []apiv1.Event `json:"items"`
	}
	must(l.c.do("GET", "/api/v1/events?type=service.access_log_read&order=desc&limit=500", nil, &ev, 0))
	reads := 0
	for _, x := range ev.Items {
		if x.Subject.ID == s.id {
			reads++
		}
	}
	r.check(reads > 0, "reads of the log are in the audit log", "%d service.access_log_read events of this service", reads)
}

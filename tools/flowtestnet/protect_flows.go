//go:build linux

package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

var protos = []string{"", "h1", "h2", "h3"}

func protoName(p string) string {
	if p == "" {
		return "http"
	}
	return p
}

// ---- 18s signed links ----

func (c *cluster) flowSigned() {
	s1, s2 := c.byName["sfo-edge-01"], c.byName["sfo-edge-02"]
	l1, l2 := c.lookups()[0], c.lookups()[1]
	k1, k2 := c.newKey("flow key 1"), c.newKey("flow key 2")

	ps := c.spec18("signed")
	ps.SignedURLs = &apiv1.SignedURLs{KeyIDs: []string{k1.id}, MaxLifetimeSeconds: 7200}
	sp := c.create(ps)
	fs := c.spec18("files")
	fs.Origin, fs.Cache, fs.IndexDocument = apiv1.ServiceOrigin{ShareID: c.share}, nil, "index.html"
	fs.TLS.RedirectHTTP = true
	fs.SignedURLs = &apiv1.SignedURLs{KeyIDs: []string{k1.id}}
	sf := c.create(fs)
	pz := c.zone(*sp, "zone.sp.flow.test", "sp.flow.test")
	fz := c.zone(*sf, "zone.sf.flow.test", "sf.flow.test")
	ph, fh := ps.Domains[0], fs.Domains[0]

	// Never unsigned, from the first answer on.
	bad := &tally{}
	c.until(60*time.Second, "signed services on every edge", func() bool {
		n := 0
		for _, e := range c.edges() {
			for _, h := range []string{ph, fh} {
				r := ask(e, "h2", h, "/index.html")
				bad.want(r.err != nil || r.status == 403 || r.status == 404 || r.status == 503, "%s %s", e.name, r)
				if r.reason() == "signature_missing" {
					n++
				}
			}
		}
		return n == 2*len(c.edges())
	})
	check("18.1", "signing turned on with a new service: no unsigned answer at any time", bad.ok(), "%s until every edge answered 403 signature_missing", bad)

	t := &tally{}
	page := link(sp.ID, k1, "/a dir/page.html", linkOpt{})
	for _, e := range c.edges() {
		for _, p := range protos {
			r := ask(e, p, ph, page)
			t.want(r.status == 200 && r.text() == originPage("/p18/signed/a dir/page.html"), "%s %s signed: %s", e.name, protoName(p), r)
			r = ask(e, p, ph, "/a%20dir/page.html")
			t.want(r.status == 403 && r.reason() == "signature_missing" && r.h.Get("Cache-Control") == "no-store", "%s %s unsigned: %s", e.name, protoName(p), r)
			if p == "" {
				continue // redirects to HTTPS, see 18.9
			}
			r = ask(e, p, fh, link(sf.ID, k1, "/docs/guide.txt", linkOpt{}))
			t.want(r.status == 200 && r.body == "guide\n", "%s %s share signed: %s", e.name, protoName(p), r)
			r = ask(e, p, fh, "/docs/guide.txt")
			t.want(r.status == 403 && r.reason() == "signature_missing", "%s %s share unsigned: %s", e.name, protoName(p), r)
		}
	}
	check("18.2", "HTTP, HTTPS, HTTP/2 and HTTP/3: signed links open proxy and share files, the same URL unsigned does not, also when cached", t.ok(), "%s on 4 edges", t)

	// Links made by the controller, the CLI and the sample code, through a zone.
	t = &tally{}
	made := map[string]string{"sample code": link(sp.ID, k1, "/p.txt", linkOpt{query: "v=2&w=a%2Fb"})}
	u, code, body := c.apiLink(c.owner, sp.ID, apiv1.SignedLinkRequest{Path: "/p.txt", Query: "v=2&w=a%2Fb", Host: pz.Hostname})
	if t.want(code == 201 && u != nil && u.Scheme == "https" && u.Host == pz.Hostname, "API: %d %s", code, body) {
		made["API"] = u.RequestURI()
	}
	cmd := exec.Command(c.bin, "sign-url", "--service", sp.ID, "--key-file", "-", "--path", "/p.txt", "--query", "v=2&w=a%2Fb", "--expires-in", "10m")
	cmd.Stdin = strings.NewReader(k1.text + "\n")
	out, err := cmd.Output()
	t.want(err == nil, "CLI: %v", err)
	made["CLI"] = noteSignature(strings.TrimSpace(string(out)))
	for who, u := range made {
		for i, l := range []*node{l1, l2} {
			for _, p := range protos[1:] {
				var h hop
				c.until(30*time.Second, "the zone to answer", func() bool { h = c.through(l, i == 0, pz.Hostname, u, p); return h.lookup.status == 307 })
				t.want(h.edge.status == 200 && h.edge.body == "origin /p18/signed/p.txt?v=2&w=a%2Fb\n", "%s via %s %s: %s", who, l.name, p, h)
			}
		}
	}
	h := c.through(l1, true, fz.Hostname, link(sf.ID, k1, "/a b/file one.txt", linkOpt{}), "h3")
	t.want(h.edge.status == 200 && h.edge.body == "spaces\n" && h.edge.proto == "HTTP/3.0", "share through a zone: %s", h)
	check("18.3", "links of the controller, `eridian sign-url` and the sample code work through lookup and edge", t.ok(), "%s; HTTP and HTTPS lookups, h1 h2 h3 edges", t)

	// A lookup tells nothing about files.
	t = &tally{}
	for _, l := range []*node{l1, l2} {
		for _, p := range []string{"/docs/guide.txt", "/docs/none.txt", "/.eridian/x"} {
			h := c.through(l, true, fz.Hostname, p, "h2")
			t.want(h.lookup.status == 307 && h.edge.status == 403 && h.edge.reason() == "signature_missing", "%s %s: %s", l.name, p, h)
		}
		h := c.through(l, true, fz.Hostname, link(sf.ID, k1, "/docs/none.txt", linkOpt{}), "h2")
		t.want(h.edge.status == 404, "%s signed but missing: %s", l.name, h)
	}
	check("18.4", "a lookup does not tell whether a file of a signed service exists", t.ok(), "%s", t)

	// Changed links.
	now := time.Now()
	good := link(sp.ID, k1, "/show/ep 1.txt", linkOpt{query: "a=1&b=2"})
	folder := link(sp.ID, k1, "/show/ep 1.txt", linkOpt{prefix: "/show/"})
	swap := func(u, from, to string) string {
		if !strings.Contains(u, from) {
			must(fmt.Errorf("%q not in the link", from))
		}
		return strings.Replace(u, from, to, 1)
	}
	exp := func(u string) string { v, _ := url.Parse(u); return v.Query().Get("eri_exp") }
	sig := func(u string) string { v, _ := url.Parse(u); return v.Query().Get("eri_sig") }
	flip := func(s string) string {
		b := []byte(s)
		if b[5] == 'A' {
			b[5] = 'B'
		} else {
			b[5] = 'A'
		}
		addSecret("changed signature", string(b))
		return string(b)
	}
	t = &tally{}
	for _, x := range []struct{ name, path, reason string }{
		{"as made", good, ""},
		{"parameters in front", "/show/ep%201.txt?eri_exp=" + exp(good) + "&eri_sig=" + sig(good) + "&a=1&b=2", ""},
		{"other path", swap(good, "ep%201", "ep%202"), "signature_invalid"},
		{"case of the path", swap(good, "/show/", "/SHOW/"), "signature_invalid"},
		{"query changed", swap(good, "a=1", "a=2"), "signature_invalid"},
		{"query added", good + "&c=3", "signature_invalid"},
		{"query order", swap(good, "a=1&b=2", "b=2&a=1"), "signature_invalid"},
		{"expiry later", swap(good, "eri_exp="+exp(good), "eri_exp="+strconv.FormatInt(now.Add(2*time.Hour).Unix(), 10)), "signature_invalid"},
		{"no expiry", swap(good, "&eri_exp="+exp(good), ""), "signature_invalid"},
		{"signature changed", swap(good, sig(good), flip(sig(good))), "signature_invalid"},
		{"signature cut", good[:len(good)-1], "signature_invalid"},
		{"signature empty", swap(good, "eri_sig="+sig(good), "eri_sig="), "signature_invalid"},
		{"signature twice", good + "&eri_sig=" + sig(good), "signature_invalid"},
		{"name in capitals", swap(good, "eri_sig", "ERI_SIG"), "signature_invalid"},
		{"name encoded", swap(good, "eri_sig", "eri%5Fsig"), "signature_invalid"},
		{"unknown eri_ name", good + "&eri_x=1", "signature_invalid"},
		{"other key", link(sp.ID, k2, "/show/ep 1.txt", linkOpt{}), "signature_invalid"},
		{"link of another service", link(sf.ID, k1, "/show/ep 1.txt", linkOpt{}), "signature_invalid"},
		{"folder", folder, ""},
		{"folder, deeper", swap(folder, "/show/ep%201.txt", "/show/x/y.txt"), ""},
		{"folder, any query", folder + "&q=1", ""},
		{"folder, outside", swap(folder, "/show/ep%201.txt", "/other/x.txt"), "signature_invalid"},
		{"folder, its name only", swap(folder, "/show/ep%201.txt", "/showcase.txt"), "signature_invalid"},
		{"folder claimed wider", swap(folder, "eri_prefix=%2Fshow%2F", "eri_prefix=%2F"), "signature_invalid"},
		{"this address", link(sp.ID, k1, "/ip.txt", linkOpt{ip: "127.0.0.1"}), ""},
		{"another address", link(sp.ID, k1, "/ip.txt", linkOpt{ip: "192.0.2.9"}), "link_wrong_address"},
		{"address left out", swap(link(sp.ID, k1, "/ip.txt", linkOpt{ip: "192.0.2.9"}), "&eri_ip=192.0.2.9", ""), "signature_invalid"},
		{"expired", link(sp.ID, k1, "/e.txt", linkOpt{in: -90 * time.Second}), "link_expired"},
		{"too long", link(sp.ID, k1, "/e.txt", linkOpt{in: 3 * time.Hour}), "link_too_long"},
		{"encoded slash", swap(link(sp.ID, k1, "/dir/x.txt", linkOpt{}), "/dir/x", "/dir%2Fx"), "encoded_slash"},
		{"encoded slash, small letter", swap(link(sp.ID, k1, "/dir/x.txt", linkOpt{}), "/dir/x", "/dir%2fx"), "encoded_slash"},
		{"encoded slash, unsigned", "/dir%2Fx.txt", "encoded_slash"},
		{"%252F is a name", link(sp.ID, k1, "/dir%2Fx.txt", linkOpt{}), ""},
		{"letters beyond ASCII", link(sp.ID, k1, "/ünï (1)&'a'=100%;x.txt", linkOpt{}), ""},
	} {
		for i, p := range protos {
			r := ask(c.edges()[i], p, ph, x.path)
			if x.reason == "" {
				t.want(r.status == 200, "%s, %s: %s", x.name, protoName(p), r)
			} else {
				t.want(r.status == 403 && r.reason() == x.reason && r.h.Get("Cache-Control") == "no-store", "%s, %s: %s want %s", x.name, protoName(p), r, x.reason)
			}
		}
	}
	check("18.5", "changed, foreign, bound, expired and encoded links: each refused with its reason", t.ok(), "%s", t)

	// The end of a link comes while it is used: 60 s after eri_exp.
	soon := link(sp.ID, k1, "/soon.txt", linkOpt{in: -52 * time.Second})
	first := ask(s1, "h2", ph, soon)
	end := c.until(30*time.Second, "the link to expire", func() bool { return ask(s1, "h2", ph, soon).reason() == "link_expired" })
	check("18.6", "a link works until its expiry plus 60 s, also for a cached object, then not", first.status == 200 && end < 15*time.Second && ask(s2, "h1", ph, soon).reason() == "link_expired",
		"52 s after eri_exp %d, refused %s later", first.status, end)

	// One cache entry for all links; the origin sees no parameter of ours.
	a := ask(s1, "h2", ph, link(sp.ID, k1, "/shared.html", linkOpt{query: "x=1"}))
	b := ask(s1, "", ph, link(sp.ID, k1, "/shared.html", linkOpt{query: "x=1", in: 100 * time.Second}))
	d := ask(s1, "h3", ph, "/shared.html?x=1&"+strings.SplitN(link(sp.ID, k1, "/", linkOpt{prefix: "/"}), "?", 2)[1])
	age := func(r response) int {
		_, v, _ := strings.Cut(r.h.Get("Cache-Control"), "private, max-age=")
		n, _ := strconv.Atoi(v)
		return n
	}
	check("18.7", "all links to a file share one cache entry; answers are private and end with the link", a.h.Get("X-Cache") == "MISS" && b.h.Get("X-Cache") == "HIT" && d.h.Get("X-Cache") == "HIT" && originHits("/p18/signed/shared.html") == 1 &&
		age(a) == 600 && age(b) > 90 && age(b) <= 100 && b.h.Get("Age") == "" && b.h.Get("Surrogate-Control") == "",
		"%s, %s, %s; origin requests %d; Cache-Control %q, link of 100 s %q, Age %q", a.h.Get("X-Cache"), b.h.Get("X-Cache"), d.h.Get("X-Cache"), originHits("/p18/signed/shared.html"), a.h.Get("Cache-Control"), b.h.Get("Cache-Control"), b.h.Get("Age"))

	// Creating links.
	t = &tally{}
	for _, x := range []struct {
		name, field string
		r           apiv1.SignedLinkRequest
	}{{"encoded slash", "path", apiv1.SignedLinkRequest{Path: "/a%2Fb"}}, {"no slash in front", "path", apiv1.SignedLinkRequest{Path: "a"}}, {"line break", "path", apiv1.SignedLinkRequest{Path: "/a\nb"}},
		{"reserved query", "query", apiv1.SignedLinkRequest{Path: "/a", Query: "eri_exp=1"}}, {"foreign host", "host", apiv1.SignedLinkRequest{Path: "/a", Host: "www.flow.test"}},
		{"longer than allowed", "expires_in_seconds", apiv1.SignedLinkRequest{Path: "/a", ExpiresInSeconds: 7201}}, {"folder without slash", "path", apiv1.SignedLinkRequest{Path: "/a", Scope: apiv1.SignedLinkPrefix}},
		{"address", "client_ip", apiv1.SignedLinkRequest{Path: "/a", ClientIP: "127.0.0.0/8"}}} {
		_, code, body := c.apiLink(c.owner, sp.ID, x.r)
		t.want(code == 400 && strings.Contains(body, `"field":"`+x.field+`"`), "%s: %d %s", x.name, code, body)
	}
	code, body = c.owner.call("POST", "/api/v1/services/"+c.web.ID+"/signed-links", 0, apiv1.SignedLinkRequest{Schema: apiv1.SchemaSignedLinkRequest, Path: "/a", ExpiresInSeconds: 60}, nil)
	t.want(code == 422 && strings.Contains(body, "not_signed"), "service without signing: %d %s", code, body)
	code, body = c.owner.call("POST", "/api/v1/services/"+sp.ID+"/signed-links", 0, map[string]any{"schema": apiv1.SchemaSignedLinkRequest, "path": "/a", "expires_in_seconds": 60, "clientip": "192.0.2.1"}, nil)
	t.want(code == 400 && strings.Contains(body, "unknown_field"), "misspelled field: %d %s", code, body)
	check("18.8", "wrong requests for links are refused with the field", t.ok(), "%s", t)

	// Redirects of the service itself keep the signature.
	t = &tally{}
	g := link(sf.ID, k1, "/docs/guide.txt", linkOpt{query: "z=1"})
	r := ask(s1, "", fh, g)
	t.want(r.status == 308 && strings.HasSuffix(r.h.Get("Location"), g), "HTTP to HTTPS: %d", r.status)
	dir := link(sf.ID, k1, "/docs", linkOpt{prefix: "/"})
	r = ask(s1, "h2", fh, dir)
	t.want(r.status == 301 && r.h.Get("Location") == strings.Replace(dir, "/docs?", "/docs/?", 1), "folder: %d", r.status)
	r = ask(s1, "h2", fh, link(sf.ID, k1, "/", linkOpt{}))
	t.want(r.status == 200 && strings.Contains(r.body, "flow test"), "index document: %s", r)
	check("18.9", "redirects from HTTP to HTTPS and to a folder keep the signature", t.ok(), "%s", t)

	c.rotateKeys(sp, k1, k2, ph)
	c.signedRestart(sp, sf, k2, k1, ph, fh, pz)
}

// rotateKeys goes from k1 to k2 while clients use links of both.
func (c *cluster) rotateKeys(sp *apiv1.Service, k1, k2 signingKey, host string) {
	es := c.edges()
	run := func(k signingKey) *load {
		return startLoad(8, func(w int) string {
			e, p := es[w%len(es)], protos[w%len(protos)]
			if r := ask(e, p, host, link(sp.ID, k, "/rotate.txt", linkOpt{in: time.Hour + time.Duration(w)*time.Second})); r.status != 200 {
				return e.name + " " + protoName(p) + " " + r.String()
			}
			return ""
		})
	}
	set := func(ids ...string) {
		c.mustEdit(sp.ID, "", func(r *apiv1.ServiceRequest) { r.SignedURLs.KeyIDs = ids })
		c.applied(sp.ID, es)
		time.Sleep(time.Second) // the key follows the snapshot
	}
	l := run(k1)
	set(k1.id, k2.id)
	n1, e1 := l.stop()
	l = run(k2)
	set(k2.id, k1.id) // new links of the controller use k2
	n2, e2 := l.stop()
	u, _, _ := c.apiLink(c.owner, sp.ID, apiv1.SignedLinkRequest{Path: "/rotate.txt"})
	both := ask(es[0], "h2", host, link(sp.ID, k1, "/rotate.txt", linkOpt{}))
	l = run(k2)
	set(k2.id)
	n3, e3 := l.stop()
	gone, api := ask(es[0], "h2", host, link(sp.ID, k1, "/rotate.txt", linkOpt{})), ask(es[0], "h2", host, u.RequestURI())
	check("18.10", "key rotation under traffic: add key 2, switch, remove key 1; no valid link fails", len(e1)+len(e2)+len(e3) == 0 && n1 > 20 && n2 > 20 && n3 > 20 && both.status == 200 && gone.reason() == "signature_invalid" && api.status == 200,
		"%d requests with links of key 1 while key 2 was added, %d and %d of key 2 while the order changed and key 1 went, %d failed%s; old link with both keys %d, after removal %s; controller's link made with key 2 %d",
		n1, n2, n3, len(e1)+len(e2)+len(e3), first(slices.Concat(e1, e2, e3)), both.status, gone.reason(), api.status)

	data, _ := json.Marshal(map[string]string{"key": newKeyText()})
	var sc apiv1.StoredCredential
	c.owner.must("GET", "/api/v1/credentials/"+k2.id, nil, &sc)
	rot, rbody := c.owner.call("POST", "/api/v1/credentials/"+k2.id+"/rotate", sc.Revision, apiv1.StoredCredentialRotation{Schema: apiv1.SchemaStoredCredentialRotation, Data: data, CredentialReauth: apiv1.CredentialReauth{Password: password}}, nil)
	del, dbody := c.owner.call("DELETE", "/api/v1/credentials/"+k2.id, sc.Revision, nil, nil)
	still := ask(es[0], "h2", host, link(sp.ID, k2, "/rotate.txt", linkOpt{}))
	check("18.11", "a key in use can be neither replaced nor deleted", rot == 422 && del == 422 && still.status == 200, "replace %d %.260s; delete %d %.260s; links still %d", rot, rbody, del, dbody, still.status)
}

// signedRestart: an edge has its keys in memory only.
func (c *cluster) signedRestart(sp, sf *apiv1.Service, k, old signingKey, ph, fh string, pz apiv1.ZoneRoute) {
	s1, s2 := c.byName["sfo-edge-01"], c.byName["sfo-edge-02"]
	signed := func(e *node) response { return ask(e, "h2", ph, link(sp.ID, k, "/r.txt", linkOpt{})) }
	open := func(e *node) response { return ask(e, "h2", ph, "/r.txt") }
	watch := func(e *node, d time.Duration, stop func() bool) (codes map[string]int, unsigned int) {
		codes = map[string]int{}
		for t0 := time.Now(); time.Since(t0) < d && !stop(); time.Sleep(10 * time.Millisecond) {
			if r := signed(e); r.err == nil {
				codes[fmt.Sprint(r.status)]++
			}
			if r := open(e); r.err == nil && r.status != 403 && r.status != 503 && r.status != 404 {
				unsigned++
			}
		}
		return codes, unsigned
	}
	s1.kill()
	c.start(&s1.proc)
	t0 := time.Now()
	codes, unsigned := watch(s1, 30*time.Second, func() bool { return signed(s1).status == 200 })
	check("18.12", "edge restarted, controller up: refuses until it has the keys, then serves; never unsigned", signed(s1).status == 200 && unsigned == 0 && codes["403"] == 0,
		"serves %s after the start; answers to valid links until then %v; unsigned served %d", time.Since(t0).Round(10*time.Millisecond), codes, unsigned)

	c.ctl.kill()
	time.Sleep(500 * time.Millisecond)
	stays := signed(s2)
	s1.kill()
	c.start(&s1.proc)
	c.until(20*time.Second, "the edge to answer", func() bool { return ask(s1, "h2", "www.flow.test", "/index.html").status == 200 })
	codes, unsigned = watch(s1, 4*time.Second, func() bool { return false })
	r := signed(s1)
	ok := waitFor(20*time.Second, func() bool {
		n := 0
		for range 6 {
			for _, l := range c.lookups() {
				h := c.through(l, true, pz.Hostname, link(sp.ID, k, "/zone.txt", linkOpt{}), "h2")
				if h.edge.status == 200 && h.node == s2 {
					n++
				}
			}
		}
		return n == 12
	})
	check("18.13", "edge restarted while the controller is down: signed services answer 503, others serve, zones use the other edge", stays.status == 200 && only(codes, "503") && unsigned == 0 && r.h.Get("Retry-After") != "" && ok,
		"not restarted edge %d; restarted edge %v, %s Retry-After %q; unsigned served %d; zone uses %s %t", stays.status, codes, r, r.h.Get("Retry-After"), unsigned, s2.name, ok)
	c.start(&c.ctl)
	c.waitController()
	back := time.Now()
	ok = waitFor(30*time.Second, func() bool { return signed(s1).status == 200 })
	check("18.14", "controller back: the edge gets its keys and serves signed links again", ok && ask(s1, "h2", ph, link(sp.ID, old, "/r.txt", linkOpt{})).reason() == "signature_invalid", "after %s; a removed key stays removed", time.Since(back).Round(100*time.Millisecond))
}

// ---- 18i access rules, countries, limits ----

func (c *cluster) flowAccess() {
	s1, s2 := c.byName["sfo-edge-01"], c.byName["sfo-edge-02"]
	from := func(e *node, proto, host, path, ip string, hdr ...string) response {
		addr := e.http
		if proto != "" {
			addr = e.https
		}
		return do(request{addr: addr, host: host, path: path, proto: proto, from: ip, hdr: hdr})
	}
	spec := c.spec18("ip")
	spec.Access = &apiv1.AccessRules{DenyIPs: []string{"127.0.3.0/24", "127.0.4.7"}}
	sv := c.create(spec)
	c.applied(sv.ID, c.edges())
	host := spec.Domains[0]
	table := func(t *tally, want map[string]string) {
		for ip, reason := range want {
			for i, p := range protos {
				r := from(c.edges()[i], p, host, "/x.txt", ip, "X-Forwarded-For", "127.0.0.1", "X-Real-IP", "127.0.0.1", "Forwarded", "for=127.0.0.1")
				t.want(reason == "" && r.status == 200 || reason != "" && r.status == 403 && r.reason() == reason && r.h.Get("Cache-Control") == "no-store", "%s over %s: %s want %q", ip, protoName(p), r, reason)
			}
		}
	}
	t := &tally{}
	table(t, map[string]string{"127.0.0.1": "", "127.0.3.1": "address_denied", "127.0.3.255": "address_denied", "127.0.4.7": "address_denied", "127.0.4.8": ""})
	c.mustEdit(sv.ID, "", func(r *apiv1.ServiceRequest) { r.Access.AllowIPs = []string{"127.0.3.0/25", "127.0.6.0/24"} })
	c.applied(sv.ID, c.edges())
	table(t, map[string]string{"127.0.0.1": "address_denied", "127.0.3.1": "address_denied", "127.0.6.9": "", "127.0.4.7": "address_denied"})
	check("18.20", "IP rules over HTTP, h1, h2 and h3: deny wins, an allow list closes the rest, forwarding headers have no effect", t.ok(), "%s", t)

	// ACME below a rule that refuses everybody.
	acl := c.spec18("acl")
	acl.Domains, acl.Listeners, acl.TLS = []string{"acl.flow.test"}, acl.Listeners[:1], nil
	acl.Access = &apiv1.AccessRules{DenyIPs: []string{"127.0.0.0/8"}}
	av := c.create(acl)
	c.applied(av.ID, c.edges())
	var crt apiv1.Certificate
	c.owner.must("POST", "/api/v1/certificates", apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "acl", Source: apiv1.CertificateManaged, Domains: acl.Domains}, &crt)
	issued := waitFor(90*time.Second, func() bool {
		c.owner.must("GET", "/api/v1/certificates/"+crt.ID, nil, &crt)
		return crt.State == apiv1.CertificateActive
	})
	r := ask(s1, "", "acl.flow.test", apiv1.ACMEChallengePath+"unknown-token")
	check("18.21", "a certificate is issued by HTTP-01 though the rules refuse every address", issued && r.status == 403 && ask(s1, "", "acl.flow.test", "/").reason() == "address_denied", "state %s; another challenge path %s", crt.State, r)

	c.countries(from)

	// Limits: each edge counts on its own, each address on its own.
	lim := c.spec18("limit")
	lim.RateLimit = &apiv1.RateLimit{Requests: 40, WindowSeconds: 60}
	lv := c.create(lim)
	c.applied(lv.ID, c.edges())
	lh := lim.Domains[0]
	burst := func(e *node, ip string, n int) (codes map[int]int, last response) {
		codes = map[int]int{}
		for i := range n {
			r := from(e, protos[i%len(protos)], lh, "/x.txt", ip)
			codes[r.status]++
			if r.status == 429 {
				last = r
			}
		}
		return codes, last
	}
	t0 := time.Now()
	a, refused := burst(s1, "127.0.5.1", 70)
	b, _ := burst(s1, "127.0.5.2", 30)
	d, _ := burst(s2, "127.0.5.1", 70)
	refill := int(time.Since(t0)/time.Second)*40/60 + 1
	wait, _ := strconv.Atoi(refused.h.Get("Retry-After"))
	check("18.25", "rate limit: counted per address over all protocols, and on each edge separately", a[200] >= 40 && a[200] <= 40+refill && a[200]+a[429] == 70 && b[200] == 30 && d[200] >= 40 && d[200] <= 40+refill &&
		wait >= 1 && wait <= 3 && refused.h.Get("Cache-Control") == "no-store" && strings.Contains(refused.body, "resource_exhausted"),
		"limit 40 a minute; one address on %s %v, another address there %v, the first one on %s %v; 429 Retry-After %d", s1.name, a, b, s2.name, d, wait)
	time.Sleep(time.Duration(wait) * time.Second)
	one := from(s1, "h2", lh, "/x.txt", "127.0.5.1")
	c.mustEdit(lv.ID, "", func(r *apiv1.ServiceRequest) { r.Description = "changed" })
	c.applied(lv.ID, c.edges())
	kept, _ := burst(s1, "127.0.5.1", 20)
	check("18.26", "after Retry-After a request passes; a new version of the service does not reset the count", one.status == 200 && kept[429] >= 10, "after %d s %d; 20 more after an edit %v", wait, one.status, kept)

	// A client far below the old limit is not refused by a new one.
	set := func(n, window int) {
		c.mustEdit(lv.ID, "", func(r *apiv1.ServiceRequest) { r.RateLimit = &apiv1.RateLimit{Requests: n, WindowSeconds: window} })
		c.applied(lv.ID, c.edges())
	}
	set(60, 60)
	old, _ := burst(s1, "127.0.5.3", 10)
	set(100, 1)
	fresh, last := burst(s1, "127.0.5.3", 5)
	check("18.27", "limit changed from 60 a minute to 100 a second: a client that had used 10 of 60 is not refused", old[200] == 10 && fresh[200] == 5, "before %v, right after the change %v, Retry-After %q", old, fresh, last.h.Get("Retry-After"))
}

func (c *cluster) countries(from func(e *node, proto, host, path, ip string, hdr ...string) response) {
	s1, s2 := c.byName["sfo-edge-01"], c.byName["sfo-edge-02"]
	target := apiv1.ServiceTargets{SiteIDs: []string{c.sites["SFO"].ID}}
	spec := c.spec18("country")
	spec.Targets = target
	rules := &apiv1.AccessRules{AllowCountries: []string{"DE"}, AllowIPs: []string{"127.0.2.77"}, DenyIPs: []string{"127.0.1.66"}}
	open := c.create(spec)
	sfo := []*node{s1, s2}
	c.applied(open.ID, sfo)
	host := spec.Domains[0]

	// A direct write must not close the service on servers without the data.
	code, body := c.edit(open.ID, "", func(r *apiv1.ServiceRequest) { r.Access = rules })
	refused := code >= 400 && code < 500 && strings.Contains(body, "country_database_loading") && strings.Contains(body, "draft")
	ruled := spec
	ruled.Access = rules
	d, pv := c.draft(open.ID, ruled)
	p := problem(pv, "country_database_loading")
	atFirst := p != nil && p.Severity == apiv1.SeverityError && !pv.Valid
	early, _ := c.release(d, apiv1.RolloutStrategy{}, "")
	still := from(s1, "h2", host, "/x.txt", "127.0.2.1")
	took := c.until(90*time.Second, "the servers to load the country database", func() bool { pv = c.preview(d); return pv.Valid })
	check("18.22", "country rules: a direct write is refused with the way out, a draft makes the servers load the database, then it can be published", refused && atFirst && early >= 400 && still.status == 200 && problem(pv, "country_database_traffic") != nil,
		"PUT %d %.200s; first preview valid %t, rollout then %d; valid %s later", code, body, !atFirst, early, took)

	t := &tally{}
	c.mustRelease(d, apiv1.RolloutStrategy{})
	c.until(40*time.Second, "the rollout to complete", func() bool { return c.rollout(open.ID).State == apiv1.RolloutCompleted })
	c.applied(open.ID, sfo)
	table := func(t *tally, nodes []*node, want map[string]string) {
		for _, e := range nodes {
			for ip, reason := range want {
				for _, p := range protos {
					r := from(e, p, host, "/x.txt", ip)
					t.want(reason == "" && r.status == 200 || reason != "" && r.status == 403 && r.reason() == reason, "%s %s over %s: %s want %q", e.name, ip, protoName(p), r, reason)
				}
			}
		}
	}
	want := map[string]string{"127.0.1.5": "", "127.0.1.66": "address_denied", "127.0.2.5": "country_denied", "127.0.2.77": "", "127.0.0.1": "country_denied"}
	table(t, sfo, want)

	// Rolled out back and forth, a server that joins, and restarts.
	changed := ruled
	changed.Access = &apiv1.AccessRules{AllowCountries: []string{"FR"}, AllowIPs: []string{"127.0.1.77"}, DenyIPs: []string{"127.0.2.66"}}
	d2, _ := c.draft(open.ID, changed)
	c.mustRelease(d2, canary(s1))
	c.until(40*time.Second, "stage 1", func() bool { return c.rollout(open.ID).StageCompleteAt != nil })
	table(t, []*node{s1}, map[string]string{"127.0.1.5": "country_denied", "127.0.1.77": "", "127.0.2.5": "", "127.0.2.66": "address_denied", "127.0.0.1": "country_denied"})
	table(t, []*node{s2}, want)
	code, body = c.act(open.ID, "rollback", "")
	t.want(code == 200, "rollback to other lists: %d %s", code, body)
	c.applied(open.ID, sfo)
	table(t, sfo, want)
	check("18.23", "country rules on every protocol, during a staged change of the lists and after its rollback", t.ok(), "%s", t)

	t = &tally{}
	n := c.configure("sfo-edge-05", "SFO", true)
	n.extra = true
	c.join(n)
	codes := map[string]int{}
	joined := c.until(90*time.Second, "the new server to serve the service", func() bool {
		r := from(n, "h2", host, "/x.txt", "127.0.2.5")
		if r.err == nil {
			codes[fmt.Sprint(r.status)]++
			t.want(r.status != 200, "a refused country was served: %s", r)
		}
		return from(n, "h2", host, "/x.txt", "127.0.1.5").status == 200
	})
	table(t, []*node{n}, want)
	c.ctl.kill()
	n.kill()
	c.start(&n.proc)
	c.until(20*time.Second, "the server to answer again", func() bool { return from(n, "h2", host, "/x.txt", "127.0.1.5").status == 200 })
	table(t, []*node{n}, want)
	c.start(&c.ctl)
	c.waitController()
	check("18.24", "a server that joins refuses until it has the database, and keeps it over a restart without the controller", t.ok(), "%s; serves %s after its start; answers to a refused country meanwhile %v", t, joined, codes)
	n.stop()
	c.delivery(n, apiv1.DeliveryHeld)
}

// ---- 18g guarded paths ----

// privatePaths are ways to ask for /private/x.txt on a service that has the
// prefix /.
var privatePaths = []string{"/private/x.txt", "/private", "/private/", "/PRIVATE/x.txt", "/Private/x.txt", "/%70rivate/x.txt", "/private%2Fx.txt", "/%50RIVATE%2fx.txt", "/private;v=1/x.txt", "/private;/x.txt",
	"/private./x.txt", "/private%20/x.txt", "/private::$DATA/x.txt", "/a/..;/private/x.txt", "/a;/..;/private/x.txt", "/.;/private/x.txt", "//private/x.txt", "/a/../private/x.txt", "/a/%2e%2e/private/x.txt", "/a%2F..%2Fprivate/x.txt",
	"/%2Fprivate/x.txt", "/%5Cprivate/x.txt", "/private%5Cx.txt", "/private%00/x.txt"}

// rawAsk sends path as it is, without the cleaning net/http clients do.
func rawAsk(e *node, proto, host, path string) response {
	addr, scheme := e.http, "http"
	if proto != "" {
		addr, scheme = e.https, "https"
	}
	req := &http.Request{Method: "GET", Host: host, Header: http.Header{}, URL: &url.URL{Scheme: scheme, Host: addr, Opaque: "//" + host + path}}
	return roundTrip(request{addr: addr, host: host, proto: proto}, req)
}

func (c *cluster) flowGuards() {
	s1 := c.byName["sfo-edge-01"]
	k := c.newKey("guard key")
	ps := c.spec18("guard")
	parent := c.create(ps)
	c.applied(parent.ID, c.edges())
	host := ps.Domains[0]
	child := c.spec18("guard-private")
	child.Domains, child.PathPrefix = ps.Domains, "/private/"
	child.SignedURLs = &apiv1.SignedURLs{KeyIDs: []string{k.id}}
	child.Listeners = child.Listeners[1:] // HTTPS only: over HTTP the parent is asked

	// open lists the ways that give content without a signature.
	open := func(nodes []*node) (out []string) {
		for _, e := range nodes {
			for _, p := range protos[:3] {
				for _, path := range privatePaths {
					if r := rawAsk(e, p, host, path); r.err == nil && r.status < 300 && strings.Contains(r.body, "origin ") {
						out = append(out, fmt.Sprintf("%s %s %s %s", e.name, protoName(p), path, r))
					}
				}
			}
		}
		return out
	}
	before := ask(s1, "", host, "/private/x.txt")
	d, pv := c.draft("", child)
	parentNamed := slices.ContainsFunc(pv.Problems, func(p apiv1.ValidationProblem) bool { return strings.Contains(p.Message, ps.Name) })

	// Staged: the parent refuses the paths on all edges as soon as they know.
	leaks := &tally{}
	refused := map[string]bool{}
	var mu sync.Mutex
	l := startLoad(8, func(w int) string {
		e, p := c.edges()[w%4], protos[w/4]
		r := ask(e, p, host, "/private/x.txt")
		ok := ask(e, p, host, "/public.txt")
		mu.Lock()
		defer mu.Unlock()
		key := e.name + protoName(p)
		if r.status == 403 {
			refused[key] = true
		} else if refused[key] {
			leaks.want(false, "%s answered %s after it had refused", key, r)
		}
		if ok.status != 200 {
			return key + " /public.txt " + ok.String()
		}
		return ""
	})
	c.mustRelease(d, canary(s1))
	id := d.ServiceID
	c.until(40*time.Second, "stage 1", func() bool { return c.rollout(id).StageCompleteAt != nil })
	c.applied(parent.ID, c.edges())
	time.Sleep(2 * time.Second)
	staged := open(c.edges())
	good := ask(s1, "h2", host, link(id, k, "/private/x.txt", linkOpt{}))
	notYet := ask(c.byName["fra-edge-01"], "h2", host, link(id, k, "/private/x.txt", linkOpt{}))
	check("18.30", "protected folder below a public service, stage 1 of 2: no server gives the folder away", before.status == 200 && len(staged) == 0 && good.status == 200 && notYet.reason() == "path_protected" && pv.Valid,
		"%d ways to write the path on 4 servers over http, h1, h2, open: %d%s; signed link on the first server %d, on a later one %s; preview names the public service %t",
		len(privatePaths), len(staged), first(staged), good.status, notYet.reason(), parentNamed)
	if code, body := c.act(id, "advance", ""); code != 200 {
		must(fmt.Errorf("advance: %d %s", code, body))
	}
	c.until(40*time.Second, "the rollout to complete", func() bool { return c.rollout(id).State == apiv1.RolloutCompleted })
	c.applied(id, c.edges())
	time.Sleep(time.Second)
	n, errs := l.stop()
	all := open(c.edges())
	near := &tally{}
	for _, p := range []string{"/privateer.txt", "/public/private/x.txt", "/x.txt;private", "/a%20b.txt"} {
		r := rawAsk(s1, "", host, p)
		near.want(r.status == 200, "%s: %s", p, r)
	}
	r := ask(s1, "", host, link(id, k, "/private/x.txt", linkOpt{}))
	check("18.31", "complete: closed everywhere, also over HTTP where only the public service listens; its other paths never failed", len(all) == 0 && len(errs) == 0 && n > 50 && len(leaks.bad) == 0 && near.ok() && r.reason() == "path_protected",
		"open %d%s; %d requests for public paths during the rollout, %d failed%s; opened again %v; similar names %s; signed link over HTTP %s", len(all), first(all), n, len(errs), first(errs), leaks.bad, near, r.reason())

	// Taking the protection away needs to be said.
	t := &tally{}
	exposes := func(what string, code int, body string) {
		t.want(code >= 400 && code < 500 && strings.Contains(body, `"reason":"unprotect"`), "%s: %d %.200s", what, code, body)
	}
	code, body := c.remove(id, "")
	exposes("delete", code, body)
	code, body = c.edit(id, "", func(r *apiv1.ServiceRequest) { r.SignedURLs = nil })
	exposes("without signed_urls", code, body)
	code, body = c.edit(id, "", func(r *apiv1.ServiceRequest) { r.PathPrefix = "/secret/" })
	exposes("other prefix", code, body)
	code, body = c.edit(id, "", func(r *apiv1.ServiceRequest) { r.Domains = []string{"elsewhere.p18.flow.test"} })
	exposes("other domain", code, body)
	code, body = c.act(id, "rollback", "")
	exposes("rollback of the first version", code, body)
	stillShut := open(c.edges())
	check("18.32", "deleting, moving, unsigning or rolling back the protected service is refused without allow_unprotect", t.ok() && len(stillShut) == 0, "%s; open %d", t, len(stillShut))

	// Protection added to a public service, staged, then rolled back.
	ds, _ := c.draft(parent.ID, func() apiv1.ServiceRequest {
		r := ps
		r.Access = &apiv1.AccessRules{DenyIPs: []string{"127.0.0.0/8"}}
		return r
	}())
	var plan apiv1.RolloutPlan
	c.owner.must("POST", "/api/v1/drafts/"+ds.ID+"/rollout/preview", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest, Strategy: canary(s1)}, &plan)
	pv = c.preview(ds)
	c.mustRelease(ds, canary(s1))
	c.until(40*time.Second, "stage 1", func() bool { return c.rollout(parent.ID).StageCompleteAt != nil })
	on, off := ask(s1, "h2", host, "/public.txt"), ask(c.byName["fra-edge-01"], "h2", host, "/public.txt")
	noFlag, body := c.act(parent.ID, "rollback", "")
	flag, fbody := c.act(parent.ID, "rollback", "?allow_unprotect=1")
	c.applied(parent.ID, c.edges())
	time.Sleep(time.Second)
	afterBack := open(c.edges())
	check("18.33", "protection released in stages is announced as incomplete; its rollback needs allow_unprotect and leaves the folder closed", len(plan.Warnings) > 0 && pv.Protection != nil && slices.Contains(pv.Protection.Added, "access") &&
		on.reason() == "address_denied" && off.status == 200 && noFlag >= 400 && strings.Contains(body, "unprotect") && flag == 200 && ask(s1, "h2", host, "/public.txt").status == 200 && len(afterBack) == 0,
		"plan warnings %q; preview adds %+v; released server %d, later one %d; rollback %d, with the flag %d %.80s; folder open %d%s", plan.Warnings, pv.Protection, on.status, off.status, noFlag, flag, fbody, len(afterBack), first(afterBack))

	code, body = c.remove(id, "?allow_unprotect=1")
	c.applied(parent.ID, c.edges())
	gone := c.until(20*time.Second, "the public service to answer the folder", func() bool { return ask(s1, "", host, "/private/x.txt").status == 200 })
	ev := c.events()
	check("18.34", "deleted with allow_unprotect: the public service answers the folder, and the audit log says that protection was removed", code == 204 && strings.Contains(ev, `"service.protection_removed"`) && strings.Contains(ev, id), "%d %s; answered %s later", code, body, gone)
	c.remove(parent.ID, "")
}

// ---- 18c customers ----

func (c *cluster) member18(cust apiv1.Customer, email string, role apiv1.UserRole) *client {
	var inv apiv1.TeamInvitation
	c.owner.must("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest, Email: email, Role: role, Scope: apiv1.ScopeCustomers, CustomerIDs: []string{cust.ID}}, &inv)
	u := newClient(c.api)
	var s apiv1.Session
	u.must("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept, Token: inv.Token, Password: password}, &s)
	u.csrf = s.CSRFToken
	return u
}

func (c *cluster) flowCustomers() {
	s1 := c.byName["sfo-edge-01"]
	var cust [2]apiv1.Customer
	var op, viewer [2]*client
	for i, n := range []string{"red", "blue"} {
		c.owner.must("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: n, Email: "ops@" + n + ".test", Domains: []string{n + ".test", "shared18.test"}[:1],
			ShareIDs: []string{}, Quota: apiv1.CustomerQuota{Action: apiv1.QuotaSuspend}}, &cust[i])
		op[i], viewer[i] = c.member18(cust[i], "op18@"+n+".test", apiv1.UserOperator), c.member18(cust[i], "view18@"+n+".test", apiv1.UserViewer)
	}
	k := c.newKey("customer key")
	mk := func(name string, owner apiv1.Customer) *apiv1.Service {
		spec := c.spec18(name)
		spec.Domains, spec.Listeners, spec.TLS, spec.CustomerID = []string{name + "." + owner.Name + ".test"}, spec.Listeners[:1], nil, owner.ID
		spec.SignedURLs = &apiv1.SignedURLs{KeyIDs: []string{k.id}}
		spec.AccessLog = &apiv1.AccessLog{Enabled: true}
		return c.create(spec)
	}
	red, blue := mk("mine", cust[0]), mk("theirs", cust[1])
	c.applied(red.ID, c.edges())
	c.applied(blue.ID, c.edges())
	time.Sleep(time.Second)
	visit := func(sv *apiv1.Service, host, path string) { ask(s1, "", host, link(sv.ID, k, path, linkOpt{})) }
	visit(red, red.Domains[0], "/red-visitor.txt")
	visit(blue, blue.Domains[0], "/blue-visitor.txt")
	logPath := func(id string) string {
		return "/api/v1/services/" + id + "/access-log/content?node_id=" + s1.id + "&tail=1000"
	}
	read := func(cl *client, id string) (int, string) { return cl.call("GET", logPath(id), 0, nil, nil) }
	c.until(20*time.Second, "the log line", func() bool { _, b := read(c.owner, red.ID); return strings.Contains(b, "/red-visitor.txt") })

	ck := func(id, host string) any {
		return apiv1.EdgeCheckRequest{Schema: apiv1.SchemaEdgeCheckRequest, URL: "http://" + host + "/x"}
	}
	try := func(t *tally, who string, cl *client, sv *apiv1.Service, host string, linkWant, checkWant, logWant int) {
		_, code, body := c.apiLink(cl, sv.ID, apiv1.SignedLinkRequest{Path: "/x"})
		t.want(code == linkWant, "%s, link: %d want %d %.120s", who, code, linkWant, body)
		code, body = cl.call("POST", "/api/v1/services/"+sv.ID+"/edge-check", 0, ck(sv.ID, host), nil)
		t.want(code == checkWant, "%s, edge-check: %d want %d %.120s", who, code, checkWant, body)
		code, body = read(cl, sv.ID)
		t.want(code == logWant, "%s, log: %d want %d %.120s", who, code, logWant, body)
		code, body = cl.call("GET", "/api/v1/services/"+sv.ID+"/access-log", 0, nil, nil)
		t.want(code == logWant, "%s, log files: %d want %d %.120s", who, code, logWant, body)
	}
	t := &tally{}
	try(t, "operator, own service", op[0], red, red.Domains[0], 201, 200, 200)
	try(t, "operator, other customer", op[0], blue, blue.Domains[0], 404, 404, 404)
	try(t, "viewer, own service", viewer[0], red, red.Domains[0], 403, 200, 403)
	try(t, "viewer, other customer", viewer[0], blue, blue.Domains[0], 403, 404, 403)
	try(t, "operator, service without customer", op[0], &c.media, c.media.Domains[0], 404, 404, 404)
	code, body := op[0].call("GET", "/api/v1/services/"+red.ID, 0, nil, nil)
	t.want(code == 200 && !strings.Contains(body, k.text), "own service: %d", code)
	check("18.40", "customer users: links, request checks and logs of their own services only; viewers read no logs", t.ok(), "%s", t)

	// The key belongs to the operator: a customer keeps or removes it.
	t = &tally{}
	other := c.newKey("another customer's key")
	put := func(cl *client, f func(*apiv1.ServiceRequest)) (int, string) {
		sv, req := c.get(red.ID)
		f(&req)
		return cl.call("PUT", "/api/v1/services/"+red.ID, sv.Revision, req, nil)
	}
	code, body = put(op[0], func(r *apiv1.ServiceRequest) { r.Description = "mine" })
	t.want(code == 200, "other setting: %d %s", code, body)
	code, body = put(op[0], func(r *apiv1.ServiceRequest) { r.SignedURLs.KeyIDs = append(r.SignedURLs.KeyIDs, other.id) })
	t.want(code == 403, "foreign key: %d %s", code, body)
	code, body = put(op[0], func(r *apiv1.ServiceRequest) { r.SignedURLs = nil })
	t.want(code >= 400 && strings.Contains(body, "unprotect"), "unsigned: %d %s", code, body)
	check("18.41", "a customer user edits a signed service but cannot add a key or drop the protection by accident", t.ok(), "%s", t)

	// The service goes to the other customer.
	c.owner.must("GET", "/api/v1/customers/"+cust[1].ID, nil, &cust[1])
	c.owner.mustRev("PUT", "/api/v1/customers/"+cust[1].ID, cust[1].Revision, apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: cust[1].Name, Email: cust[1].Email,
		Domains: append(cust[1].Domains, "taken-over.test"), ShareIDs: []string{}, Quota: cust[1].Quota}, &cust[1])
	c.mustEdit(red.ID, "", func(r *apiv1.ServiceRequest) { r.CustomerID, r.Domains = cust[1].ID, []string{"cdn.taken-over.test"} })
	c.applied(red.ID, c.edges())
	visit(red, "cdn.taken-over.test", "/after-visitor.txt")
	c.until(20*time.Second, "the new log line", func() bool { _, b := read(c.owner, red.ID); return strings.Contains(b, "/after-visitor.txt") })
	t = &tally{}
	try(t, "old customer", op[0], red, "cdn.taken-over.test", 404, 404, 404)
	try(t, "new customer", op[1], red, "cdn.taken-over.test", 201, 200, 200)
	_, seen := read(op[1], red.ID)
	t.want(strings.Contains(seen, "/after-visitor.txt") && !strings.Contains(seen, "/red-visitor.txt"), "new customer's tail shows the old one's visitors: %.300s", seen)
	var list apiv1.AccessLogList
	files := 0
	op[1].must("GET", "/api/v1/services/"+red.ID+"/access-log", nil, &list)
	for _, n := range list.Nodes {
		if n.Log == nil {
			continue
		}
		for _, f := range n.Log.Files {
			files++
			code, b := op[1].call("GET", "/api/v1/services/"+red.ID+"/access-log/content?node_id="+n.NodeID+"&file="+f.Name, 0, nil, nil)
			t.want(code == 200 && !strings.Contains(b, "red-visitor"), "file %s on %s: %d", f.Name, n.Name, code)
		}
	}
	var all apiv1.AccessLogList
	c.owner.must("GET", "/api/v1/services/"+red.ID+"/access-log", nil, &all)
	old := ""
	for _, n := range all.Nodes {
		if n.Log != nil && n.NodeID == s1.id {
			for _, f := range n.Log.Files {
				if strings.Contains(f.Name, cust[0].ID) {
					old = f.Name
				}
			}
		}
	}
	t.want(old != "", "the operator's list has no file of the old customer: %+v", all.Nodes)
	code, body = op[1].call("GET", "/api/v1/services/"+red.ID+"/access-log/content?node_id="+s1.id+"&file="+url.QueryEscape(old), 0, nil, nil)
	t.want(code == 404, "old customer's file by name: %d %.200s", code, body)
	c.owner.must("GET", "/api/v1/services/"+red.ID, nil, red)
	check("18.42", "service moved to another customer: the old one loses it, the new one sees only its own visitors", t.ok(), "%s; %d files listed for the new customer", t, files)
	for _, sv := range []*apiv1.Service{red, blue} {
		c.remove(sv.ID, "?allow_unprotect=1")
	}
}

// ---- 18x everything on one service ----

func (c *cluster) flowCombined() {
	s1 := c.byName["sfo-edge-01"]
	const app, canaryQ = "https://app.example", "canary-7d1e"
	k, k2 := c.newKey("combined key"), c.newKey("combined key 2")
	zero := 86400
	v1 := c.spec18("all")
	v1.Cache.Negative = &apiv1.NegativeCache{NotFoundTTLSeconds: 60, RedirectTTLSeconds: 60}
	v1.EdgeFeatures = apiv1.EdgeFeatures{
		Compression: &apiv1.Compression{Mode: apiv1.CompressionGzipBr},
		Headers:     &apiv1.HeaderRules{OriginSecurity: apiv1.OriginSecurityPass, HSTS: &apiv1.HSTS{MaxAgeSeconds: &zero}, HeaderEdits: apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "X-Site", Value: "all"}}}},
		CORS:        &apiv1.CORS{Origins: []string{app}, ExposeHeaders: []string{"Content-Range"}},
		SignedURLs:  &apiv1.SignedURLs{KeyIDs: []string{k.id}},
		Access:      &apiv1.AccessRules{DenyIPs: []string{"127.0.3.0/24"}},
		RateLimit:   &apiv1.RateLimit{Requests: 60, WindowSeconds: 60},
		AccessLog:   &apiv1.AccessLog{Enabled: true, ClientIP: apiv1.LogClientIPFull},
		Rules: []apiv1.PathRule{
			{Name: "moved", Match: apiv1.PathMatch{Kind: apiv1.PathMatchPrefix, Path: "/old/"}, Redirect: &apiv1.PathRedirect{To: "/new/", KeepRest: true, KeepQuery: true}},
			{Name: "pages", Match: apiv1.PathMatch{Kind: apiv1.PathMatchSuffix, Path: ".html"}, Cache: &apiv1.PathCache{Mode: apiv1.PathCacheTTL, TTLSeconds: 300}, Headers: &apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "X-Rule", Value: "pages"}}}},
		},
	}
	sv := c.create(v1)
	c.applied(sv.ID, c.edges())
	time.Sleep(time.Second)
	host := v1.Domains[0]
	q := "q=" + canaryQ
	send := func(ip, method, u string, hdr ...string) response {
		return do(request{addr: s1.https, host: host, path: u, proto: "h2", method: method, from: ip, hdr: append([]string{"Origin", app, "Referer", "https://ref.example" + u}, hdr...)})
	}
	sign := func(p string) string { return link(sv.ID, k, p, linkOpt{query: q}) }
	const page = "/dir/page.html"
	first200 := send("127.0.5.10", "GET", sign(page), "Accept-Encoding", "br")
	var br response
	c.until(20*time.Second, "the br variant", func() bool {
		br = send(netip.AddrFrom4([4]byte{127, 0, 5, byte(20 + time.Now().UnixNano()%200)}).String(), "GET", sign(page), "Accept-Encoding", "br")
		return br.h.Get("Content-Encoding") == "br"
	})
	want := originPage("/p18/all" + page)
	rng := send("127.0.5.11", "GET", sign(page), "Accept-Encoding", "br", "Range", "bytes=0-9")
	not := send("127.0.5.11", "GET", sign(page), "Accept-Encoding", "br", "If-None-Match", br.h.Get("ETag"))
	moved := send("127.0.5.11", "GET", sign("/old/a b"))
	unsigned := send("127.0.5.11", "GET", page+"?"+q)
	denied := send("127.0.3.11", "GET", sign(page))
	send("127.0.5.11", "GET", sign("/missing-1"))
	missing := send("127.0.5.11", "GET", sign("/missing-1"))
	var limited response
	for range 90 {
		if limited = send("127.0.5.12", "GET", sign(page)); limited.status == 429 {
			break
		}
	}
	t := &tally{}
	for _, x := range []struct {
		name    string
		r       response
		status  int
		content bool // the origin's or the service's answer, not an error of the edge
	}{{"200", br, 200, true}, {"200 plain", first200, 200, true}, {"206", rng, 206, true}, {"304", not, 304, true}, {"308", moved, 308, true}, {"403 unsigned", unsigned, 403, false}, {"403 address", denied, 403, false},
		{"404 kept", missing, 404, true}, {"429", limited, 429, false}} {
		h := x.r.h
		if !t.want(x.r.err == nil && x.r.status == x.status, "%s: %s", x.name, x.r) {
			continue
		}
		t.want(h.Get("Access-Control-Allow-Origin") == app && strings.Contains(strings.Join(h.Values("Vary"), ","), "Origin") && h.Get("Access-Control-Expose-Headers") == "Content-Range", "%s: CORS %q Vary %v", x.name, h.Get("Access-Control-Allow-Origin"), h.Values("Vary"))
		t.want(h.Get("Strict-Transport-Security") == "max-age=86400", "%s: HSTS %q", x.name, h.Get("Strict-Transport-Security"))
		t.want((h.Get("X-Site") == "all") == x.content, "%s: X-Site %q", x.name, h.Get("X-Site"))
		cc := h.Get("Cache-Control")
		if x.content && x.status != 308 {
			t.want(strings.HasPrefix(cc, "private, max-age=") && h.Get("Age") == "" && h.Get("Surrogate-Control") == "", "%s: Cache-Control %q Age %q", x.name, cc, h.Get("Age"))
		} else {
			t.want(cc == "no-store", "%s: Cache-Control %q", x.name, cc)
		}
	}
	t.want(br.text() == want && first200.text() == want && rng.body == want[:10] && br.h.Get("X-Rule") == "pages" && br.h.Get("X-Frame-Options") == "DENY" && br.h.Get("X-Cache") == "HIT", "content: %q %q", br.h.Get("X-Rule"), br.h.Get("X-Frame-Options"))
	t.want(moved.h.Get("Location") == "/new/a%20b?"+q, "redirect to %q", moved.h.Get("Location"))
	t.want(missing.h.Get("X-Cache") == "HIT" && originHits("/p18/all/missing-1") == 1 && missing.body == "origin has no missing-1\n", "404: %s, origin requests %d", missing.h.Get("X-Cache"), originHits("/p18/all/missing-1"))
	t.want(unsigned.reason() == "signature_missing" && denied.reason() == "address_denied" && limited.h.Get("Retry-After") != "", "reasons %q %q", unsigned.reason(), denied.reason())
	pre := do(request{addr: s1.https, host: host, path: page, proto: "h2", method: "OPTIONS", from: "127.0.5.13", hdr: []string{"Origin", app, "Access-Control-Request-Method", "GET"}})
	t.want(pre.status == 204 && pre.h.Get("Access-Control-Allow-Origin") == app, "preflight of an unsigned URL: %s", pre)
	check("18.50", "signed + compression + CORS list + headers + path rules + kept 404 + access rules + limit: 200 206 304 308 403 404 429", t.ok(), "%s", t)

	// Their log lines.
	t = &tally{}
	var lines []apiv1.AccessLogLine
	c.until(20*time.Second, "the log lines", func() bool {
		lines = nil
		_, body := c.owner.call("GET", "/api/v1/services/"+sv.ID+"/access-log/content?node_id="+s1.id+"&tail=1000", 0, nil, nil)
		for l := range strings.Lines(body) {
			var x apiv1.AccessLogLine
			if json.Unmarshal([]byte(l), &x) == nil {
				lines = append(lines, x)
			}
		}
		return slices.ContainsFunc(lines, func(x apiv1.AccessLogLine) bool { return x.Status == 204 })
	})
	for _, x := range []struct {
		status                   int
		path, enc, rule, refused string
	}{{200, page, "br", "pages", ""}, {206, page, "", "pages", ""}, {304, page, "", "pages", ""}, {308, "/old/a b", "", "moved", ""}, {403, page, "", "", "signature_missing"}, {403, page, "", "", "address_denied"},
		{404, "/missing-1", "", "", ""}, {429, page, "", "", "rate_limited"}, {204, page, "", "", ""}} {
		t.want(slices.ContainsFunc(lines, func(l apiv1.AccessLogLine) bool {
			return l.Status == x.status && l.Path == x.path && (l.Encoding == x.enc || x.status == 304) && l.Rule == x.rule && l.Refused == x.refused && l.Protocol == "HTTP/2.0" && l.TLS == "1.3" &&
				strings.HasPrefix(l.ClientIP, "127.0.") && (l.RefererHost == "ref.example" || x.status == 204)
		}), "no line %+v", x)
	}
	check("18.51", "each of these answers has its log line with rule, encoding and reason", t.ok(), "%s in %d lines", t, len(lines))

	// Purge: base, variants and kept 404 go together.
	get := func(p, ae string) response {
		return do(request{addr: s1.https, host: host, path: sign(p), proto: "h2", from: "127.0.5.14", hdr: []string{"Accept-Encoding", ae}})
	}
	get(page, "gzip")
	c.until(20*time.Second, "the gzip variant", func() bool { time.Sleep(time.Second); return get(page, "gzip").h.Get("Content-Encoding") == "gzip" })
	originState.Store("v2")
	defer originState.Store("v1")
	c.owner.must("POST", "/api/v1/services/"+sv.ID+"/purges", apiv1.CachePurgeRequest{Schema: apiv1.SchemaCachePurgeRequest, Paths: []string{page, "/missing-1"}}, nil)
	c.until(20*time.Second, "the purge", func() bool { time.Sleep(time.Second); return strings.Contains(get(page, "identity").text(), " v2") })
	t = &tally{}
	for _, ae := range []string{"br", "gzip", "identity", "br", "gzip"} {
		r := get(page, ae)
		t.want(r.status == 200 && r.text() == originPage("/p18/all"+page), "%s: %.60s", ae, r.text())
	}
	get("/missing-1", "br")
	t.want(originHits("/p18/all/missing-1") == 2, "missing-1: origin requests %d, want 2", originHits("/p18/all/missing-1"))
	check("18.52", "one purge clears the page, its br and gzip variants and the kept 404", t.ok(), "%s", t)

	c.combinedZone(sv, k, app)
	c.combinedCheck(sv, k, host, app)
	c.combinedRollouts(sv, v1, k, k2, host)
}

// combinedZone: what a browser needs from a lookup in front of a service
// with CORS and signed links.
func (c *cluster) combinedZone(sv *apiv1.Service, k signingKey, app string) {
	z := c.zone(*sv, "zone.cb.flow.test", "cb.flow.test")
	_, req := c.get(sv.ID)
	_, pv := c.draft(sv.ID, req)
	warned := problem(pv, "cors_zone")
	l := c.lookups()[0]
	u := link(sv.ID, k, "/zone.txt", linkOpt{})
	var h hop
	c.until(40*time.Second, "the zone to answer", func() bool { h = c.through(l, true, z.Hostname, u, "h2", "Origin", app); return h.edge.status == 200 })
	pre := do(request{addr: l.https, host: z.Hostname, path: "/zone.txt", proto: "h1", method: "OPTIONS", hdr: []string{"Origin", app, "Access-Control-Request-Method", "GET"}})
	other := c.through(l, true, z.Hostname, u, "h2", "Origin", "null")
	opt := do(request{addr: l.https, host: z.Hostname, path: "/zone.txt", proto: "h1", method: "OPTIONS"})
	const acao = "Access-Control-Allow-Origin"
	check("18.54", "zone in front of a service with CORS: the lookup answers preflights and its redirects can be followed by scripts; null is never listed",
		pre.status == 204 && pre.h.Get(acao) == app && h.lookup.h.Get(acao) == app && h.edge.h.Get(acao) == app && other.lookup.h.Get(acao) == "" && other.edge.h.Get(acao) == "" && other.edge.status == 200 && opt.status == 405 && warned != nil,
		"preflight %d %q; redirect %q, edge %q; Origin null %q %q; plain OPTIONS %d; preview warns %t", pre.status, pre.h.Get(acao), h.lookup.h.Get(acao), h.edge.h.Get(acao), other.lookup.h.Get(acao), other.edge.h.Get(acao), opt.status, warned != nil)
}

// combinedCheck compares edge-check with the edge on a service that uses
// everything.
func (c *cluster) combinedCheck(sv *apiv1.Service, k signingKey, host, app string) {
	s1 := c.byName["sfo-edge-01"]
	t := &tally{}
	for _, x := range []struct{ name, method, u, ip string }{
		{"signed", "GET", link(sv.ID, k, "/chk/a.html", linkOpt{}), "127.0.5.40"}, {"signed HEAD", "HEAD", link(sv.ID, k, "/chk/a.html", linkOpt{}), "127.0.5.40"}, {"folder", "GET", link(sv.ID, k, "/chk/b.txt", linkOpt{prefix: "/chk/"}), "127.0.5.40"},
		{"unsigned", "GET", "/chk/a.html", "127.0.5.40"}, {"expired", "GET", link(sv.ID, k, "/chk/a.html", linkOpt{in: -2 * time.Minute}), "127.0.5.40"}, {"encoded slash", "GET", "/chk%2Fa.html", "127.0.5.40"},
		{"blocked address", "GET", link(sv.ID, k, "/chk/a.html", linkOpt{}), "127.0.3.9"}, {"other address", "GET", link(sv.ID, k, "/chk/a.html", linkOpt{ip: "127.0.5.41"}), "127.0.5.40"},
		{"redirect rule", "GET", link(sv.ID, k, "/old/x y", linkOpt{query: "n=1"}), "127.0.5.40"}, {"method", "PUT", "/chk/a.html", "127.0.5.40"}, {"preflight", "OPTIONS", "/chk/a.html", "127.0.5.40"},
	} {
		var ck apiv1.EdgeCheck
		code, body := c.owner.call("POST", "/api/v1/services/"+sv.ID+"/edge-check", 0, apiv1.EdgeCheckRequest{Schema: apiv1.SchemaEdgeCheckRequest, URL: "https://" + host + x.u, Method: x.method, ClientIP: x.ip, Origin: app}, &ck)
		if !t.want(code == 200, "%s: %d %s", x.name, code, body) {
			continue
		}
		hdr := []string{"Origin", app}
		if x.method == "OPTIONS" {
			hdr = append(hdr, "Access-Control-Request-Method", "GET")
		}
		r := do(request{addr: s1.https, host: host, path: x.u, proto: "h2", method: x.method, from: x.ip, hdr: hdr})
		stop := ""
		for _, s := range ck.Steps {
			if s.Result == apiv1.EdgeCheckStop {
				stop = s.Reason
			}
		}
		t.want(ck.Status == r.status && ck.Location == r.h.Get("Location") && (r.status != 403 || stop == r.reason()), "%s: check %d %q %q, edge %d %q %q", x.name, ck.Status, ck.Location, stop, r.status, r.h.Get("Location"), r.reason())
		for _, h := range ck.Headers {
			if h.Name != "Content-Length" && h.Name != "Cache-Control" && !slices.Contains(r.h.Values(h.Name), h.Value) {
				t.want(false, "%s: check has %s: %q, edge %q", x.name, h.Name, h.Value, r.h.Values(h.Name))
			}
		}
	}
	check("18.55", "edge-check gives the same status, reason, location and headers as the edge, and never repeats a signature", t.ok(), "%s", t)
}

// combinedRollouts changes many features at once while clients read.
func (c *cluster) combinedRollouts(sv *apiv1.Service, v1 apiv1.ServiceRequest, k, k2 signingKey, host string) {
	s1 := c.byName["sfo-edge-01"]
	v1.RateLimit = &apiv1.RateLimit{Requests: 1000000, WindowSeconds: 1}
	c.mustEdit(sv.ID, "", func(r *apiv1.ServiceRequest) { r.RateLimit = v1.RateLimit })
	c.applied(sv.ID, c.edges())
	time.Sleep(2 * time.Second) // what a new limit does to clients of the old one is check 18.27
	v2 := v1
	v2.Cache = &apiv1.CachePolicy{DefaultTTLSeconds: 2}
	v2.EdgeFeatures = v1.EdgeFeatures.CloneFeatures()
	v2.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzip}
	v2.Headers, v2.Rules, v2.AccessLog = nil, []apiv1.PathRule{{Name: "live", Match: apiv1.PathMatch{Kind: apiv1.PathMatchSuffix, Path: ".html"}, Cache: &apiv1.PathCache{Mode: apiv1.PathCacheBypass}}}, nil
	v2.CORS = &apiv1.CORS{Origins: []string{"*"}}
	v2.SignedURLs = &apiv1.SignedURLs{KeyIDs: []string{k2.id, k.id}, MaxLifetimeSeconds: 86400}
	v2.Access = &apiv1.AccessRules{DenyIPs: []string{"127.0.4.0/24"}}
	var seenV1, seenV2 atomicCount
	es := c.edges()
	l := startLoad(12, func(w int) string {
		e, p := es[w%len(es)], protos[w%len(protos)]
		path := []string{"/roll/a.html", "/roll/b.html", "/roll/c.txt"}[w%3]
		r := ask(e, p, host, link(sv.ID, k, path, linkOpt{}), "Accept-Encoding", []string{"br", "gzip", "identity", "br, gzip"}[w/3%4], "Origin", "https://app.example")
		switch r.h.Get("Access-Control-Allow-Origin") {
		case "*":
			seenV2.add()
		case "https://app.example":
			seenV1.add()
		default:
			return fmt.Sprintf("%s %s %s: no CORS header: %s", e.name, protoName(p), path, r)
		}
		body := r.text()
		if r.err != nil || r.status != 200 || strings.HasSuffix(path, ".html") && !strings.HasPrefix(body, "page /p18/all"+path) && !strings.HasPrefix(body, "origin") || !strings.HasSuffix(path, ".html") && body != "origin /p18/all"+path+"\n" {
			return fmt.Sprintf("%s %s %s: %s", e.name, protoName(p), path, r)
		}
		if u := ask(e, p, host, path); u.status != 403 {
			return fmt.Sprintf("%s %s %s unsigned: %s", e.name, protoName(p), path, u)
		}
		return ""
	})
	func() {
		defer func() {
			if p := recover(); p != nil {
				l.stop()
				panic(p)
			}
		}()
		time.Sleep(time.Second)
		for range 3 {
			d, _ := c.draft(sv.ID, v2)
			c.mustRelease(d, canary(s1))
			c.until(40*time.Second, "stage 1", func() bool { return c.rollout(sv.ID).StageCompleteAt != nil })
			time.Sleep(time.Second)
			c.act(sv.ID, "advance", "")
			c.until(40*time.Second, "completion", func() bool { return c.rollout(sv.ID).State == apiv1.RolloutCompleted })
			time.Sleep(time.Second)
			if code, body := c.act(sv.ID, "rollback", ""); code != 200 {
				must(fmt.Errorf("rollback: %d %s", code, body))
			}
			c.applied(sv.ID, es)
			time.Sleep(time.Second)
		}
	}()
	n, errs := l.stop()
	check("18.53", "3 staged rollouts and rollbacks that change every feature, under traffic: no failed and no unprotected request", len(errs) == 0 && n > 200 && seenV1.n() > 20 && seenV2.n() > 20,
		"%d signed and as many unsigned requests on 4 edges over http, h1, h2, h3; old settings %d, new %d, failed %d%s", n, seenV1.n(), seenV2.n(), len(errs), first(errs))
}

// flowSecrets runs after every other part of flow 18.
func (c *cluster) flowSecrets() {
	time.Sleep(2 * time.Second) // log writers and the control state
	ev := c.events()
	inEvents := secretIn(ev)
	for _, x := range []string{"eri_sig", "eri_exp=", "canary-7d1e"} {
		if strings.Contains(ev, x) {
			inEvents += " " + x
		}
	}
	// The search must find what is there: a marker in a plain and in a
	// compressed file.
	const control = "control-51c7"
	plain, packed := filepath.Join(c.dir, "control.txt"), filepath.Join(c.dir, "control.gz")
	must(os.WriteFile(plain, []byte("x "+control), 0o600))
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(control))
	must(zw.Close())
	must(os.WriteFile(packed, gz.Bytes(), 0o600))
	seen, _ := c.searchFiles(control)
	works := slices.Contains(seen, "query string in control.txt") && slices.Contains(seen, "query string in control.gz")
	os.Remove(plain)
	os.Remove(packed)
	found, files := c.searchFiles("eri_sig=", "canary-7d1e")
	secrets.mu.Lock()
	n, leaks := len(secrets.l), slices.Clone(secrets.leaks)
	secrets.mu.Unlock()
	check("18.60", "no signature, signing key or query string in any file of any server, log, event, answer or origin request", works && n > 0 && files > 50 && len(found) == 0 && inEvents == "" && len(leaks) == 0,
		"%d signatures and keys searched in %d files; found %v; events %q; answers %d%s", n, files, found, inEvents, len(leaks), first(leaks))
}

type atomicCount struct {
	mu sync.Mutex
	c  int
}

func (a *atomicCount) add()   { a.mu.Lock(); a.c++; a.mu.Unlock() }
func (a *atomicCount) n() int { a.mu.Lock(); defer a.mu.Unlock(); return a.c }

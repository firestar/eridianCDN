//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Flow 18 with servers of the previous release (-old-edge PATH): they must
// not serve what they cannot protect, and must do everything else as before.

// ---- 18o an old edge and an old lookup in a new cluster ----

func (c *cluster) flowOldServers(oldBin string) {
	s1, lax := c.byName["sfo-edge-01"], c.byName["lax-edge-01"]
	old, oldLookup, newLookup := c.configure("lax-edge-old", "LAX", true), c.configure("lax-lookup-old", "LAX", false), c.configure("lax-lookup-new", "LAX", false)
	old.bin, oldLookup.bin = oldBin, oldBin
	for _, n := range []*node{old, oldLookup, newLookup} {
		n.extra = true
		c.join(n)
	}
	c.member(c.share, old, apiv1.ShareReceiveOnly, "share")
	all := append(c.edges(), old)
	c.until(120*time.Second, "the old edge to serve the unprotected services", func() bool {
		return ask(old, "h2", "www.flow.test", "/docs/guide.txt").status == 200 && ask(old, "", "media.flow.test", "/x.txt").status == 200
	})

	k := c.newKey("old edge key")
	signed := c.spec18("old-signed")
	signed.SignedURLs = &apiv1.SignedURLs{KeyIDs: []string{k.id}}
	_, pv := c.draft("", signed)
	warned := problem(pv, "unsupported")
	sv := c.create(signed)
	c.applied(sv.ID, c.edges())
	ipOnly := c.spec18("old-ip")
	ipOnly.Access = &apiv1.AccessRules{DenyIPs: []string{"127.0.3.0/24"}}
	iv := c.create(ipOnly)
	parent := c.spec18("old-parent")
	pa := c.create(parent)
	c.applied(pa.ID, all)
	sawParent := ask(old, "h2", parent.Domains[0], "/private/x.txt")
	child := c.spec18("old-child")
	child.Domains, child.PathPrefix, child.SignedURLs = parent.Domains, "/private/", signed.SignedURLs
	_, cpv := c.draft("", child)
	parentWarned := slices.ContainsFunc(cpv.Problems, func(p apiv1.ValidationProblem) bool {
		return strings.Contains(p.Message, old.name) && strings.Contains(p.Message, parent.Name)
	})
	cv := c.create(child)
	c.applied(cv.ID, c.edges())
	c.applied(iv.ID, c.edges())
	time.Sleep(3 * time.Second)

	t := &tally{}
	shut := func(who string, n *node) {
		for _, p := range protos {
			for _, x := range []struct{ host, path string }{{signed.Domains[0], "/x.txt"}, {signed.Domains[0], link(sv.ID, k, "/x.txt", linkOpt{})}, {ipOnly.Domains[0], "/x.txt"}, {parent.Domains[0], "/private/x.txt"}, {parent.Domains[0], "/PRIVATE/x.txt"}, {parent.Domains[0], "/x.txt"}} {
				r := ask(n, p, x.host, x.path)
				t.want(r.err != nil || r.status == 404 || r.status == 503 || r.status == 421, "%s, %s %s %s: %s", who, protoName(p), x.host, x.path, r)
			}
		}
	}
	serves := func(who string, n *node) {
		for _, p := range protos {
			r := ask(n, p, "www.flow.test", "/docs/guide.txt")
			t.want(r.status == 200 && r.body == "guide\n", "%s, %s www: %s", who, protoName(p), r)
		}
		r := ask(n, "", "media.flow.test", "/x.txt")
		t.want(r.status == 200, "%s, media: %s", who, r)
	}
	shut("old edge", old)
	serves("old edge", old)
	r := ask(lax, "h2", parent.Domains[0], "/x.txt")
	t.want(r.status == 200, "new edge, parent: %s", r)
	check("18.70", "edge of 1.1.14: serves unprotected services, refuses signed ones, IP rules, guarded paths and their public parent", t.ok(), "%s; the folder before it was protected %d", t, sawParent.status)

	state := func(id string, n *node) apiv1.ServiceTarget {
		var res apiv1.ServiceResolution
		c.owner.must("GET", "/api/v1/services/"+id+"/targets", nil, &res)
		for _, x := range res.Targets {
			if x.NodeID == n.id {
				return x
			}
		}
		return apiv1.ServiceTarget{}
	}
	a, b := state(sv.ID, old), state(pa.ID, old)
	only := signed
	only.Name, only.Domains, only.Targets = "p18-only-old", []string{"only-old.p18.flow.test"}, apiv1.ServiceTargets{NodeIDs: []string{old.id}}
	code, body := c.owner.call("POST", "/api/v1/services", 0, only, nil)
	check("18.71", "the controller says so: preview warnings with the server's name, target state unsupported, and no service that no server could protect", warned != nil && warned.Severity == apiv1.SeverityWarning && strings.Contains(warned.Message, old.name) &&
		a.State == "unsupported" && !a.Delivered && b.State == "unsupported" && parentWarned && code >= 400 && code < 500 && strings.Contains(body, "unsupported"),
		"preview %+v; signed service %q missing %v; parent %q; preview of the folder names parent and server %t; service only for the old edge %d %.200s", warned, a.State, a.Missing, b.State, parentWarned, code, body)

	// Settings that do not protect: served without them.
	soft := c.spec18("old-soft")
	soft.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzipBr}
	soft.CORS = &apiv1.CORS{Origins: []string{"*"}}
	soft.RateLimit = &apiv1.RateLimit{Requests: 5, WindowSeconds: 60}
	soft.AccessLog = &apiv1.AccessLog{Enabled: true}
	soft.Cache.Negative = &apiv1.NegativeCache{NotFoundTTLSeconds: 60}
	soft.Headers = &apiv1.HeaderRules{OriginSecurity: apiv1.OriginSecurityPass}
	soft.Rules = []apiv1.PathRule{{Name: "moved", Match: apiv1.PathMatch{Kind: apiv1.PathMatchPrefix, Path: "/old/"}, Redirect: &apiv1.PathRedirect{To: "/new/"}}}
	fv := c.create(soft)
	c.applied(fv.ID, all)
	t = &tally{}
	for i := range 8 {
		r := ask(old, "h2", soft.Domains[0], "/page.html", "Accept-Encoding", "br", "Origin", "https://app.example")
		t.want(r.status == 200 && r.body == originPage("/p18/old-soft/page.html"), "request %d: %s", i, r)
	}
	var logs apiv1.AccessLogList
	c.owner.must("GET", "/api/v1/services/"+fv.ID+"/access-log", nil, &logs)
	i := slices.IndexFunc(logs.Nodes, func(n apiv1.AccessLogNode) bool { return n.NodeID == old.id })
	t.want(i >= 0 && logs.Nodes[i].State == apiv1.AccessLogNodeUnsupported, "log list: %+v", logs.Nodes)
	check("18.72", "compression, CORS, limits, logs, rules: the old edge serves the service without them, and its logs are listed as unsupported", t.ok(), "%s", t)

	c.mixedCache(s1, old, all)

	// The lookup of the previous release.
	z := apiv1.ZoneRoute{}
	c.owner.must("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: c.sites["LAX"].ID, Hostname: "zone.oz.flow.test", EdgeDomain: "oz.flow.test",
		LookupNodeIDs: []string{oldLookup.id, newLookup.id}, Strategy: apiv1.StrategyWeightedRoundRobin}, &z)
	t = &tally{}
	for _, l := range []*node{oldLookup, newLookup} {
		c.until(40*time.Second, l.name+" to know the zone", func() bool { return c.through(l, true, z.Hostname, "/x.txt", "h2").lookup.status == 307 })
		for i := range 12 {
			h := c.through(l, i%2 == 0, z.Hostname, link(sv.ID, k, "/x.txt", linkOpt{query: "a=%20"}), protos[1+i%3])
			t.want(h.edge.status == 200 && h.node == lax, "%s signed: %s", l.name, h)
			h = c.through(l, true, z.Hostname, "/x.txt", "h2")
			t.want(h.edge.reason() == "signature_missing" && h.node == lax, "%s unsigned: %s", l.name, h)
		}
	}
	check("18.75", "old and new lookup send clients only to the edge that can protect the service, with the signature", t.ok(), "%s", t)

	// A new edge taken back to 1.1.14 on its own data, first with the
	// controller away: the stored snapshot must not open anything.
	fra := c.byName["fra-edge-01"]
	c.until(20*time.Second, "FRA to serve signed links", func() bool {
		return ask(fra, "h2", signed.Domains[0], link(sv.ID, k, "/x.txt", linkOpt{})).status == 200
	})
	t = &tally{}
	c.ctl.kill()
	fra.stop()
	fra.bin = oldBin
	c.start(&fra.proc)
	c.until(30*time.Second, "the downgraded edge to serve", func() bool { return ask(fra, "h2", "www.flow.test", "/docs/guide.txt").status == 200 })
	shut("downgraded, controller down", fra)
	serves("downgraded, controller down", fra)
	c.start(&c.ctl)
	c.waitController()
	time.Sleep(15 * time.Second) // reconnect, heartbeat, new snapshot
	shut("downgraded, controller up", fra)
	serves("downgraded, controller up", fra)
	c.until(60*time.Second, "the controller to notice", func() bool { return state(sv.ID, fra).State == "unsupported" })
	fra.stop()
	fra.bin = ""
	c.start(&fra.proc)
	back := c.until(60*time.Second, "the upgraded edge to serve signed links again", func() bool {
		return ask(fra, "h2", signed.Domains[0], link(sv.ID, k, "/x.txt", linkOpt{})).status == 200 && ask(fra, "h2", parent.Domains[0], "/x.txt").status == 200
	})
	t.want(ask(fra, "h2", parent.Domains[0], "/private/x.txt").status == 403, "after the upgrade the folder is open")
	check("18.76", "a new edge downgraded to 1.1.14 on its own data, controller down and up: nothing protected is served; upgraded again it serves", t.ok(), "%s; serves signed links %s after the upgrade", t, back)

	// The old edge upgraded in place.
	old.stop()
	old.bin = ""
	c.start(&old.proc)
	took := c.until(60*time.Second, "the upgraded old edge to serve signed links", func() bool {
		return ask(old, "h2", signed.Domains[0], link(sv.ID, k, "/x.txt", linkOpt{})).status == 200
	})
	r = ask(old, "h2", signed.Domains[0], "/x.txt")
	check("18.77", "the old edge upgraded on its data gets the protected services by itself", r.reason() == "signature_missing" && ask(old, "h2", parent.Domains[0], "/private/x.txt").status == 403, "after %s; unsigned %s", took, r)
	for _, n := range []*node{old, oldLookup, newLookup} {
		n.stop()
	}
	c.delivery(old, apiv1.DeliveryHeld)
}

// mixedCache: cache sync, cache to share and share replication between a new
// and an old edge.
func (c *cluster) mixedCache(s1, old *node, all []*node) {
	two := apiv1.ServiceTargets{NodeIDs: []string{s1.id, old.id}}
	sy := c.spec18("old-sync")
	sy.Targets = two
	sy.Cache = &apiv1.CachePolicy{DefaultTTLSeconds: 600, Sync: &apiv1.CacheSync{Mode: apiv1.CacheSyncPush, MinTTLSeconds: 1}, Negative: &apiv1.NegativeCache{NotFoundTTLSeconds: 60}}
	sy.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzipBr}
	sy.Headers = &apiv1.HeaderRules{OriginSecurity: apiv1.OriginSecurityPass}
	yv := c.create(sy)
	c.applied(yv.ID, []*node{s1, old})
	host := sy.Domains[0]
	t := &tally{}
	for i, x := range []struct{ from, to *node }{{s1, old}, {old, s1}} {
		p := fmt.Sprintf("/sync-%d.html", i)
		ask(x.from, "h2", host, p, "Accept-Encoding", "br")
		ok := waitFor(30*time.Second, func() bool {
			return do(request{addr: x.to.https, host: host, path: p, proto: "h2", method: "HEAD"}).h.Get("X-Cache") == "HIT"
		})
		r := ask(x.to, "h2", host, p)
		t.want(ok && r.status == 200 && r.body == originPage("/p18/old-sync"+p) && r.h.Get("X-Cache-Fill") == "peer", "%s to %s: %s fill %q", x.from.name, x.to.name, r, r.h.Get("X-Cache-Fill"))
	}
	r := ask(s1, "h2", host, "/sync-1.html", "Accept-Encoding", "br")
	c.until(20*time.Second, "a variant of the old edge's copy", func() bool {
		r = ask(s1, "h2", host, "/sync-1.html", "Accept-Encoding", "br")
		return r.h.Get("Content-Encoding") == "br"
	})
	t.want(r.text() == originPage("/p18/old-sync/sync-1.html"), "variant of a peer's copy: %.60s", r.text())
	ask(s1, "h2", host, "/missing-sync.txt")
	nf := ask(old, "h2", host, "/missing-sync.txt")
	t.want(nf.status == 404, "kept 404 beside sync: %s", nf)
	check("18.73", "cache sync between a new and an old edge, both ways", t.ok(), "%s", t)

	var sh apiv1.Share
	c.owner.must("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "p18-cache"}, &sh)
	for _, n := range []*node{s1, old} {
		c.member(sh.ID, n, apiv1.ShareReadWrite, "p18cache")
	}
	cs := c.spec18("old-share")
	cs.Targets = two
	cs.Cache = &apiv1.CachePolicy{DefaultTTLSeconds: 3600, Share: &apiv1.CacheShare{ShareID: sh.ID}}
	cs.Compression, cs.Headers = sy.Compression, sy.Headers
	sv := c.create(cs)
	c.applied(sv.ID, []*node{s1, old})
	t = &tally{}
	for i, x := range []struct{ from, to *node }{{s1, old}, {old, s1}} {
		p := fmt.Sprintf("/share-%d.html", i)
		ask(x.from, "h2", cs.Domains[0], p)
		file := filepath.Join(c.dir, x.to.name+"-p18cache", filepath.FromSlash(p[1:]))
		waitFor(90*time.Second, func() bool { b, err := os.ReadFile(file); return err == nil && len(b) > 0 })
		time.Sleep(12 * time.Second) // the metadata file replicates on its own
		r := ask(x.to, "h2", cs.Domains[0], p)
		t.want(r.status == 200 && r.body == originPage("/p18/old-share"+p) && r.h.Get("X-Cache-Fill") == "share", "%s to %s: %s fill %q", x.from.name, x.to.name, r, r.h.Get("X-Cache-Fill"))
	}
	// Plain replication: a file written on the source reaches old and new.
	src := filepath.Join(c.dir, "sfo-edge-01-share", "late.txt")
	must(os.WriteFile(src, []byte("late\n"), 0o644))
	old60 := time.Now().Add(-time.Minute)
	must(os.Chtimes(src, old60, old60))
	for _, n := range all {
		ok := waitFor(60*time.Second, func() bool { return ask(n, "h2", "www.flow.test", "/late.txt").body == "late\n" })
		t.want(ok, "late.txt on %s", n.name)
	}
	check("18.74", "cache to share both ways, and replication of a share to old and new edges", t.ok(), "%s", t)
}

// ---- 18u upgrade of a 1.1.14 cluster ----

// shot is what a client sees of one URL.
type shot struct {
	status  int
	body    string
	headers string
}

func (c *cluster) shots() map[string]shot {
	out := map[string]shot{}
	add := func(key string, r response) {
		var hs []string
		for k, vs := range r.h {
			switch k {
			case "Date", "Age", "X-Cache", "X-Eridian-Site": // change by themselves
				continue
			}
			v := strings.Join(vs, "|")
			if k == "Location" { // any edge of the site may be chosen
				for _, e := range c.edges() {
					v = strings.ReplaceAll(v, e.name, "<edge>")
					v = strings.ReplaceAll(v, e.http[strings.LastIndex(e.http, ":"):], "<port>")
					v = strings.ReplaceAll(v, e.https[strings.LastIndex(e.https, ":"):], "<port>")
				}
			}
			hs = append(hs, k+": "+v)
		}
		slices.Sort(hs)
		s := shot{status: r.status, body: r.body, headers: strings.Join(hs, "\n")}
		if r.err != nil {
			s.body = "error: " + r.err.Error()
		}
		out[key] = s
	}
	for _, e := range c.edges() {
		for _, x := range []struct {
			proto, host, path, method string
			hdr                       []string
		}{
			{"h2", "www.flow.test", "/index.html", "", nil}, {"", "www.flow.test", "/", "", nil}, {"h3", "www.flow.test", "/docs/guide.txt", "", nil}, {"h1", "www.flow.test", "/docs", "", nil},
			{"h2", "www.flow.test", "/index.html", "", []string{"Range", "bytes=0-3"}}, {"h2", "www.flow.test", "/none.txt", "", nil}, {"h2", "www.flow.test", "/index.html", "HEAD", nil}, {"h2", "www.flow.test", "/index.html", "POST", nil},
			{"h2", "www.flow.test", "/index.html", "OPTIONS", []string{"Origin", "https://app.example", "Access-Control-Request-Method", "GET"}}, {"h2", "www.flow.test", "/index.html", "", []string{"Accept-Encoding", "gzip, br", "Origin", "https://app.example"}},
			{"", "media.flow.test", "/kept.txt", "", nil}, {"", "media.flow.test", "/kept.txt?x=1&deny_ips=1&eri_sig=mine", "", nil}, {"", "media.flow.test", "/a%2Fb.txt", "", nil}, {"", "media.flow.test", "/x;y=1/z.txt", "", nil},
			{"h2", "page.p18.flow.test", "/dir/page.html", "", []string{"Accept-Encoding", "gzip, br"}}, {"h2", "page.p18.flow.test", "/dir/page.html", "", []string{"Range", "bytes=5-9"}}, {"h1", "page.p18.flow.test", "/missing.txt", "", nil},
			{"", "secure.flow.test", "/kept.txt?a=1", "", nil}, {"h2", "secure.flow.test", "/kept.txt", "", nil}, {"", "nobody.flow.test", "/", "", nil},
		} {
			add(strings.Join([]string{e.name, protoName(x.proto), x.method, x.host + x.path, strings.Join(x.hdr, " ")}, " "),
				do(request{addr: map[bool]string{true: e.http, false: e.https}[x.proto == ""], host: x.host, path: x.path, proto: x.proto, method: x.method, hdr: x.hdr}))
		}
	}
	for _, l := range c.lookups() {
		for _, x := range []struct{ host, path, method string }{{webHost, "/docs/guide.txt", ""}, {webHost, "/none.txt", ""}, {mediaHost, "/a%2Fb.txt?x=%20", ""}, {mediaHost, "/x", "OPTIONS"}, {globalHost, "/index.html", "HEAD"}, {"nobody.flow.test", "/", ""}} {
			add(l.name+" "+x.method+" "+x.host+x.path, do(request{addr: l.http, host: x.host, path: x.path, method: x.method}))
		}
	}
	return out
}

func compare(was, is map[string]shot) *tally {
	t := &tally{}
	for k, a := range was {
		b := is[k]
		diff := ""
		if a.headers != b.headers {
			for _, l := range strings.Split(a.headers, "\n") {
				if !slices.Contains(strings.Split(b.headers, "\n"), l) {
					diff += " -" + l
				}
			}
			for _, l := range strings.Split(b.headers, "\n") {
				if !slices.Contains(strings.Split(a.headers, "\n"), l) {
					diff += " +" + l
				}
			}
		}
		t.want(a == b, "%s: %d %.40q, was %d %.40q%s", k, b.status, b.body, a.status, a.body, diff)
	}
	slices.Sort(t.bad)
	return t
}

// watchRevisions notes every snapshot revision each node applies.
func (c *cluster) watchRevisions() (stop func() map[string][]string) {
	seen, files := map[string][]string{}, map[string]string{}
	for _, n := range c.nodes {
		files[n.name] = c.snapshotFile(n)
	}
	quit, done := make(chan struct{}), make(chan struct{})
	look := func() {
		for name, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			if m := revisionRe.FindSubmatch(b); m != nil {
				if l := seen[name]; len(l) == 0 || l[len(l)-1] != string(m[1]) {
					seen[name] = append(l, string(m[1]))
				}
			}
		}
	}
	look()
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			case <-time.After(100 * time.Millisecond):
				look()
			}
		}
	}()
	return func() map[string][]string { close(quit); <-done; look(); return seen }
}

func (c *cluster) flowUpgrade(newBin string) {
	page := c.spec18("page")
	page.Cache.DefaultTTLSeconds = 600
	pv := c.create(page)
	c.applied(pv.ID, c.edges())
	c.ready()
	time.Sleep(2 * time.Second)
	c.shots() // fills the caches
	was := c.shots()
	hits := func() (n int, miss string) {
		for _, e := range c.edges() {
			r := ask(e, "h2", "page.p18.flow.test", "/dir/page.html")
			if r.h.Get("X-Cache") == "HIT" {
				n++
			} else {
				miss += " " + e.name + "=" + r.h.Get("X-Cache")
			}
		}
		return n, miss
	}
	originBefore := originHits("/p18/page/dir/page.html")

	// Clients read during the whole upgrade, except from the server being
	// restarted.
	var mu sync.Mutex
	down := map[*node]bool{}
	es := c.edges()
	l := startLoad(8, func(w int) string {
		e, p := es[w%4], []string{"h2", ""}[w/4]
		mu.Lock()
		skip := down[e]
		mu.Unlock()
		if skip {
			return ""
		}
		r := ask(e, p, "www.flow.test", "/docs/guide.txt")
		mu.Lock()
		defer mu.Unlock()
		if r.status != 200 && !down[e] {
			return e.name + " " + r.String()
		}
		return ""
	})
	replace := func(p *proc) {
		p.stop()
		p.bin = newBin
		c.start(p)
	}

	// Controller first: the snapshots must stay the same.
	revs := c.watchRevisions()
	c.ctl.stop()
	c.ctl.bin = newBin
	c.start(&c.ctl)
	c.waitController()
	time.Sleep(45 * time.Second) // every node reconnects and reports at least once
	seen := revs()
	most, ev := 0, []string{}
	for _, n := range c.nodes {
		most = max(most, len(seen[n.name])-1)
		ev = append(ev, fmt.Sprintf("%s %d", n.name, len(seen[n.name])-1))
	}
	t := compare(was, c.shots())
	check("18.80", "controller of a 1.1.14 cluster upgraded: old edges and lookups answer exactly as before", t.ok(), "%s", t)
	check("18.81", "controller upgraded: no reload storm", most <= 1, "new snapshots per server in 45 s: %s", strings.Join(ev, ", "))

	for _, n := range c.lookups() {
		replace(&n.proc)
		c.until(30*time.Second, n.name+" to answer", func() bool { return c.fetch(n, webHost, "/index.html").ok() && c.fetch(n, mediaHost, "/x.txt").ok() })
	}
	t = compare(was, c.shots())
	check("18.82", "lookups upgraded: same answers", t.ok(), "%s", t)

	revs = c.watchRevisions()
	for _, n := range es {
		mu.Lock()
		down[n] = true
		mu.Unlock()
		replace(&n.proc)
		c.until(40*time.Second, n.name+" to serve", func() bool {
			return ask(n, "h2", "www.flow.test", "/docs/guide.txt").status == 200 && ask(n, "", "media.flow.test", "/kept.txt").status == 200
		})
		mu.Lock()
		delete(down, n)
		mu.Unlock()
	}
	n, miss := hits()
	time.Sleep(20 * time.Second)
	c.until(60*time.Second, "both SFO edges to be used", func() bool {
		m, bad := c.spread(webHost, "/index.html", 6)
		return len(bad) == 0 && only(m, "sfo-edge-01", "sfo-edge-02")
	})
	seen = revs()
	most, ev = 0, nil
	for _, x := range c.nodes {
		most = max(most, len(seen[x.name])-1)
		ev = append(ev, fmt.Sprintf("%s %d", x.name, len(seen[x.name])-1))
	}
	total, errs := l.stop()
	t = compare(was, c.shots())
	check("18.83", "edges upgraded one by one: same status, headers and bodies as 1.1.14", t.ok(), "%s", t)
	check("18.84", "caches survive the upgrade", n == len(es) && originHits("/p18/page/dir/page.html") == originBefore, "%d of %d edges HIT%s; origin requests for the page before %d, after %d", n, len(es), miss, originBefore, originHits("/p18/page/dir/page.html"))
	check("18.85", "edges upgraded: no reload storm, no failed request on the servers in service", most <= len(es)+1 && len(errs) == 0 && total > 200, "new snapshots per server: %s; %d requests, %d failed%s", strings.Join(ev, ", "), total, len(errs), first(errs))

	// Then turn on protection.
	k := c.newKey("after upgrade")
	c.mustEdit(pv.ID, "?strict=1", func(r *apiv1.ServiceRequest) { r.SignedURLs = &apiv1.SignedURLs{KeyIDs: []string{k.id}} })
	c.applied(pv.ID, es)
	time.Sleep(time.Second)
	t = &tally{}
	for _, e := range es {
		a, b := ask(e, "h2", "page.p18.flow.test", "/dir/page.html"), ask(e, "h2", "page.p18.flow.test", link(pv.ID, k, "/dir/page.html", linkOpt{}))
		t.want(a.reason() == "signature_missing" && b.status == 200 && b.h.Get("X-Cache") == "HIT", "%s: unsigned %s, signed %d %s", e.name, a, b.status, b.h.Get("X-Cache"))
	}
	check("18.86", "protection turned on after the upgrade covers files cached by 1.1.14", t.ok(), "%s", t)
}

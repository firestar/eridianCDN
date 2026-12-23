package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// basic is the plain cached service most checks use: default TTL 60 s,
// every query parameter in the key, one origin.
func (l *lab) basic() *service {
	return l.service("basic", []edge{l.a1, l.a2}, &apiv1.CachePolicy{DefaultTTLSeconds: 60}, upstream("p", l.p, "", 30))
}

// ---- flow 2: cache ----

func flowCache(l *lab) {
	r, e, s := l.rep, l.a1, l.basic()

	// States.
	p := l.path("miss-hit")
	a, b := l.get(e, s, p), l.get(e, s, p)
	r.check(a.is("MISS", "P:"+p) && b.is("HIT", "P:"+p) && l.p.count(p) == 1, "MISS then HIT, one origin request",
		"%s, then %s; origin requests %d", a, b, l.p.count(p))
	p = l.path("ttl")
	l.p.set(p, etagged("v1", 2, []byte("v1")))
	a, b = l.get(e, s, p), l.get(e, s, p)
	time.Sleep(2500 * time.Millisecond)
	c := l.get(e, s, p)
	inm := l.p.last(p).header.Get("If-None-Match")
	l.p.set(p, etagged("v2", 2, []byte("v2")))
	time.Sleep(2500 * time.Millisecond)
	d := l.get(e, s, p)
	r.check(a.is("MISS", "v1") && b.is("HIT", "v1") && c.is("REVALIDATED", "v1") && inm == `"v1"` && d.is("MISS", "v2"),
		"origin max-age expires, 304 revalidates, new content replaces", "%s, %s, after 2.5 s %s (If-None-Match %s), changed origin %s", a, b, c, inm, d)

	swr := l.service("swr", []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 60, StaleWhileRevalidateSeconds: 20}, upstream("p", l.p, "", 30))
	p = l.path("swr")
	l.p.set(p, etagged("v1", 1, []byte("v1")))
	l.get(e, swr, p)
	rp := etagged("v2", 60, []byte("v2"))
	rp.delay = time.Second
	l.p.set(p, rp)
	time.Sleep(1500 * time.Millisecond)
	a = l.get(e, swr, p)
	time.Sleep(1500 * time.Millisecond)
	b = l.get(e, swr, p)
	r.check(a.is("STALE", "v1") && a.took < 500*time.Millisecond && b.is("HIT", "v2") && l.p.count(p) == 2,
		"stale-while-revalidate: STALE at once, refreshed in the background", "%s in %s, then %s; origin requests %d", a, a.took.Round(time.Millisecond), b, l.p.count(p))

	// TTL sources.
	p = l.path("smaxage")
	l.p.set(p, reply{hdr: map[string]string{"Cache-Control": "max-age=1, s-maxage=30"}, body: []byte("x")})
	l.get(e, s, p)
	time.Sleep(1500 * time.Millisecond)
	a = l.get(e, s, p)
	r.check(a.cache() == "HIT", "s-maxage wins over max-age", "max-age=1, s-maxage=30 after 1.5 s: %s", a)
	p = l.path("default-ttl")
	l.p.set(p, reply{body: []byte("x")})
	l.get(e, s, p)
	a = l.get(e, s, p)
	zero := l.service("zerottl", []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 0}, upstream("p", l.p, "", 30))
	l.get(e, zero, p)
	b = l.get(e, zero, p)
	r.check(a.cache() == "HIT" && b.cache() == "BYPASS", "no origin TTL: default_ttl_seconds applies, 0 means not cached",
		"default 60: %s; default 0: %s", a, b)
	maxed := l.service("maxttl", []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 1, MaxTTLSeconds: 2}, upstream("p", l.p, "", 30))
	p = l.path("max-ttl")
	l.p.set(p, etagged("v1", 3600, []byte("x")))
	l.get(e, maxed, p)
	a = l.get(e, maxed, p)
	time.Sleep(2500 * time.Millisecond)
	b = l.get(e, maxed, p)
	r.check(a.cache() == "HIT" && b.cache() == "REVALIDATED", "max_ttl_seconds caps the origin's max-age", "max 2 s, origin 3600 s: %s, after 2.5 s %s", a, b)
	over := l.service("override", []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 4, OverrideOrigin: true}, upstream("p", l.p, "", 30))
	p1, p2, p3 := l.path("over-short"), l.path("over-long"), l.path("over-nostore")
	l.p.set(p1, etagged("v1", 1, []byte("x")))
	l.p.set(p2, etagged("v1", 3600, []byte("x")))
	l.p.set(p3, reply{hdr: map[string]string{"Cache-Control": "no-store"}, body: []byte("x")})
	for _, q := range []string{p1, p2, p3} {
		l.get(e, over, q)
	}
	time.Sleep(1500 * time.Millisecond)
	a = l.get(e, over, p1)
	c = l.get(e, over, p3)
	time.Sleep(3 * time.Second)
	b = l.get(e, over, p2)
	r.check(a.cache() == "HIT" && b.cache() == "REVALIDATED" && c.cache() == "BYPASS", "override_origin replaces the origin's TTL but not no-store",
		"override 4 s: origin max-age=1 after 1.5 s %s; origin max-age=3600 after 4.5 s %s; no-store %s", a.cache(), b.cache(), c.cache())

	// Query modes.
	p = l.path("q-all")
	l.get(e, s, p+"?a=1&b=2")
	a, b = l.get(e, s, p+"?b=2&a=1"), l.get(e, s, p+"?a=1&b=3")
	r.check(a.is("HIT", "P:"+p+"?a=1&b=2") && b.cache() == "MISS", "query all: order ignored, values split the cache", "reordered %s, other value %s", a, b)
	ign := l.service("qignore", []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 60, Query: apiv1.CacheQueryIgnore}, upstream("p", l.p, "", 30))
	p = l.path("q-ignore")
	a, b = l.get(e, ign, p+"?a=1"), l.get(e, ign, p+"?a=2")
	r.check(a.is("MISS", "P:"+p) && b.is("HIT", "P:"+p), "query ignore: one entry, query not sent to the origin", "%s, %s", a, b)
	allow := l.service("qallow", []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 60, Query: apiv1.CacheQueryAllowlist, QueryParams: []string{"w"},
		KeyHeaders: []string{"X-Variant"}}, upstream("p", l.p, "", 30))
	p = l.path("q-allow")
	a = l.get(e, allow, p+"?w=1&utm=a")
	b, c = l.get(e, allow, p+"?utm=b&w=1"), l.get(e, allow, p+"?w=2")
	r.check(a.is("MISS", "P:"+p+"?w=1") && b.cache() == "HIT" && c.is("MISS", "P:"+p+"?w=2"), "query allowlist: only listed parameters count", "%s, other utm %s, other w %s", a, b, c)

	// Key headers and Vary.
	p = l.path("key-header")
	l.p.on(p, func(q *http.Request) reply {
		return reply{hdr: map[string]string{"Cache-Control": "max-age=60", "Vary": "X-Variant"}, body: []byte("variant " + q.Header.Get("X-Variant"))}
	})
	l.get(e, allow, p, "X-Variant", "a")
	a, b = l.get(e, allow, p, "X-Variant", "b"), l.get(e, allow, p, "X-Variant", "a")
	c = l.get(e, s, p, "X-Variant", "a")
	r.check(a.is("MISS", "variant b") && b.is("HIT", "variant a") && c.cache() == "BYPASS", "key headers split the cache and permit their Vary; other Vary is not cached",
		"b %s, a again %s, service without the key header %s", a, b, c)

	// Never stored.
	for _, x := range []struct {
		name string
		rp   reply
	}{
		{"Set-Cookie", reply{hdr: map[string]string{"Cache-Control": "max-age=60"}, cookies: []string{"sid=1"}, body: []byte("x")}},
		{"Cache-Control private", reply{hdr: map[string]string{"Cache-Control": "private, max-age=60"}, body: []byte("x")}},
		{"Cache-Control no-store", reply{hdr: map[string]string{"Cache-Control": "no-store"}, body: []byte("x")}},
		{"Vary *", reply{hdr: map[string]string{"Cache-Control": "max-age=60", "Vary": "*"}, body: []byte("x")}},
	} {
		p = l.path("nostore")
		l.p.set(p, x.rp)
		a, b = l.get(e, s, p), l.get(e, s, p)
		r.check(a.is("BYPASS", "x") && b.is("BYPASS", "x") && l.p.count(p) == 2 && len(b.h.Values("Set-Cookie")) == 0, x.name+" is not cached",
			"%s, %s; origin requests %d; Set-Cookie to client %q", a, b, l.p.count(p), b.h.Values("Set-Cookie"))
	}

	// Age.
	p = l.path("age")
	a = l.get(e, s, p)
	time.Sleep(2100 * time.Millisecond)
	b = l.get(e, s, p)
	age, _ := strconv.Atoi(b.h.Get("Age"))
	r.check(a.h.Get("Age") == "0" && age >= 2 && age <= 4, "Age counts seconds since the fill", "MISS Age %q, 2.1 s later Age %q", a.h.Get("Age"), b.h.Get("Age"))
	p = l.path("origin-age")
	l.p.set(p, reply{hdr: map[string]string{"Cache-Control": "max-age=60", "Age": "59"}, body: []byte("x")})
	l.get(e, s, p)
	time.Sleep(2100 * time.Millisecond)
	a = l.get(e, s, p)
	r.info("origin sends its own Age", "max-age=60, Age: 59, 2.1 s later: %s, Age %q (RFC 9111 would count the origin's Age)", a, a.h.Get("Age"))

	// HEAD.
	p = l.path("head")
	a = l.do(e, s, "HEAD", p)
	b = l.get(e, s, p)
	c = l.do(e, s, "HEAD", p)
	want := strconv.Itoa(len("P:" + p))
	r.check(a.status == 200 && a.cache() == "BYPASS" && a.h.Get("Content-Length") == want && b.cache() == "MISS" &&
		c.cache() == "HIT" && c.h.Get("Content-Length") == want && len(c.body) == 0 && l.p.count(p) == 2,
		"HEAD on a cold object asks the origin and stores nothing; on a warm one it is a HIT",
		"cold %s len %s, GET %s, warm %s len %s; origin requests %d", a.cache(), a.h.Get("Content-Length"), b.cache(), c.cache(), c.h.Get("Content-Length"), l.p.count(p))
}

// ---- flow 3: coalescing ----

const crowd = 150

// rush sends n GETs at once.
func (l *lab) rush(n int, e edge, s *service, path string) []answer {
	out := make([]answer, n)
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := range out {
		wg.Go(func() { <-gate; out[i] = l.get(e, s, path) })
	}
	close(gate)
	wg.Wait()
	return out
}

func good(as []answer, body string) (n int, bad string) {
	for _, a := range as {
		if a.err == nil && a.status == 200 && string(a.body) == body {
			n++
		} else if bad == "" {
			bad = "; first bad: " + a.String()
		}
	}
	return n, bad
}

func flowCoalesce(l *lab) {
	r, e, s := l.rep, l.a1, l.basic()
	body := strings.Repeat("coalesce ", 20000)
	for _, x := range []struct {
		name          string
		delay, spread time.Duration
	}{{"fast origin", 0, 0}, {"origin slow to answer (2 s)", 2 * time.Second, 0}, {"origin slow body (2 s)", 0, 2 * time.Second}} {
		p := l.path("crowd")
		l.p.set(p, reply{hdr: map[string]string{"Cache-Control": "max-age=60"}, body: []byte(body), delay: x.delay, spread: x.spread})
		n, bad := good(l.rush(crowd, e, s, p), body)
		r.check(n == crowd && l.p.count(p) == 1, fmt.Sprintf("%d clients, cold object, %s: one origin request", crowd, x.name),
			"%d/%d complete answers, origin requests %d%s", n, crowd, l.p.count(p), bad)
	}
	p := l.path("leader-leaves")
	l.p.set(p, reply{hdr: map[string]string{"Cache-Control": "max-age=60"}, body: []byte(body), delay: 2 * time.Second})
	go l.abandon(e, s, p, 1, 500*time.Millisecond)
	l.wait(5*time.Second, "the first client's origin request", func() bool { return l.p.count(p) == 1 })
	n, bad := good(l.rush(crowd, e, s, p), body)
	r.check(n == crowd && l.p.count(p) == 1 && l.p.left(p) == 0, "first client disconnects: the others still get one shared fill",
		"%d/%d complete answers, origin requests %d, origin saw %d aborts%s", n, crowd, l.p.count(p), l.p.left(p), bad)
	p = l.path("lone-leaves")
	l.p.set(p, reply{hdr: map[string]string{"Cache-Control": "max-age=60"}, body: []byte(body), delay: time.Second})
	l.abandon(e, s, p, 1, 300*time.Millisecond)
	time.Sleep(1500 * time.Millisecond)
	a := l.get(e, s, p)
	r.check(a.cache() == "HIT" && l.p.count(p) == 1, "only client disconnects: the fill still completes", "next client %d %s, origin requests %d", a.status, a.cache(), l.p.count(p))
	p = l.path("uncacheable")
	l.p.set(p, reply{hdr: map[string]string{"Cache-Control": "no-store"}, body: []byte("x"), delay: 500 * time.Millisecond})
	n, bad = good(l.rush(crowd, e, s, p), "x")
	r.check(n == crowd, "uncacheable object: everyone is answered", "%d/%d complete answers, origin requests %d (not coalesced)%s", n, crowd, l.p.count(p), bad)
}

// ---- flow 4: purge ----

// versions scripts path so every request sees the version current when it
// arrives.
type versions struct {
	mu sync.Mutex
	v  string
}

func (v *versions) set(s string) { v.mu.Lock(); v.v = s; v.mu.Unlock() }
func (v *versions) get() string  { v.mu.Lock(); defer v.mu.Unlock(); return v.v }

func (l *lab) versioned(maxAge int, delay func() time.Duration, paths ...string) *versions {
	v := &versions{v: "v1"}
	for _, p := range paths {
		l.p.on(p, func(*http.Request) reply {
			rp := etagged(v.get(), maxAge, []byte(v.get()))
			if delay != nil {
				rp.delay = delay()
			}
			return rp
		})
	}
	return v
}

func flowPurge(l *lab) {
	r, s := l.rep, l.basic()
	e := l.a1

	// Scope.
	pre := l.path("pre")
	in, in2, exact, other := pre+"/a", pre+"/b/c", l.path("exact"), l.path("other")
	all := []string{in, in2, exact, other}
	v := l.versioned(600, nil, all...)
	fill := func() {
		for _, p := range all {
			for _, x := range s.edges {
				l.get(x, s, p)
			}
		}
		l.get(e, s, exact+"?q=1")
	}
	state := func(want map[string]string) (bool, string) {
		ok, ev := true, ""
		for _, p := range all {
			for _, x := range s.edges {
				a := l.get(x, s, p)
				ok = ok && string(a.body) == want[p]
				ev += fmt.Sprintf("%s@%s %s; ", p, x.name, a)
			}
		}
		return ok, ev
	}
	fill()
	v.set("v2")
	var pv apiv1.CachePurgePreview
	must(l.c.do("POST", "/api/v1/services/"+s.id+"/purges?dry_run=1", apiv1.CachePurgeRequest{Schema: apiv1.SchemaCachePurgeRequest, All: true}, &pv, 0))
	time.Sleep(3 * time.Second)
	var sc apiv1.ServiceCache
	must(l.c.do("GET", "/api/v1/services/"+s.id+"/purges", nil, &sc, 0))
	ok, ev := state(map[string]string{in: "v1", in2: "v1", exact: "v1", other: "v1"})
	r.check(ok && pv.Applies && sc.Seq == pv.CurrentSeq, "dry run changes nothing", "next_seq %d, sequence still %d; %s", pv.NextSeq, sc.Seq, ev)
	d := l.purge(s, apiv1.CachePurgeRequest{Paths: []string{exact}})
	q := l.get(e, s, exact+"?q=1")
	ok, ev = state(map[string]string{in: "v1", in2: "v1", exact: "v2", other: "v1"})
	r.check(ok && string(q.body) == "v2", "exact path purge: that path (every query variant) on both edges, nothing else", "applied in %s; ?q=1 %s; %s", d.Round(time.Millisecond), q, ev)
	v.set("v3")
	d = l.purge(s, apiv1.CachePurgeRequest{Prefixes: []string{pre + "/"}})
	ok, ev = state(map[string]string{in: "v3", in2: "v3", exact: "v2", other: "v1"})
	r.check(ok, "prefix purge: everything below it, nothing else", "applied in %s; %s", d.Round(time.Millisecond), ev)
	v.set("v4")
	d = l.purge(s, apiv1.CachePurgeRequest{All: true})
	ok, ev = state(map[string]string{in: "v4", in2: "v4", exact: "v4", other: "v4"})
	r.check(ok, "purge everything", "applied in %s; %s", d.Round(time.Millisecond), ev)

	// The index document has two URLs and one cache entry.
	idx := l.spec("index", []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 60}, upstream("p", l.p, "", 30))
	idx.IndexDocument = "index.html"
	is := l.publish(idx, []edge{l.a1})
	for _, x := range []struct{ name, first, second string }{
		{"filled by /dir/, purge /dir/index.html", "/", "/index.html"}, {"filled by /dir/index.html, purge /dir/", "/index.html", "/"}} {
		dir := l.path("dir")
		v := l.versioned(600, nil, dir+"/index.html")
		l.get(e, is, dir+x.first)
		b := l.get(e, is, dir+x.second)
		v.set("v2")
		l.purge(is, apiv1.CachePurgeRequest{Paths: []string{dir + x.second}})
		a := l.get(e, is, dir+x.second)
		r.check(string(a.body) == "v2", "index document: "+x.name, "GET %s before %s; after purging exactly that path %s", dir+x.second, b, a)
	}

	// A fill in progress when the purge arrives.
	slow := l.path("in-flight")
	var once sync.Once
	v = l.versioned(600, func() (d time.Duration) { once.Do(func() { d = 6 * time.Second }); return d }, slow)
	first := make(chan answer, 1)
	go func() { first <- l.get(e, s, slow) }()
	l.wait(5*time.Second, "the slow fill to start", func() bool { return l.p.count(slow) == 1 })
	v.set("v2")
	d = l.purge(s, apiv1.CachePurgeRequest{Paths: []string{slow}})
	during := l.get(e, s, slow) // asked after the purge applied
	f := <-first
	after := l.get(e, s, slow)
	r.check(string(after.body) == "v2", "fill in progress at the purge does not stay cached", "applied in %s; the old fill's client got %s; next request %s", d.Round(time.Millisecond), f, after)
	r.check(string(during.body) == "v2", "request made after the purge does not get the old fill in progress",
		"request sent after the purge applied: %s after %s; origin requests %d", during, during.took.Round(time.Millisecond), l.p.count(slow))

	flowPurgeSync(l)
	flowPurgeShare(l)
}

// never polls path on both edges for d and reports the first answer with
// body old.
func (l *lab) never(s *service, path, old string, d time.Duration) (bool, string) {
	n, last := 0, map[string]string{}
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		for _, e := range s.edges {
			a := l.get(e, s, path)
			n++
			if string(a.body) == old || a.status != 200 {
				return false, fmt.Sprintf("%s answered %s", e.name, a)
			}
			last[e.name] = a.String()
		}
	}
	return true, fmt.Sprintf("%d requests in %s, none old; last %v", n, d, last)
}

func flowPurgeSync(l *lab) {
	r := l.rep
	s := l.service("sync", []edge{l.a1, l.a2}, &apiv1.CachePolicy{DefaultTTLSeconds: 60,
		Sync: &apiv1.CacheSync{Mode: apiv1.CacheSyncPush, MinTTLSeconds: 1}}, upstream("p", l.p, "", 30))
	p := l.path("synced")
	v := l.versioned(600, nil, p)
	l.get(l.a1, s, p)
	d := l.wait(20*time.Second, "cache sync to push the fill", func() bool { return l.cached(l.a2, s, p) })
	a := l.get(l.a2, s, p)
	// The HEADs of the wait reach the origin while the edge has no copy.
	r.check(a.is("HIT", "v1") && a.h.Get("X-Cache-Fill") == "peer" && l.p.gets(p) == 1, "cache sync delivers a fill to the other edge",
		"after %s %s; origin GETs %d", d.Round(time.Millisecond), a, l.p.gets(p))
	v.set("v2")
	l.purge(s, apiv1.CachePurgeRequest{Paths: []string{p}})
	ok, ev := l.never(s, p, "v1", 5*time.Second)
	r.check(ok, "purge with cache sync: the old copy does not come back", "%s", ev)

	p = l.path("synced-in-flight")
	var once sync.Once
	v = l.versioned(600, func() (d time.Duration) { once.Do(func() { d = 5 * time.Second }); return d }, p)
	done := make(chan answer, 1)
	go func() { done <- l.get(l.a1, s, p) }()
	l.wait(5*time.Second, "the slow fill to start", func() bool { return l.p.count(p) == 1 })
	v.set("v2")
	l.purge(s, apiv1.CachePurgeRequest{Paths: []string{p}})
	f := <-done             // the old fill is stored and announced now
	time.Sleep(time.Second) // time to reach the other edge before anything refills it
	ok, ev = l.never(s, p, "v1", 5*time.Second)
	r.check(ok, "purge with cache sync: an old fill finishing after the purge does not reach any edge", "old fill's client got %s; %s", f, ev)
}

func flowPurgeShare(l *lab) {
	r := l.rep
	if l.svcs["flow-share"] == nil {
		var sh apiv1.Share
		must(l.c.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "flow-cache"}, &sh, 0))
		for _, e := range []edge{l.a1, l.a2} {
			must(l.c.do("PUT", "/api/v1/shares/"+sh.ID+"/members/"+e.id, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
				Role: apiv1.ShareReadWrite, Path: l.shareDir(e)}, nil, 0))
		}
		l.service("share", []edge{l.a1, l.a2}, &apiv1.CachePolicy{DefaultTTLSeconds: 60, Share: &apiv1.CacheShare{ShareID: sh.ID}}, upstream("p", l.p, "", 30))
	}
	s := l.svcs["flow-share"]
	used, unused := l.path("shared-used"), l.path("shared-unused")
	v := l.versioned(3600, nil, used, unused)
	has := func(e edge, p, body string) bool {
		b, err := os.ReadFile(filepath.Join(l.shareDir(e), filepath.FromSlash(p[1:])))
		return err == nil && string(b) == body
	}
	l.get(l.a1, s, used)
	l.get(l.a1, s, unused)
	d := l.wait(120*time.Second, "the share to replicate the fills", func() bool { return has(l.a2, used, "v1") && has(l.a2, unused, "v1") })
	// The metadata file replicates on its own: ask until the edge uses it.
	time.Sleep(12 * time.Second)
	a := l.get(l.a2, s, used)
	r.check(a.is("HIT", "v1") && a.h.Get("X-Cache-Fill") == "share" && l.p.count(used) == 1, "cache to share serves the other edge's first miss",
		"replicated after %s: %s; origin requests %d", d.Round(time.Second), a, l.p.count(used))
	v.set("v2")
	l.purge(s, apiv1.CachePurgeRequest{Paths: []string{used, unused}})
	// First, before any sweep: this edge never loaded it, only the old file
	// is in its share folder.
	a = l.get(l.a2, s, unused)
	b := l.get(l.a1, s, unused)
	ok1, ev1 := l.never(s, used, "v1", 15*time.Second)
	ok2, ev2 := l.never(s, unused, "v1", 15*time.Second)
	r.check(ok1 && ok2 && string(a.body) == "v2" && string(b.body) == "v2", "purge with cache to share: the old copy does not come back",
		"loaded object: %s; object only in the replicated share: first request %s; %s", ev1, a, ev2)
	stale := []string{}
	for _, e := range s.edges {
		for _, p := range []string{used, unused} {
			if has(e, p, "v1") {
				stale = append(stale, e.name+p)
			}
		}
	}
	r.check(len(stale) == 0, "purged files are gone from the share folders", "files still holding the old copy 30 s later: %v", stale)

	p := l.path("shared-in-flight")
	var once sync.Once
	v = l.versioned(3600, func() (d time.Duration) { once.Do(func() { d = 5 * time.Second }); return d }, p)
	done := make(chan answer, 1)
	go func() { done <- l.get(l.a1, s, p) }()
	l.wait(5*time.Second, "the slow fill to start", func() bool { return l.p.count(p) == 1 })
	v.set("v2")
	l.purge(s, apiv1.CachePurgeRequest{Paths: []string{p}})
	f := <-done
	time.Sleep(13 * time.Second) // time to replicate before anything refills it
	ok, ev := l.never(s, p, "v1", 25*time.Second)
	r.check(ok, "purge with cache to share: an old fill finishing after the purge does not come back", "old fill's client got %s; %s", f, ev)
}

func (l *lab) shareDir(e edge) string { return filepath.Join(l.abs, "route", e.name+"-flowcache") }

// ---- gaps: what the product does not do ----

func flowGaps(l *lab) {
	r, e, s := l.rep, l.a1, l.basic()
	text := []byte(strings.Repeat("compressible text ", 12000))
	p := l.path("compress")
	l.p.on(p, func(q *http.Request) reply {
		rp := reply{hdr: map[string]string{"Cache-Control": "max-age=60", "Content-Type": "text/plain", "Vary": "Accept-Encoding"}, body: text}
		if strings.Contains(q.Header.Get("Accept-Encoding"), "gzip") {
			rp.hdr["Content-Encoding"] = "gzip"
		}
		return rp
	})
	a, b := l.get(e, s, p, "Accept-Encoding", "gzip, br"), l.get(e, s, p, "Accept-Encoding", "gzip, br")
	r.info("compression", "client sends Accept-Encoding: gzip, br for %d bytes of text: %d bytes, Content-Encoding %q (%s), again %q (%s); origin saw Accept-Encoding %q",
		len(text), len(a.body), a.h.Get("Content-Encoding"), a.cache(), b.h.Get("Content-Encoding"), b.cache(), l.p.last(p).header.Get("Accept-Encoding"))
	web := &service{host: "www.route.test"}
	a = l.get(e, web, "/docs/guide.txt", "Accept-Encoding", "gzip, br")
	r.info("compression, share service", "%d, %d bytes, Content-Encoding %q", a.status, len(a.body), a.h.Get("Content-Encoding"))
	err := l.c.do("POST", "/api/v1/services", l.spec("keyae", []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 60, KeyHeaders: []string{"Accept-Encoding"}},
		upstream("p", l.p, "", 30)), nil, 0)
	r.info("Accept-Encoding as a key header", "creating a service with key_headers [Accept-Encoding]: %v", err)

	p = l.path("preencoded")
	l.p.set(p, reply{hdr: map[string]string{"Cache-Control": "max-age=60", "Content-Encoding": "br", "Vary": "Accept-Encoding"}, body: []byte("not really brotli")})
	a, b = l.get(e, s, p), l.get(e, s, p, "Accept-Encoding", "identity")
	r.info("origin always sends Content-Encoding: br", "client without Accept-Encoding: %s, Content-Encoding %q; client with identity: %s, Content-Encoding %q, Vary %q",
		a, a.h.Get("Content-Encoding"), b, b.h.Get("Content-Encoding"), b.h.Get("Vary"))

	p = l.path("preflight")
	a = l.do(e, s, "OPTIONS", p, "Origin", "https://app.example", "Access-Control-Request-Method", "GET", "Access-Control-Request-Headers", "x-token")
	r.info("CORS preflight", "OPTIONS: %d, Allow %q, Access-Control-Allow-Origin %q, origin requests %d", a.status, a.h.Get("Allow"),
		a.h.Get("Access-Control-Allow-Origin"), l.p.count(p))

	p = l.path("headers")
	hs := []string{"X-Custom", "Strict-Transport-Security", "Content-Security-Policy", "X-Frame-Options", "Link", "Referrer-Policy",
		"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials", "X-Robots-Tag", "Content-Disposition"}
	hdr := map[string]string{"Cache-Control": "max-age=60"}
	for _, h := range hs {
		hdr[h] = "v"
	}
	l.p.set(p, reply{hdr: hdr, body: []byte("x")})
	a = l.get(e, s, p)
	var kept, lost []string
	for _, h := range hs {
		if a.h.Get(h) == "" {
			lost = append(lost, h)
		} else {
			kept = append(kept, h)
		}
	}
	r.info("response headers from the origin", "passed on %v; dropped %v; the service document has no field to add headers", kept, lost)

	for _, status := range []int{404, 410, 301} {
		p = l.path("status")
		l.p.set(p, reply{status: status, hdr: map[string]string{"Cache-Control": "max-age=60", "Location": "/elsewhere"}, body: []byte("no")})
		var last answer
		for range 5 {
			last = l.get(e, s, p)
		}
		r.info(fmt.Sprintf("%d with max-age=60", status), "5 requests: last %s, origin requests %d", last, l.p.count(p))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	p = l.path("must-revalidate")
	sie := l.staleSvc()
	l.p.set(p, reply{hdr: map[string]string{"Cache-Control": "max-age=1, must-revalidate", "Etag": `"1"`}, body: []byte("x")})
	l.get(e, sie, p)
	l.p.set(p, reply{status: 503})
	time.Sleep(1500 * time.Millisecond)
	a = l.send(ctx, e, sie, "GET", p)
	r.info("must-revalidate with stale_if_error_seconds", "expired copy while the origin answers 503: %s", a)
}

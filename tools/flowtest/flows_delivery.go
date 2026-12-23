package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
)

// ---- flow 1: publish, staged rollout, rollback ----

func (l *lab) rollout(s *service) apiv1.ServiceRollout {
	var ro apiv1.ServiceRollout
	must(l.c.do("GET", "/api/v1/services/"+s.id+"/rollout", nil, &ro, 0))
	return ro
}

func (l *lab) act(s *service, action string) error {
	return l.c.do("POST", "/api/v1/services/"+s.id+"/rollout/"+action, nil, nil, l.rollout(s).Revision)
}

func (l *lab) draft(serviceID string, spec apiv1.ServiceRequest) (apiv1.ServiceDraft, apiv1.ServicePreview) {
	var d apiv1.ServiceDraft
	must(l.c.do("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: serviceID, Spec: &spec}, &d, 0))
	var pv apiv1.ServicePreview
	must(l.c.do("GET", "/api/v1/drafts/"+d.ID+"/preview", nil, &pv, 0))
	return d, pv
}

func (l *lab) startRollout(d apiv1.ServiceDraft, st apiv1.RolloutStrategy) error {
	return l.c.do("POST", "/api/v1/drafts/"+d.ID+"/rollout", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest, Strategy: st}, nil, d.Revision)
}

// canary releases a1 first, then everything, each on request.
func (l *lab) canary() apiv1.RolloutStrategy {
	return apiv1.RolloutStrategy{Manual: true, Stages: []apiv1.RolloutStage{{NodeIDs: []string{l.a1.id}}, {Percent: 100}}}
}

func flowPublish(l *lab) {
	var shares apiv1.Page[apiv1.Share]
	must(l.c.do("GET", "/api/v1/shares", nil, &shares, 0))
	share := ""
	for _, sh := range shares.Items {
		if sh.Name == "web-assets" {
			share = sh.ID
		}
	}
	both := []edge{l.a1, l.a2}
	name := func(k string) string { return strings.TrimPrefix(l.path(k), "/") }

	sv1 := l.spec(name("pub-share"), both, nil)
	sv1.Origin, sv1.IndexDocument = apiv1.ServiceOrigin{ShareID: share}, "index.html"
	sv2 := sv1
	sv2.Origin.Path = "docs"
	l.publishFlow("share service", sv1, sv2, "/", "<h1>Hello from the edge</h1>", "<h1>Docs</h1>")

	l.p.setDefault(func(r *http.Request) reply {
		return reply{hdr: map[string]string{"Cache-Control": "max-age=600"}, body: []byte("origin path " + r.URL.Path)}
	})
	pv1 := l.spec(name("pub-proxy"), both, &apiv1.CachePolicy{DefaultTTLSeconds: 60}, upstream("p", l.p, "/one", 30))
	pv2 := l.spec(pv1.Domains[0][:strings.Index(pv1.Domains[0], ".")], both, &apiv1.CachePolicy{DefaultTTLSeconds: 60}, upstream("p", l.p, "/two", 30))
	l.publishFlow("proxy service", pv1, pv2, "/page", "origin path /one/page", "origin path /two/page")
}

func (l *lab) publishFlow(kind string, v1, v2 apiv1.ServiceRequest, path, old, new string) {
	r := l.rep
	s := &service{host: v1.Domains[0], edges: []edge{l.a1, l.a2}}
	has := func(e edge, want string) (bool, string) {
		a := l.get(e, s, path)
		body := strings.TrimSpace(string(a.body))
		return a.err == nil && a.status == 200 && strings.Contains(body, want), fmt.Sprintf("%s %d %.70q", e.name, a.status, body)
	}
	both := func(w1, w2 string) (bool, string) {
		ok1, e1 := has(l.a1, w1)
		ok2, e2 := has(l.a2, w2)
		return ok1 && ok2, e1 + "; " + e2
	}
	bad := v1
	bad.Domains = []string{"not a domain"}
	d, pv := l.draft("", bad)
	err := l.startRollout(d, apiv1.RolloutStrategy{})
	r.check(!pv.Valid && len(pv.Problems) > 0 && err != nil, kind+": invalid draft is reported and cannot be rolled out", "valid %v, problems %d, rollout: %v", pv.Valid, len(pv.Problems), err)

	d, pv = l.draft("", v1)
	s.id = d.ServiceID
	a := l.get(l.a1, s, path)
	r.check(pv.Valid && pv.Summary.Add == 2 && a.status == 404, kind+": preview of a new draft names both edges and publishes nothing",
		"valid %v, add %d, problems %v; edge answers %d", pv.Valid, pv.Summary.Add, pv.Problems, a.status)
	must(l.startRollout(d, apiv1.RolloutStrategy{}))
	l.wait(60*time.Second, "first rollout to complete", func() bool { return l.rollout(s).State == apiv1.RolloutCompleted })
	var ok bool
	var ev string
	// A share service serves once the replica holds the file.
	took := l.poll(90*time.Second, func() bool { ok, ev = both(old, old); return ok })
	r.check(ok, kind+": first rollout serves on both edges", "completed; after %s %s", took.Round(time.Millisecond), ev)

	d, pv = l.draft(s.id, v2)
	ok, ev = both(old, old)
	r.check(ok && pv.Valid && pv.Summary.Update == 2, kind+": preview of a change serves the old config", "changes %v, update %d; %s", pv.Changes, pv.Summary.Update, ev)
	must(l.startRollout(d, l.canary()))
	l.wait(30*time.Second, "stage 1", func() bool { return l.rollout(s).StageCompleteAt != nil })
	ok, ev = both(new, old)
	r.check(ok, kind+": stage 1 serves the new config on the canary only", "%s", ev)
	must(l.act(s, "rollback"))
	l.synced(s)
	ok, ev = both(old, old)
	r.check(ok, kind+": rollback in stage 1 restores the old config", "%s", ev)

	d, _ = l.draft(s.id, v2)
	must(l.startRollout(d, l.canary()))
	l.wait(30*time.Second, "stage 1", func() bool { return l.rollout(s).StageCompleteAt != nil })
	must(l.act(s, "advance"))
	l.wait(30*time.Second, "the last stage", func() bool { return l.rollout(s).State == apiv1.RolloutCompleted })
	ok, ev = both(new, new)
	r.check(ok, kind+": advancing serves the new config on both edges", "%s", ev)
	must(l.act(s, "rollback"))
	var dr apiv1.ServiceDrift
	must(l.c.do("GET", "/api/v1/services/"+s.id+"/drift", nil, &dr, 0))
	_, now := both(old, old)
	desired := []uint64{}
	for _, x := range dr.Nodes {
		desired = append(desired, x.DesiredRevision)
	}
	r.info(kind+": drift API right after a rollback", "service revision %d, nodes' desired revisions %v, in_sync %d, drifted %d; meanwhile %s; caught up %s later",
		dr.Revision, desired, dr.InSync, dr.Drifted, now, l.synced(s).Round(100*time.Millisecond))
	ok, ev = both(old, old)
	r.check(ok, kind+": rollback of a completed rollout restores the old config", "state %s; %s", l.rollout(s).State, ev)
}

// poll is wait without the abort: it returns after d at the latest.
func (l *lab) poll(d time.Duration, cond func() bool) time.Duration {
	start := time.Now()
	for !cond() && time.Since(start) < d {
		time.Sleep(200 * time.Millisecond)
	}
	return time.Since(start)
}

// ---- flow 5: origin failure ----

// staleSvc keeps expired copies 4 s for origin errors.
func (l *lab) staleSvc() *service {
	return l.service("sie", []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 60, StaleIfErrorSeconds: 4}, upstream("p", l.p, "", 1))
}

func flowOriginFailure(l *lab) {
	r, e := l.rep, l.a1
	one := []edge{l.a1}
	n := l.seq.Add(1) // endpoint health is per service: fresh services every round
	svc := func(kind string, hc *apiv1.OriginHealthCheck) *service {
		req := l.spec(fmt.Sprintf("%s-%d", kind, n), one, &apiv1.CachePolicy{DefaultTTLSeconds: 60}, upstream("p", l.p, "", 1), upstream("b", l.b, "", 5))
		req.Origin.HealthCheck = hc
		return l.publish(req, one)
	}
	five := reply{status: 503, body: []byte("down")}

	s := svc("failover", nil)
	p := l.path("primary")
	a := l.get(e, s, p)
	r.check(a.is("MISS", "P:"+p) && l.b.count(p) == 0, "healthy: the first endpoint answers", "%s; backup requests %d", a, l.b.count(p))
	p = l.path("5xx")
	l.p.set(p, five)
	a = l.get(e, s, p)
	r.check(a.is("MISS", "B:"+p) && l.p.count(p) == 1, "5xx fails over to the next endpoint", "%s; primary requests %d", a, l.p.count(p))
	p = l.path("timeout")
	l.p.set(p, reply{delay: 5 * time.Second, body: []byte("late")})
	a = l.get(e, s, p)
	r.check(a.is("MISS", "B:"+p) && a.took > 900*time.Millisecond && a.took < 3*time.Second, "timeout (1 s) fails over", "%s after %s", a, a.took.Round(time.Millisecond))
	l.p.stop()
	p = l.path("refused")
	a = l.get(e, s, p)
	r.check(a.is("MISS", "B:"+p), "refused connection fails over", "%s", a)
	must(l.p.start())
	p = l.path("skipped") // three failures in a row: down
	a = l.get(e, s, p)
	r.check(a.is("MISS", "B:"+p) && l.p.count(p) == 0, "down endpoint (3 failures) is skipped", "%s; primary requests %d", a, l.p.count(p))
	back := l.poll(40*time.Second, func() bool { a = l.get(e, s, l.path("recover")); return strings.HasPrefix(string(a.body), "P:") })
	ok := strings.HasPrefix(string(a.body), "P:")
	// Two half-open successes, one per 10 s interval, make it healthy.
	time.Sleep(11 * time.Second)
	l.get(e, s, l.path("recover"))
	prim := 0
	for range 5 {
		if a := l.get(e, s, l.path("recover")); strings.HasPrefix(string(a.body), "P:") {
			prim++
		}
	}
	r.check(ok && prim == 5, "passive recovery returns to the primary", "first primary answer after %s; later %d of 5 requests on the primary", back.Round(time.Second), prim)

	hs := svc("probe", &apiv1.OriginHealthCheck{Path: "healthz", IntervalSeconds: 2, TimeoutSeconds: 1, UnhealthyThreshold: 2, HealthyThreshold: 2})
	l.p.set("/healthz", five)
	time.Sleep(7 * time.Second)
	p = l.path("probe-down")
	a = l.get(e, hs, p)
	r.check(a.is("MISS", "B:"+p) && l.p.count(p) == 0, "active probes take the primary out without client traffic", "%s; primary requests %d, probes seen %d", a, l.p.count(p), l.p.count("/healthz"))
	l.p.set("/healthz", reply{status: 204})
	time.Sleep(7 * time.Second)
	p = l.path("probe-up")
	a = l.get(e, hs, p)
	r.check(a.is("MISS", "P:"+p), "active probes bring the primary back", "%s", a)

	// Every endpoint failing.
	sie := l.staleSvc()
	p = l.path("all-5xx")
	l.p.set(p, five)
	a = l.get(e, sie, p)
	p = l.path("all-timeout")
	l.p.set(p, reply{delay: 5 * time.Second})
	b := l.get(e, sie, p)
	r.check(a.status == 502 && a.h.Get("Retry-After") != "" && b.status == 504, "no copy and no endpoint: 502, on timeout 504", "5xx: %d Retry-After %q; timeout: %d after %s",
		a.status, a.h.Get("Retry-After"), b.status, b.took.Round(time.Millisecond))
	for _, x := range []struct {
		name string
		rp   reply
	}{{"5xx", five}, {"timeout", reply{delay: 5 * time.Second}}, {"origin cut mid-body", reply{body: make([]byte, 100000), cut: 50000}}} {
		p = l.path("sie")
		l.p.set(p, etagged("v1", 2, []byte("v1")))
		l.get(e, sie, p)
		l.p.set(p, x.rp)
		time.Sleep(2500 * time.Millisecond)
		in := l.get(e, sie, p)
		time.Sleep(4 * time.Second)
		out := l.get(e, sie, p)
		l.p.set(p, etagged("v2", 60, []byte("v2")))
		rec := l.get(e, sie, p)
		r.check(in.is("STALE", "v1") && (out.status == 502 || out.status == 504) && rec.is("MISS", "v2"), "stale-if-error, "+x.name+": STALE inside the window, error after it, new content on recovery",
			"at 2.5 s %s; past the window %d; recovered %s", in, out.status, rec)
	}

	// Truncated bodies.
	basic := l.basic()
	full := bytes.Repeat([]byte("0123456789"), 30000)
	for _, chunked := range []bool{false, true} {
		kind := map[bool]string{false: "Content-Length", true: "chunked"}[chunked]
		p = l.path("cut")
		rp := etagged("v1", 60, full)
		rp.cut, rp.chunked = 100000, chunked
		l.p.set(p, rp)
		a = l.get(e, basic, p)
		held := l.cached(e, basic, p)
		rp.cut = 0
		l.p.set(p, rp)
		b = l.get(e, basic, p)
		r.check(!(a.status == 200 && a.err == nil) && !held && b.is("MISS", string(full)), "cacheable body cut by the origin ("+kind+") is neither cached nor passed off as complete",
			"client got %d, %d bytes, err %v; cached %v; next %d bytes %s", a.status, len(a.body), a.err, held, len(b.body), b.cache())
		for _, size := range []int{1000, 100000} {
			p = l.path("cut-nostore")
			l.p.set(p, reply{hdr: map[string]string{"Cache-Control": "no-store"}, body: full, cut: size, chunked: chunked})
			a = l.get(e, basic, p)
			r.check(!(a.status == 200 && a.err == nil), fmt.Sprintf("uncached body cut by the origin after %d bytes (%s): the client can tell", size, kind),
				"client got %d with %d of %d bytes, Content-Length %q, err %v", a.status, len(a.body), len(full), a.h.Get("Content-Length"), a.err)
		}
	}
	cs := svc("cutter", nil)
	l.p.setDefault(func(*http.Request) reply {
		return reply{hdr: map[string]string{"Cache-Control": "max-age=60"}, body: full, cut: 1000}
	})
	okAt, codes := 0, []int{}
	for i := 1; i <= 10; i++ {
		a = l.get(e, cs, l.path("cutter"))
		codes = append(codes, a.status)
		if a.status == 200 && a.err == nil && okAt == 0 {
			okAt = i
		}
	}
	r.check(okAt > 0 && okAt <= 4, "primary cutting every body is marked down after 3 failures and the backup answers", "10 requests, statuses %v (backup healthy the whole time)", codes)
	l.p.reset()

	p = l.path("stall")
	l.p.set(p, reply{hdr: map[string]string{"Cache-Control": "max-age=60"}, body: full, stall: 1000})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	a = l.send(ctx, e, cs, "GET", p)
	cancel()
	r.info("origin stalls mid-body (timeout_seconds 1, healthy backup)", "client gave up after %s with %d, %d bytes, err %v; backup requests %d (a fill waits timeout_seconds, at least 10 s, for the next byte, then asks the next endpoint)",
		a.took.Round(time.Second), a.status, len(a.body), a.err, l.b.count(p))
}

// ---- flow 6: large files ----

func randomBody(n int) []byte {
	b := make([]byte, n)
	src := rand.NewChaCha8([32]byte{byte(n), byte(n >> 8), 7})
	src.Read(b)
	return b
}

func sum(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b))[:12] }

func parts(a answer) (out [][]byte, err error) {
	mt, ps, err := mime.ParseMediaType(a.h.Get("Content-Type"))
	if err != nil || mt != "multipart/byteranges" {
		return nil, fmt.Errorf("Content-Type %q", a.h.Get("Content-Type"))
	}
	mr := multipart.NewReader(bytes.NewReader(a.body), ps["boundary"])
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		b, err := io.ReadAll(p)
		if err != nil {
			return out, err
		}
		out = append(out, b)
	}
}

func flowLarge(l *lab) {
	const limit = 4 << 20
	r, e := l.rep, l.a1
	s := l.service("large", []edge{l.a1}, &apiv1.CachePolicy{DefaultTTLSeconds: 60, MaxObjectBytes: limit}, upstream("p", l.p, "", 30))
	body := randomBody(3 << 20)

	p := l.path("range")
	l.p.set(p, etagged("v1", 600, body))
	a := l.get(e, s, p, "Range", "bytes=1000000-1999999")
	b := l.get(e, s, p, "Range", "bytes=-500")
	c := l.get(e, s, p, "Range", "bytes=3000000-")
	d := l.get(e, s, p, "Range", "bytes=99999999-")
	r.check(a.status == 206 && a.cache() == "MISS" && bytes.Equal(a.body, body[1000000:2000000]) && a.h.Get("Content-Range") == fmt.Sprintf("bytes 1000000-1999999/%d", len(body)) &&
		b.status == 206 && b.cache() == "HIT" && bytes.Equal(b.body, body[len(body)-500:]) && c.status == 206 && bytes.Equal(c.body, body[3000000:]) && d.status == 416 && l.p.count(p) == 1,
		"ranges, cold and warm", "cold %s %s; suffix %s; open end %s; beyond the end %d; origin requests %d", a, a.h.Get("Content-Range"), b, c, d.status, l.p.count(p))
	p = l.path("multi")
	l.p.set(p, etagged("v1", 600, body))
	for _, state := range []string{"MISS", "HIT"} {
		a = l.get(e, s, p, "Range", "bytes=0-99,2000000-2000999")
		ps, err := parts(a)
		r.check(a.status == 206 && a.cache() == state && err == nil && len(ps) == 2 && bytes.Equal(ps[0], body[:100]) && bytes.Equal(ps[1], body[2000000:2001000]),
			"multi-range, "+state, "%d %s, %d parts, err %v", a.status, a.cache(), len(ps), err)
	}
	basic := l.basic()
	p = l.path("if-range")
	l.p.set(p, etagged("v1", 600, body))
	a = l.get(e, basic, p)
	et := a.h.Get("Etag")
	b = l.get(e, basic, p, "Range", "bytes=100-199", "If-Range", et)
	body2 := randomBody(3<<20 + 1)
	l.p.set(p, etagged("v2", 600, body2))
	l.purge(basic, apiv1.CachePurgeRequest{Paths: []string{p}})
	c = l.get(e, basic, p, "Range", "bytes=100-199", "If-Range", et)
	d = l.get(e, basic, p, "Range", "bytes=100-199", "If-Range", et)
	r.check(b.status == 206 && bytes.Equal(b.body, body[100:200]) && c.status == 200 && bytes.Equal(c.body, body2) && d.status == 200 && bytes.Equal(d.body, body2),
		"If-Range: 206 while the ETag matches, the whole new object after it changed", "match %s; changed, cold %s; changed, warm %s", b, c, d)

	p = l.path("resume")
	rp := etagged("v1", 600, body)
	rp.spread = time.Second
	l.p.set(p, rp)
	got := l.abandon(e, s, p, 1<<20, 30*time.Second)
	a = l.get(e, s, p, "Range", fmt.Sprintf("bytes=%d-", len(got)), "If-Range", `"v1"`)
	whole := append(got, a.body...)
	r.check(len(got) == 1<<20 && a.status == 206 && sum(whole) == sum(body) && l.p.count(p) == 1, "disconnect at 1 MiB and resume: the joined file is intact",
		"first part %d bytes, resume %s; sha256 %s want %s; origin requests %d", len(got), a, sum(whole), sum(body), l.p.count(p))
	p = l.path("leave-fill")
	l.p.set(p, rp)
	l.abandon(e, s, p, 1, 300*time.Millisecond) // the origin still sends
	time.Sleep(2 * time.Second)
	a = l.get(e, s, p)
	r.check(a.is("HIT", string(body)) && l.p.count(p) == 1 && l.p.left(p) == 0, "client leaves during the fill: the object is cached whole", "next client %s; origin requests %d, aborted %d", a, l.p.count(p), l.p.left(p))
	p = l.path("ttfb")
	rp.spread = 3 * time.Second
	l.p.set(p, rp)
	a = l.get(e, s, p)
	r.info("first byte of a cold object", "origin streams 3 MiB over 3 s: headers reached the client after %s (documented: the edge downloads the whole object first)", a.first.Round(100*time.Millisecond))

	// Around and over max_object_bytes (4 MiB).
	at, big := randomBody(limit), randomBody(8<<20)
	p, p2 := l.path("at-limit"), l.path("over-limit")
	l.p.set(p, etagged("v1", 600, at))
	l.p.set(p2, etagged("v1", 600, randomBody(limit+1)))
	l.get(e, s, p)
	l.get(e, s, p2)
	r.check(l.cached(e, s, p) && !l.cached(e, s, p2), "max_object_bytes is exact", "%d bytes cached, %d bytes not", limit, limit+1)
	for _, chunked := range []bool{false, true} {
		kind := map[bool]string{false: "Content-Length", true: "chunked"}[chunked]
		p = l.path("over")
		rp := etagged("v1", 600, big)
		rp.chunked = chunked
		l.p.set(p, rp)
		a, b = l.get(e, s, p), l.get(e, s, p)
		r.check(a.is("BYPASS", string(big)) && b.is("BYPASS", string(big)) && l.p.count(p) == 2, "object over max_object_bytes ("+kind+") is streamed whole, not cached",
			"%s, %s, sha256 %s want %s", a, b, sum(b.body), sum(big))
	}
	p = l.path("over-range")
	rp = etagged("v1", 600, big)
	rp.ranges = true
	l.p.set(p, rp)
	h := l.do(e, s, "HEAD", p)
	a = l.get(e, s, p, "Range", "bytes=8000000-8000099")
	r.check(a.status == 206 && bytes.Equal(a.body, big[8000000:8000100]), "range (resume) on an object over max_object_bytes",
		"origin supports ranges, edge HEAD says Accept-Ranges %q; asked for 100 bytes, got %s; Range the origin saw %q", h.h.Get("Accept-Ranges"), a, l.p.last(p).header.Get("Range"))
	p = l.path("over-leave")
	rp = etagged("v1", 600, big)
	rp.spread = 10 * time.Second
	l.p.set(p, rp)
	l.abandon(e, s, p, 1000, 30*time.Second)
	took := l.poll(8*time.Second, func() bool { return l.p.left(p) == 1 })
	r.check(l.p.left(p) == 1, "client leaves an uncached stream: the origin download stops", "origin saw the abort %s later", took.Round(100*time.Millisecond))
}

// ---- flow 11: limits, restart, rollout under traffic ----

func dirBytes(dir string) (n int64) {
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".body") {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

func flowLimits(l *lab) {
	r, e := l.rep, l.small
	s := l.service("small", []edge{e}, &apiv1.CachePolicy{DefaultTTLSeconds: 3600}, upstream("p", l.p, "", 30))
	cache := filepath.Join(l.abs, "small", "edge", "cache")
	mib := randomBody(1 << 20)
	fill := func(kind string, n int) (ps []string) {
		for range n {
			p := l.path(kind)
			l.p.set(p, etagged("v1", 3600, mib))
			if a := l.get(e, s, p); a.cache() != "MISS" {
				must(fmt.Errorf("fill %s: %s", p, a))
			}
			ps = append(ps, p)
			time.Sleep(2 * time.Millisecond)
		}
		return ps
	}
	held := func(ps []string) (out string) {
		for _, p := range ps {
			if l.cached(e, s, p) {
				out += "x"
			} else {
				out += "."
			}
		}
		return out
	}
	l.purge(s, apiv1.CachePurgeRequest{All: true})
	l.wait(10*time.Second, "the purged cache to empty", func() bool { return dirBytes(cache) == 0 })
	ps := fill("lru", 16) // exactly 16 MiB
	for _, p := range ps[:2] {
		l.get(e, s, p) // the oldest two become the most recent
	}
	before := dirBytes(cache)
	ps = append(ps, fill("lru", 1)...)
	after := dirBytes(cache)
	got := held(ps)
	r.check(before == smallCache && after <= smallCache/10*9 && got == "xx...xxxxxxxxxxxx", "over edge.cache_max_bytes the least recently used go first, down to 90%",
		"%d bytes, one more object -> %d of max %d; kept (x) in fill order %s (first two were read again)", before, after, smallCache, got)
	var over int64
	for range 40 {
		fill("churn", 1)
		over = max(over, dirBytes(cache))
	}
	r.check(over <= smallCache, "cache stays within its limit under churn", "40 more objects, most bytes on disk %d of %d", over, smallCache)
	p := l.path("half")
	l.p.set(p, etagged("v1", 3600, randomBody(smallCache/2+1)))
	a, b := l.get(e, s, p), l.get(e, s, p)
	r.check(a.status == 200 && len(b.body) == smallCache/2+1 && b.cache() == "BYPASS", "object over half the cache is served, not cached", "%s, %s", a, b)

	// Restart.
	serving := func(p string) func() bool {
		return func() bool { a := l.get(e, s, p); return a.err == nil && a.status == 200 }
	}
	for _, x := range []struct {
		name string
		sig  syscall.Signal
	}{{"clean restart", syscall.SIGTERM}, {"kill -9", syscall.SIGKILL}} {
		l.purge(s, apiv1.CachePurgeRequest{All: true})
		ps = fill("warm", 6)
		slow := l.path("partial")
		rp := etagged("v1", 3600, mib)
		rp.spread = 4 * time.Second
		l.p.set(slow, rp)
		go l.abandon(e, s, slow, 1, 20*time.Second)
		l.wait(5*time.Second, "a fill in progress", func() bool { return l.p.count(slow) == 1 })
		time.Sleep(time.Second)
		l.stopSmall(x.sig)
		l.startSmall()
		up := l.wait(30*time.Second, "the edge to serve again", serving(ps[0]))
		hits, intact := 0, 0
		for _, p := range ps {
			a := l.get(e, s, p)
			if a.cache() == "HIT" {
				hits++
			}
			if bytes.Equal(a.body, mib) && l.p.count(p) == 1 {
				intact++
			}
		}
		a := l.get(e, s, slow)
		r.check(hits == 6 && intact == 6 && a.status == 200 && bytes.Equal(a.body, mib), x.name+" keeps the warm cache and no partial file",
			"serving after %s; %d of 6 HIT, %d intact without an origin request; object being filled at the stop: %s", up.Round(100*time.Millisecond), hits, intact, a)
	}
	p = l.path("purged-while-down")
	v := l.versioned(3600, nil, p)
	l.get(e, s, p)
	v.set("v2")
	l.stopSmall(syscall.SIGTERM)
	must(l.c.do("POST", "/api/v1/services/"+s.id+"/purges", apiv1.CachePurgeRequest{Schema: apiv1.SchemaCachePurgeRequest, Paths: []string{p}}, nil, 0))
	l.startSmall()
	old, start := 0, time.Now()
	var last answer
	l.wait(30*time.Second, "the purge to reach the restarted edge", func() bool {
		last = l.get(e, s, p)
		if string(last.body) == "v1" {
			old++
		}
		return string(last.body) == "v2"
	})
	r.check(true, "purge sent while the edge was down applies after its restart", "new content after %s (%d answers from the old copy before the controller was reached)", time.Since(start).Round(100*time.Millisecond), old)

	l.purge(s, apiv1.CachePurgeRequest{All: true})
	ps = fill("order", 16)
	for _, p := range ps[:4] {
		l.get(e, s, p)
	}
	l.stopSmall(syscall.SIGTERM)
	l.startSmall()
	l.wait(30*time.Second, "the edge to serve again", serving(l.path("up")))
	fill("order", 1)
	r.info("eviction order across a restart", "first four of 16 objects read last, restart, one more object: kept (x) %s (use times are not persisted)", held(ps))

	flowRolloutTraffic(l)
}

func flowRolloutTraffic(l *lab) {
	r := l.rep
	both := []edge{l.a1, l.a2}
	l.p.setDefault(func(q *http.Request) reply {
		return reply{hdr: map[string]string{"Cache-Control": "max-age=1"}, body: []byte("origin path " + q.URL.Path)}
	})
	name := strings.TrimPrefix(l.path("traffic"), "/")
	v1 := l.spec(name, both, &apiv1.CachePolicy{DefaultTTLSeconds: 1}, upstream("p", l.p, "/one", 5))
	v2 := l.spec(name, both, &apiv1.CachePolicy{DefaultTTLSeconds: 2}, upstream("p", l.p, "/two", 5))
	s := l.publish(v1, both)
	var (
		wg              sync.WaitGroup
		mu              sync.Mutex
		total, one, two int
		failed          []string
		stop            = make(chan struct{})
	)
	for _, e := range both {
		for range 8 {
			wg.Go(func() {
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					path := fmt.Sprintf("/obj-%d", i%25)
					a := l.get(e, s, path)
					mu.Lock()
					total++
					switch {
					case a.err == nil && a.status == 200 && string(a.body) == "origin path /one"+path:
						one++
					case a.err == nil && a.status == 200 && string(a.body) == "origin path /two"+path:
						two++
					default:
						failed = append(failed, e.name+" "+a.String())
					}
					mu.Unlock()
					time.Sleep(2 * time.Millisecond)
				}
			})
		}
	}
	err := guard(func() {
		time.Sleep(2 * time.Second)
		for range 3 {
			d, _ := l.draft(s.id, v2)
			must(l.startRollout(d, l.canary()))
			l.wait(30*time.Second, "stage 1", func() bool { return l.rollout(s).StageCompleteAt != nil })
			time.Sleep(time.Second)
			must(l.act(s, "advance"))
			l.wait(30*time.Second, "completion", func() bool { return l.rollout(s).State == apiv1.RolloutCompleted })
			time.Sleep(time.Second)
			must(l.act(s, "rollback"))
			l.synced(s)
			time.Sleep(time.Second)
		}
	})
	close(stop)
	wg.Wait()
	must(err)
	first := ""
	if len(failed) > 0 {
		first = "; first: " + failed[0]
	}
	r.check(len(failed) == 0 && one > 0 && two > 0, "3 staged rollouts and rollbacks under traffic: no failed request",
		"%d requests on both edges, %d old config, %d new config, %d failed%s", total, one, two, len(failed), first)
}

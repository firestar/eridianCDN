//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
)

// ---- zone client ----

// hop is one zone request followed to its edge.
type hop struct {
	lookup, edge response
	node         *node // edge the lookup chose (nil: none)
	at           time.Time
	decided      time.Time // when the lookup answered
}

func (h hop) ok() bool { return h.lookup.status == 307 && h.edge.err == nil && h.edge.status == 200 }

func (h hop) String() string {
	if h.node == nil {
		return "lookup " + h.lookup.String()
	}
	return h.node.name + " " + h.edge.String()
}

func (c *cluster) nodeForHost(host string) *node {
	label, _, _ := strings.Cut(host, ".")
	return c.byName[label]
}

// fetch asks one lookup for a zone URL and follows the redirect the way a
// client would, without DNS.
func (c *cluster) fetch(lookup *node, host, path string) hop {
	return c.fetchAfter(lookup, host, path, 0)
}

// fetchAfter waits rtt between the redirect and the edge request.
func (c *cluster) fetchAfter(lookup *node, host, path string, rtt time.Duration) hop {
	h := hop{at: time.Now()}
	h.lookup = do(request{addr: lookup.http, host: host, path: path})
	h.decided = time.Now()
	if h.lookup.status != 307 {
		return h
	}
	u, err := url.Parse(h.lookup.h.Get("Location"))
	if err != nil {
		h.edge.err = err
		return h
	}
	if h.node = c.nodeForHost(u.Host); h.node == nil {
		h.edge.err = fmt.Errorf("unknown edge host %s", u.Host)
		return h
	}
	q := request{addr: h.node.http, host: u.Host, path: u.RequestURI(), timeout: 5 * time.Second}
	if u.Scheme == "https" {
		q.addr, q.proto = h.node.https, "h1"
	}
	time.Sleep(rtt)
	h.edge = do(q)
	return h
}

// spread returns which edges a zone uses over n requests to each lookup.
func (c *cluster) spread(host, path string, n int) (map[string]int, []hop) {
	seen, bad := map[string]int{}, []hop{}
	for _, l := range c.lookups() {
		for range n {
			h := c.fetch(l, host, path)
			if !h.ok() {
				bad = append(bad, h)
			}
			if h.node != nil {
				seen[h.node.name]++
			}
		}
	}
	return seen, bad
}

func names(m map[string]int) string {
	var out []string
	for k, v := range m {
		out = append(out, fmt.Sprintf("%s=%d", k, v))
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func only(m map[string]int, want ...string) bool {
	if len(m) != len(want) {
		return false
	}
	for _, w := range want {
		if m[w] == 0 {
			return false
		}
	}
	return true
}

// untilOnly waits until the zone uses exactly these edges without errors
// and returns how long that took.
func (c *cluster) untilOnly(d time.Duration, host, path string, want ...string) (time.Duration, string, bool) {
	t0, last := time.Now(), ""
	ok := waitFor(d, func() bool {
		m, bad := c.spread(host, path, 4)
		last = names(m)
		if len(bad) > 0 {
			last += " bad: " + bad[0].String()
		}
		return len(bad) == 0 && only(m, want...)
	})
	return time.Since(t0).Round(100 * time.Millisecond), last, ok
}

const (
	webHost    = "sfo.cdn.flow.test"
	mediaHost  = "sfo.media.flow.test"
	shortHost  = "sfo.short.flow.test"
	globalHost = "global.cdn.flow.test"
)

// ready waits until every service is served everywhere.
func (c *cluster) ready() {
	for _, z := range []struct{ host, path string }{{webHost, "/big.bin"}, {webHost, "/index.html"}, {mediaHost, "/x.txt"}, {shortHost, "/x.txt"}} {
		if _, last, ok := c.untilOnly(120*time.Second, z.host, z.path, "sfo-edge-01", "sfo-edge-02"); !ok {
			must(fmt.Errorf("zone %s never ready: %s", z.host, last))
		}
	}
	for _, e := range c.edges() {
		for _, h := range []string{"www.flow.test", "secure.flow.test"} {
			var r response
			if !waitFor(60*time.Second, func() bool {
				r = do(request{addr: e.https, host: h, path: "/big.bin", proto: "h2"})
				return r.status == 200
			}) {
				must(fmt.Errorf("%s not served over https on %s: %s", h, e.name, r))
			}
		}
	}
}

// load repeats f in workers until stopped and collects failures.
type load struct {
	n      atomic.Int64
	mu     sync.Mutex
	errs   []string
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func startLoad(workers int, f func(worker int) string) *load {
	ctx, cancel := context.WithCancel(context.Background())
	l := &load{cancel: cancel}
	for w := range workers {
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			for ctx.Err() == nil {
				msg := f(w)
				l.n.Add(1)
				if msg != "" {
					l.mu.Lock()
					l.errs = append(l.errs, msg)
					l.mu.Unlock()
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	return l
}

func (l *load) stop() (int64, []string) {
	l.cancel()
	l.wg.Wait()
	return l.n.Load(), l.errs
}

func first(errs []string) string {
	if len(errs) == 0 {
		return ""
	}
	return "; first: " + errs[0]
}

// httpsLoad drives host on every edge: new HTTP/1.1 connections, one kept
// HTTP/2 connection, one kept and new HTTP/3 connections.
func (c *cluster) httpsLoad(host, path string) *load {
	type job struct {
		e     *node
		proto string
		keep  http.RoundTripper
	}
	var jobs []job
	for _, e := range c.edges() {
		jobs = append(jobs, job{e, "h1", nil}, job{e, "h2", transport("h2", host, e.https)}, job{e, "h3", nil}, job{e, "h3", transport("h3", host, e.quic)})
	}
	return startLoad(len(jobs), func(w int) string {
		j := jobs[w]
		r := do(request{addr: j.e.https, host: host, path: path, proto: j.proto, tr: j.keep})
		if r.err != nil || r.status != 200 {
			return fmt.Sprintf("%s %s kept=%t: %s", j.e.name, j.proto, j.keep != nil, r)
		}
		return ""
	})
}

// waitFingerprint waits until every edge presents fp for host.
func (c *cluster) waitFingerprint(host, fp string) (time.Duration, bool) {
	t0 := time.Now()
	ok := waitFor(30*time.Second, func() bool {
		for _, e := range c.edges() {
			for _, p := range []string{"h1", "h3"} {
				if r := do(request{addr: e.https, host: host, path: "/index.html", proto: p}); r.fp != fp {
					return false
				}
			}
		}
		return true
	})
	return time.Since(t0).Round(100 * time.Millisecond), ok
}

// ---- 7 HTTPS ----

func (c *cluster) flowHTTPS() {
	e1 := c.byName["sfo-edge-01"]
	const path = "/a%20b/c%2Fd.txt?x=1&y=%2Fz&empty="
	bad := []string{}
	loc := ""
	for _, e := range c.edges() {
		for _, m := range []string{"GET", "HEAD"} {
			r := do(request{addr: e.http, host: "secure.flow.test", path: path, method: m})
			loc = r.h.Get("Location")
			want := "https://secure.flow.test:" + e.https[strings.LastIndex(e.https, ":")+1:] + path
			if r.status != 308 || loc != want {
				bad = append(bad, fmt.Sprintf("%s %s: %s Location %q want %q", e.name, m, r, loc, want))
			}
		}
	}
	check("7.1", "HTTP to HTTPS redirect keeps path and query on every edge", len(bad) == 0, "308 to %s%s", loc, first(bad))
	r := do(request{addr: e1.https, host: "secure.flow.test", path: "/a%20b/c.txt?x=1&y=2", proto: "h2"})
	check("7.2", "redirect target serves the same path and query", r.status == 200 && r.body == "origin /secure/a%20b/c.txt?x=1&y=2\n", "%s", r)
	enc := do(request{addr: e1.http, host: "media.flow.test", path: "/enc%2Fslash.txt"})
	dec := do(request{addr: e1.http, host: "media.flow.test", path: "/enc/slash.txt"})
	check("7.2a", "an encoded slash (%2F) reaches the origin unchanged and has its own cache entry", enc.body == "origin /media/enc%2Fslash.txt\n" && dec.h.Get("X-Cache") == "MISS",
		"asked /enc%%2Fslash.txt, got %s; then /enc/slash.txt X-Cache %s", enc, dec.h.Get("X-Cache"))

	bad = nil
	for _, e := range c.edges() {
		a := do(request{addr: e.https, host: "www.flow.test", path: "/index.html", proto: "h2"})
		b := do(request{addr: e.https, host: "www.flow.test", path: "/index.html", proto: "h1"})
		if a.proto != "HTTP/2.0" || a.status != 200 || b.proto != "HTTP/1.1" || b.status != 200 {
			bad = append(bad, fmt.Sprintf("%s h2 %s h1 %s", e.name, a, b))
		}
	}
	check("7.3", "HTTP/2 negotiated, HTTP/1.1 still accepted", len(bad) == 0, "4 edges%s", first(bad))

	bad = nil
	alt := ""
	for _, e := range c.edges() {
		a := do(request{addr: e.https, host: "www.flow.test", path: "/big.bin", proto: "h2"})
		alt = a.h.Get("Alt-Svc")
		_, rest, _ := strings.Cut(alt, `h3=":`)
		port, _, _ := strings.Cut(rest, `"`)
		b := do(request{addr: "127.0.0.1:" + port, host: "www.flow.test", path: "/big.bin", proto: "h3"})
		if b.proto != "HTTP/3.0" || b.status != 200 || len(b.body) != bigSize || b.body != a.body {
			bad = append(bad, fmt.Sprintf("%s Alt-Svc %q h3 %d %s len %d err %v", e.name, alt, b.status, b.proto, len(b.body), b.err))
		}
	}
	check("7.4", "HTTP/3 on the advertised Alt-Svc port, 48 MiB body identical to HTTP/2", len(bad) == 0, "Alt-Svc %s%s", alt, first(bad))

	bad = nil
	for _, p := range []string{"h1", "h2", "h3"} {
		if r := do(request{addr: e1.https, host: "secure.flow.test", sni: "www.flow.test", path: "/index.html", proto: p}); r.status != 421 {
			bad = append(bad, p+" "+r.String())
		}
	}
	lk := c.lookups()[0]
	if r := do(request{addr: lk.https, host: "sfo.media.flow.test", sni: webHost, path: "/index.html", proto: "h1"}); r.status != 421 {
		bad = append(bad, "lookup "+r.String())
	}
	check("7.5", "Host differs from SNI: 421 on h1, h2, h3 and lookup", len(bad) == 0, "421 everywhere%s", first(bad))

	bad = nil
	for _, p := range []string{"h1", "h2", "h3"} {
		if r := do(request{addr: e1.https, host: "nobody.flow.test", path: "/", proto: p}); r.err == nil {
			bad = append(bad, p+" "+r.String())
		}
	}
	tlsErr := do(request{addr: e1.https, host: "nobody.flow.test", path: "/", proto: "h1"})
	plain := do(request{addr: e1.http, host: "nobody.flow.test", path: "/"})
	zone := do(request{addr: lk.http, host: "nobody.flow.test", path: "/"})
	check("7.6", "unknown host: no certificate over TLS, 404 over HTTP and at the lookup", len(bad) == 0 && plain.status == 404 && zone.status == 404,
		"tls %v; http %s; lookup %s%s", tlsErr.err, plain, zone, first(bad))

	// Certificate not covering a domain.
	spec := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "uncovered", Domains: []string{"other.flow.test"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTPS}, Origin: c.proxyOrigin("/o"), Targets: c.allSites(), TLS: &apiv1.ServiceTLS{CertificateID: c.webCert.ID}}
	code, body := c.owner.call("POST", "/api/v1/services", 0, spec, nil)
	check("7.7", "publishing a domain the certificate does not cover is refused", code >= 400 && code < 500 && strings.Contains(body, "other.flow.test"), "%d %s", code, strings.TrimSpace(body))
	chain, key := c.ca.Pair(tb{}, time.Now().Add(-time.Hour), 24*time.Hour, "*.cdn.flow.test")
	c.owner.must("GET", "/api/v1/certificates/"+c.webCert.ID, nil, &c.webCert)
	code, body = c.owner.call("PUT", "/api/v1/certificates/"+c.webCert.ID, c.webCert.Revision, apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest,
		Name: "web", Source: apiv1.CertificateImported, CertificatePEM: chain, PrivateKeyPEM: key}, nil)
	still := do(request{addr: e1.https, host: "www.flow.test", path: "/index.html", proto: "h1"})
	check("7.8", "replacing a certificate with one that drops a served domain is refused", code >= 400 && code < 500 && still.status == 200,
		"%d %s; www still %s", code, strings.TrimSpace(body), still)

	// Replace the imported certificate while requests run.
	l := c.httpsLoad("www.flow.test", "/index.html")
	time.Sleep(time.Second)
	chain, key = c.ca.Pair(tb{}, time.Now().Add(-time.Minute), 90*24*time.Hour, webNames...)
	oldFP := c.webCert.Current.Fingerprint
	c.owner.mustRev("PUT", "/api/v1/certificates/"+c.webCert.ID, c.webCert.Revision, apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest,
		Name: "web", Source: apiv1.CertificateImported, CertificatePEM: chain, PrivateKeyPEM: key}, &c.webCert)
	c.changed()
	took, ok := c.waitFingerprint("www.flow.test", c.webCert.Current.Fingerprint)
	time.Sleep(time.Second)
	n, errs := l.stop()
	check("7.9", "imported certificate replaced under load: no failed request", ok && len(errs) == 0 && n > 100 && oldFP != c.webCert.Current.Fingerprint,
		"%d requests, %d failed, new certificate on 4 edges after %s%s", n, len(errs), took, first(errs))

	// Renew the managed certificate while requests run.
	l = c.httpsLoad("secure.flow.test", "/index.html")
	time.Sleep(time.Second)
	c.owner.must("GET", "/api/v1/certificates/"+c.secureCert.ID, nil, &c.secureCert)
	oldFP = c.secureCert.Current.Fingerprint
	c.owner.mustRev("POST", "/api/v1/certificates/"+c.secureCert.ID+"/renew", c.secureCert.Revision, nil, nil)
	issued := waitFor(90*time.Second, func() bool {
		c.owner.must("GET", "/api/v1/certificates/"+c.secureCert.ID, nil, &c.secureCert)
		return c.secureCert.Current.Fingerprint != oldFP
	})
	c.changed()
	took, ok = c.waitFingerprint("secure.flow.test", c.secureCert.Current.Fingerprint)
	time.Sleep(time.Second)
	n, errs = l.stop()
	check("7.10", "ACME HTTP-01 renewal under load (redirect_http on): no failed request", issued && ok && len(errs) == 0 && n > 100,
		"issued %t version %d, %d requests, %d failed, on 4 edges after %s%s", issued, c.secureCert.Current.Version, n, len(errs), took, first(errs))

	// Controller crash and restart.
	l = c.httpsLoad("www.flow.test", "/index.html")
	c.ctl.kill()
	time.Sleep(3 * time.Second)
	e2 := c.byName["lax-edge-01"]
	l2 := l // the load includes lax-edge-01; restart it only after the load stops
	n, errs = l2.stop()
	check("7.11", "controller killed: HTTPS keeps working on every edge", len(errs) == 0 && n > 100, "%d requests over h1, h2, h3 on 4 edges, %d failed%s", n, len(errs), first(errs))
	e2.kill()
	c.start(&e2.proc)
	bad = nil
	for _, h := range []string{"www.flow.test", "secure.flow.test"} {
		for _, p := range []string{"h1", "h2", "h3"} {
			var r response
			if !waitFor(20*time.Second, func() bool {
				r = do(request{addr: e2.https, host: h, path: "/index.html", proto: p})
				return r.status == 200
			}) {
				bad = append(bad, h+" "+p+" "+r.String())
			}
		}
	}
	check("7.12", "edge restarted while the controller is down serves HTTPS from its saved snapshot", len(bad) == 0, "imported and managed certificate, h1 h2 h3%s", first(bad))
	l = c.httpsLoad("www.flow.test", "/index.html")
	c.start(&c.ctl)
	c.waitController()
	time.Sleep(12 * time.Second) // reconnect backoff is at most 10 s
	n, errs = l.stop()
	check("7.13", "controller restart: HTTPS keeps working on every edge while nodes reconnect", len(errs) == 0 && n > 100, "%d requests, %d failed%s", n, len(errs), first(errs))
}

// ---- 8 routing ----

func (c *cluster) routeTest(z apiv1.ZoneRoute, r apiv1.RouteTestRequest) (apiv1.RouteTest, string) {
	r.Schema = apiv1.SchemaRouteTestRequest
	var out apiv1.RouteTest
	code, body := c.owner.call("POST", "/api/v1/zones/"+z.ID+"/test", 0, r, &out)
	if code != 200 {
		return out, fmt.Sprintf("%d %s", code, body)
	}
	return out, ""
}

// watch runs zone clients while act happens and reports the failed
// requests and how long after act the lookups last chose n.
// rtt is the clients' delay between the redirect and the edge request.
func (c *cluster) watch(n *node, host, path string, d, rtt time.Duration, act func()) (total int, failed []string, lastChosen time.Duration, chosenAfter int) {
	var mu sync.Mutex
	var hops []hop
	ls := c.lookups()
	l := startLoad(8, func(w int) string {
		h := c.fetchAfter(ls[w%len(ls)], host, path, rtt)
		mu.Lock()
		hops = append(hops, h)
		mu.Unlock()
		return ""
	})
	time.Sleep(time.Second)
	t0 := time.Now()
	act()
	time.Sleep(d)
	l.stop()
	for _, h := range hops {
		if !h.ok() {
			failed = append(failed, fmt.Sprintf("+%s %s", h.at.Sub(t0).Round(time.Millisecond), h))
		}
		if h.node == n && h.decided.After(t0) {
			chosenAfter++
			lastChosen = max(lastChosen, h.decided.Sub(t0))
		}
	}
	return len(hops), failed, lastChosen.Round(time.Millisecond), chosenAfter
}

func (c *cluster) flowRouting() {
	s1, s2, lax, fra := c.byName["sfo-edge-01"], c.byName["sfo-edge-02"], c.byName["lax-edge-01"], c.byName["fra-edge-01"]
	if _, last, ok := c.untilOnly(60*time.Second, webHost, "/index.html", s1.name, s2.name); !ok {
		must(fmt.Errorf("zone not healthy before flow 8: %s", last))
	}

	// Nearest site.
	var rt apiv1.RouteTest
	msg := ""
	got := func(want *node, r apiv1.RouteTestRequest) string {
		r.Path = "/index.html"
		waitFor(60*time.Second, func() bool {
			rt, msg = c.routeTest(c.globalZone, r)
			return msg == "" && rt.Trace != nil && rt.Trace.SelectedNodeID == want.id
		})
		if msg != "" || rt.Trace == nil || rt.Trace.SelectedNodeID != want.id || rt.Lookup.Status != 307 {
			return fmt.Sprintf("want %s: %s %+v", want.name, msg, rt.Trace)
		}
		return ""
	}
	var bad []string
	for _, x := range []struct {
		n *node
		r apiv1.RouteTestRequest
	}{{fra, apiv1.RouteTestRequest{ClientIP: "203.0.113.9"}}, {lax, apiv1.RouteTestRequest{ClientIP: "192.0.2.9"}},
		{fra, apiv1.RouteTestRequest{ClientLocation: &apiv1.ClientLocation{Latitude: 48.85, Longitude: 2.35}}}} {
		if m := got(x.n, x.r); m != "" {
			bad = append(bad, m)
		}
	}
	check("8.1", "global zone: a client IP is located and gets the nearest site", len(bad) == 0, "Frankfurt IP -> FRA, Los Angeles IP -> LAX, Paris coordinates -> FRA%s", first(bad))
	h := c.fetch(c.lookups()[0], globalHost, "/index.html")
	check("8.2", "global zone: a client without a location gets the lookup's own site", h.ok() && h.node.site == "SFO" && h.lookup.h.Get(apiv1.SiteHeader) == "SFO",
		"%s, %s: %s", h, apiv1.SiteHeader, h.lookup.h.Get(apiv1.SiteHeader))

	r := do(request{addr: c.lookups()[0].http, host: webHost, path: "/a%20b/file%20one.txt?x=1&y=%2Fz"})
	loc := r.h.Get("Location")
	h = c.fetch(c.lookups()[0], webHost, "/a%20b/file%20one.txt?x=1&y=%2Fz")
	m := do(request{addr: c.lookups()[1].http, host: mediaHost, path: "/p%2Fq/r%20s?a=%26&b="})
	check("8.3", "zone redirect keeps the escaped path and query", strings.HasSuffix(loc, ".cdn.flow.test/a%20b/file%20one.txt?x=1&y=%2Fz") && h.ok() && h.edge.body == "spaces\n" &&
		m.status == 307 && strings.HasSuffix(m.h.Get("Location"), ".media.flow.test/p%2Fq/r%20s?a=%26&b="), "307 %s; proxy zone %d %s", loc, m.status, m.h.Get("Location"))

	// Drain, hold, maintenance: clients follow redirects throughout. After a
	// drain or maintenance the edge serves new requests for another 10 s
	// (control.DefaultDrainGrace), so these run past its end. Hold is
	// documented as an immediate stop: clients that already have a redirect
	// to the edge are refused, and 8.5a checks that nothing else fails.
	var stopped time.Duration // hold sent -> the edge refuses
	for i, x := range []struct {
		name     string
		off, on  func()
		inFlight bool
		watch    time.Duration
	}{
		{"drain", func() { c.delivery(s1, apiv1.DeliveryDraining) }, func() { c.delivery(s1, apiv1.DeliveryActive) }, true, 12 * time.Second},
		{"hold", func() {
			t0 := time.Now()
			c.delivery(s1, apiv1.DeliveryHeld)
			waitFor(10*time.Second, func() bool {
				return do(request{addr: s1.http, host: "www.flow.test", path: "/index.html"}).status == 503
			})
			stopped = time.Since(t0).Round(time.Millisecond)
		}, func() { c.delivery(s1, apiv1.DeliveryActive) }, false, 8 * time.Second},
		{"maintenance", func() { c.maintenance(s1, true) }, func() { c.maintenance(s1, false) }, false, 12 * time.Second},
	} {
		id := fmt.Sprintf("8.%d", 4+i)
		var slow chan string
		if x.inFlight {
			slow = make(chan string, 1)
			started := make(chan struct{})
			go func() { slow <- slowDownload(s1, "sfo-edge-01.cdn.flow.test", started) }()
			<-started
		}
		total, failed, last, after := c.watch(s1, webHost, "/index.html", x.watch, 100*time.Millisecond, x.off)
		m, bad := c.spread(webHost, "/index.html", 6)
		direct := do(request{addr: s1.http, host: "www.flow.test", path: "/index.html"})
		check(id, x.name+": lookups stop choosing the edge, the rest of the site serves", only(m, s2.name) && len(bad) == 0 && last < 5*time.Second,
			"last redirect to it +%s, then %s", last, names(m))
		if x.name == "hold" {
			other := slices.DeleteFunc(slices.Clone(failed), func(f string) bool {
				return strings.Contains(f, s1.name+" 503") && strings.Contains(f, "delivery is held")
			})
			check(id+"a", "hold: the edge stops at once; only clients already redirected to it are refused", stopped < 2*time.Second && len(other) == 0,
				"refuses %s after the change; clients 100 ms from the edge: %d requests, %d redirects to it after the change, %d refused by it, %d other failures%s", stopped, total, after, len(failed)-len(other), len(other), first(other))
		} else {
			check(id+"a", x.name+": no client request fails while it takes effect", len(failed) == 0, "clients 100 ms from the edge: %d requests, %d redirects to it after the change, %d failed%s", total, after, len(failed), first(failed))
		}
		check(id+"b", x.name+": the edge itself refuses new requests with 503 and Retry-After", direct.status == 503 && direct.h.Get("Retry-After") != "", "%s Retry-After %q", direct, direct.h.Get("Retry-After"))
		if x.inFlight {
			res := <-slow
			check(id+"c", "drain: a download in progress completes", res == "", "48 MiB slow download%s", first(nonEmpty(res)))
		}
		if x.name == "drain" {
			s1.kill()
			c.start(&s1.proc)
			codes := map[int]int{}
			for t0 := time.Now(); time.Since(t0) < 4*time.Second; time.Sleep(20 * time.Millisecond) {
				if r := do(request{addr: s1.http, host: "www.flow.test", path: "/index.html"}); r.err == nil {
					codes[r.status]++
				}
			}
			check(id+"e", "drained edge restarted: refuses from its first answer", len(codes) == 1 && codes[503] > 0, "answers by status %v", codes)
		}
		x.on()
		took, state, ok := c.untilOnly(60*time.Second, webHost, "/index.html", s1.name, s2.name)
		check(id+"d", x.name+" ended: the edge is used again", ok, "after %s: %s", took, state)
	}

	// One edge killed.
	for i, x := range []struct {
		name string
		off  func()
		on   func()
		max  time.Duration
	}{
		{"edge process killed", func() { s1.kill() }, func() { c.start(&s1.proc) }, 6 * time.Second},
		{"edge frozen (accepts connections, never answers)", func() { s1.cmd.Process.Signal(syscall.SIGSTOP) }, func() { s1.cmd.Process.Signal(syscall.SIGCONT) }, 15 * time.Second},
	} {
		id := fmt.Sprintf("8.%d", 7+i)
		total, failed, last, after := c.watch(s1, webHost, "/index.html", 20*time.Second, 0, x.off)
		m, bad := c.spread(webHost, "/index.html", 6)
		check(id, x.name+": clients stop being sent to it", last <= x.max && only(m, s2.name) && len(bad) == 0,
			"last redirect to it +%s (limit %s), %d redirects to it, %d of %d requests failed, then %s", last, x.max, after, len(failed), total, names(m))
		if i == 0 {
			pm, pbad := c.spread(mediaHost, "/k.txt", 6)
			check(id+"a", x.name+": proxy zone also uses the other edge", only(pm, s2.name) && len(pbad) == 0, "%s", names(pm))
		}
		x.on()
		took, state, ok := c.untilOnly(60*time.Second, webHost, "/index.html", s1.name, s2.name)
		check(id+"b", x.name+", then back: used again", ok, "after %s: %s", took, state)
	}

	// Whole site down: fallback. Then the fallback too.
	s1.kill()
	s2.kill()
	took, state, ok := c.untilOnly(40*time.Second, webHost, "/index.html", lax.name)
	check("8.9", "whole site down: the zone uses its fallback site only", ok, "after %s: %s", took, state)
	took, state, ok = c.untilOnly(40*time.Second, mediaHost, "/f.txt", lax.name)
	check("8.10", "whole site down: proxy zone uses its fallback site only", ok, "after %s: %s", took, state)
	gm := map[string]int{}
	gh := c.fetch(c.lookups()[0], globalHost, "/index.html")
	if gh.node != nil {
		gm[gh.node.name]++
	}
	check("8.11", "whole site down: global zone moves to the next nearest site", gh.ok() && only(gm, lax.name), "%s", gh)
	lax.kill()
	t0 := time.Now()
	allRefused := waitFor(40*time.Second, func() bool {
		for _, l := range c.lookups() {
			for _, z := range []string{webHost, mediaHost} {
				if r := do(request{addr: l.http, host: z, path: "/index.html"}); r.status != 503 || r.h.Get("Retry-After") == "" {
					return false
				}
			}
		}
		return true
	})
	r = do(request{addr: c.lookups()[0].http, host: webHost, path: "/index.html"})
	r2 := do(request{addr: c.lookups()[1].http, host: mediaHost, path: "/index.html"})
	check("8.12", "no healthy edge: 503 with Retry-After, never a third site", allRefused, "after %s: %s Retry-After %q; proxy %s; fra-edge-01 is up", time.Since(t0).Round(100*time.Millisecond), r, r.h.Get("Retry-After"), r2)
	gh = c.fetch(c.lookups()[0], globalHost, "/index.html")
	check("8.13", "no healthy edge in SFO or LAX: global zone still reaches FRA", gh.ok() && gh.node == fra, "%s", gh)
	c.start(&lax.proc)
	c.start(&s1.proc)
	c.start(&s2.proc)
	took, state, ok = c.untilOnly(60*time.Second, webHost, "/index.html", s1.name, s2.name)
	check("8.14", "site returns: clients go back to it from the fallback", ok, "after %s: %s", took, state)

	// One lookup killed: the other answers.
	l1, l2 := c.lookups()[0], c.lookups()[1]
	l1.kill()
	h = c.fetch(l2, webHost, "/index.html")
	check("8.15", "one lookup killed: the other keeps answering", h.ok(), "%s", h)
	c.start(&l1.proc)
	back := waitFor(30*time.Second, func() bool { h = c.fetch(l1, webHost, "/index.html"); return h.ok() })
	check("8.16", "restarted lookup answers again", back, "%s", h)
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// slowDownload reads the 48 MiB file over about 15 s, so a drain's grace
// ends while it runs.
func slowDownload(n *node, host string, started chan struct{}) string {
	tr := &http.Transport{ReadBufferSize: 4 << 10}
	defer tr.CloseIdleConnections()
	req, _ := http.NewRequest("GET", "http://"+n.http+"/big.bin", nil)
	req.Host = host
	res, err := tr.RoundTrip(req)
	if err != nil {
		close(started)
		return err.Error()
	}
	defer res.Body.Close()
	buf, total := make([]byte, 256<<10), 0
	for i := 0; ; i++ {
		k, err := io.ReadFull(res.Body, buf)
		total += k
		if i == 0 {
			close(started)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			if total == bigSize && res.StatusCode == 200 {
				return ""
			}
			return fmt.Sprintf("status %d, %d of %d bytes: %v", res.StatusCode, total, bigSize, err)
		}
		if err != nil {
			return fmt.Sprintf("%d of %d bytes: %v", total, bigSize, err)
		}
		time.Sleep(75 * time.Millisecond)
	}
}

// ---- 9 controller down ----

func (c *cluster) flowOutage() {
	s1, s2, lax := c.byName["sfo-edge-01"], c.byName["sfo-edge-02"], c.byName["lax-edge-01"]
	const ttl = apiv1.MinPolicyTTL * time.Second
	get := func(e *node, host string) response { return do(request{addr: e.http, host: host, path: "/index.html"}) }
	probe := func(n *node) response {
		if n.edge {
			return get(n, "short.flow.test")
		}
		return get(n, shortHost)
	}
	served := func(n *node, r response) bool { return (n.edge && r.status == 200) || (!n.edge && r.status == 307) }
	allServed := func() (bool, string) {
		for _, n := range c.nodes {
			if r := probe(n); !served(n, r) {
				return false, n.name + " " + r.String()
			}
		}
		return true, ""
	}
	if !waitFor(60*time.Second, func() bool { ok, _ := allServed(); return ok }) {
		_, m := allServed()
		must(fmt.Errorf("not healthy before flow 9: %s", m))
	}

	// Leave the configuration alone for longer than the policy lifetime,
	// so the last change is old but the last controller contact is not.
	if c.lastChange.IsZero() {
		c.changed()
	}
	idle := time.Until(c.lastChange.Add(ttl + 15*time.Second))
	logf("waiting %s so the last configuration change is older than the policy lifetime", max(idle, 0).Round(time.Second))
	time.Sleep(max(idle, 0))
	ok, m := allServed()
	check("9.1", "unchanged configuration older than the policy lifetime: still served while the controller is up", ok, "lifetime %s, last change %s ago %s", ttl, time.Since(c.lastChange).Round(time.Second), m)

	// An edge restarted while the controller is up must not refuse either.
	restartGap := func(n *node) (first response, refused int, gap time.Duration) {
		n.kill()
		c.start(&n.proc)
		var t0 time.Time
		waitFor(20*time.Second, func() bool {
			for range 20 {
				r := probe(n)
				if r.err == nil {
					if t0.IsZero() {
						t0, first = time.Now(), r
					}
					if served(n, r) {
						gap = time.Since(t0)
						return true
					}
					refused++
				}
				time.Sleep(10 * time.Millisecond)
			}
			return false
		})
		return first, refused, gap.Round(time.Millisecond)
	}
	r, refused, gap := restartGap(s2)
	check("9.2", "edge restarted with the controller up: first answer is served", served(s2, r), "first answer %s, %d refusals over %s", r, refused, gap)
	time.Sleep(2 * time.Second)

	// Outage. Contacts are at most one heartbeat (25 s) old here.
	ok, m = allServed()
	if !ok {
		must(fmt.Errorf("not healthy before the outage: %s", m))
	}
	down := time.Now()
	c.ctl.kill()
	s1.kill()
	c.start(&s1.proc)
	waitFor(20*time.Second, func() bool { r = probe(s1); return r.err == nil })
	at := time.Since(down).Round(100 * time.Millisecond)
	other := probe(s2)
	check("9.3", "edge restarted during the outage keeps serving within the policy lifetime", served(s1, r) && served(s2, other),
		"%s after the controller stopped: restarted sfo-edge-01 %s; sfo-edge-02, not restarted, %d", at, r, other.status)
	l1 := c.lookups()[0]
	l1.kill()
	c.start(&l1.proc)
	waitFor(20*time.Second, func() bool { r = probe(l1); return r.err == nil && !strings.Contains(r.body, "starting") })
	other = probe(c.lookups()[1])
	check("9.4", "lookup restarted during the outage keeps answering within the policy lifetime", served(l1, r) && served(c.lookups()[1], other),
		"restarted sfo-lookup-01 %s; sfo-lookup-02, not restarted, %d", r, other.status)

	// Every node serves until its lifetime ends. The restarted ones count
	// from the saved contact, never from the restart.
	restarted := map[*node]bool{s1: true, l1: true}
	watch := []*node{s1, s2, lax, c.byName["fra-edge-01"], l1, c.lookups()[1]}
	ended := map[string]time.Duration{}
	refusal := map[string]response{}
	var bad []string
	for time.Since(down) < ttl+10*time.Second {
		for _, n := range watch {
			r := probe(n)
			switch {
			case served(n, r) && ended[n.name] != 0:
				bad = append(bad, n.name+" served again after refusing")
			case !served(n, r) && ended[n.name] == 0:
				ended[n.name], refusal[n.name] = time.Since(down), r
			}
			if w := do(request{addr: n.http, host: map[bool]string{true: "www.flow.test", false: webHost}[n.edge], path: "/index.html"}); w.status != 200 && w.status != 307 {
				bad = append(bad, "1 h service refused on "+n.name+": "+w.String())
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	ev := []string{}
	for _, n := range watch {
		d, r := ended[n.name], refusal[n.name]
		ev = append(ev, fmt.Sprintf("%s +%s", n.name, d.Round(time.Second)))
		// The last contact was up to one 25 s heartbeat before the kill; a
		// saved one may be 20 s older (control.contactEvery).
		early := 27 * time.Second
		if restarted[n] {
			early += 20 * time.Second
		}
		if d < ttl-early || d > ttl+3*time.Second {
			bad = append(bad, fmt.Sprintf("%s stopped at %s", n.name, d))
		}
		if r.status != 503 || r.h.Get("Retry-After") == "" || !strings.Contains(r.body, "stale") {
			bad = append(bad, fmt.Sprintf("%s: %s Retry-After %q", n.name, r, r.h.Get("Retry-After")))
		}
	}
	check("9.5", "edges and lookup serve until the policy lifetime, then 503 with Retry-After", len(bad) == 0, "lifetime 60 s from last contact: %s; %s%s",
		strings.Join(ev, ", "), refusal[s2.name], first(bad))
	w := do(request{addr: s1.http, host: "www.flow.test", path: "/index.html"})
	check("9.6", "a service with a 1 h lifetime is unaffected, also on the restarted edge", w.status == 200, "%s", w)
	h := do(request{addr: s2.http, host: "short.flow.test", path: "/index.html"})
	check("9.7", "an expired policy refuses cached objects too", h.status == 503, "%s", h)

	c.start(&c.ctl)
	c.waitController()
	t0 := time.Now()
	ok = waitFor(40*time.Second, func() bool { ok, m = allServed(); return ok })
	check("9.8", "controller returns: every edge and lookup recovers", ok, "all served %s after the controller was healthy %s", time.Since(t0).Round(100*time.Millisecond), m)
}

// ---- 10 tenants ----

func (c *cluster) flowTenants() {
	quota := apiv1.CustomerQuota{Action: apiv1.QuotaSuspend}
	var cust [2]apiv1.Customer
	var svc [2]apiv1.Service
	domain := [2]string{"cdn.alpha.test", "cdn.beta.test"}
	for i, n := range []string{"alpha", "beta"} {
		c.owner.must("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: n, Email: "ops@" + n + ".test",
			Domains: []string{n + ".test"}, ShareIDs: []string{}, Quota: quota}, &cust[i])
		svc[i] = c.service(apiv1.ServiceRequest{Name: n + "-cdn", Domains: domain[i : i+1], Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
			Origin: c.proxyOrigin("/" + n), Cache: &apiv1.CachePolicy{DefaultTTLSeconds: 60}, CustomerID: cust[i].ID})
	}
	alphaZone := c.zone(svc[0], "sfo.zone.alpha.test", "edge.alpha.test")
	get := func(e *node, i int, path string) response {
		return do(request{addr: e.http, host: domain[i], path: path})
	}
	allEdges := func(i, status int, reason string) (bool, string) {
		last := ""
		for _, e := range c.edges() {
			r := get(e, i, "/state.txt")
			last = e.name + " " + r.String()
			if r.status != status || (reason != "" && !strings.Contains(r.body, `"reason":"`+reason+`"`)) {
				return false, last
			}
		}
		return true, last
	}
	ev := ""
	until := func(d time.Duration, i, status int, reason string) (time.Duration, bool) {
		t0 := time.Now()
		ok := waitFor(d, func() (ok bool) { ok, ev = allEdges(i, status, reason); return ok })
		return time.Since(t0).Round(100 * time.Millisecond), ok
	}
	for i := range svc {
		if _, ok := until(30*time.Second, i, 200, ""); !ok {
			must(fmt.Errorf("tenant service not served: %s", ev))
		}
	}
	h := hop{}
	waitFor(30*time.Second, func() bool { h = c.fetch(c.lookups()[0], alphaZone.Hostname, "/z.txt"); return h.ok() })

	// Same path, same origin server, parallel fills.
	var mu sync.Mutex
	var bad []string
	l := startLoad(16, func(w int) string {
		i := w % 2
		for _, e := range c.edges() {
			path := fmt.Sprintf("/same/object-%d.txt?v=1", time.Now().UnixNano()/int64(50*time.Millisecond))
			r := get(e, i, path)
			if want := "origin /" + []string{"alpha", "beta"}[i] + path + "\n"; r.status != 200 || r.body != want {
				mu.Lock()
				bad = append(bad, fmt.Sprintf("%s %s want %q", e.name, r, want))
				mu.Unlock()
			}
		}
		return ""
	})
	time.Sleep(4 * time.Second)
	n, _ := l.stop()
	x, y := get(c.nodes[0], 0, "/hit.txt"), get(c.nodes[0], 1, "/hit.txt")
	check("10.1", "two customers, same path and origin server: never each other's object", len(bad) == 0 && x.h.Get("X-Cache") == "MISS" && y.h.Get("X-Cache") == "MISS",
		"%d rounds on 4 edges; first request of each customer X-Cache %s/%s%s", n, x.h.Get("X-Cache"), y.h.Get("X-Cache"), first(bad))

	suspend := func(on bool, reason string) {
		c.owner.must("GET", "/api/v1/customers/"+cust[0].ID, nil, &cust[0])
		c.owner.mustRev("POST", "/api/v1/customers/"+cust[0].ID+"/suspension", cust[0].Revision, apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension, Suspended: on, Reason: reason}, &cust[0])
		c.changed()
	}
	suspend(true, "unpaid invoice")
	took, ok := until(20*time.Second, 0, 403, "customer_suspended")
	cached := get(c.nodes[0], 0, "/hit.txt")
	check("10.2", "suspended customer: 403 with reason on every edge, cached objects too", ok && cached.status == 403, "after %s: %s", took, ev)
	lr := response{}
	ok = waitFor(20*time.Second, func() bool {
		lr = do(request{addr: c.lookups()[1].http, host: alphaZone.Hostname, path: "/z.txt"})
		return lr.status == 403
	})
	check("10.3", "suspended customer: lookup answers 403 with reason", ok && h.ok() && strings.Contains(lr.body, "customer_suspended"), "before %d, now %s", h.lookup.status, lr)
	ok, ev2 := allEdges(1, 200, "")
	check("10.4", "the other customer is not affected", ok, "%s", ev2)
	suspend(false, "")
	took, ok = until(20*time.Second, 0, 200, "")
	check("10.5", "unsuspend: served again on every edge", ok, "after %s: %s", took, ev)

	setQuota := func(q apiv1.CustomerQuota) {
		c.owner.must("GET", "/api/v1/customers/"+cust[0].ID, nil, &cust[0])
		c.owner.mustRev("PUT", "/api/v1/customers/"+cust[0].ID, cust[0].Revision, apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: cust[0].Name,
			Email: cust[0].Email, Domains: cust[0].Domains, ShareIDs: cust[0].ShareIDs, Quota: q}, &cust[0])
		c.changed()
	}
	// Usage arrives with heartbeats (25 s) and is flushed every 10 s.
	var use apiv1.CustomerUsage
	time.Sleep(40 * time.Second)
	c.owner.must("GET", "/api/v1/customers/"+cust[0].ID+"/usage", nil, &use)
	quota.Requests = use.Requests + 200
	setQuota(quota)
	time.Sleep(3 * time.Second)
	before, _ := allEdges(0, 200, "")
	sent := 0
	for range 80 {
		for _, e := range c.edges() {
			if get(e, 0, "/quota.txt").status == 200 {
				sent++
			}
		}
	}
	took, ok = until(60*time.Second, 0, 403, "quota_exceeded")
	c.owner.must("GET", "/api/v1/customers/"+cust[0].ID, nil, &cust[0])
	check("10.6", "quota reached: 403 quota_exceeded on every edge", before && ok && cust[0].State == apiv1.CustomerOverQuota,
		"quota %d, %d more requests served, refused %s later; state %s; %s", quota.Requests, sent, took, cust[0].State, ev)
	ok, ev2 = allEdges(1, 200, "")
	check("10.7", "over quota: the other customer is not affected", ok, "%s", ev2)
	quota.Requests = 0
	setQuota(quota)
	took, ok = until(20*time.Second, 0, 200, "")
	check("10.8", "quota raised: served again", ok, "after %s: %s", took, ev)

	c.scopedUser(cust, svc, alphaZone)
}

// scopedUser checks that a member scoped to alpha cannot read or change
// beta or the infrastructure through the API.
func (c *cluster) scopedUser(cust [2]apiv1.Customer, svc [2]apiv1.Service, alphaZone apiv1.ZoneRoute) {
	var inv apiv1.TeamInvitation
	c.owner.must("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest, Email: "scoped@alpha.test",
		Role: apiv1.UserOperator, Scope: apiv1.ScopeCustomers, CustomerIDs: []string{cust[0].ID}}, &inv)
	u := newClient(c.api)
	var s apiv1.Session
	u.must("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept, Token: inv.Token, Password: password}, &s)
	u.csrf = s.CSRFToken

	var own apiv1.Service
	code, _ := u.call("GET", "/api/v1/services/"+svc[0].ID, 0, nil, &own)
	codeD, bodyD := u.call("POST", "/api/v1/drafts", 0, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: svc[0].ID}, nil)
	check("10.9", "scoped user reads and drafts changes to its own service", code == 200 && own.ID == svc[0].ID && codeD == 201, "read %d, draft %d %.80s", code, codeD, bodyD)

	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	leaks := []string{}
	for _, p := range []string{"/api/v1/services", "/api/v1/customers", "/api/v1/drafts", "/api/v1/certificates"} {
		code, body := u.call("GET", p, 0, nil, &list)
		for _, secret := range []string{cust[1].ID, svc[1].ID, "beta", c.web.ID, c.webCert.ID} {
			if strings.Contains(body, secret) {
				leaks = append(leaks, fmt.Sprintf("GET %s (%d) shows %s", p, code, secret))
			}
		}
	}
	check("10.10", "scoped user's lists never show other customers' or operator items", len(leaks) == 0, "services, customers, drafts, certificates%s", first(leaks))

	var beta apiv1.Service
	c.owner.must("GET", "/api/v1/services/"+svc[1].ID, nil, &beta)
	id, spec := svc[1].ID, apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: beta.Name, Domains: beta.Domains, Listeners: beta.Listeners, Origin: c.proxyOrigin("/stolen"),
		Targets: beta.Targets, CustomerID: cust[1].ID}
	steal := spec
	steal.CustomerID = cust[0].ID
	fresh := spec
	fresh.Name, fresh.Domains, fresh.CustomerID = "intruder", []string{"new.beta.test"}, cust[0].ID
	unowned := fresh
	unowned.Domains, unowned.CustomerID = []string{"free.example.test"}, ""
	purge := apiv1.CachePurgeRequest{Schema: apiv1.SchemaCachePurgeRequest, All: true}
	var bad, codes []string
	for _, x := range []struct {
		method, path string
		rev          uint64
		body         any
		want         []int
	}{
		{"GET", "/api/v1/services/" + id, 0, nil, []int{404}},
		{"PUT", "/api/v1/services/" + id, beta.Revision, spec, []int{404}},
		{"PUT", "/api/v1/services/" + id, beta.Revision, steal, []int{404}},
		{"DELETE", "/api/v1/services/" + id, beta.Revision, nil, []int{404}},
		{"GET", "/api/v1/services/" + id + "/targets", 0, nil, []int{404}},
		{"GET", "/api/v1/services/" + id + "/rollout", 0, nil, []int{404}},
		{"GET", "/api/v1/services/" + id + "/drift", 0, nil, []int{404}},
		{"GET", "/api/v1/services/" + id + "/purges", 0, nil, []int{404}},
		{"POST", "/api/v1/services/" + id + "/purges", 0, purge, []int{404}},
		{"POST", "/api/v1/services/" + id + "/purges?dry_run=1", 0, purge, []int{404}},
		{"POST", "/api/v1/drafts", 0, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: id}, []int{404}},
		{"POST", "/api/v1/services", 0, fresh, []int{403, 404, 409, 412, 422}},
		{"POST", "/api/v1/services", 0, unowned, []int{403, 404}},
		{"GET", "/api/v1/customers/" + cust[1].ID, 0, nil, []int{404}},
		{"GET", "/api/v1/customers/" + cust[1].ID + "/usage", 0, nil, []int{404}},
		{"POST", "/api/v1/customers/" + cust[1].ID + "/suspension", cust[1].Revision, apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension, Suspended: true}, []int{404}},
		{"GET", "/api/v1/certificates/" + c.webCert.ID, 0, nil, []int{404}},
		{"GET", "/api/v1/nodes", 0, nil, []int{403, 404}},
		{"GET", "/api/v1/shares", 0, nil, []int{403, 404}},
		{"GET", "/api/v1/zones", 0, nil, []int{403, 404}},
		{"GET", "/api/v1/zones/" + alphaZone.ID, 0, nil, []int{403, 404}},
		{"GET", "/api/v1/team/invitations", 0, nil, []int{403, 404}},
		{"GET", "/api/v1/settings/cluster", 0, nil, []int{403, 404}},
	} {
		code, body := u.call(x.method, x.path, x.rev, x.body, nil)
		codes = append(codes, fmt.Sprint(code))
		if !slices.Contains(x.want, code) {
			bad = append(bad, fmt.Sprintf("%s %s: %d %.200s", x.method, x.path, code, body))
		}
	}
	var after apiv1.Service
	c.owner.must("GET", "/api/v1/services/"+id, nil, &after)
	check("10.11", "scoped user cannot read or change another customer's service or the infrastructure", len(bad) == 0 && after.Revision == beta.Revision,
		"%d requests: %s; beta revision still %d%s", len(codes), strings.Join(codes, " "), after.Revision, first(bad))

	// A name or domain of another customer is refused without saying whose
	// it is: not in the message, not in the details, not in a preview.
	leaks = leaks[:0]
	var tried []string
	taken := func(what string, code int, body string, refused bool) {
		tried = append(tried, fmt.Sprintf("%s %d", what, code))
		if !refused {
			leaks = append(leaks, fmt.Sprintf("%s not refused: %d %.200s", what, code, body))
		}
		for _, secret := range []string{svc[1].ID, cust[1].ID, beta.Name} {
			// The request itself names the taken name; the answer may repeat it.
			if strings.Contains(body, secret) && !(what == "taken name" && secret == beta.Name) {
				leaks = append(leaks, fmt.Sprintf("%s shows %s: %.200s", what, secret, body))
			}
		}
	}
	sameDomain, sameName := fresh, fresh
	sameDomain.Domains, sameDomain.PathPrefix = beta.Domains, beta.PathPrefix
	sameName.Name, sameName.Domains = beta.Name, []string{"new.alpha.test"}
	for what, spec := range map[string]apiv1.ServiceRequest{"taken domain": sameDomain, "taken name": sameName} {
		code, body := u.call("POST", "/api/v1/services", 0, spec, nil)
		taken(what, code, body, code == 409 && strings.Contains(body, `"code":"already_exists"`))
		var d apiv1.ServiceDraft
		if code, body = u.call("POST", "/api/v1/drafts", 0, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, Spec: &spec}, &d); code != 201 {
			leaks = append(leaks, fmt.Sprintf("draft with a %s: %d %.200s", what, code, body))
			continue
		}
		var pv apiv1.ServicePreview
		code, body = u.call("GET", "/api/v1/drafts/"+d.ID+"/preview", 0, nil, &pv)
		taken(what, code, body, code == 200 && !pv.Valid)
	}
	slices.Sort(tried)
	check("10.13", "scoped user picks a domain or name another customer uses: refused without that service's ID", len(leaks) == 0, "%s%s", strings.Join(tried, ", "), first(leaks))

	// A scoped member may suspend its customer but not lift it.
	c.owner.must("GET", "/api/v1/customers/"+cust[0].ID, nil, &cust[0])
	c.owner.mustRev("POST", "/api/v1/customers/"+cust[0].ID+"/suspension", cust[0].Revision, apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension, Suspended: true, Reason: "abuse"}, &cust[0])
	code, body := u.call("POST", "/api/v1/customers/"+cust[0].ID+"/suspension", cust[0].Revision, apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension}, nil)
	check("10.12", "scoped user cannot lift its customer's suspension", code == 403 || code == 404, "%d %s", code, strings.TrimSpace(body))
	c.owner.mustRev("POST", "/api/v1/customers/"+cust[0].ID+"/suspension", cust[0].Revision, apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension}, &cust[0])
	c.changed()
}

// flowGaps records how the CDN behaves where a feature is known to be
// missing. The checks pass while the gap exists, so a later build that
// adds the feature shows up here.
func (c *cluster) flowGaps() {
	e := c.byName["sfo-edge-01"]
	r := do(request{addr: e.http, host: "media.flow.test", path: "/gap.txt?expires=1&signature=wrong"})
	check("G.1", "GAP signed or expiring URLs: an expired, wrongly signed URL is served", r.status == 200, "%s", r)
	codes := map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	t0 := time.Now()
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				r := do(request{addr: e.http, host: "media.flow.test", path: "/gap.txt"})
				mu.Lock()
				codes[fmt.Sprint(r.status)]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	check("G.2", "GAP per-IP rate limit: 2000 requests from one address are all served", codes["200"] == 2000, "%s in %s", names(codes), time.Since(t0).Round(time.Millisecond))
	// Until 1.1.14 the API accepted these and dropped them, so the edge
	// served everyone. Now a wrong name and a setting whose step is not
	// built are both refused, with the reason, and nothing is published.
	var sv map[string]any
	c.owner.must("GET", "/api/v1/services/"+c.media.ID, nil, &sv)
	var open, got []string
	type obj = map[string]any
	fields := []struct {
		name, reason string
		value        any
	}{
		{"allow_countries", "misnamed_field", []string{"DE"}}, {"deny_ips", "misnamed_field", []string{"127.0.0.1/32"}}, {"redirects", "misnamed_field", []obj{}},
		{"access", "feature_not_built", obj{"deny_ips": []string{"127.0.0.1/32"}}}, {"rate_limit", "feature_not_built", obj{"requests": 1, "window_seconds": 60}},
		{"rules", "feature_not_built", []obj{{"name": "r", "match": obj{"kind": "exact", "path": "/x"}, "redirect": obj{"to": "/y"}}}},
		{"signed_urls", "feature_not_built", obj{"key_ids": []string{apiv1.NewID(apiv1.PrefixStoredCredential)}}}, {"access_log", "feature_not_built", obj{"enabled": true}},
	}
	for i, f := range fields {
		host := fmt.Sprintf("gap%d.flow.test", i)
		spec := obj{"schema": apiv1.SchemaServiceRequest, "name": fmt.Sprintf("gap%d", i), "domains": []string{host}, "listeners": []string{"http"},
			"origin": sv["origin"], "targets": sv["targets"], f.name: f.value}
		code, body := c.owner.call("POST", "/api/v1/services", 0, spec, nil)
		if code != 400 && code != 422 || !strings.Contains(body, `"reason":"`+f.reason+`"`) {
			open = append(open, fmt.Sprintf("%s: %d %.200s", f.name, code, body))
		}
		got = append(got, fmt.Sprintf("%s=%d", f.name, code))
	}
	time.Sleep(3 * time.Second) // longer than a snapshot takes to arrive
	for i := range fields {
		if r := do(request{addr: e.http, host: fmt.Sprintf("gap%d.flow.test", i), path: "/x"}); r.status != 404 {
			open = append(open, fmt.Sprintf("%s: served, %s", fields[i].name, r))
		}
	}
	check("G.3", "GAP IP or country rules, rate limits, redirects, signed URLs, access logs: not built; the API refuses them with a reason and publishes nothing",
		len(open) == 0, "%d fields: %s%s", len(fields), strings.Join(got, " "), first(open))
	marker := fmt.Sprintf("/log-marker-%d.txt", time.Now().UnixNano())
	r = do(request{addr: e.http, host: "media.flow.test", path: marker})
	time.Sleep(time.Second)
	found := []string{}
	for _, n := range c.nodes {
		b, _ := os.ReadFile(filepath.Join(c.dir, n.name+".log"))
		if strings.Contains(string(b), marker[1:]) {
			found = append(found, n.name)
		}
	}
	check("G.4", "GAP access logs: a served request appears in no server log", r.status == 200 && len(found) == 0, "log level info, marker request %d, found in %v", r.status, found)
}

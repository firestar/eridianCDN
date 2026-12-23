package publish

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

func redirectRule(name string, kind apiv1.PathMatchKind, path, to string, keepRest bool) apiv1.PathRule {
	return apiv1.PathRule{Name: name, Match: apiv1.PathMatch{Kind: kind, Path: path},
		Redirect: &apiv1.PathRedirect{To: to, Status: 308, KeepRest: keepRest}}
}

func cacheRule(name string, kind apiv1.PathMatchKind, path string, ttl int) apiv1.PathRule {
	c := &apiv1.PathCache{Mode: apiv1.PathCacheBypass}
	if ttl > 0 {
		c = &apiv1.PathCache{Mode: apiv1.PathCacheTTL, TTLSeconds: ttl}
	}
	return apiv1.PathRule{Name: name, Match: apiv1.PathMatch{Kind: kind, Path: path}, Cache: c}
}

func TestMatchRule(t *testing.T) {
	rules, err := compileRuleList([]apiv1.PathRule{
		redirectRule("exact", apiv1.PathMatchExact, "/docs/v1/index.html", "/x", false),
		redirectRule("prefix", apiv1.PathMatchPrefix, "/docs/v1/", "/x", false),
		redirectRule("suffix", apiv1.PathMatchSuffix, ".js", "/x", false),
		redirectRule("late", apiv1.PathMatchPrefix, "/docs/", "/x", false),
	})
	if err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]string{
		"/docs/v1/index.html": "exact", "/docs/v1/index.htm": "prefix", "/docs/v1/a.js": "prefix", "/docs/a.js": "suffix", "/docs/a": "late",
		"/docs%2Fv1/x": "prefix", "/%64ocs/v1/x": "prefix", "/docs/v1%2findex.html": "exact", "/a%2Ejs": "suffix", // other spellings
		"/docs/v1": "late", "/Docs/v1/x": "", "/a.JS": "", "/a.js/": "", "/": "", "/docs%252Fv1/x": "",
	} {
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if r := matchRule(rules, u.Path); r != nil {
			got = r.name
		}
		if got != want {
			t.Errorf("%s matches %q, want %q", target, got, want)
		}
	}
}

func TestRedirectLocation(t *testing.T) {
	for _, c := range []struct {
		match, to   string
		rest, query bool
		path, raw   string
		want        string // "": refused
	}{
		{"/old/", "/new/", false, false, "/old/a", "x=1", "/new/"},
		{"/old/", "/new/", true, false, "/old/a/b", "x=1", "/new/a/b"},
		{"/old/", "/new/", true, true, "/old/a/", "x=1&eri_sig=s&y=%20&%65ri_exp=2&eri_ip=1&z", "/new/a/?x=1&y=%20&z"},
		{"/old/", "/new/?a=1", false, true, "/old/", "x=1", "/new/?a=1&x=1"},
		{"/old/", "/new/", true, true, "/old/", "eri_sig=s", "/new/"},
		{"/old/", "/new/", false, true, "/old/", "a=\"<\\>\u00e9", "/new/?a=%22%3C%5C%3E%C3%A9"},
		{"/old/", "https://other.example/x/", true, false, "/old/a", "", "https://other.example/x/a"},
		// The rest never becomes a host.
		{"/old", "/", true, false, "/old//evil.example", "", "/evil.example"},
		{"/old/", "/", true, false, "/old///evil.example/x", "", "/evil.example/x"},
		{"/", "/", true, false, "//evil.example", "", "/evil.example"},
		{"/old/", "https://other.example", true, false, "/old/.evil.example", "", "https://other.example/.evil.example"},
		{"/old/", "https://other.example", true, false, "/old/@evil.example", "", "https://other.example/%40evil.example"},
		{"/old/", "/", true, false, `/old/\evil.example`, "", ""},
		{"/old/", "/", true, false, "/old/a\r\nSet-Cookie: x", "", ""},
		{"/old/", "/", true, false, "/old/\t/evil.example", "", ""},
		{"/old/", "/", true, false, "/old/\x00", "", ""},
		{"/old/", "/new/", true, false, "/old/../secret", "", ""},
		{"/old/", "/new/", true, false, "/old/a//b", "", ""},
		{"/old/", "/new/", true, false, "/old/a b%?#\u00e9", "", ""}, // "?" and "#" are in no servable path
		{"/old/", "/new/", true, false, "/old/a b%\u00e9;:", "", "/new/a%20b%25%C3%A9%3B%3A"},
	} {
		r := redirectRule("r", apiv1.PathMatchPrefix, c.match, c.to, c.rest)
		r.Redirect.KeepQuery = c.query
		rules, err := compileRuleList([]apiv1.PathRule{r})
		if err != nil {
			t.Fatal(err)
		}
		got, ok := rules[0].redirect.location(c.path, c.raw)
		if ok != (c.want != "") || got != c.want {
			t.Errorf("%q to %q: %q %v, want %q", c.path, c.to, got, ok, c.want)
		}
	}
	// Settings are validated, but the last check does not rely on it.
	for _, to := range []string{"//evil.example", `/\evil.example`} {
		if loc, ok := (&ruleRedirect{to: to}).location("/a", ""); ok {
			t.Errorf("%q answered %q", to, loc)
		}
	}
}

// TestRulesOnShareService: redirects need no file, and the encoding of the
// request does not avoid them.
func TestRulesOnShareService(t *testing.T) {
	f := newFixture(t)
	const host = "a.example.test"
	write(t, filepath.Join(f.dirA, "site", "moved", "here.txt"), "still on disk")
	temp := redirectRule("temp", apiv1.PathMatchExact, "/now", "https://other.example/", false)
	temp.Redirect.Status, temp.Redirect.KeepQuery = 302, true
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[0].Rules = []apiv1.PathRule{redirectRule("moved", apiv1.PathMatchPrefix, "/moved/", "/docs/", true), temp}
	})
	for _, c := range []struct {
		path, loc string
		code      int
	}{
		{"/moved/here.txt", "/docs/here.txt", 308}, {"/moved/missing", "/docs/missing", 308}, {"/moved%2Fa%2Fb?x=1", "/docs/a/b", 308},
		{"/moved//evil.example", "/docs/evil.example", 308}, {"/moved/%5Cevil.example", "", 404}, {"/moved/%0d%0aX:y", "", 404},
		{"/moved/%2e%2e/private", "", 404}, {"/now?a=1", "https://other.example/?a=1", 302}, {"/docs/guide.txt", "", 200},
	} {
		r := rawPath(t, f.srv, host, c.path)
		if r.code != c.code || r.h.Get("Location") != c.loc {
			t.Errorf("%s: %d %q, want %d %q", c.path, r.code, r.h.Get("Location"), c.code, c.loc)
		}
		if c.loc != "" && r.h.Get("Cache-Control") != "max-age=300" {
			t.Errorf("%s: Cache-Control %q", c.path, r.h.Get("Cache-Control"))
		}
	}
	e := &Edge{}
	rules, _ := compileRuleList(f.snap.snap.Services[0].Rules)
	st := &reqState{edge: e, rt: &route{svc: apiv1.NodeService{EdgeFeatures: apiv1.EdgeFeatures{SignedURLs: &apiv1.SignedURLs{}}}, rules: &edgeRules{rules: rules}}}
	w := &recorder{h: http.Header{}}
	if !e.applyRule(w, &http.Request{URL: &url.URL{Path: "/now"}}, st) || w.h.Get("Cache-Control") != "no-store" {
		t.Errorf("signed service: %v", w.h)
	}
}

func TestRuleCache(t *testing.T) {
	cc := "max-age=10"
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if cc != "" {
			w.Header().Set("Cache-Control", cc)
		}
		io.WriteString(w, "body")
	})
	sv := proxyService(1, negHost, "/", policy(300), upstream("o", o.URL))
	f := newProxyFixture(t, "", sv)
	f.expect(f.do("GET", negHost, "/live/a"), 200, "body", "MISS")
	f.expect(f.do("GET", negHost, "/live/a"), 200, "body", "HIT")
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[0].Rules = []apiv1.PathRule{cacheRule("live", apiv1.PathMatchPrefix, "/live/", 0), cacheRule("long", apiv1.PathMatchSuffix, ".js", 100)}
	})
	// Neither read nor stored.
	for _, p := range []string{"/live/a", "/live/b.js", "/live/b.js"} {
		f.expect(f.do("GET", negHost, p), 200, "body", "BYPASS")
	}
	if n, _ := f.proxy.CacheStats(); n != 1 {
		t.Errorf("%d entries", n)
	}
	// The rule's time instead of the origin's.
	f.expect(f.do("GET", negHost, "/a.js"), 200, "body", "MISS")
	f.advance(99 * time.Second)
	f.expect(f.do("GET", negHost, "/a.js"), 200, "body", "HIT")
	f.advance(time.Second)
	f.expect(f.do("GET", negHost, "/a.js"), 200, "body", "MISS")
	// no-store and private win.
	for i, c := range []string{"no-store", "private, max-age=600"} {
		cc = c
		p := []string{"/x.js", "/y.js"}[i]
		f.expect(f.do("GET", negHost, p), 200, "body", "BYPASS")
		f.expect(f.do("GET", negHost, p), 200, "body", "BYPASS")
	}
}

func TestRuleLoops(t *testing.T) {
	const own = "www.example.test"
	pre, suf, ex := apiv1.PathMatchPrefix, apiv1.PathMatchSuffix, apiv1.PathMatchExact
	for name, c := range map[string]struct {
		rules []apiv1.PathRule
		field string // "": no loop
	}{
		"self exact":            {[]apiv1.PathRule{redirectRule("a", ex, "/a", "/a", false)}, "rules[0].redirect.to"},
		"self by encoding":      {[]apiv1.PathRule{redirectRule("a", ex, "/a", "/%61", false)}, "rules[0].redirect.to"},
		"self by dots":          {[]apiv1.PathRule{redirectRule("a", ex, "/a", "/b/../a", false)}, "rules[0].redirect.to"},
		"own domain":            {[]apiv1.PathRule{redirectRule("a", pre, "/", "https://WWW.example.test/", true)}, "rules[0].redirect.to"},
		"own domain below":      {[]apiv1.PathRule{redirectRule("a", pre, "/docs/", "https://"+own+"/docs/new/", true)}, "rules[0].redirect.to"},
		"other site":            {[]apiv1.PathRule{redirectRule("a", pre, "/", "https://other.example/", true)}, ""},
		"suffix to itself":      {[]apiv1.PathRule{redirectRule("a", suf, ".html", "/index.html", false)}, "rules[0].redirect.to"},
		"suffix away":           {[]apiv1.PathRule{redirectRule("a", suf, ".html", "/index.htm", false)}, ""},
		"two rules":             {[]apiv1.PathRule{redirectRule("a", ex, "/a", "/b", false), redirectRule("b", ex, "/b", "/a", false)}, "rules[0].redirect.to"},
		"chain that ends":       {[]apiv1.PathRule{redirectRule("a", ex, "/a", "/b", false), redirectRule("b", ex, "/b", "/c", false)}, ""},
		"chain into a loop":     {[]apiv1.PathRule{redirectRule("a", ex, "/a", "/b", false), redirectRule("b", ex, "/b", "/b", false)}, "rules[0].redirect.to"},
		"broken by an earlier":  {[]apiv1.PathRule{cacheRule("c", ex, "/b", 0), redirectRule("a", ex, "/a", "/b", false), redirectRule("b", pre, "/b", "/a", false)}, ""},
		"two folders":           {[]apiv1.PathRule{redirectRule("a", pre, "/a/", "/b/", true), redirectRule("b", pre, "/b/", "/a/", true)}, "rules[0].redirect.to"},
		"growing":               {[]apiv1.PathRule{redirectRule("a", pre, "/a/", "/b/c/", true), redirectRule("b", pre, "/b/", "/a/", true)}, "rules[0].redirect.to"},
		"only with a rest":      {[]apiv1.PathRule{redirectRule("a", pre, "/a/", "/b/", true), redirectRule("b", pre, "/b/c/", "/a/c/", true)}, "rules[0].redirect.to"},
		"only with a file name": {[]apiv1.PathRule{redirectRule("a", pre, "/a/", "/b/", true), redirectRule("b", suf, ".js", "/a/x.js", false)}, "rules[0].redirect.to"},
		"shrinking":             {[]apiv1.PathRule{redirectRule("a", pre, "/v/", "/", true)}, ""},
		"six rules": {[]apiv1.PathRule{redirectRule("a", ex, "/1", "/2", false), redirectRule("b", ex, "/2", "/3", false), redirectRule("c", ex, "/3", "/4", false),
			redirectRule("d", ex, "/4", "/5", false), redirectRule("e", ex, "/5", "/6", false), redirectRule("f", ex, "/6", "/1", false)}, "rules[0].redirect.to"},
		"cache rules only": {[]apiv1.PathRule{cacheRule("c", pre, "/", 0)}, ""},
	} {
		err := checkRuleLoops(nil, &apiv1.Service{Domains: []string{own}, PathPrefix: "/", EdgeFeatures: apiv1.EdgeFeatures{Rules: c.rules}})
		var e *apiv1.Error
		if c.field == "" && err != nil || c.field != "" && (!errors.As(err, &e) || e.Field != c.field || e.Details["reason"] != "redirect_loop") {
			t.Errorf("%s: %v, want %q", name, err, c.field)
		}
	}
	// A target outside the service's prefix is another service's.
	sv := &apiv1.Service{Domains: []string{own}, PathPrefix: "/s/", EdgeFeatures: apiv1.EdgeFeatures{Rules: []apiv1.PathRule{redirectRule("a", pre, "/s/", "/", false)}}}
	if err := checkRuleLoops(nil, sv); err != nil {
		t.Error(err)
	}
	sv.Rules[0].Redirect.To = "/s"
	if checkRuleLoops(nil, sv) == nil {
		t.Error("the prefix without its slash comes back")
	}
}

// TestRulesOnController: loops are refused on writes and shown in the
// preview, which also suggests a purge for a new ttl.
func TestRulesOnController(t *testing.T) {
	f := newRolloutFixture(t, 1)
	spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	spec.Cache = &apiv1.CachePolicy{DefaultTTLSeconds: 60}
	sv, err := f.pub.CreateService(f.ctx, f.owner, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Rules = []apiv1.PathRule{redirectRule("a", apiv1.PathMatchExact, "/a", "/a", false)}
	var e *apiv1.Error
	if _, err = f.pub.UpdateService(f.ctx, f.owner, sv.ID, 1, spec); !errors.As(err, &e) || e.Field != "rules[0].redirect.to" {
		t.Errorf("loop on a write: %v", err)
	}
	if p := find(f.preview(f.draft(sv.ID, spec)), "redirect_loop"); p == nil || p.Severity != apiv1.SeverityError {
		t.Errorf("loop in the preview: %+v", p)
	}
	spec.Rules = []apiv1.PathRule{cacheRule("js", apiv1.PathMatchSuffix, ".js", 100), redirectRule("docs", apiv1.PathMatchPrefix, "/docs/", "/new", true)}
	d := f.draft(sv.ID, spec)
	pv := f.preview(d)
	if p := find(pv, "cached_with_old_ttl"); !pv.Valid || p == nil || p.Severity != apiv1.SeverityWarning || p.Field != "rules[0].cache.ttl_seconds" {
		t.Errorf("preview %+v", pv.Problems)
	}
	if p := find(pv, "joined_path"); p == nil || p.Field != "rules[1].redirect.to" || !strings.Contains(p.Message, "/newa.txt") {
		t.Errorf("preview %+v", pv.Problems)
	}
	if sv, err = f.pub.UpdateService(f.ctx, f.owner, sv.ID, 1, spec); err != nil {
		t.Fatal(err)
	}
	if p := find(f.preview(f.draft(sv.ID, spec)), "cached_with_old_ttl"); p != nil {
		t.Errorf("unchanged rule: %+v", p)
	}
}

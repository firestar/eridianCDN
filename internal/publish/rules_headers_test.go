package publish

import (
	"io"
	"net/http"
	"testing"

	apiv1 "eridian/api/v1"
)

func ruleEditsOf(remove string, set ...string) apiv1.HeaderEdits {
	var e apiv1.HeaderEdits
	if remove != "" {
		e.Remove = []string{remove}
	}
	for i := 0; i < len(set); i += 2 {
		e.Set = append(e.Set, apiv1.HeaderValue{Name: set[i], Value: set[i+1]})
	}
	return e
}

func headerRule(name, prefix string, e apiv1.HeaderEdits) apiv1.PathRule {
	return apiv1.PathRule{Name: name, Match: apiv1.PathMatch{Kind: apiv1.PathMatchPrefix, Path: prefix}, Headers: &e}
}

// TestNegativeAnswersHaveHeaders: a kept answer is sent with the same custom
// and security headers as the relayed one before it.
func TestNegativeAnswersHaveHeaders(t *testing.T) {
	status := 404
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Robots-Tag", "noindex")
		if status < 400 {
			w.Header().Set("Location", "/new")
		}
		w.WriteHeader(status)
	})
	sv := negativeService(upstream("o", o.URL))
	sv.Headers = &apiv1.HeaderRules{OriginSecurity: apiv1.OriginSecurityPass, HeaderEdits: ruleEditsOf("X-Robots-Tag", "X-Service", "s")}
	sv.Rules = []apiv1.PathRule{headerRule("r", "/", ruleEditsOf("", "X-Rule", "r"))}
	f := newProxyFixture(t, "", sv)
	for path, code := range map[string]int{"/a": 404, "/b": 410, "/c": 301, "/d": 308} {
		status = code
		for _, state := range []string{"BYPASS", "HIT"} {
			r := f.getAs("http", negHost, path)
			if r.code != code || r.h.Get("X-Cache") != state || r.h.Get("X-Service") != "s" || r.h.Get("X-Rule") != "r" ||
				r.h.Get("X-Frame-Options") != "DENY" || r.h.Get("X-Robots-Tag") != "" {
				t.Errorf("%d %s: %d %v", code, state, r.code, r.h)
			}
		}
	}
	// Without pass the origin's security headers stay out, also of entries
	// that hold them.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].Headers = nil })
	if r := f.getAs("http", negHost, "/a"); r.h.Get("X-Cache") != "HIT" || r.h.Get("X-Frame-Options") != "" || r.h.Get("X-Robots-Tag") != "noindex" {
		t.Errorf("without header settings: %v", r.h)
	}
}

// TestRuleHeaders: the matched rule's changes come after the service's, only
// the first match counts, and the edge check shows the same headers.
func TestRuleHeaders(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "body") })
	sv := proxyService(1, negHost, "/", policy(300), upstream("o", o.URL))
	rules := []apiv1.PathRule{headerRule("first", "/a/", ruleEditsOf("X-Gone", "X-Both", "rule", "X-First", "1")), headerRule("second", "/", ruleEditsOf("", "X-Second", "2"))}
	settings := &apiv1.HeaderRules{HeaderEdits: ruleEditsOf("", "X-Both", "service", "X-Gone", "service")}
	sv.Rules, sv.Headers = rules, settings
	f := newProxyFixture(t, "", sv)
	want := map[string]map[string]string{
		"/a/x": {"X-Both": "rule", "X-Gone": "", "X-First": "1", "X-Second": ""},
		"/x":   {"X-Both": "service", "X-Gone": "service", "X-First": "", "X-Second": "2"},
	}
	for path, hs := range want {
		for _, state := range []string{"MISS", "HIT"} {
			r := f.do("GET", negHost, path)
			f.expect(r, 200, "body", state)
			for k, v := range hs {
				if r.h.Get(k) != v {
					t.Errorf("%s %s: %s is %q, want %q", path, state, k, r.h.Get(k), v)
				}
			}
		}
	}
	c, stored := checkFixture(t, func(r *apiv1.ServiceRequest) { r.PathPrefix, r.Rules, r.Headers = "/", rules, settings })
	for path, hs := range want {
		got := http.Header{}
		for _, h := range c.check(stored, apiv1.EdgeCheckRequest{URL: "http://www.example.test" + path}).Headers {
			got.Add(h.Name, h.Value)
		}
		for k, v := range hs {
			if got.Get(k) != v {
				t.Errorf("edge check %s: %s is %q, want %q", path, k, got.Get(k), v)
			}
		}
	}
	// Rules alone, without header settings of the service.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].Headers = nil })
	if r := f.do("GET", negHost, "/a/x"); r.h.Get("X-First") != "1" || r.h.Get("X-Both") != "rule" {
		t.Errorf("rule only: %v", r.h)
	}
}

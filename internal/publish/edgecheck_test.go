package publish

import (
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// checkFixture stores service "web" on www.example.test below /s/.
func checkFixture(t *testing.T, edit func(r *apiv1.ServiceRequest)) (*rolloutFixture, apiv1.Service) {
	t.Helper()
	f := newRolloutFixture(t, 1)
	spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	spec.PathPrefix, spec.Listeners = "/s/", []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}
	spec.Cache = &apiv1.CachePolicy{DefaultTTLSeconds: 60, Negative: &apiv1.NegativeCache{NotFoundTTLSeconds: 30}}
	spec.TLS = &apiv1.ServiceTLS{HTTP2: true}
	if edit != nil {
		edit(&spec)
	}
	return f, f.stored(spec)
}

// stored puts a service into the store without the checks of a write, for
// settings this build has no step for.
func (f *rolloutFixture) stored(spec apiv1.ServiceRequest) apiv1.Service {
	f.t.Helper()
	sv := spec.Service(apiv1.NewID(apiv1.PrefixService), 1)
	if err := sv.Validate(); err != nil {
		f.t.Fatal(err)
	}
	f.put(apiv1.ResourceService, sv.ID, sv)
	return sv
}

func (f *rolloutFixture) check(sv apiv1.Service, req apiv1.EdgeCheckRequest) apiv1.EdgeCheck {
	f.t.Helper()
	req.Schema = apiv1.SchemaEdgeCheckRequest
	if err := req.Validate(); err != nil {
		f.t.Fatal(err)
	}
	out, err := f.pub.EdgeCheck(f.ctx, sv.ID, req)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func checkStep(c apiv1.EdgeCheck, name string) apiv1.EdgeCheckStep {
	for _, s := range c.Steps {
		if s.Step == name {
			return s
		}
	}
	return apiv1.EdgeCheckStep{}
}

// expectStop checks that c ends at step with this reason and status.
func expectStop(t *testing.T, c apiv1.EdgeCheck, step, reason string, status int) {
	t.Helper()
	last := c.Steps[len(c.Steps)-1]
	if last.Step != step || last.Result != apiv1.EdgeCheckStop || last.Reason != reason || c.Status != status || c.Cache != nil {
		t.Errorf("status %d, last step %+v, want %s %s %d", c.Status, last, step, reason, status)
	}
}

func TestEdgeCheckRulesAndCache(t *testing.T) {
	f, sv := checkFixture(t, func(r *apiv1.ServiceRequest) {
		old := redirectRule("old", apiv1.PathMatchPrefix, "/s/old/", "/s/new/", true)
		old.Redirect.KeepQuery = true
		r.Rules = []apiv1.PathRule{old, cacheRule("live", apiv1.PathMatchPrefix, "/s/live/", 0), cacheRule("js", apiv1.PathMatchSuffix, ".js", 100)}
	})
	get := func(url string) apiv1.EdgeCheck { t.Helper(); return f.check(sv, apiv1.EdgeCheckRequest{URL: url}) }
	c := get("http://www.example.test/s/a.js")
	if c.Status != 200 || !c.Complete || c.Revision != 1 || c.Rule == nil || *c.Rule != (apiv1.EdgeCheckRule{Index: 2, Name: "js"}) || c.Cache == nil ||
		*c.Cache != (apiv1.EdgeCheckCache{Mode: apiv1.EdgeCheckCached, TTLSeconds: 100, TTLFrom: "rule", NotFoundTTLSeconds: 30}) {
		t.Errorf("%+v %+v %+v", c, c.Rule, c.Cache)
	}
	if len(c.Notes) != 1 || !strings.Contains(c.Notes[0], "rate limits") || !strings.Contains(c.Notes[0], "whether the file exists") {
		t.Errorf("notes %q", c.Notes)
	}
	if c = get("https://www.example.test/s/live/x"); c.Status != 200 || c.Cache.Mode != apiv1.EdgeCheckBypass {
		t.Errorf("bypass: %+v %+v", c, c.Cache)
	}
	if c = get("https://www.example.test/s/x"); c.Rule != nil || c.Cache.TTLFrom != "origin" || c.Cache.TTLSeconds != 60 || checkStep(c, apiv1.EdgeStepRule).Reason != "no_match" {
		t.Errorf("no rule: %+v %+v", c, c.Cache)
	}
	c = get("https://www.example.test/s%2Fold/a%20b?x=1&eri_sig=topsecret")
	expectStop(t, c, apiv1.EdgeStepRule, "redirect", 308)
	if c.Location != "/s/new/a%20b?x=1" || c.Rule.Name != "old" {
		t.Errorf("redirect: %+v", c)
	}
	expectStop(t, get("https://www.example.test/s/old/%5Cx"), apiv1.EdgeStepRule, "invalid_path", 404)
	c = get("http://www.example.test/s?q")
	expectStop(t, c, apiv1.EdgeStepPrefixRedirect, "", 308)
	if c.Location != "/s/?q" {
		t.Errorf("prefix redirect to %q", c.Location)
	}
	c = f.check(sv, apiv1.EdgeCheckRequest{URL: "http://www.example.test/s/a", Method: "POST"})
	expectStop(t, c, apiv1.EdgeStepMethod, "method", 405)

	// The published service stays as it is; the draft is checked.
	draft := specOf(sv)
	draft.Rules = nil
	draft.TLS = &apiv1.ServiceTLS{RedirectHTTP: true}
	d := f.draft(sv.ID, draft)
	req := apiv1.EdgeCheckRequest{URL: "http://www.example.test/s/old/a", DraftID: d.ID}
	c = f.check(sv, req)
	expectStop(t, c, apiv1.EdgeStepHTTPSRedirect, "", 308)
	if c.Location != "https://www.example.test/s/old/a" || c.DraftID != d.ID || c.Revision != 2 {
		t.Errorf("draft: %+v", c)
	}
	req.URL = "https://www.example.test/s/old/a"
	if c = f.check(sv, req); c.Status != 200 || checkStep(c, apiv1.EdgeStepRule).Result != apiv1.EdgeCheckNotUsed {
		t.Errorf("draft without rules: %+v", c)
	}
}

func TestEdgeCheckRoute(t *testing.T) {
	f, sv := checkFixture(t, func(r *apiv1.ServiceRequest) { r.Listeners, r.TLS = r.Listeners[:1], nil })
	child := proxyRequest("child", []string{"www.example.test"}, f.nodes)
	child.PathPrefix = "/s/in/"
	f.stored(child)
	private := proxyRequest("private", []string{"www.example.test"}, f.nodes)
	private.PathPrefix, private.Listeners, private.TLS = "/s/private/", []apiv1.ListenerKind{apiv1.ListenerHTTPS}, nil
	private.EdgeFeatures = signedBy(1)
	f.stored(private)
	for url, reason := range map[string]string{
		"http://other.example.test/s/a": "domain", "https://www.example.test/s/a": "listener", "http://www.example.test/a": "path_prefix",
		"http://www.example.test/s/in/a": "other_service", "http://www.example.test/s/in": "other_service",
	} {
		c := f.check(sv, apiv1.EdgeCheckRequest{URL: url})
		expectStop(t, c, apiv1.EdgeStepRoute, reason, 0)
	}
	c := f.check(sv, apiv1.EdgeCheckRequest{URL: "http://www.example.test/s/PRIVATE%2Fa"})
	expectStop(t, c, apiv1.EdgeStepProtectedPath, reasonPathProtected, 403)
	if c = f.check(sv, apiv1.EdgeCheckRequest{URL: "http://WWW.example.test:8080/s/privateer"}); c.Status != 200 {
		t.Errorf("not protected: %+v", c)
	}
}

// TestEdgeCheckUnchecked: what the controller cannot check is never shown as
// passed.
func TestEdgeCheckUnchecked(t *testing.T) {
	f, sv := checkFixture(t, func(r *apiv1.ServiceRequest) {
		r.EdgeFeatures = signedBy(1)
		r.Access = &apiv1.AccessRules{AllowCountries: []string{"DE"}}
		r.RateLimit = &apiv1.RateLimit{Requests: 1, WindowSeconds: 1}
	})
	req := apiv1.EdgeCheckRequest{URL: "https://www.example.test/s/a?eri_sig=topsecret"}
	for _, ip := range []string{"", "192.0.2.1"} {
		req.ClientIP = ip
		for _, built := range [][]apiv1.EdgeFeature{{}, apiv1.EdgeFeatureList} {
			f.pub.opts.BuiltFeatures = built
			c := f.check(sv, req)
			if c.Complete {
				t.Errorf("complete: %+v", c)
			}
			for _, step := range []string{apiv1.EdgeStepAccess, apiv1.EdgeStepRateLimit, apiv1.EdgeStepSignature} {
				if s := checkStep(c, step); s.Result != apiv1.EdgeCheckNotChecked || s.Reason == "" || s.Message == "" {
					t.Errorf("ip %q: %+v", ip, s)
				}
			}
			if strings.Contains(string(mustJSON(c)), "topsecret") {
				t.Errorf("the answer repeats the signature: %s", mustJSON(c))
			}
		}
	}
	req.URL = "https://www.example.test/s/a%2Fb"
	expectStop(t, f.check(sv, req), apiv1.EdgeStepEncodedSlash, reasonEncodedSlash, 403)
	req.URL = "https://www.example.test/s/show/..;/other"
	expectStop(t, f.check(sv, req), apiv1.EdgeStepEncodedSlash, reasonDotSegment, 403)
}

// TestEdgeCheckCountry: with the controller's own database the check gives the
// edges' answer; without a loaded one it says so.
func TestEdgeCheckCountry(t *testing.T) {
	f, sv := checkFixture(t, func(r *apiv1.ServiceRequest) { r.Access = &apiv1.AccessRules{AllowCountries: []string{"DE"}} })
	req := apiv1.EdgeCheckRequest{URL: "https://www.example.test/s/a", ClientIP: "192.0.2.1"}
	f.pub.opts.Countries = &fakeCountries{sum: "a", codes: map[string]string{"192.0.2.1": "DE"}}
	if c := f.check(sv, req); c.Status != 200 || !c.Complete || checkStep(c, apiv1.EdgeStepAccess).Result != apiv1.EdgeCheckPass {
		t.Errorf("allowed country: %+v", c)
	}
	denied := specOf(sv)
	denied.Access = &apiv1.AccessRules{DenyCountries: []string{"DE"}}
	req.DraftID = f.draft(sv.ID, denied).ID
	expectStop(t, f.check(sv, req), apiv1.EdgeStepAccess, reasonCountryDenied, 403)
	f.pub.opts.Countries = &fakeCountries{}
	if c := f.check(sv, req); c.Complete || checkStep(c, apiv1.EdgeStepAccess).Result != apiv1.EdgeCheckNotChecked {
		t.Errorf("no database: %+v", c)
	}
}

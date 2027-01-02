package publish

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

var (
	signedBy = func(n int) apiv1.EdgeFeatures {
		return apiv1.EdgeFeatures{SignedURLs: &apiv1.SignedURLs{KeyIDs: []string{vid(apiv1.PrefixStoredCredential, n)}, MaxLifetimeSeconds: 3600}}
	}
	ipRules = apiv1.EdgeFeatures{Access: &apiv1.AccessRules{DenyIPs: []string{"192.0.2.0/24"}}}
)

func plainService(n int, prefix string, domains ...string) apiv1.Service {
	return apiv1.Service{Schema: apiv1.SchemaService, ID: vid(apiv1.PrefixService, n), Name: "s" + strings.Repeat("i", n), Domains: domains, PathPrefix: prefix, Revision: 1,
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, PolicyTTLSeconds: 300,
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "o", Kind: apiv1.EndpointUpstream, URL: "https://o.example.test", TimeoutSeconds: 5}}}}
}

func protectedService(n int, f apiv1.EdgeFeatures, prefix string, domains ...string) apiv1.Service {
	s := plainService(n, prefix, domains...)
	s.EdgeFeatures = f
	return s
}

func TestComputeGuards(t *testing.T) {
	const d, other = "www.example.test", "other.example.test"
	root, docs := plainService(1, "/", d, "alias.example.test"), plainService(2, "/Docs/", d)
	elsewhere := plainService(3, "/", other)
	private := protectedService(4, signedBy(1), "/private/", d)
	deep := protectedService(5, ipRules, "/private/deep/", d)
	inDocs := protectedService(6, ipRules, "/docs/internal/", d) // other letter case than its parent
	open := plainService(7, "/private/open/", d)
	all := []apiv1.Service{root, docs, elsewhere, private, deep, inDocs, open}
	g := ComputeGuards(all, nil)
	for _, c := range []struct {
		sv   apiv1.Service
		want []string
	}{
		{root, []string{"/docs/internal/", "/private/"}}, // /private/deep/ is covered by /private/
		{docs, []string{"/docs/internal/"}},
		{elsewhere, nil}, {inDocs, nil}, {open, nil}, {deep, nil},
		{private, []string{"/private/deep/"}}, // a protected parent does not open another's path either
	} {
		if got := g.For(&c.sv); !slices.Equal(got, c.want) {
			t.Errorf("%s %s guards %v, want %v", c.sv.Name, c.sv.PathPrefix, got, c.want)
		}
	}
	if ComputeGuards([]apiv1.Service{root, docs, open}, nil) != nil {
		t.Error("guards without a protected service")
	}

	// Staged rollouts: both versions of the protected service count, and
	// both of the parent.
	next := private
	next.Revision, next.PathPrefix = 2, "/members/"
	ro := Rollouts{next.ID: {to: 2, previous: &private}}
	if got := ComputeGuards([]apiv1.Service{root, next}, ro).For(&root); !slices.Equal(got, []string{"/members/", "/private/"}) {
		t.Errorf("moving a protected service: %v", got)
	}
	was := plainService(4, "/private/", d) // protection is being added
	next = private
	next.Revision = 2
	if got := ComputeGuards([]apiv1.Service{root, next}, Rollouts{next.ID: {to: 2, previous: &was}}).For(&root); !slices.Equal(got, []string{"/private/"}) {
		t.Errorf("adding protection: %v", got)
	}
	was, next = private, plainService(4, "/private/", d) // and removed
	next.Revision = 2
	if got := ComputeGuards([]apiv1.Service{root, next}, Rollouts{next.ID: {to: 2, previous: &was}}).For(&root); !slices.Equal(got, []string{"/private/"}) {
		t.Errorf("removing protection: %v", got)
	}
	if got := ComputeGuards([]apiv1.Service{root, next}, Rollouts{next.ID: {to: 1, previous: &was}}).For(&root); got != nil {
		t.Errorf("a finished rollout still guards %v", got)
	}
	oldRoot := root
	newRoot := root
	newRoot.Revision, newRoot.PathPrefix = 2, "/new/"
	g = ComputeGuards([]apiv1.Service{newRoot, private}, Rollouts{root.ID: {to: 2, previous: &oldRoot}})
	if got := g.For(&oldRoot); !slices.Equal(got, []string{"/private/"}) || g.For(&newRoot) != nil {
		t.Errorf("previous parent guards %v, next %v", got, g.For(&newRoot))
	}
}

func reports(m map[string][]apiv1.EdgeFeature) EdgeReports {
	return func(id string) (apiv1.EdgeReport, bool) {
		f, ok := m[id]
		return apiv1.EdgeReport{Features: f}, ok
	}
}

// TestSupportsEverywhere: snapshots, cache sync and placement agree on the
// edges a service may have (routing.Build: internal/routing).
func TestSupportsEverywhere(t *testing.T) {
	node := func(n int) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{ID: vid(apiv1.PrefixNode, n), Name: strings.Repeat("n", n), Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive,
			Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}}
	}
	nodes := []apiv1.NodeIdentity{node(1), node(2), node(3), node(4)}
	var ids []string
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	root, private := plainService(1, "/", "www.example.test"), protectedService(2, signedBy(1), "/private/", "www.example.test")
	for _, s := range []*apiv1.Service{&root, &private} {
		s.Targets.NodeIDs = ids
		s.Cache = &apiv1.CachePolicy{Sync: &apiv1.CacheSync{Mode: apiv1.CacheSyncPush}}
	}
	svcs := []apiv1.Service{root, private}
	pol := &EdgePolicy{Guards: ComputeGuards(svcs, nil), Reports: reports(map[string][]apiv1.EdgeFeature{
		ids[0]: {apiv1.FeatureSignedURLs, apiv1.FeatureGuardedPrefixes}, ids[1]: {apiv1.FeatureGuardedPrefixes}, ids[2]: nil})} // ids[3] was never heard from
	want := map[string][]string{root.ID: {ids[0], ids[1], ids[3]}, private.ID: {ids[0], ids[3]}}

	got := map[string][]string{}
	for _, n := range nodes {
		for _, ns := range NodeServicesWith(svcs, n, nil, nil, pol) {
			got[ns.ServiceID] = append(got[ns.ServiceID], n.ID)
			if need := map[string]apiv1.EdgeFeature{root.ID: apiv1.FeatureGuardedPrefixes, private.ID: apiv1.FeatureSignedURLs}[ns.ServiceID]; !slices.Equal(ns.Requires, []apiv1.EdgeFeature{need}) {
				t.Errorf("%s requires %v", ns.Name, ns.Requires)
			}
		}
	}
	sync := CacheSyncCandidates(svcs, nodes, pol)
	for _, sv := range svcs {
		if !slices.Equal(got[sv.ID], want[sv.ID]) {
			t.Errorf("%s delivered to %v, want %v", sv.Name, got[sv.ID], want[sv.ID])
		}
		var peers, serving []string
		for _, n := range sync[sv.ID] {
			peers = append(peers, n.ID)
		}
		res := pol.Resolve(sv, nodes, nil, nil)
		for _, tg := range res.Targets {
			switch {
			case tg.State == apiv1.TargetServing:
				serving = append(serving, tg.NodeID)
			case tg.State != apiv1.TargetUnsupported || tg.Delivered || len(tg.Missing) == 0 || !strings.Contains(tg.Message, "upgrade it"):
				t.Errorf("%s target %+v", sv.Name, tg)
			}
		}
		if !slices.Equal(peers, want[sv.ID]) || !slices.Equal(serving, want[sv.ID]) || res.Serving != len(want[sv.ID]) {
			t.Errorf("%s: sync %v, placement %v, want %v", sv.Name, peers, serving, want[sv.ID])
		}
	}
}

// TestEveryFieldIsCopied: a field added to ServiceRequest must survive the
// way to an edge and back into a draft.
func TestEveryFieldIsCopied(t *testing.T) {
	f := signedBy(1)
	f.Access = &apiv1.AccessRules{DenyIPs: []string{"192.0.2.0/24"}, AllowIPs: []string{"198.51.100.1"}, AllowCountries: []string{"DE"}, UnknownCountry: apiv1.UnknownCountryAllow}
	zero := 0
	f.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzip}
	f.Headers = &apiv1.HeaderRules{OriginSecurity: apiv1.OriginSecurityPass, HSTS: &apiv1.HSTS{MaxAgeSeconds: &zero, IncludeSubdomains: true},
		HeaderEdits: apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "X-A", Value: "1"}}, Remove: []string{"X-B"}}}
	f.CORS = &apiv1.CORS{Origins: []string{"*"}, AllowHeaders: []string{"Range"}, ExposeHeaders: []string{"X-A"}, MaxAgeSeconds: &zero}
	f.RateLimit = &apiv1.RateLimit{Requests: 1, WindowSeconds: 10}
	f.Rules = []apiv1.PathRule{{Name: "r", Match: apiv1.PathMatch{Kind: apiv1.PathMatchSuffix, Path: ".js"}, Cache: &apiv1.PathCache{Mode: apiv1.PathCacheBypass}}}
	f.AccessLog = &apiv1.AccessLog{Enabled: true, ClientIP: apiv1.LogClientIPNone, RetentionDays: 1, MaxTotalBytes: 16 << 20}
	req := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "all", Description: "d", Domains: []string{"www.example.test"}, PathPrefix: "/a/",
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS},
		Origin:    apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "o", Kind: apiv1.EndpointUpstream, URL: "https://o.example.test", TimeoutSeconds: 5}}},
		Targets:   apiv1.ServiceTargets{NodeIDs: []string{vid(apiv1.PrefixNode, 1)}}, IndexDocument: "index.html", PolicyTTLSeconds: 300, CustomerID: vid(apiv1.PrefixCustomer, 1),
		Cache: &apiv1.CachePolicy{DefaultTTLSeconds: 60, Negative: &apiv1.NegativeCache{NotFoundTTLSeconds: 5}}, TLS: &apiv1.ServiceTLS{HTTP2: true}, EdgeFeatures: f,
		Delivery: &apiv1.ServiceDelivery{Mode: apiv1.DeliveryFiles}} // stored as absent; site mode: TestSiteFieldsCopied
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	var zeros func(v reflect.Value, path string)
	zeros = func(v reflect.Value, path string) {
		for i := range v.NumField() {
			name := path + v.Type().Field(i).Name
			if v.Field(i).IsZero() {
				t.Errorf("%s is not set in this test", name)
			}
			if v.Type().Field(i).Anonymous {
				zeros(v.Field(i), name+".")
			}
		}
	}
	zeros(reflect.ValueOf(req), "")

	sv := req.Service(vid(apiv1.PrefixService, 1), 3)
	back := specOf(sv)
	again := back.Service(sv.ID, sv.Revision)
	if !reflect.DeepEqual(sv, again) {
		t.Errorf("a draft of the service differs:\n%+v\n%+v", sv, again)
	}
	ns := ToNodeService(sv)
	if !reflect.DeepEqual(ns.EdgeFeatures, sv.EdgeFeatures) || !reflect.DeepEqual(ns.Cache, sv.Cache) || !reflect.DeepEqual(ns.TLS, sv.TLS) {
		t.Errorf("the edge gets\n%+v\nof\n%+v", ns, sv)
	}
	ns.SignedURLs.KeyIDs[0], ns.Cache.Negative.NotFoundTTLSeconds = "changed", 9
	if sv.SignedURLs.KeyIDs[0] == "changed" || sv.Cache.Negative.NotFoundTTLSeconds == 9 {
		t.Error("the delivered service shares memory with the stored one")
	}
}

// ---- controller checks ----

func newEdgeFixture(t *testing.T, nodes int, have map[int][]apiv1.EdgeFeature) *rolloutFixture {
	f := newRolloutFixture(t, nodes)
	m := map[string][]apiv1.EdgeFeature{}
	for n, l := range have {
		m[vid(apiv1.PrefixNode, n)] = l
	}
	f.pub.opts.EdgeReports, f.pub.opts.BuiltFeatures = reports(m), apiv1.EdgeFeatureList
	for n := 1; n <= 2; n++ { // the keys of signedBy
		kid := vid(apiv1.PrefixStoredCredential, n)
		f.put(apiv1.ResourceStoredCredential, kid, apiv1.StoredCredential{Schema: apiv1.SchemaStoredCredential, ID: kid,
			Kind: apiv1.CredentialKindURLSigning, Name: "key " + strings.Repeat("i", n)})
	}
	return f
}

func (f *rolloutFixture) preview(d apiv1.ServiceDraft) apiv1.ServicePreview {
	f.t.Helper()
	pv, err := f.pub.PreviewDraft(f.ctx, d.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return pv
}

func find(pv apiv1.ServicePreview, reason string) *apiv1.ValidationProblem {
	for i := range pv.Problems {
		if pv.Problems[i].Details["reason"] == reason {
			return &pv.Problems[i]
		}
	}
	return nil
}

func wantRefusal(t *testing.T, err error, field, reason string) {
	t.Helper()
	var e *apiv1.Error
	if !errors.As(err, &e) || e.Code != apiv1.CodeFailedPrecondition || e.Field != field || e.Details["reason"] != reason {
		t.Errorf("want %s on %s, got %v", reason, field, err)
	}
}

// TestUnbuiltSettingsRefused: this build takes no setting it has no step
// for, on any way in; the preview shows it as an error.
func TestUnbuiltSettingsRefused(t *testing.T) {
	f := newRolloutFixture(t, 1)
	base := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	base.Cache = &apiv1.CachePolicy{DefaultTTLSeconds: 60}
	sv, err := f.pub.CreateService(f.ctx, f.owner, base)
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]func(r *apiv1.ServiceRequest){
		"signed_urls":            func(r *apiv1.ServiceRequest) { r.EdgeFeatures = signedBy(1) },
		"access.deny_ips":        func(r *apiv1.ServiceRequest) { r.EdgeFeatures = ipRules },
		"access.allow_countries": func(r *apiv1.ServiceRequest) { r.Access = &apiv1.AccessRules{AllowCountries: []string{"DE"}} },
		"compression":            func(r *apiv1.ServiceRequest) { r.Compression = &apiv1.Compression{Mode: apiv1.CompressionGzip} },
		"headers": func(r *apiv1.ServiceRequest) {
			r.Headers = &apiv1.HeaderRules{HeaderEdits: apiv1.HeaderEdits{Remove: []string{"X-A"}}}
		},
		"cors":           func(r *apiv1.ServiceRequest) { r.CORS = &apiv1.CORS{Origins: []string{"*"}} },
		"rate_limit":     func(r *apiv1.ServiceRequest) { r.RateLimit = &apiv1.RateLimit{Requests: 1, WindowSeconds: 1} },
		"access_log":     func(r *apiv1.ServiceRequest) { r.AccessLog = &apiv1.AccessLog{Enabled: true} },
		"cache.negative": func(r *apiv1.ServiceRequest) { r.Cache.Negative = &apiv1.NegativeCache{NotFoundTTLSeconds: 1} },
		"rules": func(r *apiv1.ServiceRequest) {
			r.Rules = []apiv1.PathRule{{Name: "r", Match: apiv1.PathMatch{Kind: apiv1.PathMatchExact, Path: "/a"}, Redirect: &apiv1.PathRedirect{To: "/b"}}}
		},
	}
	unbuilt := 0
	for field, edit := range all {
		r := base
		r.Cache = &apiv1.CachePolicy{DefaultTTLSeconds: 60}
		edit(&r)
		s := r.Service(sv.ID, 1)
		if len(f.pub.unbuiltProblems(&s)) == 0 {
			continue // built by now
		}
		unbuilt++
		_, err := f.pub.UpdateService(f.ctx, f.owner, sv.ID, 1, r)
		wantRefusal(t, err, field, "feature_not_built")
		r.Name, r.Domains = "new", []string{"new.example.test"}
		_, err = f.pub.CreateService(f.ctx, f.owner, r)
		wantRefusal(t, err, field, "feature_not_built")
		d := f.draft("", r)
		if p := find(f.preview(d), "feature_not_built"); p == nil || p.Severity != apiv1.SeverityError || p.Field != field {
			t.Errorf("%s: preview %+v", field, p)
		}
		_, err = f.pub.StartRollout(f.ctx, f.owner, d.ID, 1, apiv1.RolloutRequest{})
		wantRefusal(t, err, field, "feature_not_built")
	}
	if want := len(apiv1.EdgeFeatureList) - len(builtFeatures); unbuilt != want {
		t.Errorf("%d unbuilt settings refused, want %d", unbuilt, want)
	}
	off := base
	off.Compression = &apiv1.Compression{Mode: apiv1.CompressionOff}
	if _, err := f.pub.UpdateService(f.ctx, f.owner, sv.ID, 1, off); err != nil {
		t.Errorf("compression off needs no step: %v", err)
	}
}

func TestPreviewUnsupportedEdges(t *testing.T) {
	all := apiv1.EdgeFeatureList
	// Node 1 has everything, node 2 is an old build, node 3 was never heard from.
	f := newEdgeFixture(t, 3, map[int][]apiv1.EdgeFeature{1: all, 2: nil})
	spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	spec.EdgeFeatures = signedBy(1)
	spec.RateLimit = &apiv1.RateLimit{Requests: 1, WindowSeconds: 1}
	pv := f.preview(f.draft("", spec))
	var fields []string
	for _, p := range pv.Problems {
		if r := p.Details["reason"]; r == "signed_over_http" || r == "client_address" { // notes about these settings, not about servers
			continue
		}
		if p.Severity != apiv1.SeverityWarning || p.Details["reason"] != "unsupported" || !strings.Contains(p.Message, "nn") {
			t.Errorf("problem %+v", p)
		}
		fields = append(fields, p.Field)
	}
	if !pv.Valid || !slices.Equal(fields, []string{"signed_urls", "rate_limit"}) {
		t.Errorf("valid %v, fields %v", pv.Valid, fields)
	}
	if pv.Protection == nil || !slices.Equal(pv.Protection.Added, []string{"signed_urls"}) || pv.Protection.Removed != nil {
		t.Errorf("protection %+v", pv.Protection)
	}
	states := map[string]apiv1.TargetState{}
	for _, tg := range pv.Targets {
		states[tg.NodeID] = tg.After
	}
	if states[f.nodes[1]] != apiv1.TargetUnsupported || states[f.nodes[0]] != apiv1.TargetServing || states[f.nodes[2]] != apiv1.TargetServing {
		t.Errorf("targets %v", states)
	}
	// Only old edges: refused, in the preview and on a direct write.
	spec.Targets.NodeIDs = f.nodes[1:2]
	d := f.draft("", spec)
	if pv := f.preview(d); pv.Valid || find(pv, "unsupported").Severity != apiv1.SeverityError {
		t.Errorf("no edge can serve it, preview %+v", pv.Problems)
	}
	_, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, 1, apiv1.RolloutRequest{})
	wantRefusal(t, err, "signed_urls", "unsupported")
	_, err = f.pub.CreateService(f.ctx, f.owner, spec)
	wantRefusal(t, err, "signed_urls", "unsupported")

	// A plan in stages says that protection comes with the last stage.
	spec.Targets.NodeIDs = f.nodes[:1]
	d = f.draft("", spec)
	plan := func(stages ...apiv1.RolloutStage) apiv1.RolloutPlan {
		p, err := f.pub.PreviewRollout(f.ctx, d.ID, apiv1.RolloutRequest{Strategy: apiv1.RolloutStrategy{Stages: stages}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := plan(apiv1.RolloutStage{Percent: 50}, apiv1.RolloutStage{Percent: 100}); len(p.Warnings) != 1 {
		t.Errorf("staged plan warnings %v", p.Warnings)
	}
	if p := plan(); len(p.Warnings) != 0 {
		t.Errorf("plan warnings %v", p.Warnings)
	}
}

func TestPreviewCountryDatabase(t *testing.T) {
	f := newEdgeFixture(t, 2, nil)
	loaded := ""
	f.pub.opts.EdgeReports = func(string) (apiv1.EdgeReport, bool) {
		return apiv1.EdgeReport{Features: apiv1.EdgeFeatureList, GeoIPSHA256: loaded}, true
	}
	spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	spec.Access = &apiv1.AccessRules{DenyCountries: []string{"FR"}}
	if p := find(f.preview(f.draft("", spec)), "country_database_loading"); p == nil || p.Severity != apiv1.SeverityError || p.Field != "access.deny_countries" ||
		!strings.HasPrefix(p.Message, "2 servers are still loading") {
		t.Errorf("problem %+v", p)
	}
	_, err := f.pub.CreateService(f.ctx, f.owner, spec)
	wantRefusal(t, err, "access.deny_countries", "country_database_loading")
	loaded = strings.Repeat("a", 64)
	if _, err := f.pub.CreateService(f.ctx, f.owner, spec); err != nil {
		t.Error(err)
	}
}

// TestPreviewParents: protecting a folder tells which other service must
// refuse it and which servers cannot.
func TestPreviewParents(t *testing.T) {
	f := newEdgeFixture(t, 2, map[int][]apiv1.EdgeFeature{1: apiv1.EdgeFeatureList, 2: nil})
	root, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("root", []string{"www.example.test"}, f.nodes))
	if err != nil {
		t.Fatal(err)
	}
	spec := proxyRequest("private", []string{"www.example.test"}, f.nodes[:1])
	spec.PathPrefix, spec.EdgeFeatures = "/private/", signedBy(1)
	d := f.draft("", spec)
	p := find(f.preview(d), "parent_unsupported")
	if p == nil || p.Severity != apiv1.SeverityWarning || p.Details["service_id"] != root.ID || !strings.Contains(p.Message, `"root"`) ||
		!strings.Contains(p.Message, "/private/") || !strings.Contains(p.Message, "nn") {
		t.Errorf("problem %+v", p)
	}
	if _, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, 1, apiv1.RolloutRequest{}); err != nil {
		t.Fatal(err)
	}
	res, err := f.pub.ResolveService(f.ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tg := res.Targets[1]; res.Serving != 1 || tg.State != apiv1.TargetUnsupported || !slices.Equal(tg.Missing, []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}) {
		t.Errorf("parent placement %+v", res)
	}
	places, err := f.pub.NodePlacements(f.ctx, f.nodes[1])
	if err != nil || len(places) != 1 || places[0].State != apiv1.TargetUnsupported {
		t.Errorf("node placements %+v %v", places, err)
	}
	// Changing the protected service again adds nothing for the parent.
	next := spec
	next.EdgeFeatures = signedBy(2)
	if p := find(f.preview(f.draft(f.serviceID("private"), next)), "parent_unsupported"); p != nil {
		t.Errorf("repeated: %+v", p)
	}
}

func (f *rolloutFixture) serviceID(name string) string {
	f.t.Helper()
	l, err := f.pub.ListServices(f.ctx, "", 100)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, s := range l {
		if s.Name == name {
			return s.ID
		}
	}
	f.t.Fatalf("no service %s", name)
	return ""
}

func TestPreviewSameContent(t *testing.T) {
	f := newEdgeFixture(t, 1, map[int][]apiv1.EdgeFeature{1: apiv1.EdgeFeatureList})
	share := vid(apiv1.PrefixShare, 1)
	f.put(apiv1.ResourceShare, share, apiv1.Share{Schema: apiv1.SchemaShare, ID: share, Name: "media", Policy: apiv1.DefaultSharePolicy()})
	files := func(name, path string, feat apiv1.EdgeFeatures) apiv1.ServiceRequest {
		r := proxyRequest(name, []string{name + ".example.test"}, f.nodes)
		r.Origin, r.EdgeFeatures = apiv1.ServiceOrigin{ShareID: share, Path: path}, feat
		return r
	}
	if _, err := f.pub.CreateService(f.ctx, f.owner, files("open", "a/b", apiv1.EdgeFeatures{})); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{"": true, "a": true, "a/b": true, "a/b/c": true, "a/bc": false, "x": false} {
		if p := find(f.preview(f.draft("", files("signed", path, signedBy(1)))), "same_content"); (p != nil) != want {
			t.Errorf("signed service on %q: %+v", path, p)
		}
	}
	// The cache of a signed proxy service, copied into the open share.
	cached := proxyRequest("cached", []string{"cached.example.test"}, f.nodes)
	cached.EdgeFeatures = signedBy(1)
	cached.Cache = &apiv1.CachePolicy{DefaultTTLSeconds: 60, Share: &apiv1.CacheShare{ShareID: share}}
	if p := find(f.preview(f.draft("", cached)), "same_content"); p == nil || p.Field != "cache.share" {
		t.Errorf("cache.share: %+v", p)
	}
	// And the other way round.
	if _, err := f.pub.CreateService(f.ctx, f.owner, files("signed", "p", signedBy(1))); err != nil {
		t.Fatal(err)
	}
	if p := find(f.preview(f.draft("", files("late", "p/q", apiv1.EdgeFeatures{}))), "same_content"); p == nil || p.Field != "origin.path" {
		t.Errorf("unprotected service on protected files: %+v", p)
	}
}

func (f *rolloutFixture) eventsOf(typ string) []apiv1.Event {
	f.t.Helper()
	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: typ, Limit: 100})
	if err != nil {
		f.t.Fatal(err)
	}
	return evs
}

// TestUnprotectNeedsTheFlag: every way to take protection from a service is
// refused without AllowUnprotect and audited with it.
func TestUnprotectNeedsTheFlag(t *testing.T) {
	f := newEdgeFixture(t, 1, map[int][]apiv1.EdgeFeature{1: apiv1.EdgeFeatureList})
	spec := proxyRequest("private", []string{"www.example.test"}, f.nodes)
	spec.PathPrefix, spec.EdgeFeatures = "/private/", signedBy(1)
	spec.Access = &apiv1.AccessRules{DenyIPs: []string{"192.0.2.1", "192.0.2.2"}, AllowIPs: []string{"198.51.100.1"}}
	sv, err := f.pub.CreateService(f.ctx, f.owner, spec)
	if err != nil {
		t.Fatal(err)
	}
	put := func(edit func(r *apiv1.ServiceRequest), opts ...WriteOption) error {
		r := specOf(sv)
		r.EdgeFeatures = r.CloneFeatures()
		edit(&r)
		next, err := f.pub.UpdateService(f.ctx, f.owner, sv.ID, sv.Revision, r, opts...)
		if err == nil {
			sv = next
		}
		return err
	}
	// Allowed: other changes, one address less, another key.
	if err := put(func(r *apiv1.ServiceRequest) {
		r.Description, r.Access.DenyIPs, r.SignedURLs.KeyIDs = "x", r.Access.DenyIPs[:1], signedBy(2).SignedURLs.KeyIDs
	}); err != nil {
		t.Fatal(err)
	}
	for field, edit := range map[string]func(r *apiv1.ServiceRequest){
		"signed_urls":      func(r *apiv1.ServiceRequest) { r.SignedURLs = nil },
		"access":           func(r *apiv1.ServiceRequest) { r.Access = nil },
		"access.allow_ips": func(r *apiv1.ServiceRequest) { r.Access.AllowIPs = nil },
	} {
		wantRefusal(t, put(edit), field, "unprotect")
	}
	d := f.draft(sv.ID, func() apiv1.ServiceRequest { r := specOf(sv); r.SignedURLs = nil; return r }())
	// An allow list for everybody protects nothing; a wider one is said.
	all := func(r *apiv1.ServiceRequest) { r.Access.AllowIPs = []string{"0.0.0.0/1", "128.0.0.0/1"} }
	wantRefusal(t, put(all), "access.allow_ips", "unprotect")
	// With country rules the allow list would only list exceptions.
	wantRefusal(t, put(func(r *apiv1.ServiceRequest) { r.Access.DenyCountries = []string{"FR"} }), "access.allow_ips", "unprotect")
	wider := specOf(sv)
	wider.EdgeFeatures = wider.CloneFeatures()
	wider.Access.AllowIPs = []string{"198.51.100.0/31"}
	if p := find(f.preview(f.draft(sv.ID, wider)), apiv1.ReasonProtectionWeakened); p == nil || p.Severity != apiv1.SeverityWarning || p.Field != "access.allow_ips" || !strings.Contains(p.Message, "lets in 198.51.100.0") {
		t.Errorf("wider allow list: %+v", p)
	}
	pv := f.preview(d)
	if p := find(pv, "unprotect"); p == nil || p.Severity != apiv1.SeverityWarning || p.Field != "signed_urls" || !pv.Valid || !slices.Equal(pv.Protection.Removed, []string{"signed_urls"}) {
		t.Errorf("preview %+v %+v", p, pv.Protection)
	}
	_, err = f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{})
	wantRefusal(t, err, "signed_urls", "unprotect")
	if n := len(f.eventsOf("service.protection_removed")); n != 0 {
		t.Errorf("%d events for refused writes", n)
	}
	if err := put(func(r *apiv1.ServiceRequest) { r.Access.AllowIPs = nil }, AllowUnprotect); err != nil {
		t.Fatal(err)
	}
	evs := f.eventsOf("service.protection_removed")
	if len(evs) != 1 || evs[0].Subject.ID != sv.ID || !strings.Contains(string(evs[0].Data), "access.allow_ips") {
		t.Errorf("events %+v", evs)
	}
	ups := f.eventsOf("service.updated")
	if last := string(ups[len(ups)-1].Data); !strings.Contains(last, `"changed_fields":["access"]`) || !strings.Contains(last, `"removed":["access.allow_ips"]`) {
		t.Errorf("service.updated %s", last)
	}

	// Nobody else answers the path: it may be deleted or moved.
	if err := put(func(r *apiv1.ServiceRequest) { r.PathPrefix = "/members/" }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("root", []string{"www.example.test"}, f.nodes)); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, put(func(r *apiv1.ServiceRequest) { r.PathPrefix = "/elsewhere/" }), "path_prefix", "unprotect")
	wantRefusal(t, put(func(r *apiv1.ServiceRequest) { r.Domains = []string{"other.example.test"} }), "path_prefix", "unprotect")
	wantRefusal(t, f.pub.DeleteService(f.ctx, f.owner, sv.ID, sv.Revision), "path_prefix", "unprotect")
	if err := f.pub.DeleteService(f.ctx, f.owner, sv.ID, sv.Revision, AllowUnprotect); err != nil {
		t.Fatal(err)
	}
	if n := len(f.eventsOf("service.protection_removed")); n != 2 {
		t.Errorf("%d events after the deletion", n)
	}
}

func TestRollbackNeedsTheFlag(t *testing.T) {
	f := newEdgeFixture(t, 1, map[int][]apiv1.EdgeFeature{1: apiv1.EdgeFeatureList})
	plain := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	sv, err := f.pub.CreateService(f.ctx, f.owner, plain)
	if err != nil {
		t.Fatal(err)
	}
	next := plain
	next.EdgeFeatures = signedBy(1)
	d := f.draft(sv.ID, next)
	ro, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionRollback)
	wantRefusal(t, err, "signed_urls", "unprotect")
	if ro, err = f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionRollback, AllowUnprotect); err != nil || ro.State != apiv1.RolloutRolledBack {
		t.Errorf("%s %v", ro.State, err)
	}
	// Rolling back a removal adds protection and needs no flag.
	if _, err := f.pub.UpdateService(f.ctx, f.owner, sv.ID, 3, next); err != nil {
		t.Fatal(err)
	}
	d = f.draft(sv.ID, plain)
	if ro, err = f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{}, AllowUnprotect); err != nil {
		t.Fatal(err)
	}
	if _, err = f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionRollback); err != nil {
		t.Error(err)
	}
}

// TestRolloutShowsUnsupported: a server that does not get the service is
// neither applied nor failed, and does not hold the rollout.
func TestRolloutShowsUnsupported(t *testing.T) {
	f := newEdgeFixture(t, 3, map[int][]apiv1.EdgeFeature{1: apiv1.EdgeFeatureList, 2: nil, 3: apiv1.EdgeFeatureList})
	plain := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	sv, err := f.pub.CreateService(f.ctx, f.owner, plain)
	if err != nil {
		t.Fatal(err)
	}
	next := plain
	next.EdgeFeatures, next.Targets.NodeIDs = signedBy(1), f.nodes[:2] // node 3 leaves
	d := f.draft(sv.ID, next)
	if _, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{}); err != nil {
		t.Fatal(err)
	}
	f.acks.set(f.nodes[0], 2, 2, apiv1.ConnOnline, "")
	f.acks.set(f.nodes[1], 0, 0, apiv1.ConnOnline, "")
	f.acks.set(f.nodes[2], 0, 0, apiv1.ConnOnline, "")
	ro := f.rollout(sv.ID)
	st := map[string]apiv1.RolloutNodeStatus{}
	for _, n := range ro.Nodes {
		st[n.NodeID] = n.Status
	}
	if st[f.nodes[0]] != apiv1.NodeApplied || st[f.nodes[1]] != apiv1.NodeUnsupported || st[f.nodes[2]] != apiv1.NodeApplied ||
		ro.Progress.Applied != 2 || ro.Progress.Unsupported != 1 {
		t.Errorf("nodes %v, progress %+v", st, ro.Progress)
	}
	f.step()
	if ro = f.rollout(sv.ID); ro.State != apiv1.RolloutCompleted {
		t.Errorf("rollout %s: %s", ro.State, ro.Message)
	}
}

func TestDraftKeepsUnknownFields(t *testing.T) {
	f := newRolloutFixture(t, 1)
	spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	d, err := f.pub.CreateDraft(context.Background(), f.owner, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, Spec: &spec, UnknownFields: []string{"spec.colour"}})
	if err != nil {
		t.Fatal(err)
	}
	pv := f.preview(d)
	if p := find(pv, "unknown_field"); p == nil || p.Severity != apiv1.SeverityWarning || p.Field != "spec.colour" || !pv.Valid {
		t.Errorf("preview %+v", pv.Problems)
	}
	if d, err = f.pub.UpdateDraft(f.ctx, f.owner, d.ID, d.Revision, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, Spec: &spec}); err != nil || d.UnknownFields != nil {
		t.Errorf("after a clean write: %v %v", d.UnknownFields, err)
	}
}

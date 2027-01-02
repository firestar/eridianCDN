package v1

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	v46 "eridian/api/v1/testdata/v46"
)

func intp(n int) *int { return &n }

// allFeatures sets every edge feature setting.
func allFeatures() EdgeFeatures {
	return EdgeFeatures{
		Compression: &Compression{Mode: CompressionGzipBr},
		Headers: &HeaderRules{OriginSecurity: OriginSecurityPass, HSTS: &HSTS{MaxAgeSeconds: intp(86400), IncludeSubdomains: true},
			HeaderEdits: HeaderEdits{Set: []HeaderValue{{"Cache-Control", "public, max-age=300"}}, Remove: []string{"X-Robots-Tag"}}},
		CORS:       &CORS{Origins: []string{"https://app.example.com"}, AllowHeaders: []string{"Range"}, ExposeHeaders: []string{"Content-Range"}, MaxAgeSeconds: intp(600)},
		SignedURLs: &SignedURLs{KeyIDs: []string{fixedID(PrefixStoredCredential, 1), fixedID(PrefixStoredCredential, 2)}, MaxLifetimeSeconds: 604800},
		Access: &AccessRules{DenyIPs: []string{"203.0.113.0/24"}, AllowIPs: []string{"198.51.100.7"}, AllowCountries: []string{"DE", "AT"},
			UnknownCountry: UnknownCountryDeny},
		RateLimit: &RateLimit{Requests: 600, WindowSeconds: 60},
		Rules: []PathRule{
			{Name: "old-docs", Match: PathMatch{PathMatchPrefix, "/docs/v1/"}, Redirect: &PathRedirect{To: "/docs/v2/", Status: 308, KeepRest: true, KeepQuery: true}},
			{Name: "assets", Match: PathMatch{PathMatchSuffix, ".js"}, Cache: &PathCache{Mode: PathCacheTTL, TTLSeconds: 86400},
				Headers: &HeaderEdits{Set: []HeaderValue{{"X-Asset", "1"}}, Remove: []string{"X-Old"}}}},
		AccessLog: &AccessLog{Enabled: true, ClientIP: LogClientIPTruncated, RetentionDays: 7, MaxTotalBytes: 256 << 20},
	}
}

func featureRequest(f EdgeFeatures) ServiceRequest {
	return ServiceRequest{Schema: SchemaServiceRequest, Name: "media", Domains: []string{"media.example.test"}, Listeners: []ListenerKind{ListenerHTTP, ListenerHTTPS},
		Origin:       ServiceOrigin{Kind: OriginProxy, Endpoints: []OriginEndpoint{{Name: "main", Kind: EndpointUpstream, URL: "https://origin.example.test"}}},
		Targets:      ServiceTargets{SiteIDs: []string{fixedID(PrefixSite, 1)}},
		Cache:        &CachePolicy{DefaultTTLSeconds: 60, Negative: &NegativeCache{NotFoundTTLSeconds: 30, RedirectTTLSeconds: 300}},
		EdgeFeatures: f}
}

func TestEdgeFeatureGolden(t *testing.T) {
	r := featureRequest(allFeatures())
	s := r.Service(fixedID(PrefixService, 1), 3)
	checkGolden(t, "service_edge_features.json", SchemaService, &s, func() any { return &Service{} })
	// guarded_prefixes is no setting; site_delivery comes from delivery, not
	// from the edge features (contract v51).
	if got := UsedEdgeFeatures(&s.EdgeFeatures, s.Cache); len(got) != len(EdgeFeatureList)-2 {
		t.Errorf("used features %v", got)
	}
	if got := s.Protections(); !slices.Equal(got, []EdgeFeature{FeatureSignedURLs, FeatureAccessRules, FeatureCountryRules}) {
		t.Errorf("protections %v", got)
	}
}

// everySet fails when a field reachable from v is zero, so allFeatures
// cannot miss a field added later.
func everySet(t *testing.T, v reflect.Value, path string) {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			t.Errorf("%s is not set in allFeatures", path)
			return
		}
		everySet(t, v.Elem(), path)
	case reflect.Struct:
		for i := range v.NumField() {
			everySet(t, v.Field(i), path+"."+v.Type().Field(i).Name)
		}
	case reflect.Slice:
		if v.Len() == 0 {
			t.Errorf("%s is not set in allFeatures", path)
		}
	default:
		if v.IsZero() {
			t.Errorf("%s is not set in allFeatures", path)
		}
	}
}

// pointers collects the addresses v refers to.
func pointers(v reflect.Value, out map[uintptr]string, path string) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			out[v.Pointer()] = path
			pointers(v.Elem(), out, path)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			pointers(v.Field(i), out, path+"."+v.Type().Field(i).Name)
		}
	case reflect.Slice:
		if v.Len() > 0 {
			out[v.Pointer()] = path
			for i := range v.Len() {
				pointers(v.Index(i), out, path)
			}
		}
	}
}

func TestCloneFeaturesCopiesEverything(t *testing.T) {
	f := allFeatures()
	v := reflect.ValueOf(f)
	for i := range v.NumField() {
		if name := v.Type().Field(i).Name; name != "Rules" { // a rule cannot have every action; TestEdgeFeatureGolden has both kinds
			if name == "Access" {
				a := *f.Access
				a.DenyCountries = []string{"FR"}
				everySet(t, reflect.ValueOf(a), "Access")
				continue
			}
			everySet(t, v.Field(i), name)
		}
	}
	c := f.CloneFeatures()
	if !reflect.DeepEqual(f, c) {
		t.Fatalf("clone differs:\n%+v\n%+v", f, c)
	}
	a, b := map[uintptr]string{}, map[uintptr]string{}
	pointers(reflect.ValueOf(f), a, "")
	pointers(reflect.ValueOf(c), b, "")
	for p, path := range b {
		if _, shared := a[p]; shared {
			t.Errorf("clone shares memory at %s", path)
		}
	}
}

func TestEdgeFeatureNormalization(t *testing.T) {
	var r ServiceRequest
	if err := json.Unmarshal([]byte(`{"compression":{},"headers":{"set":[]},"access":{"deny_ips":[]},"rules":[],"access_log":{},"cache":{"default_ttl_seconds":1,"negative":{}}}`), &r); err != nil {
		t.Fatal(err)
	}
	s := r.Service("x", 1)
	if !s.EdgeFeatures.empty() || s.Cache.Negative != nil {
		t.Errorf("empty objects are stored: %+v %+v", s.EdgeFeatures, s.Cache.Negative)
	}
	r = ServiceRequest{}
	if err := json.Unmarshal([]byte(`{"headers":{"hsts":{"max_age_seconds":0},"set":[{"name":"x-frame-options","value":"DENY"}]},
		"cors":{"origins":["*"],"allow_headers":["range"]},"signed_urls":{"key_ids":["k"]},
		"access":{"deny_ips":["203.0.113.9/24","::ffff:198.51.100.1","2001:DB8::/32","192.0.2.1/32"],"deny_countries":["de"]},
		"rules":[{"name":"r","match":{"kind":"exact","path":"/a"},"redirect":{"to":"/b"}}],"access_log":{"enabled":true}}`), &r); err != nil {
		t.Fatal(err)
	}
	s = r.Service("x", 1)
	b, _ := json.Marshal(s.EdgeFeatures)
	want := `{"headers":{"origin_security":"drop","hsts":{"max_age_seconds":0},"set":[{"name":"X-Frame-Options","value":"DENY"}]},` +
		`"cors":{"origins":["*"],"allow_headers":["Range"],"max_age_seconds":600},"signed_urls":{"key_ids":["k"],"max_lifetime_seconds":604800},` +
		`"access":{"deny_ips":["203.0.113.0/24","198.51.100.1","2001:db8::/32","192.0.2.1"],"deny_countries":["DE"],"unknown_country":"allow"},` +
		`"rules":[{"name":"r","match":{"kind":"exact","path":"/a"},"redirect":{"to":"/b","status":308}}],` +
		`"access_log":{"enabled":true,"client_ip":"truncated","retention_days":7,"max_total_bytes":268435456}}`
	if string(b) != want {
		t.Errorf("normalized\n got %s\nwant %s", b, want)
	}
	if r.Headers.Set[0].Name != "x-frame-options" {
		t.Error("normalizing changed the request")
	}
}

func TestEdgeFeatureValidation(t *testing.T) {
	ok := func(r ServiceRequest) {
		t.Helper()
		if err := r.Validate(); err != nil {
			t.Errorf("refused: %v", err)
		}
	}
	ok(featureRequest(allFeatures()))
	ok(featureRequest(EdgeFeatures{CORS: &CORS{Origins: []string{"*"}}}))
	ok(featureRequest(EdgeFeatures{CORS: &CORS{Origins: []string{"http://localhost:3000", "https://[2001:db8::1]:8443", "capacitor://localhost"}, MaxAgeSeconds: intp(0)}}))
	ok(featureRequest(EdgeFeatures{Rules: []PathRule{{Name: "x", Match: PathMatch{PathMatchPrefix, "/old/"},
		Redirect: &PathRedirect{To: "https://www.example.com/new/", Status: 301, KeepRest: true}}}}))

	type edit func(r *ServiceRequest)
	rule := func(fn func(x *PathRule)) edit {
		return func(r *ServiceRequest) { fn(&r.Rules[0]) }
	}
	for _, c := range []struct {
		field string
		edit  edit
	}{
		{"compression.mode", func(r *ServiceRequest) { r.Compression.Mode = "zstd" }},
		{"headers.origin_security", func(r *ServiceRequest) { r.Headers.OriginSecurity = "keep" }},
		{"headers.origin_security", func(r *ServiceRequest) {
			r.Origin, r.Cache, r.Rules = ServiceOrigin{ShareID: fixedID(PrefixShare, 1)}, nil, nil
		}},
		{"headers.hsts.max_age_seconds", func(r *ServiceRequest) { r.Headers.HSTS.MaxAgeSeconds = nil }},
		{"headers.hsts.max_age_seconds", func(r *ServiceRequest) { r.Headers.HSTS.MaxAgeSeconds = intp(MaxHSTSMaxAge + 1) }},
		{"headers.hsts", func(r *ServiceRequest) { r.Listeners = []ListenerKind{ListenerHTTP} }},
		{"headers.set[0].name", func(r *ServiceRequest) { r.Headers.Set[0].Name = "strict-transport-security" }},
		{"headers.set[0].name", func(r *ServiceRequest) { r.Headers.Set[0].Name = "Access-Control-Allow-Origin" }},
		{"headers.set[0].name", func(r *ServiceRequest) { r.Headers.Set[0].Name = "X-Eridian-Site" }},
		{"headers.set[0].name", func(r *ServiceRequest) { r.Headers.Set[0].Name = "bad name" }},
		{"headers.set[1].name", func(r *ServiceRequest) {
			r.Headers.Set = append(r.Headers.Set, HeaderValue{"cache-control", "x"})
		}},
		{"headers.set[0].value", func(r *ServiceRequest) { r.Headers.Set[0].Value = "a\r\nSet-Cookie: x" }},
		{"headers.set[0].value", func(r *ServiceRequest) { r.Headers.Set[0].Value = "" }},
		{"headers.set", func(r *ServiceRequest) { r.Headers.Set = make([]HeaderValue, MaxHeaderEdits+1) }},
		{"headers.remove[0]", func(r *ServiceRequest) { r.Headers.Remove[0] = "x-content-type-options" }},
		{"headers.remove[0]", func(r *ServiceRequest) { r.Headers.Remove[0] = "ETag" }},
		{"cors.origins", func(r *ServiceRequest) { r.CORS.Origins = nil }},
		{"cors.origins", func(r *ServiceRequest) { r.CORS = &CORS{} }},
		{"cors.origins[1]", func(r *ServiceRequest) { r.CORS.Origins = []string{"https://a.example", "*"} }},
		{"cors.origins[0]", func(r *ServiceRequest) { r.CORS.Origins = []string{"null"} }},
		{"cors.origins[0]", func(r *ServiceRequest) { r.CORS.Origins = []string{"https://A.example"} }},
		{"cors.origins[0]", func(r *ServiceRequest) { r.CORS.Origins = []string{"https://a.example/"} }},
		{"cors.origins[0]", func(r *ServiceRequest) { r.CORS.Origins = []string{"https://*.example"} }},
		{"cors.origins[0]", func(r *ServiceRequest) { r.CORS.Origins = []string{"https://a.example:443"} }},
		{"cors.origins[0]", func(r *ServiceRequest) { r.CORS.Origins = []string{"a.example"} }},
		{"cors.allow_headers[0]", func(r *ServiceRequest) { r.CORS.AllowHeaders = []string{"*"} }},
		{"cors.max_age_seconds", func(r *ServiceRequest) { r.CORS.MaxAgeSeconds = intp(-1) }},
		{"signed_urls.key_ids", func(r *ServiceRequest) { r.SignedURLs = &SignedURLs{} }},
		{"signed_urls.key_ids", func(r *ServiceRequest) {
			r.SignedURLs.KeyIDs = append(r.SignedURLs.KeyIDs, fixedID(PrefixStoredCredential, 3))
		}},
		{"signed_urls.key_ids[0]", func(r *ServiceRequest) { r.SignedURLs.KeyIDs[0] = "key" }},
		{"signed_urls.max_lifetime_seconds", func(r *ServiceRequest) { r.SignedURLs.MaxLifetimeSeconds = 59 }},
		{"access.deny_ips[0]", func(r *ServiceRequest) { r.Access.DenyIPs[0] = "0.0.0.0/0" }},
		{"access.deny_ips[0]", func(r *ServiceRequest) { r.Access.DenyIPs[0] = "203.0.113" }},
		{"access.deny_ips[0]", func(r *ServiceRequest) { r.Access.DenyIPs[0] = "fe80::1%eth0" }},
		{"access.deny_ips[0]", func(r *ServiceRequest) { r.Access.DenyIPs[0] = "::ffff:0:0/90" }},
		{"access.deny_ips[1]", func(r *ServiceRequest) { r.Access.DenyIPs = append(r.Access.DenyIPs, "203.0.113.77/24") }},
		{"access.deny_ips", func(r *ServiceRequest) { r.Access.DenyIPs = make([]string, MaxAccessEntries+1) }},
		{"access.allow_countries[0]", func(r *ServiceRequest) { r.Access.AllowCountries[0] = "UK" }},
		{"access.allow_countries[2]", func(r *ServiceRequest) { r.Access.AllowCountries = append(r.Access.AllowCountries, "de") }},
		{"access.deny_countries", func(r *ServiceRequest) { r.Access.DenyCountries = []string{"FR"} }},
		{"access.unknown_country", func(r *ServiceRequest) { r.Access.UnknownCountry = "maybe" }},
		{"access.unknown_country", func(r *ServiceRequest) { r.Access = &AccessRules{UnknownCountry: UnknownCountryDeny} }},
		{"rate_limit.requests", func(r *ServiceRequest) { r.RateLimit = &RateLimit{} }},
		{"rate_limit.window_seconds", func(r *ServiceRequest) { r.RateLimit.WindowSeconds = 30 }},
		{"rules", func(r *ServiceRequest) { r.Rules = make([]PathRule, MaxPathRules+1) }},
		{"rules[0].name", rule(func(x *PathRule) { x.Name = "" })},
		{"rules[1].name", rule(func(x *PathRule) { x.Name = "assets" })},
		{"rules[0].match.kind", rule(func(x *PathRule) { x.Match.Kind = "regex" })},
		{"rules[0].match.path", rule(func(x *PathRule) { x.Match.Path = "docs" })},
		{"rules[0]", rule(func(x *PathRule) { x.Redirect = nil })},
		{"rules[0].redirect", rule(func(x *PathRule) { x.Cache = &PathCache{Mode: PathCacheBypass} })},
		{"rules[0].redirect.status", rule(func(x *PathRule) { x.Redirect.Status = 303 })},
		{"rules[0].redirect.keep_rest", rule(func(x *PathRule) { x.Match.Kind = PathMatchExact })},
		{"rules[0].redirect.to", rule(func(x *PathRule) { x.Redirect.To = "//evil.example" })},
		{"rules[0].redirect.to", rule(func(x *PathRule) { x.Redirect.To = `/\evil.example` })},
		{"rules[0].redirect.to", rule(func(x *PathRule) { x.Redirect.To = "https://user@evil.example/" })},
		{"rules[0].redirect.to", rule(func(x *PathRule) { x.Redirect.To = "javascript:alert(1)" })},
		{"rules[0].redirect.to", rule(func(x *PathRule) { x.Redirect.To = "/docs/v1/new/" })},
		{"rules[0].redirect.to", rule(func(x *PathRule) { x.Redirect.To = "/docs/%76%31/new/" })},
		{"rules[0].redirect.to", rule(func(x *PathRule) { x.Redirect.To = "/x?a=1" })},
		{"rules[1].cache", func(r *ServiceRequest) { r.Cache = nil }},
		{"rules[1].cache.mode", func(r *ServiceRequest) { r.Rules[1].Cache.Mode = "never" }},
		{"rules[1].cache.ttl_seconds", func(r *ServiceRequest) { r.Rules[1].Cache.TTLSeconds = 0 }},
		{"rules[1].cache.ttl_seconds", func(r *ServiceRequest) { r.Cache.MaxTTLSeconds = 3600 }},
		{"rules[1].headers.set[0].name", func(r *ServiceRequest) { r.Rules[1].Headers.Set[0].Name = "Vary" }},
		{"access_log.client_ip", func(r *ServiceRequest) { r.AccessLog.ClientIP = "hashed" }},
		{"access_log.retention_days", func(r *ServiceRequest) { r.AccessLog.RetentionDays = 91 }},
		{"access_log.max_total_bytes", func(r *ServiceRequest) { r.AccessLog.MaxTotalBytes = 1 << 20 }},
		{"cache.negative.not_found_ttl_seconds", func(r *ServiceRequest) { r.Cache.Negative.NotFoundTTLSeconds = 3601 }},
		{"cache.negative.redirect_ttl_seconds", func(r *ServiceRequest) { r.Cache.Negative.RedirectTTLSeconds = -1 }},
		{"rules", func(r *ServiceRequest) { // more than 64 KiB in all
			r.Rules = nil
			for i := range 40 {
				r.Rules = append(r.Rules, PathRule{Name: string(rune('a'+i%26)) + string(rune('a'+i/26)), Match: PathMatch{PathMatchSuffix, ".x"},
					Headers: &HeaderEdits{Set: []HeaderValue{{"X-A", strings.Repeat("a", 2000)}}}})
			}
		}},
	} {
		r := featureRequest(allFeatures())
		c.edit(&r)
		err := r.Validate()
		var e *Error
		if !errors.As(err, &e) || e.Code != CodeInvalidArgument || e.Field != c.field {
			t.Errorf("want an error on %s, got %v", c.field, err)
		}
	}
	if n := len(strings.Fields(countryCodes)); n != 250 { // 249 of ISO 3166-1 and XK
		t.Errorf("%d country codes", n)
	}
	for _, bad := range []string{"", "D", "DEU", "de", " D", "D "} {
		if ValidCountry(bad) {
			t.Errorf("country %q accepted", bad)
		}
	}
}

// ---- wire form ----

func featureSnapshot() ClusterSnapshot {
	n := sampleNode()
	n.Roles = []Role{RoleAgent, RoleEdge}
	n.Membership, n.Delivery = MembershipApproved, DeliveryActive
	node := func(i int, name, prefix string, f EdgeFeatures) NodeService {
		return NodeService{ServiceID: fixedID(PrefixService, byte(i)), Name: name, Revision: 1, Domains: []string{"www.example.test"}, PathPrefix: prefix,
			Listeners: []ListenerKind{ListenerHTTP}, PolicyTTLSeconds: 300, OriginKind: OriginProxy,
			Endpoints: []OriginEndpoint{{Name: "main", Kind: EndpointUpstream, URL: "https://origin.example.test", TimeoutSeconds: 5}}, EdgeFeatures: f}
	}
	parent := node(1, "www", "/", EdgeFeatures{})
	parent.GuardedPrefixes, parent.Requires = []string{"/private/", "/internal/"}, []EdgeFeature{FeatureGuardedPrefixes}
	plain := node(2, "plain", "/plain/", EdgeFeatures{Compression: &Compression{Mode: CompressionGzip}, RateLimit: &RateLimit{Requests: 1, WindowSeconds: 1}})
	signed := node(3, "signed", "/private/", EdgeFeatures{SignedURLs: allFeatures().SignedURLs})
	signed.Requires = []EdgeFeature{FeatureSignedURLs}
	// A controller that forgot Requires must not leak the service either.
	forgot := node(4, "ips", "/internal/", EdgeFeatures{Access: &AccessRules{DenyIPs: []string{"192.0.2.1"}}})
	other := node(5, "other", "/other/", EdgeFeatures{})
	return ClusterSnapshot{Schema: SchemaClusterSnapshot, NodeID: n.ID, Revision: 4, GeneratedAt: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC), Node: *n, Groups: []Group{},
		Services: []NodeService{parent, plain, signed, forgot, other}, URLKeys: []NodeURLKey{{ID: fixedID(PrefixStoredCredential, 1), Revision: 2}}}
}

func TestSnapshotWireSplit(t *testing.T) {
	snap := featureSnapshot()
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Services []NodeService `json:"services"`
		Guarded  []NodeService `json:"guarded_services"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	names := func(l []NodeService) (out []string) {
		for _, s := range l {
			out = append(out, s.Name)
		}
		return out
	}
	if a, g := names(wire.Services), names(wire.Guarded); !slices.Equal(a, []string{"plain", "other"}) || !slices.Equal(g, []string{"www", "signed", "ips"}) {
		t.Fatalf("services %v, guarded %v", a, g)
	}
	if len(snap.Services) != 5 || snap.GuardedServices != nil {
		t.Fatal("marshalling changed the snapshot")
	}
	// Both ways in: Decode (validates) and as part of a control response.
	var back ClusterSnapshot
	if err := Decode(b, SchemaClusterSnapshot, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, snap) {
		t.Fatalf("round trip:\n got %+v\nwant %+v", back, snap)
	}
	rb, _ := json.Marshal(ControlResponse{Schema: SchemaControl, NodeID: snap.NodeID, ControllerBoot: "boot-0001", Revision: 4, Snapshot: &snap,
		HeartbeatSeconds: 1, StaleAfterSeconds: 2})
	var resp ControlResponse
	if err := Decode(rb, SchemaControl, &resp); err != nil || !reflect.DeepEqual(*resp.Snapshot, snap) {
		t.Fatalf("control response: %v", err)
	}
	// Validation covers the guarded services, and only the wire has them apart.
	broken := featureSnapshot()
	broken.Services[2].PathPrefix = "private"
	bb, _ := json.Marshal(broken)
	if err := Decode(bb, SchemaClusterSnapshot, &back); err == nil || !strings.Contains(err.Error(), "path_prefix") {
		t.Errorf("invalid guarded service accepted: %v", err)
	}
	snap.GuardedServices = snap.Services[:1]
	if snap.Validate() == nil {
		t.Error("guarded_services accepted in memory")
	}
}

// TestV46ReadsNoProtectedService: the decoder of release 1.1.14 reads a v47
// snapshot, sent to it or left on its disk, without an error and sees
// neither a protected service nor the parent of one.
func TestV46ReadsNoProtectedService(t *testing.T) {
	snap := featureSnapshot()
	indented, _ := json.MarshalIndent(snap, "", "  ") // as agents store it
	resp, _ := json.Marshal(ControlResponse{Schema: SchemaControl, NodeID: snap.NodeID, ControllerBoot: "boot-0001", Revision: 4, Snapshot: &snap,
		HeartbeatSeconds: 1, StaleAfterSeconds: 2})
	var stored v46.ClusterSnapshot
	if err := v46.Decode(indented, SchemaClusterSnapshot, &stored); err != nil {
		t.Fatalf("stored snapshot: %v", err)
	}
	var sent v46.ControlResponse
	if err := v46.Decode(resp, SchemaControl, &sent); err != nil {
		t.Fatalf("control response: %v", err)
	}
	for what, s := range map[string]v46.ClusterSnapshot{"stored": stored, "sent": *sent.Snapshot} {
		var names []string
		for _, sv := range s.Services {
			names = append(names, sv.Name)
		}
		if !slices.Equal(names, []string{"plain", "other"}) {
			t.Errorf("%s snapshot: release 1.1.14 sees %v", what, names)
		}
	}
	// And the old controller accepts a v47 heartbeat.
	hb := *sampleHeartbeat()
	hb.Edge = &EdgeReport{Features: EdgeFeatureList, GeoIPSHA256: strings.Repeat("a", 64), LogDropped: 3}
	if err := hb.Validate(); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(hb)
	var old v46.Heartbeat
	if err := v46.Decode(b, SchemaHeartbeat, &old); err != nil {
		t.Errorf("release 1.1.14 refuses a v47 heartbeat: %v", err)
	}
}

func TestEdgeReportValidation(t *testing.T) {
	for _, c := range []struct {
		field string
		rep   EdgeReport
	}{
		{"", EdgeReport{Features: []EdgeFeature{"a_future_feature"}}},
		{"edge.features[0]", EdgeReport{Features: []EdgeFeature{"No Such"}}},
		{"edge.features[1]", EdgeReport{Features: []EdgeFeature{"cors", "cors"}}},
		{"edge.features", EdgeReport{Features: make([]EdgeFeature, maxFeatureNames+1)}},
		{"edge.geoip_sha256", EdgeReport{GeoIPSHA256: "xyz"}},
	} {
		hb := *sampleHeartbeat()
		hb.Edge = &c.rep
		err := hb.Validate()
		var e *Error
		if errors.As(err, &e); c.field == "" && err != nil || c.field != "" && (e == nil || e.Field != c.field) {
			t.Errorf("want field %q, got %v", c.field, err)
		}
	}
}

// ---- unknown fields ----

func TestUnknownFields(t *testing.T) {
	body := `{"schema":"eridian.service_request/v1","Name":"x","deny_ips":["1.2.3.4"],"origin":{"kind":"proxy","endpoints":[{"name":"a"},{"nme":"b"}]},
		"access":{"DENY_IPS":[],"deny_ip":[]},"headers":{"set":[{"name":"a","val":"b"}],"hsts":{"preload":true}},
		"rules":[{"match":{"regex":"x"}}],"cache":{"negative":{"ttl":1}},"tls":null}`
	got := UnknownFields([]byte(body), &ServiceRequest{})
	want := []string{"access.deny_ip", "cache.negative.ttl", "deny_ips", "headers.hsts.preload", "headers.set[0].val", "origin.endpoints[1].nme", "rules[0].match.regex"}
	if !slices.Equal(got, want) {
		t.Errorf("unknown fields\n got %v\nwant %v", got, want)
	}
	if got := UnknownFields([]byte(`{"service_id":"x","spec":{"redirects":[]}}`), &ServiceDraftRequest{}); !slices.Equal(got, []string{"spec.redirects"}) {
		t.Errorf("draft: %v", got)
	}
	b, _ := json.Marshal(featureRequest(allFeatures()))
	if got := UnknownFields(b, &ServiceRequest{}); len(got) != 0 {
		t.Errorf("known fields reported: %v", got)
	}
	var many strings.Builder
	many.WriteString("{")
	for i := range 500 {
		if i > 0 {
			many.WriteString(",")
		}
		many.WriteString(`"x` + strings.Repeat("y", i) + `":1`)
	}
	many.WriteString("}")
	l := UnknownFields([]byte(many.String()), &ServiceRequest{})
	if len(l) != MaxUnknownFields+1 || l[MaxUnknownFields] != "..." {
		t.Errorf("%d entries", len(l))
	}
	for _, f := range l {
		if len(f) > maxUnknownFieldPath+3 {
			t.Errorf("path of %d bytes", len(f))
		}
	}
}

func TestCheckMisnamed(t *testing.T) {
	for name, right := range misnamedFields {
		for _, prefix := range []string{"", "spec."} {
			var e *Error
			if err := CheckMisnamed([]string{"other", prefix + name}, prefix); !errors.As(err, &e) || e.Field != prefix+name || e.Details["use"] != prefix+right {
				t.Errorf("%s%s: %v", prefix, name, err)
			}
		}
		if _, ok := jsonFields(reflect.TypeFor[ServiceRequest]())[name]; ok {
			t.Errorf("%s is a real field", name)
		}
	}
	if err := CheckMisnamed([]string{"origin.redirects", "Deny_IP"}, ""); err != nil {
		t.Error(err)
	}
	if CheckMisnamed([]string{"Deny_IPs"}, "") == nil {
		t.Error("letter case hides a wrong name")
	}
}

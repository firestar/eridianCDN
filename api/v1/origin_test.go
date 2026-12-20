package v1

import (
	"net/netip"
	"strings"
	"testing"
)

func sampleProxyService() *Service {
	req := ServiceRequest{Schema: SchemaServiceRequest, Name: "media", Domains: []string{"media.example.com"},
		PathPrefix: "/v/", Listeners: []ListenerKind{ListenerHTTPS},
		Origin: ServiceOrigin{Kind: OriginProxy, Endpoints: []OriginEndpoint{
			{Name: "primary", Kind: EndpointUpstream, URL: "https://origin.example.com/media/", HostHeader: "origin.example.com"},
			{Name: "archive", Kind: EndpointObject, URL: "https://s3.eu-west-1.amazonaws.com", Bucket: "media-archive",
				Region: "eu-west-1", KeyPrefix: "v1", CredentialRef: "archive-ro"},
		}, HealthCheck: &OriginHealthCheck{Path: "healthz"}},
		Targets: ServiceTargets{SiteIDs: []string{fixedID(PrefixSite, 2)}},
		Cache: &CachePolicy{DefaultTTLSeconds: 300, StaleWhileRevalidateSeconds: 60, StaleIfErrorSeconds: 3600,
			Query: CacheQueryAllowlist, QueryParams: []string{"w", "h"}, KeyHeaders: []string{"accept-language"}},
		PolicyTTLSeconds: 600}
	s := req.Service(fixedID(PrefixService, 8), 3)
	return &s
}

func sampleServiceCache() *ServiceCache {
	return &ServiceCache{Schema: SchemaServiceCache, ServiceID: fixedID(PrefixService, 8), Seq: 5, Floor: 3, Revision: 5,
		Purges: []CachePurge{
			{Schema: SchemaCachePurge, ServiceID: fixedID(PrefixService, 8), Seq: 4, Paths: []string{"/v/a.mp4"}, CreatedAt: t0,
				Actor: Actor{Kind: ActorUser, ID: fixedID(PrefixUser, 1)}},
			{Schema: SchemaCachePurge, ServiceID: fixedID(PrefixService, 8), Seq: 5, Prefixes: []string{"/v/thumbs/"}, CreatedAt: t0,
				Actor: Actor{Kind: ActorUser, ID: fixedID(PrefixUser, 1)}},
		}}
}

func TestOriginGolden(t *testing.T) {
	for _, c := range []struct {
		file, schema string
		doc          any
		fresh        func() any
	}{
		{"service_proxy.json", SchemaService, sampleProxyService(), func() any { return &Service{} }},
		{"service_cache.json", SchemaServiceCache, sampleServiceCache(), func() any { return &ServiceCache{} }},
		{"cache_purge_request.json", SchemaCachePurgeRequest, &CachePurgeRequest{Schema: SchemaCachePurgeRequest,
			Paths: []string{"/v/a.mp4"}, Prefixes: []string{"/v/thumbs/"}}, func() any { return &CachePurgeRequest{} }},
		{"cache_purge_preview.json", SchemaCachePurgePreview, &CachePurgePreview{Schema: SchemaCachePurgePreview,
			ServiceID: fixedID(PrefixService, 8), ServiceName: "media", Domains: []string{"media.example.com"}, Applies: true,
			Scope: PurgeScopePrefixes, Prefixes: []string{"/v/thumbs/"}, CurrentSeq: 5, NextSeq: 6,
			Summary: []string{"invalidates every entry under 1 path prefix on every edge serving media.example.com"}},
			func() any { return &CachePurgePreview{} }},
	} {
		t.Run(c.file, func(t *testing.T) { checkGolden(t, c.file, c.schema, c.doc, c.fresh) })
	}
}

func TestProxyServiceNormalization(t *testing.T) {
	s := sampleProxyService()
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	e := s.Origin.Endpoints
	if e[0].URL != "https://origin.example.com/media" || e[0].TimeoutSeconds != DefaultEndpointTimeout || e[1].Region != "eu-west-1" {
		t.Fatalf("endpoints not normalized: %+v", e)
	}
	if h := s.Origin.HealthCheck; h.IntervalSeconds != DefaultHealthInterval || h.UnhealthyThreshold != DefaultUnhealthyThreshold {
		t.Fatalf("health check defaults: %+v", h)
	}
	if c := s.Cache; c.MaxTTLSeconds != MaxCacheTTL || c.MaxObjectBytes != DefaultMaxObjectBytes || c.KeyHeaders[0] != "Accept-Language" {
		t.Fatalf("cache defaults: %+v", c)
	}
}

func TestProxyServiceValidation(t *testing.T) {
	bad := map[string]struct {
		mod   func(s *Service)
		field string
	}{
		"share id on proxy":     {func(s *Service) { s.Origin.ShareID = fixedID(PrefixShare, 1) }, "origin.share_id"},
		"no endpoints":          {func(s *Service) { s.Origin.Endpoints = nil }, "origin.endpoints"},
		"bad kind":              {func(s *Service) { s.Origin.Kind = "ftp" }, "origin.kind"},
		"endpoints on share":    {func(s *Service) { s.Origin.Kind = ""; s.Origin.ShareID = fixedID(PrefixShare, 1); s.Cache = nil }, "origin.endpoints"},
		"cache on share":        {func(s *Service) { s.Origin = ServiceOrigin{ShareID: fixedID(PrefixShare, 1)} }, "cache"},
		"dup endpoint":          {func(s *Service) { s.Origin.Endpoints[1].Name = "primary" }, "origin.endpoints[1].name"},
		"ftp url":               {func(s *Service) { s.Origin.Endpoints[0].URL = "ftp://origin.example.com" }, "origin.endpoints[0].url"},
		"userinfo":              {func(s *Service) { s.Origin.Endpoints[0].URL = "https://u:p@origin.example.com" }, "origin.endpoints[0].url"},
		"query":                 {func(s *Service) { s.Origin.Endpoints[0].URL = "https://origin.example.com/?a=1" }, "origin.endpoints[0].url"},
		"dotdot path":           {func(s *Service) { s.Origin.Endpoints[0].URL = "https://origin.example.com/a/../b" }, "origin.endpoints[0].url"},
		"object path":           {func(s *Service) { s.Origin.Endpoints[1].URL = "https://s3.example.com/bucket" }, "origin.endpoints[1].url"},
		"bucket on upstream":    {func(s *Service) { s.Origin.Endpoints[0].Bucket = "x" }, "origin.endpoints[0]"},
		"bad bucket":            {func(s *Service) { s.Origin.Endpoints[1].Bucket = "A_B" }, "origin.endpoints[1].bucket"},
		"bad credential ref":    {func(s *Service) { s.Origin.Endpoints[1].CredentialRef = "../etc/passwd" }, "origin.endpoints[1].credential_ref"},
		"bad key prefix":        {func(s *Service) { s.Origin.Endpoints[1].KeyPrefix = "a/../b" }, "origin.endpoints[1].key_prefix"},
		"timeout":               {func(s *Service) { s.Origin.Endpoints[0].TimeoutSeconds = 9999 }, "origin.endpoints[0].timeout_seconds"},
		"health interval":       {func(s *Service) { s.Origin.HealthCheck.IntervalSeconds = 1 }, "origin.health_check.interval_seconds"},
		"health path":           {func(s *Service) { s.Origin.HealthCheck.Path = "/abs" }, "origin.health_check.path"},
		"default over max":      {func(s *Service) { s.Cache.MaxTTLSeconds = 10 }, "cache.default_ttl_seconds"},
		"override needs ttl":    {func(s *Service) { s.Cache.DefaultTTLSeconds = 0; s.Cache.OverrideOrigin = true }, "cache.default_ttl_seconds"},
		"params without list":   {func(s *Service) { s.Cache.Query = CacheQueryAll }, "cache.query_params"},
		"credential key header": {func(s *Service) { s.Cache.KeyHeaders = []string{"Authorization"} }, "cache.key_headers[0]"},
		"cookie key header":     {func(s *Service) { s.Cache.KeyHeaders = []string{"Cookie"} }, "cache.key_headers[0]"},
		"object too large":      {func(s *Service) { s.Cache.MaxObjectBytes = MaxObjectBytesLimit + 1 }, "cache.max_object_bytes"},
		"stale window":          {func(s *Service) { s.Cache.StaleIfErrorSeconds = MaxStaleSeconds + 1 }, "cache.stale_if_error_seconds"},
	}
	for name, c := range bad {
		t.Run(name, func(t *testing.T) {
			s := sampleProxyService()
			c.mod(s)
			err := s.Validate()
			if err == nil {
				t.Fatal("accepted")
			}
			if f := err.(*Error).Field; f != c.field {
				t.Fatalf("field %q, want %q (%v)", f, c.field, err)
			}
		})
	}
}

func TestOriginAddrAllowed(t *testing.T) {
	allow := []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}
	for addr, want := range map[string]bool{
		"93.184.216.34": true, "2606:4700::1111": true,
		"127.0.0.1": false, "::1": false, "10.0.0.1": false, "192.168.1.1": false, "172.16.0.1": false,
		"169.254.169.254": false, "fe80::1": false, "fd00::1": false, "100.64.0.1": false, "0.0.0.0": false,
		"224.0.0.1": false, "::ffff:127.0.0.1": false, "::ffff:169.254.169.254": false, "198.18.0.1": false,
		"10.20.3.4": true, // allowlisted
	} {
		if got := OriginAddrAllowed(netip.MustParseAddr(addr), allow); got != want {
			t.Errorf("%s: got %v want %v", addr, got, want)
		}
	}
	if _, err := ParseOriginNetworks([]string{"10.0.0.0/8", "nonsense"}); err == nil {
		t.Fatal("bad CIDR accepted")
	}
}

func TestCachePurgeRequestValidation(t *testing.T) {
	ok := []CachePurgeRequest{
		{Schema: SchemaCachePurgeRequest, All: true},
		{Schema: SchemaCachePurgeRequest, Paths: []string{"/a b/ü.png"}},
	}
	for _, r := range ok {
		if err := r.Validate(); err != nil {
			t.Fatalf("%+v: %v", r, err)
		}
	}
	bad := []CachePurgeRequest{
		{Schema: SchemaCachePurgeRequest},
		{Schema: SchemaCachePurgeRequest, All: true, Paths: []string{"/a"}},
		{Schema: SchemaCachePurgeRequest, Paths: []string{"relative"}},
		{Schema: SchemaCachePurgeRequest, Paths: []string{"/a?x=1"}},
		{Schema: SchemaCachePurgeRequest, Prefixes: []string{"/a\n"}},
		{Schema: SchemaCachePurgeRequest, Paths: make([]string, MaxPurgeTargets+1)},
	}
	for _, r := range bad {
		if r.Validate() == nil {
			t.Fatalf("accepted %+v", r)
		}
	}
	p := NodePurge{Seq: 2, Paths: []string{"/v/a"}, Prefixes: []string{"/v/t/"}}
	if !p.Matches("/v/a") || p.Matches("/v/ab") || !p.Matches("/v/t/x.png") || p.Matches("/v/") {
		t.Fatal("purge matching")
	}
}

func TestProxyNodeServiceInSnapshot(t *testing.T) {
	s := sampleProxyService()
	ns := NodeService{ServiceID: s.ID, Name: s.Name, Revision: s.Revision, Domains: s.Domains, PathPrefix: s.PathPrefix,
		Listeners: s.Listeners, PolicyTTLSeconds: s.PolicyTTLSeconds, OriginKind: OriginProxy,
		Endpoints: s.Origin.Endpoints, HealthCheck: s.Origin.HealthCheck, Cache: s.Cache,
		PurgeSeq: 5, PurgeFloor: 3, Purges: sampleServiceCache().NodePurges()}
	// No share membership needed for proxy services.
	if err := validateNodeServices([]NodeService{ns}, nil); err != nil {
		t.Fatal(err)
	}
	ns.Purges[0].Seq = 3 // at the floor: already folded into it
	if err := validateNodeServices([]NodeService{ns}, nil); err == nil || !strings.Contains(err.Error(), "purge") {
		t.Fatalf("purge below floor accepted: %v", err)
	}
	share := ns
	share.OriginKind, share.Endpoints, share.Cache, share.HealthCheck, share.Purges = "", nil, nil, nil, nil
	share.ShareID = fixedID(PrefixShare, 1)
	if err := validateNodeServices([]NodeService{share}, nil); err == nil {
		t.Fatal("share service without membership accepted")
	}
}

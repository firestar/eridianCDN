package v1

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func sampleAnnounce() *CacheAnnounce {
	return &CacheAnnounce{Schema: SchemaCacheAnnounce, ServiceID: fixedID(PrefixService, 8), Key: strings.Repeat("ab", 32),
		Path: "/v/a.mp4", ObjectPath: "a.mp4", Query: "w=10", KeyHeaders: http.Header{"Accept-Language": {"de"}},
		Size: 1024, SHA256: strings.Repeat("0f", 32), Header: http.Header{"Content-Type": {"video/mp4"}, "Etag": {`"v1"`}},
		ETag: `"v1"`, StoredAt: t0, ExpiresAt: t0.Add(time.Hour), PurgeMark: 5}
}

func TestCacheSyncGolden(t *testing.T) {
	checkGolden(t, "cache_announce.json", SchemaCacheAnnounce, sampleAnnounce(), func() any { return &CacheAnnounce{} })
	checkGolden(t, "cache_announce_result.json", SchemaCacheAnnounceResult,
		&CacheAnnounceResult{Schema: SchemaCacheAnnounceResult, Decision: CacheAnnounceSkip, Reason: "already cached"},
		func() any { return &CacheAnnounceResult{} })
}

func TestCacheSyncNormalization(t *testing.T) {
	s := sampleProxyService()
	s.Cache.Sync = &CacheSync{Mode: CacheSyncPush}
	req := ServiceRequest{Schema: SchemaServiceRequest, Cache: s.Cache}
	n := normalizeCache(req.Cache)
	if !n.SyncOn() || n.Sync.MaxObjectBytes != DefaultCacheSyncMaxObjectBytes || n.Sync.MinTTLSeconds != DefaultCacheSyncMinTTL {
		t.Fatalf("sync defaults: %+v", n.Sync)
	}
	// The default is capped at a smaller policy limit.
	small := *s.Cache
	small.MaxObjectBytes = 1 << 20
	if n := normalizeCache(&small); n.Sync.MaxObjectBytes != 1<<20 {
		t.Fatalf("sync max not capped: %d", n.Sync.MaxObjectBytes)
	}
	if n := normalizeCache(&CachePolicy{Sync: &CacheSync{}}); n.SyncOn() || n.Sync.Mode != CacheSyncOff {
		t.Fatalf("empty mode: %+v", n.Sync)
	}
	var nilPolicy *CachePolicy
	if nilPolicy.SyncOn() {
		t.Fatal("nil policy syncs")
	}
}

func TestCacheSyncValidation(t *testing.T) {
	bad := map[string]struct {
		mod   func(s *Service)
		field string
	}{
		"mode":         {func(s *Service) { s.Cache.Sync.Mode = "pull" }, "cache.sync.mode"},
		"over policy":  {func(s *Service) { s.Cache.Sync.MaxObjectBytes = s.Cache.MaxObjectBytes + 1 }, "cache.sync.max_object_bytes"},
		"negative max": {func(s *Service) { s.Cache.Sync.MaxObjectBytes = -1 }, "cache.sync.max_object_bytes"},
		"min ttl":      {func(s *Service) { s.Cache.Sync.MinTTLSeconds = MaxCacheTTL + 1 }, "cache.sync.min_ttl_seconds"},
	}
	for name, c := range bad {
		t.Run(name, func(t *testing.T) {
			s := sampleProxyService()
			s.Cache.Sync = normalizeSync(&CacheSync{Mode: CacheSyncPush}, s.Cache.MaxObjectBytes)
			if err := s.Validate(); err != nil {
				t.Fatal(err)
			}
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

func TestCacheSyncPeersValidation(t *testing.T) {
	svc := func() NodeService {
		s := sampleProxyService()
		s.Cache.Sync = normalizeSync(&CacheSync{Mode: CacheSyncPush}, s.Cache.MaxObjectBytes)
		return NodeService{ServiceID: s.ID, Name: s.Name, Revision: 1, Domains: s.Domains, PathPrefix: s.PathPrefix,
			Listeners: s.Listeners, PolicyTTLSeconds: 600, OriginKind: OriginProxy, Endpoints: s.Origin.Endpoints, Cache: s.Cache,
			CacheSyncPeers: []CacheSyncPeer{{NodeID: fixedID(PrefixNode, 2), Name: "b", SiteID: fixedID(PrefixSite, 1)}}}
	}
	ok := svc()
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*NodeService){
		"sync off":  func(s *NodeService) { s.Cache.Sync.Mode = CacheSyncOff },
		"duplicate": func(s *NodeService) { s.CacheSyncPeers = append(s.CacheSyncPeers, s.CacheSyncPeers[0]) },
		"bad id":    func(s *NodeService) { s.CacheSyncPeers[0].NodeID = "node_x" },
		"bad site":  func(s *NodeService) { s.CacheSyncPeers[0].SiteID = "x" },
	} {
		s := svc()
		mod(&s)
		if err := s.validate(); err == nil || !strings.HasPrefix(err.(*Error).Field, "cache_sync_peers") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCacheAnnounceValidation(t *testing.T) {
	if err := sampleAnnounce().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		mod   func(a *CacheAnnounce)
		field string
	}{
		"key":     {func(a *CacheAnnounce) { a.Key = "../x" }, "key"},
		"upper":   {func(a *CacheAnnounce) { a.Key = strings.Repeat("AB", 32) }, "key"},
		"sha":     {func(a *CacheAnnounce) { a.SHA256 = "x" }, "sha256"},
		"size":    {func(a *CacheAnnounce) { a.Size = -1 }, "size"},
		"path":    {func(a *CacheAnnounce) { a.Path = "v/a" }, "path"},
		"expiry":  {func(a *CacheAnnounce) { a.ExpiresAt = a.StoredAt.Add(-time.Second) }, "expires_at"},
		"headers": {func(a *CacheAnnounce) { a.Header.Set("X-Big", strings.Repeat("x", 17<<10)) }, "header"},
		"service": {func(a *CacheAnnounce) { a.ServiceID = "svc_x" }, "service_id"},
	} {
		a := sampleAnnounce()
		c.mod(a)
		err := a.Validate()
		if err == nil || err.(*Error).Field != c.field {
			t.Errorf("%s: %v, want field %s", name, err, c.field)
		}
	}
}

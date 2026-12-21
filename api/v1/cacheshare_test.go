package v1

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func sampleShareMeta() *CacheShareMeta {
	return &CacheShareMeta{Schema: SchemaCacheShareMeta, ServiceID: fixedID(PrefixService, 8), Key: strings.Repeat("ab", 32),
		Path: "/v/a.mp4", Query: "w=10", File: "v/a@q-0123456789ab.mp4", Status: http.StatusOK,
		Header: http.Header{"Content-Type": {"video/mp4"}, "Etag": {`"v1"`}}, ETag: `"v1"`, StoredAt: t0,
		ExpiresAt: t0.Add(time.Hour), PurgeMark: 5, Size: 1024, SHA256: strings.Repeat("0f", 32),
		WriterNodeID: fixedID(PrefixNode, 2), AccessedAt: t0}
}

func TestCacheShareGolden(t *testing.T) {
	checkGolden(t, "cache_share_meta.json", SchemaCacheShareMeta, sampleShareMeta(), func() any { return &CacheShareMeta{} })
}

func TestCacheShareNormalization(t *testing.T) {
	s := sampleProxyService()
	s.Cache.Share = &CacheShare{ShareID: fixedID(PrefixShare, 1)}
	n := normalizeCache(s.Cache)
	if !n.ShareOn() || n.Share.MaxObjectBytes != DefaultCacheShareMaxObjectBytes || n.Share.MaxTotalBytes != DefaultCacheShareMaxTotalBytes {
		t.Fatalf("share defaults: %+v", n.Share)
	}
	small := *s.Cache
	small.MaxObjectBytes = 1 << 20
	if n := normalizeCache(&small); n.Share.MaxObjectBytes != 1<<20 {
		t.Fatalf("share max not capped: %d", n.Share.MaxObjectBytes)
	}
	var nilPolicy *CachePolicy
	if nilPolicy.ShareOn() || (&CachePolicy{Share: &CacheShare{}}).ShareOn() {
		t.Fatal("share on without a share")
	}
}

func TestCacheShareValidation(t *testing.T) {
	bad := map[string]struct {
		mod   func(s *Service)
		field string
	}{
		"share id":   {func(s *Service) { s.Cache.Share.ShareID = "share_x" }, "cache.share.share_id"},
		"object":     {func(s *Service) { s.Cache.Share.MaxObjectBytes = s.Cache.MaxObjectBytes + 1 }, "cache.share.max_object_bytes"},
		"negative":   {func(s *Service) { s.Cache.Share.MaxObjectBytes = -1 }, "cache.share.max_object_bytes"},
		"total low":  {func(s *Service) { s.Cache.Share.MaxTotalBytes = s.Cache.Share.MaxObjectBytes - 1 }, "cache.share.max_total_bytes"},
		"total high": {func(s *Service) { s.Cache.Share.MaxTotalBytes = MaxCacheShareTotalBytes + 1 }, "cache.share.max_total_bytes"},
	}
	for name, c := range bad {
		t.Run(name, func(t *testing.T) {
			s := sampleProxyService()
			s.Cache.Share = normalizeShare(&CacheShare{ShareID: fixedID(PrefixShare, 1)}, s.Cache.MaxObjectBytes)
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

func TestNodeCacheShareValidation(t *testing.T) {
	svc := func() NodeService {
		s := sampleProxyService()
		s.Cache.Share = normalizeShare(&CacheShare{ShareID: fixedID(PrefixShare, 1)}, s.Cache.MaxObjectBytes)
		return NodeService{ServiceID: s.ID, Name: s.Name, Revision: 1, Domains: s.Domains, PathPrefix: s.PathPrefix,
			Listeners: s.Listeners, PolicyTTLSeconds: 600, OriginKind: OriginProxy, Endpoints: s.Origin.Endpoints, Cache: s.Cache,
			CacheShare: &NodeCacheShare{ShareID: fixedID(PrefixShare, 1), Path: "/srv/cache", Write: true}}
	}
	ok := svc()
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*NodeService){
		"no policy":   func(s *NodeService) { s.Cache.Share = nil },
		"other share": func(s *NodeService) { s.CacheShare.ShareID = fixedID(PrefixShare, 2) },
		"no path":     func(s *NodeService) { s.CacheShare.Path = "" },
	} {
		s := svc()
		mod(&s)
		if err := s.validate(); err == nil || !strings.HasPrefix(err.(*Error).Field, "cache_share") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCacheShareMetaValidation(t *testing.T) {
	if err := sampleShareMeta().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		mod   func(m *CacheShareMeta)
		field string
	}{
		"key":       {func(m *CacheShareMeta) { m.Key = "../x" }, "key"},
		"sha":       {func(m *CacheShareMeta) { m.SHA256 = "x" }, "sha256"},
		"status":    {func(m *CacheShareMeta) { m.Status = 206 }, "status"},
		"path":      {func(m *CacheShareMeta) { m.Path = "v/a" }, "path"},
		"traversal": {func(m *CacheShareMeta) { m.File = "../etc/passwd" }, "file"},
		"absolute":  {func(m *CacheShareMeta) { m.File = "/etc/passwd" }, "file"},
		"internal":  {func(m *CacheShareMeta) { m.File = "v/.eridian-cache/x.json" }, "file"},
		"expiry":    {func(m *CacheShareMeta) { m.ExpiresAt = m.StoredAt.Add(-time.Second) }, "expires_at"},
		"writer":    {func(m *CacheShareMeta) { m.WriterNodeID = "node_x" }, "writer_node_id"},
		"headers":   {func(m *CacheShareMeta) { m.Header.Set("X-Big", strings.Repeat("x", 17<<10)) }, "header"},
	} {
		m := sampleShareMeta()
		c.mod(m)
		err := m.Validate()
		if err == nil || err.(*Error).Field != c.field {
			t.Errorf("%s: %v, want field %s", name, err, c.field)
		}
	}
}

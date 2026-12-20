package publish

import (
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestPreviewPurge: the dry run shared by the console and MCP (card PG4)
// reports scope, next sequence and folding, and explains share services.
func TestPreviewPurge(t *testing.T) {
	proxy := apiv1.Service{ID: apiv1.NewID(apiv1.PrefixService), Name: "media", Domains: []string{"media.example.com"},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy}, Cache: &apiv1.CachePolicy{DefaultTTLSeconds: 60}}
	share := apiv1.Service{ID: proxy.ID, Name: "site", Domains: []string{"www.example.com"},
		Origin: apiv1.ServiceOrigin{ShareID: apiv1.NewID(apiv1.PrefixShare)}}
	state := apiv1.ServiceCache{Seq: 7, Purges: make([]apiv1.CachePurge, apiv1.MaxRetainedPurges)}
	req := func(paths, prefixes []string, all bool) apiv1.CachePurgeRequest {
		return apiv1.CachePurgeRequest{Schema: apiv1.SchemaCachePurgeRequest, Paths: paths, Prefixes: prefixes, All: all}
	}
	for name, c := range map[string]struct {
		sv      apiv1.Service
		st      apiv1.ServiceCache
		req     apiv1.CachePurgeRequest
		scope   string
		applies bool
		next    uint64
		folded  int
		summary string
	}{
		"paths":    {proxy, apiv1.ServiceCache{Seq: 2}, req([]string{"/b", "/a"}, nil, false), apiv1.PurgeScopePaths, true, 3, 0, "2 exact paths"},
		"prefix":   {proxy, apiv1.ServiceCache{}, req(nil, []string{"/img/"}, false), apiv1.PurgeScopePrefixes, true, 1, 0, "1 path prefix"},
		"mixed":    {proxy, state, req([]string{"/a"}, []string{"/x/", "/y/"}, false), apiv1.PurgeScopeMixed, true, 8, 1, "2 path prefixes"},
		"all":      {proxy, state, req(nil, nil, true), apiv1.PurgeScopeAll, true, 8, apiv1.MaxRetainedPurges, "every cached entry"},
		"share":    {share, apiv1.ServiceCache{}, req(nil, nil, true), apiv1.PurgeScopeAll, false, 0, 0, "nothing is purged"},
		"no cache": {apiv1.Service{ID: proxy.ID, Origin: proxy.Origin}, apiv1.ServiceCache{Seq: 4}, req([]string{"/a"}, nil, false), apiv1.PurgeScopePaths, false, 0, 0, "nothing is purged"},
	} {
		t.Run(name, func(t *testing.T) {
			p := PreviewPurge(c.sv, c.st, c.req)
			if err := p.Validate(); err != nil {
				t.Fatal(err)
			}
			if p.Scope != c.scope || p.Applies != c.applies || p.NextSeq != c.next || p.Folded != c.folded || !strings.Contains(strings.Join(p.Summary, "|"), c.summary) {
				t.Fatalf("%+v", p)
			}
			if !c.applies && len(p.Warnings) != 1 {
				t.Fatalf("no explanation: %+v", p)
			}
		})
	}
	if p := PreviewPurge(share, apiv1.ServiceCache{}, req(nil, nil, true)); !strings.Contains(p.Warnings[0], "local share copy") {
		t.Fatalf("share warning: %q", p.Warnings)
	}
	if p := PreviewPurge(proxy, apiv1.ServiceCache{}, req([]string{"/b", "/a"}, nil, false)); p.Paths[0] != "/a" {
		t.Fatalf("paths not sorted: %v", p.Paths)
	}
}

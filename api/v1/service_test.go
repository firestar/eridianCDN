package v1

import (
	"strings"
	"testing"
)

func sampleService() *Service {
	return &Service{Schema: SchemaService, ID: fixedID(PrefixService, 5), Name: "web_site", Description: "public site",
		Domains: []string{"cdn.example.com", "static.example.com"}, PathPrefix: "/assets/",
		Listeners: []ListenerKind{ListenerHTTP, ListenerHTTPS}, Origin: ServiceOrigin{ShareID: fixedID(PrefixShare, 4), Path: "public"},
		Targets: ServiceTargets{SiteIDs: []string{fixedID(PrefixSite, 2)}, GroupIDs: []string{fixedID(PrefixGroup, 3)},
			NodeIDs: []string{fixedID(PrefixNode, 1)}, ExcludeNodeIDs: []string{fixedID(PrefixNode, 6)}},
		IndexDocument: "index.html", PolicyTTLSeconds: 900, Revision: 2}
}

func sampleResolution() *ServiceResolution {
	return &ServiceResolution{Schema: SchemaServiceResolution, ServiceID: fixedID(PrefixService, 5), Revision: 2, Serving: 1,
		Targets: []ServiceTarget{
			{NodeID: fixedID(PrefixNode, 1), Name: "fra-edge-01", State: TargetServing, Delivered: true, Path: "/srv/web"},
			{NodeID: fixedID(PrefixNode, 6), Name: "fra-edge-02", State: TargetExcluded},
		}}
}

func TestServiceGolden(t *testing.T) {
	for _, c := range []struct {
		file, schema string
		doc          any
		fresh        func() any
	}{
		{"service.json", SchemaService, sampleService(), func() any { return &Service{} }},
		{"service_resolution.json", SchemaServiceResolution, sampleResolution(), func() any { return &ServiceResolution{} }},
	} {
		t.Run(c.file, func(t *testing.T) { checkGolden(t, c.file, c.schema, c.doc, c.fresh) })
	}
}

func TestServiceValidation(t *testing.T) {
	if err := sampleService().Validate(); err != nil {
		t.Fatal(err)
	}
	bad := map[string]struct {
		mod   func(s *Service)
		field string
	}{
		"no domains":       {func(s *Service) { s.Domains = nil }, "domains"},
		"uppercase domain": {func(s *Service) { s.Domains = []string{"CDN.example.com"} }, "domains[0]"},
		"ip domain":        {func(s *Service) { s.Domains = []string{"10.0.0.1"} }, "domains[0]"},
		"wildcard":         {func(s *Service) { s.Domains = []string{"*.example.com"} }, "domains[0]"},
		"port":             {func(s *Service) { s.Domains = []string{"cdn.example.com:443"} }, "domains[0]"},
		"dup domain":       {func(s *Service) { s.Domains = []string{"a.example.com", "a.example.com"} }, "domains[1]"},
		"prefix no slash":  {func(s *Service) { s.PathPrefix = "assets" }, "path_prefix"},
		"prefix dotdot":    {func(s *Service) { s.PathPrefix = "/../" }, "path_prefix"},
		"prefix double":    {func(s *Service) { s.PathPrefix = "/a//b/" }, "path_prefix"},
		"no listener":      {func(s *Service) { s.Listeners = nil }, "listeners"},
		"bad listener":     {func(s *Service) { s.Listeners = []ListenerKind{"ftp"} }, "listeners[0]"},
		"dup listener":     {func(s *Service) { s.Listeners = []ListenerKind{ListenerHTTP, ListenerHTTP} }, "listeners[1]"},
		"no share":         {func(s *Service) { s.Origin.ShareID = "" }, "origin.share_id"},
		"origin escape":    {func(s *Service) { s.Origin.Path = "../etc" }, "origin.path"},
		"origin absolute":  {func(s *Service) { s.Origin.Path = "/etc" }, "origin.path"},
		"index path":       {func(s *Service) { s.IndexDocument = "a/index.html" }, "index_document"},
		"ttl low":          {func(s *Service) { s.PolicyTTLSeconds = 59 }, "policy_ttl_seconds"},
		"ttl high":         {func(s *Service) { s.PolicyTTLSeconds = MaxPolicyTTL + 1 }, "policy_ttl_seconds"},
		"bad site":         {func(s *Service) { s.Targets.SiteIDs = []string{"grp_x"} }, "targets.site_ids[0]"},
		"dup exclude":      {func(s *Service) { s.Targets.ExcludeNodeIDs = []string{fixedID(PrefixNode, 6), fixedID(PrefixNode, 6)} }, "targets.exclude_node_ids[1]"},
		"bad name":         {func(s *Service) { s.Name = "1bad" }, "name"},
		"revision":         {func(s *Service) { s.Revision = 0 }, "revision"},
	}
	for name, c := range bad {
		s := sampleService()
		c.mod(s)
		err := s.Validate()
		if err == nil || err.(*Error).Field != c.field {
			t.Errorf("%s: %v (want field %s)", name, err, c.field)
		}
	}
}

func TestServiceRequestNormalizes(t *testing.T) {
	r := ServiceRequest{Schema: SchemaServiceRequest, Name: "site", Domains: []string{" CDN.Example.COM. "},
		Listeners: []ListenerKind{ListenerHTTPS}, Origin: ServiceOrigin{ShareID: fixedID(PrefixShare, 4)}}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	s := r.Service(fixedID(PrefixService, 1), 1)
	if s.Domains[0] != "cdn.example.com" || s.PathPrefix != "/" || s.PolicyTTLSeconds != DefaultPolicyTTL || s.Validate() != nil {
		t.Fatalf("normalized: %+v", s)
	}
	r.Domains = []string{"bad domain"}
	if err := r.Validate(); err == nil || err.(*Error).Field != "domains[0]" {
		t.Fatalf("bad request: %v", err)
	}
	r.Domains, r.Schema = []string{"a.example.com"}, SchemaService
	if err := r.Validate(); err == nil || err.(*Error).Field != "schema" {
		t.Fatalf("wrong schema: %v", err)
	}
}

func TestSnapshotServicesNeedMembership(t *testing.T) {
	n := sampleNode()
	n.Membership = MembershipApproved
	snap := ClusterSnapshot{Schema: SchemaClusterSnapshot, NodeID: n.ID, Revision: 1, Node: *n, Groups: []Group{}}
	sv := sampleService()
	ns := NodeService{ServiceID: sv.ID, Name: sv.Name, Revision: sv.Revision, Domains: sv.Domains, PathPrefix: sv.PathPrefix,
		Listeners: sv.Listeners, ShareID: sv.Origin.ShareID, OriginPath: sv.Origin.Path, IndexDocument: sv.IndexDocument,
		PolicyTTLSeconds: sv.PolicyTTLSeconds}
	snap.Services = []NodeService{ns}
	if err := snap.Validate(); err == nil || !strings.HasPrefix(err.(*Error).Field, "services[0]") {
		t.Fatalf("service without membership: %v", err)
	}
	path := "/srv/web"
	if n.Platform.OS == "windows" {
		path = `D:\web`
	}
	snap.Shares = []NodeShare{{ShareID: sv.Origin.ShareID, Name: "web", Role: ShareReceiveOnly, Path: path,
		Policy: DefaultSharePolicy(), ShareRevision: 1, MemberRevision: 1}}
	if err := snap.Validate(); err != nil {
		t.Fatal(err)
	}
	snap.Services = append(snap.Services, ns)
	if err := snap.Validate(); err == nil || err.(*Error).Field != "services[1].service_id" {
		t.Fatalf("duplicate service: %v", err)
	}
	if !ns.Binds(ListenerHTTPS) || (&NodeService{Listeners: []ListenerKind{ListenerHTTP}}).Binds(ListenerHTTPS) {
		t.Fatal("Binds")
	}
}

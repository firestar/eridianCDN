package v1

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	v46 "eridian/api/v1/testdata/v46"
	v50 "eridian/api/v1/testdata/v50"
)

// Site delivery (contract v51): types and validation only.

func siteRequest(d *ServiceDelivery) ServiceRequest {
	r := featureRequest(EdgeFeatures{})
	r.Cache, r.Delivery = &CachePolicy{}, d
	return r
}

func TestSiteDeliveryNormalize(t *testing.T) {
	plain := featureRequest(EdgeFeatures{})
	want, _ := json.Marshal(plain.Service(fixedID(PrefixService, 1), 1))
	for _, d := range []*ServiceDelivery{nil, {}, {Mode: DeliveryFiles}} {
		r := plain
		r.Delivery = d
		s := r.Service(fixedID(PrefixService, 1), 1)
		if s.Delivery != nil {
			t.Errorf("%+v is stored as %+v, want absent", d, s.Delivery)
		}
		if got, _ := json.Marshal(s); string(got) != string(want) {
			t.Errorf("%+v changes the service:\n%s\n%s", d, got, want)
		}
	}
	r := siteRequest(&ServiceDelivery{Mode: DeliverySite, DNS: &ZoneDNS{ProviderID: fixedID(PrefixDNSProvider, 1)}})
	s := r.Service(fixedID(PrefixService, 1), 1)
	if s.Delivery.MaxBodyBytes != DefaultSiteMaxBody || s.Delivery.DNS.TTL != DefaultSiteDNSTTL || !s.Delivery.Site() {
		t.Errorf("defaults: %+v %+v", s.Delivery, s.Delivery.DNS)
	}
	if r.Delivery.MaxBodyBytes != 0 || r.Delivery.DNS.TTL != 0 {
		t.Error("normalizing changed the request")
	}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(s)
	if !strings.Contains(string(b), `"delivery":{"mode":"site","max_body_bytes":33554432,"dns":{"provider_id":"`) {
		t.Errorf("JSON %s", b)
	}
	c := s.Delivery.Clone()
	c.DNS.TTL = 1
	if s.Delivery.DNS.TTL == 1 {
		t.Error("Clone shares the DNS setting")
	}
	if (*ServiceDelivery)(nil).Clone() != nil || (*ServiceDelivery)(nil).Site() {
		t.Error("nil delivery")
	}
}

func TestSiteDeliveryValidate(t *testing.T) {
	site := func(edit func(r *ServiceRequest)) ServiceRequest {
		r := siteRequest(&ServiceDelivery{Mode: DeliverySite})
		edit(&r)
		return r
	}
	// Accepted: the settings of section 7 that apply in site mode.
	ok := site(func(r *ServiceRequest) {
		r.Origin.Endpoints[0].HostFromClient = true
		r.Delivery.MaxBodyBytes, r.Delivery.DNS = MinSiteMaxBody, &ZoneDNS{ProviderID: fixedID(PrefixDNSProvider, 1), TTL: 300, Adopt: true}
		r.Cache = &CachePolicy{MaxTTLSeconds: 3600}
		f := allFeatures()
		f.Rules = f.Rules[1:] // the cache rule: ttl below max_ttl_seconds
		f.Rules[0].Cache.TTLSeconds = 600
		r.EdgeFeatures = f
	})
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid site refused: %v", err)
	}
	for _, c := range []struct {
		name, field string
		req         ServiceRequest
	}{
		{"unknown mode", "delivery.mode", site(func(r *ServiceRequest) { r.Delivery.Mode = "spa" })},
		{"share origin", "origin.kind", site(func(r *ServiceRequest) {
			r.Origin, r.Cache = ServiceOrigin{ShareID: fixedID(PrefixShare, 1)}, nil
		})},
		{"object storage", "origin.endpoints[1].kind", site(func(r *ServiceRequest) {
			r.Origin.Endpoints = append(r.Origin.Endpoints, OriginEndpoint{Name: "b", Kind: EndpointObject, URL: "https://s3.example.test", Bucket: "bucket"})
		})},
		{"small body", "delivery.max_body_bytes", site(func(r *ServiceRequest) { r.Delivery.MaxBodyBytes = MinSiteMaxBody - 1 })},
		{"large body", "delivery.max_body_bytes", site(func(r *ServiceRequest) { r.Delivery.MaxBodyBytes = MaxSiteMaxBody + 1 })},
		{"default ttl", "cache.default_ttl_seconds", site(func(r *ServiceRequest) { r.Cache.DefaultTTLSeconds = 60 })},
		{"cache share", "cache.share", site(func(r *ServiceRequest) { r.Cache.Share = &CacheShare{ShareID: fixedID(PrefixShare, 1)} })},
		{"dns provider", "delivery.dns.provider_id", site(func(r *ServiceRequest) { r.Delivery.DNS = &ZoneDNS{} })},
		{"dns ttl", "delivery.dns.ttl", site(func(r *ServiceRequest) {
			r.Delivery.DNS = &ZoneDNS{ProviderID: fixedID(PrefixDNSProvider, 1), TTL: MinDNSTTL - 1}
		})},
		{"dns families", "delivery.dns.families", site(func(r *ServiceRequest) {
			r.Delivery.DNS = &ZoneDNS{ProviderID: fixedID(PrefixDNSProvider, 1), Families: "ipv6"}
		})},
		{"host twice", "origin.endpoints[0].host_from_client", site(func(r *ServiceRequest) {
			r.Origin.Endpoints[0].HostFromClient, r.Origin.Endpoints[0].HostHeader = true, "app.example.test"
		})},
		{"files body", "delivery.max_body_bytes", site(func(r *ServiceRequest) { r.Delivery = &ServiceDelivery{Mode: DeliveryFiles, MaxBodyBytes: 1 << 20} })},
		{"files dns", "delivery.dns", site(func(r *ServiceRequest) {
			r.Delivery = &ServiceDelivery{DNS: &ZoneDNS{ProviderID: fixedID(PrefixDNSProvider, 1)}}
		})},
		{"client host in files mode", "origin.endpoints[0].host_from_client", site(func(r *ServiceRequest) {
			r.Delivery, r.Origin.Endpoints[0].HostFromClient = nil, true
		})},
	} {
		err := c.req.Validate()
		var e *Error
		if !errors.As(err, &e) || e.Code != CodeInvalidArgument || e.Field != c.field {
			t.Errorf("%s: want invalid_argument on %s, got %v", c.name, c.field, err)
		}
	}
	// host_from_client on object storage is refused on its own.
	e := OriginEndpoint{Name: "b", Kind: EndpointObject, URL: "https://s3.example.test", Bucket: "bucket", Region: "us-east-1", TimeoutSeconds: 5, HostFromClient: true}
	if err := validateEndpoint(e, "x"); err == nil || err.(*Error).Field != "x.host_from_client" {
		t.Errorf("object endpoint: %v", err)
	}
}

func siteNode(i byte, name string, d *ServiceDelivery) NodeService {
	return NodeService{ServiceID: fixedID(PrefixService, i), Name: name, Revision: 1, Domains: []string{"app.example.test"}, PathPrefix: "/",
		Listeners: []ListenerKind{ListenerHTTPS}, PolicyTTLSeconds: 300, OriginKind: OriginProxy,
		Endpoints: []OriginEndpoint{{Name: "main", Kind: EndpointUpstream, URL: "https://origin.example.test", TimeoutSeconds: 5, HostFromClient: true}},
		Delivery:  d}
}

func TestSiteNeeds(t *testing.T) {
	for _, c := range []struct {
		d    *ServiceDelivery
		want []EdgeFeature
	}{
		{nil, nil},
		{&ServiceDelivery{Mode: DeliveryFiles}, nil},
		{&ServiceDelivery{Mode: DeliverySite, MaxBodyBytes: DefaultSiteMaxBody}, []EdgeFeature{FeatureSite}},
		{&ServiceDelivery{Mode: "stream"}, []EdgeFeature{FeatureUnreadable}},
	} {
		sv := siteNode(1, "app", c.d)
		if got := sv.Needs(); !slices.Equal(got, c.want) {
			t.Errorf("%+v: needs %v, want %v", c.d, got, c.want)
		}
	}
	// With Requires from the controller and a protection, site_delivery is
	// listed once.
	sv := siteNode(1, "app", &ServiceDelivery{Mode: DeliverySite})
	sv.SignedURLs, sv.Requires = allFeatures().SignedURLs, []EdgeFeature{FeatureSignedURLs, FeatureSite}
	if got := sv.Needs(); !slices.Equal(got, []EdgeFeature{FeatureSignedURLs, FeatureSite}) {
		t.Errorf("needs %v", got)
	}
	if FeatureSite.Protecting() || slices.Contains(sv.Protections(), FeatureSite) || FeatureSite.Text() != "site delivery" {
		t.Error("site delivery is required, not a protection")
	}
	if (&EdgeFeatures{}).EdgeFeatureField(FeatureSite) != "delivery.mode" {
		t.Error("field of site_delivery")
	}
}

// TestSiteNotServedByOlderEdges: a site service travels in guarded_services.
// Release 1.1.14 (v46) does not see it; release 1.5.0 (v50) reads the
// snapshot, sees the service with requires site_delivery, which it does not
// have, and so refuses it (503) rather than serving it as files.
func TestSiteNotServedByOlderEdges(t *testing.T) {
	snap := featureSnapshot()
	site := siteNode(6, "app", &ServiceDelivery{Mode: DeliverySite, MaxBodyBytes: DefaultSiteMaxBody})
	site.Requires = []EdgeFeature{FeatureSite} // as EdgePolicy.Requires delivers it
	forgot := siteNode(7, "forgot", &ServiceDelivery{Mode: DeliverySite, MaxBodyBytes: DefaultSiteMaxBody})
	snap.Services = append(snap.Services, site, forgot)
	if err := snap.Validate(); err != nil {
		t.Fatal(err)
	}
	b, _ := json.MarshalIndent(snap, "", "  ")
	var wire struct {
		Services []struct {
			Name string `json:"name"`
		} `json:"services"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	for _, s := range wire.Services {
		if s.Name == "app" || s.Name == "forgot" {
			t.Errorf("site service %s in services", s.Name)
		}
	}
	var back ClusterSnapshot
	if err := Decode(b, SchemaClusterSnapshot, &back); err != nil || len(back.Services) != len(snap.Services) {
		t.Fatalf("round trip: %v", err)
	}

	var old46 v46.ClusterSnapshot
	if err := v46.Decode(b, SchemaClusterSnapshot, &old46); err != nil {
		t.Fatalf("1.1.14: %v", err)
	}
	for _, s := range old46.Services {
		if s.Name == "app" || s.Name == "forgot" {
			t.Errorf("1.1.14 sees %s", s.Name)
		}
	}
	var old50 v50.ClusterSnapshot
	if err := v50.Decode(b, SchemaClusterSnapshot, &old50); err != nil {
		t.Fatalf("1.5.0 refuses the snapshot: %v", err)
	}
	found := 0
	for _, s := range old50.Services {
		if s.Name == "app" || s.Name == "forgot" {
			found++
			if !slices.Contains(s.Needs(), v50.EdgeFeature(FeatureSite)) {
				t.Errorf("1.5.0 would serve %s without site_delivery: needs %v", s.Name, s.Needs())
			}
		}
	}
	if found != 2 {
		t.Errorf("1.5.0 reads %d site services, want 2", found)
	}
	if snap.Services[len(snap.Services)-1].Requires != nil {
		t.Error("marshalling changed the snapshot")
	}
}

// TestSiteDeliveryUnreadable: a delivery setting of another type, as a newer
// controller might send, refuses that one service, not the snapshot.
func TestSiteDeliveryUnreadable(t *testing.T) {
	snap := featureSnapshot()
	snap.Services = append(snap.Services, siteNode(6, "app", &ServiceDelivery{Mode: DeliverySite, MaxBodyBytes: DefaultSiteMaxBody}))
	b, _ := json.Marshal(snap)
	b = []byte(strings.Replace(string(b), `"delivery":{"mode":"site","max_body_bytes":33554432}`, `"delivery":"site"`, 1))
	var back ClusterSnapshot
	if err := Decode(b, SchemaClusterSnapshot, &back); err != nil {
		t.Fatalf("snapshot refused: %v", err)
	}
	for _, s := range back.Services {
		if s.Name == "app" && (!slices.Contains(s.Needs(), FeatureUnreadable) || s.Delivery != nil) {
			t.Errorf("unreadable delivery: needs %v, delivery %+v", s.Needs(), s.Delivery)
		}
	}
}

func TestServiceDNSStatusCount(t *testing.T) {
	s := ServiceDNSStatus{Schema: SchemaServiceDNSStatus, ServiceID: fixedID(PrefixService, 1), Records: []ZoneDNSRecord{
		{Name: "app.example.test", Type: "A", Role: ZoneDNSRoleSite, State: ZoneDNSInSync},
		{Name: "app.example.test", Type: "AAAA", Role: ZoneDNSRoleSite, State: ZoneDNSKept},
		{Name: "www.example.test", Type: "A", Role: ZoneDNSRoleSite, State: ZoneDNSConflict},
	}}
	s.Count()
	if s.InSync != 1 || s.Pending != 1 || s.Conflicts != 1 || s.Errors != 0 {
		t.Errorf("counts %+v", s)
	}
	if !OwnerService.Valid() || OwnerService.Editable() {
		t.Error("owner service")
	}
}

package publish

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// Site delivery (contract v51), types and gating only: package S1 builds the
// edge step and sets siteBuilt.

func siteSpec(name string, domains []string, nodes []string) apiv1.ServiceRequest {
	r := proxyRequest(name, domains, nodes)
	r.Delivery = &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite}
	return r
}

// TestSiteRefusedUntilBuilt: while siteBuilt is false the controller takes
// delivery mode site on no way in, and says why.
func TestSiteRefusedUntilBuilt(t *testing.T) {
	if siteBuilt {
		t.Skip("site delivery is built")
	}
	f := newRolloutFixture(t, 1)
	base := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	sv, err := f.pub.CreateService(f.ctx, f.owner, base)
	if err != nil {
		t.Fatal(err)
	}
	r := siteSpec("web", []string{"www.example.test"}, f.nodes)
	_, err = f.pub.UpdateService(f.ctx, f.owner, sv.ID, 1, r)
	wantRefusal(t, err, "delivery.mode", "feature_not_built")
	r.Name, r.Domains = "new", []string{"new.example.test"}
	_, err = f.pub.CreateService(f.ctx, f.owner, r)
	wantRefusal(t, err, "delivery.mode", "feature_not_built")
	d := f.draft("", r)
	if p := find(f.preview(d), "feature_not_built"); p == nil || p.Severity != apiv1.SeverityError || p.Field != "delivery.mode" || p.Details["feature"] != string(apiv1.FeatureSite) {
		t.Errorf("preview %+v", p)
	}
	_, err = f.pub.StartRollout(f.ctx, f.owner, d.ID, 1, apiv1.RolloutRequest{})
	wantRefusal(t, err, "delivery.mode", "feature_not_built")
	// Files mode, written out, is the service as before.
	files := base
	files.Delivery = &apiv1.ServiceDelivery{Mode: apiv1.DeliveryFiles}
	next, err := f.pub.UpdateService(f.ctx, f.owner, sv.ID, 1, files)
	if err != nil || next.Delivery != nil {
		t.Errorf("files mode: %v %+v", err, next.Delivery)
	}
	if slices.Contains(BuiltFeatures(), apiv1.FeatureSite) {
		t.Error("an edge reports site_delivery before it is built")
	}
}

// TestSiteFieldsCopied: delivery survives the way to an edge and back into a
// draft, and the edge's copy shares no memory.
func TestSiteFieldsCopied(t *testing.T) {
	r := siteSpec("app", []string{"app.example.test"}, []string{vid(apiv1.PrefixNode, 1)})
	r.Origin.Endpoints[0].HostFromClient = true
	r.Delivery.MaxBodyBytes, r.Delivery.DNS = 1<<20, &apiv1.ZoneDNS{ProviderID: vid(apiv1.PrefixDNSProvider, 1), Adopt: true, Families: apiv1.DNSFamiliesIPv4}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	sv := r.Service(vid(apiv1.PrefixService, 1), 2)
	back := specOf(sv)
	if again := back.Service(sv.ID, sv.Revision); !reflect.DeepEqual(sv, again) {
		t.Errorf("a draft of the service differs:\n%+v\n%+v", sv, again)
	}
	ns := ToNodeService(sv)
	if !reflect.DeepEqual(ns.Delivery, sv.Delivery) || !ns.Endpoints[0].HostFromClient {
		t.Errorf("the edge gets %+v of %+v", ns.Delivery, sv.Delivery)
	}
	ns.Delivery.DNS.TTL = 1
	if sv.Delivery.DNS.TTL == 1 {
		t.Error("the delivered service shares memory with the stored one")
	}
	pol := &EdgePolicy{}
	if got := pol.Requires(&sv); !slices.Equal(got, []apiv1.EdgeFeature{apiv1.FeatureSite}) {
		t.Errorf("requires %v", got)
	}
	if got := pol.deliver(sv).Requires; !slices.Equal(got, []apiv1.EdgeFeature{apiv1.FeatureSite}) {
		t.Errorf("delivered requires %v", got)
	}
	plain := proxyRequest("web", []string{"www.example.test"}, nil)
	psv := plain.Service(vid(apiv1.PrefixService, 2), 1)
	if got := pol.Requires(&psv); got != nil {
		t.Errorf("files service requires %v", got)
	}
	// An edge that reports every v47 feature still lacks site delivery.
	pol.Reports = func(string) (apiv1.EdgeReport, bool) { return apiv1.EdgeReport{Features: v50Features()}, true }
	if pol.Supports(&sv, vid(apiv1.PrefixNode, 1)) || !pol.Supports(&psv, vid(apiv1.PrefixNode, 1)) {
		t.Error("support of site delivery")
	}
}

// TestSiteNeverServedAsFiles: an edge without site delivery answers a site
// service 503 and does not hand its paths to another service.
func TestSiteNeverServedAsFiles(t *testing.T) {
	f := newFixture(t)
	f.edge.Features = v50Features()
	const host = "a.example.test"
	write(t, filepath.Join(f.dirA, "site", "in", "x.txt"), "parent's")
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		child := nodeService(3, id(apiv1.PrefixShare, 2), []string{host}, "/in/", apiv1.ListenerHTTP)
		child.Delivery = &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, MaxBodyBytes: apiv1.DefaultSiteMaxBody}
		s.Services = append(s.Services, child)
	})
	if r := f.do("GET", host, "/in/x.txt"); r.code != 503 || !strings.Contains(r.body, string(apiv1.FeatureSite)) {
		t.Errorf("site service on an edge without site delivery: %d %s", r.code, r.body)
	}
	if ok, _ := f.edge.ServiceStatus(id(apiv1.PrefixService, 3)); ok {
		t.Error("site service reported as serving")
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[2].Delivery = &apiv1.ServiceDelivery{Mode: "stream"} })
	if r := f.do("GET", host, "/in/x.txt"); r.code != 503 {
		t.Errorf("unknown delivery mode: %d %s", r.code, r.body)
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[2].Delivery = nil })
	if r := f.do("GET", host, "/in/data.bin"); r.code != 200 {
		t.Errorf("files mode: %d %s", r.code, r.body)
	}
}

// v50Features are the edge features of contract v47 to v50: all but site
// delivery.
func v50Features() []apiv1.EdgeFeature {
	return slices.DeleteFunc(slices.Clone(apiv1.EdgeFeatureList), func(f apiv1.EdgeFeature) bool { return f == apiv1.FeatureSite })
}

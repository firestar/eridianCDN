package mcpdelivery_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpdelivery"
	"eridian/internal/publish"
)

// Site delivery mode over MCP (contract v51, package S4).

// inputSchema returns the input schema of a tool as the client sees it.
func (m *mcpc) inputSchema(name string) map[string]any {
	m.t.Helper()
	for tool, err := range m.cs.Tools(context.Background(), nil) {
		must(m.t, err)
		if tool.Name == name {
			b, _ := json.Marshal(tool.InputSchema)
			var s map[string]any
			must(m.t, json.Unmarshal(b, &s))
			return s
		}
	}
	m.t.Fatalf("no tool %s", name)
	return nil
}

// prop walks a schema down a dotted path ([] steps into items).
func prop(s map[string]any, path string) map[string]any {
	for _, seg := range strings.Split(path, ".") {
		name, list := strings.CutSuffix(seg, "[]")
		ps, _ := s["properties"].(map[string]any)
		s, _ = ps[name].(map[string]any)
		if s == nil {
			return nil
		}
		if list {
			s, _ = s["items"].(map[string]any)
		}
	}
	return s
}

// TestDraftSiteSettings: the draft tool writes, edits and clears the
// delivery setting and host_from_client; the schema names the enums and
// bounds; the controller's refusals come through by field.
func TestDraftSiteSettings(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	sch := ed.inputSchema("eridian_delivery_draft_save")
	if e := prop(sch, "delivery.mode")["enum"]; jsonOf(e) != `["files","site"]` {
		t.Errorf("delivery.mode enum %v", e)
	}
	if e := prop(sch, "delivery.dns.families")["enum"]; jsonOf(e) != `["dual","ipv4"]` {
		t.Errorf("families enum %v", e)
	}
	if b := prop(sch, "delivery.max_body_bytes"); b["minimum"] != float64(1024) || b["maximum"] != float64(1<<30) {
		t.Errorf("max_body_bytes bounds %v", b)
	}
	if b := prop(sch, "delivery.dns.ttl"); b["minimum"] != float64(apiv1.MinDNSTTL) || b["maximum"] != float64(apiv1.MaxDNSTTL) {
		t.Errorf("ttl bounds %v", b)
	}
	if prop(sch, "endpoints[].host_from_client") == nil {
		t.Error("no endpoints[].host_from_client input")
	}
	if c := jsonOf(prop(sch, "clear")["items"]); !strings.Contains(c, `"delivery"`) || !strings.Contains(c, `"delivery.dns"`) {
		t.Errorf("clear takes %s", c)
	}

	sv := f.proxyService("app", "/", func(r *apiv1.ServiceRequest) { r.Cache.DefaultTTLSeconds = 0 })
	dnsp := apiv1.NewID(apiv1.PrefixDNSProvider)
	var dv mcpdelivery.DraftView
	save := func(args map[string]any) *apiv1.ServiceRequest {
		t.Helper()
		dv = mcpdelivery.DraftView{}
		ed.call("eridian_delivery_draft_save", args, &dv)
		return &dv.Draft.Spec
	}
	s := save(map[string]any{"service_id": sv.ID,
		"endpoints": []any{map[string]any{"name": "app", "kind": "upstream", "url": "https://app.example.com", "host_from_client": true}},
		"delivery":  map[string]any{"mode": "site", "max_body_bytes": 8 << 20, "dns": map[string]any{"provider_id": dnsp, "families": "ipv4"}}})
	d := s.Delivery
	if d == nil || d.Mode != apiv1.DeliverySite || d.MaxBodyBytes != 8<<20 || d.DNS == nil || d.DNS.ProviderID != dnsp ||
		d.DNS.Families != apiv1.DNSFamiliesIPv4 || d.DNS.TTL != 0 || !s.Origin.Endpoints[0].HostFromClient { // a draft keeps the spec as written
		t.Fatalf("site draft %s", jsonOf(s))
	}
	if !strings.Contains(strings.Join(dv.Notes, " "), "site mode") {
		t.Errorf("notes %v", dv.Notes)
	}
	// Until the edge step is built the preview says so by field.
	if !slices.Contains(publish.BuiltFeatures(), apiv1.FeatureSite) {
		found := false
		for _, p := range dv.Preview.Problems {
			if p.Field == "delivery.mode" && p.Severity == apiv1.SeverityError && p.Details["feature"] == string(apiv1.FeatureSite) {
				found = true
			}
		}
		if !found || dv.Preview.Valid {
			t.Errorf("site mode before the edge step is built: %+v", dv.Preview.Problems)
		}
	}
	id := dv.Draft.ID

	// Partial edits keep the rest.
	s = save(map[string]any{"draft_id": id, "delivery": map[string]any{"dns": map[string]any{"ttl": 300}}})
	if d := s.Delivery; d.Mode != apiv1.DeliverySite || d.MaxBodyBytes != 8<<20 || d.DNS.TTL != 300 || d.DNS.ProviderID != dnsp || d.DNS.Families != apiv1.DNSFamiliesIPv4 {
		t.Errorf("partial edit %s", jsonOf(d))
	}
	before := jsonOf(s)
	if after := jsonOf(save(map[string]any{"draft_id": id, "description": "x"})); strings.Replace(after, `"description":"x",`, "", 1) != before {
		t.Errorf("an unrelated edit changed delivery:\n%s\n%s", before, after)
	}
	// Parts and the whole.
	s = save(map[string]any{"draft_id": id, "clear": ids("delivery.dns")})
	if s.Delivery == nil || s.Delivery.DNS != nil || s.Delivery.Mode != apiv1.DeliverySite {
		t.Errorf("clear delivery.dns %s", jsonOf(s.Delivery))
	}
	s = save(map[string]any{"draft_id": id, "delivery": map[string]any{"dns": map[string]any{"provider_id": dnsp}}})
	if s.Delivery.DNS == nil || s.Delivery.DNS.TTL != 0 || s.Delivery.DNS.ProviderID != dnsp {
		t.Errorf("dns again %s", jsonOf(s.Delivery))
	}
	// Files mode drops the site-only parts and is stored as absent;
	// host_from_client left on an endpoint is then an error of the preview.
	s = save(map[string]any{"draft_id": id, "delivery": map[string]any{"mode": "files"}})
	if s.Delivery != nil || !hasProblem(dv.Preview, "origin.endpoints[0].host_from_client") {
		t.Errorf("files with host_from_client: %s %+v", jsonOf(s.Delivery), dv.Preview.Problems)
	}
	s = save(map[string]any{"draft_id": id, "delivery": map[string]any{"mode": "site"}})
	if s.Delivery == nil || s.Delivery.Mode != apiv1.DeliverySite || s.Delivery.MaxBodyBytes != 0 || s.Delivery.DNS != nil {
		t.Errorf("site again %s", jsonOf(s.Delivery))
	}
	s = save(map[string]any{"draft_id": id, "clear": ids("delivery"),
		"endpoints": []any{map[string]any{"name": "app", "kind": "upstream", "url": "https://app.example.com"}}})
	if s.Delivery != nil || hasProblem(dv.Preview, "origin.endpoints[0].host_from_client") {
		t.Errorf("clear delivery %s %+v", jsonOf(s.Delivery), dv.Preview.Problems)
	}

	// Refused by the tool's schema or input checks.
	for name, c := range map[string]struct {
		args  map[string]any
		field string
	}{
		"unknown mode":   {map[string]any{"delivery": map[string]any{"mode": "stream"}}, "delivery.mode"},
		"body too small": {map[string]any{"delivery": map[string]any{"mode": "site", "max_body_bytes": 10}}, "delivery.max_body_bytes"},
		"bad families":   {map[string]any{"delivery": map[string]any{"mode": "site", "dns": map[string]any{"provider_id": dnsp, "families": "ipv6"}}}, "delivery.dns.families"},
		"set and clear":  {map[string]any{"delivery": map[string]any{"mode": "site"}, "clear": ids("delivery")}, "clear"},
	} {
		c.args["draft_id"] = id
		e := ed.fail("eridian_delivery_draft_save", c.args)
		if e.Code != apiv1.CodeInvalidArgument || !strings.HasPrefix(e.Field, c.field) {
			t.Errorf("%s: %+v", name, e)
		}
	}
	// Saved, and named by field in the preview.
	for name, c := range map[string]struct {
		args  map[string]any
		field string
	}{
		"default ttl":   {map[string]any{"delivery": map[string]any{"mode": "site"}, "cache": map[string]any{"default_ttl_seconds": 60}}, "cache.default_ttl_seconds"},
		"body in files": {map[string]any{"delivery": map[string]any{"mode": "files", "max_body_bytes": 4096}}, "delivery.max_body_bytes"},
	} {
		c.args["draft_id"] = id
		save(c.args)
		if !hasProblem(dv.Preview, c.field) {
			t.Errorf("%s: %+v", name, dv.Preview.Problems)
		}
		save(map[string]any{"draft_id": id, "clear": ids("delivery"), "cache": map[string]any{"default_ttl_seconds": 0}})
	}
}

func hasProblem(pv apiv1.ServicePreview, field string) bool {
	for _, p := range pv.Problems {
		if p.Field == field && p.Severity == apiv1.SeverityError {
			return true
		}
	}
	return false
}

// TestSiteDNSTools: eridian_delivery_site_dns reads the service's DNS
// status; eridian_delivery_site_dns_change adopts a conflicting record only
// after confirmation, needs service.edit, and dns.edit on a hosted domain.
// The controller routes are package S3's; a stand-in answers them here.
func TestSiteDNSTools(t *testing.T) {
	base := newFixture(t)
	svc := apiv1.NewID(apiv1.PrefixService)
	var (
		mu      sync.Mutex
		kind    = apiv1.DNSCloudflare
		managed = true
		adopted []apiv1.ZoneDNSAdopt
	)
	status := func() apiv1.ServiceDNSStatus {
		mu.Lock()
		defer mu.Unlock()
		st := apiv1.ServiceDNSStatus{Schema: apiv1.SchemaServiceDNSStatus, ServiceID: svc, ProviderName: "cf", ProviderKind: kind,
			Records: []apiv1.ZoneDNSRecord{
				{Name: "example.com", Type: "A", Role: apiv1.ZoneDNSRoleSite, Wanted: []string{"198.51.100.7"}, Found: []string{"203.0.113.9"},
					State: apiv1.ZoneDNSConflict, Reason: "the name has other values"},
				{Name: "www.example.com", Type: "A", Role: apiv1.ZoneDNSRoleSite, Wanted: []string{"198.51.100.7"}, Found: []string{"198.51.100.7"},
					State: apiv1.ZoneDNSInSync, Managed: true},
			}}
		if managed {
			st.DNS = &apiv1.ZoneDNS{ProviderID: apiv1.NewID(apiv1.PrefixDNSProvider), TTL: 60}
		}
		if len(adopted) > 0 {
			st.Records[0].Found, st.Records[0].State, st.Records[0].Managed = st.Records[0].Wanted, apiv1.ZoneDNSInSync, true
		}
		st.Count()
		return st
	}
	f := base.behind(map[string]http.HandlerFunc{
		"GET /api/v1/services/{id}/dns": func(w http.ResponseWriter, r *http.Request) {
			if r.PathValue("id") != svc {
				answer(w, 404, apiv1.Envelope(apiv1.NewError(apiv1.CodeNotFound, "no such service")))
				return
			}
			answer(w, 200, status())
		},
		"POST /api/v1/services/{id}/dns/adopt": func(w http.ResponseWriter, r *http.Request) {
			var req apiv1.ZoneDNSAdopt
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Validate() != nil {
				answer(w, 400, apiv1.Envelope(apiv1.NewError(apiv1.CodeInvalidArgument, "bad adopt")))
				return
			}
			mu.Lock()
			adopted = append(adopted, req)
			mu.Unlock()
			answer(w, 200, status())
		},
	})
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	reader := f.connect(f.issue(f.owner, ownerPassword, "service.read"))
	if names := reader.tools(); lacks(names, "eridian_delivery_site_dns") || has(names, "eridian_delivery_site_dns_change") {
		t.Fatalf("reader tools %v", names)
	}

	var st apiv1.ServiceDNSStatus
	reader.call("eridian_delivery_site_dns", map[string]any{"service_id": svc}, &st)
	if st.ServiceID != svc || len(st.Records) != 2 || st.Conflicts != 1 || st.InSync != 1 {
		t.Fatalf("status %+v", st)
	}
	reason(t, reader.fail("eridian_delivery_site_dns", map[string]any{"service_id": apiv1.NewID(apiv1.PrefixService)}), apiv1.CodeNotFound, "")
	reason(t, reader.fail("eridian_delivery_site_dns", map[string]any{"service_id": "zone_x"}), apiv1.CodeInvalidArgument, "")

	args := map[string]any{"service_id": svc, "action": "adopt", "name": "Example.COM", "type": "A"}
	pv := ed.preview("eridian_delivery_site_dns_change", args)
	sum := strings.Join(pv.Impact.Summary, " ")
	if !pv.Impact.Disruptive || !strings.Contains(sum, "203.0.113.9") || !strings.Contains(sum, "198.51.100.7") ||
		!strings.Contains(strings.Join(pv.Impact.Warnings, " "), "SPF") || len(adopted) != 0 {
		t.Fatalf("adopt preview %+v", pv)
	}
	var after apiv1.ServiceDNSStatus
	ed.confirm("eridian_delivery_site_dns_change", args, pv, &after)
	if len(adopted) != 1 || adopted[0].Name != "example.com" || adopted[0].Type != "A" || after.Conflicts != 0 {
		t.Fatalf("adopt applied %+v %+v", adopted, after)
	}
	reason(t, ed.fail("eridian_delivery_site_dns_change", with(args, "confirm", pv.Confirmation.Code)), apiv1.CodeFailedPrecondition, "")

	reason(t, ed.fail("eridian_delivery_site_dns_change", with(args, "name", "shop.example.com")), apiv1.CodeNotFound, "")
	reason(t, ed.fail("eridian_delivery_site_dns_change", with(args, "type", "TXT")), apiv1.CodeInvalidArgument, "")
	reason(t, ed.fail("eridian_delivery_site_dns_change", with(args, "action", "sync")), apiv1.CodeInvalidArgument, "")

	// A hosted domain (kind eridian) also needs dns.edit.
	mu.Lock()
	kind = apiv1.DNSEridian
	mu.Unlock()
	e := ed.fail("eridian_delivery_site_dns_change", args)
	if e.Code != apiv1.CodePermissionDenied || e.Details["permission"] != "dns.edit" {
		t.Errorf("hosted without dns.edit: %+v", e)
	}
	dnsEd := f.connect(f.issue(f.owner, ownerPassword, "service.read", "service.edit", "dns.read", "dns.edit"))
	dnsEd.preview("eridian_delivery_site_dns_change", args)

	// No managed DNS: nothing to adopt.
	mu.Lock()
	managed = false
	mu.Unlock()
	reason(t, ed.fail("eridian_delivery_site_dns_change", args), apiv1.CodeFailedPrecondition, "")
}

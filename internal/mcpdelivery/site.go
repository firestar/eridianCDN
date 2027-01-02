package mcpdelivery

import (
	"context"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Site delivery mode over MCP (contract v51, docs/site-mode-contract.md
// section 10): the delivery setting in drafts and the managed DNS of a
// site's domains.

const permDNSEdit = "dns.edit"

// DeliveryEdit changes a service's delivery setting. Only the fields given
// change.
type DeliveryEdit struct {
	Mode         *string    `json:"mode,omitempty" jsonschema:"files (default: the download CDN, GET and HEAD only) or site (a whole web application behind a proxy origin: every method, cookies and logins pass to the origin; only answers that are the same for everybody are cached). Switching to files drops max_body_bytes and dns"`
	MaxBodyBytes *int64     `json:"max_body_bytes,omitempty" jsonschema:"site: largest request body passed to the origin (default 33554432, 32 MiB); larger ones are answered 413"`
	DNS          *SiteDNSIn `json:"dns,omitempty" jsonschema:"site: let Eridian keep one A/AAAA set per domain listing the edges that serve the site now (when editing: unset fields keep their value; clear with clear delivery.dns)"`
}

// SiteDNSIn is the managed DNS setting of a site service (api/v1 ZoneDNS;
// same fields as ZoneDNSIn, other defaults).
type SiteDNSIn struct {
	ProviderID string `json:"provider_id,omitempty" jsonschema:"DNS provider (dnsp_..., eridian_dns_providers) whose zones cover every domain of the service; required to turn DNS management on"`
	TTL        int    `json:"ttl,omitempty" jsonschema:"record TTL in seconds (default 60, short so clients leave an edge taken out soon; 60, 300 or 3600 are typical)"`
	Adopt      *bool  `json:"adopt,omitempty" jsonschema:"replace records that already exist with other values (default false: they are reported as conflicts and left alone); with a DNS provider of kind eridian this needs permission dns.edit"`
	Families   string `json:"families,omitempty" jsonschema:"dual (default: A and AAAA when an IPv6 address is known) or ipv4 (A only)"`
}

// deliveryClearable are the delivery settings the clear input takes.
var deliveryClearable = []string{"delivery", "delivery.dns"}

// patchDelivery applies the delivery edit and clear of in to spec.
func (in *DraftSaveIn) patchDelivery(spec *apiv1.ServiceRequest) error {
	e := in.Delivery
	for _, f := range in.Clear {
		if e != nil && (f == "delivery" || (f == "delivery.dns" && e.DNS != nil)) {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s is both set and in clear; give one of them", f).WithField("clear")
		}
	}
	if e != nil {
		d := spec.Delivery.Clone()
		if d == nil {
			d = &apiv1.ServiceDelivery{}
		}
		if e.Mode != nil {
			d.Mode = apiv1.DeliveryMode(*e.Mode)
			if d.Mode == apiv1.DeliveryFiles {
				// The site-only parts go with site mode, unless the edit
				// names them (the controller then says why not).
				if e.MaxBodyBytes == nil {
					d.MaxBodyBytes = 0
				}
				if e.DNS == nil {
					d.DNS = nil
				}
			}
		}
		setp(&d.MaxBodyBytes, e.MaxBodyBytes)
		if e.DNS != nil {
			d.DNS = (*ZoneDNSIn)(e.DNS).apply(d.DNS)
		}
		spec.Delivery = d
	}
	for _, f := range in.Clear {
		switch f {
		case "delivery":
			spec.Delivery = nil
		case "delivery.dns":
			if spec.Delivery != nil {
				d := spec.Delivery.Clone()
				d.DNS = nil
				spec.Delivery = d
			}
		}
	}
	// Files mode without other settings is the service without delivery, as
	// the controller stores it.
	if d := spec.Delivery; d != nil && (d.Mode == "" || d.Mode == apiv1.DeliveryFiles) && d.MaxBodyBytes == 0 && d.DNS == nil {
		spec.Delivery = nil
	}
	return nil
}

// draftSiteSchema gives the known sets and bounds of the delivery fields.
func draftSiteSchema(in *jsonschema.Schema) {
	at(in, "delivery.mode").Enum = []any{string(apiv1.DeliveryFiles), string(apiv1.DeliverySite)}
	at(in, "delivery.dns.families").Enum = []any{apiv1.DNSFamiliesDual, apiv1.DNSFamiliesIPv4}
	bounds(in, "delivery.max_body_bytes", float64(apiv1.MinSiteMaxBody), float64(apiv1.MaxSiteMaxBody))
	bounds(in, "delivery.dns.ttl", apiv1.MinDNSTTL, apiv1.MaxDNSTTL)
}

// siteNotes says what a draft's delivery setting means for the user.
func siteNotes(s *apiv1.ServiceRequest) []string {
	if !s.Delivery.Site() {
		return nil
	}
	notes := []string{"site mode: edges answer the service's domains themselves (no zone route, no lookup redirect); only GET and HEAD without " +
		"Cookie and Authorization can be cached, and only answers with their own cache headers (or a path rule with cache ttl). See guide topic site-mode."}
	if s.Delivery.DNS == nil {
		notes = append(notes, "site mode without delivery.dns: point each domain's DNS at the edges yourself; test each edge with a fixed address first")
	}
	return notes
}

// ---- managed DNS of site domains (section 5.2) ----

// SiteServiceIn names a site service.
type SiteServiceIn struct {
	ServiceID string `json:"service_id" jsonschema:"site service ID (svc_...)"`
}

// SiteDNSChangeIn runs a managed DNS action on a site service.
type SiteDNSChangeIn struct {
	ServiceID string `json:"service_id" jsonschema:"site service ID (svc_...)"`
	Action    string `json:"action" jsonschema:"adopt: take over one record that holds other values (name and type)"`
	Name      string `json:"name" jsonschema:"record name, one of the service's domains, e.g. www.example.com"`
	Type      string `json:"type" jsonschema:"A or AAAA"`
	Confirm   string `json:"confirm,omitempty"`
}

// SiteDNSPreview is a site service's DNS status and the record taken over.
type SiteDNSPreview struct {
	Status apiv1.ServiceDNSStatus `json:"status"`
	Record *apiv1.ZoneDNSRecord   `json:"record,omitempty"`
}

func (m *module) siteDNS(r *mcpserver.Registry) {
	g := mcpserver.GroupDelivery
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_site_dns", Title: "Site DNS records", Group: g,
		Permissions: []string{permServiceRead}, ReadOnly: true,
		Description: "Show the address records Eridian manages for a site service (delivery mode site with delivery.dns): per domain and type " +
			"(A, AAAA) the wanted values (public addresses of the edges serving the site now: online, released, not draining, not in " +
			"maintenance, supporting site delivery), the found values, the state (in_sync, pending, conflict, error, no_address, removing, " +
			"kept: no edge may serve the site, so the last values stay rather than an empty set) with the reason, counts, the provider and " +
			"the last and next sync. The controller checks on every fleet change and at least every 5 minutes. Guide topic site-mode."},
		func(ctx context.Context, c *mcpserver.Call, in SiteServiceIn) (apiv1.ServiceDNSStatus, error) {
			if err := validID(in.ServiceID, apiv1.PrefixService, "service_id"); err != nil {
				return apiv1.ServiceDNSStatus{}, err
			}
			var st apiv1.ServiceDNSStatus
			err := get(ctx, c, "/api/v1/services/"+esc(in.ServiceID)+"/dns", nil, &st)
			st.Records = orEmpty(st.Records)
			return st, err
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_site_dns_change", Title: "Adopt a site DNS record", Group: g,
		Permissions: []string{permServiceEdit}, Destructive: true,
		Description: "adopt takes over one conflicting record of a site service (name, type; see eridian_delivery_site_dns): its current " +
			"values are replaced by the addresses of the serving edges and Eridian manages it from then on. Returns the found and wanted " +
			"values and a confirmation code first; call again with confirm=<code> after the user approved. On a DNS provider of kind " +
			"eridian (hosted domain) adopt also needs permission dns.edit (permission_denied otherwise). Returns the service's DNS status.",
		Schema: schemas(confirmSchema, enumOf("action", "adopt"), enumOf("type", "A", "AAAA"))}, m.siteDNSChange)
}

func (m *module) siteDNSChange(ctx context.Context, c *mcpserver.Call, in SiteDNSChangeIn) (Change[SiteDNSPreview, apiv1.ServiceDNSStatus], error) {
	type out = Change[SiteDNSPreview, apiv1.ServiceDNSStatus]
	if err := validID(in.ServiceID, apiv1.PrefixService, "service_id"); err != nil {
		return out{}, err
	}
	if in.Action != "adopt" {
		return out{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown action %q (adopt)", in.Action).WithField("action")
	}
	p := "/api/v1/services/" + esc(in.ServiceID) + "/dns"
	req := apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: apiv1.NormalizeDomain(in.Name), Type: in.Type}
	if err := req.Validate(); err != nil {
		return out{}, err
	}
	var pv SiteDNSPreview
	if err := get(ctx, c, p, nil, &pv.Status); err != nil {
		return out{}, err
	}
	if pv.Status.DNS == nil {
		return out{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "service %s does not manage DNS (set delivery.dns with eridian_delivery_draft_save and publish)", in.ServiceID).
			WithField("service_id")
	}
	if pv.Status.ProviderKind == apiv1.DNSEridian && !c.Has(permDNSEdit) {
		return out{}, apiv1.Errorf(apiv1.CodePermissionDenied, "adopting a record of a hosted domain (DNS provider kind eridian) also needs %s", permDNSEdit).
			WithDetail("permission", permDNSEdit).WithDetail("reason", "missing_permission")
	}
	for i, r := range pv.Status.Records {
		if r.Name == req.Name && r.Type == req.Type && r.Role != apiv1.ZoneDNSRoleStale {
			pv.Record = &pv.Status.Records[i]
		}
	}
	if pv.Record == nil {
		return out{}, apiv1.Errorf(apiv1.CodeNotFound, "service %s wants no %s record %s (see eridian_delivery_site_dns)", in.ServiceID, req.Type, req.Name).
			WithField("name")
	}
	rec := pv.Record
	imp := Impact{Action: "adopt " + req.Type + " " + req.Name + " for site service " + in.ServiceID, Disruptive: true,
		Summary: []string{"replace " + fmtAny(rec.Found) + " with " + fmtAny(rec.Wanted) + "; Eridian manages the record from then on " +
			"(and deletes it when the service leaves site mode, drops delivery.dns or the domain)",
			"visitors resolving " + req.Name + " reach the site's edges instead of the old address once caches expire"}}
	if rec.Managed {
		imp.Warnings = append(imp.Warnings, "Eridian already manages this record (state "+string(rec.State)+")")
	}
	if len(rec.Wanted) == 0 {
		imp.Warnings = append(imp.Warnings, "no edge serves the site now; nothing is written until one does")
	}
	if req.Type == "A" && isApex(req.Name) {
		imp.Warnings = append(imp.Warnings, "if mail for "+req.Name+" is sent from the old address, its SPF record (a or ip4 entries) must still allow it")
	}
	return run(ctx, m, c, in.Confirm, plan[SiteDNSPreview, apiv1.ServiceDNSStatus]{impact: imp, preview: pv,
		bind: []any{in.ServiceID, req.Name, req.Type, strings.Join(rec.Found, ","), strings.Join(rec.Wanted, ",")},
		apply: func(ctx context.Context, _ string) (apiv1.ServiceDNSStatus, error) {
			var st apiv1.ServiceDNSStatus
			err := post(ctx, c, p+"/adopt", 0, req, &st)
			return st, err
		}})
}

// isApex guesses whether name is a registered domain's apex (two labels,
// e.g. example.com). Only a hint for the SPF warning.
func isApex(name string) bool {
	return strings.Count(strings.TrimSuffix(name, "."), ".") == 1
}

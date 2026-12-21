package mcpdelivery

import (
	"context"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// ZoneDNSChangeIn runs a managed DNS action on a zone route (v41).
type ZoneDNSChangeIn struct {
	ZoneID  string `json:"zone_id" jsonschema:"zone route ID (zone_...)"`
	Action  string `json:"action" jsonschema:"sync: check and write the zone's records now; adopt: take over one record that holds other values (name and type)"`
	Name    string `json:"name,omitempty" jsonschema:"adopt: record name, e.g. sfo-edge-01.cdn.example.com"`
	Type    string `json:"type,omitempty" jsonschema:"adopt: A or AAAA"`
	Confirm string `json:"confirm,omitempty"`
}

// ZoneDNSChangePreview is the zone's DNS status and, for adopt, the
// record taken over.
type ZoneDNSChangePreview struct {
	Status apiv1.ZoneDNSStatus  `json:"status"`
	Record *apiv1.ZoneDNSRecord `json:"record,omitempty"`
}

func (m *module) zoneDNS(r *mcpserver.Registry) {
	g := mcpserver.GroupDelivery
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone_dns", Title: "Zone DNS records", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "Show the address records Eridian manages for a zone route with dns set: per name and type (A, AAAA) the role " +
			"(zone hostname -> lookups, edge, fallback_edge, stale being removed), the nodes, wanted and found values, state (in_sync, " +
			"pending, conflict, error, no_address, removing) with the reason, whether Eridian manages it, counts, the provider and the " +
			"last and next sync."},
		func(ctx context.Context, c *mcpserver.Call, in ZoneIn) (apiv1.ZoneDNSStatus, error) {
			if err := validID(in.ZoneID, apiv1.PrefixZone, "zone_id"); err != nil {
				return apiv1.ZoneDNSStatus{}, err
			}
			var st apiv1.ZoneDNSStatus
			err := get(ctx, c, "/api/v1/zones/"+esc(in.ZoneID)+"/dns", nil, &st)
			return st, err
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone_dns_change", Title: "Sync or adopt zone DNS records", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "sync checks the zone's records at the DNS provider and writes what is missing or wrong now (applies at once; " +
			"conflicts stay conflicts). adopt takes over one conflicting record (name, type): its current values are replaced by the " +
			"wanted ones and Eridian manages it from then on; returns the found and wanted values and a confirmation code first; call " +
			"again with confirm=<code> after the user approved. Both return the zone's DNS status.",
		Schema: schemas(confirmSchema, enumOf("action", "sync", "adopt"), enumOf("type", "A", "AAAA"))}, m.zoneDNSChange)
}

func (m *module) zoneDNSChange(ctx context.Context, c *mcpserver.Call, in ZoneDNSChangeIn) (Change[ZoneDNSChangePreview, apiv1.ZoneDNSStatus], error) {
	type out = Change[ZoneDNSChangePreview, apiv1.ZoneDNSStatus]
	if err := validID(in.ZoneID, apiv1.PrefixZone, "zone_id"); err != nil {
		return out{}, err
	}
	p := "/api/v1/zones/" + esc(in.ZoneID) + "/dns"
	var pv ZoneDNSChangePreview
	if err := get(ctx, c, p, nil, &pv.Status); err != nil {
		return out{}, err
	}
	switch in.Action {
	case "sync":
		if in.Name != "" || in.Type != "" {
			return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "name and type apply to adopt").WithField("name")
		}
		imp := Impact{Action: "sync DNS records of zone " + in.ZoneID,
			Summary: []string{"reads every managed name at the DNS provider and writes missing or changed records Eridian manages; " +
				"removes records no longer wanted; conflicts are left alone"}}
		return run(ctx, m, c, "", plan[ZoneDNSChangePreview, apiv1.ZoneDNSStatus]{impact: imp, preview: pv, direct: true,
			apply: func(ctx context.Context, _ string) (apiv1.ZoneDNSStatus, error) {
				var st apiv1.ZoneDNSStatus
				err := post(ctx, c, p+"/sync", 0, nil, &st)
				return st, err
			}})
	case "adopt":
		req := apiv1.ZoneDNSAdopt{Schema: apiv1.SchemaZoneDNSAdopt, Name: apiv1.NormalizeDomain(in.Name), Type: in.Type}
		if err := req.Validate(); err != nil {
			return out{}, err
		}
		for i, r := range pv.Status.Records {
			if r.Name == req.Name && r.Type == req.Type && r.Role != apiv1.ZoneDNSRoleStale {
				pv.Record = &pv.Status.Records[i]
			}
		}
		if pv.Record == nil {
			return out{}, apiv1.Errorf(apiv1.CodeNotFound, "zone %s wants no %s record %s (see eridian_zone_dns)", in.ZoneID, req.Type, req.Name).WithField("name")
		}
		rec := pv.Record
		imp := Impact{Action: "adopt " + req.Type + " " + req.Name + " for zone " + in.ZoneID, Disruptive: true,
			Summary: []string{"replace " + fmtAny(rec.Found) + " with " + fmtAny(rec.Wanted) + "; Eridian manages the record from then on " +
				"(and deletes it when the zone no longer wants it)"}}
		if rec.Managed {
			imp.Warnings = append(imp.Warnings, "Eridian already manages this record (state "+string(rec.State)+")")
		}
		if len(rec.Wanted) == 0 {
			imp.Warnings = append(imp.Warnings, "no node has an address for this record yet; nothing is written until one does")
		}
		return run(ctx, m, c, in.Confirm, plan[ZoneDNSChangePreview, apiv1.ZoneDNSStatus]{impact: imp, preview: pv,
			bind: []any{in.ZoneID, req.Name, req.Type, strings.Join(rec.Found, ","), strings.Join(rec.Wanted, ",")},
			apply: func(ctx context.Context, _ string) (apiv1.ZoneDNSStatus, error) {
				var st apiv1.ZoneDNSStatus
				err := post(ctx, c, p+"/adopt", 0, req, &st)
				return st, err
			}})
	}
	return out{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown action %q (sync or adopt)", in.Action).WithField("action")
}

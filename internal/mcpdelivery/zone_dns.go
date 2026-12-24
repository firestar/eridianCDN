package mcpdelivery

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// ZoneDNSChangeIn runs a managed DNS action on a zone route (v41).
type ZoneDNSChangeIn struct {
	ZoneID  string `json:"zone_id" jsonschema:"zone route ID (zone_...)"`
	Action  string `json:"action" jsonschema:"sync: check and write the zone's records now; adopt: take over one record that holds other values (name and type); remove_previous: delete the records kept at the zone's previous DNS provider"`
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
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone_dns_change", Title: "Sync, adopt or remove previous zone DNS records", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "sync checks the zone's records at the DNS provider and writes what is missing or wrong now (applies at once; " +
			"conflicts stay conflicts). adopt takes over one conflicting record (name, type): its current values are replaced by the " +
			"wanted ones and Eridian manages it from then on; returns the found and wanted values and a confirmation code first; call " +
			"again with confirm=<code> after the user approved; on a DNS provider of kind eridian (hosted domain) adopt also needs " +
			"permission dns.edit (permission_denied otherwise). remove_previous deletes the records Eridian kept at the zone's previous " +
			"DNS provider after the zone moved to another one (eridian_zone_dns role stale, reason naming the previous provider; for " +
			"example from Cloudflare to a hosted domain): confirm-gated like adopt; do it once the domain's delegation moved; the " +
			"controller refuses (failed_precondition, details reason not_in_sync and records) while a replacement record is not in " +
			"sync. All return the zone's DNS status.",
		Schema: schemas(confirmSchema, enumOf("action", "sync", "adopt", "remove_previous"), enumOf("type", "A", "AAAA"))}, m.zoneDNSChange)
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
	case "remove_previous":
		if in.Name != "" || in.Type != "" {
			return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "name and type apply to adopt").WithField("name")
		}
		kept, blocked := previousRecords(pv.Status)
		if len(kept) == 0 {
			return out{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "zone %s keeps no records at a previous DNS provider (see eridian_zone_dns: role stale, "+
				"reason naming the previous provider)", in.ZoneID)
		}
		imp := Impact{Action: "remove the records zone " + in.ZoneID + " kept at its previous DNS provider", Disruptive: true,
			Summary: []string{"delete " + strings.Join(kept, ", ") + " at the previous DNS provider",
				"do this once the domain's delegation points at the new provider: resolvers still asking the previous one get no answer for these names"}}
		if len(blocked) > 0 {
			imp.Warnings = append(imp.Warnings, "not in sync at the new provider yet: "+strings.Join(blocked, ", ")+
				"; the controller refuses (failed_precondition, details reason not_in_sync) until they are: run action sync and try again")
		}
		return run(ctx, m, c, in.Confirm, plan[ZoneDNSChangePreview, apiv1.ZoneDNSStatus]{impact: imp, preview: pv,
			bind: []any{in.ZoneID, "remove_previous", strings.Join(kept, ",")},
			apply: func(ctx context.Context, _ string) (apiv1.ZoneDNSStatus, error) {
				var st apiv1.ZoneDNSStatus
				err := c.Controller.Call(ctx, mcpserver.Request{Method: http.MethodPost, Path: p + "/sync",
					Query: url.Values{"remove_previous": {"true"}}}, &st)
				return st, err
			}})
	}
	return out{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown action %q (sync, adopt or remove_previous)", in.Action).WithField("action")
}

// previousRecords lists the records a zone kept at its previous DNS
// provider (contract v48 section 11.1: role stale, reason naming the
// previous provider) as "name type", and the replacement records at the
// new provider that are not in sync yet as "name type (state)", which make
// the controller refuse remove_previous.
func previousRecords(st apiv1.ZoneDNSStatus) (kept, blocked []string) {
	cur := map[string]apiv1.ZoneDNSState{}
	for _, r := range st.Records {
		if r.Role != apiv1.ZoneDNSRoleStale {
			cur[r.Name+" "+r.Type] = r.State
		}
	}
	for _, r := range st.Records {
		if r.Role != apiv1.ZoneDNSRoleStale || !strings.Contains(r.Reason, "previous DNS provider") {
			continue
		}
		k := r.Name + " " + r.Type
		kept = append(kept, k)
		if s, ok := cur[k]; ok && s != apiv1.ZoneDNSInSync {
			blocked = append(blocked, k+" ("+string(s)+")")
		}
	}
	return kept, blocked
}

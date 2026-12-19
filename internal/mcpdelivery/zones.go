package mcpdelivery

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// ZonesIn lists zone routes.
type ZonesIn struct {
	ServiceID string `json:"service_id,omitempty" jsonschema:"only routes of this service"`
	Cursor    string `json:"cursor,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// ZoneIn names a zone route.
type ZoneIn struct {
	ZoneID string `json:"zone_id" jsonschema:"zone route ID (zone_...)"`
}

// ZoneSaveIn creates a zone route or changes one. When editing, unset
// fields keep their current value.
type ZoneSaveIn struct {
	ZoneID           string   `json:"zone_id,omitempty" jsonschema:"edit this route (zone_...); omit to create one"`
	ServiceID        string   `json:"service_id,omitempty" jsonschema:"service routed (svc_...); required to create"`
	SiteID           string   `json:"site_id,omitempty" jsonschema:"site whose lookups answer (site_...); required to create"`
	Hostname         string   `json:"hostname,omitempty" jsonschema:"zone host name the lookups answer, e.g. sfo.cdn.example.com (DNS is not changed)"`
	EdgeDomain       string   `json:"edge_domain,omitempty" jsonschema:"parent domain of edge host names clients are redirected to"`
	LookupNodeIDs    []string `json:"lookup_node_ids,omitempty" jsonschema:"lookup nodes of the site answering the host name (two or more avoid a single point of failure)"`
	Strategy         string   `json:"strategy,omitempty"`
	FallbackSiteID   string   `json:"fallback_site_id,omitempty" jsonschema:"one other site used when no local edge can serve"`
	ClearFallback    bool     `json:"clear_fallback,omitempty" jsonschema:"remove the fallback site"`
	ExpectedRevision uint64   `json:"expected_revision,omitempty" jsonschema:"when editing: fail unless the route is still at this revision"`
	Confirm          string   `json:"confirm,omitempty"`
}

// ZonePreview is a zone route change.
type ZonePreview struct {
	Current  *apiv1.ZoneRoute       `json:"current,omitempty"`
	Proposed apiv1.ZoneRouteRequest `json:"proposed"`
	Changes  []FieldChange          `json:"changes"`
}

// ZoneDeleteIn deletes a zone route.
type ZoneDeleteIn struct {
	ZoneID           string `json:"zone_id" jsonschema:"zone route ID (zone_...)"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty" jsonschema:"fail unless the route is still at this revision"`
	Confirm          string `json:"confirm,omitempty"`
}

// RouteTestIn tests one URL of a zone.
type RouteTestIn struct {
	ZoneID       string   `json:"zone_id" jsonschema:"zone route ID (zone_...)"`
	Path         string   `json:"path" jsonschema:"request path with optional query, e.g. /share/test/file.jpg?v=2"`
	Method       string   `json:"method,omitempty" jsonschema:"GET (default) or HEAD"`
	LookupNodeID string   `json:"lookup_node_id,omitempty" jsonschema:"ask this lookup of the zone (default: the first with a listener)"`
	TraceOnly    bool     `json:"trace_only,omitempty" jsonschema:"ask the lookup only; do not follow the redirect to the edge"`
	Simulate     string   `json:"simulate,omitempty" jsonschema:"answer as if this failure happened (only this traced request is affected)"`
	SimNodeIDs   []string `json:"simulate_node_ids,omitempty" jsonschema:"nodes the simulated failure applies to (default: the normal choice)"`
}

var strategies = func() []string {
	out := make([]string, len(apiv1.RoutingStrategies))
	for i, s := range apiv1.RoutingStrategies {
		out[i] = string(s)
	}
	return out
}()

func (m *module) zones(r *mcpserver.Registry) {
	g := mcpserver.GroupDelivery
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zones", Title: "List zone routes", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true, Schema: mcpserver.PageSchema,
		Description: "List zone routes: which lookup nodes of a site answer a zone host name for a service, the edge domain, " +
			"routing strategy and fallback site. Optionally only one service's routes. Paginated."},
		func(ctx context.Context, c *mcpserver.Call, in ZonesIn) (mcpserver.Page[apiv1.ZoneRoute], error) {
			q := url.Values{}
			if in.ServiceID != "" {
				if err := validID(in.ServiceID, apiv1.PrefixService, "service_id"); err != nil {
					return mcpserver.Page[apiv1.ZoneRoute]{}, err
				}
				q.Set("service_id", in.ServiceID)
			}
			return mcpserver.ListControllerPage[apiv1.ZoneRoute](ctx, c.Controller, "/api/v1/zones", q, in.Cursor, in.Limit)
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone", Title: "Zone route detail", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "Show one zone route with its revision."},
		func(ctx context.Context, c *mcpserver.Call, in ZoneIn) (apiv1.ZoneRoute, error) {
			if err := validID(in.ZoneID, apiv1.PrefixZone, "zone_id"); err != nil {
				return apiv1.ZoneRoute{}, err
			}
			var z apiv1.ZoneRoute
			err := get(ctx, c, "/api/v1/zones/"+esc(in.ZoneID), nil, &z)
			return z, err
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone_save", Title: "Create or change a zone route", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "Create a zone route (applies at once: lookups answer the host name once DNS points it at them; DNS is never changed " +
			"here) or change one. Changing a live route is disruptive: without confirm it returns the field changes and a confirmation " +
			"code; call again with confirm=<code> after the user approved.",
		Schema: schemas(confirmSchema, enumOf("strategy", strategies...))}, m.zoneSave)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone_delete", Title: "Delete a zone route", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "Delete a zone route: its lookups stop answering the host name. Returns the impact and a confirmation code; " +
			"call again with confirm=<code>.", Schema: confirmSchema}, m.zoneDelete)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone_test", Title: "Test a zone URL", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "Send a real request for one URL of a zone to one of its lookups and follow the redirect to the chosen edge: outcome " +
			"(served, rejected, edge_failed, lookup_unreachable), both hops with status, headers and body digest, and the lookup's trace " +
			"(candidates, why each was rejected, the selected edge). simulate answers as if edges or lookups had failed without touching production.",
		Schema: schemas(enumOf("method", http.MethodGet, http.MethodHead), enumOf("simulate", string(apiv1.SimEdgeOffline),
			string(apiv1.SimEdgeStale), string(apiv1.SimSiteUnavailable), string(apiv1.SimLookupOffline)))},
		func(ctx context.Context, c *mcpserver.Call, in RouteTestIn) (apiv1.RouteTest, error) {
			if err := validID(in.ZoneID, apiv1.PrefixZone, "zone_id"); err != nil {
				return apiv1.RouteTest{}, err
			}
			req := apiv1.RouteTestRequest{Schema: apiv1.SchemaRouteTestRequest, Path: in.Path, Method: in.Method,
				LookupNodeID: in.LookupNodeID, TraceOnly: in.TraceOnly}
			if in.Simulate != "" {
				req.Simulate = &apiv1.RouteSimulation{Scenario: apiv1.SimScenario(in.Simulate), NodeIDs: in.SimNodeIDs}
			} else if len(in.SimNodeIDs) > 0 {
				return apiv1.RouteTest{}, apiv1.NewError(apiv1.CodeInvalidArgument, "simulate_node_ids needs simulate").WithField("simulate_node_ids")
			}
			if err := req.Validate(); err != nil {
				return apiv1.RouteTest{}, err
			}
			var res apiv1.RouteTest
			err := post(ctx, c, "/api/v1/zones/"+esc(in.ZoneID)+"/test", 0, req, &res)
			return res, err
		})
}

func zoneRequest(z apiv1.ZoneRoute) apiv1.ZoneRouteRequest {
	return apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: z.ServiceID, SiteID: z.SiteID, Hostname: z.Hostname,
		EdgeDomain: z.EdgeDomain, LookupNodeIDs: z.LookupNodeIDs, Strategy: z.Strategy, FallbackSiteID: z.FallbackSiteID}
}

func zoneChanges(cur, next apiv1.ZoneRoute) []FieldChange {
	var ch []FieldChange
	add := func(f string, a, b any, same bool) {
		if !same {
			ch = append(ch, FieldChange{Field: f, From: a, To: b})
		}
	}
	add("service_id", cur.ServiceID, next.ServiceID, cur.ServiceID == next.ServiceID)
	add("site_id", cur.SiteID, next.SiteID, cur.SiteID == next.SiteID)
	add("hostname", cur.Hostname, next.Hostname, cur.Hostname == next.Hostname)
	add("edge_domain", cur.EdgeDomain, next.EdgeDomain, cur.EdgeDomain == next.EdgeDomain)
	add("lookup_node_ids", cur.LookupNodeIDs, next.LookupNodeIDs, slices.Equal(cur.LookupNodeIDs, next.LookupNodeIDs))
	add("strategy", cur.Strategy, next.Strategy, cur.Strategy == next.Strategy)
	add("fallback_site_id", cur.FallbackSiteID, next.FallbackSiteID, cur.FallbackSiteID == next.FallbackSiteID)
	return ch
}

func (m *module) zoneSave(ctx context.Context, c *mcpserver.Call, in ZoneSaveIn) (Change[ZonePreview, apiv1.ZoneRoute], error) {
	type out = Change[ZonePreview, apiv1.ZoneRoute]
	if in.FallbackSiteID != "" && in.ClearFallback {
		return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "set fallback_site_id or clear_fallback, not both").WithField("clear_fallback")
	}
	if in.ZoneID == "" {
		if in.ExpectedRevision != 0 || in.Confirm != "" {
			return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "expected_revision and confirm apply when changing a route (zone_id)").WithField("zone_id")
		}
		req := apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: in.ServiceID, SiteID: in.SiteID, Hostname: in.Hostname,
			EdgeDomain: in.EdgeDomain, LookupNodeIDs: in.LookupNodeIDs, Strategy: apiv1.RoutingStrategy(in.Strategy), FallbackSiteID: in.FallbackSiteID}
		if err := req.Validate(); err != nil {
			return out{}, err
		}
		next := req.Route("", 0)
		imp := Impact{Action: "create zone route " + next.Hostname + " for service " + next.ServiceID,
			Summary: []string{"lookups " + strings.Join(next.LookupNodeIDs, ", ") + " answer " + next.Hostname + " and redirect to edges under " +
				next.EdgeDomain + " (" + string(next.Strategy) + ")", "point DNS for " + next.Hostname + " at those lookups to send traffic (not done here)"}}
		return run(ctx, m, c, "", plan[ZonePreview, apiv1.ZoneRoute]{impact: imp, direct: true,
			preview: ZonePreview{Proposed: req, Changes: zoneChanges(apiv1.ZoneRoute{}, next)},
			apply: func(ctx context.Context, _ string) (apiv1.ZoneRoute, error) {
				var z apiv1.ZoneRoute
				err := post(ctx, c, "/api/v1/zones", 0, req, &z)
				return z, err
			}})
	}
	if err := validID(in.ZoneID, apiv1.PrefixZone, "zone_id"); err != nil {
		return out{}, err
	}
	var cur apiv1.ZoneRoute
	p := "/api/v1/zones/" + esc(in.ZoneID)
	if err := get(ctx, c, p, nil, &cur); err != nil {
		return out{}, err
	}
	if err := expect(apiv1.ResourceZone, cur.ID, in.ExpectedRevision, cur.Revision); err != nil {
		return out{}, err
	}
	req := zoneRequest(cur)
	setIf := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	setIf(&req.ServiceID, in.ServiceID)
	setIf(&req.SiteID, in.SiteID)
	setIf(&req.Hostname, in.Hostname)
	setIf(&req.EdgeDomain, in.EdgeDomain)
	setIf(&req.FallbackSiteID, in.FallbackSiteID)
	if in.LookupNodeIDs != nil {
		req.LookupNodeIDs = in.LookupNodeIDs
	}
	if in.Strategy != "" {
		req.Strategy = apiv1.RoutingStrategy(in.Strategy)
	}
	if in.ClearFallback {
		req.FallbackSiteID = ""
	}
	if err := req.Validate(); err != nil {
		return out{}, err
	}
	next := req.Route(cur.ID, cur.Revision)
	changes := zoneChanges(cur, next)
	if len(changes) == 0 {
		return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "nothing to change: every field equals the current route").WithField("zone_id")
	}
	imp := Impact{Action: "change zone route " + cur.ID + " (" + cur.Hostname + ")", Disruptive: true}
	for _, ch := range changes {
		imp.Summary = append(imp.Summary, ch.Field+": "+fmtAny(ch.From)+" -> "+fmtAny(ch.To))
	}
	if next.Hostname != cur.Hostname {
		imp.Warnings = append(imp.Warnings, "lookups stop answering "+cur.Hostname+" at once; clients still resolving it fail until DNS points at "+next.Hostname)
	}
	if lost := removed(cur.LookupNodeIDs, next.LookupNodeIDs); len(lost) > 0 {
		imp.Warnings = append(imp.Warnings, "lookups "+strings.Join(lost, ", ")+" stop answering; remove them from DNS first")
	}
	if next.ServiceID != cur.ServiceID {
		imp.Warnings = append(imp.Warnings, "the host name starts routing a different service")
	}
	return run(ctx, m, c, in.Confirm, plan[ZonePreview, apiv1.ZoneRoute]{impact: imp,
		preview: ZonePreview{Current: &cur, Proposed: req, Changes: changes},
		bind:    []any{cur.ID, cur.Revision, next},
		apply: func(ctx context.Context, _ string) (apiv1.ZoneRoute, error) {
			var z apiv1.ZoneRoute
			err := send(ctx, c, http.MethodPut, p, cur.Revision, req, &z)
			return z, err
		}})
}

func fmtAny(v any) string {
	switch x := v.(type) {
	case nil:
		return "(none)"
	case []string:
		if len(x) == 0 {
			return "(none)"
		}
		return strings.Join(x, ",")
	case apiv1.RoutingStrategy:
		return string(x)
	case string:
		if x == "" {
			return "(none)"
		}
		return x
	}
	return "?"
}

func (m *module) zoneDelete(ctx context.Context, c *mcpserver.Call, in ZoneDeleteIn) (Change[apiv1.ZoneRoute, Deleted], error) {
	type out = Change[apiv1.ZoneRoute, Deleted]
	if err := validID(in.ZoneID, apiv1.PrefixZone, "zone_id"); err != nil {
		return out{}, err
	}
	var z apiv1.ZoneRoute
	p := "/api/v1/zones/" + esc(in.ZoneID)
	if err := get(ctx, c, p, nil, &z); err != nil {
		return out{}, err
	}
	if err := expect(apiv1.ResourceZone, z.ID, in.ExpectedRevision, z.Revision); err != nil {
		return out{}, err
	}
	imp := Impact{Action: "delete zone route " + z.ID + " (" + z.Hostname + ")", Disruptive: true,
		Summary: []string{"lookups " + strings.Join(z.LookupNodeIDs, ", ") + " stop answering " + z.Hostname + " for service " + z.ServiceID + " at once",
			"the service itself stays published on its edges; DNS records are not changed"}}
	return run(ctx, m, c, in.Confirm, plan[apiv1.ZoneRoute, Deleted]{impact: imp, preview: z,
		bind: []any{z.ID, z.Revision},
		apply: func(ctx context.Context, _ string) (Deleted, error) {
			if err := send(ctx, c, http.MethodDelete, p, z.Revision, nil, nil); err != nil {
				return Deleted{}, err
			}
			return Deleted{Kind: string(apiv1.ResourceZone), ID: z.ID, Deleted: true}, nil
		}})
}

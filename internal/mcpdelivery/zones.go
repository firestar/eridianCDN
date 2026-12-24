package mcpdelivery

import (
	"context"
	"fmt"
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
	ZoneID           string     `json:"zone_id,omitempty" jsonschema:"edit this route (zone_...); omit to create one"`
	ServiceID        string     `json:"service_id,omitempty" jsonschema:"service routed (svc_...); required to create"`
	Scope            string     `json:"scope,omitempty" jsonschema:"site (default: lookups of one site route to its edges, one fallback site) or global (lookups in any site send each client to the nearest site with an eligible edge, by IP geolocation)"`
	SiteID           string     `json:"site_id,omitempty" jsonschema:"site whose lookups answer (site_...); required to create a site zone, not for global zones"`
	SiteIDs          []string   `json:"site_ids,omitempty" jsonschema:"global zones: only these sites (site_...); default every site with an eligible edge"`
	ClearSiteIDs     bool       `json:"clear_site_ids,omitempty" jsonschema:"global zones: serve every site again"`
	Hostname         string     `json:"hostname,omitempty" jsonschema:"zone host name the lookups answer, e.g. sfo.cdn.example.com (DNS changes only with dns)"`
	EdgeDomain       string     `json:"edge_domain,omitempty" jsonschema:"parent domain of edge host names clients are redirected to"`
	LookupNodeIDs    []string   `json:"lookup_node_ids,omitempty" jsonschema:"lookup nodes answering the host name: of the site (site zones) or of any site (global zones); two or more avoid a single point of failure"`
	Strategy         string     `json:"strategy,omitempty"`
	FallbackSiteID   string     `json:"fallback_site_id,omitempty" jsonschema:"one other site used when no local edge can serve"`
	ClearFallback    bool       `json:"clear_fallback,omitempty" jsonschema:"remove the fallback site"`
	DNS              *ZoneDNSIn `json:"dns,omitempty" jsonschema:"let Eridian keep the A/AAAA records of the host name and edge hosts through a DNS provider (when editing: unset fields keep their value)"`
	ClearDNS         bool       `json:"clear_dns,omitempty" jsonschema:"stop managing DNS records: Eridian deletes the records it created or adopted for this zone"`
	ExpectedRevision uint64     `json:"expected_revision,omitempty" jsonschema:"when editing: fail unless the route is still at this revision"`
	Confirm          string     `json:"confirm,omitempty"`
}

// ZoneDNSIn is a zone route's managed DNS setting (api/v1 ZoneDNS).
type ZoneDNSIn struct {
	ProviderID string `json:"provider_id,omitempty" jsonschema:"DNS provider (dnsp_..., eridian_dns_providers) whose zones cover the host name and edge domain; required to turn DNS management on"`
	TTL        int    `json:"ttl,omitempty" jsonschema:"record TTL in seconds (default 300; 60, 300 or 3600 are typical)"`
	Adopt      *bool  `json:"adopt,omitempty" jsonschema:"replace records that already exist with other values (default false: they are reported as conflicts and left alone); with a DNS provider of kind eridian this needs permission dns.edit"`
	Families   string `json:"families,omitempty" jsonschema:"dual (default: A and AAAA when an IPv6 address is known) or ipv4 (A only)"`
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
	ZoneID        string `json:"zone_id" jsonschema:"zone route ID (zone_...)"`
	Path          string `json:"path" jsonschema:"request path with optional query, e.g. /share/test/file.jpg?v=2"`
	Method        string `json:"method,omitempty" jsonschema:"GET (default) or HEAD"`
	LookupNodeID  string `json:"lookup_node_id,omitempty" jsonschema:"ask this lookup of the zone (default: the first with a listener)"`
	TraceOnly     bool   `json:"trace_only,omitempty" jsonschema:"ask the lookup only; do not follow the redirect to the edge"`
	ClientNetwork string `json:"client_network,omitempty" jsonschema:"test as a client on this network: public (never sent to internal-only edges; such edges are rejected as internal_only) or internal; default: as the controller, usually internal"`
	Simulate      string `json:"simulate,omitempty" jsonschema:"answer as if this failure happened (only this traced request is affected); combined: the failures named in down_site_ids, offline_edge_ids, stale_edge_ids and offline_lookup_ids at once"`
	// Global zones (contract v44): a stand-in client.
	ClientIP        string   `json:"client_ip,omitempty" jsonschema:"global zones: test as a client at this IP address (located in the lookup's geolocation database)"`
	ClientLatitude  *float64 `json:"client_latitude,omitempty" jsonschema:"global zones: test as a client at this latitude (with client_longitude), e.g. Frankfurt 50.11"`
	ClientLongitude *float64 `json:"client_longitude,omitempty" jsonschema:"global zones: test as a client at this longitude (with client_latitude), e.g. Frankfurt 8.68"`
	SimNodeIDs      []string `json:"simulate_node_ids,omitempty" jsonschema:"nodes the simulated failure applies to (default: the normal choice; not with combined)"`
	// Combined failure sets (simulate=combined, implied when any is set).
	DownSiteIDs      []string `json:"down_site_ids,omitempty" jsonschema:"combined: sites whose every edge is offline (site_...); only the sites the zone consults matter (its site and fallback site, or a global zone's sites)"`
	OfflineEdgeIDs   []string `json:"offline_edge_ids,omitempty" jsonschema:"combined: edges that answer no status probes (node_...)"`
	StaleEdgeIDs     []string `json:"stale_edge_ids,omitempty" jsonschema:"combined: edges whose replica index has expired (node_...)"`
	OfflineLookupIDs []string `json:"offline_lookup_ids,omitempty" jsonschema:"combined: lookups of the zone that do not answer, so another is asked (node_...)"`
}

// combined reports whether any combined failure set is named.
func (in *RouteTestIn) combined() bool {
	return len(in.DownSiteIDs)+len(in.OfflineEdgeIDs)+len(in.StaleEdgeIDs)+len(in.OfflineLookupIDs) > 0
}

// simulation is the request's simulation, nil when none is asked for.
func (in *RouteTestIn) simulation() (*apiv1.RouteSimulation, error) {
	scen := apiv1.SimScenario(in.Simulate)
	if scen == "" && in.combined() {
		scen = apiv1.SimCombined
	}
	if scen == "" {
		if len(in.SimNodeIDs) > 0 {
			return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "simulate_node_ids needs simulate").WithField("simulate_node_ids")
		}
		return nil, nil
	}
	return &apiv1.RouteSimulation{Scenario: scen, NodeIDs: in.SimNodeIDs, DownSiteIDs: in.DownSiteIDs,
		OfflineEdgeIDs: in.OfflineEdgeIDs, StaleEdgeIDs: in.StaleEdgeIDs, OfflineLookupIDs: in.OfflineLookupIDs}, nil
}

// RoutePreviewIn replays a burst of zone requests through a lookup's edge
// selection (card PG1).
type RoutePreviewIn struct {
	ZoneID string   `json:"zone_id" jsonschema:"zone route ID (zone_...)"`
	Paths  []string `json:"paths" jsonschema:"request paths with optional query, replayed in order (1-100), e.g. /share/test/image-01.jpg"`
	// Count repeats Paths cyclically up to this burst length.
	Count         int      `json:"count,omitempty" jsonschema:"burst length: paths repeat in order until this many requests (default: one each; at most 100)"`
	Strategy      string   `json:"strategy,omitempty" jsonschema:"replay under this strategy instead of the zone's own"`
	Strategies    []string `json:"strategies,omitempty" jsonschema:"compare these strategies side by side (not with strategy)"`
	CompareAll    bool     `json:"compare_all,omitempty" jsonschema:"compare every routing strategy (not with strategy or strategies)"`
	DrainedEdges  []string `json:"drained_node_ids,omitempty" jsonschema:"edges treated as draining for this preview only (node_...)"`
	LookupNodeID  string   `json:"lookup_node_id,omitempty" jsonschema:"replay on this lookup of the zone (default: the first with a listener)"`
	ClientNetwork string   `json:"client_network,omitempty" jsonschema:"replay as a client on this network: public (never sent to internal-only edges) or internal; default: as the controller, usually internal"`
	// Candidates keeps each step's candidate rows (metrics, reasons).
	Candidates bool `json:"include_candidates,omitempty" jsonschema:"keep every step's candidate edges with metrics and rejection reasons (large); default: selections and totals only"`
}

// request builds the preview request.
func (in *RoutePreviewIn) request() (apiv1.RoutePreviewRequest, error) {
	req := apiv1.RoutePreviewRequest{Schema: apiv1.SchemaRoutePreviewRequest, Strategy: apiv1.RoutingStrategy(in.Strategy),
		DrainedNodeIDs: in.DrainedEdges, LookupNodeID: in.LookupNodeID, ClientNetwork: apiv1.ClientNetwork(in.ClientNetwork)}
	for _, s := range in.Strategies {
		req.Strategies = append(req.Strategies, apiv1.RoutingStrategy(s))
	}
	if in.CompareAll {
		if in.Strategy != "" || len(in.Strategies) > 0 {
			return req, apiv1.NewError(apiv1.CodeInvalidArgument, "compare_all compares every strategy; omit strategy and strategies").WithField("compare_all")
		}
		req.Strategies = slices.Clone(apiv1.RoutingStrategies)
	}
	req.Paths = in.Paths
	if in.Count != 0 {
		if in.Count < 0 || in.Count > apiv1.MaxPreviewPaths {
			return req, apiv1.Errorf(apiv1.CodeInvalidArgument, "count must be 1-%d", apiv1.MaxPreviewPaths).WithField("count")
		}
		if len(in.Paths) == 0 {
			return req, apiv1.NewError(apiv1.CodeInvalidArgument, "count repeats paths; give at least one").WithField("paths")
		}
		req.Paths = make([]string, in.Count)
		for i := range req.Paths {
			req.Paths[i] = in.Paths[i%len(in.Paths)]
		}
	}
	return req, req.Validate()
}

var strategies = func() []string {
	out := make([]string, len(apiv1.RoutingStrategies))
	for i, s := range apiv1.RoutingStrategies {
		out[i] = string(s)
	}
	return out
}()

// clientNetworks are the route test and preview client networks (card
// PD3 gap, contract v41).
var clientNetworks = []string{string(apiv1.ClientNetworkPublic), string(apiv1.ClientNetworkInternal)}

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
		Description: "Show one zone route with its revision and managed DNS setting (dns; eridian_zone_dns shows the records)."},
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
		Description: "Create a zone route (applies at once: lookups answer the host name once DNS points it at them; with dns set, " +
			"Eridian keeps the A/AAAA records of the host name and edge hosts through that DNS provider, otherwise DNS is not changed) " +
			"or change one (clear_dns stops DNS management and deletes the records Eridian wrote). Changing a live route is disruptive: " +
			"without confirm it returns the field changes and a confirmation code; call again with confirm=<code> after the user approved " +
			"(so does creating with dns.adopt=true, which replaces existing records). scope global (contract v44) creates a global zone: " +
			"no site_id, lookups in any site, each client sent to the nearest site with an eligible edge (site_ids restricts the sites).",
		Schema: schemas(confirmSchema, enumOf("strategy", strategies...), enumOf("scope", string(apiv1.ZoneScopeSite), string(apiv1.ZoneScopeGlobal)))}, m.zoneSave)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone_delete", Title: "Delete a zone route", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "Delete a zone route: its lookups stop answering the host name. Returns the impact and a confirmation code; " +
			"call again with confirm=<code>. With managed DNS, the records Eridian wrote for the zone are deleted.", Schema: confirmSchema}, m.zoneDelete)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone_test", Title: "Test a zone URL", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "Send a real request for one URL of a zone to one of its lookups and follow the redirect to the chosen edge: outcome " +
			"(served, rejected, edge_failed, lookup_unreachable), both hops with status, headers and body digest, and the lookup's trace " +
			"(candidates, why each was rejected, the selected edge). simulate answers as if edges or lookups had failed without touching production; " +
			"combined (implied by down_site_ids, offline_edge_ids, stale_edge_ids or offline_lookup_ids) applies several failures at once. " +
			"Global zones: client_ip or client_latitude/client_longitude test as a client there (trace.geo shows the client location, the " +
			"sites by distance and why the site was chosen); site_unavailable fails the nearest site.",
		Schema: schemas(enumOf("method", http.MethodGet, http.MethodHead), enumOf("simulate", string(apiv1.SimEdgeOffline),
			string(apiv1.SimEdgeStale), string(apiv1.SimSiteUnavailable), string(apiv1.SimLookupOffline), string(apiv1.SimCombined)),
			enumOf("client_network", clientNetworks...))},
		func(ctx context.Context, c *mcpserver.Call, in RouteTestIn) (apiv1.RouteTest, error) {
			if err := validID(in.ZoneID, apiv1.PrefixZone, "zone_id"); err != nil {
				return apiv1.RouteTest{}, err
			}
			req := apiv1.RouteTestRequest{Schema: apiv1.SchemaRouteTestRequest, Path: in.Path, Method: in.Method,
				LookupNodeID: in.LookupNodeID, TraceOnly: in.TraceOnly, ClientNetwork: apiv1.ClientNetwork(in.ClientNetwork), ClientIP: in.ClientIP}
			switch {
			case in.ClientLatitude != nil && in.ClientLongitude != nil:
				req.ClientLocation = &apiv1.ClientLocation{Latitude: *in.ClientLatitude, Longitude: *in.ClientLongitude}
			case in.ClientLatitude != nil || in.ClientLongitude != nil:
				return apiv1.RouteTest{}, apiv1.NewError(apiv1.CodeInvalidArgument, "give client_latitude and client_longitude together").WithField("client_latitude")
			}
			sim, err := in.simulation()
			if err != nil {
				return apiv1.RouteTest{}, err
			}
			req.Simulate = sim
			if err := req.Validate(); err != nil {
				return apiv1.RouteTest{}, err
			}
			var res apiv1.RouteTest
			err = post(ctx, c, "/api/v1/zones/"+esc(in.ZoneID)+"/test", 0, req, &res)
			return res, err
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone_route_preview", Title: "Preview zone routing for a burst", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "Replay a burst of requests (paths, optionally repeated to count) through one lookup's real edge selection on its " +
			"current edge health and replica index, under the zone's strategy, another strategy, or several side by side (strategies, " +
			"compare_all), optionally with edges drained for the preview only. Returns per strategy each request's status and selected " +
			"edge and per-edge totals; include_candidates adds every candidate with its metrics and rejection reason. Read-only: the lookup " +
			"computes on a private copy of its balancing state and no request reaches an edge.",
		Schema: schemas(enumOf("strategy", strategies...), enumOf("strategies", strategies...), enumOf("client_network", clientNetworks...))},
		func(ctx context.Context, c *mcpserver.Call, in RoutePreviewIn) (apiv1.RoutePreview, error) {
			if err := validID(in.ZoneID, apiv1.PrefixZone, "zone_id"); err != nil {
				return apiv1.RoutePreview{}, err
			}
			req, err := in.request()
			if err != nil {
				return apiv1.RoutePreview{}, err
			}
			var res apiv1.RoutePreview
			if err := post(ctx, c, "/api/v1/zones/"+esc(in.ZoneID)+"/route-preview", 0, req, &res); err != nil {
				return apiv1.RoutePreview{}, err
			}
			if !in.Candidates {
				for i := range res.Runs {
					for j := range res.Runs[i].Steps {
						res.Runs[i].Steps[j].Candidates = []apiv1.RoutePreviewCandidate{}
					}
				}
			}
			return res, nil
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_zone_files", Title: "Files a zone serves", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "List the entries directly below a directory of a zone's request paths (dir, e.g. / or /img/), as one of the " +
			"zone's lookups has them in its replica index: each request path, whether it is a directory and how many edges hold it " +
			"(at most 500, truncated beyond). Use it to find real paths for " +
			"eridian_zone_test and eridian_zone_route_preview. The controller holds no file lists; the lookup is asked live."},
		func(ctx context.Context, c *mcpserver.Call, in ZoneFilesIn) (apiv1.RouteFiles, error) {
			if err := validID(in.ZoneID, apiv1.PrefixZone, "zone_id"); err != nil {
				return apiv1.RouteFiles{}, err
			}
			q := url.Values{}
			if in.Dir != "" {
				q.Set("dir", in.Dir)
			}
			if in.LookupNodeID != "" {
				if err := validID(in.LookupNodeID, apiv1.PrefixNode, "lookup_node_id"); err != nil {
					return apiv1.RouteFiles{}, err
				}
				q.Set("lookup_node_id", in.LookupNodeID)
			}
			var res apiv1.RouteFiles
			err := get(ctx, c, "/api/v1/zones/"+esc(in.ZoneID)+"/files", q, &res)
			return res, err
		})
	m.zoneDNS(r)
	m.geoip(r)
}

// ZoneFilesIn lists a directory of a zone (card W4).
type ZoneFilesIn struct {
	ZoneID       string `json:"zone_id" jsonschema:"zone route ID (zone_...)"`
	Dir          string `json:"dir,omitempty" jsonschema:"request path of the directory, starting and ending with / (default /)"`
	LookupNodeID string `json:"lookup_node_id,omitempty" jsonschema:"ask this lookup of the zone (default: the first with a listener)"`
}

func zoneRequest(z apiv1.ZoneRoute) apiv1.ZoneRouteRequest {
	req := apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: z.ServiceID, Scope: z.Scope, SiteID: z.SiteID,
		SiteIDs: z.SiteIDs, Hostname: z.Hostname, EdgeDomain: z.EdgeDomain, LookupNodeIDs: z.LookupNodeIDs, Strategy: z.Strategy,
		FallbackSiteID: z.FallbackSiteID}
	if z.DNS != nil {
		d := *z.DNS
		req.DNS = &d
	}
	return req
}

// apply merges in into d (nil: DNS management was off).
func (in *ZoneDNSIn) apply(d *apiv1.ZoneDNS) *apiv1.ZoneDNS {
	out := apiv1.ZoneDNS{}
	if d != nil {
		out = *d
	}
	if in.ProviderID != "" {
		out.ProviderID = in.ProviderID
	}
	if in.TTL != 0 {
		out.TTL = in.TTL
	}
	if in.Adopt != nil {
		out.Adopt = *in.Adopt
	}
	if in.Families != "" {
		out.Families = in.Families
	}
	return &out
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
	add("scope", string(cur.Scope), string(next.Scope), cur.Scope == next.Scope)
	add("site_ids", cur.SiteIDs, next.SiteIDs, slices.Equal(cur.SiteIDs, next.SiteIDs))
	add("hostname", cur.Hostname, next.Hostname, cur.Hostname == next.Hostname)
	add("edge_domain", cur.EdgeDomain, next.EdgeDomain, cur.EdgeDomain == next.EdgeDomain)
	add("lookup_node_ids", cur.LookupNodeIDs, next.LookupNodeIDs, slices.Equal(cur.LookupNodeIDs, next.LookupNodeIDs))
	add("strategy", cur.Strategy, next.Strategy, cur.Strategy == next.Strategy)
	add("fallback_site_id", cur.FallbackSiteID, next.FallbackSiteID, cur.FallbackSiteID == next.FallbackSiteID)
	add("dns", cur.DNS, next.DNS, (cur.DNS == nil) == (next.DNS == nil) && (cur.DNS == nil || *cur.DNS == *next.DNS))
	return ch
}

// dnsSummary describes what managed DNS does for z (create impact).
func dnsSummary(z apiv1.ZoneRoute) string {
	if z.DNS == nil {
		return "point DNS for " + z.Hostname + " at those lookups to send traffic (not done here; set dns to let Eridian manage the records)"
	}
	return "Eridian writes the A/AAAA records of " + z.Hostname + " (lookups) and <edge>." + z.EdgeDomain + " (edges) through DNS provider " +
		z.DNS.ProviderID + "; records that already hold other values are " +
		map[bool]string{true: "replaced (adopt)", false: "reported as conflicts and left alone"}[z.DNS.Adopt] + " (see eridian_zone_dns)"
}

func (m *module) zoneSave(ctx context.Context, c *mcpserver.Call, in ZoneSaveIn) (Change[ZonePreview, apiv1.ZoneRoute], error) {
	type out = Change[ZonePreview, apiv1.ZoneRoute]
	if in.FallbackSiteID != "" && in.ClearFallback {
		return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "set fallback_site_id or clear_fallback, not both").WithField("clear_fallback")
	}
	if in.DNS != nil && in.ClearDNS {
		return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "set dns or clear_dns, not both").WithField("clear_dns")
	}
	if len(in.SiteIDs) > 0 && in.ClearSiteIDs {
		return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "set site_ids or clear_site_ids, not both").WithField("clear_site_ids")
	}
	if in.ZoneID == "" {
		adopt := in.DNS != nil && in.DNS.Adopt != nil && *in.DNS.Adopt
		if in.ExpectedRevision != 0 || (in.Confirm != "" && !adopt) {
			return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "expected_revision and confirm apply when changing a route (zone_id)").WithField("zone_id")
		}
		req := apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: in.ServiceID, Scope: apiv1.ZoneScope(in.Scope),
			SiteID: in.SiteID, SiteIDs: in.SiteIDs, Hostname: in.Hostname, EdgeDomain: in.EdgeDomain, LookupNodeIDs: in.LookupNodeIDs,
			Strategy: apiv1.RoutingStrategy(in.Strategy), FallbackSiteID: in.FallbackSiteID}
		if in.DNS != nil {
			req.DNS = in.DNS.apply(nil)
		}
		if err := req.Validate(); err != nil {
			return out{}, err
		}
		next := req.Route("", 0)
		answer := " answer " + next.Hostname + " and redirect to edges under "
		if next.Global() {
			sites := "every site with an eligible edge"
			if len(next.SiteIDs) > 0 {
				sites = "sites " + strings.Join(next.SiteIDs, ", ")
			}
			answer = " answer " + next.Hostname + " globally: each client goes to the nearest of " + sites +
				" (IP geolocation; the controller downloads DB-IP City Lite) and to edges under "
		}
		imp := Impact{Action: "create zone route " + next.Hostname + " for service " + next.ServiceID,
			Summary: []string{"lookups " + strings.Join(next.LookupNodeIDs, ", ") + answer +
				next.EdgeDomain + " (" + string(next.Strategy) + ")", dnsSummary(next)}}
		if adopt {
			// Taking over records someone else wrote needs approval.
			imp.Disruptive = true
			imp.Warnings = append(imp.Warnings, "adopt: existing records of the zone's names with other values are replaced")
		}
		return run(ctx, m, c, in.Confirm, plan[ZonePreview, apiv1.ZoneRoute]{impact: imp, direct: !adopt,
			preview: ZonePreview{Proposed: req, Changes: zoneChanges(apiv1.ZoneRoute{}, next)},
			bind:    []any{next},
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
	cur.Normalize()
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
	if in.Scope != "" && apiv1.ZoneScope(in.Scope) != cur.Scope {
		req.Scope = apiv1.ZoneScope(in.Scope)
		// Switching scope drops the other kind's sites.
		if req.Scope == apiv1.ZoneScopeGlobal {
			req.SiteID, req.FallbackSiteID = in.SiteID, in.FallbackSiteID
		} else {
			req.SiteIDs = nil
		}
	}
	if in.SiteIDs != nil {
		req.SiteIDs = in.SiteIDs
	}
	if in.ClearSiteIDs {
		req.SiteIDs = nil
	}
	if in.LookupNodeIDs != nil {
		req.LookupNodeIDs = in.LookupNodeIDs
	}
	if in.Strategy != "" {
		req.Strategy = apiv1.RoutingStrategy(in.Strategy)
	}
	if in.ClearFallback {
		req.FallbackSiteID = ""
	}
	if in.DNS != nil {
		req.DNS = in.DNS.apply(req.DNS)
	}
	if in.ClearDNS {
		req.DNS = nil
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
	if next.SiteID != cur.SiteID && next.SiteID != "" && cur.SiteID != "" {
		imp.Warnings = append(imp.Warnings, "clients are routed to the edges of site "+next.SiteID+" instead of site "+cur.SiteID+" at once")
	}
	if next.Scope != cur.Scope {
		imp.Warnings = append(imp.Warnings, "the zone changes from "+string(cur.Scope)+" to "+string(next.Scope)+" routing at once")
	}
	switch {
	case cur.DNS != nil && next.DNS == nil:
		imp.Warnings = append(imp.Warnings, "DNS management stops: Eridian deletes the address records it created or adopted for this zone")
	case cur.DNS == nil && next.DNS != nil:
		imp.Summary = append(imp.Summary, dnsSummary(next))
	case next.DNS != nil && next.DNS.Adopt && !cur.DNS.Adopt:
		imp.Warnings = append(imp.Warnings, "adopt: existing records of the zone's names with other values are replaced")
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
	case *apiv1.ZoneDNS:
		if x == nil {
			return "(off)"
		}
		fam := x.Families
		if fam == "" {
			fam = apiv1.DNSFamiliesDual
		}
		return fmt.Sprintf("provider %s, ttl %d, %s, adopt %t", x.ProviderID, x.EffectiveTTL(), fam, x.Adopt)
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
	if z.DNS != nil {
		imp.Summary[1] = "the service itself stays published on its edges"
		imp.Warnings = append(imp.Warnings, "managed DNS: Eridian deletes the address records it created or adopted for "+z.Hostname+
			" and the zone's edge hosts")
	}
	return run(ctx, m, c, in.Confirm, plan[apiv1.ZoneRoute, Deleted]{impact: imp, preview: z,
		bind: []any{z.ID, z.Revision},
		apply: func(ctx context.Context, _ string) (Deleted, error) {
			if err := send(ctx, c, http.MethodDelete, p, z.Revision, nil, nil); err != nil {
				return Deleted{}, err
			}
			return Deleted{Kind: string(apiv1.ResourceZone), ID: z.ID, Deleted: true}, nil
		}})
}

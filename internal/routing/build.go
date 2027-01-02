package routing

import (
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/publish"
)

// Inputs is the cluster state zone routes are delivered from (read by
// control.readState in one transaction).
type Inputs struct {
	Routes   []apiv1.ZoneRoute
	Nodes    []apiv1.NodeIdentity // node ID order
	Services map[string]apiv1.Service
	Shares   map[string]apiv1.Share
	// Member reports whether node holds a membership of share.
	Member func(node, share string) bool
	// Blocked are suspended customers and why (card 19).
	Blocked map[string]apiv1.SuspensionReason
	// Effective gives the spec of a service a node receives while a staged
	// rollout is in progress (card 28; ok false: none). nil: every node
	// receives Services as they are. Route fields follow Services; edges
	// are listed only when their own spec delivers the service.
	Effective func(sv apiv1.Service, nodeID string) (apiv1.Service, bool)
	// Internal reports edges whose exposure is internal (card PD3); nil:
	// every edge is public.
	Internal func(nodeID string) bool
	// Sites are the sites by ID (global zones, contract v44: names and
	// locations delivered with the route). nil: global routes carry site
	// IDs only.
	Sites map[string]apiv1.Site
	// Edge keeps edges out that lack a protecting feature of the service
	// (contract v47); nil: none.
	Edge *publish.EdgePolicy
}

// Plan is what every node's snapshot gets from zone routing: lookups their
// routes, edges the host names and lookups of each service.
type Plan struct {
	lookup map[string][]apiv1.NodeRoute          // by lookup node ID
	hosts  map[string]map[string][]string        // edge node -> service -> edge hosts
	lks    map[string]map[string]map[string]bool // edge node -> service -> lookup IDs
}

// Build computes the plan. Routes whose service is missing, or is in
// delivery mode site (served directly, contract v51), are skipped;
// hostname (a redirect loop) or another edge's host, are left out. A
// global zone (contract v44) lists the edges of every site it covers and
// those sites with their locations.
func Build(in Inputs) *Plan {
	p := &Plan{lookup: map[string][]apiv1.NodeRoute{}, hosts: map[string]map[string][]string{},
		lks: map[string]map[string]map[string]bool{}}
	zoneHosts := map[string]bool{}
	for _, z := range in.Routes {
		zoneHosts[z.Hostname] = true
	}
	byID := make(map[string]apiv1.NodeIdentity, len(in.Nodes))
	for _, n := range in.Nodes {
		byID[n.ID] = n
	}
	routes := slices.Clone(in.Routes)
	slices.SortFunc(routes, func(a, b apiv1.ZoneRoute) int { return strings.Compare(a.ID, b.ID) })
	for _, z := range routes {
		sv, ok := in.Services[z.ServiceID]
		proxy := ok && sv.Origin.IsProxy()
		if !ok || (!proxy && sv.Origin.ShareID == "") || sv.Delivery.Site() {
			// Missing service, or one without an origin. Share routes go to
			// replicas of the share; proxy routes (card PG4) to any serving
			// edge of the service. A site (contract v51) gets no lookup and
			// no edge host names: its edges answer its domains directly.
			continue
		}
		global := z.Global()
		nr := apiv1.NodeRoute{RouteID: z.ID, Revision: z.Revision, Hostname: z.Hostname, SiteID: z.SiteID,
			FallbackSiteID: z.FallbackSiteID, Strategy: z.Strategy, ServiceID: sv.ID, ServiceRevision: sv.Revision,
			PathPrefix: sv.PathPrefix, Listeners: slices.Clone(sv.Listeners), ShareID: sv.Origin.ShareID,
			OriginPath: sv.Origin.Path, IndexDocument: sv.IndexDocument, PolicyTTLSeconds: sv.PolicyTTLSeconds,
			Edges: []apiv1.RouteEdge{}, Proxy: proxy}
		if global {
			nr.Scope, nr.SiteID, nr.FallbackSiteID = apiv1.ZoneScopeGlobal, "", ""
		}
		if proxy {
			nr.ShareID, nr.OriginPath = "", ""
		}
		if sv.TLS != nil && slices.Contains(sv.Listeners, apiv1.ListenerHTTPS) {
			nr.CertificateID = sv.TLS.CertificateID
		}
		if sh, ok := in.Shares[sv.Origin.ShareID]; ok {
			nr.Exclusions = slices.Clone(sh.Policy.Exclusions)
		}
		if sv.CustomerID != "" {
			nr.Suspended = in.Blocked[sv.CustomerID]
		}
		nr.EdgeDecides, nr.CORS = edgeDecides(&sv), sv.CORS.Clone()
		var lookups []string
		for _, id := range z.LookupNodeIDs {
			n, ok := byID[id]
			if ok && n.Membership == apiv1.MembershipApproved && slices.Contains(n.Roles, apiv1.RoleLookup) {
				lookups = append(lookups, id)
			}
		}
		taken := map[string]bool{}
		var local, fallback []apiv1.RouteEdge
		for _, n := range in.Nodes {
			if len(local)+len(fallback) >= apiv1.MaxRouteEdges {
				break
			}
			if !z.InZone(n.SiteID) {
				continue
			}
			// Global zones have no fallback: every site's edges are local.
			inSite := global || n.SiteID == z.SiteID
			esv, ok := sv, true
			if in.Effective != nil {
				esv, ok = in.Effective(sv, n.ID)
			}
			// An edge whose effective spec (mid-rollout) has the other origin
			// kind is left out: the route's answer model would not fit it.
			if !ok || esv.Origin.IsProxy() != proxy || !publish.Delivers(esv, n, in.Member != nil && in.Member(n.ID, esv.Origin.ShareID)) ||
				!in.Edge.Supports(&esv, n.ID) {
				continue
			}
			if in.Effective != nil && !nr.EdgeDecides {
				// Mid-rollout: either version may protect or redirect.
				nr.EdgeDecides = edgeDecides(&esv)
			}
			host := apiv1.EdgeHost(n, z.EdgeDomain)
			if host == "" || zoneHosts[host] || taken[host] || apiv1.ValidateDomain(host) != nil {
				continue
			}
			taken[host] = true
			e := apiv1.RouteEdge{NodeID: n.ID, SiteID: n.SiteID, Host: host, Address: n.PeerAddress, State: edgeState(n),
				Internal: in.Internal != nil && in.Internal(n.ID)}
			if inSite {
				local = append(local, e)
			} else {
				fallback = append(fallback, e)
			}
			if p.hosts[n.ID] == nil {
				p.hosts[n.ID] = map[string][]string{}
				p.lks[n.ID] = map[string]map[string]bool{}
			}
			if len(p.hosts[n.ID][sv.ID]) < apiv1.MaxEdgeHosts && !slices.Contains(p.hosts[n.ID][sv.ID], host) {
				p.hosts[n.ID][sv.ID] = append(p.hosts[n.ID][sv.ID], host)
			}
			if p.lks[n.ID][sv.ID] == nil {
				p.lks[n.ID][sv.ID] = map[string]bool{}
			}
			for _, l := range lookups {
				p.lks[n.ID][sv.ID][l] = true
			}
		}
		nr.Edges = append(local, fallback...)
		if global {
			nr.Sites = routeSites(in, nr.Edges, lookups, byID)
		}
		for _, l := range lookups {
			if len(p.lookup[l]) < apiv1.MaxNodeRoutes {
				p.lookup[l] = append(p.lookup[l], nr)
			}
		}
	}
	return p
}

// edgeDecides reports whether only the edge may say what is at a path of
// sv (contract v47, section 4.6).
func edgeDecides(sv *apiv1.Service) bool { return publish.EdgeDecides(sv) }

// routeSites lists a global route's sites: those of its edges, then those
// of its lookups (a lookup ranks the others from its own site when a
// client has no location), in site ID order, with names and locations.
func routeSites(in Inputs, edges []apiv1.RouteEdge, lookups []string, byID map[string]apiv1.NodeIdentity) []apiv1.RouteSite {
	ids := map[string]bool{}
	for _, e := range edges {
		ids[e.SiteID] = true
	}
	for _, l := range lookups {
		if s := byID[l].SiteID; s != "" {
			ids[s] = true
		}
	}
	out := make([]apiv1.RouteSite, 0, len(ids))
	for id := range ids {
		rs := apiv1.RouteSite{ID: id}
		if s, ok := in.Sites[id]; ok {
			s = s.WithLocation()
			rs.Name, rs.Latitude, rs.Longitude = s.Name, s.Latitude, s.Longitude
			if rs.Latitude == nil || rs.Longitude == nil {
				rs.Latitude, rs.Longitude = nil, nil
			}
		}
		out = append(out, rs)
	}
	slices.SortFunc(out, func(a, b apiv1.RouteSite) int { return strings.Compare(a.ID, b.ID) })
	if len(out) > apiv1.MaxZoneSites {
		out = out[:apiv1.MaxZoneSites]
	}
	return out
}

// edgeState is the controller's view of whether n serves (publish.Resolve
// order: maintenance, held, draining).
func edgeState(n apiv1.NodeIdentity) apiv1.TargetState {
	switch {
	case n.Maintenance:
		return apiv1.TargetMaintenance
	case n.Delivery == apiv1.DeliveryHeld:
		return apiv1.TargetHeld
	case n.Delivery == apiv1.DeliveryDraining:
		return apiv1.TargetDraining
	}
	return apiv1.TargetServing
}

// LookupRoutes are the routes delivered to lookup node id (nil when none).
func (p *Plan) LookupRoutes(id string) []apiv1.NodeRoute {
	if p == nil {
		return nil
	}
	return p.lookup[id]
}

// Decorate adds each service's edge hosts and authorized lookups to the
// services delivered to edge node id.
func (p *Plan) Decorate(id string, svcs []apiv1.NodeService) {
	if p == nil || p.hosts[id] == nil {
		return
	}
	for i := range svcs {
		sid := svcs[i].ServiceID
		if hs := p.hosts[id][sid]; len(hs) > 0 {
			svcs[i].EdgeHosts = slices.Clone(hs)
			slices.Sort(svcs[i].EdgeHosts)
		}
		for l := range p.lks[id][sid] {
			svcs[i].LookupNodeIDs = append(svcs[i].LookupNodeIDs, l)
		}
		slices.Sort(svcs[i].LookupNodeIDs)
	}
}

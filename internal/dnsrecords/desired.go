package dnsrecords

import (
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/publish"
	"eridian/internal/store"
)

// want is one record a zone (or a site service, site.go) wants.
type want struct {
	zone      string // zone route ID, or site service ID (site.go)
	name, typ string
	role      apiv1.ZoneDNSRole
	provider  string
	ttl       int
	adopt     bool // zone.dns.adopt
	nodeIDs   []string
	nodeNames []string
	values    []string // sorted; empty: no node has an address of the family
	// kept (site DNS): no edge may serve the site now in any family;
	// values are the record's last ones and nothing is written (never an
	// empty set).
	kept bool
}

func (w want) key() recKey { return recKey{w.zone, w.name, w.typ} }

// recKey identifies one managed record of a zone or site service.
type recKey struct{ zone, name, typ string }

// state is what one pass reads in one transaction.
type state struct {
	zones map[string]apiv1.ZoneRoute // valid zone routes by ID
	nodes map[string]apiv1.NodeIdentity
	order []string // node IDs in ID order
	reach map[string]apiv1.NodeReach
	sites map[string]apiv1.Site // for exposure (internal servers get no public records)
	rows  map[recKey]row
	// siteSvcs are the valid services in delivery mode site by ID (contract
	// v51), with or without delivery.dns; guards are the protected paths of
	// every stored service, for policy (site.go).
	siteSvcs map[string]apiv1.Service
	guards   publish.Guards
	// unreadable are the IDs of stored services that do not decode or
	// validate: what they want is unknown, so their rows are left alone.
	unreadable map[string]bool
	// policy decides which edges lack site delivery (edges known to lack a
	// feature the service requires); live reports whether an edge is online
	// and not failing now. Set by Service.read; nil live: every edge is.
	policy *publish.EdgePolicy
	live   func(nodeID string) bool
}

// managesDNS reports whether owner (a zone route or site service ID) still
// manages DNS records.
func (st state) managesDNS(owner string) bool {
	if z, ok := st.zones[owner]; ok {
		return z.DNS != nil
	}
	sv, ok := st.siteSvcs[owner]
	return ok && sv.Delivery.DNS != nil
}

func readState(r *store.ReadTx, readReach func(*store.ReadTx) (map[string]apiv1.NodeReach, error)) (state, error) {
	st := state{zones: map[string]apiv1.ZoneRoute{}, nodes: map[string]apiv1.NodeIdentity{}}
	err := listAll(r, apiv1.ResourceZone, func(res store.Resource) error {
		var z apiv1.ZoneRoute
		if err := json.Unmarshal(res.Data, &z); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode zone route")
		}
		z.Revision = res.Revision
		if z.Validate() == nil {
			st.zones[z.ID] = z
		}
		return nil
	})
	if err != nil {
		return st, err
	}
	err = listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
		var n apiv1.NodeIdentity
		if err := json.Unmarshal(res.Data, &n); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
		}
		st.nodes[n.ID] = n
		st.order = append(st.order, n.ID)
		return nil
	})
	if err != nil {
		return st, err
	}
	st.sites = map[string]apiv1.Site{}
	err = listAll(r, apiv1.ResourceSite, func(res store.Resource) error {
		var s apiv1.Site
		if err := json.Unmarshal(res.Data, &s); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode site")
		}
		st.sites[s.ID] = s
		return nil
	})
	if err != nil {
		return st, err
	}
	if st.siteSvcs, st.unreadable, st.guards, err = readSiteServices(r); err != nil {
		return st, err
	}
	if readReach != nil {
		if st.reach, err = readReach(r); err != nil {
			return st, err
		}
	}
	st.rows, err = readRows(r, "")
	return st, err
}

func listAll(r *store.ReadTx, kind apiv1.ResourceKind, fn func(store.Resource) error) error {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			if err := fn(res); err != nil {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

// publicAddrs returns a node's public IPv4 and IPv6 address (host part of
// the reach records' public addresses): the preferred role first, then
// every other role in display order. Host names are skipped.
func publicAddrs(res apiv1.ReachResolution, prefer apiv1.ReachRole) (v4, v6 string) {
	roles := append([]apiv1.ReachRole{prefer}, apiv1.ReachRoles...)
	for _, role := range roles {
		for _, a := range res.Addresses {
			if a.Role != role || a.Public == "" {
				continue
			}
			host := a.Public
			if h, _, err := net.SplitHostPort(a.Public); err == nil {
				host = h
			}
			ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
			if err != nil {
				continue
			}
			ip = ip.Unmap()
			switch {
			case ip.Is4() && v4 == "":
				v4 = ip.String()
			case ip.Is6() && v6 == "":
				v6 = ip.WithZone("").String()
			}
		}
	}
	return v4, v6
}

// eligible reports whether n's addresses may be published: approved
// (held, draining and maintenance nodes keep their records).
func eligible(n apiv1.NodeIdentity) bool { return n.Membership == apiv1.MembershipApproved }

// desired computes every record the zones with DNS management want. A
// name wanted by several zones gets the union of their values.
func desired(st state) []want {
	type group struct {
		role      apiv1.ZoneDNSRole
		name      string
		nodes     []apiv1.NodeIdentity
		preferred apiv1.ReachRole
	}
	var out []want
	zoneIDs := make([]string, 0, len(st.zones))
	for id := range st.zones {
		zoneIDs = append(zoneIDs, id)
	}
	slices.Sort(zoneIDs)
	for _, id := range zoneIDs {
		z := st.zones[id]
		if z.DNS == nil {
			continue
		}
		groups := []group{{role: apiv1.ZoneDNSRoleZone, name: z.Hostname, preferred: apiv1.ReachRoleLookupHTTP}}
		for _, lid := range z.LookupNodeIDs {
			if n, ok := st.nodes[lid]; ok && eligible(n) && slices.Contains(n.Roles, apiv1.RoleLookup) {
				groups[0].nodes = append(groups[0].nodes, n)
			}
		}
		taken := map[string]bool{z.Hostname: true}
		for _, nid := range st.order {
			n := st.nodes[nid]
			role := apiv1.ZoneDNSRoleEdge
			switch {
			case n.SiteID == "" || !eligible(n) || !slices.Contains(n.Roles, apiv1.RoleEdge):
				continue
			// A global zone (contract v44): every edge of its sites; its
			// hostname gets every lookup's address (any site) above.
			case z.Global() && z.InZone(n.SiteID):
			case !z.Global() && n.SiteID == z.SiteID:
			case !z.Global() && z.FallbackSiteID != "" && n.SiteID == z.FallbackSiteID:
				role = apiv1.ZoneDNSRoleFallbackEdge
			default:
				continue
			}
			host := apiv1.EdgeHost(n, z.EdgeDomain)
			if host == "" || taken[host] || apiv1.ValidateDomain(host) != nil {
				continue
			}
			taken[host] = true
			groups = append(groups, group{role: role, name: host, nodes: []apiv1.NodeIdentity{n}, preferred: apiv1.ReachRoleEdgeHTTP})
		}
		for _, g := range groups {
			var v4, v6, ids, names []string
			for _, n := range g.nodes {
				res := apiv1.ResolveReach(st.reach, n.ID, n.GroupIDs)
				// Internal servers only take clients on private networks:
				// their addresses never go into public DNS.
				var site *apiv1.Site
				if s, ok := st.sites[n.SiteID]; ok {
					site = &s
				}
				if e, _ := apiv1.ResolveExposure(res, site); e == apiv1.ExposureInternal {
					continue
				}
				a4, a6 := publicAddrs(res, g.preferred)
				if a4 != "" && !slices.Contains(v4, a4) {
					v4 = append(v4, a4)
				}
				if a6 != "" && !slices.Contains(v6, a6) {
					v6 = append(v6, a6)
				}
				ids, names = append(ids, n.ID), append(names, n.Name)
			}
			slices.Sort(v4)
			slices.Sort(v6)
			base := want{zone: z.ID, name: g.name, role: g.role, provider: z.DNS.ProviderID, ttl: z.DNS.EffectiveTTL(), adopt: z.DNS.Adopt,
				nodeIDs: ids, nodeNames: names}
			a := base
			a.typ, a.values = "A", v4
			out = append(out, a)
			if z.DNS.Families != apiv1.DNSFamiliesIPv4 && len(v6) > 0 {
				aaaa := base
				aaaa.typ, aaaa.values = "AAAA", v6
				out = append(out, aaaa)
			}
		}
	}
	// One name, one set: zones sharing a name (and provider) want the
	// union of their values.
	union := map[[3]string][]string{}
	for _, w := range out {
		k := [3]string{w.provider, w.name, w.typ}
		for _, v := range w.values {
			if !slices.Contains(union[k], v) {
				union[k] = append(union[k], v)
			}
		}
	}
	taken := map[string]bool{} // names zones want: a site domain never shares them
	for i := range out {
		vs := slices.Clone(union[[3]string{out[i].provider, out[i].name, out[i].typ}])
		slices.Sort(vs)
		out[i].values = vs
		taken[out[i].name] = true
	}
	// Site services (contract v51 section 5.2): one set per domain with the
	// edges serving the site now.
	return append(out, siteWants(st, taken)...)
}

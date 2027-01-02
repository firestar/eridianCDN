package publish

import (
	"slices"

	apiv1 "eridian/api/v1"
)

// Selects reports whether targets t select node n (site, group or node ID)
// and whether n is excluded.
func Selects(t apiv1.ServiceTargets, n apiv1.NodeIdentity) (selected, excluded bool) {
	selected = slices.Contains(t.NodeIDs, n.ID) || (n.SiteID != "" && slices.Contains(t.SiteIDs, n.SiteID))
	for _, g := range n.GroupIDs {
		if selected {
			break
		}
		selected = slices.Contains(t.GroupIDs, g)
	}
	return selected, slices.Contains(t.ExcludeNodeIDs, n.ID)
}

// Delivers reports whether s is delivered to n: n is selected and not
// excluded, approved, has the edge role, and memberOf(share) holds (proxy
// services need no membership, card 26). Held, draining and maintenance
// nodes still receive the binding (the edge refuses requests itself), so
// releasing a node needs no new placement.
func Delivers(s apiv1.Service, n apiv1.NodeIdentity, member bool) bool {
	sel, exc := Selects(s.Targets, n)
	return sel && !exc && n.Membership == apiv1.MembershipApproved && slices.Contains(n.Roles, apiv1.RoleEdge) &&
		(member || s.Origin.IsProxy())
}

// ToNodeService is s as delivered in a snapshot (purges are added by
// DecoratePurges).
func ToNodeService(s apiv1.Service) apiv1.NodeService {
	ns := apiv1.NodeService{ServiceID: s.ID, Name: s.Name, Revision: s.Revision, Domains: slices.Clone(s.Domains),
		PathPrefix: s.PathPrefix, Listeners: slices.Clone(s.Listeners), ShareID: s.Origin.ShareID,
		OriginPath: s.Origin.Path, IndexDocument: s.IndexDocument, PolicyTTLSeconds: s.PolicyTTLSeconds, CustomerID: s.CustomerID,
		EdgeFeatures: s.CloneFeatures(), Delivery: s.Delivery.Clone()}
	if s.TLS != nil {
		t := *s.TLS
		ns.TLS = &t
	}
	if s.Origin.IsProxy() {
		ns.OriginKind = apiv1.OriginProxy
		ns.Endpoints = slices.Clone(s.Origin.Endpoints)
		if s.Origin.HealthCheck != nil {
			h := *s.Origin.HealthCheck
			ns.HealthCheck = &h
		}
		if s.Cache != nil {
			c := *s.Cache
			c.QueryParams, c.KeyHeaders = slices.Clone(c.QueryParams), slices.Clone(c.KeyHeaders)
			if c.Negative != nil {
				n := *c.Negative
				c.Negative = &n
			}
			ns.Cache = &c
		}
	}
	return ns
}

// NodeServices lists the services delivered to n (in services' order),
// given the memberships delivered to n.
func NodeServices(services []apiv1.Service, n apiv1.NodeIdentity, shares []apiv1.NodeShare) []apiv1.NodeService {
	if n.Membership != apiv1.MembershipApproved || !slices.Contains(n.Roles, apiv1.RoleEdge) {
		return nil
	}
	var out []apiv1.NodeService
	for _, s := range services {
		member := slices.ContainsFunc(shares, func(sh apiv1.NodeShare) bool { return sh.ShareID == s.Origin.ShareID })
		if Delivers(s, n, member) {
			out = append(out, ToNodeService(s))
		}
	}
	return out
}

// FolderState reports a node's live state of its membership of a share
// (ok false: no report).
type FolderState func(nodeID, shareID string) (apiv1.MemberState, bool)

// Live is nodes without the decommissioned ones, for service-level views
// (resolution, draft preview). A retired node keeps its site and groups,
// so a site-targeted service would otherwise count it as an edge that is
// not serving ("3/7 ready, Partly serving" after a server swap). A node's
// own placement view still resolves it, to explain why it serves nothing.
func Live(nodes []apiv1.NodeIdentity) []apiv1.NodeIdentity {
	return slices.DeleteFunc(slices.Clone(nodes), func(n apiv1.NodeIdentity) bool {
		return n.Membership == apiv1.MembershipDecommissioned
	})
}

// Resolve explains the placement of s over nodes (any order; the result is
// in node ID order): every selected node with its state. members maps node
// ID to that node's membership of the origin share. folder may be nil
// (folder state not checked), as may p (edge features not checked).
func (p *EdgePolicy) Resolve(s apiv1.Service, nodes []apiv1.NodeIdentity, members map[string]apiv1.ShareMember, folder FolderState) apiv1.ServiceResolution {
	res := apiv1.ServiceResolution{Schema: apiv1.SchemaServiceResolution, ServiceID: s.ID, Revision: s.Revision,
		Targets: []apiv1.ServiceTarget{}}
	for _, n := range nodes {
		sel, exc := Selects(s.Targets, n)
		if !sel {
			continue
		}
		t := apiv1.ServiceTarget{NodeID: n.ID, Name: n.Name}
		m, member := members[n.ID]
		if member {
			t.Path = m.Path
		}
		proxy := s.Origin.IsProxy()
		switch {
		case exc:
			t.State = apiv1.TargetExcluded
		case n.Membership != apiv1.MembershipApproved:
			t.State = apiv1.TargetNotApproved
		case !slices.Contains(n.Roles, apiv1.RoleEdge):
			t.State = apiv1.TargetNotEdge
		case !member && !proxy:
			t.State = apiv1.TargetNoMember
		default:
			if t.Missing = p.Missing(&s, n.ID); len(t.Missing) > 0 {
				t.State = apiv1.TargetUnsupported
				t.Message = "this server runs a version without " + featureTexts(t.Missing) + "; upgrade it"
			}
		}
		if t.State == "" {
			t.Delivered = true
			st, reported := apiv1.MemberState(""), false
			if folder != nil && !proxy {
				st, reported = folder(n.ID, s.Origin.ShareID)
			}
			switch {
			case n.Maintenance:
				t.State = apiv1.TargetMaintenance
			case n.Delivery == apiv1.DeliveryHeld:
				t.State = apiv1.TargetHeld
			case n.Delivery == apiv1.DeliveryDraining:
				t.State = apiv1.TargetDraining
			case folder != nil && !proxy && (!reported || (st != apiv1.MemberActive && st != apiv1.MemberPaused)):
				t.State = apiv1.TargetFolderUnavailable
			default:
				t.State = apiv1.TargetServing
				res.Serving++
			}
		}
		res.Targets = append(res.Targets, t)
	}
	slices.SortFunc(res.Targets, func(a, b apiv1.ServiceTarget) int {
		switch {
		case a.NodeID < b.NodeID:
			return -1
		case a.NodeID > b.NodeID:
			return 1
		}
		return 0
	})
	return res
}

// DecoratePurges adds each proxy service's purge state (card 26) from
// caches (by service ID) to the services delivered to an edge.
func DecoratePurges(svcs []apiv1.NodeService, caches map[string]apiv1.ServiceCache) {
	for i := range svcs {
		c, ok := caches[svcs[i].ServiceID]
		if !ok || svcs[i].OriginKind != apiv1.OriginProxy {
			continue
		}
		svcs[i].PurgeSeq, svcs[i].PurgeFloor = c.Seq, c.Floor
		if ps := c.NodePurges(); len(ps) > 0 {
			svcs[i].Purges = ps
		}
	}
}

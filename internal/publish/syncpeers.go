package publish

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"slices"

	apiv1 "eridian/api/v1"
)

// CacheSyncCandidates lists, per proxy service with cache sync on (v42),
// the nodes it is delivered to that run the agent role (and so have a
// peer listener): the edges that sync with each other. pol keeps edges out
// that lack a protecting feature (contract v47; nil: none).
func CacheSyncCandidates(services []apiv1.Service, nodes []apiv1.NodeIdentity, pol *EdgePolicy) map[string][]apiv1.NodeIdentity {
	out := map[string][]apiv1.NodeIdentity{}
	for _, s := range services {
		if !s.Origin.IsProxy() || !s.Cache.SyncOn() {
			continue
		}
		for _, n := range nodes {
			if slices.Contains(n.Roles, apiv1.RoleAgent) && Delivers(s, n, false) && pol.Supports(&s, n.ID) {
				out[s.ID] = append(out[s.ID], n)
			}
		}
	}
	return out
}

// CacheSyncPeers orders self's cache sync peers among candidates: one
// edge from each other site first (the edges a fill helps most), then the
// rest, at most apiv1.MaxCacheSyncPeers. Each node orders by a hash of
// its own and the peer's ID, so different edges pick different
// representatives of a site and announcements spread.
func CacheSyncPeers(self apiv1.NodeIdentity, candidates []apiv1.NodeIdentity) []apiv1.CacheSyncPeer {
	type cand struct {
		n    apiv1.NodeIdentity
		rank [32]byte
	}
	var cs []cand
	for _, n := range candidates {
		if n.ID != self.ID {
			cs = append(cs, cand{n: n, rank: sha256.Sum256([]byte(self.ID + "|" + n.ID))})
		}
	}
	slices.SortFunc(cs, func(a, b cand) int { return cmp.Compare(string(a.rank[:]), string(b.rank[:])) })
	var first, rest []apiv1.NodeIdentity
	seen := map[string]bool{self.SiteID: true}
	for _, c := range cs {
		if c.n.SiteID != "" && !seen[c.n.SiteID] {
			seen[c.n.SiteID] = true
			first = append(first, c.n)
		} else {
			rest = append(rest, c.n)
		}
	}
	var out []apiv1.CacheSyncPeer
	for _, n := range append(first, rest...) {
		if len(out) == apiv1.MaxCacheSyncPeers {
			break
		}
		out = append(out, apiv1.CacheSyncPeer{NodeID: n.ID, Name: n.Name, SiteID: n.SiteID, Address: n.PeerAddress})
	}
	return out
}

// DecorateCacheSync sets the cache sync peers (v42) of the services
// delivered to self that sync, from the candidates by service ID.
func DecorateCacheSync(svcs []apiv1.NodeService, self apiv1.NodeIdentity, candidates map[string][]apiv1.NodeIdentity) {
	if !slices.Contains(self.Roles, apiv1.RoleAgent) {
		return // no peer listener: it neither announces nor receives
	}
	for i := range svcs {
		if svcs[i].OriginKind != apiv1.OriginProxy || !svcs[i].Cache.SyncOn() {
			continue
		}
		svcs[i].CacheSyncPeers = CacheSyncPeers(self, candidates[svcs[i].ServiceID])
	}
}

// CacheSyncWarnings are the draft preview warnings of a service with cache
// sync on (v42): delivering edges without the agent role have no peer
// listener, so they neither announce nor receive fills, and with fewer
// than two that have one nothing syncs at all.
func CacheSyncWarnings(s apiv1.Service, nodes []apiv1.NodeIdentity) []apiv1.ValidationProblem {
	if !s.Origin.IsProxy() || !s.Cache.SyncOn() {
		return nil
	}
	var out []apiv1.ValidationProblem
	agents := 0
	for _, n := range nodes {
		if !Delivers(s, n, false) {
			continue
		}
		if slices.Contains(n.Roles, apiv1.RoleAgent) {
			agents++
			continue
		}
		out = append(out, apiv1.ValidationProblem{Severity: apiv1.SeverityWarning, Code: apiv1.CodeFailedPrecondition, Field: "cache.sync",
			Message: fmt.Sprintf("edge %s has no agent role (no peer listener): it neither sends nor receives synced cache entries", n.Name),
			Details: map[string]string{"node_id": n.ID}})
	}
	if agents < 2 {
		out = append(out, apiv1.ValidationProblem{Severity: apiv1.SeverityWarning, Code: apiv1.CodeFailedPrecondition, Field: "cache.sync",
			Message: fmt.Sprintf("cache sync needs at least two delivering edges with the agent role; this service has %d", agents)})
	}
	return out
}

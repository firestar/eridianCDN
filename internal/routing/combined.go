package routing

import (
	"strconv"

	apiv1 "eridian/api/v1"
)

// Combined failure simulations (card PG2): one route test fails several
// sites, edges and lookups at once. Down sites and offline/stale edges
// travel as version-2 claims in the signed trace token (simClaims.V,
// Sites) and apply to that one request only; offline lookups are skipped
// on the controller side like lookup_offline. A lookup that does not echo
// RouteSimVersion in its trace makes TestRoute answer failed_precondition.

// cloneSim copies a request's simulation for the result (lists are not
// shared with the caller).
func cloneSim(sim *apiv1.RouteSimulation) *apiv1.RouteSimulation {
	cp := func(s []string) []string {
		if len(s) == 0 {
			return nil
		}
		return append([]string(nil), s...)
	}
	return &apiv1.RouteSimulation{Scenario: sim.Scenario, NodeIDs: cp(sim.NodeIDs), DownSiteIDs: cp(sim.DownSiteIDs),
		OfflineEdgeIDs: cp(sim.OfflineEdgeIDs), StaleEdgeIDs: cp(sim.StaleEdgeIDs), OfflineLookupIDs: cp(sim.OfflineLookupIDs)}
}

// combinedSim resolves a combined simulation: the lookup to ask (lookupID
// unless it is offline), the claims to sign (nil when only lookups fail)
// and done when no lookup is left (out then holds the
// lookup_unreachable result).
func combinedSim(z apiv1.ZoneRoute, nodes map[string]apiv1.NodeIdentity, lookupID string, res *apiv1.RouteSimulation, out *apiv1.RouteTest) (string, *simClaims, bool, error) {
	for i, n := range res.OfflineLookupIDs {
		if !contains(z.LookupNodeIDs, n) {
			return "", nil, false, apiv1.Errorf(apiv1.CodeInvalidArgument, "node %s is not a lookup of this zone", n).
				WithField("simulate.offline_lookup_ids[" + strconv.Itoa(i) + "]")
		}
	}
	if len(res.OfflineLookupIDs) > 0 {
		out.SkippedLookups = res.OfflineLookupIDs
		if contains(res.OfflineLookupIDs, lookupID) {
			out.BaselineNodeID = lookupID
			lookupID = pickLookup(z, nodes, "", res.OfflineLookupIDs)
		}
		if lookupID == "" {
			out.Lookup.Error = "every lookup host of this zone is offline: clients resolving the zone hostname get no answer"
			out.Outcome = apiv1.RouteTestLookupUnreachable
			return "", nil, true, nil
		}
	}
	if len(res.DownSiteIDs)+len(res.OfflineEdgeIDs)+len(res.StaleEdgeIDs) == 0 {
		return lookupID, nil, false, nil
	}
	return lookupID, &simClaims{V: apiv1.RouteSimVersion, Offline: res.OfflineEdgeIDs, Stale: res.StaleEdgeIDs, Sites: res.DownSiteIDs}, false, nil
}

// simHonored reports whether a lookup's trace shows it applied claims
// (nil claims: nothing to honor). A card-29 lookup sets simulated but no
// sim_version, so it honors version-0 claims only.
func simHonored(claims *simClaims, trace *apiv1.RouteTrace) bool {
	if claims == nil {
		return true
	}
	return trace != nil && trace.Simulated && trace.SimVersion >= claims.V
}

// simKind names what a lookup must support for claims c.
func simKind(c *simClaims) string {
	if c != nil && c.V >= apiv1.RouteSimVersion {
		return "combined failure simulations"
	}
	return "failure simulations"
}

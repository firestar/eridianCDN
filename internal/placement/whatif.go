package placement

import (
	"fmt"
	"slices"
	"time"

	apiv1 "eridian/api/v1"
)

// HypotheticalID is the member ID of the n-th (1-based) hypothetical
// server of site in a what-if. It is not a node ID, so it never collides
// with a real member.
func HypotheticalID(site string, n int) string { return fmt.Sprintf("hypothetical.%s.%03d", site, n) }

// WhatIf plans policy (nil = full replication) over members plus the
// hypothetical receiving servers of extra (PG6), and summarises the same
// filters and servers under every copy count of compare. Every figure is
// Status's, so the console never computes placement itself. Nothing is
// stored; extra must be valid (PlacementWhatIfRequest.Validate).
func WhatIf(shareID string, policy *apiv1.SharePlacement, members []StatusMember, extra []apiv1.PlacementExtraServers, compare []int, siteNames map[string]string, now time.Time) apiv1.PlacementWhatIf {
	all := slices.Clone(members)
	added := 0
	for _, x := range extra {
		for i := 1; i <= x.Count; i++ {
			all = append(all, StatusMember{Member: Member{NodeID: HypotheticalID(x.SiteID, i), SiteID: x.SiteID,
				GroupIDs: slices.Clone(x.GroupIDs), Role: apiv1.ShareReceiveOnly}, Name: fmt.Sprintf("New server %d", i), Hypothetical: true})
			added++
		}
	}
	out := apiv1.PlacementWhatIf{Schema: apiv1.SchemaPlacementWhatIf, ShareID: shareID, HypotheticalServers: added,
		Plan: Status(shareID, policy, all, siteNames, now), Scenarios: []apiv1.PlacementScenario{}}
	var base apiv1.SharePlacement
	if policy != nil {
		base = *policy
	}
	for _, c := range compare {
		p := base
		p.Copies = c
		out.Scenarios = append(out.Scenarios, Scenario(Status(shareID, &p, all, siteNames, now)))
	}
	return out
}

// Scenario summarises a placement status for a what-if comparison.
func Scenario(st apiv1.SharePlacementStatus) apiv1.PlacementScenario {
	sc := apiv1.PlacementScenario{Copies: st.Placement.Copies, Mode: st.Mode, FullBytes: st.FullBytes, PlannedBytes: st.PlannedBytes,
		InsufficientZones: st.InsufficientZones, Zones: make([]apiv1.PlacementScenarioZone, 0, len(st.Zones))}
	for _, z := range st.Zones {
		sz := apiv1.PlacementScenarioZone{SiteID: z.SiteID, Available: z.Available, EffectiveCopies: z.EffectiveCopies,
			Insufficient: z.Insufficient, PlannedBytes: z.PlannedBytes}
		for _, n := range z.Nodes {
			if n.Eligible && !n.Lost {
				sz.ServerBytes = n.ExpectedBytes
				break
			}
		}
		sc.Holders += z.EffectiveCopies
		sc.Zones = append(sc.Zones, sz)
	}
	return sc
}

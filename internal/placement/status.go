package placement

import (
	"time"

	apiv1 "eridian/api/v1"
)

// StatusMember is a member with what the controller knows about it live.
type StatusMember struct {
	Member
	Name       string
	LostReason string
	// Report is the node's last report for the share (nil: none).
	Report     *apiv1.ShareReport
	ReportedAt time.Time
	// Hypothetical: a what-if server (PG6), not a real node.
	Hypothetical bool
}

// Status computes a share's placement and capacity plan under policy
// (nil = full replication): per zone the members that can hold copies, how
// many copies each file gets, the bytes each member is planned to keep
// (expected value of the hash spread) against what it reports holding and
// having free, and the repair backlog. siteNames labels zones.
func Status(shareID string, policy *apiv1.SharePlacement, members []StatusMember, siteNames map[string]string, now time.Time) apiv1.SharePlacementStatus {
	ms := make([]Member, len(members))
	byID := make(map[string]StatusMember, len(members))
	for i, m := range members {
		m.Lost = m.LostReason != ""
		ms[i] = m.Member
		byID[m.NodeID] = m
	}
	plan := New(policy, ms)
	st := apiv1.SharePlacementStatus{Schema: apiv1.SchemaSharePlacement, ShareID: shareID, Mode: apiv1.PlacementFull,
		Placement: plan.Policy(), Zones: []apiv1.PlacementZone{}, GeneratedAt: now.UTC()}
	if plan.Hashed() {
		st.Mode = apiv1.PlacementHashed
	}
	// Full replication is priced over the servers every other figure of
	// the plan uses: receiving members that are not lost. Counting lost
	// members too made a share in full mode look cheaper than "full"
	// whenever a member was offline, and the what-if's Full row disagree
	// with its own headline.
	receiving := int64(0)
	for _, m := range members {
		if r := m.Report; r != nil {
			st.LogicalBytes = max(st.LogicalBytes, r.Bytes)
			st.LogicalFiles = max(st.LogicalFiles, r.Files)
		}
		if m.Role.Receives() && m.LostReason == "" {
			receiving++
		}
	}
	st.FullBytes = st.LogicalBytes * receiving
	for _, z := range plan.Zones() {
		pz := apiv1.PlacementZone{SiteID: z.SiteID, SiteName: siteNames[z.SiteID], Members: len(z.Members),
			Eligible: len(z.Eligible), Available: len(z.Available), Lost: len(z.Eligible) - len(z.Available),
			EffectiveCopies: plan.Copies(z), Nodes: []apiv1.PlacementNode{}}
		pz.Copies = pz.Available
		if plan.Hashed() {
			pz.Copies = plan.Policy().Copies
		}
		if pz.Eligible == 0 {
			pz.Copies = 0
		}
		pz.Insufficient = pz.Eligible > 0 && (pz.Available < pz.Copies || pz.Available == 0)
		pz.PlannedBytes = st.LogicalBytes * int64(pz.EffectiveCopies)
		for _, id := range z.Members {
			m := byID[id]
			n := apiv1.PlacementNode{NodeID: id, Name: m.Name, Role: m.Role, State: apiv1.MemberPending,
				Eligible: plan.Eligible(id), Lost: m.LostReason != "", LostReason: m.LostReason, Hypothetical: m.Hypothetical}
			if n.Eligible && !n.Lost && pz.Available > 0 {
				n.ExpectedBytes = st.LogicalBytes * int64(pz.EffectiveCopies) / int64(pz.Available)
			}
			if r := m.Report; r != nil {
				n.State, n.Files, n.Bytes, n.FreeBytes, n.Pending, n.Surplus = r.State, r.Files, r.Bytes, r.FreeBytes, r.Pending, r.Surplus
				if !m.ReportedAt.IsZero() {
					t := m.ReportedAt.UTC()
					n.ReportedAt = &t
				}
				if need := n.ExpectedBytes - n.Bytes; r.FreeBytes > 0 && need > 0 && uint64(need) > r.FreeBytes {
					n.OverCapacity = true
				}
			}
			if n.OverCapacity {
				st.OverCapacityNodes++
			}
			if n.Eligible && !n.Lost {
				st.Pending += n.Pending
				if n.Pending > 0 {
					st.UnderReplicated = true
				}
			}
			st.Surplus += n.Surplus
			pz.Nodes = append(pz.Nodes, n)
		}
		if pz.Insufficient {
			st.InsufficientZones++
			st.UnderReplicated = true
		}
		st.PlannedBytes += pz.PlannedBytes
		st.Zones = append(st.Zones, pz)
	}
	return st
}

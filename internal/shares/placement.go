package shares

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	replicas "eridian/internal/placement"
	"eridian/internal/store"
)

// Liveness says why a membership does not count for replica placement
// (control.Service.LostReason). Options.Reports implementing it is used;
// otherwise every member counts as available.
type Liveness interface {
	LostReason(nodeID, shareID string) string
}

// checkPlacement refuses a placement policy naming sites or groups that do
// not exist.
func checkPlacement(r *store.ReadTx, p *apiv1.SharePlacement, field string) error {
	if p == nil {
		return nil
	}
	for _, x := range []struct {
		kind apiv1.ResourceKind
		ids  []string
		f    string
	}{{apiv1.ResourceSite, p.SiteIDs, "site_ids"}, {apiv1.ResourceGroup, p.GroupIDs, "group_ids"}} {
		for i, id := range x.ids {
			if _, err := r.Get(x.kind, id); err != nil {
				if apiv1.CodeOf(err) == apiv1.CodeNotFound {
					return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s %s does not exist", x.kind, id).
						WithField(fmt.Sprintf("%s%s[%d]", field, x.f, i))
				}
				return err
			}
		}
	}
	return nil
}

// Placement returns share id's placement status and capacity plan under
// its policy, or under policy when override is set (a dry run: nothing
// changes). Only members on approved nodes take part, as in snapshots.
func (s *Service) Placement(ctx context.Context, id string, policy *apiv1.SharePlacement, override bool) (apiv1.SharePlacementStatus, error) {
	if override && policy != nil {
		if err := policy.Validate(); err != nil {
			e := err.(*apiv1.Error)
			return apiv1.SharePlacementStatus{}, e.WithField("placement." + e.Field)
		}
	}
	policy, in, sites, err := s.placementInputs(ctx, id, policy, override, nil)
	if err != nil {
		return apiv1.SharePlacementStatus{}, err
	}
	st := replicas.Status(id, policy, in, sites, time.Now())
	st.LinkWarnings, st.LinkWarningsTotal = s.linkWarnings(in)
	return st, nil
}

// LinkReach gives nodes' reachability (card PD3, control.Service);
// Options.Reports implementing it adds link warnings to placement.
type LinkReach interface {
	LinkEndpoint(id string) (apiv1.LinkEndpoint, bool)
}

// linkWarnings lists sending/receiving member pairs that cannot connect
// in either direction (card PD3), bounded by
// apiv1.MaxPlacementLinkWarnings, with the total.
func (s *Service) linkWarnings(in []replicas.StatusMember) ([]apiv1.PlacementLinkWarning, int) {
	lr, ok := s.opts.Reports.(LinkReach)
	if !ok {
		return nil, 0
	}
	ends := make(map[string]apiv1.LinkEndpoint, len(in))
	for _, m := range in {
		if e, ok := lr.LinkEndpoint(m.NodeID); ok {
			ends[m.NodeID] = e
		}
	}
	var out []apiv1.PlacementLinkWarning
	total := 0
	for _, from := range in {
		fe, ok := ends[from.NodeID]
		if !ok || !from.Role.Sends() {
			continue
		}
		for _, to := range in {
			te, ok := ends[to.NodeID]
			if !ok || to.NodeID == from.NodeID || !to.Role.Receives() {
				continue
			}
			c := apiv1.ChooseLink(te, fe, false)
			if c.Mode != apiv1.LinkNone {
				continue
			}
			total++
			if len(out) < apiv1.MaxPlacementLinkWarnings {
				out = append(out, apiv1.PlacementLinkWarning{FromNodeID: from.NodeID, FromName: from.Name,
					ToNodeID: to.NodeID, ToName: to.Name, Reason: c.Reason})
			}
		}
	}
	return out, total
}

// PlacementWhatIf plans req's policy over share id's members plus
// req's hypothetical servers and compares copy counts (PG6). A dry run:
// nothing changes.
func (s *Service) PlacementWhatIf(ctx context.Context, id string, req apiv1.PlacementWhatIfRequest) (apiv1.PlacementWhatIf, error) {
	req.Schema = apiv1.SchemaPlacementWhatIfRequest
	if err := req.Validate(); err != nil {
		return apiv1.PlacementWhatIf{}, err
	}
	policy, in, sites, err := s.placementInputs(ctx, id, req.Placement, true, req.ExtraServers)
	if err != nil {
		return apiv1.PlacementWhatIf{}, err
	}
	out := replicas.WhatIf(id, policy, in, req.ExtraServers, req.CompareCopies, sites, time.Now())
	out.Plan.LinkWarnings, out.Plan.LinkWarningsTotal = s.linkWarnings(in)
	return out, nil
}

// placementInputs loads what placement needs of share id: the policy (the
// share's unless override), its members on approved nodes with their live
// state and reports, and site names. extra's sites and groups must exist.
func (s *Service) placementInputs(ctx context.Context, id string, policy *apiv1.SharePlacement, override bool, extra []apiv1.PlacementExtraServers) (*apiv1.SharePlacement, []replicas.StatusMember, map[string]string, error) {
	if err := validID(id, apiv1.PrefixShare, "id"); err != nil {
		return nil, nil, nil, err
	}
	st, err := s.store()
	if err != nil {
		return nil, nil, nil, err
	}
	var (
		members []apiv1.ShareMember
		nodes   = map[string]apiv1.NodeIdentity{}
		sites   = map[string]string{}
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		sh, err := loadShare(r, id)
		if err != nil {
			return err
		}
		if !override {
			policy = sh.Policy.Placement
		} else if err := checkPlacement(r, policy, "placement."); err != nil {
			return err
		}
		for i, x := range extra {
			f := fmt.Sprintf("extra_servers[%d].", i)
			if err := checkPlacement(r, &apiv1.SharePlacement{SiteIDs: []string{x.SiteID}}, f); err != nil {
				if e, ok := err.(*apiv1.Error); ok {
					return e.WithField(f + "site_id")
				}
				return err
			}
			if err := checkPlacement(r, &apiv1.SharePlacement{GroupIDs: x.GroupIDs}, f); err != nil {
				return err
			}
		}
		suffix := "." + id
		if err := listAll(r, apiv1.ResourceShareMember, "", func(res store.Resource) (bool, error) {
			if !strings.HasSuffix(res.ID, suffix) {
				return true, nil
			}
			m, err := decodeMember(res)
			if err != nil {
				return false, err
			}
			n, err := loadNode(r, m.NodeID)
			if err != nil {
				if apiv1.CodeOf(err) == apiv1.CodeNotFound {
					return true, nil
				}
				return false, err
			}
			if n.Membership == apiv1.MembershipApproved {
				members, nodes[n.ID] = append(members, m), n
			}
			return true, nil
		}); err != nil {
			return err
		}
		return listAll(r, apiv1.ResourceSite, "", func(res store.Resource) (bool, error) {
			var l struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(res.Data, &l) == nil {
				sites[res.ID] = l.Name
			}
			return true, nil
		})
	})
	if err != nil {
		return nil, nil, nil, err
	}
	live, _ := s.opts.Reports.(Liveness)
	in := make([]replicas.StatusMember, 0, len(members))
	cache := map[string]map[string]apiv1.ShareReport{}
	at := map[string]time.Time{}
	for _, m := range members {
		n := nodes[m.NodeID]
		sm := replicas.StatusMember{Member: replicas.Member{NodeID: n.ID, SiteID: n.SiteID, GroupIDs: n.GroupIDs, Role: m.Role}, Name: n.Name}
		if live != nil {
			sm.LostReason = live.LostReason(n.ID, id)
		}
		if s.opts.Reports != nil {
			reps, ok := cache[n.ID]
			if !ok {
				reps, at[n.ID] = s.opts.Reports.ShareReports(n.ID)
				cache[n.ID] = reps
			}
			if r, ok := reps[id]; ok && r.MemberRevision == m.Revision {
				sm.Report, sm.ReportedAt = &r, at[n.ID]
			}
		}
		in = append(in, sm)
	}
	return policy, in, sites, nil
}

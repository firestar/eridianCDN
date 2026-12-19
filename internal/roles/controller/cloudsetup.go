package controller

import (
	"context"
	"slices"

	apiv1 "meridian/api/v1"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/shares"
)

// CloudNodeSetup writes a cloud provision's placement and share assignments
// to a newly enrolled node (cloud.NodeSetup, card 34). The node stays
// pending with delivery held: this sets its site and groups and adds share
// memberships, nothing else. Groups are added to any the node already has;
// repeating it changes nothing.
type CloudNodeSetup struct {
	Enroll  *enroll.Service
	Control *control.Service
	Shares  *shares.Service
}

// ApplyNodeSetup implements cloud.NodeSetup.
func (c CloudNodeSetup) ApplyNodeSetup(ctx context.Context, actor apiv1.Actor, nodeID string, pl *apiv1.CloudPlacement, list []apiv1.CloudShareAssignment) error {
	if !pl.Empty() {
		var err error
		// A concurrent node write (heartbeat metadata, an operator) may
		// bump the revision between read and write; try again a few times.
		for range 5 {
			var n apiv1.NodeIdentity
			if n, err = c.Enroll.GetNode(ctx, nodeID); err != nil {
				return err
			}
			a := apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, SiteID: n.SiteID, GroupIDs: slices.Clone(n.GroupIDs)}
			if pl.SiteID != "" {
				a.SiteID = pl.SiteID
			}
			for _, g := range pl.GroupIDs {
				if !slices.Contains(a.GroupIDs, g) {
					a.GroupIDs = append(a.GroupIDs, g)
				}
			}
			if _, err = c.Control.SetAssignment(ctx, actor, nodeID, n.Revision, a); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
				break
			}
		}
		if err != nil {
			return err
		}
	}
	for _, s := range list {
		if _, err := c.Shares.Assign(ctx, actor, s.ShareID, apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment,
			Assign: []apiv1.ShareAssignmentItem{{NodeID: nodeID, Role: s.Role, Path: s.Path}}}); err != nil {
			return err
		}
	}
	return nil
}

package controller

import (
	"context"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/reach"
)

// CloudReach lets the provisioning engine enroll new cloud servers over
// connections the controller opens (card PD2 on PD1's reach service).
type CloudReach struct{ *reach.Service }

var _ cloud.Reach = CloudReach{}

// SetAddresses records the new server's reach: controller_dials with its
// control listener and role ports at its (public) address.
func (r CloudReach) SetAddresses(ctx context.Context, actor apiv1.Actor, nodeID string, addrs []apiv1.ReachAddress) error {
	var err error
	for range 5 {
		var st apiv1.ReachStatus
		if st, err = r.Status(ctx, nodeID); err != nil {
			return err
		}
		_, err = r.Put(ctx, actor, apiv1.ReachScopeNode, nodeID, st.Record.Revision, apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest,
			Mode: apiv1.ReachControllerDials, Addresses: addrs})
		if apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
			return err
		}
	}
	return err
}

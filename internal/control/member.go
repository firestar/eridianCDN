package control

import apiv1 "eridian/api/v1"

// Member reports whether node id is still part of the fleet: known to
// the control service and approved or pending. Revoked and
// decommissioned nodes, and nodes no longer known at all, are not
// (fleet counts such as "servers reporting" leave them out).
func (s *Service) Member(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[id]
	if ns == nil || ns.snap == nil {
		return false
	}
	m := ns.snap.Node.Membership
	return m == apiv1.MembershipApproved || m == apiv1.MembershipPending
}

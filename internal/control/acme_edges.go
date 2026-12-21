package control

import (
	"sort"

	apiv1 "eridian/api/v1"
	"eridian/internal/certs"
)

// ACMEEdges lists the online nodes whose desired snapshot satisfies has,
// with how the control connection is opened and the public address
// recorded for their HTTP listener (card PD5: HTTP-01 readiness explains
// which edges the CA must reach on port 80). Challenges reach
// controller-dialed edges over the connection the controller opens (card
// PD1), like every snapshot.
func (s *Service) ACMEEdges(has func(*apiv1.ClusterSnapshot) bool) []certs.Edge {
	s.mu.Lock()
	var ids []string
	for id, ns := range s.nodes {
		if ns.snap != nil && ns.conn == apiv1.ConnOnline && has(ns.snap) {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	sort.Strings(ids)
	out := make([]certs.Edge, 0, len(ids))
	for _, id := range ids {
		r := s.Reach(id)
		e := certs.Edge{NodeID: id, Mode: r.Mode}
		for _, a := range r.Addresses {
			if a.Role == apiv1.ReachRoleEdgeHTTP {
				e.PublicHTTP = a.Public
			}
		}
		out = append(out, e)
	}
	return out
}

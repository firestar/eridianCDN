package control

import (
	"slices"

	apiv1 "eridian/api/v1"
)

// OnlineNodes lists the nodes whose control stream is online now (card
// ST5: a node listener change waits for each to reconnect).
func (s *Service) OnlineNodes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id, ns := range s.nodes {
		if ns.conn == apiv1.ConnOnline {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// Live reports whether node id is online by the controller's offline rule
// (heartbeats within OfflineAfter: online or stale) and its status is not
// failing. Site DNS (contract v51, dnsrecords) lists only live edges; a
// node going offline is an event, so the next rebuild kicks a DNS pass.
func (s *Service) Live(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[id]
	return ns != nil && (ns.conn == apiv1.ConnOnline || ns.conn == apiv1.ConnStale) && ns.status != apiv1.StatusFailing
}

// ListenProbePeers lists the online nodes whose agent runs listener
// probes (apiv1.CapabilityListenProbe; ST5 follow-up).
func (s *Service) ListenProbePeers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id, ns := range s.nodes {
		if ns.conn == apiv1.ConnOnline && ns.listenProbe {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// KnownNodes lists the approved nodes, online or not (ST5 follow-up: the
// previous node listener stays open until each polled on the new one).
func (s *Service) KnownNodes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id, ns := range s.nodes {
		if ns.snap != nil && ns.snap.Node.Membership == apiv1.MembershipApproved {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

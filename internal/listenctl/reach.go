package listenctl

import apiv1 "eridian/api/v1"

// probeHost is the host from (a peer node ID; "" for the controller)
// reaches node's listener for key at (card PD3): its explicit address
// for the key's role, else fallback when from can reach the node at all.
// ok false: from cannot reach it, so it is not asked to probe.
func (s *Service) probeHost(from, node, key, fallback string) (string, bool) {
	if s.opts.Reach == nil {
		return fallback, true
	}
	to, addrs, ok := s.opts.Reach(node)
	if !ok {
		return fallback, true
	}
	fe := apiv1.ControllerLinkEndpoint
	if from != "" {
		if fe, _, ok = s.opts.Reach(from); !ok {
			return fallback, true
		}
	}
	return apiv1.ProbeHost(fe, to, apiv1.ListenKeyRole(key), addrs, fallback)
}

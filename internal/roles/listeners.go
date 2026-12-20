package roles

import (
	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/control"
	"eridian/internal/lifecycle"
	"eridian/internal/listenslot"
	"eridian/internal/nodesettings"
	"eridian/internal/roles/agent"
)

// registerListeners hands every node listener slot to the node settings
// applier (card ST5). After a move the heartbeat reports the new address
// (route tests, peer transfers).
func registerListeners(cfg *config.Config, ctl *control.Agent, ap *nodesettings.Applier, svcs []lifecycle.Service) {
	for _, s := range svcs {
		ls, ok := s.(*listenslot.Service)
		if !ok || ls.Key == "" {
			continue
		}
		key := ls.Key
		ap.Listeners.Add(&nodesettings.Listener{Service: ls, Moved: func(addr string) {
			switch key {
			case apiv1.NodeKeyListenLookup:
				ctl.SetListener(apiv1.NodeListenerLookupHTTP, agent.Advertised(addr))
			case apiv1.NodeKeyListenEdge:
				ctl.SetListener(apiv1.NodeListenerEdgeHTTP, agent.Advertised(addr))
			case apiv1.NodeKeyListenEdgeTLS:
				ctl.SetListener(apiv1.NodeListenerEdgeHTTPS, agent.Advertised(addr))
			case apiv1.NodeKeyListenAgent:
				// The peer address follows unless agent.advertise is set.
				adv := cfg.Agent != nil && cfg.Agent.Advertise != ""
				if snap, ok := ctl.Snapshot(); ok && snap.NodeSettings != nil {
					if v, ok := snap.NodeSettings.String(apiv1.NodeKeyAdvertise); ok && v != "" {
						adv = true
					}
				}
				if !adv {
					ctl.SetPeerAddress(agent.Advertised(addr))
				}
			}
			if ls.OnMove != nil {
				ls.OnMove(addr)
			}
			ctl.Nudge()
		}})
	}
}

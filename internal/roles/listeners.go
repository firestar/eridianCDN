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
	fileAdv := cfg.Agent != nil && cfg.Agent.Advertise != ""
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
				if !fileAdv {
					ap.SetFilePeerAddress(agent.Advertised(addr))
				}
				peer := agent.Advertised(addr)
				if fileAdv {
					peer = cfg.Agent.Advertise
				}
				if snap, ok := ctl.Snapshot(); ok && snap.NodeSettings != nil {
					if v, ok := snap.NodeSettings.String(apiv1.NodeKeyAdvertise); ok && v != "" {
						peer = v
					}
				}
				ctl.SetPeerAddress(peer)
			}
			if ls.OnMove != nil {
				ls.OnMove(addr)
			}
			ctl.Nudge()
		}})
		if key != apiv1.NodeKeyListenAgent {
			continue
		}
		// The peer listener binds the committed address (listeners.json)
		// at start: advertise that one, not the file's (card PD3 gap 2: a
		// lookup's listener enabled from the console has no file value).
		if init := ap.Listeners.Initial(key, ls.File); !fileAdv {
			ap.SetFilePeerAddress(agent.Advertised(init))
			ctl.SetPeerAddress(agent.Advertised(init))
		}
		// agent.advertise from the console applies only while the listener
		// is bound or about to be (an idle lookup peer slot advertises
		// nothing).
		slot, file, lst := ls.Slot, ls.File, ap.Listeners
		ap.PeerAddress = func(addr string) {
			if slot.Primary() == "" && lst.Initial(key, file) == "" {
				addr = ""
			}
			ctl.SetPeerAddress(addr)
		}
	}
}

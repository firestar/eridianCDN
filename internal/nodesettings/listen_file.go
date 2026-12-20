package nodesettings

import (
	apiv1 "eridian/api/v1"
	"eridian/internal/config"
)

// FileListeners are the configuration file's listener addresses of the
// enabled node roles by listener key (card ST5 seeds).
func FileListeners(cfg *config.Config) map[string]string {
	out := map[string]string{}
	set := func(k, v string) {
		if v != "" {
			out[k] = v
		}
	}
	if cfg.Agent != nil && cfg.Has(apiv1.RoleAgent) {
		set(apiv1.NodeKeyListenAgent, cfg.Agent.Listen)
	}
	if cfg.Lookup != nil && cfg.Has(apiv1.RoleLookup) {
		set(apiv1.NodeKeyListenLookup, cfg.Lookup.Listen)
		set(apiv1.NodeKeyListenLookupTLS, cfg.Lookup.TLSListen)
	}
	if cfg.Edge != nil && cfg.Has(apiv1.RoleEdge) {
		set(apiv1.NodeKeyListenEdge, cfg.Edge.Listen)
		set(apiv1.NodeKeyListenEdgeTLS, cfg.Edge.TLSListen)
		set(apiv1.NodeKeyListenEdgeQUIC, cfg.Edge.QUICListen)
	}
	return out
}

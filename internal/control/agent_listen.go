package control

import (
	apiv1 "eridian/api/v1"
)

// SetListener replaces the address reported for listener kind (card ST5:
// a node listener moved); addr "" drops it.
func (a *Agent) SetListener(kind apiv1.NodeListenerKind, addr string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []apiv1.NodeListener
	for _, l := range a.Listeners {
		if l.Kind != kind {
			out = append(out, l)
		}
	}
	if addr != "" {
		out = append(out, apiv1.NodeListener{Kind: kind, Address: addr})
	}
	a.Listeners = out
}

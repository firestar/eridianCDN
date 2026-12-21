package control

import (
	"context"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Node reachability (card PD1). Reach records (resource "node_reach",
// internal/reach) decide per node whether the node dials the controller or
// the controller dials the node; this file is the control stream's side:
// explicit addresses replace guesses from the connection source address,
// the snapshot tells controller-dialed nodes their mode and carries
// per-node/group controller URLs, and heartbeats are counted per
// direction.

type ctlDialedKey struct{}

// WithControllerDialed marks ctx as serving a connection the controller
// opened to the node (internal/reach.Dialer).
func WithControllerDialed(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctlDialedKey{}, true)
}

// ControllerDialed reports whether ctx serves a controller-opened
// connection.
func ControllerDialed(ctx context.Context) bool {
	v, _ := ctx.Value(ctlDialedKey{}).(bool)
	return v
}

// ReachObservation is what the control stream saw of a node's
// reachability.
type ReachObservation struct {
	// Reported are the addresses in use after the last heartbeat; Guessed
	// the roles whose host came from the connection source address.
	Reported []apiv1.ReachReported
	Guessed  []apiv1.ReachRole
	// ControlListen is the node's control listener as reported.
	ControlListen string
	// LastNodeDialed and LastControllerDialed are the last heartbeats
	// received over a connection opened by the node or by the
	// controller; Connections* count the long polls held now.
	LastNodeDialed, LastControllerDialed time.Time
}

type reachState struct {
	mu   sync.Mutex
	obs  map[string]*ReachObservation
	res  map[string]apiv1.ReachResolution // by node ID, from the last rebuild
	recs map[string]apiv1.NodeReach
	// ends are the nodes' link endpoints from the last rebuild (card PD3).
	ends map[string]apiv1.LinkEndpoint
}

func (s *Service) reachLocked() *reachState {
	s.reachOnce.Do(func() {
		s.reach = &reachState{obs: map[string]*ReachObservation{}, res: map[string]apiv1.ReachResolution{}}
	})
	return s.reach
}

// setReach records the reach resolutions of a rebuild.
func (s *Service) setReach(cs clusterState) {
	rs := s.reachLocked()
	res := make(map[string]apiv1.ReachResolution, len(cs.nodes))
	for _, n := range cs.nodes {
		res[n.ID] = apiv1.ResolveReach(cs.reach, n.ID, n.GroupIDs)
	}
	rs.mu.Lock()
	rs.res, rs.recs = res, cs.reach
	rs.mu.Unlock()
}

// Reach returns node id's effective reachability as of the last rebuild.
func (s *Service) Reach(id string) apiv1.ReachResolution {
	rs := s.reachLocked()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r, ok := rs.res[id]; ok {
		return r
	}
	return apiv1.ReachResolution{Mode: apiv1.ReachNodeDials, ModeFrom: "default"}
}

// ControllerDialedNodes lists the nodes in controller_dials mode that
// have a control address (without one the snapshot keeps them node_dials).
func (s *Service) ControllerDialedNodes() map[string]apiv1.ReachResolution {
	rs := s.reachLocked()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	out := map[string]apiv1.ReachResolution{}
	for id, r := range rs.res {
		if r.Mode == apiv1.ReachControllerDials && r.Address(apiv1.ReachRoleControl) != "" {
			out[id] = r
		}
	}
	return out
}

// ReachObserved returns what the control stream saw of node id.
func (s *Service) ReachObserved(id string) (ReachObservation, bool) {
	rs := s.reachLocked()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	o, ok := rs.obs[id]
	if !ok {
		return ReachObservation{}, false
	}
	out := *o
	out.Reported, out.Guessed = slices.Clone(o.Reported), slices.Clone(o.Guessed)
	return out, true
}

// ReachSeen returns node id's effective reach mode (node_dials before the
// first rebuild) and the last heartbeat per direction. Callers may hold
// s.mu (rs.mu is always taken after it).
func (s *Service) ReachSeen(id string) apiv1.ReachSeen {
	rs := s.reachLocked()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	out := apiv1.ReachSeen{Mode: apiv1.ReachNodeDials}
	if r, ok := rs.res[id]; ok && r.Mode != "" {
		out.Mode = r.Mode
	}
	if o, ok := rs.obs[id]; ok {
		if !o.LastNodeDialed.IsZero() {
			t := o.LastNodeDialed
			out.LastNodeDialedAt = &t
		}
		if !o.LastControllerDialed.IsZero() {
			t := o.LastControllerDialed
			out.LastControllerDialedAt = &t
		}
	}
	return out
}

// reachHealth fills h's reach mode and last heartbeat per direction.
func (s *Service) reachHealth(h *apiv1.NodeHealth) {
	r := s.ReachSeen(h.NodeID)
	h.ReachMode, h.LastNodeDialedAt, h.LastControllerDialedAt = r.Mode, r.LastNodeDialedAt, r.LastControllerDialedAt
}

// applyReach replaces the heartbeat's peer and listener addresses with the
// node's explicit addresses and resolves bare ":port" ones against the
// connection's remote address, recording which were guessed.
func (s *Service) applyReach(ctx context.Context, nodeID string, hb *apiv1.Heartbeat, remote string) {
	res := s.Reach(nodeID)
	var reported []apiv1.ReachReported
	var guessed []apiv1.ReachRole
	resolve := func(role apiv1.ReachRole, addr string) string {
		if addr == "" {
			return ""
		}
		if ex := res.Address(role); ex != "" {
			reported = append(reported, apiv1.ReachReported{Role: role, Address: ex})
			return ex
		}
		out := ResolvePeerAddress(addr, remote)
		g := out != addr
		if g {
			guessed = append(guessed, role)
		}
		reported = append(reported, apiv1.ReachReported{Role: role, Address: out, Guessed: g})
		return out
	}
	hb.PeerAddress = resolve(apiv1.ReachRolePeer, hb.PeerAddress)
	for i := range hb.Listeners {
		hb.Listeners[i].Address = resolve(apiv1.ReachRole(hb.Listeners[i].Kind), hb.Listeners[i].Address)
	}
	if hb.ControlListen != "" {
		if ex := res.Address(apiv1.ReachRoleControl); ex != "" {
			reported = append(reported, apiv1.ReachReported{Role: apiv1.ReachRoleControl, Address: ex})
		} else if host, _, err := net.SplitHostPort(hb.ControlListen); err == nil && host != "" {
			reported = append(reported, apiv1.ReachReported{Role: apiv1.ReachRoleControl, Address: hb.ControlListen})
		} else {
			// Never dialed by guess: shown so the operator can confirm it.
			reported = append(reported, apiv1.ReachReported{Role: apiv1.ReachRoleControl,
				Address: ResolvePeerAddress(hb.ControlListen, remote), Guessed: true})
			guessed = append(guessed, apiv1.ReachRoleControl)
		}
	}
	now := s.now().UTC()
	rs := s.reachLocked()
	rs.mu.Lock()
	o := rs.obs[nodeID]
	if o == nil {
		o = &ReachObservation{}
		rs.obs[nodeID] = o
	}
	o.Reported, o.Guessed, o.ControlListen = reported, guessed, hb.ControlListen
	if ControllerDialed(ctx) {
		o.LastControllerDialed = now
	} else {
		o.LastNodeDialed = now
	}
	rs.mu.Unlock()
}

// NodeListenerOnline is OnlineNodes without controller-dialed nodes: the
// ones that use the controller's node listener (card ST5 trials wait for
// these only).
func (s *Service) NodeListenerOnline() []string {
	return s.withoutControllerDialed(s.OnlineNodes())
}

// NodeListenerKnown is KnownNodes without controller-dialed nodes.
func (s *Service) NodeListenerKnown() []string {
	return s.withoutControllerDialed(s.KnownNodes())
}

func (s *Service) withoutControllerDialed(ids []string) []string {
	cd := s.ControllerDialedNodes()
	return slices.DeleteFunc(ids, func(id string) bool { _, ok := cd[id]; return ok })
}

// stripLocalAddr hides the controller's local address of a
// controller-opened connection from listen-trial accounting (card ST5): it
// is an ephemeral port, never a node listener.
func stripLocalAddr(ctx context.Context) context.Context {
	if !ControllerDialed(ctx) {
		return ctx
	}
	return context.WithValue(ctx, http.LocalAddrContextKey, nil)
}

// readReach reads the reach records in the snapshot transaction.
func (s *Service) readReach(r *store.ReadTx) (map[string]apiv1.NodeReach, error) {
	if s.opts.Reach == nil {
		return nil, nil
	}
	return s.opts.Reach(r)
}

// reachModeLocked passes the applied snapshot's reach mode to ReachMode:
// "" while no approved snapshot decided it (pending, not enrolled, none
// yet), node_dials for an approved snapshot without one. Callers hold
// a.mu.
func (a *Agent) reachModeLocked() {
	if a.ReachMode == nil {
		return
	}
	var mode apiv1.ReachMode
	if a.snap != nil && a.snap.Node.Membership == apiv1.MembershipApproved {
		mode = apiv1.ReachNodeDials
		if a.snap.Reach != nil {
			mode = a.snap.Reach.Mode
		}
	}
	a.ReachMode(mode)
	// A mode change moves the control connection: drop idle ones so the
	// next request picks its connection by the new mode (a node switched
	// to node_dials must not keep reusing a controller-opened one).
	if a.reachModeSet && mode != a.reachMode && a.tr != nil {
		a.tr.CloseIdleConnections()
	}
	a.reachMode, a.reachModeSet = mode, true
}

// LoadReachMode loads the persisted snapshot (once) and passes its reach
// mode to ReachMode; call after setting ReachMode, before the node's HTTP
// clients run, so a restarted node keeps its mode from the start.
func (a *Agent) LoadReachMode() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.initLocked()
	a.reachModeLocked()
}

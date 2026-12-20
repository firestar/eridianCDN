package listenctl

import (
	"context"
	"sort"
	"strings"

	apiv1 "eridian/api/v1"
)

// ST5 follow-up: peer probes of node listener trials and the retiring
// previous node listener.

// ListenProbes are the probe requests for peer nodeID
// (control.Options.ListenProbes): pending ones not timed out yet.
func (s *Service) ListenProbes(nodeID string) []apiv1.ListenProbeRequest {
	if s == nil {
		return nil
	}
	now := s.opts.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []apiv1.ListenProbeRequest
	for _, p := range s.peer {
		if p.peer == nodeID && p.state == apiv1.ListenProbePending && now.Sub(p.issued) < peerProbeTimeout {
			out = append(out, apiv1.ListenProbeRequest{ID: p.id, Addr: p.addr})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > apiv1.MaxListenProbes {
		out = out[:apiv1.MaxListenProbes]
	}
	return out
}

// hasPeerProbesLocked reports whether trial subject k has peer probes.
// Callers hold s.mu.
func (s *Service) hasPeerProbesLocked(k string) bool {
	for _, p := range s.peer {
		if p.subject == k {
			return true
		}
	}
	return false
}

// peerProbesLocked lists the peer probes of trial subject k (node|key|to).
// Callers hold s.mu.
func (s *Service) peerProbesLocked(k string) []apiv1.NodeListenPeerProbe {
	now := s.opts.Now().UTC()
	var out []apiv1.NodeListenPeerProbe
	for _, p := range s.peer {
		if p.subject != k {
			continue
		}
		pp := apiv1.NodeListenPeerProbe{PeerNodeID: p.peer, Addr: p.addr, State: p.state, Message: p.message}
		if !p.at.IsZero() {
			at := p.at
			pp.At = &at
		}
		if p.state == apiv1.ListenProbePending && now.Sub(p.issued) >= peerProbeTimeout {
			pp.State, pp.Message = apiv1.ListenProbeNoAnswer, "the server did not answer within "+peerProbeTimeout.String()
		}
		out = append(out, pp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PeerNodeID < out[j].PeerNodeID })
	return out
}

// pruneLocked drops probe state of node's trials that it no longer
// reports. Callers hold s.mu.
func (s *Service) pruneLocked(node string, trials []apiv1.NodeListenTrialReport) {
	keep := map[string]bool{}
	for _, r := range trials {
		keep[node+"|"+r.Key+"|"+r.To] = true
	}
	for id, p := range s.peer {
		if p.target == node && !keep[p.subject] {
			delete(s.peer, id)
		}
	}
	for k := range s.probes {
		if strings.HasPrefix(k, node+"|") && !keep[k] {
			delete(s.probes, k)
		}
	}
}

// known is the set of approved nodes (nil without Options.Known). It is
// read without s.mu (it takes control's lock).
func (s *Service) known() map[string]bool {
	if s.opts.Known == nil {
		return nil
	}
	out := map[string]bool{}
	for _, id := range s.opts.Known() {
		out[id] = true
	}
	return out
}

// retiring is the previous node listener still open, with the servers
// that have not moved yet (nil: none).
func (s *Service) retiring() *apiv1.ListenRetiring {
	known := s.known()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retiringLocked(known)
}

// retiringLocked: servers pending are the stored ones not seen on the new
// listener and still known (nil known: all). Callers hold s.mu.
func (s *Service) retiringLocked(known map[string]bool) *apiv1.ListenRetiring {
	r := s.rec.Retiring
	if r == nil {
		return nil
	}
	out := *r
	out.Pending = []string{}
	for _, id := range r.Pending {
		if !s.retireSeen[id] && (known == nil || known[id]) {
			out.Pending = append(out.Pending, id)
		}
	}
	return &out
}

var retireActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "listen_retire"}

// checkRetiring closes the previous node listener once no server is
// pending.
func (s *Service) checkRetiring(ctx context.Context) {
	if r := s.retiring(); r != nil && len(r.Pending) == 0 {
		if err := s.closeRetiring(ctx, retireActor, r.TrialID, "every server moved to the new node listener"); err != nil &&
			apiv1.CodeOf(err) != apiv1.CodeNotFound {
			s.log.Warn("could not close the previous node listener", "err", err)
		}
	}
}

// ClosePrevious closes the previous node listener of trial id now
// (POST /api/v1/settings/listen/close-previous): servers that have not
// moved yet lose the controller until their controller_url is updated.
func (s *Service) ClosePrevious(ctx context.Context, actor apiv1.Actor, id string) (apiv1.ListenSettings, error) {
	if err := s.closeRetiring(ctx, actor, id, "closed by "+actorName(actor)); err != nil {
		return apiv1.ListenSettings{}, err
	}
	return s.Get(ctx)
}

func (s *Service) closeRetiring(ctx context.Context, actor apiv1.Actor, id, reason string) error {
	pending := s.retiring()
	if pending == nil || pending.TrialID != id {
		return apiv1.Errorf(apiv1.CodeNotFound, "no previous node listener of listen change %s is open", id).WithField("trial_id")
	}
	closed := false
	if err := s.write(ctx, actor, "previous node listener closed: "+reason, func(rec *record) {
		closed = rec.Retiring != nil && rec.Retiring.TrialID == id
		if closed {
			rec.Retiring, rec.RetireTo = nil, ""
		}
	}); err != nil {
		return err
	}
	if !closed {
		return apiv1.Errorf(apiv1.CodeNotFound, "no previous node listener of listen change %s is open", id).WithField("trial_id")
	}
	s.mu.Lock()
	s.retireSeen = map[string]bool{}
	s.mu.Unlock()
	if s.opts.Nodes != nil {
		s.opts.Nodes.Remove(pending.NodeListen)
	}
	s.audit(ctx, actor, "settings.listen_previous_closed", map[string]any{"trial_id": id, "node_listen": pending.NodeListen,
		"reason": reason, "pending": pending.Pending})
	s.log.Info("previous node listener closed", "addr", pending.NodeListen, "reason", reason, "servers_not_moved", len(pending.Pending))
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
	return nil
}

// reopenRetiring opens the previous node listener again after a restart
// while servers have not moved yet.
func (s *Service) reopenRetiring(ctx context.Context) {
	s.mu.Lock()
	r := s.rec.Retiring
	s.mu.Unlock()
	if r == nil || s.opts.Nodes == nil {
		return
	}
	go func() {
		select {
		case <-s.opts.Nodes.Started():
		case <-ctx.Done():
			return
		}
		if _, err := s.opts.Nodes.Add(r.NodeListen); err != nil {
			s.log.Warn("could not reopen the previous node listener for servers that have not moved yet", "addr", r.NodeListen, "err", err)
			return
		}
		s.log.Info("previous node listener reopened until every server moved", "addr", r.NodeListen, "servers", len(r.Pending))
	}()
}

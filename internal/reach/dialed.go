package reach

import (
	"context"
	"encoding/json"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Durable dial marks (PD1 gap: stranded controller-dialed nodes). A node
// running on controller-opened connections never dials the controller
// until an approved snapshot, delivered over one of those connections,
// tells it node_dials. So the controller keeps dialing a node it dialed
// once (resource reach_dialed, by node ID) until the node heartbeats over
// a connection it opened itself, whatever the node's resolved mode: also
// while the node is pending (no heartbeats at all) and across controller
// restarts (the control stream's observations are in memory only).

// dialedMark records that the controller dials node NodeID at Address
// since Since.
type dialedMark struct {
	NodeID   string    `json:"node_id"`
	Address  string    `json:"address"`
	Since    time.Time `json:"since"`
	revision uint64
}

func readDialed(r *store.ReadTx) (map[string]dialedMark, error) {
	out := map[string]dialedMark{}
	err := listAll(r, apiv1.ResourceReachDialed, func(res store.Resource) error {
		var m dialedMark
		if json.Unmarshal(res.Data, &m) == nil && m.Address != "" {
			m.NodeID, m.revision = res.ID, res.Revision
			out[res.ID] = m
		}
		return nil
	})
	return out, err
}

// dialedIn reports whether node id heartbeat over a connection it opened
// itself after since and after its last heartbeat over a
// controller-opened one: the handover is over.
func (s *Service) dialedIn(id string, since time.Time) bool {
	if s.opts.Control == nil {
		return false
	}
	o, ok := s.opts.Control.ReachObserved(id)
	return ok && o.LastNodeDialed.After(o.LastControllerDialed) && o.LastNodeDialed.After(since)
}

// keepDialing is where to keep dialing live node n that left
// controller_dials, "" for nowhere: its dial mark's (or, without one, a
// pending node's controller-dialed enrollment's) address until it dials
// in, the explicit control address winning; else the in-memory handover
// (handoverAddr).
func (s *Service) keepDialing(w world, n apiv1.NodeIdentity, res apiv1.ReachResolution, prev map[string]string) string {
	pick := func(addr string) string {
		if ex := res.Address(apiv1.ReachRoleControl); ex != "" {
			return ex
		}
		return addr
	}
	if m, ok := w.dialed[n.ID]; ok {
		if s.dialedIn(n.ID, m.Since) {
			return ""
		}
		return pick(m.Address)
	}
	if addr := s.handoverAddr(n.ID, res, prev); addr != "" {
		return addr
	}
	if n.Membership == apiv1.MembershipPending && !s.dialedIn(n.ID, time.Time{}) {
		for _, e := range w.enrols {
			if e.State == apiv1.ReachEnrollEnrolled && e.NodeID == n.ID && e.Address != "" {
				return pick(e.Address)
			}
		}
	}
	return ""
}

// syncMarks makes the dial marks match dialed (node ID -> address):
// new nodes get a mark, moved ones a new address, the rest lose theirs.
func (s *Service) syncMarks(ctx context.Context, have map[string]dialedMark, dialed map[string]string, now time.Time) {
	var put []dialedMark
	var drop []string
	for id, addr := range dialed {
		m, ok := have[id]
		switch {
		case !ok:
			put = append(put, dialedMark{NodeID: id, Address: addr, Since: now.UTC()})
		case m.Address != addr:
			m.Address = addr
			put = append(put, m)
		}
	}
	for id := range have {
		if _, ok := dialed[id]; !ok {
			drop = append(drop, id)
		}
	}
	if len(put) == 0 && len(drop) == 0 {
		return
	}
	st, err := s.store()
	if err != nil {
		return
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		for _, m := range put {
			data, _ := json.Marshal(m)
			ch := store.Change{Actor: systemActor, Summary: "controller dials server " + m.NodeID + " at " + m.Address}
			cur, gerr := tx.Get(apiv1.ResourceReachDialed, m.NodeID)
			switch {
			case gerr == nil:
				if _, err := tx.Update(apiv1.ResourceReachDialed, m.NodeID, cur.Revision, data, ch); err != nil {
					return err
				}
			case apiv1.CodeOf(gerr) == apiv1.CodeNotFound:
				if _, err := tx.Recreate(apiv1.ResourceReachDialed, m.NodeID, data, ch); err != nil {
					return err
				}
			default:
				return gerr
			}
		}
		for _, id := range drop {
			cur, gerr := tx.Get(apiv1.ResourceReachDialed, id)
			if apiv1.CodeOf(gerr) == apiv1.CodeNotFound {
				continue
			}
			if gerr != nil {
				return gerr
			}
			if _, err := tx.Delete(apiv1.ResourceReachDialed, id, cur.Revision,
				store.Change{Actor: systemActor, Summary: "controller stopped dialing server " + id}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		s.opts.Logger.Warn("could not record the dialed servers", "err", err)
	}
}

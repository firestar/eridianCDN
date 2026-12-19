package control

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// Node actions (card 37b): agent-side automation actions (redial,
// alternate path, throttle, rescan) are resources of kind node_action,
// delivered with the target node's snapshot while pending and settled by
// the node's acknowledgment (Heartbeat.ActionResults).

// maxKeptNodeActions bounds the finished actions kept per node; older
// ones are deleted (their history and audit events remain).
const maxKeptNodeActions = 32

func decodeNodeAction(res store.Resource) (apiv1.NodeActionRecord, error) {
	var rec apiv1.NodeActionRecord
	if err := json.Unmarshal(res.Data, &rec); err != nil {
		return rec, apiv1.Wrap(apiv1.CodeInternal, err, "decode node action")
	}
	rec.Revision = res.Revision
	return rec, nil
}

// nodeActionsOf lists node's action records, oldest first.
func nodeActionsOf(r *store.ReadTx, node string) ([]apiv1.NodeActionRecord, []store.Resource, error) {
	var recs []apiv1.NodeActionRecord
	var rows []store.Resource
	err := listAll(r, apiv1.ResourceNodeAction, func(res store.Resource) error {
		rec, err := decodeNodeAction(res)
		if err == nil && rec.NodeID == node {
			recs, rows = append(recs, rec), append(rows, res)
		}
		return nil // one bad record must not block the others
	})
	idx := make([]int, len(recs))
	for i := range idx {
		idx[i] = i
	}
	slices.SortFunc(idx, func(a, b int) int {
		if c := recs[a].CreatedAt.Compare(recs[b].CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(recs[a].Action.ID, recs[b].Action.ID)
	})
	outR, outS := make([]apiv1.NodeActionRecord, len(idx)), make([]store.Resource, len(idx))
	for i, k := range idx {
		outR[i], outS[i] = recs[k], rows[k]
	}
	return outR, outS, err
}

// pendingNodeActions lists the pending node actions by node ID, oldest
// first, at most MaxNodeActions per node. Expired ones are still
// delivered: the node reports them failed (expired), which settles them.
func pendingNodeActions(r *store.ReadTx) (map[string][]apiv1.NodeAction, error) {
	var all []apiv1.NodeActionRecord
	err := listAll(r, apiv1.ResourceNodeAction, func(res store.Resource) error {
		rec, err := decodeNodeAction(res)
		if err != nil || rec.State != apiv1.ActionPending || rec.Validate() != nil {
			return nil
		}
		all = append(all, rec)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(all, func(a, b apiv1.NodeActionRecord) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.Action.ID, b.Action.ID)
	})
	out := map[string][]apiv1.NodeAction{}
	for _, rec := range all {
		if len(out[rec.NodeID]) < apiv1.MaxNodeActions {
			out[rec.NodeID] = append(out[rec.NodeID], rec.Action)
		}
	}
	return out, nil
}

// SupportsNodeActions reports whether node id's agent advertised
// apiv1.CapabilityNodeActions in its last heartbeat; known is false
// before the first heartbeat since the controller started.
func (s *Service) SupportsNodeActions(id string) (ok, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[id]
	if ns == nil || ns.lastHB.IsZero() {
		return false, false
	}
	return ns.nodeActions, true
}

// RequestNodeAction queues node action a (ID and times assigned here) for
// approved node id, delivered with its next snapshot. A pending action of
// the same kind and peer is returned instead of adding another. It fails
// with CodeFailedPrecondition when the node, or the peer of a link
// action, is not an approved member, or the node's agent does not run
// node actions; CodeResourceExhausted while MaxNodeActions are pending.
func (s *Service) RequestNodeAction(ctx context.Context, actor apiv1.Actor, id, ruleID string, a apiv1.NodeAction) (apiv1.NodeActionRecord, error) {
	var rec apiv1.NodeActionRecord
	if err := apiv1.ValidateID(id, apiv1.PrefixNode); err != nil {
		return rec, err.(*apiv1.Error).WithField("node_id")
	}
	if ok, known := s.SupportsNodeActions(id); known && !ok {
		return rec, apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s runs an agent without node actions (%s); upgrade it", id, apiv1.CapabilityNodeActions)
	}
	st, err := s.store()
	if err != nil {
		return rec, err
	}
	created, abandoned := false, false
	err = st.Update(ctx, func(tx *store.Tx) error {
		created, abandoned = false, false
		n, err := loadNodeTx(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if n.Membership != apiv1.MembershipApproved {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s is %s", id, n.Membership)
		}
		if a.Kind.PeerScoped() {
			if a.PeerNodeID == id {
				return apiv1.NewError(apiv1.CodeInvalidArgument, "peer_node_id must be another node").WithField("peer_node_id")
			}
			p, err := loadNodeTx(&tx.ReadTx, a.PeerNodeID)
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "peer %s no longer exists", a.PeerNodeID)
			}
			if err != nil {
				return err
			}
			if p.Membership != apiv1.MembershipApproved {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "peer %s is %s", a.PeerNodeID, p.Membership)
			}
		}
		now := tx.Now().UTC()
		recs, rows, err := nodeActionsOf(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		pending := 0
		for i, o := range recs {
			if o.State != apiv1.ActionPending {
				continue
			}
			// A node that never acknowledged (offline, or an agent without
			// node actions seen only before a controller restart) must not
			// hold a pending slot forever: settle it failed one TTL after
			// it expired (the node reports expired ones itself before that).
			if !now.Before(o.Action.ExpiresAt.Add(apiv1.NodeActionTTL)) {
				if err := abandonNodeAction(tx, &recs[i], &rows[i], now, actor); err != nil {
					return err
				}
				abandoned = true
				continue
			}
			if o.Action.Kind == a.Kind && o.Action.PeerNodeID == a.PeerNodeID && now.Before(o.Action.ExpiresAt) {
				rec = o
				return nil
			}
			pending++
		}
		if pending >= apiv1.MaxNodeActions {
			return apiv1.Errorf(apiv1.CodeResourceExhausted, "node %s already has %d pending node actions", id, pending)
		}
		a.ID, a.IssuedAt, a.ExpiresAt = apiv1.NewID(apiv1.PrefixNodeAction), now, now.Add(apiv1.NodeActionTTL)
		rec = apiv1.NodeActionRecord{Schema: apiv1.SchemaNodeAction, NodeID: id, Action: a, State: apiv1.ActionPending,
			CreatedAt: now, Actor: actor, RuleID: ruleID, Revision: 1}
		if err := rec.Validate(); err != nil {
			return err
		}
		data := map[string]any{"node_id": id, "kind": a.Kind}
		if a.PeerNodeID != "" {
			data["peer_node_id"] = a.PeerNodeID
		}
		if ruleID != "" {
			data["rule_id"] = ruleID
		}
		if _, err := tx.Create(apiv1.ResourceNodeAction, a.ID, mustJSON(rec), store.Change{Actor: actor,
			Summary: "node " + string(a.Kind) + " requested", EventData: mustJSON(data)}); err != nil {
			return err
		}
		created = true
		return pruneNodeActions(tx, recs, rows, actor)
	})
	if err == nil && (created || abandoned) {
		s.Notify()
	}
	return rec, err
}

// abandonNodeAction settles pending rec (stored as row) failed because
// its node never acknowledged it; rec and row are updated in place.
func abandonNodeAction(tx *store.Tx, rec *apiv1.NodeActionRecord, row *store.Resource, now time.Time, actor apiv1.Actor) error {
	rec.State, rec.FinishedAt, rec.Message = apiv1.ActionFailed, &now, "not acknowledged by the node before it expired"
	rec.Revision = row.Revision + 1
	data := map[string]any{"node_id": rec.NodeID, "kind": rec.Action.Kind, "state": rec.State, "message": rec.Message}
	rev, err := tx.Update(apiv1.ResourceNodeAction, rec.Action.ID, row.Revision, mustJSON(*rec), store.Change{Actor: actor,
		Summary: "node " + string(rec.Action.Kind) + " abandoned", EventData: mustJSON(data)})
	if err != nil {
		return err
	}
	row.Revision = rev.Number
	return nil
}

// pruneNodeActions deletes the oldest finished records beyond
// maxKeptNodeActions (recs, rows oldest first).
func pruneNodeActions(tx *store.Tx, recs []apiv1.NodeActionRecord, rows []store.Resource, actor apiv1.Actor) error {
	finished := 0
	for _, r := range recs {
		if r.State != apiv1.ActionPending {
			finished++
		}
	}
	for i := 0; i < len(recs) && finished > maxKeptNodeActions; i++ {
		if recs[i].State == apiv1.ActionPending {
			continue
		}
		if _, err := tx.Delete(apiv1.ResourceNodeAction, rows[i].ID, rows[i].Revision, store.Change{Actor: actor, Summary: "node action pruned"}); err != nil {
			return err
		}
		finished--
	}
	return nil
}

// recordNodeActionResults settles node's pending actions with the
// outcomes it reported. Results for other nodes' actions, unknown or
// finished actions are ignored. It returns the records settled.
func (s *Service) recordNodeActionResults(ctx context.Context, nodeID string, results []apiv1.NodeActionResult) []apiv1.NodeActionRecord {
	st, err := s.store()
	if err != nil {
		return nil
	}
	var done []apiv1.NodeActionRecord
	node := apiv1.Actor{Kind: apiv1.ActorNode, ID: nodeID}
	err = st.Update(ctx, func(tx *store.Tx) error {
		done = done[:0]
		for _, res := range results {
			if apiv1.ValidateID(res.ID, apiv1.PrefixNodeAction) != nil || (res.State != apiv1.ActionDone && res.State != apiv1.ActionFailed) {
				continue
			}
			row, err := tx.Get(apiv1.ResourceNodeAction, res.ID)
			if err != nil {
				continue
			}
			rec, err := decodeNodeAction(row)
			if err != nil || rec.State != apiv1.ActionPending || rec.NodeID != nodeID {
				continue
			}
			at := res.At.UTC()
			if at.IsZero() {
				at = tx.Now().UTC()
			}
			rec.State, rec.FinishedAt, rec.Message = res.State, &at, cleanText(res.Message)
			if len(rec.Message) > 512 {
				rec.Message = rec.Message[:512]
			}
			rec.Revision = row.Revision + 1
			data := map[string]any{"node_id": nodeID, "kind": rec.Action.Kind, "state": res.State, "message": rec.Message}
			if rec.Action.PeerNodeID != "" {
				data["peer_node_id"] = rec.Action.PeerNodeID
			}
			if rec.RuleID != "" {
				data["rule_id"] = rec.RuleID
			}
			if _, err := tx.Update(apiv1.ResourceNodeAction, rec.Action.ID, row.Revision, mustJSON(rec), store.Change{Actor: node,
				Summary: "node " + string(rec.Action.Kind) + " " + string(res.State), EventData: mustJSON(data)}); err != nil {
				return err
			}
			done = append(done, rec)
		}
		return nil
	})
	if err != nil {
		s.log.Warn("could not record node action results; the node repeats them", "node_id", nodeID, "err", err)
		return nil
	}
	if len(done) > 0 {
		s.Notify() // settled actions leave the node's snapshot
	}
	return done
}

// NodeActions lists node id's actions, newest first.
func (s *Service) NodeActions(ctx context.Context, id string) (apiv1.NodeActionList, error) {
	out := apiv1.NodeActionList{Schema: apiv1.SchemaNodeActionList, NodeID: id, Items: []apiv1.NodeActionRecord{}}
	if err := apiv1.ValidateID(id, apiv1.PrefixNode); err != nil {
		return out, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		if _, err := loadNodeTx(r, id); err != nil {
			return err
		}
		recs, _, err := nodeActionsOf(r, id)
		for i := len(recs) - 1; i >= 0; i-- {
			out.Items = append(out.Items, recs[i])
		}
		return err
	})
	return out, err
}

func loadNodeTx(r *store.ReadTx, id string) (apiv1.NodeIdentity, error) {
	res, err := r.Get(apiv1.ResourceNode, id)
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	return decodeNode(res)
}

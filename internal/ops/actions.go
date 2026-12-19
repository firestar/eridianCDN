package ops

import (
	"context"
	"encoding/json"
	"fmt"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// actionPayload is an ops.action job's input.
type actionPayload struct {
	RuleID     string                 `json:"rule_id"`
	AlertID    string                 `json:"alert_id,omitempty"`
	ApprovalID string                 `json:"approval_id,omitempty"`
	Action     apiv1.AutomationAction `json:"action"`
	NodeID     string                 `json:"node_id"`
	Reason     string                 `json:"reason"`
	// Agent-side actions (card 37b): the link's sending peer, a
	// throttle's cap and how long timed actions last.
	PeerNodeID      string `json:"peer_node_id,omitempty"`
	RateBytesPerSec uint64 `json:"rate_bytes_per_second,omitempty"`
	DurationSeconds int    `json:"duration_seconds,omitempty"`
}

func actionDedupe(ruleID, nodeID string, a apiv1.AutomationAction) string {
	return "ops.action:" + ruleID + ":" + nodeID + ":" + string(a)
}

// dedupe is p's job dedupe key: one live job per rule, node, action and
// (for link actions) peer.
func (p actionPayload) dedupe() string {
	k := actionDedupe(p.RuleID, p.NodeID, p.Action)
	if p.PeerNodeID != "" {
		k += ":" + p.PeerNodeID
	}
	return k
}

// params fills a throttle's cap and a timed action's duration from rule
// p.RuleID (approved later than requested: the rule's current values),
// else the defaults.
func (p *actionPayload) params(r *store.ReadTx) {
	k := p.Action.NodeKind()
	if !k.Timed() || (p.DurationSeconds != 0 && (k != apiv1.NodeThrottle || p.RateBytesPerSec != 0)) {
		return
	}
	if r != nil {
		if res, err := r.Get(apiv1.ResourceAutomationRule, p.RuleID); err == nil {
			if rule, err := decodeRule(res); err == nil && rule.Action == p.Action {
				p.DurationSeconds, p.RateBytesPerSec = rule.DurationSeconds, rule.ThrottleBytesPerSecond
			}
		}
	}
	if p.DurationSeconds == 0 {
		p.DurationSeconds = apiv1.DefaultActionDuration
	}
	if k == apiv1.NodeThrottle && p.RateBytesPerSec == 0 {
		p.RateBytesPerSec = apiv1.DefaultThrottleRate
	}
}

// nodeAction is the node action p delivers (card 37b; ID and times are
// set by the controller).
func (p actionPayload) nodeAction() apiv1.NodeAction {
	a := apiv1.NodeAction{Kind: p.Action.NodeKind(), Reason: clip(p.Reason, 256)}
	if a.Kind.PeerScoped() {
		a.PeerNodeID = p.PeerNodeID
	}
	if a.Kind.Timed() {
		a.DurationSeconds = p.DurationSeconds
	}
	if a.Kind == apiv1.NodeThrottle {
		a.RateBytesPerSecond = p.RateBytesPerSec
	}
	return a
}

// actionResult is an ops.action job's result.
type actionResult struct {
	Changed bool   `json:"changed"`
	Note    string `json:"note,omitempty"`
	// NodeActionID is the node action delivered (card 37b); its outcome
	// arrives with the node's acknowledgment.
	NodeActionID string `json:"node_action_id,omitempty"`
}

// actable reports whether action a would change node n, and why not.
func actable(a apiv1.AutomationAction, n apiv1.NodeIdentity) (bool, string) {
	if n.Membership != apiv1.MembershipApproved {
		return false, "node is " + string(n.Membership)
	}
	switch a {
	case apiv1.ActionMaintenance:
		if n.Maintenance {
			return false, "node already in maintenance"
		}
	case apiv1.ActionDrain:
		if n.Delivery != apiv1.DeliveryActive {
			return false, "node delivery is " + string(n.Delivery)
		}
	}
	return true, ""
}

func loadNode(r *store.ReadTx, id string) (apiv1.NodeIdentity, error) {
	res, err := r.Get(apiv1.ResourceNode, id)
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	var n apiv1.NodeIdentity
	if err := json.Unmarshal(res.Data, &n); err != nil {
		return n, apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
	}
	n.Revision = res.Revision
	return n, nil
}

// runAction applies one automated node action. A node that no longer
// needs it completes without change; a concurrent node write is retried;
// other errors are retried with backoff, then reported.
func (s *Service) runAction(ctx context.Context, st *store.Store, j store.Job) {
	var p actionPayload
	if err := json.Unmarshal(j.Payload, &p); err != nil || apiv1.ValidateID(p.NodeID, apiv1.PrefixNode) != nil {
		s.finalFail(ctx, st, j, p, "malformed action payload")
		return
	}
	if s.opts.Control == nil {
		s.retry(ctx, st, j, p, "node control unavailable")
		return
	}
	var n apiv1.NodeIdentity
	err := st.View(ctx, func(r *store.ReadTx) (err error) { n, err = loadNode(r, p.NodeID); return })
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		s.complete(ctx, st, j, p, actionResult{Note: "node no longer exists"})
		return
	}
	if err != nil {
		s.retry(ctx, st, j, p, err.Error())
		return
	}
	if ok, why := actable(p.Action, n); !ok {
		s.complete(ctx, st, j, p, actionResult{Note: why})
		return
	}
	reason := clip(p.Reason, 256)
	res := actionResult{Changed: true}
	switch p.Action {
	case apiv1.ActionMaintenance:
		_, err = s.opts.Control.SetMaintenance(ctx, automationActor, n.ID, n.Revision,
			apiv1.NodeMaintenance{Schema: apiv1.SchemaNodeMaintenance, Maintenance: true, Reason: reason})
	case apiv1.ActionDrain:
		_, err = s.opts.Control.SetDelivery(ctx, automationActor, n.ID, n.Revision,
			apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryDraining, Reason: reason})
	case apiv1.ActionRedial, apiv1.ActionAlternatePath, apiv1.ActionThrottle, apiv1.ActionRescan:
		// Card 37b: delivered with the node's snapshot; the node's
		// acknowledgment settles it (NodeActionFinished).
		p.params(nil)
		var rec apiv1.NodeActionRecord
		rec, err = s.opts.Control.RequestNodeAction(ctx, automationActor, n.ID, p.RuleID, p.nodeAction())
		res.NodeActionID, res.Note = rec.Action.ID, "delivered to the node; awaiting its acknowledgment"
	default:
		s.finalFail(ctx, st, j, p, fmt.Sprintf("unknown action %q", p.Action))
		return
	}
	switch code := apiv1.CodeOf(err); {
	case err == nil:
		if s.opts.Changed != nil {
			s.opts.Changed()
		}
		s.complete(ctx, st, j, p, res)
	case code == apiv1.CodeFailedPrecondition || code == apiv1.CodeInvalidArgument:
		s.finalFail(ctx, st, j, p, err.Error())
	default: // revision mismatch, unavailable, internal: try again
		s.retry(ctx, st, j, p, err.Error())
	}
}

func actionData(j store.Job, p actionPayload) map[string]any {
	d := map[string]any{"job_id": j.ID, "rule_id": p.RuleID, "action": p.Action, "approval_id": p.ApprovalID}
	if p.PeerNodeID != "" {
		d["peer_node_id"] = p.PeerNodeID
	}
	return d
}

func (s *Service) complete(ctx context.Context, st *store.Store, j store.Job, p actionPayload, res actionResult) {
	if err := st.Complete(ctx, j.ID, s.owner, mustJSON(res)); err != nil {
		s.log.Warn("complete automation job", "job_id", j.ID, "err", err)
		return
	}
	d := actionData(j, p)
	d["changed"] = res.Changed
	if res.Note != "" {
		d["note"] = res.Note
	}
	if res.NodeActionID != "" {
		d["node_action_id"] = res.NodeActionID
	}
	_ = st.Update(ctx, func(tx *store.Tx) error {
		return appendEvent(tx, "automation.action_applied", automationActor, apiv1.Subject{Kind: apiv1.ResourceNode, ID: p.NodeID}, d)
	})
	s.log.Info("automation action done", "job_id", j.ID, "action", p.Action, "node_id", p.NodeID, "changed", res.Changed)
}

func (s *Service) retry(ctx context.Context, st *store.Store, j store.Job, p actionPayload, msg string) {
	nj, err := st.Fail(ctx, j.ID, s.owner, clip(msg, 512), 0)
	if err != nil {
		s.log.Warn("fail automation job", "job_id", j.ID, "err", err)
		return
	}
	if nj.State == store.JobFailed {
		s.actionFailed(ctx, st, nj, p, msg)
	}
}

func (s *Service) finalFail(ctx context.Context, st *store.Store, j store.Job, p actionPayload, msg string) {
	nj, err := st.FailFinal(ctx, j.ID, s.owner, clip(msg, 512))
	if err != nil {
		s.log.Warn("fail automation job", "job_id", j.ID, "err", err)
		return
	}
	s.actionFailed(ctx, st, nj, p, msg)
}

// actionFailed audits and notifies a failed action for good.
func (s *Service) actionFailed(ctx context.Context, st *store.Store, j store.Job, p actionPayload, msg string) {
	s.log.Warn("automation action failed", "job_id", j.ID, "action", p.Action, "node_id", p.NodeID, "err", msg)
	err := st.Update(ctx, func(tx *store.Tx) error {
		d := actionData(j, p)
		d["error"] = clip(msg, 256)
		if err := appendEvent(tx, "automation.action_failed", automationActor, apiv1.Subject{Kind: apiv1.ResourceNode, ID: p.NodeID}, d); err != nil {
			return err
		}
		settings, err := loadSettings(&tx.ReadTx)
		if err != nil {
			return err
		}
		delivery := apiv1.DeliveryInApp
		if res, err := tx.Get(apiv1.ResourceAutomationRule, p.RuleID); err == nil {
			if r, err := decodeRule(res); err == nil && r.Delivery != apiv1.DeliveryDisabled {
				delivery = r.Delivery
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		_, err = s.notifyLocked(tx, note{kind: apiv1.NotifyActionFailed, severity: apiv1.AlertCritical, alertID: p.AlertID,
			title: fmt.Sprintf("Automation action failed: %s on %s", p.Action, p.NodeID),
			body:  msg, subject: &apiv1.Subject{Kind: apiv1.ResourceJob, ID: j.ID}, delivery: delivery}, settings, tx.Now())
		return err
	})
	if err != nil {
		s.log.Warn("record failed automation action", "job_id", j.ID, "err", err)
	}
}

// NodeActionFinished takes a node's outcome for an agent-side action
// (card 37b, control.Options.NodeActionDone): a failed action an
// automation rule requested is notified like a failed job.
func (s *Service) NodeActionFinished(ctx context.Context, rec apiv1.NodeActionRecord) {
	if rec.State != apiv1.ActionFailed || rec.RuleID == "" {
		return
	}
	st, err := s.store()
	if err != nil {
		return
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		settings, err := loadSettings(&tx.ReadTx)
		if err != nil {
			return err
		}
		delivery := apiv1.DeliveryInApp
		if res, err := tx.Get(apiv1.ResourceAutomationRule, rec.RuleID); err == nil {
			if r, err := decodeRule(res); err == nil && r.Delivery != apiv1.DeliveryDisabled {
				delivery = r.Delivery
			}
		}
		target := rec.NodeID
		if rec.Action.PeerNodeID != "" {
			target = rec.Action.PeerNodeID + " → " + rec.NodeID
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		_, err = s.notifyLocked(tx, note{kind: apiv1.NotifyActionFailed, severity: apiv1.AlertWarning,
			title: fmt.Sprintf("Automation action failed on the node: %s on %s", rec.Action.Kind, target),
			body:  rec.Message, subject: &apiv1.Subject{Kind: apiv1.ResourceNodeAction, ID: rec.Action.ID}, delivery: delivery}, settings, tx.Now())
		return err
	})
	if err != nil {
		s.log.Warn("record failed node action", "node_action_id", rec.Action.ID, "err", err)
	}
}

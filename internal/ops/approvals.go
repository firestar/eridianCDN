package ops

import (
	"context"
	"database/sql"
	"errors"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

const approvalColumns = `id, rule_id, alert_id, action, node_id, reason, state, requested_at, expires_at, decided_at, decided_by, note, job_id, peer_node_id`

func scanApproval(sc interface{ Scan(...any) error }) (apiv1.AutomationApproval, error) {
	var (
		a                 apiv1.AutomationApproval
		action            string
		req, exp, decided int64
	)
	err := sc.Scan(&a.ID, &a.RuleID, &a.AlertID, &action, &a.NodeID, &a.Reason, &a.State, &req, &exp, &decided, &a.DecidedBy, &a.Note, &a.JobID, &a.PeerNodeID)
	a.Schema, a.Action, a.RequestedAt, a.ExpiresAt = apiv1.SchemaAutomationApproval, apiv1.AutomationAction(action), store.FromNanos(req), store.FromNanos(exp)
	if decided != 0 {
		t := store.FromNanos(decided)
		a.DecidedAt = &t
	}
	return a, err
}

func queryApprovals(r *store.ReadTx, where string, args ...any) ([]apiv1.AutomationApproval, error) {
	rows, err := r.Query("SELECT "+approvalColumns+" FROM ops_approvals "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []apiv1.AutomationApproval
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, store.DBError(r.Context(), err, "read approvals")
		}
		out = append(out, a)
	}
	return out, store.DBError(r.Context(), rows.Err(), "read approvals")
}

func approvalSubject(id string) apiv1.Subject {
	return apiv1.Subject{Kind: apiv1.ResourceApproval, ID: id}
}

// requestApproval adds a pending approval unless one is pending for the
// same rule, node, action and peer. created is false for the existing one.
func requestApproval(tx *store.Tx, a apiv1.AutomationApproval, ttl time.Duration, now time.Time) (apiv1.AutomationApproval, bool, error) {
	cur, err := queryApprovals(&tx.ReadTx, "WHERE rule_id = ? AND node_id = ? AND action = ? AND peer_node_id = ? AND state = 'pending'", a.RuleID, a.NodeID, string(a.Action), a.PeerNodeID)
	if err != nil || len(cur) > 0 {
		if len(cur) > 0 {
			return cur[0], false, err
		}
		return a, false, err
	}
	a.Schema, a.ID, a.State, a.RequestedAt, a.ExpiresAt = apiv1.SchemaAutomationApproval, apiv1.NewID(apiv1.PrefixApproval), apiv1.ApprovalPending, now, now.Add(ttl)
	a.Reason = clip(a.Reason, 256)
	if _, err := tx.Exec(`INSERT INTO ops_approvals (id, rule_id, alert_id, action, node_id, peer_node_id, reason, state, requested_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`, a.ID, a.RuleID, a.AlertID, string(a.Action), a.NodeID, a.PeerNodeID, a.Reason,
		store.Nanos(now), store.Nanos(a.ExpiresAt)); err != nil {
		return a, false, err
	}
	return a, true, appendEvent(tx, "automation.approval_requested", automationActor, approvalSubject(a.ID),
		map[string]any{"rule_id": a.RuleID, "node_id": a.NodeID, "peer_node_id": a.PeerNodeID, "action": a.Action, "alert_id": a.AlertID})
}

// expireApprovals expires pending approvals past their deadline.
func expireApprovals(tx *store.Tx, now time.Time) error {
	due, err := queryApprovals(&tx.ReadTx, "WHERE state = 'pending' AND expires_at <= ?", store.Nanos(now))
	if err != nil {
		return err
	}
	for _, a := range due {
		if _, err := tx.Exec("UPDATE ops_approvals SET state = 'expired', decided_at = ? WHERE id = ?", store.Nanos(now), a.ID); err != nil {
			return err
		}
		if err := appendEvent(tx, "automation.approval_expired", automationActor, approvalSubject(a.ID),
			map[string]any{"rule_id": a.RuleID, "node_id": a.NodeID, "action": a.Action}); err != nil {
			return err
		}
	}
	return nil
}

// closeRuleApprovals rejects rule id's pending approvals (rule deleted).
func closeRuleApprovals(tx *store.Tx, ruleID string, now time.Time, actor apiv1.Actor) error {
	pending, err := queryApprovals(&tx.ReadTx, "WHERE rule_id = ? AND state = 'pending'", ruleID)
	if err != nil {
		return err
	}
	for _, a := range pending {
		if _, err := tx.Exec("UPDATE ops_approvals SET state = 'rejected', decided_at = ?, decided_by = ?, note = 'rule deleted' WHERE id = ?",
			store.Nanos(now), actor.ID, a.ID); err != nil {
			return err
		}
		if err := appendEvent(tx, "automation.approval_rejected", actor, approvalSubject(a.ID), map[string]any{"reason": "rule deleted"}); err != nil {
			return err
		}
	}
	return nil
}

// Approvals lists approvals newest first, optionally in one state.
func (s *Service) Approvals(ctx context.Context, state, before string, limit int) (apiv1.Page[apiv1.AutomationApproval], error) {
	switch state {
	case "", apiv1.ApprovalPending, apiv1.ApprovalApproved, apiv1.ApprovalRejected, apiv1.ApprovalExpired:
	default:
		return apiv1.Page[apiv1.AutomationApproval]{}, apiv1.NewError(apiv1.CodeInvalidArgument, "state must be pending, approved, rejected or expired").WithField("state")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.Page[apiv1.AutomationApproval]{}, err
	}
	limit = pageLimit(limit)
	where, args := "WHERE (? = '' OR state = ?)", []any{state, state}
	if before != "" {
		at, id, err := decodeCursor(before, apiv1.PrefixApproval)
		if err != nil {
			return apiv1.Page[apiv1.AutomationApproval]{}, err
		}
		where += " AND (requested_at < ? OR (requested_at = ? AND id < ?))"
		args = append(args, at, at, id)
	}
	page := apiv1.Page[apiv1.AutomationApproval]{Items: []apiv1.AutomationApproval{}}
	err = st.View(ctx, func(r *store.ReadTx) error {
		items, err := queryApprovals(r, where+" ORDER BY requested_at DESC, id DESC LIMIT ?", append(args, limit)...)
		if len(items) > 0 {
			page.Items = items
		}
		if len(items) == limit {
			page.NextCursor = encodeCursor(store.Nanos(items[len(items)-1].RequestedAt), items[len(items)-1].ID)
		}
		return err
	})
	return page, err
}

func getApproval(r *store.ReadTx, id string) (apiv1.AutomationApproval, error) {
	a, err := scanApproval(r.QueryRow("SELECT "+approvalColumns+" FROM ops_approvals WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, apiv1.Errorf(apiv1.CodeNotFound, "approval %s not found", id).WithDetail("resource_id", id)
	}
	return a, store.DBError(r.Context(), err, "read approval")
}

// Decide approves (queuing the action job) or rejects a pending approval.
func (s *Service) Decide(ctx context.Context, actor apiv1.Actor, id string, approve bool, d apiv1.ApprovalDecision) (apiv1.AutomationApproval, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixApproval); err != nil {
		return apiv1.AutomationApproval{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.AutomationApproval{}, err
	}
	var out apiv1.AutomationApproval
	err = st.Update(ctx, func(tx *store.Tx) error {
		a, err := getApproval(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		now := tx.Now()
		if a.State == apiv1.ApprovalPending && !now.Before(a.ExpiresAt) {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "approval %s expired", id).WithDetail("state", apiv1.ApprovalExpired)
		}
		if a.State != apiv1.ApprovalPending {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "approval %s is %s", id, a.State).WithDetail("state", a.State)
		}
		state, typ, jobID := apiv1.ApprovalRejected, "automation.approval_rejected", ""
		if approve {
			// Timed actions take their parameters from the current rule. Check
			// the previewed revision in the same transaction as the enqueue.
			if d.RuleRevision != 0 {
				rule, err := tx.Get(apiv1.ResourceAutomationRule, a.RuleID)
				if err != nil {
					return err
				}
				if err := apiv1.CheckRevision(apiv1.ResourceAutomationRule, a.RuleID, d.RuleRevision, rule.Revision); err != nil {
					return err
				}
			}
			state, typ = apiv1.ApprovalApproved, "automation.approval_approved"
			p := actionPayload{RuleID: a.RuleID, AlertID: a.AlertID, ApprovalID: a.ID, Action: a.Action,
				NodeID: a.NodeID, PeerNodeID: a.PeerNodeID, Reason: a.Reason}
			p.params(&tx.ReadTx)
			j, err := tx.Enqueue(store.JobSpec{Type: JobAction, Actor: actor, MaxAttempts: 5,
				DedupeKey: p.dedupe(), Payload: mustJSON(p)})
			if err != nil {
				return err
			}
			jobID = j.ID
		}
		if _, err := tx.Exec("UPDATE ops_approvals SET state = ?, decided_at = ?, decided_by = ?, note = ?, job_id = ? WHERE id = ?",
			state, store.Nanos(now), actor.ID, d.Note, jobID, id); err != nil {
			return err
		}
		data := map[string]any{"rule_id": a.RuleID, "node_id": a.NodeID, "action": a.Action}
		if d.Note != "" {
			data["note"] = d.Note
		}
		if jobID != "" {
			data["job_id"] = jobID
		}
		if err := appendEvent(tx, typ, actor, approvalSubject(id), data); err != nil {
			return err
		}
		out, err = getApproval(&tx.ReadTx, id)
		return err
	})
	if err == nil && approve {
		s.poke()
	}
	return out, err
}

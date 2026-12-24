package ops

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

const alertColumns = `id, key, source, rule_id, condition, severity, state, subject_kind, subject_id, from_node, to_node,
	message, dry_run, opened_at, last_seen_at, resolved_at, occurrences, actions, acked_at, acked_by`

func scanAlert(sc interface{ Scan(...any) error }) (apiv1.Alert, error) {
	var (
		a                          apiv1.Alert
		cond, kind                 string
		dry                        bool
		opened, seen, resolved, ak int64
	)
	err := sc.Scan(&a.ID, &a.Key, &a.Source, &a.RuleID, &cond, &a.Severity, &a.State, &kind, &a.Subject.ID, &a.FromNodeID,
		&a.ToNodeID, &a.Message, &dry, &opened, &seen, &resolved, &a.Occurrences, &a.Actions, &ak, &a.AcknowledgedBy)
	a.Schema, a.Condition, a.Subject.Kind, a.DryRun = apiv1.SchemaAlert, apiv1.AutomationCondition(cond), apiv1.ResourceKind(kind), dry
	a.OpenedAt, a.LastSeenAt = store.FromNanos(opened), store.FromNanos(seen)
	if resolved != 0 {
		t := store.FromNanos(resolved)
		a.ResolvedAt = &t
	}
	if ak != 0 {
		t := store.FromNanos(ak)
		a.AcknowledgedAt = &t
	}
	return a, err
}

func queryAlerts(r *store.ReadTx, where string, args ...any) ([]apiv1.Alert, error) {
	rows, err := r.Query("SELECT "+alertColumns+" FROM ops_alerts "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []apiv1.Alert
	for rows.Next() {
		a, err := scanAlert(rows)
		if err != nil {
			return nil, store.DBError(r.Context(), err, "read alerts")
		}
		out = append(out, a)
	}
	return out, store.DBError(r.Context(), rows.Err(), "read alerts")
}

func alertSubject(id string) apiv1.Subject { return apiv1.Subject{Kind: apiv1.ResourceAlert, ID: id} }

// openAlert opens a (or touches the open) alert with a.Key. created
// reports a new alert.
func openAlert(tx *store.Tx, a apiv1.Alert, now time.Time) (out apiv1.Alert, created bool, err error) {
	cur, err := queryAlerts(&tx.ReadTx, "WHERE key = ? AND state = 'open'", a.Key)
	if err != nil {
		return a, false, err
	}
	if len(cur) > 0 {
		out = cur[0]
		_, err = tx.Exec("UPDATE ops_alerts SET last_seen_at = ?, occurrences = occurrences + 1, message = ? WHERE id = ?",
			store.Nanos(now), clip(a.Message, 512), out.ID)
		out.Occurrences++
		out.LastSeenAt = now
		return out, false, err
	}
	a.ID, a.State, a.OpenedAt, a.LastSeenAt, a.Occurrences = apiv1.NewID(apiv1.PrefixAlert), apiv1.AlertOpen, now, now, 1
	a.Message = clip(a.Message, 512)
	if _, err := tx.Exec(`INSERT INTO ops_alerts (id, key, source, rule_id, condition, severity, state, subject_kind, subject_id,
		from_node, to_node, message, dry_run, opened_at, last_seen_at) VALUES (?, ?, ?, ?, ?, ?, 'open', ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Key, a.Source, a.RuleID, string(a.Condition), a.Severity, string(a.Subject.Kind), a.Subject.ID, a.FromNodeID,
		a.ToNodeID, a.Message, a.DryRun, store.Nanos(now), store.Nanos(now)); err != nil {
		return a, false, err
	}
	data := map[string]any{"key": a.Key, "source": a.Source, "condition": a.Condition, "severity": a.Severity,
		"subject_kind": a.Subject.Kind, "subject_id": a.Subject.ID, "message": a.Message}
	if a.RuleID != "" {
		data["rule_id"] = a.RuleID
	}
	if a.DryRun {
		data["dry_run"] = true
	}
	return a, true, appendEvent(tx, "alert.opened", automationActor, alertSubject(a.ID), data)
}

// resolveAlert resolves open alert id.
func resolveAlert(tx *store.Tx, id string, now time.Time, reason string) error {
	n, err := tx.Exec("UPDATE ops_alerts SET state = 'resolved', resolved_at = ? WHERE id = ? AND state = 'open'", store.Nanos(now), id)
	if err != nil || n == 0 {
		return err
	}
	return appendEvent(tx, "alert.resolved", automationActor, alertSubject(id), map[string]any{"reason": reason})
}

// resolveRuleAlerts resolves every open alert of rule id.
func resolveRuleAlerts(tx *store.Tx, ruleID string, now time.Time, reason string) error {
	open, err := queryAlerts(&tx.ReadTx, "WHERE rule_id = ? AND state = 'open'", ruleID)
	if err != nil {
		return err
	}
	for _, a := range open {
		if err := resolveAlert(tx, a.ID, now, reason); err != nil {
			return err
		}
	}
	return nil
}

// AlertQuery filters the alert list.
type AlertQuery struct {
	State  string // open, resolved or "" for both
	NodeID string // subject or either link end
	RuleID string
	Source string
	Before string // cursor
	Limit  int
}

// Alerts pages alerts newest first; counts cover every alert matching
// the filter other than State.
func (s *Service) Alerts(ctx context.Context, q AlertQuery) (apiv1.AlertPage, error) {
	if q.State != "" && q.State != apiv1.AlertOpen && q.State != apiv1.AlertResolved {
		return apiv1.AlertPage{}, apiv1.NewError(apiv1.CodeInvalidArgument, "state must be open or resolved").WithField("state")
	}
	if q.NodeID != "" {
		if err := apiv1.ValidateID(q.NodeID, apiv1.PrefixNode); err != nil {
			return apiv1.AlertPage{}, err.(*apiv1.Error).WithField("node")
		}
	}
	if q.RuleID != "" {
		if err := apiv1.ValidateID(q.RuleID, apiv1.PrefixAutomationRule); err != nil {
			return apiv1.AlertPage{}, err.(*apiv1.Error).WithField("rule")
		}
	}
	if q.Source != "" && q.Source != apiv1.AlertSourceHeartbeat && q.Source != apiv1.AlertSourceRule && q.Source != apiv1.AlertSourceZoneDNS &&
		q.Source != apiv1.AlertSourceGeoIP && q.Source != apiv1.AlertSourceAccessLog {
		return apiv1.AlertPage{}, apiv1.NewError(apiv1.CodeInvalidArgument, "source must be heartbeat, rule, zone_dns, geoip or access_log").WithField("source")
	}
	limit := pageLimit(q.Limit)
	st, err := s.store()
	if err != nil {
		return apiv1.AlertPage{}, err
	}
	where, args := "WHERE 1 = 1", []any{}
	if q.NodeID != "" {
		where += " AND (subject_id = ? OR from_node = ? OR to_node = ?)"
		args = append(args, q.NodeID, q.NodeID, q.NodeID)
	}
	if q.RuleID != "" {
		where += " AND rule_id = ?"
		args = append(args, q.RuleID)
	}
	if q.Source != "" {
		where += " AND source = ?"
		args = append(args, q.Source)
	}
	page := apiv1.AlertPage{Schema: apiv1.SchemaAlertPage, Items: []apiv1.Alert{}}
	err = st.View(ctx, func(r *store.ReadTx) error {
		rows, err := r.Query("SELECT state, count(*) FROM ops_alerts "+where+" GROUP BY state", args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var state string
			var n int
			if err := rows.Scan(&state, &n); err != nil {
				rows.Close()
				return store.DBError(ctx, err, "count alerts")
			}
			if state == apiv1.AlertOpen {
				page.Counts.Open = n
			} else {
				page.Counts.Resolved = n
			}
		}
		rows.Close()
		w, a := where, append([]any{}, args...)
		if q.State != "" {
			w += " AND state = ?"
			a = append(a, q.State)
		}
		if q.Before != "" {
			at, id, err := decodeCursor(q.Before, apiv1.PrefixAlert)
			if err != nil {
				return err
			}
			w += " AND (opened_at < ? OR (opened_at = ? AND id < ?))"
			a = append(a, at, at, id)
		}
		items, err := queryAlerts(r, w+" ORDER BY opened_at DESC, id DESC LIMIT ?", append(a, limit)...)
		if err != nil {
			return err
		}
		if len(items) > 0 {
			page.Items = items
		}
		if len(items) == limit {
			last := items[len(items)-1]
			page.NextCursor = encodeCursor(store.Nanos(last.OpenedAt), last.ID)
		}
		return nil
	})
	return page, err
}

// Alert returns one alert.
func (s *Service) Alert(ctx context.Context, id string) (apiv1.Alert, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixAlert); err != nil {
		return apiv1.Alert{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.Alert{}, err
	}
	var out apiv1.Alert
	err = st.View(ctx, func(r *store.ReadTx) error {
		out, err = scanAlert(r.QueryRow("SELECT "+alertColumns+" FROM ops_alerts WHERE id = ?", id))
		if errors.Is(err, sql.ErrNoRows) {
			return apiv1.Errorf(apiv1.CodeNotFound, "alert %s not found", id).WithDetail("resource_id", id)
		}
		return store.DBError(ctx, err, "read alert")
	})
	return out, err
}

// Acknowledge marks an open alert as seen by actor (it stays open until
// the condition clears).
func (s *Service) Acknowledge(ctx context.Context, actor apiv1.Actor, id string) (apiv1.Alert, error) {
	a, err := s.Alert(ctx, id)
	if err != nil {
		return a, err
	}
	st, _ := s.store()
	err = st.Update(ctx, func(tx *store.Tx) error {
		n, err := tx.Exec("UPDATE ops_alerts SET acked_at = ?, acked_by = ? WHERE id = ? AND state = 'open' AND acked_at = 0",
			store.Nanos(tx.Now()), actor.ID, id)
		if err != nil {
			return err
		}
		if n == 0 {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "alert %s is %s or already acknowledged", id, a.State)
		}
		return appendEvent(tx, "alert.acknowledged", actor, alertSubject(id), nil)
	})
	if err != nil {
		return apiv1.Alert{}, err
	}
	return s.Alert(ctx, id)
}

func pageLimit(n int) int {
	switch {
	case n <= 0:
		return 100
	case n > 1000:
		return 1000
	}
	return n
}

func encodeCursor(at int64, id string) string { return strconv.FormatInt(at, 10) + "." + id }

func decodeCursor(c, prefix string) (int64, string, error) {
	at, id, ok := strings.Cut(c, ".")
	n, err := strconv.ParseInt(at, 10, 64)
	if !ok || err != nil || apiv1.ValidateID(id, prefix) != nil {
		return 0, "", apiv1.NewError(apiv1.CodeInvalidArgument, "malformed cursor").WithField("before")
	}
	return n, id, nil
}

package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// note is a notification to create.
type note struct {
	kind, severity, title, body, alertID string
	subject                              *apiv1.Subject
	delivery                             apiv1.Delivery
}

func severityRank(s string) int {
	if s == apiv1.AlertCritical {
		return 2
	}
	return 1
}

// recipient is a user who opted into email.
type recipient struct{ id, email string }

// emailRecipients lists active infrastructure users allowed to read
// cluster state who opted into email at or below severity.
func emailRecipients(r *store.ReadTx, severity string) ([]recipient, error) {
	prefs := map[string]string{}
	rows, err := r.Query("SELECT user_id, min_severity FROM ops_inbox WHERE email = 1")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, min string
		if err := rows.Scan(&id, &min); err != nil {
			rows.Close()
			return nil, store.DBError(r.Context(), err, "read alert preferences")
		}
		prefs[id] = min
	}
	rows.Close()
	var out []recipient
	for id, min := range prefs {
		if severityRank(severity) < severityRank(min) {
			continue
		}
		res, err := r.Get(apiv1.ResourceUser, id)
		if err != nil {
			continue // deleted user
		}
		var u apiv1.User
		if json.Unmarshal(res.Data, &u) != nil || !auth.Allowed(u, auth.PermClusterRead) || u.Email == "" {
			continue
		}
		out = append(out, recipient{id, u.Email})
	}
	return out, nil
}

// notify stores n in the inbox and queues its emails, in tx. Disabled
// delivery stores nothing. The caller holds s.mu (email rate window).
func (s *Service) notifyLocked(tx *store.Tx, n note, settings apiv1.OpsSettings, now time.Time) (string, error) {
	if n.delivery == apiv1.DeliveryDisabled || n.delivery == "" {
		return "", nil
	}
	id := apiv1.NewID(apiv1.PrefixNotification)
	var sk, sid string
	if n.subject != nil {
		sk, sid = string(n.subject.Kind), n.subject.ID
	}
	email := apiv1.EmailNone
	var rcpts []recipient
	if n.delivery == apiv1.DeliveryEmail && s.mail() != nil {
		var err error
		if rcpts, err = emailRecipients(&tx.ReadTx, n.severity); err != nil {
			return "", err
		}
		s.emails = pruneWindow(s.emails, now)
		if len(rcpts) > 0 && len(s.emails)+len(rcpts) > settings.MaxEmailsPerHour {
			email, rcpts = apiv1.EmailSuppressed, nil
		} else if len(rcpts) > 0 {
			email = apiv1.EmailQueued
		}
	}
	if _, err := tx.Exec(`INSERT INTO ops_notifications (id, kind, severity, title, body, alert_id, subject_kind, subject_id, email, email_pending, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, n.kind, n.severity, clip(n.title, 200), clipBody(n.body, 2000), n.alertID, sk, sid,
		email, len(rcpts), store.Nanos(now)); err != nil {
		return "", err
	}
	for _, rc := range rcpts {
		if _, err := tx.Enqueue(store.JobSpec{Type: JobEmail, MaxAttempts: 5, Actor: automationActor,
			DedupeKey: "ops.email:" + id + ":" + rc.id, Payload: mustJSON(emailPayload{NotificationID: id, UserID: rc.id})}); err != nil {
			return "", err
		}
		s.emails = append(s.emails, now)
	}
	data := map[string]any{"kind": n.kind, "severity": n.severity, "email": email, "recipients": len(rcpts)}
	if n.alertID != "" {
		data["alert_id"] = n.alertID
	}
	if email == apiv1.EmailSuppressed {
		data["reason"] = "hourly email limit reached"
	}
	return id, appendEvent(tx, "notification.created", automationActor, apiv1.Subject{Kind: apiv1.ResourceNotification, ID: id}, data)
}

// settleEmail records one finished email job of notification id.
func settleEmail(tx *store.Tx, id string, failed bool) error {
	f := 0
	if failed {
		f = 1
	}
	_, err := tx.Exec(`UPDATE ops_notifications SET email_pending = max(email_pending - 1, 0), email_failed = email_failed + ?,
		email = CASE WHEN email_pending <= 1 THEN (CASE WHEN email_failed + ? > 0 THEN 'failed' ELSE 'sent' END) ELSE email END
		WHERE id = ?`, f, f, id)
	return err
}

const notificationColumns = `n.seq, n.id, n.kind, n.severity, n.title, n.body, n.alert_id, n.subject_kind, n.subject_id, n.email, n.created_at`

// readExpr is true when user (?, ?) has read notification n.
const readExpr = `(n.seq <= coalesce((SELECT read_through FROM ops_inbox WHERE user_id = ?), 0)
	OR EXISTS (SELECT 1 FROM ops_notification_reads r WHERE r.user_id = ? AND r.seq = n.seq))`

func scanNotification(sc interface{ Scan(...any) error }) (apiv1.Notification, int64, error) {
	var (
		n       apiv1.Notification
		seq, at int64
		sk, sid string
		read    bool
	)
	err := sc.Scan(&seq, &n.ID, &n.Kind, &n.Severity, &n.Title, &n.Body, &n.AlertID, &sk, &sid, &n.Email, &at, &read)
	n.Schema, n.CreatedAt, n.Read = apiv1.SchemaNotification, store.FromNanos(at), read
	if sk != "" {
		n.Subject = &apiv1.Subject{Kind: apiv1.ResourceKind(sk), ID: sid}
	}
	return n, seq, err
}

// Inbox pages userID's notifications newest first. before is the cursor
// (a sequence number); unreadOnly keeps unread ones.
func (s *Service) Inbox(ctx context.Context, userID, before string, limit int, unreadOnly bool) (apiv1.NotificationInbox, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.NotificationInbox{}, err
	}
	var beforeSeq int64
	if before != "" {
		if beforeSeq, err = parseSeq(before); err != nil {
			return apiv1.NotificationInbox{}, err
		}
	}
	limit = pageLimit(limit)
	out := apiv1.NotificationInbox{Schema: apiv1.SchemaNotificationInbox, Items: []apiv1.Notification{}}
	err = st.View(ctx, func(r *store.ReadTx) error {
		if err := r.QueryRow("SELECT count(*) FROM ops_notifications n WHERE NOT "+readExpr, userID, userID).Scan(&out.Unread); err != nil {
			return store.DBError(ctx, err, "count notifications")
		}
		q := "SELECT " + notificationColumns + ", " + readExpr + " FROM ops_notifications n WHERE (? = 0 OR n.seq < ?)"
		if unreadOnly {
			q += " AND NOT " + readExpr
		}
		args := []any{userID, userID, beforeSeq, beforeSeq}
		if unreadOnly {
			args = append(args, userID, userID)
		}
		rows, err := r.Query(q+" ORDER BY n.seq DESC LIMIT ?", append(args, limit)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var last int64
		for rows.Next() {
			n, seq, err := scanNotification(rows)
			if err != nil {
				return store.DBError(ctx, err, "read notifications")
			}
			out.Items, last = append(out.Items, n), seq
		}
		if len(out.Items) == limit {
			out.NextCursor = formatSeq(last)
		}
		return store.DBError(ctx, rows.Err(), "read notifications")
	})
	return out, err
}

// MarkRead marks notifications read for userID.
func (s *Service) MarkRead(ctx context.Context, userID string, req apiv1.NotificationRead) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		now := store.Nanos(tx.Now())
		if req.All {
			var max int64
			if err := tx.QueryRow("SELECT coalesce(max(seq), 0) FROM ops_notifications").Scan(&max); err != nil {
				return store.DBError(tx.Context(), err, "mark read")
			}
			if _, err := tx.Exec(`INSERT INTO ops_inbox (user_id, read_through, updated_at) VALUES (?, ?, ?)
				ON CONFLICT (user_id) DO UPDATE SET read_through = max(read_through, excluded.read_through), updated_at = excluded.updated_at`,
				userID, max, now); err != nil {
				return err
			}
			_, err := tx.Exec("DELETE FROM ops_notification_reads WHERE user_id = ? AND seq <= ?", userID, max)
			return err
		}
		for _, id := range req.IDs {
			var seq int64
			err := tx.QueryRow("SELECT seq FROM ops_notifications WHERE id = ?", id).Scan(&seq)
			if errors.Is(err, sql.ErrNoRows) {
				return apiv1.Errorf(apiv1.CodeNotFound, "notification %s not found", id).WithDetail("resource_id", id)
			}
			if err != nil {
				return store.DBError(tx.Context(), err, "mark read")
			}
			if _, err := tx.Exec("INSERT INTO ops_notification_reads (user_id, seq, read_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING",
				userID, seq, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// Preferences returns userID's alert preferences (defaults when unset).
func (s *Service) Preferences(ctx context.Context, userID string) (apiv1.AlertPreferences, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.AlertPreferences{}, err
	}
	p := apiv1.AlertPreferences{Schema: apiv1.SchemaAlertPreferences, MinSeverity: apiv1.AlertWarning}
	err = st.View(ctx, func(r *store.ReadTx) error {
		var at int64
		err := r.QueryRow("SELECT email, min_severity, updated_at FROM ops_inbox WHERE user_id = ?", userID).Scan(&p.Email, &p.MinSeverity, &at)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if at != 0 {
			t := store.FromNanos(at)
			p.UpdatedAt = &t
		}
		return store.DBError(ctx, err, "read alert preferences")
	})
	return p, err
}

// SetPreferences stores userID's alert preferences.
func (s *Service) SetPreferences(ctx context.Context, userID string, p apiv1.AlertPreferences) (apiv1.AlertPreferences, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.AlertPreferences{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if _, err := tx.Exec(`INSERT INTO ops_inbox (user_id, email, min_severity, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (user_id) DO UPDATE SET email = excluded.email, min_severity = excluded.min_severity, updated_at = excluded.updated_at`,
			userID, p.Email, p.MinSeverity, store.Nanos(tx.Now())); err != nil {
			return err
		}
		return appendEvent(tx, "user.alert_preferences_changed", apiv1.Actor{Kind: apiv1.ActorUser, ID: userID},
			apiv1.Subject{Kind: apiv1.ResourceUser, ID: userID}, map[string]any{"email": p.Email, "min_severity": p.MinSeverity})
	})
	if err != nil {
		return apiv1.AlertPreferences{}, err
	}
	return s.Preferences(ctx, userID)
}

// TestEmail queues a test message to userID's own address.
func (s *Service) TestEmail(ctx context.Context, actor apiv1.Actor) (apiv1.Job, error) {
	if s.mail() == nil {
		return apiv1.Job{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "email is not configured: set the SMTP host and from address in Settings > Email")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.Job{}, err
	}
	var j store.Job
	err = st.Update(ctx, func(tx *store.Tx) error {
		var err error
		j, err = tx.Enqueue(store.JobSpec{Type: JobEmail, MaxAttempts: 3, Actor: actor, DedupeKey: "ops.email:test:" + actor.ID,
			Payload: mustJSON(emailPayload{UserID: actor.ID, Test: true})})
		return err
	})
	if err != nil {
		return apiv1.Job{}, err
	}
	s.poke()
	return jobView(j, false), nil
}

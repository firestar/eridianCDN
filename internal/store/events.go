package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// RedactedValue replaces secret values in event data.
const RedactedValue = "[REDACTED]"

// secretKeyParts match (after lowercasing and dropping '_', '-', '.') object
// keys whose values are treated as secrets.
var secretKeyParts = []string{
	"password", "passwd", "passphrase", "secret", "token", "apikey",
	"privatekey", "credential", "authorization", "cookie", "accesskey",
	"bearer", "otp", "pin",
	// Console cloud credentials (v25): service_account_key carries a GCP
	// key file; the others are covered by secret/token/accesskey.
	"serviceaccountkey",
}

// secretValuePrefixes catch secrets that arrive under innocent keys.
var secretValuePrefixes = []string{"-----BEGIN ", "Bearer ", "Basic "}

// secretValueParts are secret markers anywhere in a value: private keys,
// node invitation tokens (erdn1.<secret>.<ca>, internal/enroll), which
// also travel inside join commands and URLs, and API credential secrets
// (erdk1_..., internal/auth, card MCP1).
var secretValueParts = []string{"PRIVATE KEY-----", "erdn1.", apiv1.APICredentialTokenPrefix}

func secretKey(k string) bool {
	n := strings.NewReplacer("_", "", "-", "", ".", "").Replace(strings.ToLower(k))
	for _, p := range secretKeyParts {
		switch {
		case p == "otp" || p == "pin":
			if n == p { // too short to match as a substring
				return true
			}
		case strings.Contains(n, p):
			return true
		}
	}
	return false
}

func secretValue(s string) bool {
	for _, p := range secretValuePrefixes {
		if strings.HasPrefix(strings.TrimSpace(s), p) {
			return true
		}
	}
	for _, p := range secretValueParts {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// Redact returns data with every secret value replaced by RedactedValue, and
// whether anything was replaced. data must be a JSON object (or empty).
func Redact(data json.RawMessage) (json.RawMessage, bool, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, false, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil || dec.More() {
		return nil, false, apiv1.NewError(apiv1.CodeInvalidArgument, "event data must be a JSON object").WithField("data")
	}
	changed := redactValue(obj)
	if !changed {
		var buf bytes.Buffer
		if err := json.Compact(&buf, data); err != nil {
			return nil, false, apiv1.NewError(apiv1.CodeInvalidArgument, "event data must be a JSON object").WithField("data")
		}
		return buf.Bytes(), false, nil
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false, apiv1.Wrap(apiv1.CodeInternal, err, "encode redacted event data")
	}
	return out, true, nil
}

// redactValue rewrites v in place and reports whether it changed.
func redactValue(v any) bool {
	changed := false
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if val == nil {
				continue
			}
			if secretKey(k) {
				if s, ok := val.(string); !ok || s != RedactedValue {
					t[k] = RedactedValue
					changed = true
				}
				continue
			}
			if s, ok := val.(string); ok && secretValue(s) {
				t[k] = RedactedValue
				changed = true
				continue
			}
			changed = redactValue(val) || changed
		}
	case []any:
		for i, val := range t {
			if s, ok := val.(string); ok && secretValue(s) {
				t[i] = RedactedValue
				changed = true
				continue
			}
			changed = redactValue(val) || changed
		}
	}
	return changed
}

// controllerEvent builds an event emitted by the controller itself.
func controllerEvent(typ string, actor apiv1.Actor, subject apiv1.Subject, rev uint64, data any) (apiv1.Event, error) {
	ev := apiv1.Event{
		Type:     typ,
		Source:   apiv1.Source{Role: apiv1.RoleController},
		Actor:    actor,
		Subject:  subject,
		Revision: rev,
	}
	switch d := data.(type) {
	case nil:
	case json.RawMessage:
		ev.Data = d
	default:
		b, err := json.Marshal(d)
		if err != nil {
			return ev, apiv1.Wrap(apiv1.CodeInternal, err, "encode event data")
		}
		ev.Data = b
	}
	return ev, nil
}

// Append redacts, validates and stores ev and returns it with Seq set.
// Missing Schema, ID and Time are filled in. An event whose ID is already
// stored is not stored again; the stored copy is returned (deduplication).
func (tx *Tx) Append(ev apiv1.Event) (apiv1.Event, error) {
	if ev.Schema == "" {
		ev.Schema = apiv1.SchemaEvent
	}
	if ev.ID == "" {
		ev.ID = apiv1.NewID(apiv1.PrefixEvent)
	}
	if ev.Time.IsZero() {
		ev.Time = tx.now
	}
	ev.Time = ev.Time.UTC()
	data, redacted, err := Redact(ev.Data)
	if err != nil {
		return ev, err
	}
	ev.Data = data
	ev.Redacted = ev.Redacted || redacted
	ev.Seq = 0
	if err := ev.Validate(); err != nil {
		return ev, err
	}
	var dataCol any
	if len(ev.Data) > 0 {
		dataCol = string(ev.Data)
	}
	err = tx.q.QueryRowContext(tx.ctx, `INSERT INTO events
		(id, time, type, source_role, source_node, actor_kind, actor_id, subject_kind, subject_id, revision, data, redacted)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO NOTHING RETURNING seq`,
		ev.ID, nanos(ev.Time), ev.Type, string(ev.Source.Role), ev.Source.NodeID,
		string(ev.Actor.Kind), ev.Actor.ID, string(ev.Subject.Kind), ev.Subject.ID,
		int64(ev.Revision), dataCol, ev.Redacted,
	).Scan(&ev.Seq)
	if err == sql.ErrNoRows {
		evs, err := tx.queryEvents(`WHERE id = ?`, ev.ID)
		if err != nil {
			return ev, err
		}
		if len(evs) == 1 {
			return evs[0], nil
		}
		return ev, apiv1.NewError(apiv1.CodeInternal, "event deduplication failed")
	}
	if err != nil {
		return ev, dbErr(tx.ctx, err, "append event")
	}
	return ev, nil
}

// Append stores one event in its own transaction.
func (s *Store) Append(ctx context.Context, ev apiv1.Event) (out apiv1.Event, err error) {
	err = s.Update(ctx, func(tx *Tx) error {
		out, err = tx.Append(ev)
		return err
	})
	return out, err
}

// EventQuery selects events for a stream or audit view.
type EventQuery struct {
	After   uint64        // only events with Seq > After (resume token)
	Limit   int           // default 100, max 1000
	Subject apiv1.Subject // zero value: all subjects; Kind alone: all of a kind
	Type    string        // exact type or prefix ending in "." (e.g. "job.")
	// User keeps events a user caused or that are about them (actor user
	// or subject user with this ID): a member's access history.
	User string
	// Before, when > 0, keeps only events with Seq < Before.
	Before uint64
	// Desc returns the newest events first (page backwards with Before).
	Desc bool
}

const maxPage = 1000

func pageLimit(n int) int {
	switch {
	case n <= 0:
		return 100
	case n > maxPage:
		return maxPage
	}
	return n
}

// Events returns events matching q in Seq order (newest first with Desc).
func (r *ReadTx) Events(q EventQuery) ([]apiv1.Event, error) {
	where := "WHERE seq > ?"
	args := []any{int64(q.After)}
	if q.Subject.Kind != "" {
		where += " AND subject_kind = ?"
		args = append(args, string(q.Subject.Kind))
		if q.Subject.ID != "" {
			where += " AND subject_id = ?"
			args = append(args, q.Subject.ID)
		}
	}
	if q.Type != "" {
		if strings.HasSuffix(q.Type, ".") {
			where += " AND substr(type, 1, ?) = ?"
			args = append(args, len(q.Type), q.Type)
		} else {
			where += " AND type = ?"
			args = append(args, q.Type)
		}
	}
	if q.User != "" {
		where += " AND ((actor_kind = 'user' AND actor_id = ?) OR (subject_kind = 'user' AND subject_id = ?))"
		args = append(args, q.User, q.User)
	}
	if q.Before > 0 {
		where += " AND seq < ?"
		args = append(args, int64(q.Before))
	}
	if q.Desc {
		where += " ORDER BY seq DESC LIMIT ?"
	} else {
		where += " ORDER BY seq LIMIT ?"
	}
	args = append(args, pageLimit(q.Limit))
	return r.queryEvents(where, args...)
}

// Events returns events matching q from a fresh snapshot.
func (s *Store) Events(ctx context.Context, q EventQuery) (out []apiv1.Event, err error) {
	err = s.View(ctx, func(r *ReadTx) error {
		out, err = r.Events(q)
		return err
	})
	return out, err
}

// LastSeq returns the highest event sequence ever assigned (0 if none).
func (r *ReadTx) LastSeq() (uint64, error) {
	var seq int64
	err := r.q.QueryRowContext(r.ctx, `SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name = 'events'), 0)`).Scan(&seq)
	return uint64(seq), dbErr(r.ctx, err, "read event sequence")
}

func (r *ReadTx) queryEvents(where string, args ...any) ([]apiv1.Event, error) {
	rows, err := r.q.QueryContext(r.ctx, `SELECT seq, id, time, type, source_role, source_node, actor_kind, actor_id,
		subject_kind, subject_id, revision, data, redacted FROM events `+where, args...)
	if err != nil {
		return nil, dbErr(r.ctx, err, "query events")
	}
	defer rows.Close()
	var out []apiv1.Event
	for rows.Next() {
		var (
			ev                           apiv1.Event
			seq, t, rev                  int64
			role, actorKind, subjectKind string
			data                         sql.NullString
		)
		if err := rows.Scan(&seq, &ev.ID, &t, &ev.Type, &role, &ev.Source.NodeID, &actorKind, &ev.Actor.ID,
			&subjectKind, &ev.Subject.ID, &rev, &data, &ev.Redacted); err != nil {
			return nil, dbErr(r.ctx, err, "scan event")
		}
		ev.Schema = apiv1.SchemaEvent
		ev.Seq, ev.Time, ev.Revision = uint64(seq), fromNanos(t), uint64(rev)
		ev.Source.Role, ev.Actor.Kind, ev.Subject.Kind = apiv1.Role(role), apiv1.ActorKind(actorKind), apiv1.ResourceKind(subjectKind)
		if data.Valid {
			ev.Data = json.RawMessage(data.String)
		}
		out = append(out, ev)
	}
	return out, dbErr(r.ctx, rows.Err(), "query events")
}

// PruneEvents deletes events older than before and returns how many were
// removed. Sequence numbers are never reused afterwards.
func (s *Store) PruneEvents(ctx context.Context, before time.Time) (n int64, err error) {
	err = s.Update(ctx, func(tx *Tx) error {
		res, err := tx.q.ExecContext(ctx, "DELETE FROM events WHERE time < ?", nanos(before))
		if err != nil {
			return dbErr(ctx, err, "prune events")
		}
		n, err = res.RowsAffected()
		return dbErr(ctx, err, "prune events")
	})
	return n, err
}

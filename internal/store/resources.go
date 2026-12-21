package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// Resource is the stored form of a versioned controller resource. Data is
// the resource's own JSON document; Revision is its current revision number
// (the HTTP ETag).
type Resource struct {
	Kind      apiv1.ResourceKind `json:"kind"`
	ID        string             `json:"id"`
	Revision  uint64             `json:"revision"`
	Data      json.RawMessage    `json:"data"`
	CreatedAt time.Time          `json:"created_at"`
	UpdatedAt time.Time          `json:"updated_at"`
}

// Change describes who made a write and why. It becomes the revision record
// and the audit event.
type Change struct {
	Actor   apiv1.Actor
	Summary string // human-readable, non-secret; stored in the revision and event
	// EventData is optional extra JSON object for the audit event. It is
	// redacted before storage; never put the resource document here verbatim.
	EventData json.RawMessage
}

var kindRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func checkKey(kind apiv1.ResourceKind, id string) error {
	if !kindRe.MatchString(string(kind)) {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "invalid resource kind %q", kind).WithField("kind")
	}
	if id == "" || len(id) > 128 || strings.ContainsAny(id, " \t\r\n/") {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "invalid resource id %q", id).WithField("id")
	}
	return nil
}

func compactJSON(data json.RawMessage) (string, error) {
	var buf bytes.Buffer
	if len(bytes.TrimSpace(data)) == 0 || json.Compact(&buf, data) != nil {
		return "", apiv1.NewError(apiv1.CodeInvalidArgument, "resource data must be valid JSON").WithField("data")
	}
	return buf.String(), nil
}

type resourceRow struct {
	Resource
	deleted bool
}

func (r *ReadTx) load(kind apiv1.ResourceKind, id string) (*resourceRow, error) {
	var (
		row      resourceRow
		rev      int64
		data     string
		cat, uat int64
	)
	err := r.q.QueryRowContext(r.ctx, `SELECT revision, data, created_at, updated_at, deleted FROM resources WHERE kind = ? AND id = ?`,
		string(kind), id).Scan(&rev, &data, &cat, &uat, &row.deleted)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, dbErr(r.ctx, err, "read resource")
	}
	row.Kind, row.ID, row.Revision = kind, id, uint64(rev)
	row.Data, row.CreatedAt, row.UpdatedAt = json.RawMessage(data), fromNanos(cat), fromNanos(uat)
	return &row, nil
}

func notFound(kind apiv1.ResourceKind, id string) error {
	return apiv1.Errorf(apiv1.CodeNotFound, "%s %s not found", kind, id).
		WithDetail("kind", string(kind)).WithDetail("resource_id", id)
}

// Get returns a live resource or a not_found error.
func (r *ReadTx) Get(kind apiv1.ResourceKind, id string) (Resource, error) {
	if err := checkKey(kind, id); err != nil {
		return Resource{}, err
	}
	row, err := r.load(kind, id)
	if err != nil {
		return Resource{}, err
	}
	if row == nil || row.deleted {
		return Resource{}, notFound(kind, id)
	}
	return row.Resource, nil
}

// Get reads one resource from a fresh snapshot.
func (s *Store) Get(ctx context.Context, kind apiv1.ResourceKind, id string) (out Resource, err error) {
	err = s.View(ctx, func(r *ReadTx) error {
		out, err = r.Get(kind, id)
		return err
	})
	return out, err
}

// List returns live resources of kind ordered by ID, starting after afterID
// (keyset pagination). limit defaults to 100, max 1000.
func (r *ReadTx) List(kind apiv1.ResourceKind, afterID string, limit int) ([]Resource, error) {
	if !kindRe.MatchString(string(kind)) {
		return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "invalid resource kind %q", kind).WithField("kind")
	}
	rows, err := r.q.QueryContext(r.ctx, `SELECT id, revision, data, created_at, updated_at FROM resources
		WHERE kind = ? AND deleted = 0 AND id > ? ORDER BY id LIMIT ?`, string(kind), afterID, pageLimit(limit))
	if err != nil {
		return nil, dbErr(r.ctx, err, "list resources")
	}
	defer rows.Close()
	var out []Resource
	for rows.Next() {
		var (
			res          Resource
			rev, cat, ut int64
			data         string
		)
		if err := rows.Scan(&res.ID, &rev, &data, &cat, &ut); err != nil {
			return nil, dbErr(r.ctx, err, "list resources")
		}
		res.Kind, res.Revision, res.Data = kind, uint64(rev), json.RawMessage(data)
		res.CreatedAt, res.UpdatedAt = fromNanos(cat), fromNanos(ut)
		out = append(out, res)
	}
	return out, dbErr(r.ctx, rows.Err(), "list resources")
}

// History returns every revision of a resource (including deletion), oldest
// first.
func (r *ReadTx) History(kind apiv1.ResourceKind, id string) ([]apiv1.Revision, error) {
	if err := checkKey(kind, id); err != nil {
		return nil, err
	}
	rows, err := r.q.QueryContext(r.ctx, `SELECT number, created_at, actor_kind, actor_id, summary FROM revisions
		WHERE kind = ? AND resource_id = ? ORDER BY number`, string(kind), id)
	if err != nil {
		return nil, dbErr(r.ctx, err, "read history")
	}
	defer rows.Close()
	var out []apiv1.Revision
	for rows.Next() {
		var (
			n, cat    int64
			actorKind string
			rev       = apiv1.Revision{Schema: apiv1.SchemaRevision, Kind: kind, ResourceID: id}
		)
		if err := rows.Scan(&n, &cat, &actorKind, &rev.Actor.ID, &rev.Summary); err != nil {
			return nil, dbErr(r.ctx, err, "read history")
		}
		rev.Number, rev.Parent, rev.CreatedAt, rev.Actor.Kind = uint64(n), uint64(n-1), fromNanos(cat), apiv1.ActorKind(actorKind)
		out = append(out, rev)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(r.ctx, err, "read history")
	}
	if len(out) == 0 {
		return nil, notFound(kind, id)
	}
	return out, nil
}

// Create stores a new resource at revision 1. IDs are never reused, so an ID
// that existed before (even if deleted) is already_exists.
func (tx *Tx) Create(kind apiv1.ResourceKind, id string, data json.RawMessage, ch Change) (apiv1.Revision, error) {
	if err := checkKey(kind, id); err != nil {
		return apiv1.Revision{}, err
	}
	doc, err := compactJSON(data)
	if err != nil {
		return apiv1.Revision{}, err
	}
	if err := ch.Actor.Validate(); err != nil {
		return apiv1.Revision{}, err
	}
	row, err := tx.load(kind, id)
	if err != nil {
		return apiv1.Revision{}, err
	}
	if row != nil {
		return apiv1.Revision{}, apiv1.Errorf(apiv1.CodeAlreadyExists, "%s %s already exists", kind, id).
			WithDetail("kind", string(kind)).WithDetail("resource_id", id)
	}
	if _, err := tx.q.ExecContext(tx.ctx, `INSERT INTO resources (kind, id, revision, data, created_at, updated_at) VALUES (?, ?, 1, ?, ?, ?)`,
		string(kind), id, doc, nanos(tx.now), nanos(tx.now)); err != nil {
		return apiv1.Revision{}, dbErr(tx.ctx, err, "create resource")
	}
	return tx.record(kind, id, 1, "create", "created", ch)
}
// Recreate is Create for resources keyed by another resource's ID (such as
// a per-node setting) that may be removed and set again: an ID whose
// resource was deleted is revived with the next revision number, so its
// history stays one chain. A live ID is already_exists; a new one is
// created as by Create.
func (tx *Tx) Recreate(kind apiv1.ResourceKind, id string, data json.RawMessage, ch Change) (apiv1.Revision, error) {
	if err := checkKey(kind, id); err != nil {
		return apiv1.Revision{}, err
	}
	row, err := tx.load(kind, id)
	if err != nil {
		return apiv1.Revision{}, err
	}
	if row == nil || !row.deleted {
		return tx.Create(kind, id, data, ch)
	}
	doc, err := compactJSON(data)
	if err != nil {
		return apiv1.Revision{}, err
	}
	if err := ch.Actor.Validate(); err != nil {
		return apiv1.Revision{}, err
	}
	next := row.Revision + 1
	if _, err := tx.q.ExecContext(tx.ctx, `UPDATE resources SET revision = ?, data = ?, deleted = 0, created_at = ?, updated_at = ? WHERE kind = ? AND id = ?`,
		int64(next), doc, nanos(tx.now), nanos(tx.now), string(kind), id); err != nil {
		return apiv1.Revision{}, dbErr(tx.ctx, err, "recreate resource")
	}
	return tx.record(kind, id, next, "create", "created", ch)
}


// Update replaces a resource's data. expected is the revision the caller
// read (If-Match); a stale or missing precondition fails via
// apiv1.CheckRevision and nothing is written.
func (tx *Tx) Update(kind apiv1.ResourceKind, id string, expected uint64, data json.RawMessage, ch Change) (apiv1.Revision, error) {
	if err := checkKey(kind, id); err != nil {
		return apiv1.Revision{}, err
	}
	doc, err := compactJSON(data)
	if err != nil {
		return apiv1.Revision{}, err
	}
	next, err := tx.precondition(kind, id, expected, ch)
	if err != nil {
		return apiv1.Revision{}, err
	}
	if _, err := tx.q.ExecContext(tx.ctx, `UPDATE resources SET revision = ?, data = ?, updated_at = ? WHERE kind = ? AND id = ?`,
		int64(next), doc, nanos(tx.now), string(kind), id); err != nil {
		return apiv1.Revision{}, dbErr(tx.ctx, err, "update resource")
	}
	return tx.record(kind, id, next, "update", "updated", ch)
}

// Delete tombstones a resource under the same revision precondition as
// Update. Its history and audit events remain.
func (tx *Tx) Delete(kind apiv1.ResourceKind, id string, expected uint64, ch Change) (apiv1.Revision, error) {
	if err := checkKey(kind, id); err != nil {
		return apiv1.Revision{}, err
	}
	next, err := tx.precondition(kind, id, expected, ch)
	if err != nil {
		return apiv1.Revision{}, err
	}
	if _, err := tx.q.ExecContext(tx.ctx, `UPDATE resources SET revision = ?, data = 'null', deleted = 1, updated_at = ? WHERE kind = ? AND id = ?`,
		int64(next), nanos(tx.now), string(kind), id); err != nil {
		return apiv1.Revision{}, dbErr(tx.ctx, err, "delete resource")
	}
	return tx.record(kind, id, next, "delete", "deleted", ch)
}

func (tx *Tx) precondition(kind apiv1.ResourceKind, id string, expected uint64, ch Change) (uint64, error) {
	if err := ch.Actor.Validate(); err != nil {
		return 0, err
	}
	row, err := tx.load(kind, id)
	if err != nil {
		return 0, err
	}
	if row == nil || row.deleted {
		return 0, notFound(kind, id)
	}
	if err := apiv1.CheckRevision(kind, id, expected, row.Revision); err != nil {
		return 0, err
	}
	return row.Revision + 1, nil
}

// record writes the revision row and the audit event for a resource write.
func (tx *Tx) record(kind apiv1.ResourceKind, id string, number uint64, op, verb string, ch Change) (apiv1.Revision, error) {
	rev := apiv1.Revision{
		Schema: apiv1.SchemaRevision, Kind: kind, ResourceID: id,
		Number: number, Parent: number - 1, CreatedAt: tx.now, Actor: ch.Actor, Summary: ch.Summary,
	}
	if _, err := tx.q.ExecContext(tx.ctx, `INSERT INTO revisions (kind, resource_id, number, op, created_at, actor_kind, actor_id, summary)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, string(kind), id, int64(number), op, nanos(tx.now), string(ch.Actor.Kind), ch.Actor.ID, ch.Summary); err != nil {
		return apiv1.Revision{}, dbErr(tx.ctx, err, "record revision")
	}
	data, err := eventData(ch)
	if err != nil {
		return apiv1.Revision{}, err
	}
	ev, err := controllerEvent(string(kind)+"."+verb, ch.Actor, apiv1.Subject{Kind: kind, ID: id}, number, data)
	if err != nil {
		return apiv1.Revision{}, err
	}
	if _, err := tx.Append(ev); err != nil {
		return apiv1.Revision{}, err
	}
	return rev, nil
}

// eventData merges Change.Summary into Change.EventData.
func eventData(ch Change) (json.RawMessage, error) {
	if ch.Summary == "" {
		return ch.EventData, nil
	}
	obj := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(ch.EventData)) > 0 {
		if err := json.Unmarshal(ch.EventData, &obj); err != nil || obj == nil {
			return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "event data must be a JSON object").WithField("event_data")
		}
	}
	s, _ := json.Marshal(ch.Summary)
	obj["summary"] = s
	return json.Marshal(obj)
}

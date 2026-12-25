package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// JobState is a job's position in its lifecycle:
// queued → running → succeeded | failed | (queued again for a retry);
// queued/running → canceled.
type JobState string

const (
	JobQueued    JobState = "queued"
	JobRunning   JobState = "running"
	JobSucceeded JobState = "succeeded"
	JobFailed    JobState = "failed"
	JobCanceled  JobState = "canceled"
)

// Terminal reports whether no further transitions happen.
func (s JobState) Terminal() bool {
	return s == JobSucceeded || s == JobFailed || s == JobCanceled
}

// Job is a durable unit of background work.
type Job struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	State        JobState        `json:"state"`
	Payload      json.RawMessage `json:"payload"`
	DedupeKey    string          `json:"dedupe_key,omitempty"`
	Attempts     int             `json:"attempts"`
	MaxAttempts  int             `json:"max_attempts"`
	RunAfter     time.Time       `json:"run_after"`
	LeaseOwner   string          `json:"lease_owner,omitempty"`
	LeaseExpires time.Time       `json:"lease_expires,omitzero"`
	LastError    string          `json:"last_error,omitempty"`
	Result       json.RawMessage `json:"result"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

// JobSpec describes a job to enqueue.
type JobSpec struct {
	Type string // dotted lowercase, e.g. "node.install"
	// Payload is the job's JSON input. It is stored as given (workers need
	// it), so reference secrets by ID rather than embedding them.
	Payload     json.RawMessage
	MaxAttempts int       // default 5
	RunAfter    time.Time // zero: now
	// DedupeKey makes Enqueue idempotent: while a queued or running job has
	// the same key, Enqueue returns that job instead of adding another.
	DedupeKey string
	Actor     apiv1.Actor // who asked; default system "jobs"
}

const defaultMaxAttempts = 5

var (
	jobTypeRe   = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)
	systemActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "jobs"}
)

const jobColumns = `id, type, state, payload, coalesce(dedupe_key, ''), attempts, max_attempts, run_after,
	lease_owner, lease_expires, last_error, result, created_at, updated_at`

func scanJob(sc interface{ Scan(...any) error }) (Job, error) {
	var (
		j                         Job
		state, payload, result    string
		runAfter, lease, cat, uat int64
	)
	err := sc.Scan(&j.ID, &j.Type, &state, &payload, &j.DedupeKey, &j.Attempts, &j.MaxAttempts, &runAfter,
		&j.LeaseOwner, &lease, &j.LastError, &result, &cat, &uat)
	j.State, j.Payload, j.Result = JobState(state), json.RawMessage(payload), json.RawMessage(result)
	j.RunAfter, j.LeaseExpires, j.CreatedAt, j.UpdatedAt = fromNanos(runAfter), fromNanos(lease), fromNanos(cat), fromNanos(uat)
	return j, err
}

func (r *ReadTx) job(id string) (Job, error) {
	j, err := scanJob(r.q.QueryRowContext(r.ctx, "SELECT "+jobColumns+" FROM jobs WHERE id = ?", id))
	if err == sql.ErrNoRows {
		return j, apiv1.Errorf(apiv1.CodeNotFound, "job %s not found", id).WithDetail("resource_id", id)
	}
	return j, dbErr(r.ctx, err, "read job")
}

// Job returns one job.
func (r *ReadTx) Job(id string) (Job, error) { return r.job(id) }

// Job reads one job from a fresh snapshot.
func (s *Store) Job(ctx context.Context, id string) (j Job, err error) {
	err = s.View(ctx, func(r *ReadTx) error {
		j, err = r.job(id)
		return err
	})
	return j, err
}

// Jobs lists jobs in a state ("" for all), oldest first.
func (s *Store) Jobs(ctx context.Context, state JobState, limit int) (out []Job, err error) {
	err = s.View(ctx, func(r *ReadTx) error {
		rows, err := r.q.QueryContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE (? = '' OR state = ?) ORDER BY created_at, id LIMIT ?",
			string(state), string(state), pageLimit(limit))
		if err != nil {
			return dbErr(ctx, err, "list jobs")
		}
		defer rows.Close()
		for rows.Next() {
			j, err := scanJob(rows)
			if err != nil {
				return dbErr(ctx, err, "list jobs")
			}
			out = append(out, j)
		}
		return dbErr(ctx, rows.Err(), "list jobs")
	})
	return out, err
}

func (tx *Tx) jobEvent(verb string, actor apiv1.Actor, j Job) error {
	ev, err := controllerEvent("job."+verb, actor, apiv1.Subject{Kind: apiv1.ResourceJob, ID: j.ID}, 0,
		map[string]any{"job_type": j.Type, "attempts": j.Attempts})
	if err != nil {
		return err
	}
	_, err = tx.Append(ev)
	return err
}

// Enqueue adds a job in this transaction, so it exists only if the write
// that needs it commits.
func (tx *Tx) Enqueue(spec JobSpec) (Job, error) {
	if !jobTypeRe.MatchString(spec.Type) {
		return Job{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "invalid job type %q", spec.Type).WithField("type")
	}
	payload := "null"
	if len(spec.Payload) > 0 {
		var err error
		if payload, err = compactJSON(spec.Payload); err != nil {
			return Job{}, apiv1.NewError(apiv1.CodeInvalidArgument, "job payload must be valid JSON").WithField("payload")
		}
	}
	if spec.MaxAttempts == 0 {
		spec.MaxAttempts = defaultMaxAttempts
	}
	if spec.MaxAttempts < 1 {
		return Job{}, apiv1.NewError(apiv1.CodeInvalidArgument, "max_attempts must be >= 1").WithField("max_attempts")
	}
	if spec.Actor == (apiv1.Actor{}) {
		spec.Actor = systemActor
	}
	if err := spec.Actor.Validate(); err != nil {
		return Job{}, err
	}
	if spec.DedupeKey != "" {
		j, err := scanJob(tx.q.QueryRowContext(tx.ctx, "SELECT "+jobColumns+` FROM jobs
			WHERE dedupe_key = ? AND state IN ('queued', 'running')`, spec.DedupeKey))
		if err == nil {
			return j, nil
		}
		if err != sql.ErrNoRows {
			return Job{}, dbErr(tx.ctx, err, "enqueue job")
		}
	}
	runAfter := spec.RunAfter
	if runAfter.IsZero() || runAfter.Before(tx.now) {
		runAfter = tx.now
	}
	var dedupe any
	if spec.DedupeKey != "" {
		dedupe = spec.DedupeKey
	}
	id := apiv1.NewID(apiv1.PrefixJob)
	if _, err := tx.q.ExecContext(tx.ctx, `INSERT INTO jobs (id, type, state, payload, dedupe_key, max_attempts, run_after, created_at, updated_at)
		VALUES (?, ?, 'queued', ?, ?, ?, ?, ?, ?)`, id, spec.Type, payload, dedupe, spec.MaxAttempts, nanos(runAfter), nanos(tx.now), nanos(tx.now)); err != nil {
		return Job{}, dbErr(tx.ctx, err, "enqueue job")
	}
	j, err := tx.job(id)
	if err != nil {
		return Job{}, err
	}
	return j, tx.jobEvent("queued", spec.Actor, j)
}

// Enqueue adds a job in its own transaction.
func (s *Store) Enqueue(ctx context.Context, spec JobSpec) (j Job, err error) {
	err = s.Update(ctx, func(tx *Tx) error {
		j, err = tx.Enqueue(spec)
		return err
	})
	return j, err
}

// expireLeases requeues running jobs whose lease ended at or before cutoff,
// or fails them when they have used every attempt (a job that keeps killing
// its worker must not retry forever).
func (tx *Tx) expireLeases(cutoff int64) (int, error) {
	rows, err := tx.q.QueryContext(tx.ctx, "SELECT "+jobColumns+" FROM jobs WHERE state = 'running' AND lease_expires <= ?", cutoff)
	if err != nil {
		return 0, dbErr(tx.ctx, err, "expire job leases")
	}
	var expired []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return 0, dbErr(tx.ctx, err, "expire job leases")
		}
		expired = append(expired, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, dbErr(tx.ctx, err, "expire job leases")
	}
	for _, j := range expired {
		const msg = "worker lease lost (worker stopped or controller restarted)"
		if j.Attempts >= j.MaxAttempts {
			if err := tx.finishJob(j, JobFailed, msg, "null", "failed", systemActor); err != nil {
				return 0, err
			}
			continue
		}
		if _, err := tx.q.ExecContext(tx.ctx, `UPDATE jobs SET state = 'queued', run_after = ?, lease_owner = '', lease_expires = 0,
			last_error = ?, updated_at = ? WHERE id = ?`, nanos(tx.now), msg, nanos(tx.now), j.ID); err != nil {
			return 0, dbErr(tx.ctx, err, "requeue job")
		}
	}
	return len(expired), nil
}

func (tx *Tx) finishJob(j Job, state JobState, lastErr, result, verb string, actor apiv1.Actor) error {
	if _, err := tx.q.ExecContext(tx.ctx, `UPDATE jobs SET state = ?, lease_owner = '', lease_expires = 0, last_error = ?,
		result = ?, updated_at = ? WHERE id = ?`, string(state), lastErr, result, nanos(tx.now), j.ID); err != nil {
		return dbErr(tx.ctx, err, "finish job")
	}
	j.State = state
	return tx.jobEvent(verb, actor, j)
}

// RecoverJobs requeues every running job. Call it once at startup, before
// any worker claims: the store is single-owner, so no job can really be
// running yet. Jobs already at max attempts fail instead.
func (s *Store) RecoverJobs(ctx context.Context) (n int, err error) {
	err = s.Update(ctx, func(tx *Tx) error {
		n, err = tx.expireLeases(math.MaxInt64)
		return err
	})
	return n, err
}

// Claim leases the oldest runnable job of one of types (any type if none
// given) to owner for lease. It returns nil when nothing is runnable. Expired
// leases are recovered first.
func (s *Store) Claim(ctx context.Context, owner string, lease time.Duration, types ...string) (j *Job, err error) {
	if owner == "" {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "lease owner required").WithField("owner")
	}
	if lease <= 0 {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "lease must be positive").WithField("lease")
	}
	err = s.Update(ctx, func(tx *Tx) error {
		if _, err := tx.expireLeases(nanos(tx.now)); err != nil {
			return err
		}
		q := "SELECT id FROM jobs WHERE state = 'queued' AND run_after <= ?"
		args := []any{nanos(tx.now)}
		if len(types) > 0 {
			q += " AND type IN (?" + strings.Repeat(", ?", len(types)-1) + ")"
			for _, t := range types {
				args = append(args, t)
			}
		}
		q += " ORDER BY run_after, created_at, id LIMIT 1"
		var id string
		err := tx.q.QueryRowContext(ctx, q, args...).Scan(&id)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return dbErr(ctx, err, "claim job")
		}
		if _, err := tx.q.ExecContext(ctx, `UPDATE jobs SET state = 'running', attempts = attempts + 1, lease_owner = ?,
			lease_expires = ?, updated_at = ? WHERE id = ?`, owner, nanos(tx.now.Add(lease)), nanos(tx.now), id); err != nil {
			return dbErr(ctx, err, "claim job")
		}
		claimed, err := tx.job(id)
		j = &claimed
		return err
	})
	if err != nil {
		return nil, err
	}
	return j, nil
}

// owned loads a job that owner must currently hold.
func (tx *Tx) owned(id, owner string) (Job, error) {
	j, err := tx.job(id)
	if err != nil {
		return j, err
	}
	if j.State != JobRunning || j.LeaseOwner != owner {
		return j, apiv1.Errorf(apiv1.CodeConflict, "job %s is not leased to %s (state %s)", id, owner, j.State).
			WithDetail("state", string(j.State))
	}
	return j, nil
}

// Heartbeat extends owner's lease on a running job. It fails with conflict
// once the lease was lost (recovered or canceled), telling the worker to stop.
func (s *Store) Heartbeat(ctx context.Context, id, owner string, lease time.Duration) error {
	if lease <= 0 {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "lease must be positive").WithField("lease")
	}
	return s.Update(ctx, func(tx *Tx) error {
		if _, err := tx.owned(id, owner); err != nil {
			return err
		}
		_, err := tx.q.ExecContext(ctx, "UPDATE jobs SET lease_expires = ?, updated_at = ? WHERE id = ?",
			nanos(tx.now.Add(lease)), nanos(tx.now), id)
		return dbErr(ctx, err, "heartbeat job")
	})
}

// Complete marks owner's job succeeded with an optional JSON result.
func (s *Store) Complete(ctx context.Context, id, owner string, result json.RawMessage) error {
	res := "null"
	if len(result) > 0 {
		var err error
		if res, err = compactJSON(result); err != nil {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "job result must be valid JSON").WithField("result")
		}
	}
	return s.Update(ctx, func(tx *Tx) error {
		j, err := tx.owned(id, owner)
		if err != nil {
			return err
		}
		return tx.finishJob(j, JobSucceeded, "", res, "succeeded", systemActor)
	})
}

// Fail records a failed attempt. The job is retried after retryAfter (0:
// exponential backoff, 1s doubling to 5m) until MaxAttempts, then fails
// for good. The message is kept on the job, not in the audit event.
func (s *Store) Fail(ctx context.Context, id, owner, message string, retryAfter time.Duration) (j Job, err error) {
	err = s.Update(ctx, func(tx *Tx) error {
		j, err = tx.owned(id, owner)
		if err != nil {
			return err
		}
		if j.Attempts >= j.MaxAttempts {
			if err := tx.finishJob(j, JobFailed, message, "null", "failed", systemActor); err != nil {
				return err
			}
		} else {
			if retryAfter <= 0 {
				retryAfter = backoff(j.Attempts)
			}
			if _, err := tx.q.ExecContext(ctx, `UPDATE jobs SET state = 'queued', run_after = ?, lease_owner = '', lease_expires = 0,
				last_error = ?, updated_at = ? WHERE id = ?`, nanos(tx.now.Add(retryAfter)), message, nanos(tx.now), id); err != nil {
				return dbErr(ctx, err, "fail job")
			}
		}
		j, err = tx.job(id)
		return err
	})
	return j, err
}

// FailFinal fails owner's job for good, without further attempts: for
// errors a retry cannot fix (card 37).
func (s *Store) FailFinal(ctx context.Context, id, owner, message string) (j Job, err error) {
	err = s.Update(ctx, func(tx *Tx) error {
		if j, err = tx.owned(id, owner); err != nil {
			return err
		}
		if err := tx.finishJob(j, JobFailed, message, "null", "failed", systemActor); err != nil {
			return err
		}
		j, err = tx.job(id)
		return err
	})
	return j, err
}

// Release hands owner's running job back to the queue at once without
// spending the attempt: for work interrupted by a graceful shutdown (the
// next start or another worker resumes it). A crash still counts the
// attempt (lease expiry / RecoverJobs), which bounds crash loops.
func (s *Store) Release(ctx context.Context, id, owner, message string) error {
	return s.Update(ctx, func(tx *Tx) error {
		j, err := tx.owned(id, owner)
		if err != nil {
			return err
		}
		_, err = tx.q.ExecContext(ctx, `UPDATE jobs SET state = 'queued', attempts = ?, run_after = ?, lease_owner = '', lease_expires = 0,
			last_error = ?, updated_at = ? WHERE id = ?`, max(j.Attempts-1, 0), nanos(tx.now), message, nanos(tx.now), id)
		return dbErr(ctx, err, "release job")
	})
}

func backoff(attempts int) time.Duration {
	d := time.Second
	for i := 1; i < attempts && d < 5*time.Minute; i++ {
		d *= 2
	}
	return min(d, 5*time.Minute)
}

// Cancel stops a queued or running job. A worker holding it loses its lease
// (its next Heartbeat/Complete/Fail returns conflict).
func (s *Store) Cancel(ctx context.Context, id string, actor apiv1.Actor) error {
	if err := actor.Validate(); err != nil {
		return err
	}
	return s.Update(ctx, func(tx *Tx) error {
		j, err := tx.job(id)
		if err != nil {
			return err
		}
		if j.State.Terminal() {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "job %s already %s", id, j.State).WithDetail("state", string(j.State))
		}
		return tx.finishJob(j, JobCanceled, j.LastError, "null", "canceled", actor)
	})
}

// JobQuery selects jobs for the job history (card 37), newest first.
type JobQuery struct {
	State JobState // "" for all
	// Type is an exact type or a prefix ending in "." (e.g. "cloud.").
	Type string
	// Before continues a page: the cursor returned by ListJobs.
	Before string
	Limit  int // default 100, max 1000
}

func (q JobQuery) where() (string, []any) {
	w, args := "WHERE 1 = 1", []any{}
	if q.State != "" {
		w += " AND state = ?"
		args = append(args, string(q.State))
	}
	if strings.HasSuffix(q.Type, ".") {
		w += " AND substr(type, 1, ?) = ?"
		args = append(args, len(q.Type), q.Type)
	} else if q.Type != "" {
		w += " AND type = ?"
		args = append(args, q.Type)
	}
	return w, args
}

// ListJobs pages jobs newest first (created_at, then ID). The returned
// cursor is "" on the last page.
func (s *Store) ListJobs(ctx context.Context, q JobQuery) (out []Job, cursor string, err error) {
	w, args := q.where()
	if q.Before != "" {
		at, id, ok := strings.Cut(q.Before, ".")
		n, perr := strconv.ParseInt(at, 10, 64)
		if !ok || perr != nil || apiv1.ValidateID(id, apiv1.PrefixJob) != nil {
			return nil, "", apiv1.NewError(apiv1.CodeInvalidArgument, "malformed cursor").WithField("before")
		}
		w += " AND (created_at < ? OR (created_at = ? AND id < ?))"
		args = append(args, n, n, id)
	}
	limit := pageLimit(q.Limit)
	args = append(args, limit)
	err = s.View(ctx, func(r *ReadTx) error {
		rows, err := r.q.QueryContext(ctx, "SELECT "+jobColumns+" FROM jobs "+w+" ORDER BY created_at DESC, id DESC LIMIT ?", args...)
		if err != nil {
			return dbErr(ctx, err, "list jobs")
		}
		defer rows.Close()
		for rows.Next() {
			j, err := scanJob(rows)
			if err != nil {
				return dbErr(ctx, err, "list jobs")
			}
			out = append(out, j)
		}
		return dbErr(ctx, rows.Err(), "list jobs")
	})
	if err == nil && len(out) == limit {
		last := out[len(out)-1]
		cursor = strconv.FormatInt(nanos(last.CreatedAt), 10) + "." + last.ID
	}
	return out, cursor, err
}

// JobCounts counts jobs per state, optionally of one type or type prefix
// (as JobQuery.Type).
func (s *Store) JobCounts(ctx context.Context, typ string) (map[JobState]int, error) {
	w, args := JobQuery{Type: typ}.where()
	out := map[JobState]int{}
	err := s.View(ctx, func(r *ReadTx) error {
		rows, err := r.q.QueryContext(ctx, "SELECT state, count(*) FROM jobs "+w+" GROUP BY state", args...)
		if err != nil {
			return dbErr(ctx, err, "count jobs")
		}
		defer rows.Close()
		for rows.Next() {
			var st string
			var n int
			if err := rows.Scan(&st, &n); err != nil {
				return dbErr(ctx, err, "count jobs")
			}
			out[JobState(st)] = n
		}
		return dbErr(ctx, rows.Err(), "count jobs")
	})
	return out, err
}

// Retry queues a failed or canceled job again with a fresh attempt budget
// (card 37), audited job.retried. A queued or running job with the same
// dedupe key makes it conflict.
func (s *Store) Retry(ctx context.Context, id string, actor apiv1.Actor) (j Job, err error) {
	if err := actor.Validate(); err != nil {
		return j, err
	}
	err = s.Update(ctx, func(tx *Tx) error {
		if j, err = tx.job(id); err != nil {
			return err
		}
		if j.State != JobFailed && j.State != JobCanceled {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "job %s is %s; only failed or canceled jobs can be retried", id, j.State).
				WithDetail("state", string(j.State))
		}
		if j.DedupeKey != "" {
			var other string
			err := tx.q.QueryRowContext(tx.ctx, "SELECT id FROM jobs WHERE dedupe_key = ? AND state IN ('queued', 'running')", j.DedupeKey).Scan(&other)
			if err == nil {
				return apiv1.Errorf(apiv1.CodeConflict, "job %s already does this work", other).WithDetail("job_id", other)
			}
			if err != sql.ErrNoRows {
				return dbErr(tx.ctx, err, "retry job")
			}
		}
		if _, err := tx.q.ExecContext(tx.ctx, `UPDATE jobs SET state = 'queued', attempts = 0, run_after = ?, lease_owner = '',
			lease_expires = 0, result = 'null', updated_at = ? WHERE id = ?`, nanos(tx.now), nanos(tx.now), id); err != nil {
			return dbErr(tx.ctx, err, "retry job")
		}
		if j, err = tx.job(id); err != nil {
			return err
		}
		return tx.jobEvent("retried", actor, j)
	})
	return j, err
}

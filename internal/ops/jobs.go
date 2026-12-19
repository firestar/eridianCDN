package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// subjectKinds maps the ID prefix in a job payload's "id" to the resource
// the job works on.
var subjectKinds = map[string]apiv1.ResourceKind{
	apiv1.PrefixCloudProvision: apiv1.ResourceCloudProvision,
	apiv1.PrefixRemoteEnroll:   apiv1.ResourceRemoteEnrollment,
}

// ownJob reports a job type this package retries and cancels.
func ownJob(typ string) bool { return typ == JobAction || typ == JobEmail }

// jobSubject derives the resource a job is about from its payload.
func jobSubject(j store.Job) *apiv1.Subject {
	var p struct {
		ID             string `json:"id"`
		NodeID         string `json:"node_id"`
		NotificationID string `json:"notification_id"`
	}
	if json.Unmarshal(j.Payload, &p) != nil {
		return nil
	}
	switch {
	case j.Type == JobAction && p.NodeID != "":
		return &apiv1.Subject{Kind: apiv1.ResourceNode, ID: p.NodeID}
	case j.Type == JobEmail && p.NotificationID != "":
		return &apiv1.Subject{Kind: apiv1.ResourceNotification, ID: p.NotificationID}
	}
	if prefix, _, ok := strings.Cut(p.ID, "_"); ok {
		if k, ok := subjectKinds[prefix]; ok {
			return &apiv1.Subject{Kind: k, ID: p.ID}
		}
	}
	return nil
}

func jobView(j store.Job, withPayload bool) apiv1.Job {
	v := apiv1.Job{Schema: apiv1.SchemaJob, ID: j.ID, Type: j.Type, State: string(j.State), Attempts: j.Attempts,
		MaxAttempts: j.MaxAttempts, RunAfter: j.RunAfter, LastError: j.LastError, Subject: jobSubject(j),
		CreatedAt: j.CreatedAt, UpdatedAt: j.UpdatedAt}
	if withPayload {
		if p, _, err := store.Redact(j.Payload); err == nil && string(p) != "null" {
			v.Payload = p
		}
		if r, _, err := store.Redact(j.Result); err == nil && string(r) != "null" {
			v.Result = r
		}
	}
	own := ownJob(j.Type)
	v.Retryable = own && (j.State == store.JobFailed || j.State == store.JobCanceled)
	v.Cancelable = own && !j.State.Terminal()
	return v
}

// Jobs pages the job history newest first.
func (s *Service) Jobs(ctx context.Context, q store.JobQuery) (apiv1.JobPage, error) {
	switch q.State {
	case "", store.JobQueued, store.JobRunning, store.JobSucceeded, store.JobFailed, store.JobCanceled:
	default:
		return apiv1.JobPage{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown job state %q", q.State).WithField("state")
	}
	if len(q.Type) > 64 {
		return apiv1.JobPage{}, apiv1.NewError(apiv1.CodeInvalidArgument, "type too long").WithField("type")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.JobPage{}, err
	}
	jobs, cursor, err := st.ListJobs(ctx, q)
	if err != nil {
		return apiv1.JobPage{}, err
	}
	counts, err := st.JobCounts(ctx, q.Type)
	if err != nil {
		return apiv1.JobPage{}, err
	}
	page := apiv1.JobPage{Schema: apiv1.SchemaJobPage, Items: make([]apiv1.Job, 0, len(jobs)), NextCursor: cursor,
		Counts: apiv1.JobCounts{Queued: counts[store.JobQueued], Running: counts[store.JobRunning], Succeeded: counts[store.JobSucceeded],
			Failed: counts[store.JobFailed], Canceled: counts[store.JobCanceled]}}
	for _, j := range jobs {
		page.Items = append(page.Items, jobView(j, true))
	}
	return page, nil
}

// Job returns one job with its audit timeline.
func (s *Service) Job(ctx context.Context, id string) (apiv1.Job, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixJob); err != nil {
		return apiv1.Job{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.Job{}, err
	}
	j, err := st.Job(ctx, id)
	if err != nil {
		return apiv1.Job{}, err
	}
	v := jobView(j, true)
	evs, err := st.Events(ctx, store.EventQuery{Subject: apiv1.Subject{Kind: apiv1.ResourceJob, ID: id}, Limit: 200})
	if err != nil {
		return apiv1.Job{}, err
	}
	v.Timeline = evs
	if v.Timeline == nil {
		v.Timeline = []apiv1.Event{}
	}
	return v, nil
}

func (s *Service) ownedJob(ctx context.Context, st *store.Store, id string) (store.Job, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixJob); err != nil {
		return store.Job{}, err.(*apiv1.Error).WithField("id")
	}
	j, err := st.Job(ctx, id)
	if err != nil {
		return j, err
	}
	if !ownJob(j.Type) {
		return j, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s jobs are retried and canceled from the resource they work on", j.Type).
			WithDetail("type", j.Type)
	}
	return j, nil
}

// RetryJob queues a failed or canceled ops job again.
func (s *Service) RetryJob(ctx context.Context, actor apiv1.Actor, id string) (apiv1.Job, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.Job{}, err
	}
	j, err := s.ownedJob(ctx, st, id)
	if err != nil {
		return apiv1.Job{}, err
	}
	if j, err = st.Retry(ctx, id, actor); err != nil {
		return apiv1.Job{}, err
	}
	if j.Type == JobEmail {
		var p emailPayload
		if json.Unmarshal(j.Payload, &p) == nil && p.NotificationID != "" {
			_ = st.Update(ctx, func(tx *store.Tx) error {
				_, err := tx.Exec(`UPDATE ops_notifications SET email_pending = email_pending + 1, email_failed = max(email_failed - 1, 0),
					email = 'queued' WHERE id = ?`, p.NotificationID)
				return err
			})
		}
	}
	s.poke()
	return s.Job(ctx, id)
}

// CancelJob cancels a queued or running ops job.
func (s *Service) CancelJob(ctx context.Context, actor apiv1.Actor, id string) (apiv1.Job, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.Job{}, err
	}
	j, err := s.ownedJob(ctx, st, id)
	if err != nil {
		return apiv1.Job{}, err
	}
	if err := st.Cancel(ctx, id, actor); err != nil {
		return apiv1.Job{}, err
	}
	if j.Type == JobEmail {
		var p emailPayload
		if json.Unmarshal(j.Payload, &p) == nil && p.NotificationID != "" {
			_ = st.Update(ctx, func(tx *store.Tx) error { return settleEmail(tx, p.NotificationID, true) })
		}
	}
	return s.Job(ctx, id)
}

func parseSeq(c string) (int64, error) {
	n, err := strconv.ParseInt(c, 10, 64)
	if err != nil || n <= 0 {
		return 0, apiv1.NewError(apiv1.CodeInvalidArgument, "malformed cursor").WithField("before")
	}
	return n, nil
}

func formatSeq(n int64) string { return fmt.Sprint(n) }

package mcpfleet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// ---- alerts ----

// AlertListInput filters alerts (newest first).
type AlertListInput struct {
	State  string `json:"state,omitempty"`
	NodeID string `json:"node_id,omitempty"`
	RuleID string `json:"rule_id,omitempty"`
	Source string `json:"source,omitempty" jsonschema:"heartbeat (built-in overdue alert), rule (automation rule), zone_dns (managed DNS records), geoip (location database) or access_log (a server drops access log lines)"`
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// AlertListOutput is a page of alerts.
type AlertListOutput struct {
	Items      []apiv1.Alert     `json:"items"`
	Counts     apiv1.AlertCounts `json:"counts"`
	NextCursor string            `json:"next_cursor,omitempty"`
	HasMore    bool              `json:"has_more"`
}

// AlertIDInput names an alert.
type AlertIDInput struct {
	AlertID string `json:"alert_id"`
}

// ---- jobs ----

// JobListInput filters jobs (newest first).
type JobListInput struct {
	State  string `json:"state,omitempty"`
	Type   string `json:"type,omitempty" jsonschema:"exact job type, or a prefix ending in a dot (ops.)"`
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// JobRow is a job without payload, result or timeline.
type JobRow struct {
	ID          string         `json:"id"`
	Type        string         `json:"type"`
	State       string         `json:"state"`
	Attempts    int            `json:"attempts"`
	MaxAttempts int            `json:"max_attempts"`
	RunAfter    time.Time      `json:"run_after"`
	LastError   string         `json:"last_error,omitempty"`
	Subject     *apiv1.Subject `json:"subject,omitempty"`
	Retryable   bool           `json:"retryable"`
	Cancelable  bool           `json:"cancelable"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

// JobListOutput is a page of jobs.
type JobListOutput struct {
	Items      []JobRow        `json:"items"`
	Counts     apiv1.JobCounts `json:"counts"`
	NextCursor string          `json:"next_cursor,omitempty"`
	HasMore    bool            `json:"has_more"`
}

// JobIDInput names a job.
type JobIDInput struct {
	JobID string `json:"job_id"`
}

// TimelineEvent contains the audit fields shared by job timelines and the event log.
type TimelineEvent struct {
	Time    time.Time   `json:"time"`
	Type    string      `json:"type"`
	Actor   apiv1.Actor `json:"actor"`
	Data    any         `json:"data,omitempty"`
	Partial bool        `json:"redacted,omitempty"`
}

// JobDetail is a job with redacted payload, result and timeline.
type JobDetail struct {
	JobRow
	Payload  any             `json:"payload,omitempty" jsonschema:"job input, secrets redacted"`
	Result   any             `json:"result,omitempty"`
	Timeline []TimelineEvent `json:"timeline"`
}

// JobControlInput retries or cancels a job.
type JobControlInput struct {
	JobID        string `json:"job_id"`
	Action       string `json:"action" jsonschema:"retry (failed or canceled jobs) or cancel (queued or running jobs)"`
	Mode         string `json:"mode,omitempty"`
	Confirmation string `json:"confirmation,omitempty"`
}

// JobImpact describes a retry or cancel.
type JobImpact struct {
	Job    JobRow `json:"job"`
	Change string `json:"change"`
}

var jobStates = []string{apiv1.JobQueued, apiv1.JobRunning, apiv1.JobSucceeded, apiv1.JobFailed, apiv1.JobCanceled}

func (m *module) operations(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_alert_list", Title: "List alerts", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "List alerts newest first: condition, severity, open/resolved, subject node or link, message, occurrences, actions taken and " +
			"acknowledgement, with open and resolved counts. Filter by state, node, rule or source. Paginated.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			enum(in, "state", apiv1.AlertOpen, apiv1.AlertResolved)
			enum(in, "source", apiv1.AlertSourceHeartbeat, apiv1.AlertSourceRule, apiv1.AlertSourceZoneDNS, apiv1.AlertSourceGeoIP, apiv1.AlertSourceAccessLog)
			maxLen(in, 64, "node_id", "rule_id")
		},
	}, alertList)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_alert_get", Title: "Show an alert", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show one alert.", Schema: func(in *jsonschema.Schema) { maxLen(in, 64, "alert_id") },
	}, func(ctx context.Context, c *mcpserver.Call, in AlertIDInput) (apiv1.Alert, error) {
		if err := checkID(in.AlertID, apiv1.PrefixAlert, "alert_id"); err != nil {
			return apiv1.Alert{}, err
		}
		var a apiv1.Alert
		err := get(ctx, c, "/api/v1/alerts/"+esc(in.AlertID), nil, &a)
		return a, err
	})
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_alert_acknowledge", Title: "Acknowledge an alert", Group: mcpserver.GroupFleet, Permissions: writePerms, Idempotent: true,
		Description: "Acknowledge an alert as the credential's owner (records who saw it; it stays open until its condition clears). Changes nothing else.",
		Schema:      func(in *jsonschema.Schema) { maxLen(in, 64, "alert_id") },
	}, func(ctx context.Context, c *mcpserver.Call, in AlertIDInput) (apiv1.Alert, error) {
		if err := checkID(in.AlertID, apiv1.PrefixAlert, "alert_id"); err != nil {
			return apiv1.Alert{}, err
		}
		var a apiv1.Alert
		err := send(ctx, c, http.MethodPost, "/api/v1/alerts/"+esc(in.AlertID)+"/acknowledge", 0, nil, &a)
		return a, err
	})
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_job_list", Title: "List jobs", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "List durable background jobs newest first (automation actions, emails, provisioning, remote enrollment...): type, state, " +
			"attempts, last error, subject, whether retry or cancel applies, with counts per state. Paginated.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			enum(in, "state", jobStates...)
			maxLen(in, 64, "type")
		},
	}, jobList)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_job_get", Title: "Show a job", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show one job with its payload and result (secrets redacted) and its audit timeline.",
		Schema:      func(in *jsonschema.Schema) { maxLen(in, 64, "job_id") },
	}, jobGet)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_job_control", Title: "Retry or cancel a job", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Description: "Retry a failed or canceled operations job, or cancel a queued or running one. Jobs owned by another feature (provisioning, " +
			"remote enrollment) are retried and canceled from their resource. Canceling is disruptive: preview, confirm with the user, then apply.",
		Schema: func(in *jsonschema.Schema) {
			modeSchema(in)
			enum(in, "action", "retry", "cancel")
			maxLen(in, 64, "job_id")
		},
	}, m.jobControl)
}

func alertList(ctx context.Context, c *mcpserver.Call, in AlertListInput) (AlertListOutput, error) {
	if err := optID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return AlertListOutput{}, err
	}
	if err := optID(in.RuleID, apiv1.PrefixAutomationRule, "rule_id"); err != nil {
		return AlertListOutput{}, err
	}
	q := url.Values{}
	setIf(q, "state", in.State)
	setIf(q, "node", in.NodeID)
	setIf(q, "rule", in.RuleID)
	setIf(q, "source", in.Source)
	if err := pageQuery(q, "before", in.Cursor, in.Limit); err != nil {
		return AlertListOutput{}, err
	}
	var p apiv1.AlertPage
	if err := get(ctx, c, "/api/v1/alerts", q, &p); err != nil {
		return AlertListOutput{}, err
	}
	return AlertListOutput{Items: nonNilSlice(p.Items), Counts: p.Counts, NextCursor: p.NextCursor, HasMore: p.NextCursor != ""}, nil
}

// jobDoc decodes eridian.job/v1 keeping free-form parts raw.
type jobDoc struct {
	apiv1.Job
	Payload  json.RawMessage `json:"payload,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
	Timeline []apiv1.Event   `json:"timeline,omitempty"`
}

func jobRow(j apiv1.Job) JobRow {
	return JobRow{ID: j.ID, Type: j.Type, State: j.State, Attempts: j.Attempts, MaxAttempts: j.MaxAttempts, RunAfter: j.RunAfter,
		LastError: redactText(j.LastError), Subject: j.Subject, Retryable: j.Retryable, Cancelable: j.Cancelable,
		CreatedAt: j.CreatedAt, UpdatedAt: j.UpdatedAt}
}

func jobList(ctx context.Context, c *mcpserver.Call, in JobListInput) (JobListOutput, error) {
	q := url.Values{}
	setIf(q, "state", in.State)
	setIf(q, "type", in.Type)
	if err := pageQuery(q, "before", in.Cursor, in.Limit); err != nil {
		return JobListOutput{}, err
	}
	var p apiv1.JobPage
	if err := get(ctx, c, "/api/v1/jobs", q, &p); err != nil {
		return JobListOutput{}, err
	}
	out := JobListOutput{Items: make([]JobRow, 0, len(p.Items)), Counts: p.Counts, NextCursor: p.NextCursor, HasMore: p.NextCursor != ""}
	for _, j := range p.Items {
		out.Items = append(out.Items, jobRow(j))
	}
	return out, nil
}

func readJob(ctx context.Context, c *mcpserver.Call, id string) (jobDoc, error) {
	if err := checkID(id, apiv1.PrefixJob, "job_id"); err != nil {
		return jobDoc{}, err
	}
	var j jobDoc
	err := get(ctx, c, "/api/v1/jobs/"+esc(id), nil, &j)
	return j, err
}

func jobGet(ctx context.Context, c *mcpserver.Call, in JobIDInput) (JobDetail, error) {
	j, err := readJob(ctx, c, in.JobID)
	if err != nil {
		return JobDetail{}, err
	}
	d := JobDetail{JobRow: jobRow(j.Job), Payload: redactRaw(j.Payload), Result: redactRaw(j.Result), Timeline: []TimelineEvent{}}
	for _, e := range j.Timeline {
		d.Timeline = append(d.Timeline, TimelineEvent{Time: e.Time, Type: e.Type, Actor: e.Actor, Data: redactRaw(e.Data), Partial: e.Redacted})
	}
	return d, nil
}

func (m *module) jobControl(ctx context.Context, c *mcpserver.Call, in JobControlInput) (ChangeResult[JobImpact, JobRow], error) {
	type R = ChangeResult[JobImpact, JobRow]
	const tool = "eridian_job_control"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if in.Action != "retry" && in.Action != "cancel" {
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "action must be retry or cancel").WithField("action")
	}
	key := struct{ JobID, Action string }{in.JobID, in.Action}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	j, err := readJob(ctx, c, in.JobID)
	if err != nil {
		return R{}, err
	}
	row := jobRow(j.Job)
	// Jobs carry no revision: the confirmation binds state and attempts.
	state := row.State + "/" + strconv.Itoa(row.Attempts)
	if g != nil && g.state != state {
		return R{}, apiv1.Errorf(apiv1.CodeConflict, "job %s changed since the preview (now %s after %d attempts)", row.ID, row.State, row.Attempts).
			WithField("job_id")
	}
	cancel := in.Action == "cancel"
	out := R{Mode: mode, Disruptive: cancel, RequiresConfirmation: cancel, Impact: JobImpact{Job: row}}
	if cancel {
		out.DisruptiveReasons = []string{"canceling stops the job's remaining attempts"}
	}
	switch {
	case cancel && !row.Cancelable:
		return R{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "job %s (%s, %s) cannot be canceled here", row.ID, row.Type, row.State).WithField("job_id")
	case !cancel && !row.Retryable:
		return R{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "job %s (%s, %s) cannot be retried here", row.ID, row.Type, row.State).WithField("job_id")
	case cancel:
		out.Impact.Change = fmt.Sprintf("cancel %s job %s (%s, attempt %d of %d)", row.Type, row.ID, row.State, row.Attempts, row.MaxAttempts)
	default:
		out.Impact.Change = fmt.Sprintf("queue %s job %s again (%s after %d attempts)", row.Type, row.ID, row.State, row.Attempts)
	}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, nil, state)
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(cancel)
		return out, nil
	}
	if cancel && g == nil {
		return R{}, errNeedConfirmation(out.DisruptiveReasons)
	}
	var res apiv1.Job
	if err := send(ctx, c, http.MethodPost, "/api/v1/jobs/"+esc(in.JobID)+"/"+in.Action, 0, nil, &res); err != nil {
		return R{}, err
	}
	r := jobRow(res)
	out.Applied, out.Result = true, &r
	return out, nil
}

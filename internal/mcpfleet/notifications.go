package mcpfleet

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// In-app notifications and the SMTP test (card W4): GET
// /api/v1/notifications, POST /api/v1/notifications/read (both act on the
// credential owner's own inbox) and POST /api/v1/ops/test-email.

// NotificationListInput pages the caller's inbox.
type NotificationListInput struct {
	Unread bool   `json:"unread,omitempty" jsonschema:"only unread notifications"`
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// NotificationListOutput is a page of the inbox.
type NotificationListOutput struct {
	Items      []apiv1.Notification `json:"items"`
	Unread     int                  `json:"unread" jsonschema:"unread notifications in the whole inbox"`
	NextCursor string               `json:"next_cursor,omitempty"`
	HasMore    bool                 `json:"has_more"`
}

// NotificationReadInput marks notifications read.
type NotificationReadInput struct {
	IDs []string `json:"ids,omitempty" jsonschema:"notifications to mark read (ntf_...)"`
	All bool     `json:"all,omitempty" jsonschema:"mark every notification read (instead of ids)"`
}

// NotificationReadOutput confirms the change.
type NotificationReadOutput struct {
	Marked int  `json:"marked" jsonschema:"notifications named (all: 0)"`
	All    bool `json:"all"`
	Unread int  `json:"unread" jsonschema:"unread notifications left"`
}

// TestEmailInput takes no arguments.
type TestEmailInput struct{}

func (m *module) notifications(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_notifications", Title: "Notification inbox", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "List the credential owner's in-app notifications newest first (alerts and operations messages: kind, severity, " +
			"title, body, alert, subject, email delivery state, read) with the unread count. Paginated.",
		Schema: func(in *jsonschema.Schema) { mcpserver.PageSchema(in) },
	}, notificationList)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_notifications_mark_read", Title: "Mark notifications read", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Idempotent:  true,
		Description: "Mark notifications in the credential owner's inbox read: the listed ids, or all. Changes nothing else.",
		Schema: func(in *jsonschema.Schema) {
			n := 200
			in.Properties["ids"].MaxItems = &n
		},
	}, notificationRead)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_ops_test_email", Title: "Send a test email", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Description: "Queue a test email to the credential owner's own address through the configured SMTP relay (settings smtp.*) and " +
			"return the email job; follow it with eridian_job_get. failed_precondition: email is not configured.",
	}, func(ctx context.Context, c *mcpserver.Call, _ TestEmailInput) (JobRow, error) {
		var j apiv1.Job
		if err := send(ctx, c, http.MethodPost, "/api/v1/ops/test-email", 0, nil, &j); err != nil {
			return JobRow{}, err
		}
		return jobRow(j), nil
	})
}

func inbox(ctx context.Context, c *mcpserver.Call, q url.Values) (apiv1.NotificationInbox, error) {
	var in apiv1.NotificationInbox
	err := get(ctx, c, "/api/v1/notifications", q, &in)
	return in, err
}

func notificationList(ctx context.Context, c *mcpserver.Call, in NotificationListInput) (NotificationListOutput, error) {
	q := url.Values{}
	if in.Unread {
		q.Set("unread", "true")
	}
	if err := pageQuery(q, "before", in.Cursor, in.Limit); err != nil {
		return NotificationListOutput{}, err
	}
	p, err := inbox(ctx, c, q)
	if err != nil {
		return NotificationListOutput{}, err
	}
	out := NotificationListOutput{Items: nonNilSlice(p.Items), Unread: p.Unread, NextCursor: p.NextCursor, HasMore: p.NextCursor != ""}
	for i := range out.Items {
		out.Items[i].Body = redactText(out.Items[i].Body)
	}
	return out, nil
}

func notificationRead(ctx context.Context, c *mcpserver.Call, in NotificationReadInput) (NotificationReadOutput, error) {
	req := apiv1.NotificationRead{Schema: apiv1.SchemaNotificationRead, IDs: in.IDs, All: in.All}
	if err := req.Validate(); err != nil {
		return NotificationReadOutput{}, err
	}
	if err := send(ctx, c, http.MethodPost, "/api/v1/notifications/read", 0, req, nil); err != nil {
		return NotificationReadOutput{}, err
	}
	out := NotificationReadOutput{Marked: len(in.IDs), All: in.All}
	if p, err := inbox(ctx, c, url.Values{"limit": {strconv.Itoa(1)}}); err == nil {
		out.Unread = p.Unread
	}
	return out, nil
}

package mcpfleet

import (
	"context"
	"net/url"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

type EventsInput struct {
	Type        string `json:"type,omitempty" jsonschema:"Exact event type or prefix ending in a dot."`
	SubjectKind string `json:"subject_kind,omitempty"`
	SubjectID   string `json:"subject_id,omitempty" jsonschema:"Requires subject_kind."`
	User        string `json:"user,omitempty" jsonschema:"User ID. Events caused by or about this user."`
	Actor       string `json:"actor,omitempty" jsonschema:"Exact actor ID, filtered within each controller page. Follow next_cursor even for an empty page."`
	Order       string `json:"order,omitempty" jsonschema:"asc (default) or desc."`
	Before      string `json:"before,omitempty" jsonschema:"Exclusive upper event sequence."`
	After       string `json:"after,omitempty" jsonschema:"Exclusive lower event sequence."`
	Cursor      string `json:"cursor,omitempty"`
	Limit       int    `json:"limit,omitempty"`
}

type AuditEvent struct {
	TimelineEvent
	ID       string        `json:"id"`
	Seq      uint64        `json:"seq"`
	Source   apiv1.Source  `json:"source"`
	Subject  apiv1.Subject `json:"subject"`
	Revision uint64        `json:"revision,omitempty"`
}

func events(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_events", Title: "Audit events", Group: mcpserver.GroupFleet, Permissions: []string{"audit.read"}, ReadOnly: true,
		Description: "Read the audit log with redacted event data. Filter by type, subject, actor or user and exclusive sequence bounds. Keep filters and order when passing next_cursor as cursor.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			enum(in, "order", "asc", "desc")
			maxLen(in, 20, "before", "after")
			maxLen(in, 256, "type", "subject_kind", "subject_id", "actor", "user")
		},
	}, listEvents)
}

func listEvents(ctx context.Context, c *mcpserver.Call, in EventsInput) (mcpserver.Page[AuditEvent], error) {
	var out mcpserver.Page[AuditEvent]
	if in.SubjectID != "" && in.SubjectKind == "" {
		return out, apiv1.NewError(apiv1.CodeInvalidArgument, "subject_id requires subject_kind").WithField("subject_kind")
	}
	if err := optID(in.User, apiv1.PrefixUser, "user"); err != nil {
		return out, err
	}
	q := url.Values{}
	setIf(q, "type", in.Type)
	setIf(q, "subject_kind", in.SubjectKind)
	setIf(q, "subject_id", in.SubjectID)
	setIf(q, "user", in.User)
	setIf(q, "order", in.Order)
	setIf(q, "before", in.Before)
	setIf(q, "after", in.After)
	dir := "after"
	if in.Order == "desc" {
		dir = "before"
	}
	if err := pageQuery(q, dir, in.Cursor, in.Limit); err != nil {
		return out, err
	}
	var page apiv1.Page[apiv1.Event]
	if err := get(ctx, c, "/api/v1/events", q, &page); err != nil {
		return out, err
	}
	out.Items = make([]AuditEvent, 0, len(page.Items))
	for _, e := range page.Items {
		// The HTTP user filter also matches subjects. An exact actor
		// filter works across users, nodes and system actors.
		if in.Actor != "" && e.Actor.ID != in.Actor {
			continue
		}
		out.Items = append(out.Items, AuditEvent{ID: e.ID, Seq: e.Seq, Subject: e.Subject, Source: e.Source, Revision: e.Revision,
			TimelineEvent: TimelineEvent{Time: e.Time, Type: e.Type, Actor: e.Actor, Data: redactRaw(e.Data), Partial: e.Redacted}})
	}
	out.NextCursor, out.HasMore = page.NextCursor, page.NextCursor != ""
	return out, nil
}

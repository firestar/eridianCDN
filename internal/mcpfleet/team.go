package mcpfleet

import (
	"context"
	"net/url"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// The team, read-only: members with their effective permissions and the
// pending invitations. Inviting, changing and removing people stays with a
// signed-in owner (team.manage is never grantable to a credential).

const (
	permTeamRead = "team.read"
	// Each member's permissions are a request of their own.
	defaultTeamLimit = 25
	maxTeamLimit     = 50
)

// TeamInput pages the team or names one member.
type TeamInput struct {
	UserID string `json:"user_id,omitempty" jsonschema:"only this member (usr_...)"`
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty" jsonschema:"members per page (1-50, default 25)"`
}

// TeamMember is a member with what they may do.
type TeamMember struct {
	apiv1.User
	Permissions []apiv1.PermissionGrant `json:"permissions" jsonschema:"what the member may do now, everywhere (all) or for their customers"`
}

// TeamInvitationInfo is a pending invitation; its token is never shown.
type TeamInvitationInfo struct {
	ID          string          `json:"id"`
	Email       string          `json:"email"`
	DisplayName string          `json:"display_name,omitempty"`
	Role        apiv1.UserRole  `json:"role"`
	Scope       apiv1.UserScope `json:"scope"`
	CustomerIDs []string        `json:"customer_ids,omitempty"`
	CreatedBy   string          `json:"created_by"`
	CreatedAt   time.Time       `json:"created_at"`
	ExpiresAt   time.Time       `json:"expires_at"`
}

// TeamOutput is a page of members and, on the first page, the pending
// invitations.
type TeamOutput struct {
	Members     []TeamMember         `json:"members"`
	NextCursor  string               `json:"next_cursor,omitempty"`
	HasMore     bool                 `json:"has_more"`
	Invitations []TeamInvitationInfo `json:"invitations,omitempty" jsonschema:"pending invitations (first page without user_id)"`
}

func (m *module) team(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_team", Title: "Team members and invitations", Group: mcpserver.GroupFleet, Permissions: []string{permTeamRead}, ReadOnly: true,
		Description: "List the people with access to this controller: email, role, status, scope, customers, MFA, last activity and effective " +
			"permissions, plus pending invitations (never their tokens). Read-only: inviting, changing or removing people is done by a " +
			"signed-in owner in the console (Accounts); no credential can be granted that. Paginated.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			hi := float64(maxTeamLimit)
			in.Properties["limit"].Maximum = &hi
			maxLen(in, 64, "user_id")
		},
	}, team)
}

func team(ctx context.Context, c *mcpserver.Call, in TeamInput) (TeamOutput, error) {
	out := TeamOutput{Members: []TeamMember{}}
	add := func(u apiv1.User) error {
		var e apiv1.EffectivePermissions
		if err := get(ctx, c, "/api/v1/users/"+esc(u.ID)+"/permissions", nil, &e); err != nil {
			if notFound(err) {
				return nil // removed since the page was read
			}
			return err
		}
		out.Members = append(out.Members, TeamMember{User: u, Permissions: nonNilSlice(e.Granted)})
		return nil
	}
	if in.UserID != "" {
		if err := checkID(in.UserID, apiv1.PrefixUser, "user_id"); err != nil {
			return out, err
		}
		if in.Cursor != "" || in.Limit != 0 {
			return out, apiv1.NewError(apiv1.CodeInvalidArgument, "user_id shows one member; omit cursor and limit").WithField("user_id")
		}
		var u apiv1.User
		if err := get(ctx, c, "/api/v1/users/"+esc(in.UserID), nil, &u); err != nil {
			return out, err
		}
		return out, add(u)
	}
	limit := in.Limit
	if limit == 0 {
		limit = defaultTeamLimit
	}
	if limit > maxTeamLimit {
		return out, apiv1.Errorf(apiv1.CodeInvalidArgument, "limit must be 1-%d", maxTeamLimit).WithField("limit")
	}
	q := url.Values{}
	if err := pageQuery(q, "after", in.Cursor, limit); err != nil {
		return out, err
	}
	var p apiv1.Page[apiv1.User]
	if err := get(ctx, c, "/api/v1/users", q, &p); err != nil {
		return out, err
	}
	for _, u := range p.Items {
		if err := add(u); err != nil {
			return out, err
		}
	}
	out.NextCursor, out.HasMore = p.NextCursor, p.NextCursor != ""
	if in.Cursor != "" {
		return out, nil
	}
	var ip apiv1.Page[apiv1.TeamInvitation]
	if err := get(ctx, c, "/api/v1/team/invitations", nil, &ip); err != nil {
		return out, err
	}
	for _, i := range ip.Items {
		if i.State == apiv1.TeamInvitePending {
			out.Invitations = append(out.Invitations, TeamInvitationInfo{ID: i.ID, Email: i.Email, DisplayName: i.DisplayName, Role: i.Role,
				Scope: i.Scope, CustomerIDs: i.CustomerIDs, CreatedBy: i.CreatedBy, CreatedAt: i.CreatedAt, ExpiresAt: i.ExpiresAt})
		}
	}
	return out, nil
}

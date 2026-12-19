package mcpserver

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
)

const coreInstructions = `Eridian is self-hosted file replication and CDN management. These tools act on one Eridian controller as the owner of the configured API credential, limited to the permissions that credential holds now.
Start with eridian_status (connectivity, versions, credential state) or eridian_identity (who you act as and what you may do). eridian_discover lists every tool, including ones hidden because this credential lacks a permission, and says which permission each needs.
Errors come back as JSON {"error":{"code","message","field","details","retryable","hint"},"audit":{...}}: branch on code, follow hint, and do not retry unauthenticated or permission_denied. Never ask the user to paste an API credential into the chat; it is configured only in the MCP server's environment.`

// Core registers eridian_identity, eridian_status and eridian_discover.
// NewRegistry adds it first.
func Core(r *Registry) {
	Register(r, ToolSpec{
		Name: "eridian_identity", Title: "Who am I", Group: GroupCore, ReadOnly: true, Anonymous: true,
		Description: "Show the API credential this server acts with and its owner: credential ID, name, state and expiry, " +
			"the owner's role and customer scope, and the effective permissions (stored grants intersected with what the owner may do now). " +
			"Re-reads them from the controller, so tool lists follow role or grant changes. Never returns the secret.",
	}, identityTool)
	Register(r, ToolSpec{
		Name: "eridian_status", Title: "Connection status", Group: GroupCore, ReadOnly: true, Anonymous: true,
		Description: "Check the MCP server and its controller: this server's version and transport, the controller URL, TLS, " +
			"reachability, latency, version and API compatibility, health, and whether the API credential is configured, valid and when it expires. " +
			"Works even when the credential is missing or rejected, and says how to fix it.",
	}, statusTool)
	Register(r, ToolSpec{
		Name: "eridian_discover", Title: "Discover tools", Group: GroupCore, ReadOnly: true, Anonymous: true,
		Description: "List every Eridian tool with its group, required permissions, whether it changes anything, and whether this credential may use it now " +
			"(tools it may not use are hidden from the tool list; this explains why). Paginated: pass next_cursor back as cursor.",
		Schema: func(in *jsonschema.Schema) {
			PageSchema(in)
			in.Properties["group"].Enum = []any{GroupCore, GroupGuide, GroupFleet, GroupDelivery}
		},
	}, discoverTool)
}

// CredentialView is a credential without its secret.
type CredentialView struct {
	ID                   string     `json:"id"`
	Name                 string     `json:"name"`
	Hint                 string     `json:"hint" jsonschema:"last 4 characters of the secret, to tell credentials apart"`
	State                string     `json:"state"`
	ExpiresAt            time.Time  `json:"expires_at"`
	ExpiresInDays        int        `json:"expires_in_days"`
	Grants               []string   `json:"grants"`
	EffectivePermissions []string   `json:"effective_permissions"`
	LastUsedAt           *time.Time `json:"last_used_at,omitempty"`
}

// OwnerView is the credential's owner.
type OwnerView struct {
	ID          string   `json:"id"`
	Email       string   `json:"email"`
	DisplayName string   `json:"display_name"`
	Role        string   `json:"role"`
	Scope       string   `json:"scope" jsonschema:"infrastructure (whole cluster) or customers (only customer_ids)"`
	CustomerIDs []string `json:"customer_ids,omitempty"`
}

// IdentityOutput is eridian_identity's result.
type IdentityOutput struct {
	Credential CredentialView    `json:"credential"`
	Owner      OwnerView         `json:"owner"`
	Source     *CredentialSource `json:"source,omitempty"`
	Controller string            `json:"controller"`
	Warnings   []string          `json:"warnings,omitempty"`
}

func credentialView(id *apiv1.CredentialIdentity, now time.Time) CredentialView {
	c := id.Credential
	return CredentialView{ID: c.ID, Name: c.Name, Hint: c.Hint, State: string(c.State), ExpiresAt: c.ExpiresAt,
		ExpiresInDays: int(math.Floor(c.ExpiresAt.Sub(now).Hours() / 24)), Grants: nonNil(c.Permissions),
		EffectivePermissions: nonNil(c.EffectivePermissions), LastUsedAt: c.LastUsedAt}
}

func ownerView(u apiv1.User) OwnerView {
	return OwnerView{ID: u.ID, Email: u.Email, DisplayName: u.DisplayName, Role: string(u.Role),
		Scope: string(u.EffectiveScope()), CustomerIDs: u.CustomerIDs}
}

// expiryWarnDays: identity and status warn when a credential expires
// within this many days.
const expiryWarnDays = 14

func credentialWarnings(id *apiv1.CredentialIdentity, v CredentialView) []string {
	var w []string
	if v.ExpiresInDays < expiryWarnDays {
		w = append(w, "the credential expires soon; rotate it in the console (Accounts > API credentials) and update the MCP server's credential file")
	}
	if len(v.EffectivePermissions) < len(v.Grants) {
		w = append(w, "the owner no longer holds some granted permissions; they are not usable until the owner's role allows them again")
	}
	if len(v.EffectivePermissions) == 0 {
		w = append(w, "the credential holds no usable permission")
	}
	return w
}

func identityTool(ctx context.Context, c *Call, _ struct{}) (IdentityOutput, error) {
	id, err := c.session.Refresh(ctx)
	if err != nil {
		return IdentityOutput{}, err
	}
	if id == nil {
		return IdentityOutput{}, errNoCredential
	}
	now := c.session.opts.Now()
	v := credentialView(id, now)
	return IdentityOutput{Credential: v, Owner: ownerView(id.User), Source: c.session.opts.Source,
		Controller: c.Controller.Endpoint().URL, Warnings: credentialWarnings(id, v)}, nil
}

// ServerInfo describes this MCP server.
type ServerInfo struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Transport string `json:"transport"`
}

// ControllerStatus is the controller as seen from this server.
type ControllerStatus struct {
	Endpoint      Endpoint   `json:"endpoint"`
	Reachable     bool       `json:"reachable"`
	LatencyMS     int64      `json:"latency_ms,omitempty"`
	Version       string     `json:"version,omitempty"`
	APIVersion    string     `json:"api_version,omitempty"`
	APICompatible bool       `json:"api_compatible"`
	Health        string     `json:"health,omitempty" jsonschema:"ok, starting or stopping; unknown when /healthz is not reachable through this URL"`
	Error         *ErrorInfo `json:"error,omitempty"`
}

// CredentialStatus says whether the credential works.
type CredentialStatus struct {
	Configured           bool              `json:"configured"`
	Source               *CredentialSource `json:"source,omitempty"`
	Valid                bool              `json:"valid"`
	ID                   string            `json:"id,omitempty"`
	State                string            `json:"state,omitempty"`
	ExpiresAt            *time.Time        `json:"expires_at,omitempty"`
	ExpiresInDays        *int              `json:"expires_in_days,omitempty"`
	EffectivePermissions []string          `json:"effective_permissions,omitempty"`
	Warnings             []string          `json:"warnings,omitempty"`
	Error                *ErrorInfo        `json:"error,omitempty"`
}

// StatusOutput is eridian_status's result.
type StatusOutput struct {
	Server     ServerInfo       `json:"server"`
	Controller ControllerStatus `json:"controller"`
	Credential CredentialStatus `json:"credential"`
	Tools      ToolCounts       `json:"tools"`
}

// ToolCounts summarizes discovery.
type ToolCounts struct {
	Total     int `json:"total"`
	Available int `json:"available"`
}

func statusTool(ctx context.Context, c *Call, _ struct{}) (StatusOutput, error) {
	s := c.session
	bi := buildinfo.Get()
	out := StatusOutput{Server: ServerInfo{Name: ServerName, Version: bi.Version, Commit: bi.Commit, Transport: s.opts.Transport}}
	out.Controller.Endpoint = c.Controller.Endpoint()

	start := s.opts.Now()
	var ver apiv1.VersionInfo
	if err := c.Controller.Call(ctx, Request{Path: "/api/v1/version", Anonymous: true}, &ver); err != nil {
		e := toErrorInfo(err)
		out.Controller.Error = &e
	} else {
		out.Controller.Reachable = true
		out.Controller.LatencyMS = s.opts.Now().Sub(start).Milliseconds()
		out.Controller.Version, out.Controller.APIVersion = ver.Version, ver.APIVersion
		out.Controller.APICompatible = ver.APIVersion == apiv1.APIVersion
		var h apiv1.Health
		if err := c.Controller.Call(ctx, Request{Path: "/healthz", Anonymous: true}, &h); err == nil && h.Status != "" {
			out.Controller.Health = h.Status
		} else {
			out.Controller.Health = "unknown"
		}
	}

	cs := &out.Credential
	cs.Source = s.opts.Source
	cs.Configured = s.opts.SetupError == nil || !IsCode(s.opts.SetupError, apiv1.CodeUnauthenticated)
	var (
		id  *apiv1.CredentialIdentity
		err error
	)
	if out.Controller.Reachable || s.opts.SetupError != nil {
		id, err = s.Refresh(ctx)
	} else {
		id, err = s.Identity()
		if err == nil && id == nil {
			err = apiv1.NewError(apiv1.CodeUnavailable, "the credential was not checked: the controller is unreachable")
		}
	}
	if err != nil {
		e := toErrorInfo(err)
		cs.Error = &e
	}
	if id != nil {
		v := credentialView(id, s.opts.Now())
		cs.Valid = err == nil
		cs.ID, cs.State, cs.ExpiresAt, cs.ExpiresInDays = v.ID, v.State, &v.ExpiresAt, &v.ExpiresInDays
		cs.EffectivePermissions = v.EffectivePermissions
		cs.Warnings = credentialWarnings(id, v)
	}
	tools := s.reg.Tools(id)
	out.Tools.Total = len(tools)
	for _, t := range tools {
		if t.Available {
			out.Tools.Available++
		}
	}
	return out, nil
}

// DiscoverInput filters eridian_discover.
type DiscoverInput struct {
	Group         string `json:"group,omitempty" jsonschema:"only tools of this group"`
	AvailableOnly bool   `json:"available_only,omitempty" jsonschema:"only tools this credential may use now"`
	Cursor        string `json:"cursor,omitempty"`
	Limit         int    `json:"limit,omitempty"`
}

// DiscoverOutput is a page of tools plus what the credential holds.
type DiscoverOutput struct {
	Items       []ToolInfo `json:"items"`
	NextCursor  string     `json:"next_cursor,omitempty"`
	HasMore     bool       `json:"has_more"`
	Total       int        `json:"total" jsonschema:"tools matching the filter, across all pages"`
	Available   int        `json:"available" jsonschema:"of those, usable by this credential now"`
	Permissions []string   `json:"permissions" jsonschema:"effective permissions of this credential (empty without a valid credential)"`
	Resources   int        `json:"resources" jsonschema:"resources and resource templates readable now"`
}

func discoverTool(_ context.Context, c *Call, in DiscoverInput) (DiscoverOutput, error) {
	var match []ToolInfo
	for _, t := range c.session.reg.Tools(c.Identity) {
		if (in.Group == "" || t.Group == in.Group) && (!in.AvailableOnly || t.Available) {
			match = append(match, t)
		}
	}
	p, err := PaginateSlice(match, in.Cursor, in.Limit)
	if err != nil {
		return DiscoverOutput{}, err
	}
	out := DiscoverOutput{Items: p.Items, NextCursor: p.NextCursor, HasMore: p.HasMore, Total: len(match), Permissions: []string{}}
	for _, t := range match {
		if t.Available {
			out.Available++
		}
	}
	if c.Identity != nil {
		out.Permissions = slices.Clone(c.Identity.Credential.EffectivePermissions)
	}
	for _, rs := range c.session.reg.resources {
		if ok, _ := allowed(rs.Anonymous, rs.Permissions, c.Identity); ok {
			out.Resources++
		}
	}
	return out, nil
}

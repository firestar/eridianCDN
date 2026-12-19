package v1

import (
	"time"
	"unicode/utf8"
)

// Remote MCP (card MCP5): the controller serves the MCP tools over
// Streamable HTTP at <public_url>/mcp and is its own OAuth 2.1
// authorization server. A user approves an MCP client in the console
// (consent page /oauth/authorize); the approval becomes an MCP grant whose
// scopes are permission names (the same set API credentials may carry).
// Every request is bounded by the grant's scopes ∩ what the user may do
// at that moment.

// ID prefixes of remote MCP objects.
const (
	// PrefixMCPGrant identifies an approved MCP client authorization
	// (mcpg_...). It is the access token's jti and the audit via_id.
	PrefixMCPGrant = "mcpg"
	// PrefixMCPClient identifies a dynamically registered OAuth client
	// (mcpc_...). Pre-registered clients use the IDs in the config file.
	PrefixMCPClient = "mcpc"
)

// ResourceMCPGrant is the audit subject of grant events; grants are not
// versioned resources.
const ResourceMCPGrant ResourceKind = "mcp_grant"

// ResourceMCPClient is the audit subject of client registration events.
const ResourceMCPClient ResourceKind = "mcp_client"

// MaxMCPGrants bounds a user's active MCP authorizations.
const MaxMCPGrants = 25

// MCPClientKind says how an OAuth client became known.
type MCPClientKind string

const (
	// MCPClientRegistered: dynamic client registration (RFC 7591). The
	// name and redirect URIs are self-declared by the client.
	MCPClientRegistered MCPClientKind = "registered"
	// MCPClientConfigured: listed by the operator in controller.mcp.clients.
	MCPClientConfigured MCPClientKind = "configured"
)

// OAuthAuthorizationRequest carries the OAuth authorization request
// parameters from the consent page to the controller (the query string of
// /oauth/authorize, as received).
type OAuthAuthorizationRequest struct {
	Schema              string `json:"schema"`
	ResponseType        string `json:"response_type"`
	ClientID            string `json:"client_id"`
	RedirectURI         string `json:"redirect_uri"`
	Scope               string `json:"scope,omitempty"`
	State               string `json:"state,omitempty"`
	CodeChallenge       string `json:"code_challenge"`
	CodeChallengeMethod string `json:"code_challenge_method"`
	Resource            string `json:"resource,omitempty"`
}

// maxOAuthParam bounds each OAuth request parameter.
const maxOAuthParam = 2048

// Validate checks sizes only; the controller checks meaning.
func (r *OAuthAuthorizationRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaOAuthAuthorizationRequest); err != nil {
		return err
	}
	for f, v := range map[string]string{"response_type": r.ResponseType, "client_id": r.ClientID, "redirect_uri": r.RedirectURI,
		"scope": r.Scope, "state": r.State, "code_challenge": r.CodeChallenge, "code_challenge_method": r.CodeChallengeMethod,
		"resource": r.Resource} {
		if len(v) > maxOAuthParam || !utf8.ValidString(v) {
			return Errorf(CodeInvalidArgument, "%s is too long or not UTF-8", f).WithField(f)
		}
	}
	return nil
}

// OAuthScopeChoice is one scope on the consent page.
type OAuthScopeChoice struct {
	Name string `json:"name"`
	// Requested: the client asked for it (or it is a default when the
	// client asked for none).
	Requested bool `json:"requested"`
	// Held: the signed-in user holds it now; scopes the user lacks cannot
	// be approved.
	Held bool `json:"held"`
}

// OAuthClientInfo describes the client asking for access.
type OAuthClientInfo struct {
	ID   string        `json:"id"`
	Name string        `json:"name"`
	Kind MCPClientKind `json:"kind"`
	// RedirectURI is where the browser goes after the decision;
	// RedirectHost its host, shown prominently.
	RedirectURI  string `json:"redirect_uri"`
	RedirectHost string `json:"redirect_host"`
	// Loopback: the redirect goes to this computer (127.0.0.1, ::1,
	// localhost), which any local program could be listening on.
	Loopback bool `json:"loopback"`
}

// OAuthAuthorizationPrompt answers POST /api/v1/oauth/authorization/check:
// what the consent page shows. When the request is invalid but its client
// and redirect URI are known, ErrorRedirect sends the browser back to the
// client with an OAuth error instead (the page offers it); when even those
// are unknown the call fails and nothing redirects.
type OAuthAuthorizationPrompt struct {
	Schema        string             `json:"schema"`
	Client        OAuthClientInfo    `json:"client"`
	Resource      string             `json:"resource"`
	Scopes        []OAuthScopeChoice `json:"scopes"`
	User          User               `json:"user"`
	ErrorRedirect string             `json:"error_redirect,omitempty"`
	ErrorMessage  string             `json:"error_message,omitempty"`
}

// OAuthAuthorizationDecision is the body of POST
// /api/v1/oauth/authorization: the user's answer to the request. Scopes
// (approve only) narrow what is granted; empty means every requested scope
// the user holds.
type OAuthAuthorizationDecision struct {
	Schema  string                    `json:"schema"`
	Request OAuthAuthorizationRequest `json:"request"`
	Approve bool                      `json:"approve"`
	Scopes  []string                  `json:"scopes,omitempty"`
}

// Validate checks the decision's shape.
func (d *OAuthAuthorizationDecision) Validate() error {
	if err := CheckSchema(d.Schema, SchemaOAuthAuthorizationDecision); err != nil {
		return err
	}
	d.Request.Schema = SchemaOAuthAuthorizationRequest
	if err := d.Request.Validate(); err != nil {
		return err
	}
	if len(d.Scopes) > 64 {
		return NewError(CodeInvalidArgument, "too many scopes").WithField("scopes")
	}
	return nil
}

// OAuthAuthorizationResult answers the decision: the browser navigates to
// RedirectTo (the client's redirect URI with code or error, state and iss).
type OAuthAuthorizationResult struct {
	Schema     string `json:"schema"`
	RedirectTo string `json:"redirect_to"`
}

// MCPGrantState is derived from expiry and revocation.
type MCPGrantState string

const (
	MCPGrantActive  MCPGrantState = "active"
	MCPGrantExpired MCPGrantState = "expired"
	MCPGrantRevoked MCPGrantState = "revoked"
)

// MCPGrant describes an approved MCP client (GET /api/v1/me/mcp-grants).
// It never carries tokens.
type MCPGrant struct {
	Schema     string        `json:"schema"`
	ID         string        `json:"id"`
	UserID     string        `json:"user_id"`
	ClientID   string        `json:"client_id"`
	ClientName string        `json:"client_name"`
	ClientKind MCPClientKind `json:"client_kind"`
	// RedirectHost is where the approval was sent.
	RedirectHost string `json:"redirect_host"`
	// Scopes are the approved scopes; EffectiveScopes those a request
	// made now would hold (scopes ∩ the user's current permissions).
	Scopes          []string      `json:"scopes"`
	EffectiveScopes []string      `json:"effective_scopes"`
	State           MCPGrantState `json:"state"`
	CreatedAt       time.Time     `json:"created_at"`
	// ExpiresAt: the refresh token stops working then unless used before
	// (each refresh extends it).
	ExpiresAt    time.Time  `json:"expires_at"`
	LastUsedAt   *time.Time `json:"last_used_at,omitempty"`
	LastUsedIP   string     `json:"last_used_ip,omitempty"`
	RevokedAt    *time.Time `json:"revoked_at,omitempty"`
	RevokeReason string     `json:"revoke_reason,omitempty"`
}

// Validate checks MCPGrant invariants.
func (g *MCPGrant) Validate() error {
	if err := CheckSchema(g.Schema, SchemaMCPGrant); err != nil {
		return err
	}
	if err := ValidateID(g.ID, PrefixMCPGrant); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(g.UserID, PrefixUser); err != nil {
		return err.(*Error).WithField("user_id")
	}
	switch g.State {
	case MCPGrantActive, MCPGrantExpired, MCPGrantRevoked:
	default:
		return Errorf(CodeInvalidArgument, "unknown grant state %q", g.State).WithField("state")
	}
	switch g.ClientKind {
	case MCPClientRegistered, MCPClientConfigured:
	default:
		return Errorf(CodeInvalidArgument, "unknown client kind %q", g.ClientKind).WithField("client_kind")
	}
	return nil
}

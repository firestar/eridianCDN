package auth

import (
	"context"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Delegated principals (card MCP5): the remote MCP endpoint acts for a
// user through an OAuth grant. It never forwards the access token it
// received (no token passthrough); instead it calls the API handler in
// process with a Principal attached to the request context. Such a
// principal behaves exactly like an API credential: effective permissions
// are the grant's scopes ∩ what the user may do now (Require,
// CheckCustomer, RequireInfrastructure), and credentialExcluded routes
// (sessions, account, credentials, setup, OAuth consent) are refused.

// Credential kinds, recorded as "via" on access.denied events.
const (
	viaAPICredential = "api_credential"
	// ViaMCPGrant marks principals acting through a remote MCP OAuth grant.
	ViaMCPGrant = "mcp_grant"
)

type delegatedKey struct{}

// WithDelegated attaches a delegated principal to ctx. Only in-process
// callers can do this (context values never come from the network); Protect
// then admits the request as p without reading any header.
func WithDelegated(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, delegatedKey{}, p)
}

func delegatedFrom(ctx context.Context) (*Principal, bool) {
	p, ok := ctx.Value(delegatedKey{}).(*Principal)
	return p, ok && p != nil && p.cred != nil
}

// DelegatedPrincipal resolves the user behind an OAuth grant as of now.
// Disabled or removed users are unauthenticated. grantID identifies the
// grant in audit records; scopes are the grant's permission scopes (only
// grantable permissions count).
func (s *Service) DelegatedPrincipal(ctx context.Context, userID, grantID string, scopes []string) (*Principal, error) {
	st, err := s.Store()
	if err != nil {
		return nil, err
	}
	var user apiv1.User
	err = st.View(ctx, func(r *store.ReadTx) error {
		var err error
		user, _, err = loadUser(r, userID)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return errBadGrant
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if user.Status != apiv1.UserActive {
		return nil, errBadGrant
	}
	grants := grantSet(scopes)
	sess := apiv1.Session{Schema: apiv1.SchemaSession, User: user, Permissions: credentialEffective(user, grants)}
	return &Principal{User: user, Session: sess, cred: &credential{id: grantID, grants: grants, kind: ViaMCPGrant}}, nil
}

var errBadGrant = apiv1.NewError(apiv1.CodeUnauthenticated, "the MCP authorization is no longer valid (the account is disabled or removed)")

// EffectiveScopes lists the scopes of a grant u may use now: scopes ∩
// Allowed(u), in AllPermissions order.
func EffectiveScopes(u apiv1.User, scopes []string) []string {
	if u.Status != apiv1.UserActive {
		return []string{}
	}
	return credentialEffective(u, grantSet(scopes))
}

// DefaultGrants lists the read-only permissions a new credential or MCP
// authorization gets when none are requested.
func DefaultGrants() []string {
	out := make([]string, 0, len(readOnlyGrants))
	for _, p := range readOnlyGrants {
		out = append(out, string(p))
	}
	return out
}

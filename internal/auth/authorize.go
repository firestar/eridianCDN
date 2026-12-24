package auth

import (
	"context"
	"maps"
	"net/http"
	"slices"

	apiv1 "eridian/api/v1"
)

// Permission is an action checked before an API handler runs. Feature cards
// add permissions here and grant them to roles.
//
// Effective permission = role grant ∧ active status ∧ scope. Users with
// infrastructure scope hold their role's grants everywhere. Users with
// customers scope hold only the customer-scopable grants (scopable), and
// only for their customers and what those customers own; handlers check
// that with CheckCustomer / Scope.
type Permission string

const (
	PermAuditRead   Permission = "audit.read"   // read the event/audit log
	PermTeamRead    Permission = "team.read"    // list team members and invitations
	PermTeamManage  Permission = "team.manage"  // invite and manage users
	PermClusterRead Permission = "cluster.read" // read cluster configuration and state
	PermClusterEdit Permission = "cluster.edit" // change nodes, shares, sites, groups
	// PermCustomerRead / PermCustomerEdit read and change customers, their
	// quotas and suspension (card 19). Customer-scopable.
	PermCustomerRead Permission = "customer.read"
	PermCustomerEdit Permission = "customer.edit"
	// PermCustomerManage creates and deletes customers and changes their
	// domain/share ownership and quota.
	PermCustomerManage Permission = "customer.manage"
	// PermServiceRead / PermServiceEdit read and change published services
	// (card 11). Customer-scopable: a customer-scoped user reaches only
	// services its customers own.
	PermServiceRead Permission = "service.read"
	PermServiceEdit Permission = "service.edit"
	// PermSetupManage runs the first-install wizard (card 14). No role is
	// granted it, so only owners hold it.
	PermSetupManage Permission = "setup.manage"
	// PermCredentialSecretWrite lets an API credential (or remote MCP
	// grant) stand in for re-authentication when it writes secret material:
	// stored-credential create/rotate/test, credential imports and
	// trust/secret settings keys (card "ST4 gap: MCP create/rotate").
	// Browser sessions still confirm with a fresh password (+MFA); the
	// step-up for bearer callers happened when the owner issued the
	// credential with this grant (password + MFA). Never a default grant.
	PermCredentialSecretWrite Permission = "credentials.secret_write"
	// PermShareContentRead downloads the contents of share files (contract
	// v46). Seeing which files exist takes cluster.read; reading them is
	// separate so that a credential or MCP client made to watch the cluster
	// cannot also read its data. Owners and operators hold it (they can
	// already publish or re-place any share); viewers do not. Never a
	// default grant of a credential.
	PermShareContentRead Permission = "share_content.read"
	// PermServiceLogRead reads access logs of edges (contract v47). They
	// hold personal data (addresses), so it is separate from service.read:
	// owners and operators hold it, viewers do not, and it is never a
	// default grant of a credential. Customer-scopable: a customer's
	// operator reads the logs of its own services only.
	PermServiceLogRead Permission = "service_log.read"
	// PermDNSRead / PermDNSEdit read and change DNS domains, their record
	// sets and nameservers (contract v48). Owners and operators hold both,
	// viewers dns.read. Not customer-scopable; API credentials and MCP
	// grants treat them like cluster.read / cluster.edit.
	PermDNSRead Permission = "dns.read"
	PermDNSEdit Permission = "dns.edit"
)

// AllPermissions lists every permission, for effective-permission reports.
var AllPermissions = []Permission{
	PermAuditRead, PermTeamRead, PermTeamManage, PermClusterRead, PermClusterEdit,
	PermCustomerRead, PermCustomerEdit, PermCustomerManage, PermServiceRead, PermServiceEdit,
	PermSetupManage, PermCredentialSecretWrite, PermShareContentRead, PermServiceLogRead,
	PermDNSRead, PermDNSEdit,
}

// rolePermissions grants permissions to non-owner roles. Owners hold every
// permission, including ones added later.
var rolePermissions = map[apiv1.UserRole]map[Permission]bool{
	apiv1.UserOperator: {
		PermAuditRead: true, PermTeamRead: true, PermClusterRead: true, PermClusterEdit: true,
		PermCustomerRead: true, PermCustomerEdit: true, PermCustomerManage: true,
		PermServiceRead: true, PermServiceEdit: true, PermCredentialSecretWrite: true,
		PermShareContentRead: true, PermServiceLogRead: true, PermDNSRead: true, PermDNSEdit: true,
	},
	apiv1.UserViewer: {
		PermAuditRead: true, PermTeamRead: true, PermClusterRead: true,
		PermCustomerRead: true, PermServiceRead: true, PermDNSRead: true,
	},
}

// scopable permissions survive a customers scope (limited to the scope).
var scopable = map[Permission]bool{
	PermCustomerRead: true, PermCustomerEdit: true, PermServiceRead: true, PermServiceEdit: true, PermServiceLogRead: true,
}

func roleGrants(u apiv1.User, p Permission) bool {
	return u.Role == apiv1.UserOwner || rolePermissions[u.Role][p]
}

// Allowed reports whether u may perform p at all (for at least part of its
// scope). Disabled users may do nothing.
func Allowed(u apiv1.User, p Permission) bool {
	if u.Status != apiv1.UserActive || !roleGrants(u, p) {
		return false
	}
	return u.EffectiveScope() == apiv1.ScopeInfrastructure || scopable[p]
}

// AllowedCustomer reports whether u may perform p on customer id (or on
// something it owns). id "" means unowned, which needs infrastructure
// scope.
func AllowedCustomer(u apiv1.User, p Permission, id string) bool {
	return Allowed(u, p) && ScopeOf(u).Has(id)
}

// Scope is the set of customers a user's grants reach.
type Scope struct {
	all bool
	ids []string // sorted
}

// ScopeOf returns u's customer reach.
func ScopeOf(u apiv1.User) Scope {
	if u.EffectiveScope() == apiv1.ScopeInfrastructure {
		return Scope{all: true}
	}
	ids := slices.Clone(u.CustomerIDs)
	slices.Sort(ids)
	return Scope{ids: ids}
}

// All reports infrastructure scope: every customer and unowned resources.
func (s Scope) All() bool { return s.all }

// Has reports whether customer id is in scope ("" = unowned: only All).
func (s Scope) Has(id string) bool {
	if s.all {
		return true
	}
	_, ok := slices.BinarySearch(s.ids, id)
	return id != "" && ok
}

// CustomerIDs returns the scoped customer IDs in order (nil for All).
func (s Scope) CustomerIDs() []string { return slices.Clone(s.ids) }

// PermissionNames lists u's effective permissions (any scope), sorted as
// AllPermissions.
func PermissionNames(u apiv1.User) []string {
	var out []string
	for _, p := range AllPermissions {
		if Allowed(u, p) {
			out = append(out, string(p))
		}
	}
	return out
}

// Effective reports u's effective permissions.
func Effective(u apiv1.User) apiv1.EffectivePermissions {
	scope := u.EffectiveScope()
	e := apiv1.EffectivePermissions{
		Schema: apiv1.SchemaEffectivePermissions, UserID: u.ID, Role: u.Role, Status: u.Status, Scope: scope,
		Granted: []apiv1.PermissionGrant{}, Denied: []string{},
	}
	if scope == apiv1.ScopeCustomers {
		e.CustomerIDs = ScopeOf(u).CustomerIDs()
	}
	for _, p := range AllPermissions {
		if !Allowed(u, p) {
			e.Denied = append(e.Denied, string(p))
			continue
		}
		s := apiv1.UserScope("all")
		if scope == apiv1.ScopeCustomers {
			s = apiv1.ScopeCustomers
		}
		e.Granted = append(e.Granted, apiv1.PermissionGrant{Permission: string(p), Scope: s})
	}
	return e
}

// ScopeFrom returns the request principal's customer reach (empty when
// there is no principal).
func ScopeFrom(ctx context.Context) Scope {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return Scope{}
	}
	return ScopeOf(p.User)
}

// HideCustomerID returns err without its detail customer_id when the caller
// of ctx has no access to that customer: a customer-scoped user learns that
// a domain is taken, not by whom. A call without a principal is the
// controller itself and sees everything.
func HideCustomerID(ctx context.Context, err error) error {
	e, ok := err.(*apiv1.Error)
	if !ok || e.Details["customer_id"] == "" {
		return err
	}
	if _, ok := PrincipalFrom(ctx); !ok || ScopeFrom(ctx).Has(e.Details["customer_id"]) {
		return err
	}
	c := *e
	c.Details = maps.Clone(e.Details)
	delete(c.Details, "customer_id")
	return &c
}

// CheckCustomer returns nil when the request's principal may perform perm
// on customer id (or a resource it owns; "" = unowned). Otherwise it
// audits access.denied and returns not_found for kind/resourceID, so a
// scoped user cannot probe for resources outside its scope.
func (s *Service) CheckCustomer(r *http.Request, perm Permission, id string, kind apiv1.ResourceKind, resourceID string) error {
	p, ok := PrincipalFrom(r.Context())
	if !ok {
		return errNoSession
	}
	if p.allowed(perm) && ScopeOf(p.User).Has(id) {
		return nil
	}
	s.audit(r.Context(), event("access.denied", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceUser, ID: p.User.ID},
		denyData(r, p, map[string]any{"permission": string(perm), "reason": "out_of_scope", "kind": string(kind),
			"resource_id": truncate(resourceID, 128)})))
	return apiv1.Errorf(apiv1.CodeNotFound, "%s %s not found", kind, resourceID).
		WithDetail("kind", string(kind)).WithDetail("resource_id", resourceID)
}

// RequireInfrastructure returns permission_denied unless the principal holds
// perm with infrastructure scope (e.g. customer-scoped users changing a
// customer's ownership).
func (s *Service) RequireInfrastructure(r *http.Request, perm Permission, what string) error {
	p, ok := PrincipalFrom(r.Context())
	if !ok {
		return errNoSession
	}
	if p.allowed(perm) && ScopeOf(p.User).All() {
		return nil
	}
	s.audit(r.Context(), event("access.denied", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceUser, ID: p.User.ID},
		denyData(r, p, map[string]any{"permission": string(perm), "reason": "needs_infrastructure_scope"})))
	return apiv1.Errorf(apiv1.CodePermissionDenied, "%s needs %s with infrastructure scope", what, perm).
		WithDetail("permission", string(perm))
}

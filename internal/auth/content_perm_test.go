package auth

import (
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestShareContentPermission (contract v46): reading file contents is held
// by owners and operators of the whole installation, grantable, and never
// part of a default grant.
func TestShareContentPermission(t *testing.T) {
	user := func(r apiv1.UserRole, customers ...string) apiv1.User {
		u := apiv1.User{Role: r, Status: apiv1.UserActive, Scope: apiv1.ScopeInfrastructure}
		if len(customers) > 0 {
			u.Scope, u.CustomerIDs = apiv1.ScopeCustomers, customers
		}
		return u
	}
	for _, c := range []struct {
		u    apiv1.User
		want bool
	}{
		{user(apiv1.UserOwner), true}, {user(apiv1.UserOperator), true}, {user(apiv1.UserViewer), false},
		{user(apiv1.UserOperator, "cust_1"), false}, {apiv1.User{Role: apiv1.UserOwner, Status: apiv1.UserDisabled}, false},
	} {
		if got := Allowed(c.u, PermShareContentRead); got != c.want {
			t.Errorf("%s scope %s: %v, want %v", c.u.Role, c.u.Scope, got, c.want)
		}
	}
	name := string(PermShareContentRead)
	if !slices.Contains(GrantablePermissions(), name) || slices.Contains(DefaultGrants(), name) {
		t.Errorf("grantable %v, defaults %v", GrantablePermissions(), DefaultGrants())
	}
	if g, err := grantsFor(user(apiv1.UserOwner), nil); err != nil || slices.Contains(g, name) {
		t.Errorf("a new credential's default grants %v %v", g, err)
	}
	if _, err := grantsFor(user(apiv1.UserViewer), []string{name}); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Errorf("a viewer granted %s: %v", name, err)
	}
}

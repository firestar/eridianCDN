package auth

import (
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestServiceLogPermission (contract v47): access logs hold addresses, so
// reading them is a permission of its own: owners and operators, a
// customer's operator for that customer only, never viewers, never by
// default on a credential.
func TestServiceLogPermission(t *testing.T) {
	user := func(role apiv1.UserRole, customers ...string) apiv1.User {
		u := apiv1.User{Role: role, Status: apiv1.UserActive}
		if len(customers) > 0 {
			u.Scope, u.CustomerIDs = apiv1.ScopeCustomers, customers
		}
		return u
	}
	const a, b = "cust_a", "cust_b"
	for _, c := range []struct {
		what     string
		u        apiv1.User
		customer string
		want     bool
	}{
		{"owner", user(apiv1.UserOwner), "", true},
		{"operator", user(apiv1.UserOperator), a, true},
		{"viewer", user(apiv1.UserViewer), a, false},
		{"customer operator, own", user(apiv1.UserOperator, a), a, true},
		{"customer operator, other", user(apiv1.UserOperator, a), b, false},
		{"customer operator, unowned", user(apiv1.UserOperator, a), "", false},
		{"customer viewer", user(apiv1.UserViewer, a), a, false},
	} {
		if got := AllowedCustomer(c.u, PermServiceLogRead, c.customer); got != c.want {
			t.Errorf("%s: %v", c.what, got)
		}
	}
	name := string(PermServiceLogRead)
	if !slices.Contains(GrantablePermissions(), name) || slices.Contains(DefaultGrants(), name) {
		t.Error("service_log.read must be grantable to a credential and never a default")
	}
}

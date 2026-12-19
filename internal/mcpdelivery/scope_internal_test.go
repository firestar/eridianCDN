package mcpdelivery

import (
	"errors"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

func callAs(scope apiv1.UserScope, role apiv1.UserRole, perms ...string) *mcpserver.Call {
	return &mcpserver.Call{Identity: &apiv1.CredentialIdentity{
		User:       apiv1.User{Role: role, Scope: scope},
		Credential: apiv1.APICredential{EffectivePermissions: perms},
	}}
}

// TestRequireInfrastructure: the preview-time check mirrors the controller
// with distinct reasons for a scoped owner and a credential lacking perm.
func TestRequireInfrastructure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		call   *mcpserver.Call
		reason string // "" = allowed
	}{
		{"infrastructure with perm", callAs(apiv1.ScopeInfrastructure, apiv1.UserOperator, permCustomerManage), ""},
		{"owner with perm", callAs("", apiv1.UserOwner, "customer.read", permCustomerManage), ""},
		{"infrastructure lacking perm", callAs(apiv1.ScopeInfrastructure, apiv1.UserOwner, "customer.read", "customer.edit"), "missing_permission"},
		{"legacy empty scope lacking perm", callAs("", apiv1.UserOperator), "missing_permission"},
		{"customer scoped with perm", callAs(apiv1.ScopeCustomers, apiv1.UserOperator, permCustomerManage), "needs_infrastructure_scope"},
		{"customer scoped lacking perm", callAs(apiv1.ScopeCustomers, apiv1.UserOperator), "needs_infrastructure_scope"},
		{"no identity", &mcpserver.Call{}, "needs_infrastructure_scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := requireInfrastructure(tc.call, permCustomerManage, "lifting a customer's suspension")
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			var e *apiv1.Error
			if !errors.As(err, &e) || e.Code != apiv1.CodePermissionDenied {
				t.Fatalf("want permission_denied, got %v", err)
			}
			if e.Details["reason"] != tc.reason || e.Details["permission"] != permCustomerManage {
				t.Fatalf("details = %+v, want reason %s", e.Details, tc.reason)
			}
		})
	}
}

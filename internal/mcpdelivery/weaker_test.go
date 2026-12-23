package mcpdelivery_test

import (
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpdelivery"
)

// TestWeakerProtectionIsSaid: a change that lets more visitors in says so
// before it is confirmed, also when no setting goes; an allow list for
// everybody needs the user's agreement.
func TestWeakerProtectionIsSaid(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	sv := f.proxyService("private", "/", func(r *apiv1.ServiceRequest) {
		r.Access = &apiv1.AccessRules{AllowIPs: ids("10.0.0.0/8", "192.0.2.0/24")}
	})
	draft := func(allow ...string) map[string]any {
		t.Helper()
		var dv mcpdelivery.DraftView
		ed.call("eridian_delivery_draft_save", map[string]any{"service_id": sv.ID, "access": map[string]any{"allow_ips": allow}}, &dv)
		return map[string]any{"draft_id": dv.Draft.ID}
	}
	says := func(pv change, want string) {
		t.Helper()
		got := strings.Join(pv.Impact.Warnings, "\n")
		if strings.Contains(got, "weakens") != (want != "") || !strings.Contains(got, want) || len(pv.Impact.BecomesPublic) != 0 {
			t.Errorf("impact = %+v, want %q", pv.Impact, want)
		}
	}
	// Narrowing says nothing; rolling that back does.
	pub := draft("10.0.0.0/8")
	pv := ed.preview("eridian_delivery_publish", pub)
	says(pv, "")
	ed.confirm("eridian_delivery_publish", pub, pv, nil)
	rb := map[string]any{"service_id": sv.ID, "action": "rollback"}
	pv = ed.preview("eridian_delivery_rollout_action", rb)
	says(pv, "this change weakens the protection: access.allow_ips now also lets in 192.0.2.0/24")
	ed.confirm("eridian_delivery_rollout_action", rb, pv, nil)

	says(ed.preview("eridian_delivery_publish", draft("10.0.0.0/8", "192.0.2.0/24", "198.51.100.0/24")),
		"this change weakens the protection: access.allow_ips now also lets in 198.51.100.0/24")
	e := ed.fail("eridian_delivery_publish", draft("0.0.0.0/1", "128.0.0.0/1"))
	reason(t, e, apiv1.CodeFailedPrecondition, "unprotect")
	if !strings.Contains(e.Message, "opens from every address: access.allow_ips now covers all of them") {
		t.Errorf("message %q", e.Message)
	}
	var dv mcpdelivery.DraftView
	ed.call("eridian_delivery_draft_save", map[string]any{"service_id": sv.ID, "access": map[string]any{"allow_ips": ids("10.0.0.0/8"), "deny_countries": ids("FR")}}, &dv)
	e = ed.fail("eridian_delivery_publish", map[string]any{"draft_id": dv.Draft.ID})
	reason(t, e, apiv1.CodeFailedPrecondition, "unprotect")
	if !strings.Contains(e.Message, "only lists exceptions") {
		t.Errorf("message %q", e.Message)
	}
}

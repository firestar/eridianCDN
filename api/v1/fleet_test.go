package v1

import (
	"strings"
	"testing"
)

func sampleFleetAction() *FleetAction {
	return &FleetAction{
		Schema: SchemaFleetAction, Action: FleetApprove, Reason: "rack 7 commissioned",
		Nodes: []FleetActionTarget{{ID: fixedID(PrefixNode, 1), Revision: 3, Fingerprint: "sha256:" + strings.Repeat("ab", 32)}},
	}
}

func sampleFleetResult() *FleetActionResult {
	return &FleetActionResult{
		Schema: SchemaFleetActionResult, Action: FleetDecommission, Succeeded: 1, Failed: 1,
		Items: []FleetActionItem{
			{ID: fixedID(PrefixNode, 1), OK: true, Changed: true, Revision: 4, Detail: "removed 2 share memberships"},
			{ID: fixedID(PrefixNode, 2), Error: NewError(CodeFailedPrecondition, "node delivery is active; drain and hold it before decommissioning").
				WithDetail("delivery", "active")},
		},
	}
}

func TestFleetGolden(t *testing.T) {
	checkGolden(t, "fleet_action.json", SchemaFleetAction, sampleFleetAction(), func() any { return &FleetAction{} })
	// Result documents have no Validate; pin the encoding only.
	checkGolden(t, "fleet_action_result.json", SchemaFleetActionResult, sampleFleetResult(), func() any { return &FleetActionResult{} })
}

func TestFleetValidation(t *testing.T) {
	if err := sampleFleetAction().Validate(); err != nil {
		t.Fatal(err)
	}
	// Fingerprints are normalized like single approvals.
	a := sampleFleetAction()
	a.Nodes[0].Fingerprint = strings.ToUpper(strings.Repeat("ab", 32))
	if err := a.Validate(); err != nil {
		t.Fatalf("uppercase fingerprint: %v", err)
	}
	for name, mut := range map[string]func(a *FleetAction){
		"action":   func(a *FleetAction) { a.Action = "reboot" },
		"no nodes": func(a *FleetAction) { a.Nodes = nil },
		"no fp":    func(a *FleetAction) { a.Nodes[0].Fingerprint = "" },
		"rev":      func(a *FleetAction) { a.Nodes[0].Revision = 0 },
		"group":    func(a *FleetAction) { a.Action, a.GroupID = FleetAddGroup, fixedID(PrefixSite, 1) },
		"site":     func(a *FleetAction) { a.Action, a.SiteID = FleetSetSite, "site_bad" },
		"reason":   func(a *FleetAction) { a.Reason = strings.Repeat("x", 300) },
	} {
		a := sampleFleetAction()
		mut(a)
		if err := a.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	clear := sampleFleetAction()
	clear.Action, clear.Nodes[0].Fingerprint = FleetSetSite, ""
	if err := clear.Validate(); err != nil {
		t.Fatalf("set_site without site clears it: %v", err)
	}
	q := FleetQuery{SiteID: FleetSiteNone, Q: "sfo", Role: RoleEdge, OS: "windows"}
	if err := q.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []FleetQuery{{Q: strings.Repeat("q", 200)}, {Delivery: "gone"}, {Connectivity: "lost"}, {GroupID: "grp_x"}, {ShareID: "x"}} {
		if err := bad.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("%+v accepted", bad)
		}
	}
}

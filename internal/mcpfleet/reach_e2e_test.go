package mcpfleet_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
)

// TestReachTools (card PD1 gap): the reach tools against a real
// controller API: eridian_reach reads (page, server, mode filter,
// argument errors), eridian_reach_change previews, refuses a disruptive
// apply without confirmation, applies with it, refuses reuse and clears;
// eridian_reach_enrollments lists with the CA pin; and
// eridian_reach_enrollment_change starts, refuses a duplicate address and
// cancels a controller-dialed enrollment.
func TestReachTools(t *testing.T) {
	f := newFixture(t)
	editor := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	reader := f.connect(f.issue("reader", "cluster.read").Token)
	n := f.enroll("edge-r1")

	// Reads.
	type reachGet = mcpfleet.ReachGetResult
	page := call[reachGet](t, reader, "eridian_reach", map[string]any{})
	if page.Servers == nil || !slices.ContainsFunc(page.Servers.Items, func(s apiv1.ReachStatus) bool {
		return s.NodeID == n.ID && s.Mode == apiv1.ReachNodeDials && s.ModeFrom == "default"
	}) {
		t.Fatalf("reach page: %+v", page.Servers)
	}
	one := call[reachGet](t, reader, "eridian_reach", map[string]any{"node_id": n.ID})
	if one.Server == nil || one.Server.NodeID != n.ID || one.Server.Mode != apiv1.ReachNodeDials || one.Server.Record.Revision != 0 {
		t.Fatalf("reach server: %+v", one.Server)
	}
	if e := callErr(t, reader, "eridian_reach", map[string]any{"node_id": n.ID, "group_id": apiv1.NewID(apiv1.PrefixGroup)}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("node_id+group_id: %+v", e)
	}
	if e := callErr(t, reader, "eridian_reach", map[string]any{"node_id": "grp_0123456789abcdef"}); e.Code != apiv1.CodeInvalidArgument || e.Field != "node_id" {
		t.Fatalf("bad node_id: %+v", e)
	}
	// Hidden write for a read-only credential.
	if _, err := reader.CallTool(context.Background(), &mcp.CallToolParams{Name: "eridian_reach_change",
		Arguments: map[string]any{"scope": "node", "id": n.ID, "reach_mode": "node_dials"}}); err == nil {
		t.Fatal("reader could call eridian_reach_change")
	}

	// controller_dials without a control address is refused up front.
	if e := callErr(t, editor, "eridian_reach_change", map[string]any{"scope": "node", "id": n.ID, "reach_mode": "controller_dials"}); e.Code != apiv1.CodeInvalidArgument || e.Field != "addresses" {
		t.Fatalf("controller_dials without address: %+v", e)
	}

	// Preview, refused apply, apply with confirmation, refused reuse.
	set := map[string]any{"scope": "node", "id": n.ID, "reach_mode": "controller_dials",
		"addresses": []any{map[string]any{"role": "control", "lan": "10.0.0.5:7405"}}}
	type reachChange = change[mcpfleet.ReachImpact, apiv1.NodeReach]
	pv := call[reachChange](t, editor, "eridian_reach_change", set)
	if pv.Mode != mcpfleet.ModePreview || pv.Applied || !pv.Disruptive || pv.Confirmation == "" || pv.Impact.Current.Revision != 0 ||
		pv.Impact.Proposed == nil || pv.Impact.Proposed.Mode != apiv1.ReachControllerDials || pv.Impact.Status == nil {
		t.Fatalf("preview: %+v", pv)
	}
	if got := call[reachGet](t, reader, "eridian_reach", map[string]any{"node_id": n.ID}); got.Server.Mode != apiv1.ReachNodeDials {
		t.Fatal("preview changed the record")
	}
	if e := callErr(t, editor, "eridian_reach_change", withArg(set, "mode", "apply")); e.Code == "" {
		t.Fatalf("disruptive apply without confirmation: %+v", e)
	}
	ap := call[reachChange](t, editor, "eridian_reach_change", withArg(withArg(set, "mode", "apply"), "confirmation", pv.Confirmation))
	if !ap.Applied || ap.Result == nil || ap.Result.Mode != apiv1.ReachControllerDials || ap.Result.Revision == 0 {
		t.Fatalf("apply: %+v", ap)
	}
	if e := callErr(t, editor, "eridian_reach_change", withArg(withArg(set, "mode", "apply"), "confirmation", pv.Confirmation)); e.Code == "" {
		t.Fatalf("confirmation reused: %+v", e)
	}
	one = call[reachGet](t, reader, "eridian_reach", map[string]any{"node_id": n.ID})
	if one.Server.Mode != apiv1.ReachControllerDials || one.Server.ModeFrom != "node" || len(one.Server.Addresses) != 1 ||
		one.Server.Addresses[0].LAN != "10.0.0.5:7405" || one.Server.Record.Revision != ap.Result.Revision {
		t.Fatalf("after apply: %+v", one.Server)
	}
	filtered := call[reachGet](t, reader, "eridian_reach", map[string]any{"reach_mode": "controller_dials"})
	if filtered.Servers == nil || len(filtered.Servers.Items) != 1 || filtered.Servers.Items[0].NodeID != n.ID {
		t.Fatalf("mode filter: %+v", filtered.Servers)
	}

	// Clear: back to the default.
	clr := map[string]any{"scope": "node", "id": n.ID, "clear": true}
	cp := call[reachChange](t, editor, "eridian_reach_change", clr)
	if cp.Applied || !cp.Disruptive || cp.Confirmation == "" || cp.Impact.Current.Revision != ap.Result.Revision {
		t.Fatalf("clear preview: %+v", cp)
	}
	if ca := call[reachChange](t, editor, "eridian_reach_change", withArg(withArg(clr, "mode", "apply"), "confirmation", cp.Confirmation)); !ca.Applied {
		t.Fatalf("clear apply: %+v", ca)
	}
	one = call[reachGet](t, reader, "eridian_reach", map[string]any{"node_id": n.ID})
	if one.Server.Mode != apiv1.ReachNodeDials || one.Server.ModeFrom != "default" || one.Server.Record.Revision != 0 {
		t.Fatalf("after clear: %+v", one.Server)
	}
	if e := callErr(t, editor, "eridian_reach_change", clr); e.Code != apiv1.CodeNotFound {
		t.Fatalf("clear without a record: %+v", e)
	}

	// Controller-dialed enrollments.
	pin, err := f.en.CAPin()
	if err != nil {
		t.Fatal(err)
	}
	type enrollList = mcpfleet.ReachEnrollmentsResult
	if l := call[enrollList](t, reader, "eridian_reach_enrollments", map[string]any{}); len(l.Items) != 0 || l.CAPin != pin {
		t.Fatalf("enrollments before: %+v (pin %s)", l, pin)
	}
	start := map[string]any{"action": "start", "address": "10.0.0.9:7405", "name": "edge-dialed"}
	type enrollChange = change[apiv1.ReachEnrollment, apiv1.ReachEnrollment]
	sp := call[enrollChange](t, editor, "eridian_reach_enrollment_change", start)
	if sp.Applied || sp.Confirmation == "" || sp.Impact.State != apiv1.ReachEnrollDialing || sp.Impact.Address != "10.0.0.9:7405" || len(sp.Warnings) == 0 {
		t.Fatalf("start preview: %+v", sp)
	}
	if l := call[enrollList](t, reader, "eridian_reach_enrollments", map[string]any{}); len(l.Items) != 0 {
		t.Fatal("preview started an enrollment")
	}
	sa := call[enrollChange](t, editor, "eridian_reach_enrollment_change", withArg(withArg(start, "mode", "apply"), "confirmation", sp.Confirmation))
	if !sa.Applied || sa.Result == nil || !strings.HasPrefix(sa.Result.ID, apiv1.PrefixReachEnrollment) || sa.Result.State != apiv1.ReachEnrollDialing ||
		!strings.Contains(sa.Next, sa.Result.ID) {
		t.Fatalf("start apply: %+v", sa)
	}
	id := sa.Result.ID
	if e := callErr(t, editor, "eridian_reach_enrollment_change", withArg(start, "mode", "apply")); e.Code != apiv1.CodeAlreadyExists {
		t.Fatalf("duplicate address: %+v", e)
	}
	if e := callErr(t, editor, "eridian_reach_enrollment_change", map[string]any{"action": "start", "address": "not an address"}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("bad address: %+v", e)
	}
	l := call[enrollList](t, reader, "eridian_reach_enrollments", map[string]any{"id": id})
	if len(l.Items) != 1 || l.Items[0].ID != id || l.Items[0].Name != "edge-dialed" {
		t.Fatalf("enrollment by id: %+v", l)
	}
	cancel := map[string]any{"action": "cancel", "id": id}
	cpv := call[enrollChange](t, editor, "eridian_reach_enrollment_change", cancel)
	if cpv.Applied || cpv.Impact.ID != id || cpv.Confirmation == "" {
		t.Fatalf("cancel preview: %+v", cpv)
	}
	cap := call[enrollChange](t, editor, "eridian_reach_enrollment_change", withArg(withArg(cancel, "mode", "apply"), "confirmation", cpv.Confirmation))
	if !cap.Applied || cap.Result == nil || cap.Result.State != apiv1.ReachEnrollCancelled {
		t.Fatalf("cancel apply: %+v", cap)
	}
	if l := call[enrollList](t, reader, "eridian_reach_enrollments", map[string]any{}); len(l.Items) != 1 || l.Items[0].State != apiv1.ReachEnrollCancelled {
		t.Fatalf("enrollments after cancel: %+v", l)
	}
	// Cancelled enrollments are not dialing any more: a new start at the
	// same address is accepted.
	if e := call[enrollChange](t, editor, "eridian_reach_enrollment_change", withArg(start, "mode", "apply")); !e.Applied || e.Result == nil || e.Result.ID == id {
		t.Fatalf("restart after cancel: %+v", e)
	}
}

func withArg(m map[string]any, k string, v any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for x, y := range m {
		out[x] = y
	}
	out[k] = v
	return out
}

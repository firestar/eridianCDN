package mcpfleet_test

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
	"eridian/internal/mcpserver"
)

func TestAutomationTools(t *testing.T) {
	const rules = "eridian_automation_rules"
	const changeRule = "eridian_automation_rule_change"
	const approvals = "eridian_automation_approvals"
	const decide = "eridian_automation_approval_change"
	type ruleChange = change[mcpfleet.RuleImpact, apiv1.AutomationRule]
	type decision = change[mcpfleet.ApprovalImpact, apiv1.AutomationApproval]
	f := newFixture(t)
	reader := f.connect(f.issue("reader", "cluster.read").Token)
	cs := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	owner := apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}
	a, b := f.enroll("left"), f.enroll("right")
	for _, n := range []apiv1.NodeIdentity{a, b} {
		if _, err := f.en.Approve(f.ctx, owner, n.ID, n.Revision, n.Fingerprint); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	f.links = []apiv1.LinkHealth{
		{FromNodeID: a.ID, ToNodeID: b.ID, State: apiv1.LinkFailing, WindowSeconds: 900, Requests: 100, Failures: 90},
		{FromNodeID: b.ID, ToNodeID: a.ID, State: apiv1.LinkFailing, WindowSeconds: 900, Requests: 100, Failures: 90},
	}
	f.mu.Unlock()
	spec := map[string]any{"name": "Link cap", "enabled": true, "condition": "link_failing", "action": "throttle", "scope": map[string]any{}, "require_approval": true, "consecutive": 1, "duration_seconds": 120, "throttle_bytes_per_second": 123456}
	draft := call[mcpfleet.AutomationRulesOutput](t, reader, rules, map[string]any{"action": "dry_run_draft", "rule": spec})
	if draft.DryRun == nil || len(draft.DryRun.Matches) != 2 || draft.DryRun.RuleID != "" {
		t.Fatalf("draft: %+v", draft.DryRun)
	}
	create := map[string]any{"action": "create", "rule": spec}
	p := call[ruleChange](t, cs, changeRule, create)
	if p.Applied || p.Confirmation == "" || p.Impact.Proposed.Target != apiv1.TargetTo || p.Impact.Proposed.Budget != 3 {
		t.Fatalf("preview: %+v", p)
	}
	if got := call[mcpfleet.AutomationRulesOutput](t, reader, rules, map[string]any{}); len(got.Items) != 0 {
		t.Fatal("preview or draft persisted a rule")
	}
	create["mode"] = "apply"
	if e := callErr(t, cs, changeRule, create); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatal(e)
	}
	create["confirmation"] = p.Confirmation
	r := call[ruleChange](t, cs, changeRule, create).Result
	if r == nil || r.Revision != 1 {
		t.Fatalf("create: %+v", r)
	}
	if e := callErr(t, cs, changeRule, create); e.Code != apiv1.CodeInvalidArgument {
		t.Fatal(e)
	}
	if got := call[mcpfleet.AutomationRulesOutput](t, reader, rules, map[string]any{"rule_id": r.ID}); len(got.Items) != 1 || got.Items[0].ID != r.ID {
		t.Fatalf("get: %+v", got)
	}
	if got := call[mcpfleet.AutomationRulesOutput](t, reader, rules, map[string]any{"action": "dry_run", "rule_id": r.ID}); got.DryRun.RuleID != r.ID || len(got.DryRun.Matches) != 2 {
		t.Fatalf("dry run: %+v", got)
	}
	if err := f.ops.Evaluate(f.ctx); err != nil {
		t.Fatal(err)
	}
	type page = mcpserver.Page[apiv1.AutomationApproval]
	first := call[page](t, reader, approvals, map[string]any{"state": "pending", "limit": 1})
	if !first.HasMore || len(first.Items) != 1 {
		t.Fatalf("pending: %+v", first)
	}
	second := call[page](t, reader, approvals, map[string]any{"state": "pending", "cursor": first.NextCursor})
	if len(second.Items) != 1 || second.Items[0].ID == first.Items[0].ID {
		t.Fatalf("second: %+v", second)
	}
	approve := map[string]any{"action": "approve", "approval_id": first.Items[0].ID, "note": "Cap link"}
	prev := call[decision](t, cs, decide, approve)
	i := prev.Impact
	if !prev.RequiresConfirmation || i.Approval.Action != apiv1.ActionThrottle || i.Approval.NodeID != first.Items[0].NodeID || i.Approval.PeerNodeID == "" || i.DurationSeconds != 120 || i.RateBytesPerSecond != 123456 {
		t.Fatalf("approval impact: %+v", i)
	}
	approve["mode"] = "apply"
	if e := callErr(t, cs, decide, approve); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatal(e)
	}
	approve["confirmation"] = prev.Confirmation
	del := map[string]any{"action": "delete", "rule_id": r.ID}
	stale := call[ruleChange](t, cs, changeRule, del)
	spec["duration_seconds"] = 300
	update := map[string]any{"action": "update", "rule_id": r.ID, "rule": spec}
	u := call[ruleChange](t, cs, changeRule, update)
	update["mode"], update["confirmation"] = "apply", u.Confirmation
	if got := call[ruleChange](t, cs, changeRule, update); got.Result.Revision != 2 {
		t.Fatalf("update: %+v", got)
	}
	del["mode"], del["confirmation"] = "apply", stale.Confirmation
	if e := callErr(t, cs, changeRule, del); e.Code != apiv1.CodeRevisionMismatch {
		t.Fatal(e)
	}
	if e := callErr(t, cs, decide, approve); e.Code != apiv1.CodeRevisionMismatch {
		t.Fatal(e)
	}
	approve["mode"], approve["confirmation"] = "preview", ""
	prev = call[decision](t, cs, decide, approve)
	if prev.Impact.DurationSeconds != 300 {
		t.Fatalf("updated impact: %+v", prev.Impact)
	}
	approve["mode"], approve["confirmation"] = "apply", prev.Confirmation
	done := call[decision](t, cs, decide, approve)
	if !done.Applied || done.Result.State != "approved" || done.Result.JobID == "" || done.Result.Note != "Cap link" {
		t.Fatalf("approval: %+v", done)
	}
	job := call[mcpfleet.JobDetail](t, cs, "eridian_job_get", map[string]any{"job_id": done.Result.JobID})
	payload := job.Payload.(map[string]any)
	if payload["duration_seconds"] != float64(300) || payload["rate_bytes_per_second"] != float64(123456) || payload["peer_node_id"] != prev.Impact.Approval.PeerNodeID {
		t.Fatalf("queued: %+v", payload)
	}
	reject := map[string]any{"action": "reject", "approval_id": second.Items[0].ID}
	rp := call[decision](t, cs, decide, reject)
	reject["mode"], reject["confirmation"], reject["action"] = "apply", rp.Confirmation, "approve"
	if e := callErr(t, cs, decide, reject); e.Code != apiv1.CodeInvalidArgument {
		t.Fatal(e)
	}
	reject["action"] = "reject"
	if got := call[decision](t, cs, decide, reject); got.Result.State != "rejected" || got.Result.JobID != "" {
		t.Fatalf("rejection: %+v", got)
	}
	del["mode"], del["confirmation"] = "preview", ""
	dp := call[ruleChange](t, cs, changeRule, del)
	del["mode"], del["confirmation"] = "apply", dp.Confirmation
	if got := call[ruleChange](t, cs, changeRule, del); !got.Applied {
		t.Fatal("delete failed")
	}
	if got := call[mcpfleet.AutomationRulesOutput](t, reader, rules, map[string]any{}); len(got.Items) != 0 {
		t.Fatal("rule remains")
	}
}

func TestHealthActionsRetry(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	node := f.enroll("first")
	f.enroll("second")
	type health = mcpserver.Page[apiv1.NodeHealth]
	first := call[health](t, cs, "eridian_fleet_health", map[string]any{"connectivity": "unknown", "limit": 1})
	if !first.HasMore || len(first.Items) != 1 {
		t.Fatalf("health: %+v", first)
	}
	second := call[health](t, cs, "eridian_fleet_health", map[string]any{"cursor": first.NextCursor})
	if len(second.Items) != 1 || second.Items[0].NodeID == first.Items[0].NodeID {
		t.Fatalf("second: %+v", second)
	}
	history := call[apiv1.NodeActionList](t, cs, "eridian_node_actions", map[string]any{"node_id": node.ID})
	if history.NodeID != node.ID || history.Schema != apiv1.SchemaNodeActionList {
		t.Fatalf("history: %+v", history)
	}
	const retry = "eridian_config_retry_reachable"
	type result = change[mcpfleet.RetryImpact, apiv1.ConfigRetryResult]
	if e := callErr(t, cs, retry, map[string]any{"mode": "apply"}); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatal(e)
	}
	req := map[string]any{"node_ids": []string{node.ID}}
	p := call[result](t, cs, retry, req)
	if p.Applied || p.Impact.All || !slices.Equal(p.Impact.NodeIDs, []string{node.ID}) {
		t.Fatalf("preview: %+v", p)
	}
	if e := callErr(t, cs, retry, map[string]any{"mode": "apply", "confirmation": p.Confirmation}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatal(e)
	}
	req["mode"], req["confirmation"] = "apply", p.Confirmation
	got := call[result](t, cs, retry, req)
	if !got.Applied || len(got.Result.Skipped) != 1 || got.Result.Skipped[0].NodeID != node.ID || got.Result.Skipped[0].Reason != "unknown" {
		t.Fatalf("retry: %+v", got)
	}
}

func TestAuditEvents(t *testing.T) {
	f := newFixture(t)
	if slices.Contains(toolNames(t, f.connect(f.issue("cluster", "cluster.read", "cluster.edit").Token)), "eridian_events") {
		t.Fatal("cluster access allowed audit reads")
	}
	cs := f.connect(f.issue("audit", "audit.read").Token)
	secret := apiv1.APICredentialTokenPrefix + strings.Repeat("Z", 43)
	data, _ := json.Marshal(map[string]any{"password": "hidden", "nested": []string{secret}, "port": 25})
	ev := apiv1.Event{Type: "probe.test", Source: apiv1.Source{Role: apiv1.RoleController}, Subject: apiv1.Subject{Kind: apiv1.ResourceUser, ID: f.owner.ID}, Actor: apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}, Data: data}
	a, err := f.st.Append(f.ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	ev.Actor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "probe"}
	b, err := f.st.Append(f.ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	type page = mcpserver.Page[mcpfleet.AuditEvent]
	q := map[string]any{"type": "probe.", "subject_kind": "user", "subject_id": f.owner.ID, "user": f.owner.ID, "order": "desc", "limit": 1}
	first := call[page](t, cs, "eridian_events", q)
	if !first.HasMore || len(first.Items) != 1 || first.Items[0].ID != b.ID || !first.Items[0].Partial {
		t.Fatalf("first: %+v", first)
	}
	raw, _ := json.Marshal(first)
	if strings.Contains(string(raw), "hidden") || strings.Contains(string(raw), secret) || !strings.Contains(string(raw), `"port":25`) {
		t.Fatal("incorrect event redaction")
	}
	q["cursor"] = first.NextCursor
	second := call[page](t, cs, "eridian_events", q)
	if len(second.Items) != 1 || second.Items[0].ID != a.ID {
		t.Fatalf("cursor: %+v", second)
	}
	q = map[string]any{"type": "probe.test", "actor": f.owner.ID, "after": strconv.FormatUint(a.Seq-1, 10), "before": strconv.FormatUint(b.Seq+1, 10)}
	if got := call[page](t, cs, "eridian_events", q); len(got.Items) != 1 || got.Items[0].ID != a.ID {
		t.Fatalf("actor: %+v", got)
	}
}

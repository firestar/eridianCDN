package ops_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/ops"
	"eridian/internal/store"
)

// TestHeartbeatOverdueDedupeRecoveryRestart: an overdue node opens one
// alert and one notification however many samples see it; heartbeats
// resuming resolve it with a recovery notification; a controller restart
// neither re-notifies an open alert nor resolves it during the restart
// grace; a node that never reported opens an alert once the threshold has
// passed since the start.
func TestHeartbeatOverdueDedupeRecoveryRestart(t *testing.T) {
	f := newFixture(t, nil)
	viewer := f.user("viewer@example.com", apiv1.UserViewer)
	a, b := f.node("sfo-01", ""), f.node("nyc-01", "")
	f.heartbeat(a)
	f.eval()
	if p := f.alerts(ops.AlertQuery{}); len(p.Items) != 0 {
		t.Fatalf("alerts before threshold: %+v", p.Items)
	}
	f.clk.Add(61 * time.Second)
	f.eval()
	f.eval()
	f.eval()
	p := f.alerts(ops.AlertQuery{State: apiv1.AlertOpen})
	if p.Counts.Open != 2 || len(p.Items) != 2 {
		t.Fatalf("open alerts = %+v", p)
	}
	var alertA apiv1.Alert
	for _, al := range p.Items {
		if al.Subject.ID == a {
			alertA = al
		}
		if al.Source != apiv1.AlertSourceHeartbeat || al.Condition != apiv1.CondNodeHeartbeatOverdue {
			t.Fatalf("alert %+v", al)
		}
	}
	if alertA.Occurrences != 3 || !strings.Contains(alertA.Message, "no heartbeat for 1m1s") {
		t.Fatalf("alert A = %+v", alertA)
	}
	in := f.inbox(viewer)
	if len(in.Items) != 2 || in.Unread != 2 || !strings.Contains(titles(in), "Heartbeat overdue: sfo-01") {
		t.Fatalf("inbox = %s (%d unread)", titles(in), in.Unread)
	}
	if n := f.countEvents("alert.opened"); n != 2 {
		t.Fatalf("alert.opened events = %d", n)
	}

	// Controller restart: grace keeps the alerts open, no new notification.
	f.restart()
	f.eval()
	if p := f.alerts(ops.AlertQuery{State: apiv1.AlertOpen}); p.Counts.Open != 2 {
		t.Fatalf("after restart: %+v", p.Counts)
	}
	if in := f.inbox(viewer); len(in.Items) != 2 {
		t.Fatalf("restart notified again: %s", titles(in))
	}

	// A resumes: resolved with a recovery notification; B still overdue
	// once the restart grace ends, still one alert.
	f.clk.Add(10 * time.Second)
	f.heartbeat(a)
	f.eval()
	f.clk.Add(60 * time.Second)
	f.heartbeat(a)
	f.eval()
	p = f.alerts(ops.AlertQuery{})
	if p.Counts.Open != 1 || p.Counts.Resolved != 1 {
		t.Fatalf("after recovery: %+v", p.Counts)
	}
	got, err := f.svc.Alert(f.ctx, alertA.ID)
	if err != nil || got.State != apiv1.AlertResolved || got.ResolvedAt == nil {
		t.Fatalf("alert A = %+v %v", got, err)
	}
	in = f.inbox(viewer)
	if len(in.Items) != 3 || !strings.HasPrefix(in.Items[0].Title, "Heartbeat resumed: sfo-01") {
		t.Fatalf("inbox = %s", titles(in))
	}
	open := f.alerts(ops.AlertQuery{State: apiv1.AlertOpen, NodeID: b})
	if len(open.Items) != 1 || !strings.Contains(open.Items[0].Message, "no heartbeat received") {
		t.Fatalf("B alerts = %+v", open.Items)
	}

	// Acknowledge, read marks.
	if _, err := f.svc.Acknowledge(f.ctx, f.owner, open.Items[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Acknowledge(f.ctx, f.owner, open.Items[0].ID); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("second ack: %v", err)
	}
	if err := f.svc.MarkRead(f.ctx, viewer, apiv1.NotificationRead{Schema: apiv1.SchemaNotificationRead, IDs: []string{in.Items[0].ID}}); err != nil {
		t.Fatal(err)
	}
	if in := f.inbox(viewer); in.Unread != 2 || !in.Items[0].Read || in.Items[1].Read {
		t.Fatalf("after mark one: unread %d", in.Unread)
	}
	unread, err := f.svc.Inbox(f.ctx, viewer, "", 10, true)
	if err != nil || len(unread.Items) != 2 {
		t.Fatalf("unread only: %+v %v", unread, err)
	}
	if err := f.svc.MarkRead(f.ctx, viewer, apiv1.NotificationRead{Schema: apiv1.SchemaNotificationRead, All: true}); err != nil {
		t.Fatal(err)
	}
	if in := f.inbox(viewer); in.Unread != 0 {
		t.Fatalf("after mark all: %d unread", in.Unread)
	}
	if in := f.inbox(f.owner.ID); in.Unread != 3 {
		t.Fatalf("read marks are per user: owner has %d unread", in.Unread)
	}

	// Disabling heartbeat alerts resolves the open one silently.
	f.settings(func(s *apiv1.OpsSettings) { s.Heartbeat.Enabled = false })
	f.eval()
	if p := f.alerts(ops.AlertQuery{State: apiv1.AlertOpen}); p.Counts.Open != 0 {
		t.Fatalf("disabled: %+v", p.Counts)
	}
	if in := f.inbox(f.owner.ID); len(in.Items) != 3 {
		t.Fatalf("disable notified: %s", titles(in))
	}
}

// TestLinkRuleTriggersDrainWithCooldownAndRecovery: a failing directional
// link must hold for `consecutive` samples, then drains the sending node
// once through a durable job; the cooldown holds further actions; the
// reverse direction is independent; recovery samples resolve the alert.
func TestLinkRuleTriggersDrainWithCooldownAndRecovery(t *testing.T) {
	f := newFixture(t, nil)
	a, b := f.node("nyc-01", ""), f.node("fra-01", "")
	f.heartbeat(a)
	f.heartbeat(b)
	rule := f.rule(apiv1.AutomationRuleSpec{Name: "Drain senders on failing links", Enabled: true, Condition: apiv1.CondLinkFailing,
		Action: apiv1.ActionDrain, Consecutive: 2, Recovery: 2, CooldownSeconds: 60, Budget: 2})
	if rule.Target != apiv1.TargetFrom || rule.MaxActionsPerHour != 10 || rule.Mode != apiv1.ModeEnforce || rule.Delivery != apiv1.DeliveryInApp {
		t.Fatalf("defaults: %+v", rule)
	}
	f.setLinks(link(a, b, apiv1.LinkFailing), link(b, a, apiv1.LinkHealthy))
	f.eval()
	if p := f.alerts(ops.AlertQuery{RuleID: rule.ID}); len(p.Items) != 0 {
		t.Fatal("triggered after one sample")
	}
	dr, err := f.svc.DryRun(f.ctx, rule.ID, apiv1.AutomationRuleSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if dr.Candidates != 2 || len(dr.Matches) != 1 || dr.Matches[0].Outcome != apiv1.OutcomeWouldAct || dr.Matches[0].NodeID != a ||
		dr.Matches[0].Samples != 2 {
		t.Fatalf("dry run = %+v", dr)
	}
	f.eval()
	p := f.alerts(ops.AlertQuery{RuleID: rule.ID, State: apiv1.AlertOpen})
	if len(p.Items) != 1 || p.Items[0].FromNodeID != a || p.Items[0].ToNodeID != b || p.Items[0].Subject.ID != a ||
		p.Items[0].Severity != apiv1.AlertCritical || p.Items[0].Actions != 1 {
		t.Fatalf("alert = %+v", p.Items)
	}
	jobs := f.jobs(ops.JobAction)
	if len(jobs) != 1 || jobs[0].State != apiv1.JobQueued || jobs[0].Subject == nil || jobs[0].Subject.ID != a {
		t.Fatalf("jobs = %+v", jobs)
	}
	f.work()
	if n := f.getNode(a); n.Delivery != apiv1.DeliveryDraining {
		t.Fatalf("node a delivery = %s", n.Delivery)
	}
	if n := f.getNode(b); n.Delivery != apiv1.DeliveryActive {
		t.Fatal("reverse direction acted on")
	}
	j, err := f.svc.Job(f.ctx, jobs[0].ID)
	if err != nil || j.State != apiv1.JobSucceeded || len(j.Timeline) < 2 || j.Timeline[0].Type != "job.queued" ||
		j.Timeline[len(j.Timeline)-1].Type != "job.succeeded" || !strings.Contains(string(j.Result), `"changed":true`) {
		t.Fatalf("job = %+v %v", j, err)
	}
	if f.countEvents("automation.triggered") != 1 || f.countEvents("automation.action_applied") != 1 {
		t.Fatal("audit events missing")
	}
	// Still failing: cooldown, then nothing actable (already draining).
	f.eval()
	f.clk.Add(61 * time.Second)
	f.heartbeat(a)
	f.heartbeat(b)
	f.eval()
	if n := len(f.jobs(ops.JobAction)); n != 1 {
		t.Fatalf("%d action jobs", n)
	}
	// Recovery.
	f.setLinks(link(a, b, apiv1.LinkHealthy), link(b, a, apiv1.LinkHealthy))
	f.eval()
	if p := f.alerts(ops.AlertQuery{RuleID: rule.ID, State: apiv1.AlertOpen}); len(p.Items) != 1 {
		t.Fatal("resolved before recovery samples")
	}
	f.eval()
	if p := f.alerts(ops.AlertQuery{RuleID: rule.ID}); p.Counts.Open != 0 || p.Counts.Resolved != 1 {
		t.Fatalf("after recovery: %+v", p.Counts)
	}
	in := f.inbox(f.owner.ID)
	if len(in.Items) != 2 || !strings.HasPrefix(in.Items[0].Title, "Recovered: Drain senders on failing links on nyc-01 → fra-01") {
		t.Fatalf("inbox = %s", titles(in))
	}
	if f.countEvents("automation.recovered") != 1 {
		t.Fatal("no automation.recovered")
	}
}

// TestRateLimitBudgetAndPause: the rule's hourly limit stops a second
// action (audited once), the budget bounds actions on one target, and a
// paused cluster opens alerts without acting.
func TestRateLimitBudgetAndPause(t *testing.T) {
	f := newFixture(t, nil)
	site := apiv1.NewID(apiv1.PrefixSite)
	a, b, c := f.node("a", site), f.node("b", site), f.node("c", "")
	for _, id := range []string{a, b, c} {
		f.heartbeat(id)
		f.setHealth(id, func(h *apiv1.NodeHealth) { h.Status = apiv1.StatusFailing })
	}
	rule := f.rule(apiv1.AutomationRuleSpec{Name: "Maintenance on failing", Enabled: true, Condition: apiv1.CondNodeFailing,
		Action: apiv1.ActionMaintenance, Consecutive: 1, Recovery: 1, CooldownSeconds: 5, Budget: 1, MaxActionsPerHour: 1,
		Scope: apiv1.AutomationScope{SiteIDs: []string{site}}})
	f.eval()
	if p := f.alerts(ops.AlertQuery{RuleID: rule.ID}); p.Counts.Open != 2 {
		t.Fatalf("scope: %+v (c is outside the site)", p.Counts)
	}
	if n := len(f.jobs(ops.JobAction)); n != 1 {
		t.Fatalf("rate limit: %d jobs", n)
	}
	f.eval()
	if n := f.countEvents("automation.rate_limited"); n != 1 {
		t.Fatalf("rate_limited events = %d", n)
	}
	if n := f.countEvents("automation.budget_exhausted"); n != 1 {
		t.Fatalf("budget events = %d", n)
	}
	dr, err := f.svc.DryRun(f.ctx, rule.ID, apiv1.AutomationRuleSpec{})
	if err != nil || len(dr.Matches) != 2 || dr.ActionsLeftThisHour != 0 {
		t.Fatalf("dry run = %+v %v", dr, err)
	}
	outcomes := map[apiv1.DryRunOutcome]int{}
	for _, m := range dr.Matches {
		outcomes[m.Outcome]++
	}
	if outcomes[apiv1.OutcomeBudget]+outcomes[apiv1.OutcomeCooldown] != 1 || outcomes[apiv1.OutcomeRateLimited] != 1 {
		t.Fatalf("outcomes = %v", outcomes)
	}

	// Paused: a new rule alerts but never acts.
	f.settings(func(s *apiv1.OpsSettings) { s.AutomationPaused = true })
	if f.countEvents("automation.paused") != 1 {
		t.Fatal("pause not audited")
	}
	r2 := f.rule(apiv1.AutomationRuleSpec{Name: "Drain c", Enabled: true, Condition: apiv1.CondNodeFailing, Action: apiv1.ActionDrain,
		Consecutive: 1, Scope: apiv1.AutomationScope{NodeIDs: []string{c}}})
	f.eval()
	if p := f.alerts(ops.AlertQuery{RuleID: r2.ID}); p.Counts.Open != 1 {
		t.Fatalf("paused rule alerts: %+v", p.Counts)
	}
	if n := len(f.jobs(ops.JobAction)); n != 1 {
		t.Fatalf("paused acted: %d jobs", n)
	}
	dr, _ = f.svc.DryRun(f.ctx, r2.ID, apiv1.AutomationRuleSpec{})
	if len(dr.Matches) != 1 || dr.Matches[0].Outcome != apiv1.OutcomePaused {
		t.Fatalf("paused dry run = %+v", dr.Matches)
	}
	// Disabling resolves the rule's alerts.
	r2.Enabled = false
	if _, err := f.svc.UpdateRule(f.ctx, f.owner, r2.ID, r2.Revision, apiv1.AutomationRuleRequest{Schema: apiv1.SchemaAutomationRuleRequest,
		AutomationRuleSpec: r2.AutomationRuleSpec}); err != nil {
		t.Fatal(err)
	}
	f.eval()
	if p := f.alerts(ops.AlertQuery{RuleID: r2.ID}); p.Counts.Open != 0 {
		t.Fatal("disabled rule kept alerts open")
	}
}

// TestApprovalsApproveRejectExpire: actions of a rule that requires
// approval wait for an operator; approve queues the job, reject and
// expiry do not.
func TestApprovalsApproveRejectExpire(t *testing.T) {
	f := newFixture(t, nil)
	a, b, c := f.node("a", ""), f.node("b", ""), f.node("c", "")
	for _, id := range []string{a, b, c} {
		f.heartbeat(id)
		f.setHealth(id, func(h *apiv1.NodeHealth) { h.Status = apiv1.StatusFailing })
	}
	f.settings(func(s *apiv1.OpsSettings) { s.ApprovalTTLSeconds = 300 })
	rule := f.rule(apiv1.AutomationRuleSpec{Name: "Gated maintenance", Enabled: true, Condition: apiv1.CondNodeFailing,
		Action: apiv1.ActionMaintenance, Consecutive: 1, RequireApproval: true})
	f.eval()
	f.eval()
	page, err := f.svc.Approvals(f.ctx, apiv1.ApprovalPending, "", 0)
	if err != nil || len(page.Items) != 3 {
		t.Fatalf("approvals = %+v %v", page, err)
	}
	if n := len(f.jobs(ops.JobAction)); n != 0 {
		t.Fatal("acted without approval")
	}
	if !strings.Contains(titles(f.inbox(f.owner.ID)), "Approval needed: maintenance") {
		t.Fatal("no approval notification")
	}
	byNode := map[string]apiv1.AutomationApproval{}
	for _, ap := range page.Items {
		byNode[ap.NodeID] = ap
	}
	dec := apiv1.ApprovalDecision{Schema: apiv1.SchemaApprovalDecision, Note: "ok"}
	stale := dec
	stale.RuleRevision = 2 // the rule is still at revision 1
	if _, err := f.svc.Decide(f.ctx, f.owner, byNode[a].ID, true, stale); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("approval of stale preview: %v", err)
	}
	got, err := f.svc.Decide(f.ctx, f.owner, byNode[a].ID, true, dec)
	if err != nil || got.State != apiv1.ApprovalApproved || got.JobID == "" || got.DecidedBy != f.owner.ID {
		t.Fatalf("approve = %+v %v", got, err)
	}
	if _, err := f.svc.Decide(f.ctx, f.owner, byNode[a].ID, false, dec); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("decide twice: %v", err)
	}
	if got, err := f.svc.Decide(f.ctx, f.owner, byNode[b].ID, false, dec); err != nil || got.State != apiv1.ApprovalRejected {
		t.Fatalf("reject = %+v %v", got, err)
	}
	f.work()
	if !f.getNode(a).Maintenance || f.getNode(b).Maintenance {
		t.Fatal("approval outcome not applied")
	}
	f.clk.Add(301 * time.Second)
	for _, id := range []string{a, b, c} {
		f.heartbeat(id)
	}
	f.eval()
	if p, _ := f.svc.Approvals(f.ctx, apiv1.ApprovalExpired, "", 0); len(p.Items) != 1 || p.Items[0].NodeID != c {
		t.Fatalf("expired = %+v", p.Items)
	}
	if _, err := f.svc.Decide(f.ctx, f.owner, byNode[c].ID, true, dec); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("approve expired: %v", err)
	}
	for _, typ := range []string{"automation.approval_requested", "automation.approval_approved", "automation.approval_rejected", "automation.approval_expired"} {
		if f.countEvents(typ) == 0 {
			t.Errorf("no %s event", typ)
		}
	}
	// Deleting the rule resolves its alerts.
	if err := f.svc.DeleteRule(f.ctx, f.owner, rule.ID, rule.Revision); err != nil {
		t.Fatal(err)
	}
	if p := f.alerts(ops.AlertQuery{RuleID: rule.ID}); p.Counts.Open != 0 {
		t.Fatal("deleted rule kept alerts open")
	}
}

// TestDryRunsWriteNothing: a draft dry run and a dry_run-mode rule report
// what would happen without acting, notifying or (for the draft) writing.
func TestDryRunsWriteNothing(t *testing.T) {
	f := newFixture(t, nil)
	a, b := f.node("a", ""), f.node("b", "")
	f.heartbeat(a)
	f.heartbeat(b)
	slow := link(a, b, apiv1.LinkHealthy)
	slow.LatencyMs = 900
	f.setLinks(slow, link(b, a, apiv1.LinkHealthy))
	var last uint64
	evs := f.events("")
	last = evs[len(evs)-1].Seq
	draft := apiv1.AutomationRuleSpec{Name: "Slow links", Enabled: true, Condition: apiv1.CondLinkHighLatency, ThresholdMs: 500,
		Action: apiv1.ActionMaintenance, Target: apiv1.TargetTo, RequireApproval: true}
	dr, err := f.svc.DryRun(f.ctx, "", draft)
	if err != nil {
		t.Fatal(err)
	}
	if dr.Candidates != 2 || len(dr.Matches) != 1 || dr.Matches[0].NodeID != b || dr.Matches[0].Outcome != apiv1.OutcomeNeedsApproval ||
		!strings.Contains(dr.Matches[0].Detail, "900 ms") {
		t.Fatalf("draft dry run = %+v", dr)
	}
	if evs := f.events(""); evs[len(evs)-1].Seq != last {
		t.Fatal("dry run wrote events")
	}
	if _, err := f.svc.DryRun(f.ctx, "", apiv1.AutomationRuleSpec{Name: "bad", Condition: "nope"}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("invalid draft: %v", err)
	}

	draft.Mode, draft.RequireApproval, draft.Consecutive = apiv1.ModeDryRun, false, 1
	rule := f.rule(draft)
	f.eval()
	p := f.alerts(ops.AlertQuery{RuleID: rule.ID})
	if len(p.Items) != 1 || !p.Items[0].DryRun {
		t.Fatalf("dry-run alert = %+v", p.Items)
	}
	if f.countEvents("automation.dry_run") != 1 || len(f.jobs(ops.JobAction)) != 0 || f.getNode(b).Maintenance {
		t.Fatal("dry_run mode acted")
	}
	if in := f.inbox(f.owner.ID); len(in.Items) != 0 {
		t.Fatalf("dry_run mode notified: %s", titles(in))
	}
}

// TestActionFailureRetriesThenNotifies: transient errors retry with
// backoff; a refused change fails at once and is reported; failed ops
// jobs can be retried from the job history, other features' jobs not.
func TestActionFailureRetriesThenNotifies(t *testing.T) {
	f := newFixture(t, nil)
	a := f.node("a", "")
	f.heartbeat(a)
	f.setHealth(a, func(h *apiv1.NodeHealth) { h.Status = apiv1.StatusFailing })
	f.rule(apiv1.AutomationRuleSpec{Name: "m", Enabled: true, Condition: apiv1.CondNodeFailing, Action: apiv1.ActionMaintenance, Consecutive: 1})
	f.ctl.fail = apiv1.NewError(apiv1.CodeUnavailable, "control busy")
	f.eval()
	f.work()
	j := f.jobs(ops.JobAction)[0]
	if j.State != apiv1.JobQueued || j.Attempts != 1 || j.LastError == "" {
		t.Fatalf("after transient failure: %+v", j)
	}
	f.ctl.fail = apiv1.NewError(apiv1.CodeFailedPrecondition, "node is decommissioned")
	f.clk.Add(2 * time.Second)
	f.work()
	j = f.jobs(ops.JobAction)[0]
	if j.State != apiv1.JobFailed || !j.Retryable || j.Cancelable {
		t.Fatalf("after permanent failure: %+v", j)
	}
	if !strings.Contains(titles(f.inbox(f.owner.ID)), "Automation action failed: maintenance") || f.countEvents("automation.action_failed") != 1 {
		t.Fatal("failure not reported")
	}
	f.ctl.fail = nil
	if _, err := f.svc.RetryJob(f.ctx, f.owner, j.ID); err != nil {
		t.Fatal(err)
	}
	f.work()
	if j, _ := f.svc.Job(f.ctx, j.ID); j.State != apiv1.JobSucceeded || !f.getNode(a).Maintenance {
		t.Fatalf("retried job = %+v", j)
	}
	if f.countEvents("job.retried") != 1 {
		t.Fatal("retry not audited")
	}
	// Foreign jobs: listed, not retryable here.
	other, err := f.st.Enqueue(f.ctx, store.JobSpec{Type: "cloud.provision", Payload: []byte(`{"id":"` + apiv1.NewID(apiv1.PrefixCloudProvision) + `","secret_key":"x"}`)})
	if err != nil {
		t.Fatal(err)
	}
	page, err := f.svc.Jobs(f.ctx, store.JobQuery{})
	if err != nil || page.Items[0].ID != other.ID || page.Items[0].Subject == nil || page.Items[0].Subject.Kind != apiv1.ResourceCloudProvision ||
		strings.Contains(string(page.Items[0].Payload), `"x"`) || page.Items[0].Cancelable || page.Counts.Queued != 1 || page.Counts.Succeeded != 1 {
		t.Fatalf("job page = %+v %v", page, err)
	}
	if _, err := f.svc.CancelJob(f.ctx, f.owner, other.ID); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("cancel foreign job: %v", err)
	}
	if p, _ := f.svc.Jobs(f.ctx, store.JobQuery{Type: "ops."}); len(p.Items) != 1 || p.Counts.Queued != 0 {
		t.Fatalf("type prefix filter = %+v", p)
	}
	if p, _ := f.svc.Jobs(f.ctx, store.JobQuery{Limit: 1}); p.NextCursor == "" {
		t.Fatal("no cursor")
	} else if p2, err := f.svc.Jobs(f.ctx, store.JobQuery{Limit: 1, Before: p.NextCursor}); err != nil || len(p2.Items) != 1 || p2.Items[0].ID == p.Items[0].ID {
		t.Fatalf("page 2 = %+v %v", p2, err)
	}
}

// TestRuleValidationAndConflicts covers request validation, unknown scope
// references, duplicate names and revision checks.
func TestRuleValidationAndConflicts(t *testing.T) {
	f := newFixture(t, nil)
	base := apiv1.AutomationRuleSpec{Name: "r", Enabled: true, Condition: apiv1.CondNodeFailing, Action: apiv1.ActionAlert}
	r := f.rule(base)
	create := func(s apiv1.AutomationRuleSpec) error {
		_, err := f.svc.CreateRule(f.ctx, f.owner, apiv1.AutomationRuleRequest{Schema: apiv1.SchemaAutomationRuleRequest, AutomationRuleSpec: s})
		return err
	}
	dup := base
	dup.Name = "R"
	if err := create(dup); apiv1.CodeOf(err) != apiv1.CodeAlreadyExists {
		t.Fatalf("duplicate name: %v", err)
	}
	for name, mut := range map[string]func(*apiv1.AutomationRuleSpec){
		"approval on alert": func(s *apiv1.AutomationRuleSpec) { s.RequireApproval = true },
		"threshold":         func(s *apiv1.AutomationRuleSpec) { s.ThresholdMs = 5 },
		"links on node": func(s *apiv1.AutomationRuleSpec) {
			s.Scope.Links = []apiv1.LinkRef{{FromNodeID: f.node("x", ""), ToNodeID: f.node("y", "")}}
		},
		"budget":   func(s *apiv1.AutomationRuleSpec) { s.Budget = 21 },
		"cooldown": func(s *apiv1.AutomationRuleSpec) { s.CooldownSeconds = 1 },
		"delivery": func(s *apiv1.AutomationRuleSpec) { s.Delivery = "sms" },
		"target":   func(s *apiv1.AutomationRuleSpec) { s.Target = apiv1.TargetTo },
	} {
		s := base
		s.Name = name
		mut(&s)
		if err := create(s); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	missing := base
	missing.Name, missing.Scope.NodeIDs = "missing", []string{apiv1.NewID(apiv1.PrefixNode)}
	if err := create(missing); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("unknown node: %v", err)
	}
	req := apiv1.AutomationRuleRequest{Schema: apiv1.SchemaAutomationRuleRequest, AutomationRuleSpec: base}
	if _, err := f.svc.UpdateRule(f.ctx, f.owner, r.ID, r.Revision+1, req); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale update: %v", err)
	}
	if err := f.svc.DeleteRule(f.ctx, f.owner, r.ID, 9); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale delete: %v", err)
	}
	if _, err := f.svc.PutSettings(f.ctx, f.owner, 0, apiv1.OpsSettings{Schema: apiv1.SchemaOpsSettings}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("invalid settings: %v", err)
	}
	f.settings(func(s *apiv1.OpsSettings) { s.MaxActionsPerHour = 5 })
	s, _ := f.svc.Settings(f.ctx)
	if _, err := f.svc.PutSettings(f.ctx, f.owner, s.Revision+5, s); !errors.Is(err, apiv1.ErrRevisionMismatch) && apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale settings: %v", err)
	}
}

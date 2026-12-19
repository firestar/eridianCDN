package ops_test

import (
	"slices"
	"strings"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/ops"
)

func (f *fakeControl) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// TestLinkThrottleRunsOnReceiver (card 37b): a throttle rule on failing
// links delivers one node action per link to the receiving node, naming
// the sending peer, with the default cap and duration; a node reporting
// it failed notifies.
func TestLinkThrottleRunsOnReceiver(t *testing.T) {
	f := newFixture(t, nil)
	a, b, c := f.node("nyc-01", ""), f.node("fra-01", ""), f.node("sgp-01", "")
	for _, id := range []string{a, b, c} {
		f.heartbeat(id)
	}
	rule := f.rule(apiv1.AutomationRuleSpec{Name: "Throttle failing links", Enabled: true, Condition: apiv1.CondLinkFailing,
		Action: apiv1.ActionThrottle, Consecutive: 1})
	if rule.Target != apiv1.TargetTo || rule.ThrottleBytesPerSecond != apiv1.DefaultThrottleRate || rule.DurationSeconds != apiv1.DefaultActionDuration {
		t.Fatalf("defaults: %+v", rule)
	}
	f.setLinks(link(a, b, apiv1.LinkFailing), link(c, b, apiv1.LinkFailing), link(b, a, apiv1.LinkHealthy))
	f.eval()
	jobs := f.jobs(ops.JobAction)
	if len(jobs) != 2 {
		t.Fatalf("jobs = %+v", jobs)
	}
	f.work()
	got := f.ctl.callLog()
	for _, want := range []string{"throttle " + b + " peer=" + a + " rate=5000000 for=900s", "throttle " + b + " peer=" + c + " rate=5000000 for=900s"} {
		if !slices.Contains(got, want) {
			t.Fatalf("calls %v, missing %q", got, want)
		}
	}
	for _, j := range f.jobs(ops.JobAction) {
		full, err := f.svc.Job(f.ctx, j.ID)
		if err != nil || full.State != apiv1.JobSucceeded || !strings.Contains(string(full.Result), `"node_action_id":"nact_`) {
			t.Fatalf("job = %+v %v", full, err)
		}
	}
	// The node reports one throttle failed: the rule's delivery notifies.
	acts := f.ctl.actions
	f.svc.NodeActionFinished(f.ctx, apiv1.NodeActionRecord{Schema: apiv1.SchemaNodeAction, NodeID: b, Action: acts[0],
		State: apiv1.ActionFailed, Message: "replication is not running", RuleID: rule.ID})
	if s := titles(f.inbox(f.owner.ID)); !strings.Contains(s, "Automation action failed on the node: throttle on ") {
		t.Fatalf("inbox = %s", s)
	}
	// A done one (or one no rule asked for) does not.
	n := len(f.inbox(f.owner.ID).Items)
	f.svc.NodeActionFinished(f.ctx, apiv1.NodeActionRecord{NodeID: b, Action: acts[1], State: apiv1.ActionDone, RuleID: rule.ID})
	f.svc.NodeActionFinished(f.ctx, apiv1.NodeActionRecord{NodeID: b, Action: acts[1], State: apiv1.ActionFailed})
	if len(f.inbox(f.owner.ID).Items) != n {
		t.Fatal("notified a done or manual node action")
	}
}

// TestRedialApprovalsPerPeer: approvals of link actions name the peer;
// two links into one node give two pending approvals (migration 8 index).
func TestRedialApprovalsPerPeer(t *testing.T) {
	f := newFixture(t, nil)
	a, b, c := f.node("a", ""), f.node("b", ""), f.node("c", "")
	for _, id := range []string{a, b, c} {
		f.heartbeat(id)
	}
	f.rule(apiv1.AutomationRuleSpec{Name: "Gated redial", Enabled: true, Condition: apiv1.CondLinkDegraded,
		Action: apiv1.ActionRedial, Consecutive: 1, RequireApproval: true})
	f.setLinks(link(a, b, apiv1.LinkDegraded), link(c, b, apiv1.LinkFailing))
	f.eval()
	f.eval()
	page, err := f.svc.Approvals(f.ctx, apiv1.ApprovalPending, "", 0)
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("approvals = %+v %v", page, err)
	}
	var fromA apiv1.AutomationApproval
	for _, ap := range page.Items {
		if ap.NodeID != b || (ap.PeerNodeID != a && ap.PeerNodeID != c) {
			t.Fatalf("approval = %+v", ap)
		}
		if ap.PeerNodeID == a {
			fromA = ap
		}
	}
	if _, err := f.svc.Decide(f.ctx, f.owner, fromA.ID, true, apiv1.ApprovalDecision{Schema: apiv1.SchemaApprovalDecision}); err != nil {
		t.Fatal(err)
	}
	f.work()
	if got := f.ctl.callLog(); !slices.Equal(got, []string{"redial " + b + " peer=" + a}) {
		t.Fatalf("calls = %v", got)
	}
}

// TestRescanAndAgentActionRules: rescan runs on the failing node; link
// actions must target the receiving side; a node that cannot run node
// actions fails the job for good.
func TestRescanAndAgentActionRules(t *testing.T) {
	f := newFixture(t, nil)
	a := f.node("a", "")
	f.heartbeat(a)
	f.setHealth(a, func(h *apiv1.NodeHealth) { h.Status = apiv1.StatusFailing })
	if _, err := f.svc.CreateRule(f.ctx, f.owner, apiv1.AutomationRuleRequest{Schema: apiv1.SchemaAutomationRuleRequest,
		AutomationRuleSpec: apiv1.AutomationRuleSpec{Name: "x", Condition: apiv1.CondLinkFailing, Action: apiv1.ActionRedial, Target: apiv1.TargetFrom}}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("redial on the sender accepted: %v", err)
	}
	f.rule(apiv1.AutomationRuleSpec{Name: "Rescan failing nodes", Enabled: true, Condition: apiv1.CondNodeFailing,
		Action: apiv1.ActionRescan, Consecutive: 1})
	f.ctl.fail = apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s runs an agent without node actions", a)
	f.eval()
	f.work()
	jobs := f.jobs(ops.JobAction)
	if len(jobs) != 1 || jobs[0].State != apiv1.JobFailed {
		t.Fatalf("jobs = %+v", jobs)
	}
	if got := f.ctl.callLog(); !slices.Equal(got, []string{"rescan " + a}) {
		t.Fatalf("calls = %v", got)
	}
	if !strings.Contains(titles(f.inbox(f.owner.ID)), "Automation action failed: rescan") {
		t.Fatal("permanent failure not notified")
	}
}

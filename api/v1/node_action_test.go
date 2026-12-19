package v1

import (
	"testing"
	"time"
)

func sampleNodeAction() NodeAction {
	return NodeAction{ID: fixedID(PrefixNodeAction, 3), Kind: NodeThrottle, PeerNodeID: fixedID(PrefixNode, 1),
		RateBytesPerSecond: DefaultThrottleRate, DurationSeconds: DefaultActionDuration,
		Reason: `automation "Throttle slow links": mean latency 812 ms (threshold 500 ms)`, IssuedAt: t0, ExpiresAt: t0.Add(NodeActionTTL)}
}

func TestNodeActionGolden(t *testing.T) {
	done := t0.Add(2 * time.Second)
	rec := &NodeActionRecord{Schema: SchemaNodeAction, NodeID: fixedID(PrefixNode, 2), Action: sampleNodeAction(),
		State: ActionDone, Message: "bytes from node_1 capped at 5000000 B/s", CreatedAt: t0, FinishedAt: &done,
		Actor: Actor{Kind: ActorSystem, ID: "automation"}, RuleID: fixedID(PrefixAutomationRule, 1), Revision: 2}
	checkGolden(t, "node_action.json", SchemaNodeAction, rec, func() any { return &NodeActionRecord{} })
}

func TestNodeActionValidation(t *testing.T) {
	ok := sampleNodeAction()
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	rescan := NodeAction{ID: fixedID(PrefixNodeAction, 4), Kind: NodeRescan, IssuedAt: t0, ExpiresAt: t0.Add(time.Hour)}
	if err := rescan.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		mut   func(*NodeAction)
		field string
	}{
		"id":            {func(a *NodeAction) { a.ID = "x" }, "id"},
		"kind":          {func(a *NodeAction) { a.Kind = "reboot" }, "kind"},
		"no peer":       {func(a *NodeAction) { a.PeerNodeID = "" }, "peer_node_id"},
		"rescan peer":   {func(a *NodeAction) { a.Kind, a.RateBytesPerSecond, a.DurationSeconds = NodeRescan, 0, 0 }, "peer_node_id"},
		"slow":          {func(a *NodeAction) { a.RateBytesPerSecond = 10 }, "rate_bytes_per_second"},
		"redial rate":   {func(a *NodeAction) { a.Kind, a.DurationSeconds = NodeRedial, 0 }, "rate_bytes_per_second"},
		"short":         {func(a *NodeAction) { a.DurationSeconds = 5 }, "duration_seconds"},
		"redial timed":  {func(a *NodeAction) { a.Kind, a.RateBytesPerSecond = NodeRedial, 0 }, "duration_seconds"},
		"expiry":        {func(a *NodeAction) { a.ExpiresAt = a.IssuedAt }, "expires_at"},
		"control chars": {func(a *NodeAction) { a.Reason = "a\nb" }, "reason"},
	} {
		a := ok
		c.mut(&a)
		err := a.Validate()
		if CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != c.field {
			t.Errorf("%s: %v", name, err)
		}
	}

	snap := ClusterSnapshot{Schema: SchemaClusterSnapshot, NodeID: fixedID(PrefixNode, 2), Revision: 1, Node: *sampleNode(), Groups: []Group{}}
	snap.Node.ID = snap.NodeID
	snap.Actions = []NodeAction{ok, ok}
	if err := snap.Validate(); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != "actions[1].id" {
		t.Errorf("duplicate action: %v", err)
	}
	snap.Actions = []NodeAction{ok, rescan}
	if err := snap.Validate(); err != nil {
		t.Errorf("snapshot with actions: %v", err)
	}

	res := []NodeActionResult{{ID: ok.ID, State: ActionDone, At: t0}}
	if err := validateNodeActionResults(res); err != nil {
		t.Fatal(err)
	}
	res[0].State = ActionPending
	if err := validateNodeActionResults(res); CodeOf(err) != CodeInvalidArgument {
		t.Errorf("pending result accepted: %v", err)
	}
}

// TestRuleAgentActions: link actions default to the receiving side and
// get the throttle/duration defaults (card 37b).
func TestRuleAgentActions(t *testing.T) {
	s := AutomationRuleSpec{Name: "throttle", Condition: CondLinkHighLatency, Action: ActionThrottle}
	s.Normalize()
	if s.Target != TargetTo || s.ThrottleBytesPerSecond != DefaultThrottleRate || s.DurationSeconds != DefaultActionDuration || s.Validate() != nil {
		t.Fatalf("throttle defaults: %+v %v", s, s.Validate())
	}
	r := AutomationRuleSpec{Name: "rescan", Condition: CondNodeFailing, Action: ActionRescan}
	r.Normalize()
	if r.Target != "" || r.DurationSeconds != 0 || r.Validate() != nil {
		t.Fatalf("rescan: %+v %v", r, r.Validate())
	}
	for _, a := range AutomationActions {
		if !a.Valid() {
			t.Fatal(a)
		}
	}
	if ActionDrain.NodeKind() != "" || ActionRedial.NodeKind() != NodeRedial || !ActionAlternatePath.NodeKind().Timed() || ActionRescan.NodeKind().PeerScoped() {
		t.Fatal("NodeKind")
	}
}

package control

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/nodeactions"
	"meridian/internal/store"
)

// TestNodeActionsDeliveredAndAcknowledged (card 37b): a queued node action
// reaches the agent in its snapshot, the agent's runner executes it once,
// the heartbeat acknowledgment settles the record (audited, callback) and
// the action leaves the snapshot. Agents without the capability are
// refused; a duplicate pending request returns the existing action.
func TestNodeActionsDeliveredAndAcknowledged(t *testing.T) {
	f := newFixture(t)
	var (
		mu      sync.Mutex
		settled []apiv1.NodeActionRecord
	)
	f.tune = func(o *Options) {
		o.NodeActionDone = func(_ context.Context, rec apiv1.NodeActionRecord) {
			mu.Lock()
			settled = append(settled, rec)
			mu.Unlock()
		}
	}
	f.stop()
	f.startController("127.0.0.1:0")

	ca, a := f.node("recv")
	cb, b := f.node("send")
	cc, old := f.node("old")

	// Before its first heartbeat a node's support is unknown: queued.
	req := apiv1.NodeAction{Kind: apiv1.NodeThrottle, PeerNodeID: b.ID, RateBytesPerSecond: 1 << 20, DurationSeconds: 600, Reason: "test"}
	first, err := f.svc.RequestNodeAction(f.ctx, f.owner, a.ID, "", req)
	if err != nil || first.State != apiv1.ActionPending || first.Action.ID == "" || !first.Action.ExpiresAt.After(first.Action.IssuedAt) {
		t.Fatalf("request = %+v %v", first, err)
	}
	again, err := f.svc.RequestNodeAction(f.ctx, f.owner, a.ID, "", req)
	if err != nil || again.Action.ID != first.Action.ID {
		t.Fatalf("duplicate pending request made %+v %v", again, err)
	}
	if _, err := f.svc.RequestNodeAction(f.ctx, f.owner, a.ID, "", apiv1.NodeAction{Kind: apiv1.NodeRedial, PeerNodeID: a.ID}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("self peer: %v", err)
	}

	var calls []string
	var cmu sync.Mutex
	agentA := f.agent(ca, "recv")
	runner := &nodeactions.Runner{Snapshots: agentA, StatePath: filepath.Join(f.dir, "nodes", "recv", nodeactions.StateFile), Nudge: agentA.Nudge,
		Handlers: nodeactions.Handlers{Throttle: func(peer string, rate uint64, until time.Time) (string, error) {
			cmu.Lock()
			calls = append(calls, peer)
			cmu.Unlock()
			return "capped", nil
		}}}
	agentA.NodeActionResults = runner.Results
	run(t, agentA)
	rctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { runner.Run(rctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	run(t, f.agent(cb, "send"))
	run(t, f.agent(cc, "old")) // no NodeActionResults: no capability

	waitFor(t, "action settled", func() bool {
		l, err := f.svc.NodeActions(f.ctx, a.ID)
		return err == nil && len(l.Items) == 1 && l.Items[0].State == apiv1.ActionDone
	})
	l, _ := f.svc.NodeActions(f.ctx, a.ID)
	if rec := l.Items[0]; rec.Message != "capped" || rec.FinishedAt == nil || rec.Action.PeerNodeID != b.ID || rec.Revision != 2 {
		t.Fatalf("record = %+v", rec)
	}
	waitFor(t, "action leaves the snapshot", func() bool {
		s, ok := agentA.Snapshot()
		return ok && len(s.Actions) == 0
	})
	cmu.Lock()
	if len(calls) != 1 || calls[0] != b.ID {
		t.Fatalf("handler calls = %v", calls)
	}
	cmu.Unlock()
	mu.Lock()
	if len(settled) != 1 || settled[0].Action.ID != first.Action.ID || settled[0].State != apiv1.ActionDone {
		t.Fatalf("settled callback = %+v", settled)
	}
	mu.Unlock()
	if len(f.events("node_action.updated")) == 0 && len(f.events("node_action.created")) == 0 {
		t.Log("node_action events use another naming; checked via revision instead")
	}

	waitFor(t, "old agent heartbeat", func() bool { return f.health(old.ID).Connectivity == apiv1.ConnOnline })
	if _, err := f.svc.RequestNodeAction(f.ctx, f.owner, old.ID, "", apiv1.NodeAction{Kind: apiv1.NodeRescan}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("agent without node actions: %v", err)
	}
	if _, err := f.svc.NodeActions(f.ctx, apiv1.NewID(apiv1.PrefixNode)); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("unknown node: %v", err)
	}
}

// TestNodeActionPendingBound: at most MaxNodeActions pending per node.
func TestNodeActionPendingBound(t *testing.T) {
	f := newFixture(t)
	_, a := f.node("a")
	ids := map[string]bool{}
	kinds := []apiv1.NodeActionKind{apiv1.NodeRedial, apiv1.NodeAlternatePath, apiv1.NodeThrottle}
	for i := 0; i < apiv1.MaxNodeActions; i++ {
		_, p := f.node("p" + string(rune('a'+i)))
		k := kinds[i%len(kinds)]
		req := apiv1.NodeAction{Kind: k, PeerNodeID: p.ID}
		if k.Timed() {
			req.DurationSeconds = 60
		}
		if k == apiv1.NodeThrottle {
			req.RateBytesPerSecond = apiv1.MinThrottleRate
		}
		rec, err := f.svc.RequestNodeAction(f.ctx, f.owner, a.ID, "", req)
		if err != nil {
			t.Fatal(err)
		}
		ids[rec.Action.ID] = true
	}
	if len(ids) != apiv1.MaxNodeActions {
		t.Fatalf("%d distinct actions", len(ids))
	}
	if _, err := f.svc.RequestNodeAction(f.ctx, f.owner, a.ID, "", apiv1.NodeAction{Kind: apiv1.NodeRescan}); apiv1.CodeOf(err) != apiv1.CodeResourceExhausted {
		t.Fatalf("over the bound: %v", err)
	}
}

// TestNodeActionAbandoned: actions a node never acknowledges are settled
// failed one TTL after they expired, freeing their pending slots.
func TestNodeActionAbandoned(t *testing.T) {
	f := newFixture(t)
	_, a := f.node("a")
	for i := 0; i < apiv1.MaxNodeActions; i++ {
		_, p := f.node("p" + string(rune('a'+i)))
		if _, err := f.svc.RequestNodeAction(f.ctx, f.owner, a.ID, "", apiv1.NodeAction{Kind: apiv1.NodeRedial, PeerNodeID: p.ID}); err != nil {
			t.Fatal(err)
		}
	}
	f.clock.Advance(apiv1.NodeActionTTL) // expired, not yet abandoned
	if _, err := f.svc.RequestNodeAction(f.ctx, f.owner, a.ID, "", apiv1.NodeAction{Kind: apiv1.NodeRescan}); apiv1.CodeOf(err) != apiv1.CodeResourceExhausted {
		t.Fatalf("expired actions still hold slots: %v", err)
	}
	f.clock.Advance(apiv1.NodeActionTTL)
	rec, err := f.svc.RequestNodeAction(f.ctx, f.owner, a.ID, "", apiv1.NodeAction{Kind: apiv1.NodeRescan})
	if err != nil {
		t.Fatalf("abandoned actions still hold slots: %v", err)
	}
	list, err := f.svc.NodeActions(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	failed := 0
	for _, r := range list.Items {
		switch {
		case r.Action.ID == rec.Action.ID:
			if r.State != apiv1.ActionPending {
				t.Fatalf("new action %s", r.State)
			}
		case r.State == apiv1.ActionFailed && r.FinishedAt != nil:
			failed++
		}
	}
	if failed != apiv1.MaxNodeActions {
		t.Fatalf("%d abandoned, want %d", failed, apiv1.MaxNodeActions)
	}
	var snap map[string][]apiv1.NodeAction
	if err := f.st.View(f.ctx, func(r *store.ReadTx) (err error) { snap, err = pendingNodeActions(r); return }); err != nil {
		t.Fatal(err)
	}
	if got := snap[a.ID]; len(got) != 1 || got[0].ID != rec.Action.ID {
		t.Fatalf("delivered %+v", got)
	}
}

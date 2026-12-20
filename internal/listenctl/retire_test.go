package listenctl

import (
	"context"
	"slices"
	"sync"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
)

// TestPreviousNodeListenerRetires (ST5 follow-up): after a confirmed
// node_listen change with known servers that never reconnected, the
// previous node listener stays open, reopens after a restart, and closes
// when an operator closes it.
func TestPreviousNodeListenerRetires(t *testing.T) {
	known := func() []string { return []string{"node_a", "node_b"} }
	f := newFixture(t, Options{Known: known})
	old := f.file.NodeListen
	next := f.file
	next.NodeListen = freeAddr(t)
	res, err := f.svc.Apply(f.ctx, owner, change(next), f.file.Listen, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.Confirm(f.ctx, owner, res.Pending.ID, tcp(f.file.Listen), "")
	if err != nil {
		t.Fatal(err)
	}
	r := got.Retiring
	if r == nil || r.NodeListen != old || r.TrialID != res.Pending.ID || !slices.Equal(r.Pending, []string{"node_a", "node_b"}) {
		t.Fatalf("retiring %+v", r)
	}
	if !reachable(old) || !reachable(next.NodeListen) || f.nodes.Primary() != next.NodeListen {
		t.Fatalf("both node listeners must stay open, new one primary: %v %s", f.nodes.Addrs(), f.nodes.Primary())
	}
	// Endpoint tells nodes only the new listener.
	if ep := f.svc.Endpoint(); ep == nil || !slices.Equal(ep.Ports, []int{apiv1.PortOf(next.NodeListen)}) {
		t.Fatalf("endpoint %+v", ep)
	}
	// Another node listener change waits.
	next2 := next
	next2.NodeListen = freeAddr(t)
	if v := f.svc.Validate(f.ctx, change(next2)); v.OK {
		t.Fatalf("validation while retiring %+v", v)
	}

	// Restart: the previous listener reopens.
	f.nodes.Remove(old)
	waitFor(t, "previous listener down", func() bool { return !reachable(old) })
	rctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	again := New(auth.Static(f.st), Options{File: f.file, Dir: f.dir, API: f.api, Nodes: f.nodes, Known: known})
	go again.Run(rctx)
	<-again.Ready()
	waitFor(t, "previous listener reopened", func() bool { return reachable(old) })
	v, _ := again.Get(f.ctx)
	if v.Retiring == nil || len(v.Retiring.Pending) != 2 {
		t.Fatalf("after restart %+v", v.Retiring)
	}
	// A server no longer known is not waited for.
	known = func() []string { return []string{"node_b"} }
	again.opts.Known = known
	if v, _ := again.Get(f.ctx); !slices.Equal(v.Retiring.Pending, []string{"node_b"}) {
		t.Fatalf("pending %+v", v.Retiring)
	}

	// The operator closes it.
	if _, err := again.ClosePrevious(f.ctx, owner, "lt_other"); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("close other: %v", err)
	}
	v, err = again.ClosePrevious(f.ctx, owner, res.Pending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Retiring != nil || !slices.Equal(v.Bound.Nodes, []string{next.NodeListen}) {
		t.Fatalf("after close %+v %v", v.Retiring, v.Bound.Nodes)
	}
	waitFor(t, "previous listener closed", func() bool { return !reachable(old) })
	if v := again.Validate(f.ctx, change(next2)); !v.OK {
		t.Fatalf("validation after close %+v", v)
	}
}
// TestRetiringClosesWhenPendingRemoved: when every pending server leaves
// the fleet (none will ever poll again), the periodic check closes the
// previous node listener by itself.
func TestRetiringClosesWhenPendingRemoved(t *testing.T) {
	var mu sync.Mutex
	ids := []string{"node_a"}
	known := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(ids) }
	f := newFixture(t, Options{Known: known})
	old := f.file.NodeListen
	next := f.file
	next.NodeListen = freeAddr(t)
	res, err := f.svc.Apply(f.ctx, owner, change(next), f.file.Listen, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := f.svc.Confirm(f.ctx, owner, res.Pending.ID, tcp(f.file.Listen), ""); err != nil || got.Retiring == nil {
		t.Fatalf("confirm %+v %v", got.Retiring, err)
	}
	mu.Lock()
	ids = nil
	mu.Unlock()
	f.svc.checkRetiring(f.ctx)
	if v, _ := f.svc.Get(f.ctx); v.Retiring != nil {
		t.Fatalf("still retiring %+v", v.Retiring)
	}
	waitFor(t, "previous listener closed", func() bool { return !reachable(old) })
}


// TestNodeListenCloseWithoutKnown: without Options.Known the previous node
// listener closes at confirmation (no server to wait for).
func TestNodeListenCloseWithoutKnown(t *testing.T) {
	f := newFixture(t, Options{})
	old := f.file.NodeListen
	next := f.file
	next.NodeListen = freeAddr(t)
	res, err := f.svc.Apply(f.ctx, owner, change(next), f.file.Listen, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.Confirm(f.ctx, owner, res.Pending.ID, tcp(f.file.Listen), "")
	if err != nil || got.Retiring != nil || !slices.Equal(f.nodes.Addrs(), []string{next.NodeListen}) {
		t.Fatalf("confirm %+v %v %v", got.Retiring, f.nodes.Addrs(), err)
	}
	waitFor(t, "old node listener closed", func() bool { return !reachable(old) })
}

// TestPeerProbeRequests (ST5 follow-up): a node listener trial reported by
// one node is handed to a sample of other probing nodes, woken at once;
// their answers show in the trial status; a peer that never answers shows
// no_answer only after the timeout.
func TestPeerProbeRequests(t *testing.T) {
	var woken []string
	f := newFixture(t, Options{ProbePeers: func() []string { return []string{"node_a", "node_b", "node_c", "node_d", "node_t"} },
		WakeNodes: func(ids []string) { woken = append(woken, ids...) },
		Probe:     func(context.Context, string) error { return nil }})
	hb := apiv1.Heartbeat{PeerAddress: "10.0.0.7:7000", ListenTrials: []apiv1.NodeListenTrialReport{{Key: apiv1.NodeKeyListenEdge,
		From: ":8080", To: "0.0.0.0:8081", State: apiv1.NodeListenTrial}}}
	f.svc.Observed(f.ctx, apiv1.NodeIdentity{ID: "node_t"}, hb, "192.0.2.1:5555")
	if len(woken) != apiv1.ListenPeerSample || slices.Contains(woken, "node_t") {
		t.Fatalf("woken %v", woken)
	}
	// The same report again asks nobody new.
	f.svc.Observed(f.ctx, apiv1.NodeIdentity{ID: "node_t"}, hb, "192.0.2.1:5555")
	if len(woken) != apiv1.ListenPeerSample {
		t.Fatalf("woken again %v", woken)
	}
	reqs := f.svc.ListenProbes(woken[0])
	if len(reqs) != 1 || reqs[0].Addr != "10.0.0.7:8081" {
		t.Fatalf("requests %+v", reqs)
	}
	if got := f.svc.ListenProbes("node_t"); len(got) != 0 {
		t.Fatalf("target asked to probe itself %+v", got)
	}
	// One peer answers reachable, one unreachable, one not at all.
	f.svc.Observed(f.ctx, apiv1.NodeIdentity{ID: woken[0]}, apiv1.Heartbeat{ListenProbeResults: []apiv1.ListenProbeResult{{ID: reqs[0].ID, OK: true}}}, "192.0.2.2:1")
	r1 := f.svc.ListenProbes(woken[1])
	f.svc.Observed(f.ctx, apiv1.NodeIdentity{ID: woken[1]}, apiv1.Heartbeat{ListenProbeResults: []apiv1.ListenProbeResult{{ID: r1[0].ID, Message: "refused"}}}, "192.0.2.3:1")
	// An answer from the wrong node is ignored.
	r2 := f.svc.ListenProbes(woken[2])
	f.svc.Observed(f.ctx, apiv1.NodeIdentity{ID: woken[0]}, apiv1.Heartbeat{ListenProbeResults: []apiv1.ListenProbeResult{{ID: r2[0].ID, OK: true}}}, "192.0.2.2:1")
	if len(f.svc.ListenProbes(woken[0])) != 0 || len(f.svc.ListenProbes(woken[2])) != 1 {
		t.Fatal("answered probes must not be requested again")
	}
	v, _ := f.svc.Get(f.ctx)
	if len(v.NodeTrials) != 1 || len(v.NodeTrials[0].PeerProbes) != 3 {
		t.Fatalf("trials %+v", v.NodeTrials)
	}
	states := map[string]string{}
	for _, p := range v.NodeTrials[0].PeerProbes {
		states[p.PeerNodeID] = p.State
	}
	if states[woken[0]] != apiv1.ListenProbeReachable || states[woken[1]] != apiv1.ListenProbeUnreachable || states[woken[2]] != apiv1.ListenProbePending {
		t.Fatalf("states %v", states)
	}
	// The trial ends: its probes go.
	f.svc.Observed(f.ctx, apiv1.NodeIdentity{ID: "node_t"}, apiv1.Heartbeat{}, "192.0.2.1:5555")
	if len(f.svc.ListenProbes(woken[2])) != 0 {
		t.Fatal("probes of a finished trial must be dropped")
	}
}

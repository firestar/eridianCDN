package routing

import (
	"fmt"
	"testing"

	apiv1 "meridian/api/v1"
)

func TestStrategies(t *testing.T) {
	var w wrrState
	cands := []candidate{
		{NodeID: "node_c", Conns: 1, Util: 0.50, Weight: 1},
		{NodeID: "node_a", Conns: 9, Util: 0.10, Weight: 3},
		{NodeID: "node_b", Conns: 0, Util: 0.80, Weight: 1},
	}
	if c := w.pick(apiv1.StrategyLeastUtilization, cands, "r", "x"); c.NodeID != "node_a" {
		t.Fatalf("least utilization picked %s", c.NodeID)
	}
	if c := w.pick(apiv1.StrategyLeastConnections, cands, "r", "x"); c.NodeID != "node_b" {
		t.Fatalf("least connections picked %s", c.NodeID)
	}
	// Ties fall back to the other metric, then node ID.
	tie := []candidate{{NodeID: "node_b", Conns: 2, Util: 0.1}, {NodeID: "node_a", Conns: 2, Util: 0.1}}
	if c := w.pick(apiv1.StrategyLeastConnections, tie, "r", "x"); c.NodeID != "node_a" {
		t.Fatalf("tie picked %s", c.NodeID)
	}

	// Smooth weighted round robin: 3:1:1 over five turns, interleaved.
	counts := map[string]int{}
	seq := ""
	for i := 0; i < 10; i++ {
		c := w.pick(apiv1.StrategyWeightedRoundRobin, cands, "wrr", "x")
		counts[c.NodeID]++
		seq += c.NodeID[5:]
	}
	if counts["node_a"] != 6 || counts["node_b"] != 2 || counts["node_c"] != 2 {
		t.Fatalf("weighted round robin counts %v (%s)", counts, seq)
	}
	if seq[:5] == "aaabc" || seq[:3] == "aaa" {
		t.Fatalf("round robin not smooth: %s", seq)
	}
	w.forget(map[string]bool{})
	if len(w.cur) != 0 {
		t.Fatal("forget kept state")
	}

	// Consistent hash: stable per key; removing an edge moves only the
	// keys it held.
	all := []candidate{{NodeID: "node_a"}, {NodeID: "node_b"}, {NodeID: "node_c"}, {NodeID: "node_d"}}
	first := map[string]string{}
	spread := map[string]int{}
	for i := 0; i < 400; i++ {
		k := fmt.Sprintf("img/%d.jpg", i)
		c := w.pick(apiv1.StrategyConsistentHash, all, "r", k)
		if again := w.pick(apiv1.StrategyConsistentHash, all, "r", k); again.NodeID != c.NodeID {
			t.Fatal("consistent hash not stable")
		}
		first[k] = c.NodeID
		spread[c.NodeID]++
	}
	for _, n := range all {
		if spread[n.NodeID] < 50 {
			t.Fatalf("consistent hash badly spread: %v", spread)
		}
	}
	for k, n := range first {
		c := w.pick(apiv1.StrategyConsistentHash, all[1:], "r", k)
		if n != "node_a" && c.NodeID != n {
			t.Fatalf("key %s moved from %s to %s although %s stayed", k, n, c.NodeID, n)
		}
	}
}

func TestEdgeLabel(t *testing.T) {
	for _, c := range []struct {
		name, host, want string
	}{
		{"sfo-edge-01", "x.internal", "sfo-edge-01"},
		{"SFO-Edge-02", "x.internal", "sfo-edge-02"},
		{"edge 3 (rack 4)", "sfo-edge-03.example.internal", "sfo-edge-03"},
		{"edge_4", "10", ""},
	} {
		if got := apiv1.EdgeLabel(apiv1.NodeIdentity{Name: c.name, Hostname: c.host}); got != c.want {
			t.Errorf("EdgeLabel(%q, %q) = %q, want %q", c.name, c.host, got, c.want)
		}
	}
}

package placement

import (
	"fmt"
	"slices"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

func ids(n int, prefix string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("node_%s%02d", prefix, i)
	}
	return out
}

func zoneMembers(site string, nodes []string, role apiv1.ShareRole) []Member {
	out := make([]Member, len(nodes))
	for i, id := range nodes {
		out[i] = Member{NodeID: id, SiteID: site, Role: role}
	}
	return out
}

func paths(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("dir%d/file-%05d.bin", i%7, i)
	}
	return out
}

// Every node computes the same holders, independent of member order.
func TestStableAcrossOrder(t *testing.T) {
	ms := append(zoneMembers("site_a", ids(6, "a"), apiv1.ShareReadWrite), zoneMembers("site_b", ids(5, "b"), apiv1.ShareReceiveOnly)...)
	rev := slices.Clone(ms)
	slices.Reverse(rev)
	pol := &apiv1.SharePlacement{Copies: 2}
	p1, p2 := New(pol, ms), New(pol, rev)
	if p1.Fingerprint() != p2.Fingerprint() {
		t.Fatal("fingerprint depends on member order")
	}
	for _, f := range paths(500) {
		for _, site := range []string{"site_a", "site_b"} {
			a, b := p1.Targets(site, f), p2.Targets(site, f)
			if !slices.Equal(a, b) || len(a) != 2 {
				t.Fatalf("%s %s: %v vs %v", site, f, a, b)
			}
			for _, id := range a {
				if !p1.IsTarget(id, f) {
					t.Fatalf("%s not target of %s", id, f)
				}
			}
		}
	}
}

// Copies spread evenly over a zone's members.
func TestSpread(t *testing.T) {
	nodes := ids(10, "a")
	p := New(&apiv1.SharePlacement{Copies: 3}, zoneMembers("s", nodes, apiv1.ShareReceiveOnly))
	count := map[string]int{}
	files := paths(6000)
	for _, f := range files {
		for _, id := range p.Targets("s", f) {
			count[id]++
		}
	}
	want := len(files) * 3 / len(nodes) // 1800
	for _, id := range nodes {
		if c := count[id]; c < want*85/100 || c > want*115/100 {
			t.Errorf("%s holds %d, want about %d", id, c, want)
		}
	}
}

// Losing a member moves only the files it held; each moves to one
// substitute and every other holder stays.
func TestNodeLossMovesOnlyItsFiles(t *testing.T) {
	nodes := ids(8, "a")
	ms := zoneMembers("s", nodes, apiv1.ShareReadWrite)
	pol := &apiv1.SharePlacement{Copies: 2}
	before := New(pol, ms)
	ms[3].Lost = true
	after := New(pol, ms)
	if before.Fingerprint() == after.Fingerprint() {
		t.Fatal("loss did not change the fingerprint")
	}
	moved := 0
	for _, f := range paths(3000) {
		b, a := before.Targets("s", f), after.Targets("s", f)
		if len(a) != 2 || slices.Contains(a, nodes[3]) {
			t.Fatalf("%s: lost node still a target: %v", f, a)
		}
		if !slices.Contains(b, nodes[3]) {
			if !slices.Equal(b, a) {
				t.Fatalf("%s moved without losing a holder: %v -> %v", f, b, a)
			}
			continue
		}
		moved++
		kept := 0
		for _, id := range b {
			if slices.Contains(a, id) {
				kept++
			}
		}
		if kept != 1 {
			t.Fatalf("%s: survivors not kept: %v -> %v", f, b, a)
		}
	}
	if moved < 3000*2/8*80/100 || moved > 3000*2/8*120/100 {
		t.Errorf("moved %d files, want about %d", moved, 3000*2/8)
	}
	// Recovery: the returning node takes back exactly its files.
	ms[3].Lost = false
	back := New(pol, ms)
	for _, f := range paths(300) {
		if !slices.Equal(before.Targets("s", f), back.Targets("s", f)) {
			t.Fatalf("%s: placement after recovery differs", f)
		}
	}
}

// Adding a member takes about 1/n of each zone's copies and moves nothing
// else (churn).
func TestJoinChurn(t *testing.T) {
	nodes := ids(9, "a")
	pol := &apiv1.SharePlacement{Copies: 1}
	before := New(pol, zoneMembers("s", nodes[:8], apiv1.ShareReceiveOnly))
	after := New(pol, zoneMembers("s", nodes, apiv1.ShareReceiveOnly))
	moved := 0
	for _, f := range paths(4000) {
		b, a := before.Targets("s", f), after.Targets("s", f)
		if !slices.Equal(a, b) {
			if a[0] != nodes[8] {
				t.Fatalf("%s moved between old members: %v -> %v", f, b, a)
			}
			moved++
		}
	}
	if moved < 4000/9*80/100 || moved > 4000/9*120/100 {
		t.Errorf("join moved %d files, want about %d", moved, 4000/9)
	}
}

func TestFiltersAndRoles(t *testing.T) {
	ms := []Member{
		{NodeID: "node_1", SiteID: "site_a", Role: apiv1.ShareReadWrite, GroupIDs: []string{"grp_ssd"}},
		{NodeID: "node_2", SiteID: "site_a", Role: apiv1.ShareReceiveOnly, GroupIDs: []string{"grp_hdd"}},
		{NodeID: "node_3", SiteID: "site_a", Role: apiv1.ShareSendOnly, GroupIDs: []string{"grp_ssd"}},
		{NodeID: "node_4", SiteID: "site_b", Role: apiv1.ShareReceiveOnly, GroupIDs: []string{"grp_ssd"}},
		{NodeID: "node_5", Role: apiv1.ShareReceiveOnly},
	}
	p := New(&apiv1.SharePlacement{Copies: 0, SiteIDs: []string{"site_a"}, GroupIDs: []string{"grp_ssd"}}, ms)
	for id, want := range map[string]bool{"node_1": true, "node_2": false, "node_3": false, "node_4": false, "node_5": false} {
		if p.Eligible(id) != want || p.IsTarget(id, "x") != want {
			t.Errorf("%s eligible %v, want %v", id, p.Eligible(id), want)
		}
	}
	if p.Hashed() || p.Copies(p.Zone("site_a")) != 1 || p.Copies(p.Zone("site_b")) != 0 {
		t.Errorf("copies a=%d b=%d", p.Copies(p.Zone("site_a")), p.Copies(p.Zone("site_b")))
	}
	// No policy: every receiving member keeps everything, send_only none.
	full := New(nil, ms)
	for _, m := range ms {
		if full.IsTarget(m.NodeID, "x") != m.Role.Receives() {
			t.Errorf("full: %s", m.NodeID)
		}
	}
	if z := full.Zone(""); z == nil || len(z.Available) != 1 {
		t.Errorf("unassigned zone %+v", z)
	}
}

// Fewer available members than copies: every available member holds
// everything; nothing is targeted at lost members.
func TestInsufficientMembers(t *testing.T) {
	ms := zoneMembers("s", ids(3, "a"), apiv1.ShareReceiveOnly)
	ms[1].Lost = true
	p := New(&apiv1.SharePlacement{Copies: 3}, ms)
	z := p.Zone("s")
	if p.Copies(z) != 2 {
		t.Fatalf("copies %d", p.Copies(z))
	}
	for _, f := range paths(50) {
		if got := p.Targets("s", f); len(got) != 2 || slices.Contains(got, ms[1].NodeID) {
			t.Fatalf("%s: %v", f, got)
		}
	}
	rep := func(b int64) *apiv1.ShareReport {
		return &apiv1.ShareReport{State: apiv1.MemberActive, Bytes: b, Files: 10, FreeBytes: 1 << 30}
	}
	st := Status(apiv1.NewID(apiv1.PrefixShare), &apiv1.SharePlacement{Copies: 3}, []StatusMember{
		{Member: ms[0], Report: rep(1000)}, {Member: ms[1], LostReason: apiv1.LostOffline}, {Member: ms[2], Report: rep(400)},
	}, map[string]string{"s": "SFO"}, time.Unix(0, 0))
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	pz := st.Zones[0]
	if !st.UnderReplicated || st.InsufficientZones != 1 || !pz.Insufficient || pz.EffectiveCopies != 2 || pz.Copies != 3 ||
		pz.Available != 2 || pz.Lost != 1 || pz.SiteName != "SFO" || st.Mode != apiv1.PlacementHashed {
		t.Fatalf("status %+v", st)
	}
	// Full replication is priced over the two available members, like the plan.
	if st.LogicalBytes != 1000 || pz.PlannedBytes != 2000 || st.FullBytes != 2000 || pz.Nodes[0].ExpectedBytes != 1000 || pz.Nodes[1].ExpectedBytes != 0 {
		t.Fatalf("capacity %+v", st)
	}
}

// Capacity plan: expected bytes per member and over-capacity detection
// under disk pressure.
func TestCapacityPlan(t *testing.T) {
	ms := zoneMembers("s", ids(4, "a"), apiv1.ShareReceiveOnly)
	members := make([]StatusMember, len(ms))
	for i := range ms {
		members[i] = StatusMember{Member: ms[i], Report: &apiv1.ShareReport{State: apiv1.MemberActive, Bytes: 100, FreeBytes: 1 << 40}}
	}
	members[0].Report.Bytes = 8000 // origin holds everything
	members[3].Report.FreeBytes = 100
	st := Status("share_x", &apiv1.SharePlacement{Copies: 2}, members, nil, time.Now())
	pz := st.Zones[0]
	// 8000 bytes * 2 copies / 4 members.
	if pz.Nodes[1].ExpectedBytes != 4000 || pz.PlannedBytes != 16000 || st.FullBytes != 32000 {
		t.Fatalf("plan %+v", pz)
	}
	if !pz.Nodes[3].OverCapacity || pz.Nodes[1].OverCapacity || pz.Nodes[0].OverCapacity || st.OverCapacityNodes != 1 {
		t.Fatalf("over capacity %+v", pz.Nodes)
	}
	full := Status("share_x", nil, members, nil, time.Now())
	if full.Mode != apiv1.PlacementFull || full.Zones[0].Nodes[1].ExpectedBytes != 8000 || full.PlannedBytes != 32000 {
		t.Fatalf("full plan %+v", full.Zones[0])
	}
}

func TestLostReason(t *testing.T) {
	cases := []struct {
		conn  apiv1.Connectivity
		state apiv1.MemberState
		want  string
	}{
		{"", "", apiv1.LostNeverConnected},
		{apiv1.ConnUnknown, apiv1.MemberActive, apiv1.LostNeverConnected},
		{apiv1.ConnOffline, apiv1.MemberActive, apiv1.LostOffline},
		{apiv1.ConnStale, apiv1.MemberActive, ""},
		{apiv1.ConnOnline, apiv1.MemberUnavailable, apiv1.LostFolder},
		{apiv1.ConnOnline, apiv1.MemberRejected, apiv1.LostFolder},
		{apiv1.ConnOnline, apiv1.MemberPaused, ""},
		{apiv1.ConnOnline, "", ""},
	}
	for _, c := range cases {
		if got := LostReason(c.conn, c.state); got != c.want {
			t.Errorf("%q/%q: %q, want %q", c.conn, c.state, got, c.want)
		}
	}
}

func BenchmarkTop(b *testing.B) {
	nodes := ids(50, "a")
	for i := 0; i < b.N; i++ {
		Top("some/path/file.bin", nodes, 3)
	}
}

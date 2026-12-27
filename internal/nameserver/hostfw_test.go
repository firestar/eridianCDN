package nameserver

import (
	"context"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestHostFirewallFollowsSwitch (card B11): the HostFirewall hook hears
// the switch once per change: on when the snapshot names this server a
// nameserver, off when it no longer does; nothing before a snapshot.
func TestHostFirewallFollowsSwitch(t *testing.T) {
	ctx := context.Background()
	snaps := &fakeSnaps{}
	var got []bool
	n := &Node{Snapshots: snaps, Fetch: (&fakeController{}).fetch, Dir: t.TempDir(), Server: &Server{RateLimit: -1},
		HostFirewall: func(on bool) { got = append(got, on) }}
	defer n.Server.Close()
	n.Step(ctx) // no snapshot yet: the last state stays
	if len(got) != 0 {
		t.Fatalf("before a snapshot: %v", got)
	}
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0"})
	n.Step(ctx)
	n.Step(ctx)
	snaps.set(nil)
	n.Step(ctx)
	n.Step(ctx)
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0"})
	n.Step(ctx)
	if !slices.Equal(got, []bool{true, false, true}) {
		t.Fatalf("calls: %v", got)
	}
}

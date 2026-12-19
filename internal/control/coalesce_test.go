package control

import (
	"fmt"
	"sync"
	"testing"

	apiv1 "meridian/api/v1"
)

// TestConcurrentWritesPublishTheirEffect (card 40): writers share snapshot
// rebuilds (reconcileCovering) instead of queueing one each, yet every
// write is in the affected node's snapshot when its call returns.
func TestConcurrentWritesPublishTheirEffect(t *testing.T) {
	f := newFixture(t)
	const writers, rounds = 8, 10
	groups := make([]apiv1.Group, writers)
	nodes := make([]apiv1.NodeIdentity, writers)
	for i := range writers {
		g, err := f.svc.CreateGroup(f.ctx, f.owner, apiv1.GroupRequest{Name: fmt.Sprintf("g%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		groups[i] = g
		_, n := f.node(fmt.Sprintf("node-%d", i))
		if n, err = f.svc.SetAssignment(f.ctx, f.owner, n.ID, n.Revision, apiv1.NodeAssignment{GroupIDs: []string{g.ID}}); err != nil {
			t.Fatal(err)
		}
		nodes[i] = n
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g := groups[i]
			for k := range rounds {
				desc := fmt.Sprintf("round %d", k)
				var err error
				if g, err = f.svc.UpdateGroup(f.ctx, f.owner, g.ID, g.Revision, apiv1.GroupRequest{Name: g.Name, Description: desc}); err != nil {
					errs <- err
					return
				}
				snap, ok := f.svc.Snapshot(nodes[i].ID)
				if !ok || len(snap.Groups) != 1 || snap.Groups[0].Description != desc {
					errs <- fmt.Errorf("writer %d round %d: snapshot groups %+v", i, k, snap.Groups)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	// Nothing new since the last rebuild: no further rebuild is needed.
	f.svc.recMu.Lock()
	before := f.svc.lastSeq
	f.svc.recMu.Unlock()
	if err := f.svc.reconcileCovering(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.svc.builtSeq.Load() != before {
		t.Fatalf("built seq moved from %d to %d without writes", before, f.svc.builtSeq.Load())
	}
}

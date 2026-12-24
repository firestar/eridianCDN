package control

import (
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// TestLogDropsRebuildNothing: a busy edge drops log lines in every
// heartbeat; that must not make a rebuild in progress ask for another.
func TestLogDropsRebuildNothing(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("sfo-edge-01")
	beat := func(rep apiv1.EdgeReport) (moved bool) {
		hb := heartbeat(n, "boot-aaaaaaaa", 1, 0)
		hb.Roles, hb.Edge = []apiv1.Role{apiv1.RoleEdge}, &rep
		f.svc.mu.Lock()
		defer f.svc.mu.Unlock()
		was := f.svc.edgeGen
		f.svc.observeEdgeLocked(f.svc.nodes[n.ID], &hb)
		return f.svc.edgeGen != was
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	guards := []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}
	if !beat(apiv1.EdgeReport{Features: guards}) {
		t.Error("the first report does not count")
	}
	if beat(apiv1.EdgeReport{Features: guards, LogDropped: 5}) {
		t.Error("dropped log lines count as a change of features")
	}
	if rep, _ := f.svc.EdgeReport(n.ID); rep.LogDropped != 5 {
		t.Errorf("report %+v", rep)
	}
	if !beat(apiv1.EdgeReport{Features: guards, LogDropped: 6, GeoIPSHA256: "a"}) {
		t.Error("a loaded database does not count")
	}
	if beat(apiv1.EdgeReport{Features: guards, LogDropped: 6, GeoIPSHA256: "b"}) {
		t.Error("another version of the database counts")
	}
	if !beat(apiv1.EdgeReport{LogDropped: 6, GeoIPSHA256: "b"}) {
		t.Error("a lost feature does not count")
	}
}

// TestFailedWriteRebuildsAgain: when the new snapshots cannot be stored,
// the changed report must not be forgotten.
func TestFailedWriteRebuildsAgain(t *testing.T) {
	f := newFixture(t)
	f.stop()
	f.stop = func() {}
	f.store(apiv1.ResourceNode, gid(apiv1.PrefixNode, 1), goldenState().nodes[0])
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("ALTER TABLE control_nodes RENAME TO control_nodes_away")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.svc.edgeDirty.Store(true)
	if err := f.svc.Reconcile(f.ctx); err == nil {
		t.Fatal("the write did not fail")
	}
	if !f.svc.edgeDirty.Load() {
		t.Error("the change is forgotten")
	}
}

package control

import (
	"testing"

	apiv1 "eridian/api/v1"
)

// TestRenameNode: a rename reaches the node's snapshot, moves its edge
// label, is audited, and refuses another node's name or edge label, stale
// revisions and invalid names.
func TestRenameNode(t *testing.T) {
	f := newFixture(t)
	c, n := f.node("sfo-edge-01")
	_, other := f.node("sfo-edge-02")
	a := f.agent(c, "sfo-edge-01")
	run(t, a)
	waitFor(t, "first snapshot", snapshotWhere(a, func(s apiv1.ClusterSnapshot) bool { return s.Revision >= 1 }))

	req := func(name string) apiv1.NodeRename {
		return apiv1.NodeRename{Schema: apiv1.SchemaNodeRename, Name: name}
	}
	rev := f.current(n.ID).Revision
	_, err := f.svc.RenameNode(f.ctx, f.owner, n.ID, rev+5, req("sfo-1"))
	wantCode(t, err, apiv1.CodeRevisionMismatch)
	_, err = f.svc.RenameNode(f.ctx, f.owner, n.ID, rev, req(""))
	wantCode(t, err, apiv1.CodeInvalidArgument)
	_, err = f.svc.RenameNode(f.ctx, f.owner, n.ID, rev, req("a\tb"))
	wantCode(t, err, apiv1.CodeInvalidArgument)
	// Another node's name, in any case, and its edge label.
	_, err = f.svc.RenameNode(f.ctx, f.owner, n.ID, rev, req("SFO-EDGE-02"))
	wantCode(t, err, apiv1.CodeAlreadyExists)
	if _, err := f.svc.RenameNode(f.ctx, f.owner, other.ID, f.current(other.ID).Revision, req("Edge Two")); err != nil {
		t.Fatal(err)
	}
	// "Edge Two" is no DNS label: sfo-edge-02 keeps its host name's label.
	_, err = f.svc.RenameNode(f.ctx, f.owner, n.ID, rev, req("sfo-edge-02"))
	wantCode(t, err, apiv1.CodeAlreadyExists)

	got, err := f.svc.RenameNode(f.ctx, f.owner, n.ID, rev, req("sfo-1"))
	if err != nil || got.Name != "sfo-1" || got.Revision != rev+1 || apiv1.EdgeLabel(got) != "sfo-1" {
		t.Fatalf("rename: %v %+v", err, got)
	}
	waitFor(t, "rename pushed", snapshotWhere(a, func(s apiv1.ClusterSnapshot) bool { return s.Node.Name == "sfo-1" }))
	// Unchanged: no new revision.
	if same, err := f.svc.RenameNode(f.ctx, f.owner, n.ID, got.Revision, req("sfo-1")); err != nil || same.Revision != got.Revision {
		t.Fatalf("no-op rename: %v %+v", err, same)
	}
	evs := f.events("node.renamed")
	if len(evs) != 2 || evs[1].Subject.ID != n.ID || evs[1].Actor != f.owner || evs[1].Revision != rev+1 {
		t.Fatalf("audit: %+v", evs)
	}
}

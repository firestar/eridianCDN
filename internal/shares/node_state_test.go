package shares

import (
	"os"
	"path/filepath"
	"testing"

	apiv1 "meridian/api/v1"
)

// TestNodeStatePersists: after an agent restart a receiving share whose
// folder vanished (unmounted volume) stays a root reported unavailable and
// is never recreated empty; a brand-new membership is created.
func TestNodeStatePersists(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state", "shares.json")
	dir := filepath.Join(base, "vol", "web")
	os.MkdirAll(dir, 0o755)
	id := apiv1.NewID(apiv1.PrefixShare)
	sh := nodeShare(id, apiv1.ShareReceiveOnly, filepath.Clean(dir), 1)
	snaps := &fakeSnaps{}
	snaps.set(sh)
	n := &Node{Snapshots: snaps, StateFile: state}
	n.Evaluate()
	if reportMap(n)[id].State != apiv1.MemberActive {
		t.Fatalf("first run: %+v", n.Reports())
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("state not written: %v", err)
	}
	os.RemoveAll(filepath.Join(base, "vol", "web"))

	restarted := &Node{Snapshots: snaps, StateFile: state}
	rep := reportMap(restarted)
	if rep[id].State != apiv1.MemberUnavailable {
		t.Fatalf("after restart: %+v", rep[id])
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("vanished folder was recreated")
	}
	if got := rootIDs(restarted); len(got) != 1 || got[0] != id {
		t.Fatalf("root dropped: %v", got)
	}
	// Moving the membership to a new folder is a new acceptance: created.
	moved := nodeShare(id, apiv1.ShareReceiveOnly, filepath.Join(base, "vol", "web2"), 2)
	snaps.set(moved)
	restarted.Evaluate()
	if r := reportMap(restarted)[id]; r.State != apiv1.MemberActive || r.MemberRevision != 2 {
		t.Fatalf("moved: %+v", r)
	}
}

// TestNodeStateSurvivesMissingSnapshot: a restart without a readable
// snapshot must not forget accepted folders, or the vanished folder would
// be recreated empty when the controller's snapshot arrives.
func TestNodeStateSurvivesMissingSnapshot(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state", "shares.json")
	dir := filepath.Join(base, "vol", "web")
	os.MkdirAll(dir, 0o755)
	id := apiv1.NewID(apiv1.PrefixShare)
	sh := nodeShare(id, apiv1.ShareReceiveOnly, filepath.Clean(dir), 1)
	snaps := &fakeSnaps{}
	snaps.set(sh)
	(&Node{Snapshots: snaps, StateFile: state}).Evaluate()
	os.RemoveAll(dir)

	empty := &fakeSnaps{}
	n := &Node{Snapshots: empty, StateFile: state}
	n.Evaluate()
	empty.set(sh)
	n.Evaluate()
	if r := reportMap(n)[id]; r.State != apiv1.MemberUnavailable {
		t.Fatalf("after snapshot arrives: %+v", r)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("vanished folder was recreated")
	}
}

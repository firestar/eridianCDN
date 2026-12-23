package nodesettings

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/urlsign"
)

type fakeKeys struct {
	keys  map[string]apiv1.URLKeyMaterial
	down  bool
	asked [][]string
}

func (f *fakeKeys) FetchURLKeys(_ context.Context, ids []string) (apiv1.URLKeyBundle, error) {
	f.asked = append(f.asked, ids)
	if f.down {
		return apiv1.URLKeyBundle{}, errors.New("controller unreachable")
	}
	var b apiv1.URLKeyBundle
	for _, id := range ids {
		if k, ok := f.keys[id]; ok {
			b.Keys = append(b.Keys, k)
		} else {
			b.Missing = append(b.Missing, id)
		}
	}
	return b, nil
}

// TestURLKeysFollowTheSnapshot: keys are fetched once, dropped at once when
// the snapshot no longer names them (also without the controller), and
// asked for again while missing.
func TestURLKeysFollowTheSnapshot(t *testing.T) {
	mat := func(id string, rev uint64, b byte) apiv1.URLKeyMaterial {
		return apiv1.URLKeyMaterial{ID: id, Revision: rev, Key: urlsign.FormatKey(bytes.Repeat([]byte{b}, 32))}
	}
	src := &fakeKeys{keys: map[string]apiv1.URLKeyMaterial{"k1": mat("k1", 1, 1), "k2": mat("k2", 1, 2)}}
	snaps := &fakeSnaps{ch: make(chan struct{})}
	var logs bytes.Buffer
	a := &Applier{Snapshots: snaps, URLKeys: &URLKeys{}, URLKeySource: src, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	sync := func(m apiv1.MembershipState, refs ...apiv1.NodeURLKey) bool {
		snaps.snap = apiv1.ClusterSnapshot{Node: apiv1.NodeIdentity{Membership: m}, URLKeys: refs}
		return a.Sync(context.Background())
	}
	held := func(what string, want ...byte) {
		t.Helper()
		var got []byte
		for _, id := range []string{"k1", "k2"} {
			if k, ok := a.URLKeys.URLKey(id); ok {
				got = append(got, k[0])
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: holds %v, want %v", what, got, want)
		}
	}
	const ok = apiv1.MembershipApproved
	r1, r2 := apiv1.NodeURLKey{ID: "k1", Revision: 1}, apiv1.NodeURLKey{ID: "k2", Revision: 1}
	if sync(ok, r1) {
		t.Error("pending after a complete fetch")
	}
	held("first key", 1)
	sync(ok, r1)
	if len(src.asked) != 1 {
		t.Errorf("fetched again: %v", src.asked)
	}
	sync(ok, r1, r2)
	held("second key", 1, 2)
	if !slices.Equal(src.asked[len(src.asked)-1], []string{"k2"}) {
		t.Errorf("asked for %v", src.asked)
	}
	// Without the controller: what is held stays, what is gone goes.
	src.down = true
	if sync(ok, r2) {
		t.Error("nothing is missing")
	}
	held("first key removed", 2)
	if !sync(ok, r1, r2) {
		t.Error("a failed fetch is not retried")
	}
	held("controller away", 2)
	// Another revision is another key: the old one opens nothing.
	if !sync(ok, apiv1.NodeURLKey{ID: "k2", Revision: 2}) {
		t.Error("a new revision is not fetched")
	}
	held("replaced key")
	src.down = false
	if !sync(ok, apiv1.NodeURLKey{ID: "k2", Revision: 2}) { // the controller answers with the old one
		t.Error("an old revision was accepted")
	}
	held("old revision")
	src.keys["k2"] = mat("k2", 2, 9)
	if a.Sync(context.Background()) {
		t.Error("still pending")
	}
	held("new revision", 9)
	// Unusable material is not held.
	src.keys["k1"] = apiv1.URLKeyMaterial{ID: "k1", Revision: 1, Key: "c2hvcnQ"}
	if !sync(ok, r1) {
		t.Error("unusable key not retried")
	}
	held("unusable")
	src.keys["k1"] = mat("k1", 1, 1)
	sync(ok, r1)
	held("usable again", 1)
	sync(apiv1.MembershipRevoked, r1)
	held("revoked")
	for _, k := range []byte{1, 2, 9} {
		if strings.Contains(logs.String(), urlsign.FormatKey(bytes.Repeat([]byte{k}, 32))) {
			t.Error("a key was logged")
		}
	}
}

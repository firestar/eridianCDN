package nodeactions

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

type snaps struct {
	mu   sync.Mutex
	snap apiv1.ClusterSnapshot
	ch   chan struct{}
}

func (s *snaps) Snapshot() (apiv1.ClusterSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap, true
}

func (s *snaps) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch == nil {
		s.ch = make(chan struct{})
	}
	return s.ch
}

func (s *snaps) set(as ...apiv1.NodeAction) {
	s.mu.Lock()
	s.snap.Actions = as
	if s.ch != nil {
		close(s.ch)
		s.ch = nil
	}
	s.mu.Unlock()
}

type calls struct {
	mu  sync.Mutex
	log []string
}

func (c *calls) add(s string) {
	c.mu.Lock()
	c.log = append(c.log, s)
	c.mu.Unlock()
}

func (c *calls) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.log...)
}

var t0 = time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

func id(n byte) string {
	return apiv1.PrefixNodeAction + "_" + string(rune('a'+n)) + "0000000000000000000000000"
}

func peer() string { return apiv1.PrefixNode + "_" + "p0000000000000000000000000" }

func action(n byte, k apiv1.NodeActionKind) apiv1.NodeAction {
	a := apiv1.NodeAction{ID: id(n), Kind: k, IssuedAt: t0, ExpiresAt: t0.Add(time.Hour)}
	if k.PeerScoped() {
		a.PeerNodeID = peer()
	}
	if k.Timed() {
		a.DurationSeconds = 600
	}
	if k == apiv1.NodeThrottle {
		a.RateBytesPerSecond = 5_000_000
	}
	return a
}

func newRunner(t *testing.T, path string, s *snaps, c *calls, now *time.Time) *Runner {
	return &Runner{Snapshots: s, StatePath: path, Now: func() time.Time { return *now },
		Handlers: Handlers{
			Redial: func(p string) (string, error) { c.add("redial " + p); return "reset", nil },
			AlternatePath: func(p string, until time.Time) (string, error) {
				c.add("avoid " + p + " " + until.Format(time.RFC3339))
				return "avoided", nil
			},
			Throttle: func(p string, rate uint64, until time.Time) (string, error) {
				c.add("throttle " + p + " " + until.Format(time.RFC3339))
				return "capped", nil
			},
			Rescan: func() (string, error) { c.add("rescan"); return "", errors.New("inventory index is not open") },
		}}
}

func TestRunnerRunsOncePersistsAndReapplies(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateFile)
	now := t0.Add(time.Minute)
	s, c := &snaps{}, &calls{}
	s.set(action(0, apiv1.NodeRedial), action(1, apiv1.NodeThrottle), action(2, apiv1.NodeRescan), action(3, apiv1.NodeAlternatePath))
	r := newRunner(t, path, s, c, &now)
	r.load()
	r.Step()
	r.Step() // nothing new: nothing runs again
	if got := c.all(); len(got) != 4 {
		t.Fatalf("calls %v", got)
	}
	res := r.Results()
	if len(res) != 4 {
		t.Fatalf("results %+v", res)
	}
	byID := map[string]apiv1.NodeActionResult{}
	for _, x := range res {
		byID[x.ID] = x
	}
	if byID[id(0)].State != apiv1.ActionDone || byID[id(0)].Message != "reset" {
		t.Errorf("redial: %+v", byID[id(0)])
	}
	if byID[id(2)].State != apiv1.ActionFailed || byID[id(2)].Message != "inventory index is not open" {
		t.Errorf("rescan failure must be reported: %+v", byID[id(2)])
	}
	if e := r.Effects(); len(e) != 2 {
		t.Fatalf("effects %+v", e)
	}

	// Restart: outcomes are not run again; timed effects come back.
	c2 := &calls{}
	r2 := newRunner(t, path, s, c2, &now)
	r2.load()
	r2.reapply()
	r2.Step()
	got := c2.all()
	until := now.Add(600 * time.Second).Format(time.RFC3339)
	if len(got) != 2 || !contains(got, "throttle "+peer()+" "+until) || !contains(got, "avoid "+peer()+" "+until) {
		t.Fatalf("after restart: %v", got)
	}
	if len(r2.Results()) != 4 {
		t.Fatal("persisted outcomes lost")
	}

	// Actions leaving the snapshot drop their outcomes; expired effects go.
	s.set()
	now = now.Add(11 * time.Minute)
	r2.Step()
	if len(r2.Results()) != 0 || len(r2.Effects()) != 0 {
		t.Fatalf("not pruned: %+v %+v", r2.Results(), r2.Effects())
	}
}

func TestRunnerExpiredAndUnsupported(t *testing.T) {
	now := t0.Add(2 * time.Hour) // past every action's expiry
	s, c := &snaps{}, &calls{}
	s.set(action(0, apiv1.NodeRedial))
	r := newRunner(t, "", s, c, &now)
	r.Handlers.Redial = nil
	r.load()
	r.Step()
	res := r.Results()
	if len(res) != 1 || res[0].State != apiv1.ActionFailed || res[0].Message != "expired before the node ran it" || len(c.all()) != 0 {
		t.Fatalf("expired: %+v %v", res, c.all())
	}
	now = t0.Add(time.Minute)
	s.set(action(1, apiv1.NodeRedial))
	r.Step()
	res = r.Results()
	if len(res) != 1 || res[0].State != apiv1.ActionFailed || res[0].Message != "this node does not run redial (no agent role)" {
		t.Fatalf("unsupported: %+v", res)
	}
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

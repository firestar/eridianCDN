package nodesettings

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/listenslot"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func reachable(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

type listenFixture struct {
	ctx   context.Context
	dir   string
	file  string
	l     *Listeners
	svc   *listenslot.Service
	moved chan string
}

func newListenFixture(t *testing.T, trial time.Duration, override string) *listenFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &listenFixture{ctx: ctx, dir: t.TempDir(), file: freeAddr(t), moved: make(chan string, 4)}
	if override != "" {
		if err := os.WriteFile(filepath.Join(f.dir, ListenOverrideFile), []byte(override), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.l = NewListeners(f.dir, nil)
	f.l.Trial = func(int64) time.Duration { return trial }
	f.svc = listenslot.NewHTTP(&httpapi.Server{Label: "edge.http", Addr: f.file, Handler: http.NotFoundHandler()}, apiv1.NodeKeyListenEdge)
	f.l.Add(&Listener{Service: f.svc, Moved: func(a string) { f.moved <- a }})
	go f.svc.Run(ctx)
	select {
	case <-f.svc.Slot.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("listener did not start")
	}
	return f
}

func delivery(t *testing.T, kv map[string]any) *apiv1.NodeSettingsDelivery {
	t.Helper()
	d := &apiv1.NodeSettingsDelivery{Values: map[string]json.RawMessage{}}
	for k, v := range kv {
		b, _ := json.Marshal(v)
		d.Values[k] = b
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	return d
}

func report(l *Listeners, key string) apiv1.NodeListenTrialReport {
	for _, r := range l.Reports() {
		if r.Key == key {
			return r
		}
	}
	return apiv1.NodeListenTrialReport{}
}

// TestNodeListenerCommit: the new address opens next to the old one and
// replaces it once a client connected; a restart binds the committed one.
func TestNodeListenerCommit(t *testing.T) {
	f := newListenFixture(t, 5*time.Second, "")
	next := freeAddr(t)
	f.l.Apply(f.ctx, delivery(t, map[string]any{apiv1.NodeKeyListenEdge: next}))
	waitFor(t, "trial", func() bool { return report(f.l, apiv1.NodeKeyListenEdge).State == apiv1.NodeListenTrial })
	if !reachable(f.file) {
		t.Fatal("old address must serve during the trial")
	}
	// reachable(next) is the client (the controller's probe in production).
	waitFor(t, "commit", func() bool {
		reachable(next)
		return report(f.l, apiv1.NodeKeyListenEdge).State == apiv1.NodeListenCommitted
	})
	if got := <-f.moved; got != next {
		t.Fatalf("moved to %s", got)
	}
	waitFor(t, "old address closed", func() bool { return !reachable(f.file) })
	if f.svc.Slot.Primary() != next {
		t.Fatalf("primary %s", f.svc.Slot.Primary())
	}
	if again := NewListeners(f.dir, nil); again.Initial(apiv1.NodeKeyListenEdge, f.file) != next {
		t.Fatal("committed address not persisted")
	}
	// Same value again: nothing to do.
	f.l.Apply(f.ctx, delivery(t, map[string]any{apiv1.NodeKeyListenEdge: next}))
	if r := report(f.l, apiv1.NodeKeyListenEdge); r.State != apiv1.NodeListenCommitted {
		t.Fatalf("report %+v", r)
	}
}

// TestNodeListenerRevert: without a client in time the new address
// closes again and the old one keeps serving; the same value is not
// retried until it changes.
func TestNodeListenerRevert(t *testing.T) {
	f := newListenFixture(t, 300*time.Millisecond, "")
	next := freeAddr(t)
	d := delivery(t, map[string]any{apiv1.NodeKeyListenEdge: next})
	f.l.Apply(f.ctx, d)
	waitFor(t, "revert", func() bool { return report(f.l, apiv1.NodeKeyListenEdge).State == apiv1.NodeListenReverted })
	if reachable(next) || !reachable(f.file) || f.svc.Slot.Primary() != f.file {
		t.Fatal("revert must keep the old address only")
	}
	f.l.Apply(f.ctx, d)
	time.Sleep(100 * time.Millisecond)
	if r := report(f.l, apiv1.NodeKeyListenEdge); r.State != apiv1.NodeListenReverted || reachable(next) {
		t.Fatalf("failed value retried: %+v", r)
	}
}

// TestNodeListenerBindFailure: an address that cannot be bound is
// reported failed; the old address keeps serving.
func TestNodeListenerBindFailure(t *testing.T) {
	f := newListenFixture(t, 5*time.Second, "")
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	f.l.Apply(f.ctx, delivery(t, map[string]any{apiv1.NodeKeyListenEdge: busy.Addr().String()}))
	waitFor(t, "failed", func() bool { return report(f.l, apiv1.NodeKeyListenEdge).State == apiv1.NodeListenFailed })
	if !reachable(f.file) || f.svc.Slot.Primary() != f.file {
		t.Fatal("old address must keep serving")
	}
}

// TestNodeListenerOverride: the node's listen_override file wins over the
// controller's setting and is reported.
func TestNodeListenerOverride(t *testing.T) {
	ov := freeAddr(t)
	f := newListenFixture(t, 5*time.Second, `{"edge.listen":"`+ov+`"}`)
	if f.svc.Slot.Primary() != ov || !reachable(ov) {
		t.Fatalf("override not bound: %s", f.svc.Slot.Primary())
	}
	f.l.Apply(f.ctx, delivery(t, map[string]any{apiv1.NodeKeyListenEdge: freeAddr(t)}))
	if r := report(f.l, apiv1.NodeKeyListenEdge); r.State != apiv1.NodeListenOverride {
		t.Fatalf("report %+v", r)
	}
	if f.svc.Slot.Primary() != ov {
		t.Fatal("setting applied over the override")
	}
	if _, err := ReadListenOverride(filepath.Join(t.TempDir(), "none")); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(t.TempDir(), ListenOverrideFile)
	_ = os.WriteFile(bad, []byte(`{"edge.nope":":1"}`), 0o600)
	if _, err := ReadListenOverride(bad); err == nil {
		t.Fatal("unknown key accepted")
	}
}

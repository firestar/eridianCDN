package nodesettings

import (
	"context"
	"net/http"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/listenslot"
)

// TestNodeListenerIdleCommitsOnBind: an idle listener (no file address,
// like edge HTTPS on a cloud server) that gets its first address from the
// console keeps it once bound. There is no old address to fall back to,
// and no client may come before DNS and a certificate point at it, so a
// trial that reverts would only switch it off again.
func TestNodeListenerIdleCommitsOnBind(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dir := t.TempDir()
	l := NewListeners(dir, nil)
	l.Trial = func(int64) time.Duration { return 200 * time.Millisecond }
	svc := listenslot.NewHTTP(&httpapi.Server{Label: "edge.https", Handler: http.NotFoundHandler()}, apiv1.NodeKeyListenEdgeTLS)
	svc.Slot.Idle = true
	moved := make(chan string, 1)
	l.Add(&Listener{Service: svc, Moved: func(a string) { moved <- a }})
	go svc.Run(ctx)
	select {
	case <-svc.Slot.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("idle listener did not start")
	}
	next := freeAddr(t)
	l.Apply(ctx, delivery(t, map[string]any{apiv1.NodeKeyListenEdgeTLS: next}))
	waitFor(t, "commit", func() bool { return report(l, apiv1.NodeKeyListenEdgeTLS).State == apiv1.NodeListenCommitted })
	// Well past the trial time, with no client in between: still bound.
	time.Sleep(400 * time.Millisecond)
	if !reachable(next) || svc.Slot.Primary() != next {
		t.Fatalf("idle listener lost its first address (primary %q)", svc.Slot.Primary())
	}
	if got := <-moved; got != next {
		t.Fatalf("moved to %s", got)
	}
	if again := NewListeners(dir, nil); again.Initial(apiv1.NodeKeyListenEdgeTLS, "") != next {
		t.Fatal("first address not persisted")
	}
}

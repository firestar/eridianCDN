package inventory

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// TestServiceWatchesChanges runs the service with a 1h reconcile interval,
// so a new file can only appear through native change events.
func TestServiceWatchesChanges(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("no native change notifications on this platform")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "share")
	os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	os.WriteFile(filepath.Join(root, "sub", "first.txt"), []byte("1"), 0o644)
	svc := &Service{
		IndexPath: filepath.Join(dir, IndexFile),
		Roots:     []Root{{ShareID: testShare, Path: root}},
		Interval:  time.Hour,
		Options:   Options{Settle: 20 * time.Millisecond},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("run: %v", err)
		}
	}()
	select {
	case <-svc.Ready():
	case err := <-done:
		t.Fatalf("service exited: %v", err)
	}
	ix := svc.Index()
	waitFor(t, func() bool {
		inv, err := ix.Inventory(ctx, testNode, testShare, 0)
		return err == nil && len(inv.Entries) == 2
	}, "initial scan")

	os.WriteFile(filepath.Join(root, "sub", "second.txt"), []byte("2"), 0o644)
	os.MkdirAll(filepath.Join(root, "sub", "new", "deeper"), 0o755)
	os.WriteFile(filepath.Join(root, "sub", "new", "deeper", "third.txt"), []byte("3"), 0o644)
	waitFor(t, func() bool {
		inv, err := ix.Inventory(ctx, testNode, testShare, 0)
		if err != nil {
			return false
		}
		e := entries(inv)
		return e["sub/second.txt"].Hash == sha("2") && e["sub/new/deeper/third.txt"].Hash == sha("3")
	}, "change event rescan")

	os.Remove(filepath.Join(root, "sub", "first.txt"))
	waitFor(t, func() bool {
		inv, err := ix.Inventory(ctx, testNode, testShare, 0)
		if err != nil {
			return false
		}
		_, still := entries(inv)["sub/first.txt"]
		return !still
	}, "deletion event")
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// countHandler counts log records by message.
type countHandler struct {
	mu sync.Mutex
	n  map[string]int
}

func (h *countHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *countHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.n[r.Message]++
	h.mu.Unlock()
	return nil
}
func (h *countHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *countHandler) WithGroup(string) slog.Handler      { return h }
func (h *countHandler) count(msg string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n[msg]
}

// TestServiceRescan (card 37b): Rescan runs a full reconcile scan of every
// running share at once, long before the periodic one.
func TestServiceRescan(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "share")
	os.MkdirAll(root, 0o755)
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644)
	h := &countHandler{n: map[string]int{}}
	svc := &Service{IndexPath: filepath.Join(dir, IndexFile), Roots: []Root{{ShareID: testShare, Path: root}},
		Interval: time.Hour, Log: slog.New(h)}
	if _, err := svc.Rescan(""); err == nil {
		t.Fatal("rescan before the index opened")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	defer func() { cancel(); <-done }()
	<-svc.Ready()
	waitFor(t, func() bool { return h.count("inventory scan complete") == 1 }, "initial scan")
	n, err := svc.Rescan("")
	if err != nil || n != 1 {
		t.Fatalf("rescan = %d %v", n, err)
	}
	waitFor(t, func() bool {
		return h.count("inventory scan complete") == 2 && h.count("inventory full rescan requested") == 1
	}, "requested full scan")
	if n, _ := svc.Rescan("shr_other"); n != 0 {
		t.Fatalf("rescan of an unknown share asked %d", n)
	}
}

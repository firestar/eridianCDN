package inventory

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// scanCounter counts "inventory scan complete" records.
type scanCounter struct{ n atomic.Int64 }

func (c *scanCounter) Enabled(context.Context, slog.Level) bool { return true }
func (c *scanCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "inventory scan complete" {
		c.n.Add(1)
	}
	return nil
}
func (c *scanCounter) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *scanCounter) WithGroup(string) slog.Handler      { return c }

// TestSetInterval: a controller-set scan interval (card 42b) re-arms the
// running share's full reconcile at once and replaces the configured
// interval; 0 restores it.
func TestSetInterval(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "share")
	os.MkdirAll(root, 0o755)
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644)
	var c scanCounter
	svc := &Service{IndexPath: filepath.Join(dir, IndexFile), Roots: []Root{{ShareID: testShare, Path: root}},
		Interval: time.Hour, Log: slog.New(&c)}
	if svc.ScanInterval() != time.Hour {
		t.Fatalf("configured interval %v", svc.ScanInterval())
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
	waitFor(t, func() bool { return c.n.Load() >= 1 }, "initial scan")
	time.Sleep(150 * time.Millisecond)
	if n := c.n.Load(); n != 1 {
		t.Fatalf("scans under 1h interval: %d", n)
	}
	svc.SetInterval(100 * time.Millisecond)
	if svc.ScanInterval() != 100*time.Millisecond {
		t.Fatalf("override %v", svc.ScanInterval())
	}
	// Overdue under the new interval: runs at once, then every 100ms.
	waitFor(t, func() bool { return c.n.Load() >= 4 }, "periodic scans under the new interval")
	svc.SetInterval(0)
	if svc.ScanInterval() != time.Hour {
		t.Fatalf("restored %v", svc.ScanInterval())
	}
	time.Sleep(150 * time.Millisecond) // a scan already armed may still fire once
	n := c.n.Load()
	time.Sleep(400 * time.Millisecond)
	if c.n.Load() != n {
		t.Fatalf("scans continued after restoring 1h: %d -> %d", n, c.n.Load())
	}
}

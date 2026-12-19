package agent

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/inventory"
)

type fakeSnaps struct {
	mu   sync.Mutex
	snap apiv1.ClusterSnapshot
	ch   chan struct{}
}

func (f *fakeSnaps) Snapshot() (apiv1.ClusterSnapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap, true
}

func (f *fakeSnaps) Changed() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ch
}

func (f *fakeSnaps) set(s apiv1.ClusterSnapshot) {
	f.mu.Lock()
	f.snap = s
	close(f.ch)
	f.ch = make(chan struct{})
	f.mu.Unlock()
}

// TestSettingsScanInterval (card 42b): "agent.settings" applies the
// snapshot's scan interval to the inventory, only for approved nodes, and
// restores agent.scan_interval when it is cleared.
func TestSettingsScanInterval(t *testing.T) {
	inv := &inventory.Service{IndexPath: filepath.Join(t.TempDir(), "inv.db"), Interval: 10 * time.Minute}
	f := &fakeSnaps{ch: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Settings(f, inv, slog.New(slog.DiscardHandler)).Run(ctx) }()
	defer func() { cancel(); <-done }()
	wait := func(want time.Duration) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); inv.ScanInterval() != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("scan interval %v, want %v", inv.ScanInterval(), want)
			}
		}
	}
	approved := apiv1.ClusterSnapshot{Node: apiv1.NodeIdentity{Membership: apiv1.MembershipApproved},
		Agent: &apiv1.AgentEffective{ScanIntervalMinutes: 3}}
	f.set(approved)
	wait(3 * time.Minute)
	pending := approved
	pending.Node.Membership = apiv1.MembershipPending
	f.set(pending)
	wait(10 * time.Minute)
	f.set(approved)
	wait(3 * time.Minute)
	approved.Agent = &apiv1.AgentEffective{TransferCapMiB: 5}
	f.set(approved)
	wait(10 * time.Minute)
}

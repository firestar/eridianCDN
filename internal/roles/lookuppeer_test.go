package roles

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/listenslot"
	"eridian/internal/nodesettings"
	"eridian/internal/roles/agent"
)

func waitUntil(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestLookupPeerEnabledFromConsole (card PD3 gap 2): a lookup-only node
// started without agent.listen has an idle peer slot; the console's
// "Peer listener" setting (listen.agent) binds it as a trial, commits once
// a client reached it, advertises the address in heartbeats and binds the
// committed address again after a restart. No file edit.
func TestLookupPeerEnabledFromConsole(t *testing.T) {
	cfg := config.Example([]apiv1.Role{apiv1.RoleLookup})
	cfg.Agent = nil // an older lookup config without the peer listener
	cfg.DataDir = filepath.Join(t.TempDir(), "state")
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	start := func(ctx context.Context) (*listenslot.Service, *nodesettings.Applier, func() string) {
		ec := agent.Enrollment(cfg, log)
		ctl := agent.Control(cfg, ec, log)
		_, svcs := agent.LookupPeer(cfg, ec, ctl, log)
		var slot *listenslot.Service
		for _, s := range svcs {
			if ls, ok := s.(*listenslot.Service); ok {
				slot = ls
			}
		}
		if slot == nil {
			t.Fatal("lookup-only node without agent.listen has no peer slot")
		}
		ap := &nodesettings.Applier{Snapshots: ctl, Log: log,
			Listeners: nodesettings.NewListeners(filepath.Join(cfg.DataDir, NodeDir), log)}
		ap.Listeners.Trial = func(int64) time.Duration { return 6 * time.Second }
		registerListeners(cfg, ctl, ap, svcs)
		go slot.Run(ctx)
		select {
		case <-slot.Slot.Started():
		case <-time.After(5 * time.Second):
			t.Fatal("idle slot did not start")
		}
		return slot, ap, ctl.CurrentPeerAddress
	}

	ctx, cancel := context.WithCancel(context.Background())
	slot, ap, peer := start(ctx)
	if len(slot.Slot.Addrs()) != 0 || slot.Slot.Primary() != "" || peer() != "" {
		t.Fatalf("idle slot bound %v / peer %q", slot.Slot.Addrs(), peer())
	}
	// A settings delivery without the key keeps it idle.
	ap.Listeners.Apply(ctx, &apiv1.NodeSettingsDelivery{Values: map[string]json.RawMessage{}})
	if len(slot.Slot.Addrs()) != 0 {
		t.Fatal("idle slot bound without a setting")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	b, _ := json.Marshal(addr)
	d := &apiv1.NodeSettingsDelivery{Values: map[string]json.RawMessage{apiv1.NodeKeyListenAgent: b}}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	ap.Listeners.Apply(ctx, d)
	// The client (the controller's probe in production) reaches /healthz.
	waitUntil(t, "peer listener committed", func() bool {
		if r, err := http.Get("http://" + addr + "/healthz"); err == nil {
			r.Body.Close()
		}
		for _, r := range ap.Listeners.Reports() {
			if r.Key == apiv1.NodeKeyListenAgent && r.State == apiv1.NodeListenCommitted {
				return true
			}
		}
		return false
	})
	if slot.Slot.Primary() != addr || peer() != addr {
		t.Fatalf("primary %q peer %q, want %s", slot.Slot.Primary(), peer(), addr)
	}
	cancel()
	waitUntil(t, "listener closed", func() bool {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			c.Close()
		}
		return err != nil
	})

	// Restart: the committed address binds and is advertised at once.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	slot, _, peer = start(ctx2)
	if slot.Slot.Primary() != addr || peer() != addr {
		t.Fatalf("after restart primary %q peer %q, want %s", slot.Slot.Primary(), peer(), addr)
	}
	r, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
}

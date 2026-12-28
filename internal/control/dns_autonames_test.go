package control

import (
	"encoding/json"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// TestAutomaticNameDelivery: a server without a name of its own gets its
// automatic one in the snapshot exactly as if it was typed (contract v50);
// its own name wins.
func TestAutomaticNameDelivery(t *testing.T) {
	f := newFixture(t)
	_, a := f.node("ns-a")
	_, b := f.node("ns-b")
	vals := map[string]map[string]json.RawMessage{
		a.ID: {apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`)},
		b.ID: {apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`), apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"dns.example.net"`)}}
	f.svc.opts.AgentSettings = nsSettings(vals)
	d, _ := f.hostedDomain("example.com", 2026122101, a.ID)
	rep := &apiv1.NameserverReport{Features: []string{apiv1.FeatureNameserver}, Listening: true, Listen: ":53"}
	for i, n := range []apiv1.NodeIdentity{a, b} {
		hb := heartbeat(n, "boot-aaaaaaaa", uint64(i+1), 0)
		hb.Nameserver = rep
		if _, err := f.svc.Exchange(f.ctx, n, hb); err != nil {
			t.Fatal(err)
		}
	}
	name := func(id string) string {
		t.Helper()
		if err := f.svc.Reconcile(f.ctx); err != nil {
			t.Fatal(err)
		}
		snap, ok := f.svc.Snapshot(id)
		if !ok || snap.Nameserver == nil {
			return "(none)"
		}
		if err := snap.Validate(); err != nil {
			t.Fatal(err)
		}
		return snap.Nameserver.PublicName
	}
	if n := name(a.ID); n != "" {
		t.Fatalf("feature off: %q", n)
	}
	doc, _ := json.Marshal(map[string]any{"current": map[string]any{"values": map[string]any{apiv1.SettingDNSNameserverDomain: d.ID}}})
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		if _, err := tx.Create(apiv1.ResourceSettings, apiv1.SettingsScopeCluster, doc, store.Change{Actor: f.owner}); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO dns_nameserver_numbers (node_id, number, assigned_at) VALUES (?, 3, 1), (?, 1, 1)`, a.ID, b.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n := name(a.ID); n != "ns3.example.com" {
		t.Fatalf("automatic name %q", n)
	}
	if n := name(b.ID); n != "dns.example.net" {
		t.Fatalf("manual name %q", n)
	}
}

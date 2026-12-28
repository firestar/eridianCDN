package dnsports

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// TestServersAutomaticNames: the port checks use the automatic name of a
// server without one of its own (contract v50).
func TestServersAutomaticNames(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a, b, off, dom := apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixDNSDomain)
	if err := st.Update(ctx, func(tx *store.Tx) error {
		put := func(kind apiv1.ResourceKind, id string, v any) {
			b, _ := json.Marshal(v)
			if _, err := tx.Create(kind, id, b, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}}); err != nil {
				t.Fatal(err)
			}
		}
		for id, vals := range map[string]map[string]json.RawMessage{
			a:   {apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`)},
			b:   {apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`), apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"dns.example.net"`)},
			off: {apiv1.NodeKeyNameserverEnabled: json.RawMessage(`false`)},
		} {
			put(apiv1.ResourceNode, id, apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: id, Name: id, Membership: apiv1.MembershipApproved})
			put(apiv1.ResourceAgentSettings, id, apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: vals})
		}
		put(apiv1.ResourceDNSDomain, dom, apiv1.DNSDomain{Schema: apiv1.SchemaDNSDomain, ID: dom, Name: "example.com", Backend: apiv1.DNSBackendEridian})
		put(apiv1.ResourceSettings, apiv1.SettingsScopeCluster, map[string]any{"current": map[string]any{"values": map[string]any{apiv1.SettingDNSNameserverDomain: dom}}})
		_, err := tx.Exec(`INSERT INTO dns_nameserver_numbers (node_id, number, assigned_at) VALUES (?, 1, 1), (?, 2, 1), (?, 3, 1)`, a, b, off)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var list []Server
	if err := st.View(ctx, func(r *store.ReadTx) error { list, err = Servers(r); return err }); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{a: "ns1.example.com", b: "dns.example.net", off: ""}
	for _, s := range list {
		if s.PublicName != want[s.NodeID] {
			t.Errorf("%s: %q, want %q", s.NodeID, s.PublicName, want[s.NodeID])
		}
	}
	if len(list) != 3 {
		t.Fatalf("%d servers", len(list))
	}
}

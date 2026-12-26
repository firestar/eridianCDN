package dnsports

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestHostFirewallWarningClearsWhenAnswered (B9): the cloud warning about
// a server's own firewall (installed before 1.4.0) is shown until the
// controller's port check gets UDP and TCP answers at every address;
// other cloud problems stay.
func TestHostFirewallWarningClearsWhenAnswered(t *testing.T) {
	ok := startNS(t, 5, true, true)
	udpOnly := startNS(t, 0, true, false)
	warn := HostFirewallPrefix + "cloud-01 was installed before Eridian 1.4.0"
	other := "cloud firewall: something else"
	targets := []Target{
		{NodeID: "node_ok", Platform: "linux", Port: 53, Addresses: []Address{{Kind: "public", Addr: ok.addr}}},
		{NodeID: "node_drop", Platform: "linux", Port: 53, Addresses: []Address{{Kind: "public", Addr: udpOnly.addr}}},
		{NodeID: "node_none", Platform: "linux", Port: 53},
	}
	c := New(nil, Options{
		Targets:      func(context.Context) ([]Target, error) { return targets, nil },
		LastError:    func(string) string { return "" },
		Cloud:        func(string) []string { return []string{warn, other} },
		QueryTimeout: 300 * time.Millisecond,
		Interval:     time.Hour,
	})
	if err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.Problems("node_ok"); slices.Contains(got, warn) || !slices.Contains(got, other) {
		t.Fatalf("answered: %q", got)
	}
	if got := c.Problems("node_drop"); !slices.Contains(got, warn) {
		t.Fatalf("tcp dropped: %q", got)
	}
	if got := c.Problems("node_none"); !slices.Contains(got, warn) {
		t.Fatalf("no address: %q", got)
	}
}

package roles

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// TestHostFirewallFlag (card B11): with Eridian's host firewall rules on
// the server the switch is written atomically for the root-only unit;
// without them nothing is written.
func TestHostFirewallFlag(t *testing.T) {
	dir := t.TempDir()
	old := hostFirewallMarker
	t.Cleanup(func() { hostFirewallMarker = old })
	hostFirewallMarker = filepath.Join(dir, "rules.nft")
	flag := filepath.Join(dir, "hostfw-dns")
	f := hostFirewallFlag(flag, slog.New(slog.DiscardHandler))
	f(true)
	if _, err := os.Stat(flag); !os.IsNotExist(err) {
		t.Fatal("flag written without the host firewall")
	}
	os.WriteFile(hostFirewallMarker, []byte("table inet eridian {}\n"), 0o644)
	f(true)
	if b, _ := os.ReadFile(flag); string(b) != "on\n" {
		t.Fatalf("on: %q", b)
	}
	f(false)
	if b, _ := os.ReadFile(flag); string(b) != "off\n" {
		t.Fatalf("off: %q", b)
	}
	if _, err := os.Stat(flag + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("temporary file left")
	}
}

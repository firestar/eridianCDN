//go:build linux

package dnsports

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestHoldersProcNet reads /proc/net socket tables (Linux only: procNet
// exists in holders_linux.go; card D8 moved it here so the package's tests
// build on Windows).
func TestHoldersProcNet(t *testing.T) {
	dir := t.TempDir()
	hdr := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	// 127.0.0.53:53 UDP (state 07), 0.0.0.0:53 TCP LISTEN (0A), a TCP
	// connection from port 53 (01) that is not a holder.
	files := map[string]string{
		"udp":  hdr + "  1: 3500007F:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000   991        0 1 2 0\n",
		"tcp":  hdr + "  0: 00000000:0035 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1\n  1: 0100007F:0035 0100007F:9C40 01 0 0\n",
		"udp6": hdr + "  0: 00000000000000000000000001000000:0035 00000000000000000000000000000000:0000 07 0 0\n",
		"tcp6": hdr,
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := procNet
	procNet = dir
	defer func() { procNet = old }()
	got := strings.Join(Holders(53), ",")
	if got != "127.0.0.53:53,[::1]:53,0.0.0.0:53" {
		t.Fatalf("holders %s", got)
	}
}

package shares

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMountFor (card ST2): ProtectSystem=strict mounts / read-only and
// ReadWritePaths entries read-write on top; a folder outside them is
// reported not writable with the mount that holds it.
func TestMountFor(t *testing.T) {
	info := `22 1 8:1 / / ro,relatime shared:1 - ext4 /dev/sda1 rw
40 22 8:1 /srv/eridian /srv/eridian rw,relatime shared:1 - ext4 /dev/sda1 rw
41 22 8:1 /var/lib/eridian /var/lib/eridian rw,relatime - ext4 /dev/sda1 rw
42 22 0:5 / /mnt/my\040disk rw,relatime - ext4 /dev/sdb1 rw
`
	p := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(p, []byte(info), 0o600); err != nil {
		t.Fatal(err)
	}
	list, ok := readMounts(p)
	if !ok || len(list) != 4 || list[3].point != "/mnt/my disk" {
		t.Fatalf("parsed %+v %v", list, ok)
	}
	for path, want := range map[string]mountEntry{
		"/srv/eridian/media":    {"/srv/eridian", true},
		"/srv/eridian":          {"/srv/eridian", true},
		"/srv/eridianx/media":   {"/", false},
		"/data/share":           {"/", false},
		"/mnt/my disk/photos":   {"/mnt/my disk", true},
		"/var/lib/eridian/data": {"/var/lib/eridian", true},
	} {
		got, found := mountFor(list, path)
		if !found || got != want {
			t.Errorf("%s: %+v, want %+v", path, got, want)
		}
	}
}

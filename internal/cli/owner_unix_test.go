//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// stubRoot makes matchDataOwner behave as under root and records chowns.
func stubRoot(t *testing.T) map[string][2]int {
	t.Helper()
	got := map[string][2]int{}
	oldE, oldC := geteuid, lchown
	geteuid = func() int { return 0 }
	lchown = func(p string, uid, gid int) error { got[p] = [2]int{uid, gid}; return nil }
	t.Cleanup(func() { geteuid, lchown = oldE, oldC })
	return got
}

func ownerOf(t *testing.T, p string) [2]int {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return [2]int{int(st.Uid), int(st.Gid)}
}

func TestMatchDataOwner(t *testing.T) {
	data := t.TempDir()
	node := filepath.Join(data, "node")
	os.MkdirAll(filepath.Join(node, "identity"), 0o700)
	os.WriteFile(filepath.Join(node, "identity", "node.key"), []byte("k"), 0o600)

	// Not root: nothing is touched.
	old := lchown
	lchown = func(string, int, int) error { t.Fatal("lchown without root"); return nil }
	if err := matchDataOwner(node, data); err != nil {
		t.Fatal(err)
	}
	lchown = old

	got := stubRoot(t)
	if err := matchDataOwner(node, data); err != nil {
		t.Fatal(err)
	}
	want := ownerOf(t, data)
	paths := []string{node, filepath.Join(node, "identity"), filepath.Join(node, "identity", "node.key")}
	for _, p := range paths {
		if got[p] != want {
			t.Fatalf("%s: chown %v, want data dir owner %v (all: %v)", p, got[p], want, got)
		}
	}
	if len(got) != len(paths) {
		t.Fatalf("chowned outside node dir: %v", got)
	}
	// Missing node dir is not an error.
	if err := matchDataOwner(filepath.Join(data, "absent"), data); err != nil {
		t.Fatal(err)
	}
}

// TestMatchDataOwnerAsRoot chowns for real; only meaningful under root
// (e.g. the systemd package harness or `sudo go test`).
func TestMatchDataOwnerAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	data := t.TempDir()
	if err := os.Chown(data, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	node := filepath.Join(data, "node")
	key := filepath.Join(node, "identity", "node.key")
	os.MkdirAll(filepath.Dir(key), 0o700)
	os.WriteFile(key, []byte("k"), 0o600)
	if err := matchDataOwner(node, data); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{node, filepath.Dir(key), key} {
		if o := ownerOf(t, p); o != [2]int{65534, 65534} {
			t.Fatalf("%s owner %v", p, o)
		}
	}
}

// TestEnrollAsRootChownsNodeDir: `meridian enroll` under root hands the node
// directory it created to the data directory owner even when enrollment
// fails, so meridian.service (User=meridian) can use it afterwards.
func TestEnrollAsRootChownsNodeDir(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "a")
	os.MkdirAll(data, 0o750)
	cfg := filepath.Join(dir, "agent.json")
	os.WriteFile(cfg, []byte(`{"schema":"meridian.config/v1","roles":["agent"],"data_dir":"`+data+`","controller_url":"https://127.0.0.1:1","agent":{}}`), 0o600)
	got := stubRoot(t)
	if code, _, errOut := run(t, "enroll", "--config", cfg, "--token", "not-a-token"); code != ExitError {
		t.Fatalf("enroll: %d %q", code, errOut)
	}
	node := filepath.Join(data, "node")
	if got[node] != ownerOf(t, data) {
		t.Fatalf("node dir not chowned to data dir owner: %v", got)
	}
	for p := range got {
		if p != node && !strings.HasPrefix(p, node+string(filepath.Separator)) {
			t.Fatalf("chowned outside node dir: %s", p)
		}
	}
}

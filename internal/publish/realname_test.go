package publish

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// windowsNames makes the edge check names as on Windows. short maps a short
// (8.3) name to the entry it opens; the fixture makes it openable with a
// second copy, as the file system there would.
func windowsNames(t *testing.T, short map[string]string) {
	t.Helper()
	was := entryName
	t.Cleanup(func() { entryName = was })
	entryName = func(root *os.Root, rel string) (string, error) {
		name := path.Base(rel)
		if long, ok := short[name]; ok {
			return long, nil
		}
		dir, err := root.Open(filepath.FromSlash(path.Dir(rel)))
		if err != nil {
			return "", err
		}
		defer dir.Close()
		names, _ := dir.Readdirnames(-1)
		for _, n := range names {
			if strings.EqualFold(n, name) {
				return n, nil
			}
		}
		return "", errors.New("no such entry")
	}
}

// TestShortNamesAreRefused: a Windows file system also opens a file by its
// 8.3 name, which neither a guard nor an exclusion knows.
func TestShortNamesAreRefused(t *testing.T) {
	f := newFixture(t)
	const host = "a.example.test"
	site := filepath.Join(f.dirA, "site")
	for _, p := range []string{"private folder/x.txt", "PRIVAT~1/x.txt", "docs/LONGNA~1.TXT", "docs/long name.txt", "SECRET~1.KEY", "DRAFTS~1/x.txt", "docs/A~B.txt"} {
		write(t, filepath.Join(site, p), "content of "+p)
	}
	for _, p := range []string{"/PRIVAT~1/x.txt", "/docs/A~B.txt"} { // elsewhere these are ordinary names
		if r := f.do("GET", host, p); r.code != 200 {
			t.Fatalf("not on Windows, %s: %d", p, r.code)
		}
	}
	windowsNames(t, map[string]string{"PRIVAT~1": "private folder", "LONGNA~1.TXT": "long name.txt", "SECRET~1.KEY": "secret.key", "DRAFTS~1": "drafts"})
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].GuardedPrefixes = []string{"/private folder/"} })
	for _, p := range []string{"/PRIVAT~1/x.txt", "/PRIVAT~1/", "/docs/LONGNA~1.TXT", "/SECRET~1.KEY", "/DRAFTS~1/x.txt"} {
		if r := f.do("GET", host, p); r.code != 404 || strings.Contains(r.body, "content of") {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	for _, p := range []string{"/docs/long%20name.txt", "/docs/A~B.txt", "/docs/guide.txt", "/"} {
		if r := f.do("GET", host, p); r.code != 200 {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	// Other names Windows maps to an existing file.
	for _, p := range []string{"/docs/guide.txt.", "/docs/guide.txt%20", "/docs/guide.txt::$DATA", "/docs./guide.txt", "/docs%20/guide.txt", "/docs::$INDEX_ALLOCATION/guide.txt"} {
		if r := rawPath(t, f.srv, host, p); r.code != 404 {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
}

// TestExclusionsUseTheRealName: an exclusion written in the case of the
// file holds for every spelling that opens it.
func TestExclusionsUseTheRealName(t *testing.T) {
	f := newFixture(t)
	// The folder as asked for; its entry is "Internal" for entryName.
	write(t, filepath.Join(f.dirA, "site", "INTERNAL", "plan.txt"), "excluded")
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Shares[0].Policy.Exclusions = []string{"Internal/"} })
	root, err := os.OpenRoot(filepath.Join(f.dirA, "site"))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	entryName = func(_ *os.Root, rel string) (string, error) {
		return map[string]string{"INTERNAL": "Internal", "INTERNAL/plan.txt": "plan.TXT"}[rel], nil
	}
	t.Cleanup(func() { entryName = nil })
	if real, ok := realNames(root, "INTERNAL/plan.txt"); !ok || real != "Internal/plan.TXT" {
		t.Errorf("real name %q %v", real, ok)
	}
	if _, ok := realNames(root, "missing"); ok {
		t.Error("a name without an entry passes")
	}
	// Served under another letter case, as Windows would open it.
	if r := f.do("GET", "a.example.test", "/INTERNAL/plan.txt"); r.code != 404 {
		t.Errorf("excluded folder in other letter case: %d %s", r.code, r.body)
	}
}

func TestExtendedPath(t *testing.T) {
	for p, want := range map[string]string{`C:\srv\web`: `\\?\C:\srv\web`, `\\nas\share\web`: `\\?\UNC\nas\share\web`, `\\?\C:\x`: `\\?\C:\x`} {
		if got := extendedPath(p); got != want {
			t.Errorf("%s: %s, want %s", p, got, want)
		}
	}
}

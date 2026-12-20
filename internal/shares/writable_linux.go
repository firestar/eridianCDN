package shares

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Writable roots (card ST2): the Linux service runs with
// ProtectSystem=strict and ReadWritePaths=-/srv/eridian (plus its own
// state directories), so a share folder outside the writable paths fails
// with EROFS. The agent reports, per share, whether the folder's mount is
// read-write for this process and which mount point holds it, read from
// /proc/self/mountinfo (the process's own mount namespace).

type mountEntry struct {
	point string
	rw    bool
}

var mounts struct {
	sync.Mutex
	at   time.Time
	list []mountEntry
	ok   bool
}

func readMounts(path string) ([]mountEntry, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	var out []mountEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		// id parent major:minor root mountpoint options ...
		fs := strings.Fields(sc.Text())
		if len(fs) < 6 {
			continue
		}
		point := unescapeMount(fs[4])
		opts := strings.Split(fs[5], ",")
		rw := len(opts) > 0 && opts[0] == "rw"
		out = append(out, mountEntry{point: point, rw: rw})
	}
	return out, sc.Err() == nil && len(out) > 0
}

// unescapeMount decodes the octal escapes of mountinfo (\040 = space).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			v := (int(s[i+1]-'0') << 6) | (int(s[i+2]-'0') << 3) | int(s[i+3]-'0')
			b.WriteByte(byte(v))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// mountFor returns the deepest mount containing path (later entries win
// on the same point: they are mounted on top).
func mountFor(list []mountEntry, path string) (mountEntry, bool) {
	var best mountEntry
	found := false
	for _, m := range list {
		if path == m.point || m.point == "/" || strings.HasPrefix(path, strings.TrimSuffix(m.point, "/")+"/") {
			if !found || len(m.point) >= len(best.point) {
				best, found = m, true
			}
		}
	}
	return best, found
}

// writableAt reports whether path's mount is read-write for this
// process and its mount point; known is false when mountinfo cannot be
// read.
func writableAt(path string) (writable bool, root string, known bool) {
	mounts.Lock()
	if time.Since(mounts.at) > 30*time.Second {
		mounts.list, mounts.ok = readMounts("/proc/self/mountinfo")
		mounts.at = time.Now()
	}
	list, ok := mounts.list, mounts.ok
	mounts.Unlock()
	if !ok {
		return false, "", false
	}
	p := filepath.Clean(path)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	m, found := mountFor(list, p)
	if !found {
		return false, "", false
	}
	return m.rw, m.point, true
}

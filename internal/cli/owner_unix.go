//go:build !windows

package cli

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Seams for tests; chowning to another user needs root.
var (
	geteuid = os.Geteuid
	lchown  = os.Lchown
)

// matchDataOwner gives every entry under dir the owner of the data
// directory ref. `meridian enroll` is often run as root (sudo, the remote
// install script) while meridian.service runs as User=meridian, which must
// be able to read node/identity/node.key. Without root, or when dir does not
// exist, nothing changes. Like internal/backup matchOwner.
func matchDataOwner(dir, ref string) error {
	if geteuid() != 0 {
		return nil
	}
	fi, err := os.Stat(ref)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	}
	return filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return lchown(p, int(st.Uid), int(st.Gid))
	})
}

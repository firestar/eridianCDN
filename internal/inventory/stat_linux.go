//go:build linux

package inventory

import (
	"io/fs"
	"syscall"
)

// statExtra returns the device, inode and change time carried by a Linux
// lstat result. They are free here, so every scan compares them.
func statExtra(fi fs.FileInfo) (dev, ino uint64, ctimeNs int64) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0
	}
	return uint64(st.Dev), uint64(st.Ino), int64(st.Ctim.Sec)*1e9 + int64(st.Ctim.Nsec)
}

// identify returns the stable file identity used for rename detection.
func identify(_ string, fi fs.FileInfo) (dev, ino uint64) {
	dev, ino, _ = statExtra(fi)
	return dev, ino
}

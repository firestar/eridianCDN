//go:build !linux && !windows

package inventory

import "io/fs"

// Unsupported platforms (development builds only): size and mtime only.
func statExtra(fs.FileInfo) (dev, ino uint64, ctimeNs int64) { return 0, 0, 0 }

func identify(string, fs.FileInfo) (dev, ino uint64) { return 0, 0 }

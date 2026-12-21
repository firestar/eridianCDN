//go:build unix

package geoip

import (
	"os"

	"golang.org/x/sys/unix"
)

// mapFile maps f read-only and shared: pages are file-backed page cache,
// faulted in on use and reclaimable, never copied to the heap.
func mapFile(f *os.File, size int) ([]byte, func() error, error) {
	b, err := unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return nil, nil, err
	}
	// Lookups touch a few tree nodes and one record each: random access.
	_ = unix.Madvise(b, unix.MADV_RANDOM)
	return b, func() error { return unix.Munmap(b) }, nil
}

//go:build !unix

package geoip

import (
	"io"
	"os"
)

// mapFile reads the file into memory where mmap is not available (lookups
// normally run on Linux; Windows lookups pay the database size in heap).
func mapFile(f *os.File, size int) ([]byte, func() error, error) {
	b := make([]byte, size)
	if _, err := io.ReadFull(f, b); err != nil {
		return nil, nil, err
	}
	return b, func() error { return nil }, nil
}

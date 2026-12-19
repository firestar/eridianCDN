//go:build windows

package transfer

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// freeSpace returns the bytes available to the service account on the
// volume holding dir.
func freeSpace(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var avail, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &avail, &total, &free); err != nil {
		return 0, err
	}
	return avail, nil
}

// DiskUsage returns the bytes available to the service account and the
// size of the volume holding dir (telemetry, card 35).
func DiskUsage(dir string) (free, total uint64, err error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, err
	}
	var avail, size, all uint64
	if err := windows.GetDiskFreeSpaceEx(p, &avail, &size, &all); err != nil {
		return 0, 0, err
	}
	return avail, size, nil
}

func isNoSpace(err error) bool {
	return errors.Is(err, syscall.Errno(windows.ERROR_DISK_FULL)) || errors.Is(err, syscall.Errno(windows.ERROR_HANDLE_DISK_FULL))
}

//go:build !linux && !windows

package transfer

import (
	"errors"
	"math"
	"syscall"
)

// freeSpace is unknown on unsupported platforms (development builds).
func freeSpace(string) (uint64, error) { return math.MaxUint64, nil }

// DiskUsage is unknown on unsupported platforms (0, 0: not reported).
func DiskUsage(string) (free, total uint64, err error) { return 0, 0, nil }

func isNoSpace(err error) bool { return errors.Is(err, syscall.ENOSPC) }

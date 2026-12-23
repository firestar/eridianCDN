package control

import (
	"time"

	"golang.org/x/sys/unix"
)

// hostUptime is the time since boot including sleep; 0 when unknown.
func hostUptime() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return 0
	}
	return time.Duration(ts.Nano())
}

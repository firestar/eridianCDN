package control

import (
	"time"

	"golang.org/x/sys/windows"
)

// hostUptime is the time since boot including sleep; 0 when unknown.
func hostUptime() time.Duration { return windows.DurationSinceBoot() }

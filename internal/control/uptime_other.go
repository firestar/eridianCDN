//go:build !linux && !windows

package control

import "time"

// hostUptime is the time since boot including sleep; 0 when unknown.
func hostUptime() time.Duration { return 0 }

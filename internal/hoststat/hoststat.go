// Package hoststat measures the host's CPU and memory use for heartbeat
// telemetry (v25 console server detail). Linux reads /proc; Windows calls
// kernel32 (GetSystemTimes, GlobalMemoryStatusEx). Other platforms, and
// CPU before a second sample, report nothing: a figure that cannot be
// measured is omitted, never zero.
package hoststat

import (
	"math"
	"sync"
)

// cpuTimes are cumulative CPU times in any unit: idle and total.
type cpuTimes struct{ idle, total uint64 }

// Sampler turns cumulative CPU times into a utilization ratio between
// successive samples. Safe for concurrent use.
type Sampler struct {
	mu   sync.Mutex
	prev cpuTimes
	have bool
	// read hooks for tests (nil: the platform readers).
	readCPU func() (cpuTimes, bool)
	readMem func() (float64, bool)
}

// Sample returns the CPU ratio since the previous Sample and the memory
// ratio now (0-1); nil where unavailable.
func (s *Sampler) Sample() (cpu, mem *float64) {
	rc, rm := s.readCPU, s.readMem
	if rc == nil {
		rc = readCPU
	}
	if rm == nil {
		rm = readMem
	}
	if t, ok := rc(); ok {
		s.mu.Lock()
		if s.have && t.total > s.prev.total && t.idle >= s.prev.idle {
			dt, di := t.total-s.prev.total, t.idle-s.prev.idle
			v := ratio(1 - float64(min(di, dt))/float64(dt))
			cpu = &v
		}
		s.prev, s.have = t, true
		s.mu.Unlock()
	}
	if m, ok := rm(); ok {
		v := ratio(m)
		mem = &v
	}
	return cpu, mem
}

func ratio(v float64) float64 {
	if math.IsNaN(v) {
		return 0
	}
	return math.Round(min(max(v, 0), 1)*10000) / 10000
}

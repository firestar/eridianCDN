//go:build !linux && !windows

package hoststat

func readCPU() (cpuTimes, bool) { return cpuTimes{}, false }

func readMem() (float64, bool) { return 0, false }

package hoststat

import "testing"

func TestSamplerCPUNeedsTwoSamples(t *testing.T) {
	times := []cpuTimes{{idle: 100, total: 200}, {idle: 150, total: 300}, {idle: 150, total: 300}}
	i := 0
	s := &Sampler{
		readCPU: func() (cpuTimes, bool) { t := times[i]; i++; return t, true },
		readMem: func() (float64, bool) { return 0, false },
	}
	if cpu, mem := s.Sample(); cpu != nil || mem != nil {
		t.Fatalf("first sample: cpu %v mem %v, want both omitted", cpu, mem)
	}
	if cpu, _ := s.Sample(); cpu == nil || *cpu != 0.5 { // 50 idle of 100
		t.Fatalf("second sample cpu = %v, want 0.5", cpu)
	}
	if cpu, _ := s.Sample(); cpu != nil { // no time elapsed
		t.Fatalf("no-delta sample cpu = %v, want omitted", cpu)
	}
}

func TestSamplerMemory(t *testing.T) {
	s := &Sampler{readCPU: func() (cpuTimes, bool) { return cpuTimes{}, false },
		readMem: func() (float64, bool) { return 0.25, true }}
	if _, mem := s.Sample(); mem == nil || *mem != 0.25 {
		t.Fatalf("mem = %v", mem)
	}
}

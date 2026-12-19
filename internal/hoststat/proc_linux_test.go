package hoststat

import "testing"

func TestParseProcStat(t *testing.T) {
	got, ok := parseProcStat([]byte("cpu  100 0 50 800 50 0 0 0 0 0\ncpu0 1 2 3 4\n"))
	if !ok || got.total != 1000 || got.idle != 850 {
		t.Fatalf("parse = %+v %v", got, ok)
	}
	if _, ok := parseProcStat([]byte("intr 1 2 3\n")); ok {
		t.Fatal("parsed a non-cpu line")
	}
}

func TestParseMeminfo(t *testing.T) {
	v, ok := parseMeminfo([]byte("MemTotal:  1000 kB\nMemFree: 100 kB\nMemAvailable: 250 kB\n"))
	if !ok || v != 0.75 {
		t.Fatalf("meminfo = %v %v", v, ok)
	}
	if _, ok := parseMeminfo([]byte("MemTotal: 1000 kB\n")); ok {
		t.Fatal("ratio without MemAvailable")
	}
}

func TestLiveSample(t *testing.T) {
	s := &Sampler{}
	s.Sample()
	if _, mem := s.Sample(); mem == nil || *mem <= 0 || *mem > 1 {
		t.Fatalf("live memory ratio = %v", mem)
	}
}

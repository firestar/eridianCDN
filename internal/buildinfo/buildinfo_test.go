package buildinfo

import (
	"runtime"
	"testing"

	apiv1 "meridian/api/v1"
)

func TestGetDefaults(t *testing.T) {
	v := Get()
	if v.Version != DevVersion || v.Commit == "" || v.BuildDate == "" {
		t.Errorf("unstamped build: %+v", v)
	}
	if v.Schema != apiv1.SchemaVersion || v.APIVersion != apiv1.APIVersion || v.GoVersion != runtime.Version() {
		t.Errorf("metadata: %+v", v)
	}
	if v.Platform.OS != runtime.GOOS || v.Platform.Arch != runtime.GOARCH {
		t.Errorf("platform: %+v", v.Platform)
	}
}

func TestStamped(t *testing.T) {
	old := [3]string{version, commit, date}
	defer func() { version, commit, date = old[0], old[1], old[2] }()
	version, commit, date = "1.2.3", "abc123", "2026-12-18T00:00:00Z"
	v := Get()
	if v.Version != "1.2.3" || v.Commit != "abc123" || v.BuildDate != "2026-12-18T00:00:00Z" {
		t.Errorf("stamped: %+v", v)
	}
	// Schemas is a copy; callers must not mutate the package list.
	v.Schemas[0] = "mutated"
	if apiv1.Schemas[0] == "mutated" {
		t.Error("Schemas aliased")
	}
}

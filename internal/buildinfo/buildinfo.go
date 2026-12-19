// Package buildinfo reports the version of the running Meridian binary.
//
// Release builds stamp values with:
//
//	go build -ldflags "-X meridian/internal/buildinfo.version=1.2.3 \
//	  -X meridian/internal/buildinfo.commit=<sha> \
//	  -X meridian/internal/buildinfo.date=<RFC3339>" ./cmd/meridian
//
// Unstamped builds fall back to VCS data embedded by the Go toolchain.
package buildinfo

import (
	"runtime"
	"runtime/debug"

	apiv1 "meridian/api/v1"
)

// Set by -ldflags -X. Must stay plain string variables.
var (
	version = ""
	commit  = ""
	date    = ""
)

// DevVersion is reported when no version was stamped.
const DevVersion = "0.0.0-dev"

// Get returns build metadata for this binary.
func Get() apiv1.VersionInfo {
	v := apiv1.VersionInfo{
		Schema:     apiv1.SchemaVersion,
		Version:    version,
		Commit:     commit,
		BuildDate:  date,
		GoVersion:  runtime.Version(),
		Platform:   apiv1.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH},
		APIVersion: apiv1.APIVersion,
		Schemas:    append([]string(nil), apiv1.Schemas...),
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		modified := false
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if v.Commit == "" {
					v.Commit = s.Value
				}
			case "vcs.time":
				if v.BuildDate == "" {
					v.BuildDate = s.Value
				}
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
		if modified && commit == "" && v.Commit != "" {
			v.Commit += "-dirty"
		}
	}
	if v.Version == "" {
		v.Version = DevVersion
	}
	if v.Commit == "" {
		v.Commit = "unknown"
	}
	if v.BuildDate == "" {
		v.BuildDate = "unknown"
	}
	return v
}

// Version returns just the version string.
func Version() string { return Get().Version }

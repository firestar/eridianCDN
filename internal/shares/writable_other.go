//go:build !linux

package shares

// writableAt is not known off Linux (no service-level read-only mounts).
func writableAt(string) (bool, string, bool) { return false, "", false }

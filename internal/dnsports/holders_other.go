//go:build !linux

package dnsports

// Holders is not available outside Linux (Windows has no /proc/net); the
// messages then name the usual programs instead.
func Holders(port int) []string { return nil }

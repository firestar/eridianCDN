package cli

// matchDataOwner is a no-op on Windows, which has no POSIX owners; data
// directory ACLs are inherited.
func matchDataOwner(dir, ref string) error { return nil }

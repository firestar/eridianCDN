package backup

// matchOwner is a no-op on Windows: restored files inherit the data
// directory's ACL (SYSTEM and Administrators), set by the installer.
func matchOwner(root, ref string) error { return nil }

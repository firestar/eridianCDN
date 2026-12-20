package config

// ValidateControllerSettings checks the controller sections managed as
// runtime cluster settings (card ST2): cloud, remote_enroll, acme, smtp,
// mcp and origin_credentials, as projected from a proposed settings
// document onto c (PublicURL and file-only credential lists included).
// Problems name configuration paths ("controller.smtp.host"); the
// settings service maps them to setting keys.
func ValidateControllerSettings(c *Controller) []Problem {
	if c == nil {
		return nil
	}
	ve := &ValidationError{}
	cfg := &Config{Controller: c}
	if c.RemoteEnroll != nil {
		cfg.validateRemoteEnroll(ve)
	}
	if c.Cloud != nil {
		cfg.validateCloud(ve)
	}
	cfg.validateCredentialOwners(ve)
	cfg.validateACME(ve)
	cfg.validateSMTP(ve)
	cfg.validateMCP(ve)
	return ve.Problems
}

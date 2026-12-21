package mcpmodules_test

// fileManaged lists configuration-file keys whose setting moved to an API
// with an MCP tool (the file value is a deprecated fallback or a seed the
// controller imports), value: the tool, then why.
var fileManaged = map[string]string{
	// Legacy share roots: imported once as share memberships (card ST3).
	"agent.roots":            "eridian_share_member manages memberships; file roots are imported once",
	"agent.roots[].path":     "eridian_share_member",
	"agent.roots[].share_id": "eridian_share_member",
	// File credentials: deprecated; stored credentials replace them
	// (listed by eridian_credentials, imported with eridian_credential_change
	// import_file).
	"controller.cloud.credentials":                           "eridian_credential_change imports them (import_file)",
	"controller.cloud.credentials[].file":                    "eridian_credentials",
	"controller.cloud.credentials[].name":                    "eridian_credentials",
	"controller.cloud.credentials[].provider":                "eridian_credentials",
	"controller.remote_enroll.credentials":                   "eridian_credential_change imports them (import_file)",
	"controller.remote_enroll.credentials[].key_file":        "eridian_credentials",
	"controller.remote_enroll.credentials[].kind":            "eridian_credentials",
	"controller.remote_enroll.credentials[].name":            "eridian_credentials",
	"controller.remote_enroll.credentials[].passphrase_file": "eridian_credentials",
	"controller.remote_enroll.credentials[].password_file":   "eridian_credentials",
	"controller.remote_enroll.credentials[].user":            "eridian_credentials",
	"controller.smtp.password_file":                          "eridian_credential_change imports it (import_file); smtp.password is set with eridian_settings_set (credentials.secret_write)",
	// Local certificate files: emergency fallback; managed and imported
	// certificates come from the controller.
	"edge.certificates":               "eridian_certificate_change (local files are an emergency fallback)",
	"edge.certificates[].cert_file":   "eridian_certificate_change",
	"edge.certificates[].key_file":    "eridian_certificate_change",
	"lookup.certificates":             "eridian_certificate_change (local files are an emergency fallback)",
	"lookup.certificates[].cert_file": "eridian_certificate_change",
	"lookup.certificates[].key_file":  "eridian_certificate_change",
	// Edge origin credential files: stored origin credentials (card ST3).
	"edge.origin_credentials":        "eridian_credential_change imports them (import_origin)",
	"edge.origin_credentials[].file": "eridian_credentials",
	"edge.origin_credentials[].name": "eridian_credentials",
	// Controller listen addresses (card ST5): first-run seeds; the console,
	// API and MCP change them as trials with automatic revert.
	"controller.listen":      "eridian_listen_change (file value is the first-run seed; listen_override is break-glass)",
	"controller.node_listen": "eridian_listen_change (file value is the first-run seed; listen_override is break-glass)",
	"controller.public_url":  "eridian_listen_change (file value is the first-run seed; listen_override is break-glass)",
}

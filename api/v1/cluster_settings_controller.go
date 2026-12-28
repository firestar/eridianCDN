package v1

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Controller settings (card ST2, contract v32): the controller sections
// that used to be file-only (controller.cloud, remote_enroll, acme, smtp,
// mcp, origin_credentials) are cluster settings keys. Each key with a
// FileKey is imported once from the configuration file (ST1). Secrets are
// never values: passwords are stored credentials (secret_ref), CA bundles
// are PEM text uploaded in the console instead of file paths. Semantic
// checks that span keys (an ssh target needs package_dir, trusted_keys
// and callback_url; refresh TTL >= access TTL; ...) are the controller's
// (internal/clustersettings runs the configuration validators on the
// proposed values) and are reported like any other problem.

// Credential kinds secret_ref fields of remote targets accept, by
// transport.
var RemoteTargetCredentialKinds = map[string][]string{
	"ssh":   {CredentialKindRemoteSSHKey, CredentialKindRemoteSSHPass},
	"winrm": {CredentialKindRemoteWinRMBasic},
}

// Setting formats (SettingKey.Format).
const (
	SettingFormatPEM    = "pem"    // text: CERTIFICATE blocks
	SettingFormatOrigin = "origin" // string_list: scheme://host[:port]
	// SettingFormatConsoleOrigin: string_list of console origins,
	// http://host[:port] (LAN) or https://host[:port] (card PD4).
	SettingFormatConsoleOrigin = "console_origin"
	SettingFormatEd25519Key    = "ed25519_key" // string_list: ed25519:<base64>
)

// Default sizes of the ST2 value types.
const (
	MaxSettingText     = 64 << 10
	maxSettingListItem = 2048
)

func controllerSettingKeys() []SettingKey {
	ctl := func(k SettingKey) SettingKey {
		k.Scope, k.AppliesTo = SettingsScopeCluster, SettingsAppliesController
		return k
	}
	str := func(name, title string, req bool, max int) SettingField {
		return SettingField{Name: name, Title: title, Type: SettingString, Required: req, MaxLen: max}
	}
	enum := func(name, title string, req bool, opts ...string) SettingField {
		return SettingField{Name: name, Title: title, Type: SettingEnum, Required: req, Options: opts}
	}
	list := func(name, title string, req bool, max, maxLen int) SettingField {
		return SettingField{Name: name, Title: title, Type: SettingStringList, Required: req, MaxItems: max, MaxLen: maxLen}
	}
	return []SettingKey{
		// ---- console addresses (card PD4) ----
		ctl(SettingKey{Key: "console.origins", Section: "console", Title: "Console addresses",
			Help: "Addresses people open the console at besides the public URL, e.g. http://10.0.0.5:7400 on the controller's network. " +
				"Sign-in works at each: https addresses get Secure cookies, http addresses plain ones, chosen per request. " +
				"State changes are accepted from these origins. Changing the list needs your password.",
			Type: SettingStringList, Format: SettingFormatConsoleOrigin, Default: json.RawMessage(`[]`), MaxItems: 16, MaxLen: 255, Reauth: true}),
		ctl(SettingKey{Key: "console.link_url", Section: "console", Title: "Address in email links",
			Help: "Console base URL put into notification emails, e.g. the LAN address when the console is not public. Not set: the public URL.",
			Type: SettingURL, Default: json.RawMessage(`""`), MaxLen: 512}),
		// ---- origins ----
		ctl(SettingKey{Key: "origins.credentials", Section: "origins", Title: "Origin credential owners",
			Help: "Names proxy services may use as origin credential_ref and the customers allowed to use each. A name without customers is an " +
				"operator credential usable only by services without a customer. Key material stays on the edges.",
			Type: SettingObjectList, Default: json.RawMessage(`[]`), MaxItems: 256, FileKey: "controller.origin_credentials",
			Fields: []SettingField{str("name", "Name", true, 64), list("customers", "Customers", false, 256, 64)}}),

		// ---- cloud ----
		// Card PD2: no callback URL. New servers never connect to the
		// controller: it dials them (SSH or WinRM, then their control
		// listener) from its egress address, which the managed firewall
		// opens to.
		ctl(SettingKey{Key: "cloud.egress_addresses", Section: "cloud", Title: "Controller egress addresses",
			Help: "Public addresses (IP or CIDR) the controller's outbound connections come from. The managed firewall of new servers opens " +
				"SSH/WinRM and the node control listener only to these. Empty: the address detected by the outbound probe is used.",
			Type: SettingStringList, Default: json.RawMessage(`[]`), MaxItems: 8, MaxLen: 64}),
		ctl(SettingKey{Key: "cloud.egress_probe_url", Section: "cloud", Title: "Egress probe URL",
			Help: "An https service that answers a GET with the caller's public IP address as plain text. The controller asks it to detect its " +
				"egress address; empty turns detection off (set the egress addresses instead).",
			Type: SettingURL, Default: json.RawMessage(`"https://checkip.amazonaws.com"`), MaxLen: 512}),
		ctl(SettingKey{Key: "cloud.reach_timeout", Section: "cloud", Title: "Reach timeout",
			Help: "How long the controller keeps trying to open SSH/WinRM to a new server once it runs. A server it cannot reach in time fails " +
				"at once with the reason and is deleted.",
			Type: SettingDuration, Default: json.RawMessage(`"5m"`), Min: i64(60), Max: i64(3600)}),
		ctl(SettingKey{Key: "cloud.enroll_timeout", Section: "cloud", Title: "Enroll timeout",
			Help: "How long a new server may take to boot, install and enroll before the provision counts as failed.",
			Type: SettingDuration, Default: json.RawMessage(`"30m"`), Min: i64(5 * 60), Max: i64(24 * 3600), FileKey: "controller.cloud.enroll_timeout"}),
		ctl(SettingKey{Key: "cloud.concurrency", Section: "cloud", Title: "Provisions at once",
			Help: "Provisioning jobs worked on at the same time. Changes resize the worker pool at once; running jobs finish.",
			Type: SettingInt, Default: json.RawMessage(`4`), Min: i64(1), Max: i64(64), FileKey: "controller.cloud.concurrency"}),
		ctl(SettingKey{Key: "cloud.packages", Section: "cloud", Title: "Custom packages",
			Help: "Extra Eridian packages for new servers. The controller downloads each (https), verifies its sha256 and copies it to the " +
				"server over SSH/WinRM; servers never download anything. Packages from the signed release feed for this controller's version " +
				"are offered automatically; entries here take precedence.",
			Type: SettingObjectList, Default: json.RawMessage(`[]`), MaxItems: 12, FileKey: "controller.cloud.packages",
			Fields: []SettingField{enum("os", "OS", true, "linux", "windows"), enum("arch", "Processor", true, "amd64", "arm64"),
				str("url", "Package URL (https)", true, 1024), str("sha256", "SHA-256", true, 64)}}),
		ctl(SettingKey{Key: "cloud.release_feed_url", Section: "cloud", Title: "Release feed URL",
			Help: "Where signed releases are published; <url>/<version>/SHA256SUMS and its .ed25519.sig are fetched for this controller's version.",
			Type: SettingURL, Default: json.RawMessage(`"https://eridian.cloud/download"`), MaxLen: 512}),
		ctl(SettingKey{Key: "cloud.release_keys", Section: "cloud", Title: "Extra release signing keys",
			Help: "The official Eridian release key (eridian-release.pub) is always trusted, so stock images get packages from the signed " +
				"release feed without setup. Add Ed25519 public keys (ed25519:<base64>) here for a key rotation or your own signed builds. " +
				"To stop using the feed, clear the release feed URL. Changing the trust anchors needs your password.",
			Type: SettingStringList, Format: SettingFormatEd25519Key, Default: json.RawMessage(`[]`), MaxItems: 8, MaxLen: 128, Reauth: true}),

		// ---- remote enrollment ----
		// Card PD4: no callback URL. The controller is private and only
		// dials out: installed servers open a control listener and enroll
		// over the connection the controller opens to it.
		ctl(SettingKey{Key: "remote.concurrency", Section: "remote", Title: "Enrollments at once",
			Type: SettingInt, Default: json.RawMessage(`4`), Min: i64(1), Max: i64(64), FileKey: "controller.remote_enroll.concurrency"}),
		ctl(SettingKey{Key: "remote.package_dir", Section: "remote", Title: "Package directory",
			Help: "Absolute directory on the controller holding signed agent packages (<name> plus <name>.sig).",
			Type: SettingString, Default: json.RawMessage(`""`), MaxLen: 1024, FileKey: "controller.remote_enroll.package_dir", Reauth: true}),
		ctl(SettingKey{Key: "remote.trusted_keys", Section: "remote", Title: "Package signing keys",
			Help: "Ed25519 public keys (ed25519:<base64>) a package must verify against. Changing the trust anchors needs your password.",
			Type: SettingStringList, Default: json.RawMessage(`[]`), MaxItems: 16, MaxLen: 128, Format: SettingFormatEd25519Key,
			FileKey: "controller.remote_enroll.trusted_keys", Reauth: true}),
		ctl(SettingKey{Key: "remote.targets", Section: "remote", Title: "Targets",
			Help: "The only hosts Eridian may enroll. host_key pins the identity: SHA256:<base64> OpenSSH fingerprint (ssh), sha256:<hex> of the " +
				"WinRM certificate (winrm) or the agent's node key (agent). credential is a stored credential (scred_...) or, deprecated, a " +
				"credential name from the configuration file. network says where the host is: lan (the controller's network) or remote " +
				"(elsewhere, e.g. a cloud). ssh and winrm hosts get a control listener (control_listen, default <address host>:7405) and enroll over " +
				"the connection the controller opens to it; nothing connects to the controller.",
			Type: SettingObjectList, Default: json.RawMessage(`[]`), MaxItems: 500, FileKey: "controller.remote_enroll.targets", Reauth: true,
			Fields: []SettingField{
				str("name", "Name", true, 63), enum("transport", "Transport", true, "agent", "ssh", "winrm"),
				str("address", "Address (host:port)", true, 255), str("host_key", "Pinned host key", true, 128),
				enum("network", "Network", false, "lan", "remote"), str("control_listen", "Control listener the controller dials (host:port)", false, 255),
				{Name: "credential", Title: "Credential", Type: SettingString, MaxLen: 64,
					SecretKinds: []string{CredentialKindRemoteSSHKey, CredentialKindRemoteSSHPass, CredentialKindRemoteWinRMBasic}},
				str("user", "User (overrides the credential's)", false, 64),
				enum("os", "Expected OS", false, "linux", "windows"), enum("arch", "Expected processor", false, "amd64", "arm64"),
				str("package", "Package file", false, 255), list("roles", "Roles", false, 3, 16), enum("become", "Become", false, "sudo")}}),

		// ---- ACME ----
		ctl(SettingKey{Key: "acme.directory_url", Section: "acme", Title: "Directory URL",
			Help: "The CA's ACME directory, e.g. https://acme-v02.api.letsencrypt.org/directory. Not set: managed certificates are off.",
			Type: SettingURL, Default: json.RawMessage(`""`), MaxLen: 1024, FileKey: "controller.acme.directory_url"}),
		ctl(SettingKey{Key: "acme.email", Section: "acme", Title: "Account email",
			Type: SettingString, Default: json.RawMessage(`""`), MaxLen: 254, FileKey: "controller.acme.email"}),
		ctl(SettingKey{Key: "acme.accept_terms", Section: "acme", Title: "Accept the CA's terms of service",
			Help: "Must be on to order certificates.", Type: SettingBool, Default: json.RawMessage(`false`), FileKey: "controller.acme.accept_terms"}),
		ctl(SettingKey{Key: "acme.ca_pem", Section: "acme", Title: "Extra trusted roots (PEM)",
			Type: SettingText, Format: SettingFormatPEM, Default: json.RawMessage(`""`), FileKey: "controller.acme.ca_file", Reauth: true}),

		// ---- IP geolocation (global zones, contract v44) ----
		ctl(SettingKey{Key: "geoip.enabled", Section: "geoip", Title: "Download the IP geolocation database",
			Help: "Global zones send each client to the nearest site, and country rules allow or refuse a client, by locating its IP address in " +
				"DB-IP's free City Lite database (" + GeoIPAttribution + "). The controller downloads it only while a global zone, or a service " +
				"or draft with country rules, exists, refreshes it and hands it to the servers that need it. Off: no new downloads; without a " +
				"database lookups route every client from their own site and servers refuse requests to services with country rules.",
			Type: SettingBool, Default: json.RawMessage(`true`)}),
		ctl(SettingKey{Key: "geoip.url_template", Section: "geoip", Title: "Download URL",
			Help: "Gzipped MMDB file to download; {year} and {month} are replaced by the current month (the previous month is tried " +
				"when this month's file is not published yet). Downloads go through the controller's outbound proxy settings like other downloads.",
			Type: SettingURL, Default: json.RawMessage(`"` + DefaultGeoIPURLTemplate + `"`), MaxLen: 1024}),
		ctl(SettingKey{Key: "geoip.refresh_interval", Section: "geoip", Title: "Refresh interval",
			Help: "How often the controller checks for a newer database. DB-IP publishes monthly; an alert is raised when the database is older than 60 days.",
			Type: SettingDuration, Default: json.RawMessage(`"168h"`), Min: i64(3600), Max: i64(90 * 24 * 3600)}),

		// ---- SMTP ----
		ctl(SettingKey{Key: "smtp.host", Section: "smtp", Title: "Server host",
			Help: "Mail server host name or IP. Not set: email notifications are off.",
			Type: SettingString, Default: json.RawMessage(`""`), MaxLen: 253, FileKey: "controller.smtp.host"}),
		ctl(SettingKey{Key: "smtp.port", Section: "smtp", Title: "Port", Help: "0: 587 for starttls, 465 for tls, 25 for none.",
			Type: SettingInt, Default: json.RawMessage(`0`), Min: i64(0), Max: i64(65535), FileKey: "controller.smtp.port"}),
		ctl(SettingKey{Key: "smtp.security", Section: "smtp", Title: "Security",
			Help: "starttls upgrades or fails; tls is implicit TLS; none is plain text (only to a loopback relay when authenticating).",
			Type: SettingEnum, Options: []string{"starttls", "tls", "none"}, Default: json.RawMessage(`"starttls"`), FileKey: "controller.smtp.security"}),
		ctl(SettingKey{Key: "smtp.from", Section: "smtp", Title: "From address", Help: `Sender, e.g. "Eridian <alerts@example.com>".`,
			Type: SettingString, Default: json.RawMessage(`""`), MaxLen: 320, FileKey: "controller.smtp.from"}),
		ctl(SettingKey{Key: "smtp.username", Section: "smtp", Title: "Username",
			Type: SettingString, Default: json.RawMessage(`""`), MaxLen: 256, FileKey: "controller.smtp.username"}),
		ctl(SettingKey{Key: "smtp.password", Section: "smtp", Title: "Password",
			Help: "A stored credential of kind smtp.password; the password itself is never part of the settings. Needs your password.",
			Type: SettingSecretRef, SecretKind: CredentialKindSMTPPassword, Default: json.RawMessage(`""`), Reauth: true}),
		ctl(SettingKey{Key: "smtp.hello_name", Section: "smtp", Title: "EHLO name", Help: "Default: localhost.",
			Type: SettingString, Default: json.RawMessage(`""`), MaxLen: 253, FileKey: "controller.smtp.hello_name"}),
		ctl(SettingKey{Key: "smtp.timeout", Section: "smtp", Title: "Delivery timeout",
			Type: SettingDuration, Default: json.RawMessage(`"30s"`), Min: i64(1), Max: i64(300), FileKey: "controller.smtp.timeout"}),
		ctl(SettingKey{Key: "smtp.ca_pem", Section: "smtp", Title: "Extra trusted roots (PEM)",
			Help: "CA certificates to trust for the mail server, in addition to the system roots. Needs your password.",
			Type: SettingText, Format: SettingFormatPEM, Default: json.RawMessage(`""`), FileKey: "controller.smtp.ca_file", Reauth: true}),

		// ---- MCP ----
		ctl(SettingKey{Key: "mcp.enabled", Section: "mcp", Title: "Remote MCP endpoint",
			Help: "Serve /mcp and the OAuth authorization server at the controller's https address (the public URL setting; a name on your own " +
				"network is fine). AI clients that can reach that address use it, typically on the LAN; agents on a machine with the eridian " +
				"binary can use `eridian mcp` over stdio instead. Nothing has to be public: an AI app hosted elsewhere only connects if you " +
				"choose to expose the address to it. Turning it off ends every MCP session. Changing it needs your password, or an API credential " +
				"or MCP client granted credentials.secret_write.",
			Type: SettingBool, Default: json.RawMessage(`false`), FileKey: "controller.mcp.enabled", Reauth: true}),
		ctl(SettingKey{Key: "mcp.allowed_origins", Section: "mcp", Title: "Allowed browser origins",
			Help: "Extra origins (https://host[:port]) that may call /mcp and the token endpoint; the public URL's origin is always allowed.",
			Type: SettingStringList, Format: SettingFormatOrigin, Default: json.RawMessage(`[]`), MaxItems: 32, MaxLen: 255,
			FileKey: "controller.mcp.allowed_origins", Reauth: true}),
		ctl(SettingKey{Key: "mcp.access_token_ttl", Section: "mcp", Title: "Access token lifetime",
			Type: SettingDuration, Default: json.RawMessage(`"1h"`), Min: i64(5 * 60), Max: i64(24 * 3600), FileKey: "controller.mcp.access_token_ttl"}),
		ctl(SettingKey{Key: "mcp.refresh_token_ttl", Section: "mcp", Title: "Idle authorization lifetime",
			Help: "How long an unused authorization stays valid; every refresh extends it.",
			Type: SettingDuration, Default: json.RawMessage(`"720h"`), Min: i64(3600), Max: i64(2160 * 3600), FileKey: "controller.mcp.refresh_token_ttl"}),
		ctl(SettingKey{Key: "mcp.dynamic_registration", Section: "mcp", Title: "Dynamic client registration",
			Help: "Let MCP clients register themselves (RFC 7591). Off: only the clients listed below can connect.",
			Type: SettingBool, Default: json.RawMessage(`true`), FileKey: "controller.mcp.dynamic_registration", Reauth: true}),
		ctl(SettingKey{Key: "mcp.clients", Section: "mcp", Title: "Pre-registered clients",
			Help: "Public OAuth clients (PKCE, no secret) with their exact redirect URIs (https, or http to a loopback host).",
			Type: SettingObjectList, Default: json.RawMessage(`[]`), MaxItems: 50, FileKey: "controller.mcp.clients", Reauth: true,
			Fields: []SettingField{str("id", "Client ID", true, 64), str("name", "Name", true, 100),
				list("redirect_uris", "Redirect URIs", true, 10, 2000)}}),

		// ---- automatic nameserver names (contract v50) ----
		ctl(SettingKey{Key: SettingDNSNameserverDomain, Section: "dns", Title: "Nameserver domain",
			Help: "A domain already under DNS > Domains (hosted, or at a DNS provider). Every server with the nameserver on gets the lowest free " +
				"name ns1, ns2, ... in it, and the controller keeps that name's A and AAAA records pointing at the server. A name typed on a " +
				"server wins. Records it did not write are never replaced without asking. Empty: names are typed on each server. Changing it " +
				"renames the automatic nameservers: update the registrars of the domains that use them.",
			Type: SettingString, Ref: SettingRefDNSDomain, Default: json.RawMessage(`""`), MaxLen: 64}),
		// ---- shares (contract v45) ----
		ctl(SettingKey{Key: SettingShareUploadMaxBytes, Section: "shares", Title: "Largest file upload",
			Help: "Largest file (bytes) the API, console and MCP may upload into a share through the controller. The controller streams " +
				"each upload to one writing member and keeps nothing; MCP uploads are capped at 8 MiB regardless.",
			Type: SettingInt, Default: json.RawMessage(`536870912`), Min: i64(1), Max: i64(MaxShareUploadBytes)}),
	}
}

// ---- typed values (consumers unmarshal these) ----

// SettingsOriginCredential is one origins.credentials item.
type SettingsOriginCredential struct {
	Name      string   `json:"name"`
	Customers []string `json:"customers,omitempty"`
}

// SettingsPackage is one cloud.packages item.
type SettingsPackage struct {
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

// SettingsRemoteTarget is one remote.targets item.
type SettingsRemoteTarget struct {
	Name       string   `json:"name"`
	Transport  string   `json:"transport"`
	Address    string   `json:"address"`
	HostKey    string   `json:"host_key"`
	Network    string   `json:"network,omitempty"`        // lan (default) or remote (card PD4)
	Control    string   `json:"control_listen,omitempty"` // control listener host:port (card PD4)
	Credential string   `json:"credential,omitempty"`
	User       string   `json:"user,omitempty"`
	OS         string   `json:"os,omitempty"`
	Arch       string   `json:"arch,omitempty"`
	Package    string   `json:"package,omitempty"`
	Roles      []string `json:"roles,omitempty"`
	Become     string   `json:"become,omitempty"`
}

// RetiredSettingKeys are keys earlier versions stored that no longer
// exist; they are dropped when the settings document is read so saving
// it again is not refused. Card PD4 retired remote.callback_url and card
// PD2 cloud.callback_url (the controller never needs a callback).
var RetiredSettingKeys = map[string]bool{"remote.callback_url": true, "cloud.callback_url": true}

// SchemaACMEStatus is GET /api/v1/certificates/acme (card ST2).
const SchemaACMEStatus = "eridian.acme_status/v1"

// ACMEStatus says whether managed certificates can be ordered now.
type ACMEStatus struct {
	Schema       string `json:"schema"`
	Enabled      bool   `json:"enabled"`
	DirectoryURL string `json:"directory_url,omitempty"`
	// Reason explains what to set while Enabled is false.
	Reason string `json:"reason,omitempty"`
	// SettingsSection is the settings section to change ("acme").
	SettingsSection string `json:"settings_section"`
}

// ---- file credentials (deprecated) ----

// File credential schemas (card ST2).
const (
	SchemaFileCredentials        = "eridian.file_credentials/v1"         // GET /api/v1/settings/file-credentials
	SchemaFileCredentialImport   = "eridian.file_credential_import/v1"   // POST /api/v1/settings/file-credentials/import
	SchemaFileCredentialImported = "eridian.file_credential_imported/v1" // its answer
)

// File credential sources.
const (
	FileCredentialCloud  = "cloud"  // controller.cloud.credentials
	FileCredentialRemote = "remote" // controller.remote_enroll.credentials
	FileCredentialSMTP   = "smtp"   // controller.smtp.password_file
)

// FileCredential is a credential still read from a file on the
// controller. File references are deprecated: import each into a stored
// credential (encrypted in the controller's secret store), which also
// re-points what uses it.
type FileCredential struct {
	Source string `json:"source"` // FileCredential*
	Name   string `json:"name"`
	// Kind is the stored-credential kind an import creates.
	Kind string `json:"kind"`
	User string `json:"user,omitempty"`
	File string `json:"file"`
	// UsedBy names what uses it ("target sfo-07", "account acct_...",
	// "smtp").
	UsedBy     []string `json:"used_by"`
	Deprecated bool     `json:"deprecated"`
}

// FileCredentials lists them.
type FileCredentials struct {
	Schema string           `json:"schema"`
	Items  []FileCredential `json:"items"`
}

// FileCredentialImport imports one file credential (password-confirmed).
type FileCredentialImport struct {
	Schema string `json:"schema"`
	Source string `json:"source"`
	Name   string `json:"name"`
	// StoredName names the new stored credential (default: Name).
	StoredName string `json:"stored_name,omitempty"`
	CredentialReauth
}

// FileCredentialImported answers an import.
type FileCredentialImported struct {
	Schema     string           `json:"schema"`
	Credential StoredCredential `json:"credential"`
	// Repointed lists what now names the stored credential.
	Repointed []string `json:"repointed"`
	// SettingsRevision is the settings revision that re-pointed remote
	// targets or smtp.password (0: none written).
	SettingsRevision uint64 `json:"settings_revision,omitempty"`
}

// SettingsMCPClient is one mcp.clients item.
type SettingsMCPClient struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	RedirectURIs []string `json:"redirect_uris"`
}

// ---- value checks ----

// FormatDuration renders d in the shortest whole unit ("90m", "1h",
// "45s"), the canonical form of duration values.
func FormatDuration(d time.Duration) string {
	switch {
	case d != 0 && d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d != 0 && d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	case d%time.Second == 0:
		return fmt.Sprintf("%ds", d/time.Second)
	}
	return d.String()
}

// ParseSettingDuration parses a duration value (canonical or any Go
// duration string).
func ParseSettingDuration(raw json.RawMessage) (time.Duration, bool) {
	var s string
	if json.Unmarshal(raw, &s) != nil || s == "" {
		return 0, false
	}
	d, err := time.ParseDuration(s)
	return d, err == nil
}

func validMultiline(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}

// CheckPEMCertificates reports whether s is one or more PEM CERTIFICATE
// blocks that parse (nothing else, no private keys).
func CheckPEMCertificates(s string) error {
	rest := []byte(s)
	n := 0
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return fmt.Errorf("only CERTIFICATE blocks are allowed, found %s", b.Type)
		}
		if _, err := x509.ParseCertificate(b.Bytes); err != nil {
			return fmt.Errorf("certificate %d does not parse", n+1)
		}
		n++
	}
	if n == 0 || len(bytes.TrimSpace(rest)) > 0 {
		return fmt.Errorf("must be PEM CERTIFICATE blocks")
	}
	return nil
}

// checkST2 validates the ST2 value types.
func (k SettingKey) checkST2(v any) (json.RawMessage, error) {
	field := "values." + k.Key
	bad := func(f, format string, a ...any) error {
		return Errorf(CodeInvalidArgument, format, a...).WithField(f)
	}
	switch k.Type {
	case SettingDuration:
		s, ok := v.(string)
		if !ok {
			return nil, bad(field, "must be a duration such as 30m or 1h")
		}
		d, err := time.ParseDuration(strings.TrimSpace(s))
		if err != nil {
			return nil, bad(field, "must be a duration such as 30m or 1h")
		}
		if (k.Min != nil && d < time.Duration(*k.Min)*time.Second) || (k.Max != nil && d > time.Duration(*k.Max)*time.Second) {
			return nil, bad(field, "must be between %s and %s", FormatDuration(time.Duration(*k.Min)*time.Second), FormatDuration(time.Duration(*k.Max)*time.Second))
		}
		return json.Marshal(FormatDuration(d))
	case SettingText:
		s, ok := v.(string)
		if !ok {
			return nil, bad(field, "must be text")
		}
		s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
		max := k.MaxLen
		if max == 0 {
			max = MaxSettingText
		}
		if !validMultiline(s, max) {
			return nil, bad(field, "must be at most %d characters of text", max)
		}
		if k.Format == SettingFormatPEM && s != "" {
			if err := CheckPEMCertificates(s); err != nil {
				return nil, bad(field, "%v", err)
			}
		}
		if s != "" {
			s += "\n"
		}
		return json.Marshal(s)
	case SettingStringList:
		out, err := checkStringList(field, v, k.MaxItems, k.MaxLen)
		if err != nil {
			return nil, err
		}
		return json.Marshal(out)
	case SettingObjectList:
		arr, ok := v.([]any)
		if !ok {
			return nil, bad(field, "must be a list")
		}
		if k.MaxItems > 0 && len(arr) > k.MaxItems {
			return nil, bad(field, "at most %d entries", k.MaxItems)
		}
		out := make([]map[string]any, 0, len(arr))
		for i, x := range arr {
			obj, ok := x.(map[string]any)
			f := fmt.Sprintf("%s[%d]", field, i)
			if !ok {
				return nil, bad(f, "must be an object")
			}
			for name := range obj {
				if !slices.ContainsFunc(k.Fields, func(sf SettingField) bool { return sf.Name == name }) {
					return nil, bad(f+"."+name, "unknown field")
				}
			}
			item := map[string]any{}
			for _, sf := range k.Fields {
				cv, set, err := sf.check(f+"."+sf.Name, obj[sf.Name])
				if err != nil {
					return nil, err
				}
				if set {
					item[sf.Name] = cv
				} else if sf.Required {
					return nil, bad(f+"."+sf.Name, "required")
				}
			}
			out = append(out, item)
		}
		return json.Marshal(out)
	}
	return nil, bad(field, "unsupported type %s", k.Type)
}

func checkStringList(field string, v any, maxItems, maxLen int) ([]string, error) {
	bad := func(f, format string, a ...any) error {
		return Errorf(CodeInvalidArgument, format, a...).WithField(f)
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, bad(field, "must be a list of text values")
	}
	if maxItems > 0 && len(arr) > maxItems {
		return nil, bad(field, "at most %d entries", maxItems)
	}
	if maxLen == 0 {
		maxLen = maxSettingListItem
	}
	out := make([]string, 0, len(arr))
	for i, x := range arr {
		s, ok := x.(string)
		f := fmt.Sprintf("%s[%d]", field, i)
		if !ok {
			return nil, bad(f, "must be text")
		}
		s = strings.TrimSpace(s)
		if s == "" || !validText(s, maxLen) {
			return nil, bad(f, "must be 1-%d printable characters", maxLen)
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

// check validates one object field: set false when absent or empty.
func (sf SettingField) check(field string, v any) (any, bool, error) {
	bad := func(format string, a ...any) error {
		return Errorf(CodeInvalidArgument, format, a...).WithField(field)
	}
	if v == nil {
		return nil, false, nil
	}
	switch sf.Type {
	case SettingString, SettingEnum, SettingSecretRef:
		s, ok := v.(string)
		if !ok {
			return nil, false, bad("must be text")
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, false, nil
		}
		max := sf.MaxLen
		if max == 0 {
			max = 256
		}
		switch {
		case sf.Type == SettingEnum && !slices.Contains(sf.Options, s):
			return nil, false, bad("must be one of %s", strings.Join(sf.Options, ", "))
		case sf.Type == SettingSecretRef && ValidateID(s, PrefixStoredCredential) != nil:
			return nil, false, bad("must be a stored credential ID (scred_...)")
		case !validText(s, max):
			return nil, false, bad("must be at most %d printable characters", max)
		}
		return s, true, nil
	case SettingInt:
		n, ok := v.(json.Number)
		x, err := n.Int64()
		if !ok || err != nil {
			return nil, false, bad("must be an integer")
		}
		if (sf.Min != nil && x < *sf.Min) || (sf.Max != nil && x > *sf.Max) {
			return nil, false, bad("out of range")
		}
		return x, true, nil
	case SettingBool:
		b, ok := v.(bool)
		if !ok {
			return nil, false, bad("must be true or false")
		}
		return b, true, nil
	case SettingStringList:
		out, err := checkStringList(field, v, sf.MaxItems, sf.MaxLen)
		if err != nil {
			return nil, false, err
		}
		if len(out) == 0 {
			return nil, false, nil
		}
		return out, true, nil
	}
	return nil, false, bad("unsupported field type %s", sf.Type)
}

// SchemaMCPStatus is GET /api/v1/oauth/mcp-status (card ST2).
const SchemaMCPStatus = "eridian.mcp_status/v1"

// MCPStatus is the live remote MCP state shown on the consent page and in
// the console. CanEdit: the signed-in user may change it in Settings.
type MCPStatus struct {
	Schema                 string   `json:"schema"`
	Enabled                bool     `json:"enabled"`
	Resource               string   `json:"resource"`
	Issuer                 string   `json:"issuer"`
	DynamicRegistration    bool     `json:"dynamic_registration"`
	Clients                int      `json:"clients"`
	AllowedOrigins         []string `json:"allowed_origins"`
	AccessTokenTTLSeconds  int64    `json:"access_token_ttl_seconds"`
	RefreshTokenTTLSeconds int64    `json:"refresh_token_ttl_seconds"`
	CanEdit                bool     `json:"can_edit"`
}

// SchemaOriginCredentialNames is GET /api/v1/origin-credentials (card ST2).
const SchemaOriginCredentialNames = "eridian.origin_credential_names/v1"

// OriginCredentialNames lists the origin credential names (setting
// origins.credentials) a service of CustomerID ("" = unowned) may use.
type OriginCredentialNames struct {
	Schema     string   `json:"schema"`
	CustomerID string   `json:"customer_id,omitempty"`
	Names      []string `json:"names"`
}

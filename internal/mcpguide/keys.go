package mcpguide

import (
	"errors"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
)

// Scope says where a setting lives and how far it reaches.
type Scope string

const (
	// ScopeFile: the process configuration file (eridian.json) on one
	// host; read by that host's eridian process only.
	ScopeFile Scope = "file"
	// ScopeCluster: one versioned document stored by the controller and
	// delivered to every approved node (console, API).
	ScopeCluster Scope = "cluster"
	// ScopeGroupNode: a record per server group or per server stored by
	// the controller; a server's own record overrides its group's.
	ScopeGroupNode Scope = "group_node"
	// ScopeEnv: an environment variable of a eridian command.
	ScopeEnv Scope = "env"
	// ScopeInstaller: an environment variable read by the Linux package
	// installer only, when it writes the first configuration file.
	ScopeInstaller Scope = "installer"
	// ScopeFlag: a command-line flag.
	ScopeFlag Scope = "flag"
)

// Scopes lists the scopes in display order.
func Scopes() []Scope {
	return []Scope{ScopeFile, ScopeCluster, ScopeGroupNode, ScopeEnv, ScopeInstaller, ScopeFlag}
}

// Valid reports whether s is a known scope.
func (s Scope) Valid() bool {
	for _, k := range Scopes() {
		if s == k {
			return true
		}
	}
	return false
}

// Apply says when a change takes effect.
type Apply string

const (
	// ApplyRestart: read when the process starts; restart the service
	// (systemctl restart eridian, or restart the EridianNode service on
	// Windows) after changing it. There is no configuration reload signal.
	ApplyRestart Apply = "restart"
	// ApplyLive: delivered to running nodes in their next cluster snapshot;
	// no restart.
	ApplyLive Apply = "live"
	// ApplyReload: the referenced file's content is re-read automatically
	// when it changes; changing the key itself still needs a restart.
	ApplyReload Apply = "reload"
	// ApplyPerUse: the referenced file is read each time it is used, so
	// rotating its content needs no restart; changing the key itself does.
	ApplyPerUse Apply = "per_use"
	// ApplyInstall: read once by the package installer.
	ApplyInstall Apply = "install"
	// ApplyInvocation: read by each command run.
	ApplyInvocation Apply = "invocation"
)

// Valid reports whether a is a known apply mode.
func (a Apply) Valid() bool {
	switch a {
	case ApplyRestart, ApplyLive, ApplyReload, ApplyPerUse, ApplyInstall, ApplyInvocation:
		return true
	}
	return false
}

// ConfigKey documents one setting. File keys use the JSON path with "[]"
// for list elements ("agent.roots[].path"); cluster keys start with
// "transport.", group/server keys with "agent_settings.", environment
// variables with "env." and flags with "flag.".
type ConfigKey struct {
	Key     string `json:"key"`
	Scope   Scope  `json:"scope"`
	Type    string `json:"type"` // string, integer, boolean, duration, host:port, url, path, enum, list, object
	Summary string `json:"summary"`
	// Values describes valid values (ranges, formats).
	Values string   `json:"values,omitempty"`
	Enum   []string `json:"enum,omitempty"`
	// Default is the built-in value used when the key is unset, written as
	// it would appear in the configuration ("" = no built-in value).
	Default string `json:"default,omitempty"`
	// DefaultNote explains derived or absent defaults and what
	// `eridian config example` and the installers write.
	DefaultNote string `json:"default_note,omitempty"`
	Unit        string `json:"unit,omitempty"`
	// Required says when the key must be set ("" = optional).
	Required string `json:"required,omitempty"`
	// Roles that read the key (empty: every role / not role-specific).
	Roles []apiv1.Role `json:"roles,omitempty"`
	// Precedence explains which other settings override or are
	// overridden by this one.
	Precedence string `json:"precedence,omitempty"`
	// OverriddenBy lists keys that replace this key's value when set.
	OverriddenBy []string `json:"overridden_by,omitempty"`
	Interactions string   `json:"interactions,omitempty"`
	Apply        Apply    `json:"apply"`
	ApplyNote    string   `json:"apply_note,omitempty"`
	// Availability: platforms, roles and prerequisites.
	Availability string `json:"availability,omitempty"`
	// SecretRef marks keys whose value names secret material (a key or
	// password file) or is itself a secret (tokens, passphrases). The
	// guide never reads such files or variables and never echoes their
	// values.
	SecretRef bool     `json:"secret_ref,omitempty"`
	Example   string   `json:"example,omitempty"`
	Related   []string `json:"related,omitempty"`
	Sources   []string `json:"sources"`
}

func (k ConfigKey) check() error {
	switch {
	case k.Key == "" || NormalizeKey(k.Key) != k.Key:
		return errors.New("key must be normalized")
	case !k.Scope.Valid():
		return errors.New("unknown scope")
	case k.Type == "" || strings.TrimSpace(k.Summary) == "":
		return errors.New("type and summary are required")
	case !k.Apply.Valid():
		return errors.New("unknown apply mode")
	case len(k.Sources) == 0:
		return errors.New("at least one source required")
	case len(k.Enum) > 0 && k.Type != "enum" && k.Type != "list":
		return errors.New("enum values need type enum or list")
	}
	return nil
}

func (k ConfigKey) clone() ConfigKey {
	k.Enum = append([]string(nil), k.Enum...)
	k.Roles = append([]apiv1.Role(nil), k.Roles...)
	k.OverriddenBy = append([]string(nil), k.OverriddenBy...)
	k.Related = append([]string(nil), k.Related...)
	k.Sources = append([]string(nil), k.Sources...)
	return k
}

// azureOptionsAvail is where Azure credential server options are set (v32).
const azureOptionsAvail = "Console Cloud accounts → Azure account → Server options → Edit options; API GET/PATCH " +
	"/api/v1/credentials/{id}/options (cluster.read / cluster.edit, If-Match; no secret passes); MCP eridian_cloud_account_options."

// Source files the keys were checked against.
const (
	srcConfig      = "internal/config/config.go"
	srcExample     = "internal/config/example.go"
	srcRemote      = "internal/config/remote.go"
	srcCloud       = "internal/config/cloud.go"
	srcTLS         = "internal/config/tls.go"
	srcSMTP        = "internal/config/smtp.go"
	srcGuide       = "docs/operator-guide.md"
	srcArch        = "docs/architecture.md"
	srcCLI         = "internal/cli/cli.go"
	srcTransport   = "api/v1/transport.go"
	srcAgentSet    = "api/v1/agent_settings.go"
	srcCloudSet    = "api/v1/cloud_catalog.go"
	srcCloudCred   = "api/v1/cloud.go"
	srcSettings    = "api/v1/cluster_settings.go"
	srcReplicator  = "internal/transfer/replicator.go"
	srcPostinst    = "packaging/linux/postinst.sh"
	srcPackaging   = "packaging/linux/README.md"
	srcBackupKeys  = "internal/backup/keys.go"
	srcEdgeRole    = "internal/roles/edge/edge.go"
	srcRoutingEdg  = "internal/routing/edge.go"
	srcOriginNet   = "internal/publish/originnet.go"
	srcMCP         = "internal/config/mcp.go"
	srcMCPDoc      = "docs/mcp-remote.md"
	srcMCPServer   = "internal/mcpserver/credential.go"
	srcMCPStdio    = "internal/mcpserver/stdio.go"
	srcMCPDocLocal = "docs/mcp.md"
)

var (
	roleController = []apiv1.Role{apiv1.RoleController}
	roleAgent      = []apiv1.Role{apiv1.RoleAgent}
	roleLookup     = []apiv1.Role{apiv1.RoleLookup}
	roleEdge       = []apiv1.Role{apiv1.RoleEdge}
	roleNodes      = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleLookup, apiv1.RoleEdge}
)

const (
	listenValues  = "host:port; empty host or 0.0.0.0/:: binds every interface; port 0-65535 (0 = ephemeral); must not bind the same port as another listener on an overlapping interface"
	absPath       = "absolute path"
	credNameRule  = "1-63 lowercase letters, digits, '.', '_' or '-'; unique"
	credFileApply = "The path is read at start; the file's content is read each time it is used, so rotating the content needs no restart."
	certReload    = "Certificate files are re-read about every 10 s when they change; adding or removing entries needs a restart."
	controllerOS  = "Controller role: Linux amd64/arm64 only."
	nodeOS        = "Linux amd64/arm64 and Windows x64."
)

// configKeys is the catalog. Order: file keys in document order, then
// cluster, group/server, environment, installer and flag settings.
func configKeys() []ConfigKey {
	return withLiveSettings(append([]ConfigKey{
		// --- top level ---
		{Key: "schema", Scope: ScopeFile, Type: "string", Summary: "Configuration format identifier.",
			Values: `exactly "eridian.config/v1"`, Required: "always", Apply: ApplyRestart,
			Example: `"eridian.config/v1"`, Related: []string{"config-file"}, Sources: []string{srcConfig}},
		{Key: "roles", Scope: ScopeFile, Type: "list", Summary: "Roles this process runs. One process may run several (single-host setups run all four).",
			Enum: []string{"controller", "agent", "lookup", "edge"}, Values: "at least one, no duplicates",
			Required: "always", Precedence: "`eridian run --role` (flag.--role) replaces the list for that invocation.",
			OverriddenBy: []string{"flag.--role"}, Apply: ApplyRestart,
			DefaultNote:  "No built-in value. The Linux package writes controller unless ERIDIAN_ROLES says otherwise.",
			Availability: controllerOS + " Node roles: " + nodeOS, Example: `["agent", "lookup", "edge"]`,
			Related: []string{"architecture", "env.ERIDIAN_ROLES"}, Sources: []string{srcConfig, srcGuide}},
		{Key: "data_dir", Scope: ScopeFile, Type: "path", Summary: "State directory: <data_dir>/controller (controller database, CA, backups) and <data_dir>/node (identity, inventory.db, routing.db); the edge cache lives in <data_dir>/edge/cache.",
			Values: absPath + "; agent share roots must not overlap it", Required: "always", Apply: ApplyRestart,
			DefaultNote:  `No built-in value. config example and the installers write /var/lib/eridian (Linux) or C:\ProgramData\Eridian (Windows).`,
			Interactions: "Moving it loses node identity and controller state unless the content moves too; take a backup first.",
			Example:      `"/var/lib/eridian"`, Related: []string{"storage-layout", "workflow-backup-upgrade"}, Sources: []string{srcConfig, srcExample, srcGuide}},
		{Key: "controller_url", Scope: ScopeFile, Type: "url", Summary: "https URL of the controller's node listener (controller.node_listen) that this node enrolls with and connects to.",
			Values: "absolute https URL without credentials (the node listener always uses TLS)", Roles: roleNodes,
			Required:   "for agent, lookup and edge roles unless the controller runs in the same process",
			Precedence: "When the controller role runs in-process and this is unset, the node side uses controller.node_listen on loopback.",
			Apply:      ApplyRestart, Example: `"https://ctl.example.net:7404"`,
			Related: []string{"controller.node_listen", "workflow-enroll-node", "env.ERIDIAN_CONTROLLER_URL"}, Sources: []string{srcConfig, srcArch}},
		{Key: "shutdown_timeout", Scope: ScopeFile, Type: "duration", Summary: "How long a graceful stop waits for services (stopped in reverse role order) before giving up.",
			Values: "Go duration string, 1s-10m", Default: "30s", Unit: "duration", Apply: ApplyRestart,
			Example: `"30s"`, Sources: []string{srcConfig, srcArch}},
		{Key: "log", Scope: ScopeFile, Type: "object", Summary: "Structured logging to stderr (journald under systemd).", Apply: ApplyRestart,
			Sources: []string{srcConfig}},
		{Key: "log.level", Scope: ScopeFile, Type: "enum", Summary: "Minimum log level.", Enum: []string{"debug", "info", "warn", "error"},
			Default: "info", Apply: ApplyRestart, Example: `"info"`, Related: []string{"troubleshoot-config"}, Sources: []string{srcConfig}},
		{Key: "log.format", Scope: ScopeFile, Type: "enum", Summary: "Log line format.", Enum: []string{"text", "json"},
			Default: "text", Apply: ApplyRestart, Example: `"json"`, Sources: []string{srcConfig}},

		// --- controller ---
		{Key: "controller", Scope: ScopeFile, Type: "object", Summary: "Controller role settings. The controller never serves published content.",
			Required: "when the controller role is enabled", Roles: roleController, Apply: ApplyRestart, Availability: controllerOS,
			Related: []string{"architecture"}, Sources: []string{srcConfig}},
		{Key: "controller.listen", Scope: ScopeFile, Type: "host:port", Summary: "Console and API listener (plain HTTP).",
			Values: listenValues, Required: "when the controller role is enabled", Roles: roleController, Apply: ApplyRestart,
			DefaultNote:  "No built-in value. config example and the Linux package write 127.0.0.1:7400 (loopback; reach it through an SSH tunnel or a TLS reverse proxy). ERIDIAN_LISTEN sets it at install.",
			Interactions: "Plain HTTP: put it behind a TLS reverse proxy and set controller.public_url to the https address.",
			Example:      `"127.0.0.1:7400"`, Related: []string{"ports", "controller.public_url", "env.ERIDIAN_LISTEN"}, Sources: []string{srcConfig, srcExample, srcGuide}},
		{Key: "controller.public_url", Scope: ScopeFile, Type: "url", Summary: "The console's base URL for setup and invitation links, OAuth issuer and cookie mode. A name on your own network is fine; it need not be public (card PD4).",
			Values: "absolute http(s) URL without credentials", Roles: roleController, Apply: ApplyRestart,
			DefaultNote:  "Unset: links use the listener address (see eridian setup-url).",
			Interactions: "An https URL makes the session cookie __Host-eridian_session with Secure for requests made at it; requests at other console addresses (setting console.origins, e.g. a LAN http address) get their own cookie mode.",
			Example:      `"https://console.example.net"`, Related: []string{"controller.listen", "accounts-access"}, Sources: []string{srcConfig, srcGuide}},
		{Key: "controller.node_listen", Scope: ScopeFile, Type: "host:port", Summary: "Mutual-TLS listener LAN nodes enroll and connect to (node_dials). Optional: without it only servers the controller dials (control_listener) can join.",
			Values: listenValues, Roles: roleController, Apply: ApplyRestart,
			DefaultNote:  "No built-in value. config example writes :7404.",
			Interactions: "LAN nodes reach it through controller_url. Servers elsewhere never dial it: the controller dials their control_listener (the controller is private and only dials out).",
			Example:      `"0.0.0.0:7404"`, Related: []string{"controller_url", "ports", "workflow-enroll-node"}, Sources: []string{srcConfig, srcExample, srcGuide}},

		// remote enrollment
		{Key: "controller.remote_enroll", Scope: ScopeFile, Type: "object", Summary: "Eridian-initiated enrollment over SSH, WinRM or to preinstalled agents. Only listed targets can be enrolled; the API starts enrollments by target name and never accepts an address. Nothing calls back: installed servers get a control listener and enroll over the connection the controller opens.",
			Roles: roleController, Apply: ApplyRestart, Related: []string{"remote-enrollment"}, Sources: []string{srcRemote, srcArch}},
		{Key: "controller.remote_enroll.callback_url", Scope: ScopeFile, Type: "url", Summary: "Retired (card PD4): accepted in old files and ignored. Nothing calls back to the controller; installed servers enroll over the connection the controller opens to their control listener.",
			Roles: roleController, Apply: ApplyRestart, Related: []string{"remote-enrollment", "control_listener"}, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.package_dir", Scope: ScopeFile, Type: "path", Summary: "Directory of signed agent packages: <name> plus <name>.sig.",
			Values: absPath, Required: "for ssh and winrm targets", Roles: roleController, Apply: ApplyRestart,
			Related: []string{"remote-enrollment"}, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.trusted_keys", Scope: ScopeFile, Type: "list", Summary: "Ed25519 package-signing public keys; a package must verify against one of them.",
			Values: `"ed25519:<base64 of 32 bytes>"`, Required: "at least one for ssh and winrm targets", Roles: roleController, Apply: ApplyRestart,
			Related: []string{"remote-enrollment"}, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.concurrency", Scope: ScopeFile, Type: "integer", Summary: "Simultaneous enrollment attempts.",
			Values: "1-64 (0 = default)", Default: "4", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.credentials", Scope: ScopeFile, Type: "list", Summary: "Named credential references (files on the controller; read when an attempt runs, never stored or returned).",
			Roles: roleController, Apply: ApplyPerUse, ApplyNote: credFileApply, Related: []string{"remote-enrollment"}, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.credentials[].name", Scope: ScopeFile, Type: "string", Summary: "Credential name targets refer to.",
			Values: credNameRule, Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.credentials[].kind", Scope: ScopeFile, Type: "enum", Summary: "Credential kind: ssh_key (user + key_file, optional passphrase_file), ssh_password (user + password_file), winrm_basic (user + password_file, HTTPS only).",
			Enum: []string{"ssh_key", "ssh_password", "winrm_basic"}, Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.credentials[].user", Scope: ScopeFile, Type: "string", Summary: "Login user on the target.",
			Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.credentials[].key_file", Scope: ScopeFile, Type: "path", Summary: "SSH private key file, readable only by the controller's user.",
			Values: absPath, Required: "for kind ssh_key; not used with other kinds", Roles: roleController, Apply: ApplyPerUse, ApplyNote: credFileApply,
			SecretRef: true, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.credentials[].passphrase_file", Scope: ScopeFile, Type: "path", Summary: "File holding the SSH key's passphrase.",
			Values: absPath, Required: "only for kind ssh_key with an encrypted key", Roles: roleController, Apply: ApplyPerUse, ApplyNote: credFileApply,
			SecretRef: true, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.credentials[].password_file", Scope: ScopeFile, Type: "path", Summary: "File holding the SSH or WinRM password.",
			Values: absPath, Required: "for kinds ssh_password and winrm_basic", Roles: roleController, Apply: ApplyPerUse, ApplyNote: credFileApply,
			SecretRef: true, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets", Scope: ScopeFile, Type: "list", Summary: "Authorized hosts.",
			Roles: roleController, Apply: ApplyRestart, Related: []string{"remote-enrollment"}, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].name", Scope: ScopeFile, Type: "string", Summary: "Target name used to start an enrollment.",
			Values: credNameRule, Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].transport", Scope: ScopeFile, Type: "enum", Summary: "How the controller reaches the host: ssh installs a .deb/.rpm, winrm installs the MSI, agent pushes an invitation to a preinstalled agent's accept_enrollment listener.",
			Enum: []string{"agent", "ssh", "winrm"}, Required: "always", Roles: roleController, Apply: ApplyRestart,
			Related: []string{"accept_enrollment"}, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].address", Scope: ScopeFile, Type: "host:port", Summary: "Target address.",
			Values: "host:port, port not 0", Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].host_key", Scope: ScopeFile, Type: "string", Summary: "Pins the host identity.",
			Values:   `ssh: OpenSSH fingerprint "SHA256:<base64>" (ssh-keyscan | ssh-keygen -lf -); winrm: "sha256:<hex>" of the HTTPS certificate; agent: the node key fingerprint "sha256:<hex>" printed by eridian identity`,
			Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].network", Scope: ScopeFile, Type: "enum", Summary: "Where the host is: lan (the controller's network) or remote (elsewhere). Its control address is recorded as LAN or public; remote agent targets are dialed on their control listener instead of getting an invitation pushed.",
			Enum: []string{"lan", "remote"}, Default: "lan", Roles: roleController, Apply: ApplyRestart, Related: []string{"control_listener", "remote-enrollment"}, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].control_listen", Scope: ScopeFile, Type: "host:port", Summary: "The control listener the controller dials to enroll the host (ssh and winrm installs configure it; remote agents run it).",
			Values: "host:port", DefaultNote: "ssh/winrm: the address's host with port 7405; remote agent: the address", Roles: roleController, Apply: ApplyRestart,
			Related: []string{"control_listener", "remote-enrollment"}, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].credential", Scope: ScopeFile, Type: "string", Summary: "Name of a remote_enroll credential.",
			Values:   "ssh targets: an ssh_key or ssh_password credential; winrm targets: winrm_basic; agent targets: none",
			Required: "for ssh and winrm targets", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].user", Scope: ScopeFile, Type: "string", Summary: "User to log in as; overrides the credential's user (needed with stored credentials that carry none).",
			Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].os", Scope: ScopeFile, Type: "enum", Summary: "Expected platform OS, checked on the host.",
			Enum: []string{"linux", "windows"}, Values: "set together with arch; ssh targets: linux; winrm targets: windows",
			Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].arch", Scope: ScopeFile, Type: "enum", Summary: "Expected platform architecture, checked on the host.",
			Enum: []string{"amd64", "arm64"}, Values: "set together with os; must be a supported platform (windows: amd64)",
			Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote, srcGuide}},
		{Key: "controller.remote_enroll.targets[].package", Scope: ScopeFile, Type: "string", Summary: "Plain file name of a signed package in package_dir.",
			Values: "ssh: .deb or .rpm; winrm: .msi; agent targets: none", Required: "for ssh and winrm targets",
			Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].roles", Scope: ScopeFile, Type: "list", Summary: "Roles installed on the host.",
			Enum: []string{"agent", "lookup", "edge"}, Default: `["agent"]`, Values: "ssh and winrm targets only",
			Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},
		{Key: "controller.remote_enroll.targets[].become", Scope: ScopeFile, Type: "enum", Summary: "Run the installer through non-interactive sudo when the SSH user is not root.",
			Enum: []string{"sudo"}, Values: "ssh targets only", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcRemote}},

		// proxy origins on the controller
		{Key: "controller.allow_origin_networks", Scope: ScopeFile, Type: "list", Summary: "Non-public networks proxy service endpoints may name by IP literal.",
			Values: "CIDR prefixes", DefaultNote: "None: only public addresses.", Roles: roleController, Apply: ApplyRestart,
			Interactions: "Edges enforce their own edge.allow_origin_networks when they connect; both must allow a private origin.",
			Example:      `["10.20.0.0/16"]`, Related: []string{"edge.allow_origin_networks", "proxy-origins", "settings.origins.allow_networks"}, Sources: []string{srcConfig}},
		{Key: "controller.origin_credentials", Scope: ScopeFile, Type: "list", Summary: "Binds proxy object-storage credential_ref names to the customers whose services may use them. Names only, never keys.",
			DefaultNote: "Unlisted names, or names with no customers, are operator credentials usable only by unowned services.",
			Roles:       roleController, Apply: ApplyRestart, Related: []string{"edge.origin_credentials", "proxy-origins"}, Sources: []string{srcConfig}},
		{Key: "controller.origin_credentials[].name", Scope: ScopeFile, Type: "string", Summary: "credential_ref name.",
			Values: "1-64 lowercase letters, digits, '.', '_' or '-'; unique", Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcConfig}},
		{Key: "controller.origin_credentials[].customers", Scope: ScopeFile, Type: "list", Summary: "Customer IDs allowed to use the credential.",
			Values: "customer IDs (cust_...)", Roles: roleController, Apply: ApplyRestart, Related: []string{"accounts-access"}, Sources: []string{srcConfig}},

		// cloud
		{Key: "controller.cloud", Scope: ScopeFile, Type: "object", Summary: "Cloud accounts and provisioning (AWS, Azure, GCP). Provisioning creates real, billed servers.",
			Roles: roleController, Apply: ApplyRestart, Related: []string{"cloud-provisioning"}, Sources: []string{srcCloud, srcGuide}},
		{Key: "controller.cloud.callback_url", Scope: ScopeFile, Type: "url", Summary: "Retired (card PD2): accepted in old files and ignored. New cloud servers never connect to the controller: it dials them over SSH/WinRM from its egress address (setting cloud.egress_addresses or the egress probe), installs Eridian and enrolls them over their control listener.",
			Roles: roleController, Apply: ApplyRestart, Related: []string{"cloud-provisioning", "control_listener"}, Sources: []string{srcCloud}},
		{Key: "controller.cloud.concurrency", Scope: ScopeFile, Type: "integer", Summary: "Provisions worked on at once.",
			Values: "1-64 (0 = default)", Default: "4", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcCloud}},
		{Key: "controller.cloud.enroll_timeout", Scope: ScopeFile, Type: "duration", Summary: "How long a new server may take to boot, install and enroll before it counts as failed and is cleaned up.",
			Values: "Go duration string, 5m-24h (unset = default)", Default: "30m", Unit: "duration", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcCloud, srcGuide}},
		{Key: "controller.cloud.credentials", Scope: ScopeFile, Type: "list", Summary: "Named provider credential files (format per provider adapter), readable only by the controller's user; never stored in the database, API or events.",
			Roles: roleController, Apply: ApplyPerUse, ApplyNote: "The file is read when the provider is called.", Sources: []string{srcCloud, srcGuide}},
		{Key: "controller.cloud.credentials[].name", Scope: ScopeFile, Type: "string", Summary: "Name a cloud account refers to (credential_ref).",
			Values: credNameRule, Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcCloud}},
		{Key: "controller.cloud.credentials[].provider", Scope: ScopeFile, Type: "string", Summary: "Provider adapter.",
			Values: "provider name such as aws, azure or gcp", Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcCloud}},
		{Key: "controller.cloud.credentials[].file", Scope: ScopeFile, Type: "path", Summary: "Provider credential file.",
			Values: absPath + " (at most 64 KiB)", Required: "always", Roles: roleController, Apply: ApplyPerUse, ApplyNote: "Read when the provider is called.",
			SecretRef: true, Sources: []string{srcCloud, srcGuide}},
		{Key: "controller.cloud.packages", Scope: ScopeFile, Type: "list", Summary: "Eridian packages for new servers whose image does not include Eridian. The controller downloads each over https, verifies its sha256 and copies it to the server over SSH/WinRM; servers download nothing.",
			Values: "at most one per os/arch/format", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcCloud}},
		{Key: "controller.cloud.packages[].os", Scope: ScopeFile, Type: "enum", Summary: "Package OS.", Enum: []string{"linux", "windows"},
			Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcCloud}},
		{Key: "controller.cloud.packages[].arch", Scope: ScopeFile, Type: "enum", Summary: "Package architecture.", Enum: []string{"amd64", "arm64"},
			Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcCloud}},
		{Key: "controller.cloud.packages[].url", Scope: ScopeFile, Type: "url", Summary: "Package download URL.",
			Values: "https URL naming a .deb or .rpm (linux) or .msi (windows) file", Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcCloud}},
		{Key: "controller.cloud.packages[].sha256", Scope: ScopeFile, Type: "string", Summary: "Expected package digest.",
			Values: "64 lowercase hex characters", Required: "always", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcCloud}},

		// ACME
		{Key: "controller.acme", Scope: ScopeFile, Type: "object", Summary: "Managed certificates: the controller orders them from an ACME CA. HTTP-01 is answered by the edges on their HTTP listeners, DNS-01 through a DNS provider.",
			Roles: roleController, Apply: ApplyRestart, Related: []string{"certificates"}, Sources: []string{srcTLS, srcGuide}},
		{Key: "controller.acme.directory_url", Scope: ScopeFile, Type: "url", Summary: "The CA's ACME directory.",
			Values: "https URL without query or fragment (http only on loopback for local test CAs)", Required: "when controller.acme is set",
			Roles: roleController, Apply: ApplyRestart,
			Example: `"https://acme-staging-v02.api.letsencrypt.org/directory"`, Related: []string{"certificates"}, Sources: []string{srcTLS, srcGuide}},
		{Key: "controller.acme.email", Scope: ScopeFile, Type: "string", Summary: "ACME account contact (optional, recommended).",
			Values: "an address such as ops@example.com", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcTLS}},
		{Key: "controller.acme.accept_terms", Scope: ScopeFile, Type: "boolean", Summary: "Confirms the operator accepts the CA's terms of service.",
			Values: "must be true", Required: "when controller.acme is set", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcTLS}},
		{Key: "controller.acme.ca_file", Scope: ScopeFile, Type: "path", Summary: "PEM file of extra roots to trust for the directory (private ACME CAs).",
			Values: absPath, Roles: roleController, Apply: ApplyRestart, Sources: []string{srcTLS}},

		// SMTP
		{Key: "controller.smtp", Scope: ScopeFile, Type: "object", Summary: "Email notifications for alerts.",
			Roles: roleController, Apply: ApplyRestart, Related: []string{"alerts-email"}, Sources: []string{srcSMTP}},
		{Key: "controller.smtp.host", Scope: ScopeFile, Type: "string", Summary: "SMTP server.", Values: "host name or IP address",
			Required: "when controller.smtp is set", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcSMTP}},
		{Key: "controller.smtp.port", Scope: ScopeFile, Type: "integer", Summary: "SMTP port.", Values: "1-65535 (0 = default for security)",
			DefaultNote: "Derived from security: 587 for starttls, 465 for tls, 25 for none.", Roles: roleController, Apply: ApplyRestart,
			Related: []string{"controller.smtp.security"}, Sources: []string{srcSMTP}},
		{Key: "controller.smtp.security", Scope: ScopeFile, Type: "enum", Summary: "Transport security: starttls (upgrade or fail), tls (implicit TLS) or none (plain).",
			Enum: []string{"starttls", "tls", "none"}, Default: "starttls", Roles: roleController, Apply: ApplyRestart,
			Interactions: "none with a username is refused unless host is a loopback relay (the password would travel in clear text). Changes the default port.",
			Sources:      []string{srcSMTP}},
		{Key: "controller.smtp.from", Scope: ScopeFile, Type: "string", Summary: "Sender address.", Values: `RFC 5322 address, e.g. "Eridian <alerts@example.com>"`,
			Required: "when controller.smtp is set", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcSMTP}},
		{Key: "controller.smtp.username", Scope: ScopeFile, Type: "string", Summary: "SMTP login user.", Values: "set together with password_file",
			Roles: roleController, Apply: ApplyRestart, Sources: []string{srcSMTP}},
		{Key: "controller.smtp.password_file", Scope: ScopeFile, Type: "path", Summary: "File holding the SMTP password (trailing newline ignored), readable only by the controller's user; never stored or returned.",
			Values: absPath + "; set together with username", Roles: roleController, Apply: ApplyPerUse, ApplyNote: "Read when a message is sent.",
			SecretRef: true, Sources: []string{srcSMTP}},
		{Key: "controller.smtp.hello_name", Scope: ScopeFile, Type: "string", Summary: "EHLO name.", Values: "host name", Default: "localhost",
			Roles: roleController, Apply: ApplyRestart, Sources: []string{srcSMTP}},
		{Key: "controller.smtp.ca_file", Scope: ScopeFile, Type: "path", Summary: "PEM file of extra roots to trust for the server's certificate.",
			Values: absPath, Roles: roleController, Apply: ApplyRestart, Sources: []string{srcSMTP}},
		{Key: "controller.smtp.timeout", Scope: ScopeFile, Type: "duration", Summary: "Bound on one delivery.",
			Values: "Go duration string, 1s-5m (unset = default)", Default: "30s", Unit: "duration", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcSMTP}},

		// Remote MCP (card MCP5)
		{Key: "controller.mcp", Scope: ScopeFile, Type: "object", Summary: "Remote MCP endpoint (Streamable HTTP at <public_url>/mcp) with the controller as its OAuth 2.1 authorization server.",
			Roles: roleController, Apply: ApplyRestart, Availability: "off unless controller.mcp.enabled is true",
			Related: []string{"controller.public_url"}, Sources: []string{srcMCP, srcMCPDoc}},
		{Key: "controller.mcp.enabled", Scope: ScopeFile, Type: "boolean", Summary: "Turns the remote MCP endpoint, its OAuth endpoints and the consent page on.",
			Default: "false", Roles: roleController, Apply: ApplyRestart,
			Interactions: "Requires controller.public_url: https (http only to a loopback host), without a path. It is the OAuth issuer; the MCP resource is <public_url>/mcp.",
			Related:      []string{"controller.public_url"}, Sources: []string{srcMCP, srcMCPDoc}},
		{Key: "controller.mcp.allowed_origins", Scope: ScopeFile, Type: "list", Summary: "Extra browser origins allowed to call /mcp and the OAuth token endpoints; any other Origin header is refused with 403.",
			Values: "origins such as https://app.example.com (https, or http to a loopback host)", DefaultNote: "Only public_url's origin; requests without an Origin header (non-browser clients) pass.",
			Roles: roleController, Apply: ApplyRestart, Sources: []string{srcMCP}},
		{Key: "controller.mcp.access_token_ttl", Scope: ScopeFile, Type: "duration", Summary: "Lifetime of MCP access tokens.",
			Values: "Go duration string, 5m-24h (unset = default)", Default: "1h", Unit: "duration", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcMCP}},
		{Key: "controller.mcp.refresh_token_ttl", Scope: ScopeFile, Type: "duration", Summary: "How long an unused MCP authorization stays valid; each refresh extends it.",
			Values: "Go duration string, 1h-2160h, not shorter than access_token_ttl", Default: "720h", Unit: "duration", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcMCP}},
		{Key: "controller.mcp.dynamic_registration", Scope: ScopeFile, Type: "boolean", Summary: "Allows OAuth dynamic client registration (RFC 7591) at /oauth/register.",
			Default: "true", Roles: roleController, Apply: ApplyRestart, Interactions: "With false only controller.mcp.clients can connect.", Sources: []string{srcMCP}},
		{Key: "controller.mcp.clients", Scope: ScopeFile, Type: "list", Summary: "Pre-registered public OAuth clients (no secret; PKCE).",
			Roles: roleController, Apply: ApplyRestart, Sources: []string{srcMCP}},
		{Key: "controller.mcp.clients[].id", Scope: ScopeFile, Type: "string", Summary: "client_id the MCP client sends.",
			Values: "3-64 of a-z 0-9 . _ - starting with a letter or digit; unique; not mcpc_...", Required: "for each client", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcMCP}},
		{Key: "controller.mcp.clients[].name", Scope: ScopeFile, Type: "string", Summary: "Name shown on the consent page.",
			Values: "1-100 characters", Required: "for each client", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcMCP}},
		{Key: "controller.mcp.clients[].redirect_uris", Scope: ScopeFile, Type: "list", Summary: "Exact redirect URIs the client may use.",
			Values: "1-10 URLs: https, or http to a loopback host; no fragment", Required: "for each client", Roles: roleController, Apply: ApplyRestart, Sources: []string{srcMCP}},

		// --- agent ---
		{Key: "agent", Scope: ScopeFile, Type: "object", Summary: "Agent role: share folders, inventory and node-to-node replication.",
			Required: "when the agent role is enabled", Roles: roleAgent, Apply: ApplyRestart, Availability: nodeOS,
			Related: []string{"shares-replication"}, Sources: []string{srcConfig}},
		{Key: "agent.listen", Scope: ScopeFile, Type: "host:port", Summary: "Peer listener (mutual TLS): share peers download content from it and lookups read edge status and indexes through it.",
			Values: listenValues, Roles: roleAgent, Apply: ApplyRestart,
			DefaultNote:  "No built-in value (no peer listener). config example writes :7401.",
			Interactions: "Needed for this node to send content to peers and for lookups to route to its edge role. A lookup-only node (no agent role) may set it too: edges on private networks it cannot dial then open reversed connections to it (only agent.listen and agent.advertise apply there).",
			Example:      `"0.0.0.0:7401"`, Related: []string{"agent.advertise", "ports", "shares-replication"}, Sources: []string{srcConfig, srcExample, srcArch}},
		{Key: "agent.roots", Scope: ScopeFile, Type: "list", Summary: "Static share roots indexed on this node. Most shares are placed from the console instead; console memberships may not reuse these share IDs or overlap these paths.",
			Values: "paths absolute, clean, non-overlapping and outside data_dir", Roles: roleAgent, Apply: ApplyRestart,
			Related: []string{"shares-replication", "data_dir"}, Sources: []string{srcConfig, srcArch}},
		{Key: "agent.roots[].share_id", Scope: ScopeFile, Type: "string", Summary: "Share ID.", Values: "share ID (share_...), unique",
			Required: "always", Roles: roleAgent, Apply: ApplyRestart, Sources: []string{srcConfig}},
		{Key: "agent.roots[].path", Scope: ScopeFile, Type: "path", Summary: "Local folder for the share.",
			Values:   "absolute, clean (no trailing separator, '.' or '..'), not overlapping data_dir or another root",
			Required: "always", Roles: roleAgent, Apply: ApplyRestart,
			Interactions: "Under systemd only /var/lib/eridian and /srv/eridian are writable; add ReadWritePaths= for other folders.",
			Sources:      []string{srcConfig, srcGuide}},
		{Key: "agent.scan_interval", Scope: ScopeFile, Type: "duration", Summary: "Period of the full inventory reconcile; change notifications still apply at once.",
			Values: "Go duration string, 10s-24h", Default: "10m", Unit: "duration", Roles: roleAgent,
			Precedence:   "agent_settings.scan_interval_minutes (server override, then its defaults group) replaces it while set; clearing it restores this value.",
			OverriddenBy: []string{"agent_settings.scan_interval_minutes"}, Apply: ApplyRestart,
			Related: []string{"agent-settings"}, Sources: []string{srcConfig, srcArch}},
		{Key: "agent.advertise", Scope: ScopeFile, Type: "host:port", Summary: "Address share peers reach the peer listener at.",
			Values: "host:port", Required: "", Roles: roleAgent, Apply: ApplyRestart,
			DefaultNote:  "Derived: agent.listen when its host is specific, otherwise the listen port on the address this node connects to the controller from.",
			Interactions: "Requires agent.listen. Set it behind NAT or port forwarding.",
			Example:      `"sfo1.cdn.example.net:7401"`, Related: []string{"agent.listen"}, Sources: []string{srcConfig, srcArch}},
		{Key: "agent.transfer", Scope: ScopeFile, Type: "object", Summary: "Local tuning of replication downloads.", Roles: roleAgent, Apply: ApplyRestart,
			Sources: []string{srcConfig}},
		{Key: "agent.transfer.concurrency", Scope: ScopeFile, Type: "integer", Summary: "Files downloaded at once.",
			Values: "1-64 (0 = default)", Default: "4", Roles: roleAgent,
			Precedence:   "The server setting also wins over transport.concurrency. While no record sets it, a saved transport.concurrency replaces this value on every approved node.",
			OverriddenBy: []string{"transport.concurrency"}, Apply: ApplyRestart,
			Related: []string{"transport-settings"}, Sources: []string{srcConfig, srcReplicator}},
		{Key: "agent.transfer.min_free_bytes", Scope: ScopeFile, Type: "integer", Summary: "Disk space a download must leave free on the share's volume.",
			Default: "268435456", DefaultNote: "256 MiB.", Unit: "bytes", Roles: roleAgent, Apply: ApplyRestart,
			Related: []string{"troubleshoot-replication"}, Sources: []string{srcConfig, srcReplicator}},

		// --- lookup ---
		{Key: "lookup", Scope: ScopeFile, Type: "object", Summary: "Lookup role: answers zone requests with a redirect to a healthy edge.",
			Required: "when the lookup role is enabled", Roles: roleLookup, Apply: ApplyRestart, Availability: nodeOS,
			Related: []string{"zones-routing"}, Sources: []string{srcConfig}},
		{Key: "lookup.listen", Scope: ScopeFile, Type: "host:port", Summary: "Plain HTTP zone request listener.",
			Values: listenValues, Required: "unless lookup.tls_listen is set", Roles: roleLookup, Apply: ApplyRestart,
			DefaultNote: "No built-in value. config example writes :7402.",
			Example:     `"0.0.0.0:7402"`, Related: []string{"ports", "zones-routing"}, Sources: []string{srcConfig, srcExample}},
		{Key: "lookup.tls_listen", Scope: ScopeFile, Type: "host:port", Summary: "HTTPS zone request listener; SNI must be a zone hostname routed by this lookup whose service binds https.",
			Values: listenValues, Roles: roleLookup, Apply: ApplyRestart,
			Interactions: "The route service's certificate must cover the zone hostname, or use lookup.certificates.",
			Related:      []string{"lookup.certificates", "certificates"}, Sources: []string{srcConfig, srcArch}},
		{Key: "lookup.certificates", Scope: ScopeFile, Type: "list", Summary: "Local PEM certificate files for lookup.tls_listen.",
			Values: "requires lookup.tls_listen", Roles: roleLookup, Apply: ApplyReload, ApplyNote: certReload, Sources: []string{srcConfig, srcArch}},
		{Key: "lookup.certificates[].cert_file", Scope: ScopeFile, Type: "path", Summary: "PEM certificate chain, leaf first.", Values: absPath,
			Required: "always", Roles: roleLookup, Apply: ApplyReload, ApplyNote: certReload, Sources: []string{srcConfig}},
		{Key: "lookup.certificates[].key_file", Scope: ScopeFile, Type: "path", Summary: "PEM private key.", Values: absPath,
			Required: "always", Roles: roleLookup, Apply: ApplyReload, ApplyNote: certReload, SecretRef: true, Sources: []string{srcConfig}},

		// --- edge ---
		{Key: "edge", Scope: ScopeFile, Type: "object", Summary: "Edge role: serves published services to clients.",
			Required: "when the edge role is enabled", Roles: roleEdge, Apply: ApplyRestart, Availability: nodeOS + " Serves share content only with the agent role in the same process; otherwise only proxy services.",
			Related: []string{"publishing"}, Sources: []string{srcConfig, srcEdgeRole}},
		{Key: "edge.listen", Scope: ScopeFile, Type: "host:port", Summary: "Plain HTTP content listener (services bound to the http listener; ACME HTTP-01 answers).",
			Values: listenValues, Required: "unless edge.tls_listen is set", Roles: roleEdge, Apply: ApplyRestart,
			DefaultNote:  "No built-in value. config example writes :7403.",
			Interactions: "HTTP-01 certificates need public port 80 forwarded here (DNS-01 needs no port). On a server that also has the lookup role, this listener answers the lookup's zone hostnames too.",
			Example:      `"0.0.0.0:7403"`, Related: []string{"ports", "certificates"}, Sources: []string{srcConfig, srcExample, srcGuide}},
		{Key: "edge.tls_listen", Scope: ScopeFile, Type: "host:port", Summary: "HTTPS content listener; the certificate whose DNS names cover the SNI name is used (local files or controller-delivered).",
			Values: listenValues, Required: "when edge.certificates or edge.quic_listen is set", Roles: roleEdge, Apply: ApplyRestart,
			Interactions: "Without a file value the edge's HTTPS listener starts once the per-server node setting listen.edge_tls (console: Edge HTTPS listener) gives it an address (card PD6), e.g. on servers the controller installed.",
			Example:      `"0.0.0.0:7443"`, Related: []string{"edge.public_https_port", "certificates"}, Sources: []string{srcConfig, srcGuide}},
		{Key: "edge.certificates", Scope: ScopeFile, Type: "list", Summary: "Local PEM certificate files for edge.tls_listen (optional; managed and imported certificates come from the controller).",
			Values: "requires edge.tls_listen", Roles: roleEdge, Apply: ApplyReload, ApplyNote: certReload, Related: []string{"certificates"}, Sources: []string{srcConfig, srcGuide}},
		{Key: "edge.certificates[].cert_file", Scope: ScopeFile, Type: "path", Summary: "PEM certificate chain, leaf first.", Values: absPath,
			Required: "always", Roles: roleEdge, Apply: ApplyReload, ApplyNote: certReload, Sources: []string{srcConfig}},
		{Key: "edge.certificates[].key_file", Scope: ScopeFile, Type: "path", Summary: "PEM private key.", Values: absPath,
			Required: "always", Roles: roleEdge, Apply: ApplyReload, ApplyNote: certReload, SecretRef: true, Sources: []string{srcConfig}},
		{Key: "edge.quic_listen", Scope: ScopeFile, Type: "host:port", Summary: "UDP listener for HTTP/3 (services with tls.http3).",
			Values: listenValues + " (UDP; may share tls_listen's port)", Roles: roleEdge, Apply: ApplyRestart,
			Interactions: "Requires edge.tls_listen; HTTP/3 is advertised with Alt-Svc from HTTPS responses.",
			Related:      []string{"edge.tls_listen", "edge.public_https_port"}, Sources: []string{srcConfig, srcTLS}},
		{Key: "edge.public_https_port", Scope: ScopeFile, Type: "integer", Summary: "Port clients reach tls_listen (and quic_listen) on, used in redirects and Alt-Svc.",
			Values: "1-65535 (0 = default)", DefaultNote: "0: the listeners' own ports. Set 443 when the firewall forwards 443 to tls_listen.",
			Roles: roleEdge, Apply: ApplyRestart, Example: "443", Related: []string{"ports"}, Sources: []string{srcConfig, srcTLS, srcGuide}},
		{Key: "edge.capacity_bytes_per_second", Scope: ScopeFile, Type: "integer", Summary: "Outbound capacity reported to lookups: utilization and round-robin weights follow it.",
			Values: ">= 0 (0 = default)", Default: "125000000", DefaultNote: "1 Gbit/s.", Unit: "bytes per second", Roles: roleEdge, Apply: ApplyRestart,
			Example: "125000000", Related: []string{"zones-routing"}, Sources: []string{srcConfig, srcRoutingEdg}},
		{Key: "edge.allow_origin_networks", Scope: ScopeFile, Type: "list", Summary: "Non-public networks this edge may connect to for proxy origins; public addresses are always allowed, loopback/private/link-local only when listed.",
			Values: "CIDR prefixes", DefaultNote: "None.", Roles: roleEdge, Apply: ApplyRestart,
			Related: []string{"controller.allow_origin_networks", "proxy-origins"}, Sources: []string{srcConfig}},
		{Key: "edge.origin_credentials", Scope: ScopeFile, Type: "list", Summary: "Legacy: object-storage credential_ref names resolved to local key files. Prefer stored origin credentials (kind origin.s3, Delivery > Origins; card ST3), pushed to serving edges only; import file credentials from the edge.",
			Roles: roleEdge, Apply: ApplyPerUse, ApplyNote: "Key files are re-read when they change (rotation needs no restart).",
			Related: []string{"controller.origin_credentials", "proxy-origins"}, Sources: []string{srcConfig, srcOriginNet}},
		{Key: "edge.origin_credentials[].name", Scope: ScopeFile, Type: "string", Summary: "credential_ref name.",
			Values: "1-64 lowercase letters, digits, '.', '_' or '-'; unique", Required: "always", Roles: roleEdge, Apply: ApplyRestart, Sources: []string{srcConfig}},
		{Key: "edge.origin_credentials[].file", Scope: ScopeFile, Type: "path", Summary: "JSON key file with access_key_id, secret_access_key and optional session_token.",
			Values: absPath, Required: "always", Roles: roleEdge, Apply: ApplyPerUse, ApplyNote: "Re-read when it changes.",
			SecretRef: true, Sources: []string{srcConfig, srcOriginNet}},
		{Key: "edge.cache_max_bytes", Scope: ScopeFile, Type: "integer", Summary: "Bound on the proxy cache under <data_dir>/edge/cache.",
			Values: "0 (default) or at least 16777216 (16 MiB)", Default: "10737418240", DefaultNote: "10 GiB.", Unit: "bytes",
			Roles: roleEdge, Apply: ApplyRestart, Related: []string{"proxy-origins", "storage-layout"}, Sources: []string{srcConfig, srcGuide}},

		// --- accept_enrollment ---
		{Key: "accept_enrollment", Scope: ScopeFile, Type: "object", Summary: "Lets a preinstalled, not yet enrolled node accept an enrollment pushed by the controller (remote_enroll target transport agent).",
			Roles: roleNodes, Required: "", Apply: ApplyRestart, Availability: "Needs a node role (agent, lookup or edge).",
			Related: []string{"remote-enrollment"}, Sources: []string{srcRemote}},
		{Key: "accept_enrollment.listen", Scope: ScopeFile, Type: "host:port", Summary: "Mutual-TLS listener the controller pushes the invitation to.",
			Values: listenValues, Required: "when accept_enrollment is set", Roles: roleNodes, Apply: ApplyRestart,
			Example: `"0.0.0.0:7405"`, Related: []string{"ports"}, Sources: []string{srcRemote, srcGuide}},
		{Key: "accept_enrollment.controller_ca", Scope: ScopeFile, Type: "string", Summary: "Pins the cluster CA; only that controller can push an invitation.",
			Values: `"sha256:<hex>" (the last part of an invitation token)`, Required: "when accept_enrollment is set", Roles: roleNodes, Apply: ApplyRestart,
			Sources: []string{srcRemote}},
		// --- control_listener (card PD1) ---
		{Key: "control_listener", Scope: ScopeFile, Type: "object", Summary: "Node control listener the controller dials when nothing can dial the controller (reach mode controller_dials). Bootstrap only: the mode, addresses and controller URLs are set in the console (server Reachability) or with eridian_reach_change.",
			Roles: roleNodes, Required: "", Apply: ApplyRestart, Availability: "Needs a node role (agent, lookup or edge). With it controller_url is optional.",
			Related: []string{"ports"}, Sources: []string{srcConfig, srcGuide}},
		{Key: "control_listener.listen", Scope: ScopeFile, Type: "host:port", Summary: "Mutual-TLS listener (protocol eridian-reach/1) the controller connects to; it accepts only the cluster controller's certificate.",
			Values: listenValues, Required: "when control_listener is set", Roles: roleNodes, Apply: ApplyRestart,
			Example: `":7405"`, Related: []string{"ports"}, Sources: []string{srcConfig, srcGuide}},
		{Key: "control_listener.controller_ca", Scope: ScopeFile, Type: "string", Summary: "Pins the cluster CA until the node is enrolled: only that controller can connect and enroll it over the connection it opened.",
			Values: `"sha256:<hex>" (the last part of an invitation token)`, Required: "to be enrolled by a controller-dialed enrollment", Roles: roleNodes, Apply: ApplyRestart,
			Sources: []string{srcConfig}},

		// --- cluster transport settings ---
		transportKey("concurrency", "File transfers one node runs at once.", "1-64", "4", "",
			"Applies to every approved node whose server setting agent.transfer.concurrency is unset; that setting wins. Warning above 16 (can saturate small links and disks).",
			"Takes effect at once."),
		transportKey("poll_interval_seconds", "How often a receiver checks each sending peer's inventory (jittered).", "2-3600", "10", "seconds",
			"Warning above 300 (receivers learn of changes late) and when idle_timeout_seconds is below it.",
			"Takes effect at once."),
		transportKey("handshake_timeout_seconds", "Bound on the mutual-TLS handshake with a peer.", "1-120", "15", "seconds",
			"Warning when response_timeout_seconds is not above it.", "Applies to new peer connections."),
		transportKey("response_timeout_seconds", "Bound on the wait for a peer's response headers.", "5-600", "60", "seconds",
			"Warning when not above handshake_timeout_seconds.", "Applies to new peer connections."),
		transportKey("idle_timeout_seconds", "Closes pooled peer connections unused this long.", "5-3600", "90", "seconds",
			"Warning when below poll_interval_seconds (every poll repeats the TLS handshake).", "Applies to new peer connections; idle ones are closed."),
		transportKey("max_idle_per_peer", "Pooled idle connections per peer.", "1-64", "4", "connections",
			"Warning above concurrency + 1 (the extra idle connections are never reused).", "Applies to new peer connections."),
		{Key: "transport.note", Scope: ScopeCluster, Type: "string", Summary: "Why a transport change was made; recorded in the history (up to 20 earlier versions kept for rollback).",
			Values: "at most 256 printable characters", Apply: ApplyLive, Related: []string{"transport-settings"}, Sources: []string{srcTransport}},

		// --- runtime settings (card ST1) ---
		{Key: "settings.origins.allow_networks", Scope: ScopeCluster, Type: "list", Summary: "Non-public networks (CIDR) proxy service endpoints may name by IP literal.",
			Values: "up to 64 CIDR prefixes (masked, deduplicated)", Default: "[]", Roles: roleController,
			DefaultNote: "None: only public addresses. Seeded once from controller.allow_origin_networks on the first start after upgrade.",
			Precedence:  "The cluster settings document wins; the file key is imported once (system:import) and is a seed only afterwards.",
			Apply:       ApplyLive, ApplyNote: "Checked on the next service write; no restart.",
			Availability: "Console Settings → Origins; API GET/PUT /api/v1/settings/cluster (cluster.read / cluster.edit, If-Match); " +
				"MCP eridian_settings_get / eridian_settings_validate / eridian_settings_set.",
			Related: []string{"runtime-settings", "controller.allow_origin_networks", "proxy-origins"}, Sources: []string{srcSettings}},

		// --- cloud settings (card CS6) ---
		cloudKey("high_cost_threshold_usd_micros", "A provision whose monthly estimate is above it needs an extra explicit confirmation (confirm_high_cost=true; console checkbox, MCP confirm_high_cost).",
			"0-1000000000000000 (0 = every provision)", "1000000000", "micro-USD per month (1000000000 = $1,000)"),
		cloudKey("catalog_ttl_seconds", "How long the controller caches each account's region list and each region's sizes, images and networks.",
			"60-86400", "600", "seconds"),
		cloudKey("price_ttl_seconds", "How long the controller caches each region's list prices; stale prices stay shown while they reload in the background.",
			"600-604800", "86400", "seconds"),
		cloudKey("currency_rates", "USD value of one unit of each currency a provider bills in other than USD (v49; Hetzner Cloud and OVHcloud bill in EUR). Estimates, the high-cost threshold and the cost confirmation use USD at these rates; without a rate such a provider shows its own prices and cannot provision (currency_rate_missing). A changed rate invalidates reviewed estimates (currency_rate_changed). No outside rate service is used. A PUT without currency_rates keeps the stored rates; {} clears them; MCP merges and \"\" removes one currency.",
			"up to 32 entries: three-letter currency code (not USD) -> decimal rate above 0 and at most 1000000, up to 6 digits after the point; none by default", "", "USD per unit of the currency"),
		{Key: "cloud_account.allowed_regions", Scope: ScopeCluster, Type: "list", Summary: "Per cloud account: regions it may use (names or patterns with *); others are listed unavailable (not_allowed). The only region limit: by default an account offers every region (AWS), location (Azure) or zone (GCP) of its provider; region lists in credentials are no longer read.",
			Values: "up to 256 entries of letters, digits, '.', '_', ':', '-', '*'; empty = every region the provider offers", Roles: roleController, Apply: ApplyLive,
			Availability: "Console Cloud accounts → account → Settings; API PUT /api/v1/cloud-accounts/{id}/settings (cluster.edit, If-Match); MCP eridian_cloud_account_settings.",
			Related:      []string{"cloud-provisioning"}, Sources: []string{srcCloudSet}},
		{Key: "cloud_account.allowed_sizes", Scope: ScopeCluster, Type: "list", Summary: "Per cloud account: instance types it may use (names or patterns with *, matched against the provider type); others are not offered or provisioned. The only size allow-list: AWS instance_types, Azure vm_sizes and GCP machine_types in credentials were moved here once and are no longer read.",
			Values: "up to 256 entries of letters, digits, '.', '_', ':', '-', '*'; empty = every size", Roles: roleController, Apply: ApplyLive,
			Availability: "Console Cloud accounts → account → Settings; API PUT /api/v1/cloud-accounts/{id}/settings (cluster.edit, If-Match); MCP eridian_cloud_account_settings.",
			Related:      []string{"cloud-provisioning"}, Sources: []string{srcCloudSet}},
		// --- Azure credential server options (v32) ---
		{Key: "cloud_credential.azure.disk_sku", Scope: ScopeCluster, Type: "enum", Summary: "Per Azure stored credential: OS disk type of new servers (priced in estimates).",
			Enum: append([]string(nil), apiv1.AzureDiskSKUs...), Default: "Premium_LRS", Roles: roleController, Apply: ApplyLive,
			ApplyNote:    "Applies to servers provisioned afterwards; estimates use the new disk price at once.",
			Availability: azureOptionsAvail, Related: []string{"cloud-provisioning"}, Sources: []string{srcCloudCred}},
		{Key: "cloud_credential.azure.public_ip", Scope: ScopeCluster, Type: "bool", Summary: "Per Azure stored credential: give each new server a static public IPv4 (priced in estimates).",
			Default: "true", Roles: roleController, Apply: ApplyLive,
			ApplyNote:    "Applies to servers provisioned afterwards. Without it the controller must route to the subnet (VPN or peering) to dial the new servers.",
			Availability: azureOptionsAvail, Related: []string{"cloud-provisioning"}, Sources: []string{srcCloudCred}},
		// --- agent settings per group / server ---
		agentKey("transfer_cap_mib_per_second", "Caps each incoming file transfer on the server; the lower of it and the share's per-transfer bandwidth applies.",
			"1-10000 (empty = inherit)", "MiB per second (1 MiB = 1048576 bytes)",
			"Unset everywhere: no agent-level cap.", "Applies from each transfer's next chunk."),
		agentKey("report_interval_seconds", "How long the server waits between status reports (heartbeats) while nothing changes; the controller's own heartbeat bounds it.",
			"2-60 (empty = inherit)", "seconds",
			"Unset everywhere: the controller heartbeat. Warnings: above the controller heartbeat (no effect), below 5 s.", "Applies to the next heartbeat wait."),
		agentKey("scan_interval_minutes", "Period of the full inventory reconcile.",
			"1-1440 (empty = inherit)", "minutes",
			"Unset everywhere: agent.scan_interval from the server's configuration file. Warning below 5 min.", "Re-arms each running share from its last full scan (overdue: now)."),
		{Key: "agent_settings.defaults_group_id", Scope: ScopeGroupNode, Type: "string", Summary: "Server records only: which of the server's groups supplies its inherited values.",
			Values:      "group ID (grp_...) of a group the server belongs to",
			DefaultNote: "Empty: the first of the server's groups with settings, by name then ID. One group supplies every inherited value (no per-field mixing).",
			Precedence:  "server override → defaults group → cluster default (node_defaults) → server configuration file.",
			Apply:       ApplyLive, Roles: roleAgent, Related: []string{"agent-settings"}, Sources: []string{srcAgentSet, srcArch}},

		{Key: "agent_settings.values", Scope: ScopeGroupNode, Type: "object", Summary: "The other node settings keys (log.level, edge.cache_max_bytes, agent.advertise, ...) set by the cluster default record, a group or a server, by catalog key.",
			Values:      "catalog key → value within the key's bounds (GET /api/v1/settings/node lists the keys); absent keys inherit",
			DefaultNote: "Unset everywhere: the key's catalog default, or the server's configuration file value until it is imported.",
			Precedence:  "server record → defaults group → cluster default record (node_defaults) → catalog default.",
			Apply:       ApplyLive, Roles: roleNodes, Related: []string{"agent-settings", "runtime-settings"},
			Availability: "Console server detail and Sites and groups; API /api/v1/settings/node, /api/v1/{groups,nodes}/{id}/agent-settings; " +
				"MCP eridian_settings_set document node_defaults, group or server.",
			Sources: []string{srcAgentSet}},
		{Key: "agent_settings.imported", Scope: ScopeGroupNode, Type: "list", Summary: "Server records only, read-only: the keys imported once from the server's configuration file; the file is a seed only afterwards.",
			Values: "set by the controller (at most 64 keys); never sent in a change", Apply: ApplyLive, Roles: roleNodes,
			Related: []string{"agent-settings"}, Sources: []string{srcAgentSet}},
		{Key: "agent_settings.note", Scope: ScopeGroupNode, Type: "string", Summary: "Why a node settings record was changed; recorded with the version (up to 20 earlier versions kept for rollback).",
			Values: "at most 256 printable characters; never a setting", Apply: ApplyLive, Roles: roleNodes,
			Availability: "API PUT/rollback of /api/v1/settings/node and /api/v1/{groups,nodes}/{id}/agent-settings; MCP note of eridian_settings_set / eridian_settings_rollback.",
			Related:      []string{"agent-settings", "runtime-settings"}, Sources: []string{srcAgentSet}},
		// --- environment ---
		{Key: "env.ERIDIAN_CONFIG", Scope: ScopeEnv, Type: "path", Summary: "Configuration file path for every eridian command.",
			Precedence:   "--config flag, else $ERIDIAN_CONFIG, else /etc/eridian/eridian.json (Linux) or C:\\ProgramData\\Eridian\\eridian.json (Windows).",
			OverriddenBy: []string{"flag.--config"}, Apply: ApplyInvocation, Related: []string{"config-file"}, Sources: []string{srcCLI}},
		{Key: "env.ERIDIAN_ENROLL_TOKEN", Scope: ScopeEnv, Type: "string", Summary: "Invitation token for eridian enroll without putting it on the command line.",
			Precedence: "--token, else --token-file, else $ERIDIAN_ENROLL_TOKEN. Prefer the variable or --token-file: --token lands in shell history.",
			Apply:      ApplyInvocation, SecretRef: true, Roles: roleNodes, Related: []string{"workflow-enroll-node"}, Sources: []string{srcCLI, srcGuide}},
		{Key: "env.ERIDIAN_BACKUP_PASSPHRASE", Scope: ScopeEnv, Type: "string", Summary: "Passphrase protecting the CA key in backups (backup create, verify, restore).",
			Precedence: "--passphrase-file, else $ERIDIAN_BACKUP_PASSPHRASE.", Apply: ApplyInvocation, SecretRef: true, Roles: roleController,
			Related: []string{"workflow-backup-upgrade"}, Sources: []string{srcBackupKeys, "internal/cli/backup.go"}},
		{Key: "env.ERIDIAN_API_URL", Scope: ScopeEnv, Type: "url", Summary: "Controller console/API base URL for eridian mcp stdio.",
			Values:     "https://host[:port][/prefix], or http:// only to a loopback address (127.0.0.1, ::1, localhost); no user info, query or fragment",
			Required:   "for eridian mcp stdio unless --url is given",
			Precedence: "--url, else $ERIDIAN_API_URL.", Apply: ApplyInvocation, Example: `"https://eridian.example.net"`,
			Availability: "eridian mcp stdio on any platform the binary runs on.",
			Related:      []string{"mcp-stdio-setup"}, Sources: []string{srcMCPServer, srcMCPStdio}},
		{Key: "env.ERIDIAN_API_CREDENTIAL_FILE", Scope: ScopeEnv, Type: "path", Summary: "File holding the API credential (erdk1_...) eridian mcp stdio acts with.",
			Values:     "regular file; on Unix no group or other access (chmod 600)",
			Precedence: "--credential-file, else $ERIDIAN_API_CREDENTIAL_FILE, else $ERIDIAN_API_CREDENTIAL; setting the file and the variable together is refused.",
			Apply:      ApplyInvocation, ApplyNote: "Read when the server starts; restart the client's server after rotating the credential.",
			SecretRef: true, Related: []string{"mcp-stdio-setup", "env.ERIDIAN_API_CREDENTIAL"}, Sources: []string{srcMCPServer, srcMCPDocLocal}},
		{Key: "env.ERIDIAN_API_CREDENTIAL", Scope: ScopeEnv, Type: "string", Summary: "The API credential secret itself, for MCP clients that keep secrets in their own store.",
			Precedence: "Used only when no credential file is set; removed from the process environment after it is read.",
			Apply:      ApplyInvocation, SecretRef: true, Related: []string{"mcp-stdio-setup", "env.ERIDIAN_API_CREDENTIAL_FILE"},
			Sources: []string{srcMCPServer, srcMCPDocLocal}},
		{Key: "env.ERIDIAN_API_CA_FILE", Scope: ScopeEnv, Type: "path", Summary: "PEM bundle replacing the system roots when eridian mcp stdio verifies the controller's certificate (private CA).",
			Precedence: "--ca-file, else $ERIDIAN_API_CA_FILE, else the system roots. TLS is always verified.",
			Apply:      ApplyInvocation, Related: []string{"mcp-stdio-setup"}, Sources: []string{srcMCPServer, srcMCPStdio}},
		{Key: "env.ERIDIAN_ROLES", Scope: ScopeInstaller, Type: "list", Summary: "Roles for the configuration the Linux package writes on a fresh install.",
			Enum: []string{"controller", "agent", "lookup", "edge"}, Values: "comma-separated", Default: "controller",
			Precedence: "Read only when /etc/eridian/eridian.json does not exist; an existing file always wins.",
			Apply:      ApplyInstall, Availability: "Linux .deb/.rpm packages.", Related: []string{"roles", "workflow-first-install"}, Sources: []string{srcPostinst, srcPackaging}},
		{Key: "env.ERIDIAN_LISTEN", Scope: ScopeInstaller, Type: "host:port", Summary: "controller.listen for the configuration the Linux package writes.",
			Precedence: "Read only when the configuration file does not exist.", Apply: ApplyInstall, Availability: "Linux .deb/.rpm packages.",
			Related: []string{"controller.listen"}, Sources: []string{srcPostinst, srcPackaging}},
		{Key: "env.ERIDIAN_CONTROLLER_URL", Scope: ScopeInstaller, Type: "url", Summary: "controller_url for node-only roles on the controller's LAN in the configuration the Linux package writes.",
			Precedence: "Read only when the configuration file does not exist. A fresh node-only install without it (and without ERIDIAN_CONTROL_LISTEN) is enabled but not started.",
			Apply:      ApplyInstall, Availability: "Linux .deb/.rpm packages.", Related: []string{"controller_url"}, Sources: []string{srcPostinst, srcPackaging}},
		{Key: "env.ERIDIAN_CONTROL_LISTEN", Scope: ScopeInstaller, Type: "host:port", Summary: "control_listener.listen for a server off the controller's LAN: the controller dials it and the server never dials the controller (no controller_url is written). Windows MSI: CONTROL_LISTEN.",
			Precedence: "Read only when the configuration file does not exist. The service starts and waits for the controller.", Apply: ApplyInstall,
			Availability: "Linux .deb/.rpm packages; MSI property CONTROL_LISTEN.", Example: `":7405"`, Related: []string{"control_listener", "env.ERIDIAN_CONTROLLER_CA"}, Sources: []string{srcPostinst, srcPackaging}},
		{Key: "env.ERIDIAN_CONTROLLER_CA", Scope: ScopeInstaller, Type: "string", Summary: "control_listener.controller_ca: the cluster CA fingerprint (sha256:<hex>, shown in Add server) the control listener accepts. Windows MSI: CONTROLLER_CA.",
			Precedence: "Read only when the configuration file does not exist.", Apply: ApplyInstall,
			Availability: "Linux .deb/.rpm packages; MSI property CONTROLLER_CA.", Related: []string{"control_listener.controller_ca", "env.ERIDIAN_CONTROL_LISTEN"}, Sources: []string{srcPostinst, srcPackaging}},
		{Key: "env.ERIDIAN_NO_START", Scope: ScopeInstaller, Type: "string", Summary: "Set (for example to 1) to install and enable the service without starting it.",
			Apply: ApplyInstall, Availability: "Linux .deb/.rpm packages.", Related: []string{"workflow-first-install"}, Sources: []string{srcPostinst, srcPackaging}},

		// --- flags ---
		{Key: "flag.--config", Scope: ScopeFlag, Type: "path", Summary: "Configuration file for this command.",
			Precedence: "Wins over $ERIDIAN_CONFIG and the platform default.", Apply: ApplyInvocation,
			Related: []string{"env.ERIDIAN_CONFIG", "config-file"}, Sources: []string{srcCLI}},
		{Key: "flag.--role", Scope: ScopeFlag, Type: "list", Summary: "Replaces the file's roles for run, enroll and config validate (repeatable or comma-separated).",
			Enum: []string{"controller", "agent", "lookup", "edge"}, Precedence: "Wins over the file's roles list.", Apply: ApplyInvocation,
			Related: []string{"roles"}, Sources: []string{srcCLI}},
	}, append(controllerSettingKeys(), nameserverSettingKeys()...)...))
}

// nameserverSettingKeys documents the nameserver's node settings (contract
// v48 section 7.1) from the catalog itself. They have no configuration
// file key and are never delivered in node_settings (the controller sends
// them in the snapshot field nameserver), so they are listed here by name
// as node_settings.<key>.
func nameserverSettingKeys() []ConfigKey {
	extra := map[string]ConfigKey{
		apiv1.NodeKeyNameserverEnabled: {Precedence: "server record → defaults group → cluster default (node_defaults) → built-in false. " +
			"A server assigned to a hosted domain cannot be switched off without confirming (console dialog; MCP eridian_dns_nameserver_change confirm).",
			Interactions: "Takes effect only on servers whose build has the nameserver (1.3.0 or later, eridian_dns_nameservers supported); " +
				"older servers ignore it. Needs UDP and TCP 53 open (troubleshoot-dns)."},
		apiv1.NodeKeyNameserverPublicName: {Precedence: "Server records only: a group or cluster default value is refused (failed_precondition).",
			Interactions: "Overrides the automatic name of the cluster setting dns.nameserver_domain; without that setting it is required before the " +
				"server can be assigned to a domain. Names inside a hosted domain get their address records (glue) " +
				"from the server's reach role dns, else its public address; the registrar needs the same addresses.", Example: `"ns1.example.com"`},
		apiv1.NodeKeyNameserverListen: {Precedence: "server record → defaults group → cluster default → built-in :53.",
			Interactions: "Resolvers only use port 53. From 1.5.0 :53 works beside systemd-resolved (127.0.0.53:53); on older servers set " +
				"the server's own address (such as 203.0.113.5:53) instead.", Example: `"203.0.113.5:53"`},
	}
	var out []ConfigKey
	for _, k := range apiv1.NameserverSettingKeys() {
		ck := extra[k.Key]
		ck.Key, ck.Scope, ck.Type, ck.Summary = "node_settings."+k.Key, ScopeGroupNode, string(k.Type), k.Title+": "+k.Help
		ck.Default, ck.Roles, ck.Apply = string(k.Default), roleNodes, ApplyLive
		ck.ApplyNote = "Delivered in the server's next cluster snapshot (field nameserver); the nameserver binds, rebinds or stops at once, no restart."
		ck.Availability = "Console DNS › Nameservers and server settings (section Nameserver); API /api/v1/{nodes,groups}/{id}/agent-settings and " +
			"/api/v1/settings/node (cluster.edit); MCP eridian_dns_nameserver_change (one server) or eridian_settings_set document server, group or node_defaults."
		ck.Related = []string{"dns-hosting", "troubleshoot-dns", "agent_settings.values"}
		ck.Sources = []string{"api/v1/dns.go", "docs/dns-contract.md"}
		out = append(out, ck)
	}
	return out
}

// listenSeeds are the file keys that only seed the stored listen
// addresses (internal/listenctl).
var listenSeeds = []string{"controller.listen", "controller.node_listen", "controller.public_url"}

// fileCredentials are the file keys that name secret files, and the
// eridian_credential_change action that moves them to stored credentials.
var fileCredentials = map[string]string{
	"controller.smtp.password_file":        "import_file",
	"controller.remote_enroll.credentials": "import_file",
	"controller.cloud.credentials":         "import_file",
	"edge.origin_credentials":              "import_origin",
}

// withLiveSettings says, on every file key the settings catalog imports
// (SettingKey.FileKey), which live setting replaces it and how to change
// that, so readers do not edit a file value that no longer counts.
func withLiveSettings(keys []ConfigKey) []ConfigKey {
	type live struct{ setting, documented, how string }
	byFile := map[string]live{}
	for _, k := range apiv1.ClusterSettingKeys() {
		if k.FileKey == "" {
			continue
		}
		l := live{setting: k.Key, documented: "settings." + k.Key, how: "document cluster"}
		if k.Scope == apiv1.SettingsScopeNode {
			l.documented, l.how = "agent_settings.values", "document server, group or node_defaults"
			if k.Key == apiv1.NodeKeyScanIntervalMins {
				l.documented = "agent_settings.scan_interval_minutes"
			}
		}
		if apiv1.IsNodeListenKey(k.Key) {
			l.how += "; applied as a trial that undoes itself"
		}
		byFile[k.FileKey] = l
	}
	for i := range keys {
		k := &keys[i]
		if k.Scope != ScopeFile {
			continue
		}
		first := func(s string) { k.Precedence = strings.TrimSpace(s + " " + k.Precedence) }
		parent, _, _ := strings.Cut(k.Key, "[]") // list items follow their list
		if slices.Contains(listenSeeds, k.Key) {
			first("Used on the first start only. Afterwards change it in Settings › Listen addresses or with eridian_listen_change (a trial that undoes itself). " +
				"The break-glass file listen_override wins over both; `eridian settings reset` returns to this value.")
			k.Related = append(k.Related, "listen-recovery")
		} else if l, ok := byFile[parent]; ok {
			first("Imported once; after that the setting " + l.setting + " wins and editing the file has no effect. Change it in the console's Settings or with " +
				"eridian_settings_set (" + l.how + "); no restart.")
			if !slices.Contains(k.OverriddenBy, l.documented) {
				k.OverriddenBy = append([]string{l.documented}, k.OverriddenBy...)
			}
		} else if action, ok := fileCredentials[parent]; ok {
			first("Deprecated: use stored credentials. eridian_credential_change with action " + action + " moves it to the controller (needs credentials.secret_write).")
		} else if k.Type == "object" {
			for f := range byFile {
				if strings.HasPrefix(f, k.Key+".") {
					first("Most keys in this section are imported once; after that the live settings named on each key win (see config-precedence).")
					break
				}
			}
		}
	}
	return keys
}

// controllerSettingKeys documents the controller cluster settings (card
// ST2) from the catalog itself, so the guide never drifts from it.
func controllerSettingKeys() []ConfigKey {
	var out []ConfigKey
	for _, k := range apiv1.ClusterSettingKeys() {
		if k.Scope != apiv1.SettingsScopeCluster || k.Key == "origins.allow_networks" {
			continue
		}
		typ := string(k.Type)
		if k.Type == apiv1.SettingDuration {
			typ = "duration string" // JSON text such as "30m"; Default is its JSON
		}
		ck := ConfigKey{Key: "settings." + k.Key, Scope: ScopeCluster, Type: typ, Summary: k.Title + ".",
			Default: string(k.Default), Enum: k.Options, Roles: roleController, Apply: ApplyLive,
			ApplyNote: "Controller services read the new value at once; no restart.",
			Availability: "Console Settings → " + k.Section + "; API GET/PUT /api/v1/settings/cluster (cluster.read / cluster.edit, If-Match); " +
				"MCP eridian_settings_get / eridian_settings_validate / eridian_settings_set.",
			Related: []string{"runtime-settings"}, Sources: []string{srcSettings}}
		if k.Help != "" {
			ck.Summary = k.Title + ": " + k.Help
		}
		if k.FileKey != "" {
			ck.DefaultNote = "Seeded once from " + k.FileKey + " on the first start after upgrade."
			ck.Precedence = "The cluster settings document wins; the file key is imported once (system:import) and is a seed only afterwards."
			ck.Related = append(ck.Related, k.FileKey)
		}
		if k.Reauth {
			ck.Availability += " Trust/secret change: the console asks for your password; an API credential or MCP client needs the permission credentials.secret_write."
		}
		if k.Key == apiv1.SettingDNSNameserverDomain {
			ck.Values = "ID of a DNS domain (dnsd_..., eridian_dns_domains), or empty for none"
			ck.Related = append(ck.Related, "dns-hosting", "troubleshoot-dns")
			ck.Availability += " Needs dns.edit besides cluster.edit."
			ck.Interactions = "Servers with nameserver.enabled and no nameserver.public_name become ns<N> in this domain. A change that renames a " +
				"nameserver or takes its name away is refused (reason nameserver_renamed) unless confirm_nameserver is set after the user agrees. " +
				"The domain cannot be deleted while it is chosen."
		}
		out = append(out, ck)
	}
	return out
}

func transportKey(name, summary, values, def, unit, interactions, applyNote string) ConfigKey {
	k := ConfigKey{Key: "transport." + name, Scope: ScopeCluster, Type: "integer", Summary: summary,
		Values: values, Default: def, Unit: unit, Roles: roleAgent,
		DefaultNote:  "Built-in value used until the cluster transport settings are first saved (revision 0).",
		Precedence:   "One cluster-wide value; replaces the replicator's local defaults on every approved node.",
		Interactions: interactions, Apply: ApplyLive, ApplyNote: applyNote,
		Availability: "Console Network → Protocols; API GET/PUT /api/v1/transport (cluster.read / cluster.edit, If-Match).",
		Related:      []string{"transport-settings"}, Sources: []string{srcTransport, srcArch, srcReplicator}}
	if name == "concurrency" {
		k.Related = append(k.Related, "agent.transfer.concurrency")
	}
	return k
}

func agentKey(name, summary, values, unit, defNote, applyNote string) ConfigKey {
	return ConfigKey{Key: "agent_settings." + name, Scope: ScopeGroupNode, Type: "integer", Summary: summary,
		Values: values, Unit: unit, Roles: roleAgent, DefaultNote: defNote,
		Precedence: "server override → its defaults group → cluster default (node_defaults) → the server's configuration file → built-in default.",
		Apply:      ApplyLive, ApplyNote: applyNote,
		Availability: "Console server detail → Agent settings, and Sites and groups → Agent defaults; API /api/v1/{groups|nodes}/{id}/agent-settings (cluster.read / cluster.edit, If-Match). Approved servers only.",
		Related:      []string{"agent-settings"}, Sources: []string{srcAgentSet, srcArch}}
}

func cloudKey(name, summary, values, def, unit string) ConfigKey {
	return ConfigKey{Key: "cloud_settings." + name, Scope: ScopeCluster, Type: "integer", Summary: summary,
		Values: values, Default: def, Unit: unit, Roles: roleController,
		DefaultNote: "Built-in value used until the cloud settings are first saved (revision 0).",
		Apply:       ApplyLive, ApplyNote: "Applies to the next catalog request or estimate.",
		Availability: "Console Cloud accounts → Cloud settings; API GET/PUT /api/v1/cloud-settings (cluster.read / cluster.edit, If-Match); " +
			"MCP eridian_cloud_settings.",
		Related: []string{"cloud-provisioning"}, Sources: []string{srcCloudSet}}
}

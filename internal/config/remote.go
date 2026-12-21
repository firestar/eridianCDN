package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strings"

	apiv1 "eridian/api/v1"
)

// RemoteEnroll configures Eridian-initiated enrollment (card 22,
// controller.remote_enroll). Only targets listed here can be enrolled:
// the API starts enrollments by target name and never accepts an address.
// Credentials are references to files on the controller; their contents
// are read when an attempt runs and never stored or returned.
type RemoteEnroll struct {
	// LegacyCallbackURL is the retired callback_url (card PD4): the
	// controller is private and nothing calls back, so it is accepted in
	// old files and ignored.
	LegacyCallbackURL string `json:"callback_url,omitempty"`
	// PackageDir holds signed agent packages: <name> plus <name>.sig.
	PackageDir string `json:"package_dir,omitempty"`
	// TrustedKeys are Ed25519 package-signing public keys,
	// "ed25519:<base64>". A package must verify against one of them.
	TrustedKeys []string `json:"trusted_keys,omitempty"`
	// Concurrency bounds simultaneous attempts (default 4, max 64).
	Concurrency int                `json:"concurrency,omitempty"`
	Credentials []RemoteCredential `json:"credentials,omitempty"`
	Targets     []RemoteTarget     `json:"targets,omitempty"`
}

// Credential kinds.
const (
	CredSSHKey      = "ssh_key"      // user + key_file (+ passphrase_file)
	CredSSHPassword = "ssh_password" // user + password_file
	CredWinRMBasic  = "winrm_basic"  // user + password_file, HTTPS only
)

// RemoteCredential is a named credential reference.
type RemoteCredential struct {
	Name           string `json:"name"`
	Kind           string `json:"kind"`
	User           string `json:"user"`
	KeyFile        string `json:"key_file,omitempty"`
	PassphraseFile string `json:"passphrase_file,omitempty"`
	PasswordFile   string `json:"password_file,omitempty"`
	// Material decrypted from a stored credential (card ST2); never
	// serialized. When set it is used instead of the files.
	KeyPEM     string `json:"-"`
	Passphrase string `json:"-"`
	Password   string `json:"-"`
}

// RemoteTarget is one authorized host.
type RemoteTarget struct {
	Name      string                `json:"name"`
	Transport apiv1.RemoteTransport `json:"transport"`
	Address   string                `json:"address"` // host:port
	// HostKey pins the host identity: "SHA256:<base64>" OpenSSH host key
	// fingerprint (ssh), "sha256:<hex>" of the HTTPS certificate (winrm),
	HostKey string `json:"host_key"`
	// Credential (ssh, winrm): a credentials name or a stored credential
	// ID (scred_..., card ST2).
	Credential string `json:"credential,omitempty"`
	// User overrides the credential's user (stored credentials, card ST2).
	User    string       `json:"user,omitempty"`
	OS      string       `json:"os,omitempty"` // expected platform (checked on the host)
	Arch    string       `json:"arch,omitempty"`
	Package string       `json:"package,omitempty"` // file in package_dir (ssh: .deb/.rpm, winrm: .msi)
	Roles   []apiv1.Role `json:"roles,omitempty"`
	// Become runs the installer through "sudo" (non-interactive) when the
	// SSH user is not root. ssh only.
	Become string `json:"become,omitempty"`
	// Network is where the host is: "lan" (default) or "remote" (card
	// PD4). Remote agent targets are enrolled over their control listener.
	Network apiv1.RemoteNetwork `json:"network,omitempty"`
	// ControlListen is the node control listener the controller dials to
	// enroll the host (host:port). Default for ssh and winrm: the
	// address's host with port 7405; for remote agent targets: address.
	ControlListen string `json:"control_listen,omitempty"`
}

// Remote reports whether the target is off the controller's LAN.
func (t *RemoteTarget) Remote() bool { return t.Network == apiv1.RemoteElsewhere }

// ControlAddress is the control listener the controller dials to enroll
// the host ("" for LAN agent targets, which get the invitation pushed).
func (t *RemoteTarget) ControlAddress() string {
	if t.ControlListen != "" {
		return t.ControlListen
	}
	switch t.Transport {
	case apiv1.RemoteAgent:
		if t.Remote() {
			return t.Address
		}
		return ""
	default:
		host, _, err := net.SplitHostPort(t.Address)
		if err != nil {
			return ""
		}
		return net.JoinHostPort(host, fmt.Sprint(apiv1.DefaultControlPort))
	}
}

// ControlPort is the port of ControlAddress (DefaultControlPort if none).
func (t *RemoteTarget) ControlPort() string {
	if _, p, err := net.SplitHostPort(t.ControlAddress()); err == nil && p != "" {
		return p
	}
	return fmt.Sprint(apiv1.DefaultControlPort)
}

// AcceptEnrollment lets a preinstalled, not yet enrolled node accept an
// enrollment pushed by the controller (transport "agent").
type AcceptEnrollment struct {
	Listen string `json:"listen"` // host:port, mutual TLS
	// ControllerCA pins the cluster CA ("sha256:<hex>", the last part of
	// an invitation token). Only that controller can push an invitation.
	ControllerCA string `json:"controller_ca"`
}

// Concurrency defaults.
const (
	DefaultRemoteConcurrency = 4
	MaxRemoteConcurrency     = 64
)

var sshFingerprintRe = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

// ValidSSHFingerprint reports whether s looks like an OpenSSH SHA256 host
// key fingerprint ("SHA256:" + 43 unpadded base64 characters).
func ValidSSHFingerprint(s string) bool { return sshFingerprintRe.MatchString(s) }

// ParseTrustedKey decodes "ed25519:<base64>".
func ParseTrustedKey(s string) (ed25519.PublicKey, error) {
	b64, ok := strings.CutPrefix(s, "ed25519:")
	if !ok {
		return nil, fmt.Errorf("want ed25519:<base64>")
	}
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("want ed25519:<base64 of %d bytes>", ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(b), nil
}

// Target returns the named target and its credential (nil for agent
// targets).
func (r *RemoteEnroll) Target(name string) (*RemoteTarget, *RemoteCredential, bool) {
	if r == nil {
		return nil, nil, false
	}
	for i := range r.Targets {
		if r.Targets[i].Name != name {
			continue
		}
		t := &r.Targets[i]
		for j := range r.Credentials {
			if r.Credentials[j].Name == t.Credential {
				return t, &r.Credentials[j], true
			}
		}
		return t, nil, true
	}
	return nil, nil, false
}

func (c *Config) validateRemoteEnroll(ve *ValidationError) {
	r := c.Controller.RemoteEnroll
	const p = "controller.remote_enroll"
	if r.Concurrency < 0 || r.Concurrency > MaxRemoteConcurrency {
		ve.add(p+".concurrency", "must be between 1 and %d", MaxRemoteConcurrency)
	}
	// LegacyCallbackURL is retired (card PD4) and ignored: nothing
	// connects to the controller.
	if r.PackageDir != "" && !filepath.IsAbs(r.PackageDir) {
		ve.add(p+".package_dir", "must be an absolute path")
	}
	for i, k := range r.TrustedKeys {
		if _, err := ParseTrustedKey(k); err != nil {
			ve.add(fmt.Sprintf("%s.trusted_keys[%d]", p, i), "%v", err)
		}
	}
	creds := map[string]string{}
	for i, cr := range r.Credentials {
		f := fmt.Sprintf("%s.credentials[%d]", p, i)
		if !apiv1.ValidTargetName(cr.Name) {
			ve.add(f+".name", "must be 1-63 lowercase letters, digits, '.', '_' or '-'")
		} else if _, dup := creds[cr.Name]; dup {
			ve.add(f+".name", "duplicate credential %q", cr.Name)
		}
		creds[cr.Name] = cr.Kind
		if cr.User == "" || strings.ContainsAny(cr.User, "\x00\r\n") {
			ve.add(f+".user", "required")
		}
		absFile := func(field, v string, required bool) {
			switch {
			case v == "" && required:
				ve.add(f+"."+field, "required (path to a file readable only by the controller)")
			case v != "" && !filepath.IsAbs(v):
				ve.add(f+"."+field, "must be an absolute path")
			}
		}
		switch cr.Kind {
		case CredSSHKey:
			absFile("key_file", cr.KeyFile, true)
			absFile("passphrase_file", cr.PassphraseFile, false)
			if cr.PasswordFile != "" {
				ve.add(f+".password_file", "not used with kind %s", cr.Kind)
			}
		case CredSSHPassword, CredWinRMBasic:
			absFile("password_file", cr.PasswordFile, true)
			if cr.KeyFile != "" || cr.PassphraseFile != "" {
				ve.add(f+".key_file", "not used with kind %s", cr.Kind)
			}
		default:
			ve.add(f+".kind", "must be %s, %s or %s", CredSSHKey, CredSSHPassword, CredWinRMBasic)
		}
	}
	names := map[string]bool{}
	for i, t := range r.Targets {
		f := fmt.Sprintf("%s.targets[%d]", p, i)
		if !apiv1.ValidTargetName(t.Name) {
			ve.add(f+".name", "must be 1-63 lowercase letters, digits, '.', '_' or '-'")
		} else if names[t.Name] {
			ve.add(f+".name", "duplicate target %q", t.Name)
		}
		names[t.Name] = true
		if host, port, err := net.SplitHostPort(t.Address); err != nil || host == "" || port == "" || port == "0" {
			ve.add(f+".address", "must be host:port, got %q", t.Address)
		} else if checkListen(t.Address) != nil {
			ve.add(f+".address", "invalid address %q", t.Address)
		}
		if (t.OS == "") != (t.Arch == "") {
			ve.add(f+".os", "os and arch go together")
		} else if t.OS != "" && !(apiv1.Platform{OS: t.OS, Arch: t.Arch}).Supported() {
			ve.add(f+".os", "unsupported platform %s/%s", t.OS, t.Arch)
		}
		for j, role := range t.Roles {
			if !role.Valid() || role == apiv1.RoleController {
				ve.add(fmt.Sprintf("%s.roles[%d]", f, j), "must be agent, lookup or edge")
			}
		}
		if t.Become != "" && (t.Become != "sudo" || t.Transport != apiv1.RemoteSSH) {
			ve.add(f+".become", "only \"sudo\" for ssh targets")
		}
		if !t.Network.Valid() {
			ve.add(f+".network", "must be lan or remote")
		}
		if t.ControlListen != "" {
			if host, port, err := net.SplitHostPort(t.ControlListen); err != nil || host == "" || port == "" || port == "0" || checkListen(t.ControlListen) != nil {
				ve.add(f+".control_listen", "must be host:port of the server's control listener, got %q", t.ControlListen)
			} else if t.Transport == apiv1.RemoteAgent && !t.Remote() {
				ve.add(f+".control_listen", "only for ssh, winrm or remote agent targets (LAN agents get the invitation on their enrollment listener)")
			}
		}
		install := func(wantKinds []string, ext []string) {
			if t.Credential == "" {
				ve.add(f+".credential", "required for %s targets", t.Transport)
			} else if strings.HasPrefix(t.Credential, apiv1.PrefixStoredCredential+"_") {
				// Stored credential: its kind is checked against the store
				// by the cluster settings (internal/clustersettings).
			} else if kind, ok := creds[t.Credential]; !ok {
				ve.add(f+".credential", "unknown credential %q", t.Credential)
			} else if !containsStr(wantKinds, kind) {
				ve.add(f+".credential", "credential %q is %s; %s targets need %s", t.Credential, kind, t.Transport, strings.Join(wantKinds, " or "))
			}
			if strings.ContainsAny(t.User, "\x00\r\n") {
				ve.add(f+".user", "must be one line")
			}
			switch {
			case t.Package == "":
				ve.add(f+".package", "required for %s targets (a signed package in package_dir)", t.Transport)
			case filepath.Base(t.Package) != t.Package || strings.ContainsAny(t.Package, `/\'"$`+"`") || strings.HasPrefix(t.Package, "."):
				ve.add(f+".package", "must be a plain file name in package_dir")
			case !hasSuffix(t.Package, ext):
				ve.add(f+".package", "must end in %s", strings.Join(ext, " or "))
			}
			if r.PackageDir == "" {
				ve.add(p+".package_dir", "required for %s targets", t.Transport)
			}
			if len(r.TrustedKeys) == 0 {
				ve.add(p+".trusted_keys", "at least one package-signing key required for %s targets", t.Transport)
			}
		}
		switch t.Transport {
		case apiv1.RemoteSSH:
			if !ValidSSHFingerprint(t.HostKey) {
				ve.add(f+".host_key", "must be the OpenSSH host key fingerprint SHA256:<base64> (ssh-keyscan | ssh-keygen -lf -)")
			}
			install([]string{CredSSHKey, CredSSHPassword}, []string{".deb", ".rpm"})
			if t.OS != "" && t.OS != "linux" {
				ve.add(f+".os", "ssh targets install Linux packages")
			}
		case apiv1.RemoteWinRM:
			if apiv1.NormalizeFingerprint(t.HostKey) == "" {
				ve.add(f+".host_key", "must be the sha256:<hex> fingerprint of the WinRM HTTPS certificate")
			}
			install([]string{CredWinRMBasic}, []string{".msi"})
			if t.OS != "" && t.OS != "windows" {
				ve.add(f+".os", "winrm targets install the Windows MSI")
			}
		case apiv1.RemoteAgent:
			if apiv1.NormalizeFingerprint(t.HostKey) == "" {
				ve.add(f+".host_key", "must be the agent's node key fingerprint sha256:<hex> (eridian identity)")
			}
			if t.Credential != "" || t.Package != "" || len(t.Roles) > 0 {
				ve.add(f+".credential", "agent targets take no credential, package or roles (the agent is already installed and configured)")
			}
		default:
			ve.add(f+".transport", "must be agent, ssh or winrm")
		}
	}
}

func (c *Config) validateAcceptEnrollment(ve *ValidationError, needListen func(field, addr string, required bool)) {
	a := c.AcceptEnrollment
	if !(c.Has(apiv1.RoleAgent) || c.Has(apiv1.RoleLookup) || c.Has(apiv1.RoleEdge)) {
		ve.add("accept_enrollment", "needs a node role (agent, lookup or edge)")
		return
	}
	needListen("accept_enrollment.listen", a.Listen, true)
	if apiv1.NormalizeFingerprint(a.ControllerCA) == "" {
		ve.add("accept_enrollment.controller_ca", "must be the cluster CA fingerprint sha256:<hex>")
	}
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func hasSuffix(s string, exts []string) bool {
	for _, e := range exts {
		if strings.HasSuffix(strings.ToLower(s), e) {
			return true
		}
	}
	return false
}

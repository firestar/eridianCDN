package config

import (
	apiv1 "eridian/api/v1"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Cloud configures cloud accounts and provisioning (card 30,
// controller.cloud). Credentials are references to files on the controller:
// an account names one by credential_ref, the file is read when the
// provider is called and its content is never stored or returned.
type Cloud struct {
	// LegacyCallbackURL is the retired callback_url (card PD2): the
	// controller is private and dials new servers itself, so nothing
	// calls back. Still accepted so existing files parse; ignored.
	LegacyCallbackURL string `json:"callback_url,omitempty"`
	// Concurrency bounds provisions worked on at once (default 4, max 64).
	Concurrency int `json:"concurrency,omitempty"`
	// EnrollTimeout bounds how long a new server may take to boot,
	// install and enroll before it counts as failed (default 30m, 5m-24h).
	EnrollTimeout Duration          `json:"enroll_timeout,omitempty"`
	Credentials   []CloudCredential `json:"credentials,omitempty"`
	// Packages are Eridian packages for new servers whose image does not
	// include Eridian. The controller fetches each over https, verifies
	// its sha256 and copies it to the server (card PD2).
	Packages []CloudPackage `json:"packages,omitempty"`
	// EgressAddresses override the detected controller egress address
	// the managed firewall opens to (runtime setting
	// cloud.egress_addresses; IP or CIDR). EgressProbeURL is the detection
	// service ("" off) and ReachTimeout bounds dialing a new server.
	EgressAddresses []string `json:"-"`
	EgressProbeURL  string   `json:"-"`
	ReachTimeout    Duration `json:"-"`
}

// CloudCredential is a named provider credential file. The file format is
// the provider adapter's (cards 31-33); it must be readable only by the
// controller's user.
type CloudCredential struct {
	Name     string              `json:"name"`
	Provider apiv1.CloudProvider `json:"provider"`
	File     string              `json:"file"`
}

// CloudPackage is an Eridian package for one platform: a .deb or .rpm for
// linux, an .msi for windows (card 31 bootstrap).
type CloudPackage struct {
	OS     string `json:"os"`   // linux, windows
	Arch   string `json:"arch"` // amd64, arm64
	URL    string `json:"url"`  // https
	SHA256 string `json:"sha256"`
}

// Format is the package type from the URL path: "deb", "rpm" or "msi".
func (p CloudPackage) Format() string {
	u, err := url.Parse(p.URL)
	if err != nil {
		return ""
	}
	switch ext := strings.ToLower(path.Ext(u.Path)); ext {
	case ".deb", ".rpm", ".msi":
		return ext[1:]
	}
	return ""
}

var sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Cloud defaults and bounds.
const (
	DefaultCloudConcurrency   = 4
	MaxCloudConcurrency       = 64
	DefaultCloudEnrollTimeout = 30 * time.Minute
	MinCloudEnrollTimeout     = 5 * time.Minute
	MaxCloudEnrollTimeout     = 24 * time.Hour
)

// Credential returns the named credential.
func (c *Cloud) Credential(name string) (*CloudCredential, bool) {
	if c == nil {
		return nil, false
	}
	for i := range c.Credentials {
		if c.Credentials[i].Name == name {
			return &c.Credentials[i], true
		}
	}
	return nil, false
}

func (c *Config) validateCloud(ve *ValidationError) {
	cl := c.Controller.Cloud
	const p = "controller.cloud"
	// LegacyCallbackURL is retired (card PD2) and ignored.
	if cl.Concurrency < 0 || cl.Concurrency > MaxCloudConcurrency {
		ve.add(p+".concurrency", "must be between 1 and %d (0 = default)", MaxCloudConcurrency)
	}
	if t := time.Duration(cl.EnrollTimeout); t != 0 && (t < MinCloudEnrollTimeout || t > MaxCloudEnrollTimeout) {
		ve.add(p+".enroll_timeout", "must be between %s and %s, got %s", MinCloudEnrollTimeout, MaxCloudEnrollTimeout, t)
	}
	names := map[string]bool{}
	for i, cr := range cl.Credentials {
		f := fmt.Sprintf("%s.credentials[%d]", p, i)
		if !apiv1.ValidCredentialRef(cr.Name) {
			ve.add(f+".name", "must be 1-63 lowercase letters, digits, '.', '_' or '-'")
		} else if names[cr.Name] {
			ve.add(f+".name", "duplicate credential %q", cr.Name)
		}
		names[cr.Name] = true
		if !cr.Provider.Valid() {
			ve.add(f+".provider", "must be a provider name such as aws, azure or gcp")
		}
		if cr.File == "" {
			ve.add(f+".file", "required (path to a file readable only by the controller)")
		} else if !filepath.IsAbs(cr.File) {
			ve.add(f+".file", "must be an absolute path")
		}
	}
	seen := map[string]bool{}
	for i, pk := range cl.Packages {
		f := fmt.Sprintf("%s.packages[%d]", p, i)
		if pk.OS != "linux" && pk.OS != "windows" {
			ve.add(f+".os", "must be linux or windows")
		}
		if pk.Arch != "amd64" && pk.Arch != "arm64" {
			ve.add(f+".arch", "must be amd64 or arm64")
		}
		if err := checkURL(pk.URL, true); err != nil {
			ve.add(f+".url", "%v", err)
		} else if !strings.HasPrefix(pk.URL, "https://") {
			ve.add(f+".url", "must use https")
		} else if fm := pk.Format(); (pk.OS == "linux" && fm != "deb" && fm != "rpm") || (pk.OS == "windows" && fm != "msi") {
			ve.add(f+".url", "must name a .deb or .rpm (linux) or .msi (windows) file")
		}
		if !sha256HexRe.MatchString(pk.SHA256) {
			ve.add(f+".sha256", "must be 64 lowercase hex characters")
		}
		key := pk.OS + "/" + pk.Arch + "/" + pk.Format()
		if seen[key] {
			ve.add(f, "duplicate %s %s %s package", pk.OS, pk.Arch, pk.Format())
		}
		seen[key] = true
	}
}

package v1

import (
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Cloud provider registry (contract v49, docs/budget-clouds-contract.md).
// Every provider the controller knows is described once here: its label,
// the word it uses for a region, its stored-credential kind and secret
// type, its capabilities, and whether its adapter is built. Code that used
// to switch over aws/azure/gcp reads the registry instead, so adding a
// provider is one spec (cloud_provider_<id>.go) plus its adapter.
//
// Built gates offering: a provider whose adapter is not finished is never
// offered (no MCP enum value, no stored-credential kind, no adapter wired
// in the controller). Each adapter card flips only the Built flag in its
// own cloud_provider_<id>.go.

// Budget cloud providers (v49).
const (
	CloudHetzner      CloudProvider = "hetzner"
	CloudDigitalOcean CloudProvider = "digitalocean"
	CloudVultr        CloudProvider = "vultr"
	CloudLinode       CloudProvider = "linode"
	CloudOVH          CloudProvider = "ovh"
)

// Stored-credential kinds of the budget providers (v49).
const (
	CredentialKindHetzner      = "cloud.hetzner"
	CredentialKindDigitalOcean = "cloud.digitalocean"
	CredentialKindVultr        = "cloud.vultr"
	CredentialKindLinode       = "cloud.linode"
	CredentialKindOVH          = "cloud.ovh"
)

// CloudSecret is the stored-credential data of a provider (the console's
// "data" object). Validate checks its shape and never puts values into
// errors.
type CloudSecret interface {
	Validate() error
}

// CloudSecretLegacy is implemented by secrets that may still carry a
// legacy allow-list (1.1.1): LegacyList returns the field ("data.regions")
// and whether it is a size list, "" when none is set.
type CloudSecretLegacy interface {
	LegacyList() (field string, sizes bool)
}

// CloudSecretFile is implemented by secrets whose adapter file format is
// not the data object itself (GCP: the key file).
type CloudSecretFile interface {
	CredentialFile() ([]byte, error)
}

// CloudSecretImport is implemented by secrets that read a legacy
// configuration-file credential differently from the data object (GCP).
type CloudSecretImport interface {
	FromCredentialFile(file []byte) (json.RawMessage, error)
}

// CloudProviderCaps are what a provider's adapter can do (v49; shown in
// GET /api/v1/cloud-providers).
type CloudProviderCaps struct {
	// Windows: Windows images can be provisioned (the budget providers are
	// Linux only).
	Windows bool `json:"windows"`
	// HostKey is how the first SSH host key of a Linux server is pinned:
	// console_output (read from the serial console through the provider
	// API), generated (the controller makes it and puts it in first-boot
	// data, then replaces it with one made on the server) or first_use.
	HostKey string `json:"host_key"`
	// IncludedDisk: sizes come with their boot disk (CloudSize.IncludedDiskGiB);
	// disk_gib follows the size.
	IncludedDisk bool `json:"included_disk,omitempty"`
	// IncludedTraffic: sizes may list included traffic.
	IncludedTraffic bool `json:"included_traffic,omitempty"`
	// Currency is the currency the provider usually bills in (catalogs say
	// what an account actually uses).
	Currency string `json:"currency"`
	// FirewallKind is the provider object holding inbound rules and
	// FirewallLifetime whether it outlives a server.
	FirewallKind     CloudFirewallKind `json:"firewall_kind,omitempty"`
	FirewallLifetime string            `json:"firewall_lifetime,omitempty"`
	// CredentialOptions: non-secret options of a stored credential can be
	// edited without the secret (Azure, v32).
	CredentialOptions bool `json:"credential_options,omitempty"`
}

// CloudProviderSpec describes one provider.
type CloudProviderSpec struct {
	ID    CloudProvider
	Label string // "Amazon Web Services", "Hetzner Cloud"
	// Region and Regions are the provider's word for a place servers run
	// ("region", "location", "zone").
	Region, Regions string
	// CredentialKind is the stored-credential kind ("" when credentials
	// cannot be entered in the console).
	CredentialKind string
	// NewSecret returns an empty secret of the kind (nil with no kind).
	NewSecret func() CloudSecret
	Caps      CloudProviderCaps
	// Built: the adapter is finished and offered.
	Built bool
	// Test marks providers for tests and fixtures only (fake).
	Test bool
	// LegacyRegionKey and LegacySizeKey are the credential keys of the
	// 1.1.1 legacy allow-lists ("" for providers without them).
	LegacyRegionKey, LegacySizeKey string
	// FixedAddressHint says how a server gets a fixed public address
	// (nameserver servers, card D5).
	FixedAddressHint string
	order            int
}

var cloudProviderSpecs = map[CloudProvider]*CloudProviderSpec{}

// registerCloudProvider adds a spec (init time only).
func registerCloudProvider(s CloudProviderSpec) {
	if _, dup := cloudProviderSpecs[s.ID]; dup || !s.ID.Valid() {
		panic("cloud provider registered twice or invalid: " + string(s.ID))
	}
	if s.CredentialKind != "" && s.CredentialKind != "cloud."+string(s.ID) {
		panic("cloud provider kind must be cloud.<id>: " + string(s.ID))
	}
	cp := s
	cloudProviderSpecs[s.ID] = &cp
}

// CloudProviderSpecOf returns p's spec.
func CloudProviderSpecOf(p CloudProvider) (CloudProviderSpec, bool) {
	s, ok := cloudProviderSpecs[p]
	if !ok {
		return CloudProviderSpec{}, false
	}
	return *s, true
}

// OverrideCloudProviderBuilt sets p's Built flag and returns a function
// restoring it. Tests and fixtures only (the controller never calls it):
// it lets engine tests run an unfinished provider against a fake.
func OverrideCloudProviderBuilt(p CloudProvider, built bool) (restore func()) {
	s, ok := cloudProviderSpecs[p]
	if !ok {
		return func() {}
	}
	prev := s.Built
	s.Built = built
	return func() { s.Built = prev }
}

// CloudProviderSpecs lists every registered provider in display order
// (built or not, test providers included).
func CloudProviderSpecs() []CloudProviderSpec {
	out := make([]CloudProviderSpec, 0, len(cloudProviderSpecs))
	for _, s := range cloudProviderSpecs {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].order != out[j].order {
			return out[i].order < out[j].order
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// OfferedCloudProviders lists the providers accounts can be connected for:
// built ones, plus test providers when tests is set.
func OfferedCloudProviders(tests bool) []CloudProvider {
	var out []CloudProvider
	for _, s := range CloudProviderSpecs() {
		if s.Built && (!s.Test || tests) {
			out = append(out, s.ID)
		}
	}
	return out
}

// CloudProviderLabel is p's label (the ID when unknown).
func CloudProviderLabel(p CloudProvider) string {
	if s, ok := CloudProviderSpecOf(p); ok && s.Label != "" {
		return s.Label
	}
	return string(p)
}

// CloudRegionWords returns p's word for regions (singular, plural);
// "region", "regions" when unknown.
func CloudRegionWords(p CloudProvider) (string, string) {
	if s, ok := CloudProviderSpecOf(p); ok && s.Region != "" {
		return s.Region, s.Regions
	}
	return "region", "regions"
}

// CloudCredentialKind maps a provider to its stored-credential kind (""
// when the provider has none, or its adapter is not built).
func CloudCredentialKind(p CloudProvider) string {
	if s, ok := CloudProviderSpecOf(p); ok && s.Built {
		return s.CredentialKind
	}
	return ""
}

// CloudProviderOfKind maps a stored-credential kind back to its provider.
func CloudProviderOfKind(kind string) (CloudProvider, bool) {
	id, ok := strings.CutPrefix(kind, "cloud.")
	if !ok {
		return "", false
	}
	p := CloudProvider(id)
	if CloudCredentialKind(p) != kind || kind == "" {
		return "", false
	}
	return p, true
}

// NewCloudSecret returns an empty secret for p (nil when p takes no
// console credentials).
func NewCloudSecret(p CloudProvider) CloudSecret {
	s, ok := CloudProviderSpecOf(p)
	if !ok || s.NewSecret == nil {
		return nil
	}
	return s.NewSecret()
}

// ---- AWS, Azure, GCP (cards 31-33) and the test fake ----

func init() {
	registerCloudProvider(CloudProviderSpec{ID: CloudAWS, Label: "Amazon Web Services", Region: "region", Regions: "regions",
		CredentialKind: CredentialKindAWS, NewSecret: func() CloudSecret { return &CloudAWSSecret{} }, Built: true, order: 10,
		Caps: CloudProviderCaps{Windows: true, HostKey: HostKeyConsole, Currency: "USD", FirewallKind: CloudFirewallSecurityGroup,
			FirewallLifetime: FirewallKept},
		LegacyRegionKey: "regions", LegacySizeKey: "instance_types", FixedAddressHint: "an Elastic IP associated with the instance"})
	registerCloudProvider(CloudProviderSpec{ID: CloudAzure, Label: "Microsoft Azure", Region: "location", Regions: "locations",
		CredentialKind: CredentialKindAzure, NewSecret: func() CloudSecret { return &CloudAzureSecret{} }, Built: true, order: 20,
		Caps: CloudProviderCaps{Windows: true, HostKey: HostKeyFirstUse, Currency: "USD", FirewallKind: CloudFirewallNSG,
			FirewallLifetime: FirewallDeletedWithServer, CredentialOptions: true},
		LegacyRegionKey: "locations", LegacySizeKey: "vm_sizes",
		FixedAddressHint: "a static public IP address of your own on its network interface, which Eridian does not delete with the server"})
	registerCloudProvider(CloudProviderSpec{ID: CloudGCP, Label: "Google Cloud", Region: "zone", Regions: "zones",
		CredentialKind: CredentialKindGCP, NewSecret: func() CloudSecret { return &CloudGCPSecret{} }, Built: true, order: 30,
		Caps: CloudProviderCaps{Windows: true, HostKey: HostKeyConsole, Currency: "USD", FirewallKind: CloudFirewallRule,
			FirewallLifetime: FirewallKept},
		LegacyRegionKey: "zones", LegacySizeKey: "machine_types", FixedAddressHint: "a reserved static external address on its network interface"})
	registerCloudProvider(CloudProviderSpec{ID: CloudFake, Label: "Fake cloud (tests)", Region: "region", Regions: "regions",
		Built: true, Test: true, order: 1000,
		Caps: CloudProviderCaps{Windows: true, HostKey: HostKeyConsole, Currency: "USD", FirewallKind: CloudFirewallSecurityGroup,
			FirewallLifetime: FirewallKept}})
}

// LegacyList implements CloudSecretLegacy.
func (a *CloudAWSSecret) LegacyList() (string, bool) {
	if len(a.Regions) > 0 {
		return "data.regions", false
	}
	return "", false
}

// LegacyList implements CloudSecretLegacy.
func (a *CloudAzureSecret) LegacyList() (string, bool) {
	switch {
	case len(a.Locations) > 0:
		return "data.locations", false
	case len(a.VMSizes) > 0:
		return "data.vm_sizes", true
	}
	return "", false
}

// LegacyList implements CloudSecretLegacy.
func (g *CloudGCPSecret) LegacyList() (string, bool) {
	if len(g.Zones) > 0 {
		return "data.zones", false
	}
	return "", false
}

// CredentialFile implements CloudSecretFile: the adapter reads the key
// file itself.
func (g *CloudGCPSecret) CredentialFile() ([]byte, error) {
	var key map[string]any
	if err := json.Unmarshal([]byte(g.ServiceAccountKey), &key); err != nil {
		return nil, NewError(CodeInvalidArgument, "data.service_account_key: not a JSON object").WithField("data.service_account_key")
	}
	return json.Marshal(key)
}

// FromCredentialFile implements CloudSecretImport: a key file (without
// its legacy zone list) becomes the data object.
func (g *CloudGCPSecret) FromCredentialFile(file []byte) (json.RawMessage, error) {
	var key map[string]any
	if json.Unmarshal(file, &key) != nil {
		return nil, NewError(CodeInvalidArgument, "not a key file")
	}
	delete(key, "zones")
	k, _ := json.Marshal(key)
	return json.Marshal(CloudGCPSecret{ServiceAccountKey: string(k)})
}

// ---- budget provider secrets (v49) ----

// CloudTokenSecret is one API token (kinds cloud.hetzner,
// cloud.digitalocean, cloud.vultr, cloud.linode): the whole credential.
// The token is sent only to the provider's API host (adapters use
// internal/cloud/restapi, which refuses redirects carrying it).
type CloudTokenSecret struct {
	APIToken string `json:"api_token"`
	provider CloudProvider
}

// MaxCloudAPIToken bounds an API token.
const MaxCloudAPIToken = 512

// cloudTokenFormats are the documented token shapes; a token that fails
// its provider's shape is refused with the hint (never the value).
var cloudTokenFormats = map[CloudProvider]struct {
	re   *regexp.Regexp
	hint string
}{
	CloudHetzner:      {regexp.MustCompile(`^[A-Za-z0-9]{64}$`), "a Hetzner Cloud API token: 64 letters and digits (project > Security > API tokens, Read & Write)"},
	CloudDigitalOcean: {regexp.MustCompile(`^(dop_v1_[a-f0-9]{64}|[a-f0-9]{64})$`), "a DigitalOcean personal access token (dop_v1_ followed by 64 hex digits)"},
	CloudVultr:        {regexp.MustCompile(`^[A-Z0-9]{36}$`), "a Vultr API key: 36 uppercase letters and digits (Account > API)"},
	CloudLinode:       {regexp.MustCompile(`^[a-f0-9]{64}$`), "an Akamai Linode personal access token: 64 hex digits"},
}

// NewCloudTokenSecret returns an empty token secret for p.
func NewCloudTokenSecret(p CloudProvider) *CloudTokenSecret { return &CloudTokenSecret{provider: p} }

// Validate checks the token's shape (surrounding spaces are trimmed).
func (t *CloudTokenSecret) Validate() error {
	t.APIToken = strings.TrimSpace(t.APIToken)
	if t.APIToken == "" || len(t.APIToken) > MaxCloudAPIToken || strings.ContainsAny(t.APIToken, " \t\r\n\x00") {
		return secretField("api_token", "required, one token without spaces")
	}
	if f, ok := cloudTokenFormats[t.provider]; ok && !f.re.MatchString(t.APIToken) {
		return secretField("api_token", "must be "+f.hint)
	}
	return nil
}

// CloudOVHSecret is an OVHcloud Public Cloud OpenStack user (kind
// cloud.ovh): user name, password and project (tenant) ID, authenticated
// at AuthURL (Keystone v3). AuthURL must be one of OVHAuthURLs so the
// password can only ever be sent to OVHcloud.
type CloudOVHSecret struct {
	UserName  string `json:"user_name"`
	Password  string `json:"password"`
	ProjectID string `json:"project_id"`
	// AuthURL defaults to DefaultOVHAuthURL.
	AuthURL string `json:"auth_url,omitempty"`
	// Subsidiary (card B5, additive, not secret) is the OVHcloud
	// subsidiary of the account (OVHSubsidiaries): it selects the public
	// price catalog and its API area. Empty: US for OVHcloud US users,
	// else prices are unavailable.
	Subsidiary string `json:"subsidiary,omitempty"`
}

// OVHcloud Keystone endpoints (v49). Only these hosts are accepted.
const DefaultOVHAuthURL = "https://auth.cloud.ovh.net/v3"

// OVHAuthURLs are the accepted auth URLs (OVHcloud Europe/Canada/APAC and
// OVHcloud US).
var OVHAuthURLs = []string{DefaultOVHAuthURL, "https://auth.cloud.ovh.us/v3"}

var (
	ovhProjectRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	ovhUserRe    = regexp.MustCompile(`^user-[A-Za-z0-9]{6,64}$`)
)

// AuthEndpoint returns AuthURL with the default applied.
func (o *CloudOVHSecret) AuthEndpoint() string {
	if o.AuthURL == "" {
		return DefaultOVHAuthURL
	}
	return o.AuthURL
}

// Validate checks the OpenStack user's shape and that the auth URL is an
// OVHcloud host (exact match after trimming one trailing slash).
func (o *CloudOVHSecret) Validate() error {
	o.UserName, o.ProjectID = strings.TrimSpace(o.UserName), strings.ToLower(strings.TrimSpace(o.ProjectID))
	o.AuthURL = strings.TrimSuffix(strings.TrimSpace(o.AuthURL), "/")
	switch {
	case !ovhUserRe.MatchString(o.UserName):
		return secretField("user_name", "the OpenStack user name (user-…) from Public Cloud > Users & Roles")
	case len(o.Password) < 8 || len(o.Password) > 256 || strings.ContainsAny(o.Password, "\r\n\x00"):
		return secretField("password", "required, 8-256 characters on one line")
	case !ovhProjectRe.MatchString(o.ProjectID):
		return secretField("project_id", "the Public Cloud project ID: 32 hex digits")
	case o.AuthURL != "" && !slices.Contains(OVHAuthURLs, o.AuthURL):
		return secretField("auth_url", "must be "+strings.Join(OVHAuthURLs, " or ")+" (the password is sent only to OVHcloud)")
	}
	if o.AuthURL == DefaultOVHAuthURL {
		o.AuthURL = "" // the default is stored as empty
	}
	return o.validateSubsidiary()
}

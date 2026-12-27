package v1

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Cloud accounts and provisioning (card 30, internal/cloud). A cloud
// account is a reference to provider credentials that live in a file on the
// controller (controller.cloud.credentials, by credential_ref name): the
// secret never enters the database, events, job payloads or the API. A
// provisioning request creates servers through a connected account after
// the operator confirmed the cost estimate; each server boots with a fresh
// single-use invitation and enrolls like any agent, so it arrives pending
// with delivery held until an operator approves it.

// Cloud schemas.
const (
	SchemaCloudProvider         = "eridian.cloud_provider/v1"
	SchemaCloudAccount          = "eridian.cloud_account/v1"
	SchemaCloudAccountRequest   = "eridian.cloud_account_request/v1"
	SchemaCloudCatalog          = "eridian.cloud_catalog/v1"
	SchemaCloudProvisionRequest = "eridian.cloud_provision_request/v1"
	SchemaCloudEstimate         = "eridian.cloud_estimate/v1"
	SchemaCloudProvision        = "eridian.cloud_provision/v1"
	SchemaCloudServer           = "eridian.cloud_server/v1"
)

// Cloud resource kinds.
const (
	ResourceCloudAccount   ResourceKind = "cloud_account"
	ResourceCloudProvision ResourceKind = "cloud_provision"
	// ResourceCloudRequest maps a user's idempotency key to the provision
	// it created (ID "creq.<hex>"); not served by the API.
	ResourceCloudRequest ResourceKind = "cloud_request"
)

// Cloud ID prefixes.
const (
	PrefixCloudAccount   = "cacct"
	PrefixCloudProvision = "cprv"
)

// CloudProvider names a provider adapter ("aws", "azure", "gcp"; "fake" in
// tests and fixtures).
type CloudProvider string

// Known providers.
const (
	CloudAWS   CloudProvider = "aws"
	CloudAzure CloudProvider = "azure"
	CloudGCP   CloudProvider = "gcp"
	CloudFake  CloudProvider = "fake"
)

var cloudProviderRe = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}$`)

// Valid reports whether p is a well-formed provider name.
func (p CloudProvider) Valid() bool { return cloudProviderRe.MatchString(string(p)) }

// Cloud limits.
const (
	MaxCloudQuantity       = 50
	MaxCloudDiskGiB        = 65536
	MaxCloudName           = 100
	DefaultCloudAttempts   = 3
	MaxCloudAttempts       = 10
	MaxCloudGroups         = 32
	MaxCloudShares         = 16
	maxCloudOptionID       = 128
	maxCloudIdempotencyKey = 64
	maxCloudSharePath      = 1024
	// MaxCloudImageRef bounds an image reference: typed images may be
	// GCP self-links or Azure resource IDs (v29).
	MaxCloudImageRef = 1024
)

var (
	credentialNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	idempotencyKeyRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	nodePrefixRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
)

// ValidCredentialRef reports whether s is a valid credential reference name.
func ValidCredentialRef(s string) bool { return credentialNameRe.MatchString(s) }

func validateDisplayName(field, s string) error {
	t := strings.TrimSpace(s)
	if t == "" || t != s || utf8.RuneCountInString(s) > MaxCloudName || !utf8.ValidString(s) || strings.ContainsAny(s, "\r\n\t\x00") {
		return Errorf(CodeInvalidArgument, "%s must be 1-%d characters on one line without surrounding spaces", field, MaxCloudName).WithField(field)
	}
	return nil
}

func validOptionID(s string) bool {
	return s != "" && len(s) <= maxCloudOptionID && !strings.ContainsAny(s, " \t\r\n\x00/\\")
}

// ValidImageRef reports whether s can name an image: a catalog ID or a
// typed reference (AMI ID, Azure URN or resource ID, GCP self-link).
func ValidImageRef(s string) bool {
	return s != "" && len(s) <= MaxCloudImageRef && utf8.ValidString(s) && !strings.ContainsAny(s, " \t\r\n\x00\\\"<>")
}

// CloudProviderInfo lists a provider as shown to operators
// (eridian.cloud_provider/v1, GET /api/v1/cloud-providers): whether this
// build has its adapter and which credential references are configured for
// it (names only).
type CloudProviderInfo struct {
	Schema         string        `json:"schema"`
	Provider       CloudProvider `json:"provider"`
	Available      bool          `json:"available"` // adapter compiled in
	CredentialRefs []string      `json:"credential_refs"`
	// v49: the provider's label, its word for a region ("location",
	// "zone") and what its adapter can do. Absent from older controllers.
	Label        string             `json:"label,omitempty"`
	RegionWord   string             `json:"region_word,omitempty"`
	Capabilities *CloudProviderCaps `json:"capabilities,omitempty"`
}

// SchemaCloudReadiness versions CloudReadiness (v28).
const SchemaCloudReadiness = "eridian.cloud_readiness/v1"

// CloudProviderPage is the GET /api/v1/cloud-providers response: the
// usual page of providers plus, since v28, the controller-wide readiness
// for provisioning (clients that only read items keep working).
type CloudProviderPage struct {
	Items      []CloudProviderInfo `json:"items"`
	NextCursor string              `json:"next_cursor,omitempty"`
	Readiness  *CloudReadiness     `json:"readiness,omitempty"`
}

// Egress sources (CloudEgress.Source).
const (
	EgressSetting  = "setting"  // cloud.egress_addresses
	EgressDetected = "detected" // the outbound probe (cloud.egress_probe_url)
	EgressNone     = "none"     // neither: provisioning is refused
)

// DefaultNodeControlPort is the control listener new cloud servers open
// (node control_listener.listen) for the controller to dial (card PD2).
const DefaultNodeControlPort = 7405

// Readiness check states, worst last.
const (
	ReadyOK       = "ok"
	ReadyWarning  = "warning"  // provisioning works but servers may fail to enroll
	ReadyBlocking = "blocking" // provisioning is refused until fixed
)

// CloudReadiness says whether this controller can provision servers
// (eridian.cloud_readiness/v1). Since v37 (card PD2) the controller never
// receives a connection: it dials every new server over SSH (Linux) or
// WinRM (Windows) from its egress address, copies an Eridian package from
// its own package store, then enrolls the server over its control
// listener. Readiness reports the egress address the managed firewall
// opens to, the package for every platform and the ports opened; Checks
// lists each item with how to fix it; Ready is false when any check is
// blocking.
type CloudReadiness struct {
	Schema string `json:"schema"`
	Ready  bool   `json:"ready"`
	// Egress is where the controller's outbound connections come from.
	Egress CloudEgress `json:"egress"`
	// ControlPort is the node control listener new servers open, only to
	// Egress (with SSH 22 or WinRM 5986).
	ControlPort int `json:"control_port"`
	// Packages lists every OS/arch/format new servers may need with
	// whether the controller has a verified package for it.
	Packages []CloudPackageAvailability `json:"packages"`
	Checks   []CloudReadinessCheck      `json:"checks"`
}

// CloudEgress is the controller's public egress address (v37).
type CloudEgress struct {
	// Addresses are the CIDRs the managed firewall allows (from the
	// setting, else the detected address as /32 or /128); empty when
	// unknown.
	Addresses []string `json:"addresses"`
	Source    string   `json:"source"` // setting, detected, none
	// Detected is what the outbound probe last saw (also when the setting
	// overrides it), with when and from which URL.
	Detected   string     `json:"detected,omitempty"`
	DetectedAt *time.Time `json:"detected_at,omitempty"`
	ProbeURL   string     `json:"probe_url,omitempty"`
	// Error is the last probe failure ("" after a success).
	Error string `json:"error,omitempty"`
}

// Package states (CloudPackageAvailability.State, v37).
const (
	PackageVerified    = "verified"    // in the controller's package store, sha256 checked
	PackageReachable   = "reachable"   // HEAD answered; downloaded and verified on first use
	PackageUnreachable = "unreachable" // HEAD failed; Detail says why
	PackageChecking    = "checking"    // not checked yet
	PackageMissing     = "missing"     // no package for the platform
)

// CloudPackageAvailability is one package platform.
type CloudPackageAvailability struct {
	OS        string `json:"os"`     // linux, windows
	Arch      string `json:"arch"`   // amd64, arm64
	Format    string `json:"format"` // deb, rpm, msi
	Available bool   `json:"available"`
	// State, Source (feed or custom), URL, SHA256 and Detail describe the
	// package the controller copies to servers (v37).
	State  string `json:"state,omitempty"`
	Source string `json:"source,omitempty"`
	URL    string `json:"url,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// CloudReadinessCheck is one readiness item.
type CloudReadinessCheck struct {
	ID     string `json:"id"` // egress, packages, firewall
	Status string `json:"status"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	// Fix says what to change; ConfigKey and Doc point at the setting and
	// the operator guide section.
	Fix       string `json:"fix,omitempty"`
	ConfigKey string `json:"config_key,omitempty"`
	Doc       string `json:"doc,omitempty"`
	// SettingKey is the runtime settings key to change in the console or
	// with eridian_settings_set (card ST2; applies without a restart).
	// ConfigKey stays as the configuration-file key that seeds it.
	SettingKey string `json:"setting_key,omitempty"`
}

// CloudAccountStatus is whether an account may provision.
type CloudAccountStatus string

const (
	// CloudConnected: the last access check passed; provisioning allowed.
	CloudConnected CloudAccountStatus = "connected"
	// CloudAccessError: the last access check failed; provisioning is
	// blocked until a check passes.
	CloudAccessError CloudAccountStatus = "error"
	// CloudDisconnected: an operator disconnected the account; new
	// provisioning is blocked, existing servers stay managed and cleanup
	// still uses the credentials.
	CloudDisconnected CloudAccountStatus = "disconnected"
)

func (s CloudAccountStatus) valid() bool {
	return s == CloudConnected || s == CloudAccessError || s == CloudDisconnected
}

// CloudAccessCheck is the outcome of the last access validation.
type CloudAccessCheck struct {
	CheckedAt time.Time `json:"checked_at"`
	OK        bool      `json:"ok"`
	// ProviderAccount identifies the provider-side account the credentials
	// reach (AWS account ID, Azure subscription, GCP project).
	ProviderAccount string `json:"provider_account,omitempty"`
	// Missing lists permissions the provider reported as not granted.
	Missing []string `json:"missing,omitempty"`
	// Unverified lists permissions the provider check could not confirm
	// either way (v30, AWS DryRun answers that are neither allowed nor a
	// clear denial). They do not fail the check.
	Unverified []string `json:"unverified,omitempty"`
	ErrorCode  Code     `json:"error_code,omitempty"`
	Error      string   `json:"error,omitempty"` // non-secret
	// Field names the credential field the failure is about
	// ("data.regions", "data.subscription_id" ...; v28).
	Field string `json:"field,omitempty"`
	// Help adds per-item guidance to Missing entries (v28), for example
	// a link that enables a disabled API.
	Help []CloudAccessHelp `json:"help,omitempty"`
}

// CloudAccessHelp explains how to fix one missing item.
type CloudAccessHelp struct {
	Item string `json:"item"` // the Missing entry it is about
	Text string `json:"text"`
	URL  string `json:"url,omitempty"` // https, provider console or docs
}

// CloudAccount is a provider account reference (eridian.cloud_account/v1,
// resource kind "cloud_account", ID cacct_...).
type CloudAccount struct {
	Schema        string        `json:"schema"`
	ID            string        `json:"id"`
	Revision      uint64        `json:"revision"`
	Provider      CloudProvider `json:"provider"`
	Name          string        `json:"name"` // display name, unique per provider (case-insensitive)
	CredentialRef string        `json:"credential_ref"`
	// CredentialSource is where the credential_ref resolves: "config"
	// (controller.cloud.credentials) or "console" (entered in the console,
	// stored on the controller; rotatable). Derived, responses only.
	CredentialSource CloudCredentialSource `json:"credential_source,omitempty"`
	Status           CloudAccountStatus    `json:"status"`
	LastCheck        *CloudAccessCheck     `json:"last_check,omitempty"`
	// DependentServers counts servers created through this account whose
	// instance may still exist (derived, responses only).
	DependentServers int `json:"dependent_servers"`
	// Settings limit which regions and sizes the account offers (v29;
	// PUT /api/v1/cloud-accounts/{id}/settings).
	Settings *CloudAccountSettings `json:"settings,omitempty"`
	// LegacyAllowLists records the one-time move of allow-lists out of the
	// credential (ST2 gap; nil: nothing was moved). Stored, read-only.
	LegacyAllowLists *CloudLegacyAllowLists `json:"legacy_allow_lists,omitempty"`
	// ActiveProvisions counts queued or running provisions (derived).
	ActiveProvisions int        `json:"active_provisions"`
	DisconnectedAt   *time.Time `json:"disconnected_at,omitempty"`
	CreatedBy        string     `json:"created_by"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// CloudLegacyAllowLists describes allow-lists found in an account's
// credential (AWS regions/instance_types, Azure locations/vm_sizes, GCP
// zones/machine_types). Size lists were moved once into the account's
// non-secret settings (allowed_sizes). Neither list in a credential is
// read any more: an account sees every region its provider offers unless
// its allowed_regions setting limits it (1.1.1).
type CloudLegacyAllowLists struct {
	MigratedAt time.Time `json:"migrated_at"`
	// Regions and Sizes are the lists found in the credential.
	Regions []string `json:"regions,omitempty"`
	Sizes   []string `json:"sizes,omitempty"`
	// Copied names the settings filled from them ("allowed_sizes"; before
	// 1.1.1 also "allowed_regions"); Kept the ones left alone because the
	// account already had its own list.
	Copied []string `json:"copied,omitempty"`
	Kept   []string `json:"kept,omitempty"`
	// RegionsReleasedAt is when an older copy of the credential's region
	// list into allowed_regions was reviewed once (1.1.1); RegionsCleared
	// tells whether allowed_regions, still exactly that copy, was cleared
	// then (false: the list had been changed and was left alone).
	RegionsReleasedAt *time.Time `json:"regions_released_at,omitempty"`
	RegionsCleared    bool       `json:"regions_cleared,omitempty"`
}

// Validate checks CloudAccount invariants.
func (a *CloudAccount) Validate() error {
	if err := CheckSchema(a.Schema, SchemaCloudAccount); err != nil {
		return err
	}
	if err := ValidateID(a.ID, PrefixCloudAccount); err != nil {
		return err.(*Error).WithField("id")
	}
	if !a.Provider.Valid() {
		return Errorf(CodeInvalidArgument, "invalid provider %q", a.Provider).WithField("provider")
	}
	if err := validateDisplayName("name", a.Name); err != nil {
		return err
	}
	if !ValidCredentialRef(a.CredentialRef) {
		return Errorf(CodeInvalidArgument, "invalid credential_ref %q", a.CredentialRef).WithField("credential_ref")
	}
	if !a.Status.valid() {
		return Errorf(CodeInvalidArgument, "unknown status %q", a.Status).WithField("status")
	}
	if (a.Status == CloudDisconnected) != (a.DisconnectedAt != nil) {
		return NewError(CodeInvalidArgument, "disconnected_at is set exactly when status is disconnected").WithField("disconnected_at")
	}
	if err := ValidateID(a.CreatedBy, PrefixUser); err != nil {
		return err.(*Error).WithField("created_by")
	}
	if a.CreatedAt.IsZero() {
		return NewError(CodeInvalidArgument, "created_at required").WithField("created_at")
	}
	return nil
}

// CloudAccountRequest connects an account (POST /api/v1/cloud-accounts).
// CredentialRef names a configured credential (controller.cloud.credentials)
// or a stored credential entered in the console (POST /api/v1/credentials
// with kind cloud.aws|cloud.azure|cloud.gcp; ref = its scred_ ID).
type CloudAccountRequest struct {
	Schema        string        `json:"schema"`
	Provider      CloudProvider `json:"provider"`
	Name          string        `json:"name"`
	CredentialRef string        `json:"credential_ref"`
}

// Validate checks CloudAccountRequest invariants.
func (r *CloudAccountRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaCloudAccountRequest); err != nil {
		return err
	}
	if !r.Provider.Valid() {
		return Errorf(CodeInvalidArgument, "invalid provider %q", r.Provider).WithField("provider")
	}
	if err := validateDisplayName("name", r.Name); err != nil {
		return err
	}
	if !ValidCredentialRef(r.CredentialRef) {
		return Errorf(CodeInvalidArgument, "credential_ref %q: 1-63 lowercase letters, digits, '.', '_' or '-'", r.CredentialRef).WithField("credential_ref")
	}
	return nil
}

// CloudCredentialSource says where a credential_ref is defined.
type CloudCredentialSource string

const (
	CredentialFromConfig  CloudCredentialSource = "config"
	CredentialFromConsole CloudCredentialSource = "console" // a stored credential (internal/secrets)
)

// Stored-credential kinds for cloud accounts; their data is the matching
// secret type below.
const (
	CredentialKindAWS   = "cloud.aws"
	CredentialKindAzure = "cloud.azure"
	CredentialKindGCP   = "cloud.gcp"
)

// CloudAWSSecret is an IAM user access key (kind cloud.aws; card 31 file
// format).
type CloudAWSSecret struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	// SessionToken is for temporary keys; they stop working when they
	// expire, so long-lived IAM user keys are recommended.
	SessionToken string `json:"session_token,omitempty"`
	// Regions is a legacy region list (1.1.1: ignored; new credentials may
	// not set it). The account's allowed_regions setting limits regions.
	Regions []string `json:"regions,omitempty"`
}

// CloudAzureSecret is a service principal with a client secret (kind
// cloud.azure; card 32).
type CloudAzureSecret struct {
	TenantID       string `json:"tenant_id"`
	ClientID       string `json:"client_id"`
	ClientSecret   string `json:"client_secret"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	ResourceGroup  string `json:"resource_group"`
	// Locations is a legacy location list (1.1.1: ignored; new credentials
	// and options may not set it). The account's allowed_regions limits
	// locations.
	Locations []string `json:"locations,omitempty"`
	// SSHPublicKey is an optional OpenSSH public key installed for the
	// administrator of Linux servers (card CS3); without one nobody can
	// sign in by SSH.
	SSHPublicKey string `json:"ssh_public_key,omitempty"`
	// VMSizes is an optional allow-list of VM size names (empty: every
	// size of the location is offered).
	VMSizes []string `json:"vm_sizes,omitempty"`
	// DiskSKU is the OS disk type (AzureDiskSKUs; empty: Premium_LRS).
	DiskSKU string `json:"disk_sku,omitempty"`
	// PublicIP gives each server a static public IPv4 (nil: true).
	PublicIP *bool `json:"public_ip,omitempty"`
}

// CloudAzureOptions are the non-secret settings of a cloud.azure stored
// credential (v32; GET /api/v1/credentials/{id}/options), with defaults
// resolved: DiskSKU is never empty and PublicIP is the effective value.
// Identity fields (tenant, client, subscription, resource group) are shown
// read-only; changing them needs Rotate credentials. Locations and VMSizes
// are legacy lists still stored in an older credential; both are ignored
// (account allowed_regions/allowed_sizes) and can only be cleared.
type CloudAzureOptions struct {
	TenantID       string   `json:"tenant_id"`
	ClientID       string   `json:"client_id"`
	SubscriptionID string   `json:"subscription_id,omitempty"`
	ResourceGroup  string   `json:"resource_group"`
	Locations      []string `json:"locations"`
	VMSizes        []string `json:"vm_sizes"`
	DiskSKU        string   `json:"disk_sku"`
	PublicIP       bool     `json:"public_ip"`
	SSHPublicKey   string   `json:"ssh_public_key,omitempty"`
}

// CloudAzureOptionsPatch is the options of a cloud.azure
// CredentialOptionsUpdate: present fields replace the stored value (""
// restores the default disk type or removes the SSH key; locations and
// vm_sizes accept only [] to clear a legacy list). Every other field,
// secret or identity, is refused.
type CloudAzureOptionsPatch struct {
	Locations    *[]string `json:"locations,omitempty"`
	VMSizes      *[]string `json:"vm_sizes,omitempty"`
	DiskSKU      *string   `json:"disk_sku,omitempty"`
	PublicIP     *bool     `json:"public_ip,omitempty"`
	SSHPublicKey *string   `json:"ssh_public_key,omitempty"`
}

// AzureOptions returns a's non-secret options with defaults resolved.
func (a *CloudAzureSecret) AzureOptions() CloudAzureOptions {
	o := CloudAzureOptions{TenantID: a.TenantID, ClientID: a.ClientID, SubscriptionID: a.SubscriptionID, ResourceGroup: a.ResourceGroup,
		Locations: append([]string{}, a.Locations...), VMSizes: append([]string{}, a.VMSizes...), DiskSKU: a.DiskSKU,
		PublicIP: a.PublicIP == nil || *a.PublicIP, SSHPublicKey: a.SSHPublicKey}
	if o.DiskSKU == "" {
		o.DiskSKU = AzureDiskSKUs[0]
	}
	return o
}

// Apply merges p into a and returns the names of the options that changed
// (sorted by field order). Call a.Validate afterwards.
func (p *CloudAzureOptionsPatch) Apply(a *CloudAzureSecret) []string {
	var changed []string
	before := a.AzureOptions()
	if p.Locations != nil {
		a.Locations = normList(*p.Locations)
		if !slices.Equal(before.Locations, a.Locations) {
			changed = append(changed, "locations")
		}
	}
	if p.VMSizes != nil {
		a.VMSizes = normList(*p.VMSizes)
		if !slices.Equal(before.VMSizes, a.VMSizes) {
			changed = append(changed, "vm_sizes")
		}
	}
	if p.DiskSKU != nil {
		a.DiskSKU = strings.TrimSpace(*p.DiskSKU)
		if a.DiskSKU == AzureDiskSKUs[0] {
			a.DiskSKU = "" // the default is stored as empty
		}
		if a.AzureOptions().DiskSKU != before.DiskSKU {
			changed = append(changed, "disk_sku")
		}
	}
	if p.PublicIP != nil {
		v := *p.PublicIP
		a.PublicIP = nil // nil means true
		if !v {
			a.PublicIP = &v
		}
		if v != before.PublicIP {
			changed = append(changed, "public_ip")
		}
	}
	if p.SSHPublicKey != nil {
		a.SSHPublicKey = strings.TrimSpace(*p.SSHPublicKey)
		if a.SSHPublicKey != before.SSHPublicKey {
			changed = append(changed, "ssh_public_key")
		}
	}
	return changed
}

// normList trims entries, drops empty ones and duplicates (order kept);
// nil when nothing is left.
func normList(in []string) []string {
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// AzureDiskSKUs are the OS disk types an Azure credential may choose.
var AzureDiskSKUs = []string{"Premium_LRS", "StandardSSD_LRS", "Standard_LRS"}

// MaxAzureVMSizes bounds CloudAzureSecret.VMSizes.
const MaxAzureVMSizes = 256

// MaxSSHPublicKey bounds CloudAzureSecret.SSHPublicKey.
const MaxSSHPublicKey = 16 << 10

// CloudGCPSecret is a service account JSON key file, pasted whole (kind
// cloud.gcp; card 33).
type CloudGCPSecret struct {
	ServiceAccountKey string   `json:"service_account_key"`
	Zones             []string `json:"zones,omitempty"`
}

// MaxCloudSecretKey bounds a pasted GCP key file.
const MaxCloudSecretKey = 16 << 10

var (
	awsKeyIDRe    = regexp.MustCompile(`^[A-Z0-9]{16,128}$`)
	guidRe        = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	azureTenantRe = regexp.MustCompile(`^([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[a-z0-9][a-z0-9.-]{1,250}\.[a-z]{2,})$`)
	azureRGRe     = regexp.MustCompile(`^[A-Za-z0-9._()-]{0,89}[A-Za-z0-9_()-]$`)
	cloudPlaceRe  = regexp.MustCompile(`^[a-z][a-z0-9-]{1,39}$`)
	// Azure location names have no hyphens (westeurope, eastus2).
	azureLocationRe = regexp.MustCompile(`^[a-z][a-z0-9]{2,39}$`)
	sshKeyTypeRe    = regexp.MustCompile(`^(ssh-(rsa|ed25519|dss)|ecdsa-sha2-nistp(256|384|521)|sk-(ssh-ed25519|ecdsa-sha2-nistp256)@openssh\.com) [A-Za-z0-9+/]+=*( .*)?$`)
	// Azure VM size names (the adapter's vmSizeRe): Standard_D2s_v5.
	azureVMSizeRe = regexp.MustCompile(`^(Standard|Basic)_[A-Za-z0-9_-]{1,60}$`)
)

// secretField names a field of the stored-credential data ("data.<name>");
// messages never carry values.
func secretField(name, why string) *Error {
	f := "data." + name
	return Errorf(CodeInvalidArgument, "%s: %s", f, why).WithField(f)
}

func validPlaces(field string, list []string) error {
	if len(list) > 64 {
		return secretField(field, "at most 64 entries")
	}
	for _, s := range list {
		if !cloudPlaceRe.MatchString(s) {
			return secretField(field, "entries must be provider region, location or zone names")
		}
	}
	return nil
}

// Validate checks the AWS key's shape.
func (a *CloudAWSSecret) Validate() error {
	switch {
	case !awsKeyIDRe.MatchString(a.AccessKeyID):
		return secretField("access_key_id", "16-128 uppercase letters and digits (for example AKIA...)")
	case len(a.SecretAccessKey) < 16 || len(a.SecretAccessKey) > 256 || strings.ContainsAny(a.SecretAccessKey, " \r\n\t"):
		return secretField("secret_access_key", "required, 16-256 characters without spaces")
	case len(a.SessionToken) > 4096 || strings.ContainsAny(a.SessionToken, " \r\n\t"):
		return secretField("session_token", "at most 4096 characters without spaces")
	}
	return validPlaces("regions", a.Regions)
}

// Validate checks the Azure service principal's shape. A tenant domain is
// lowercased first (domains are case-insensitive).
func (a *CloudAzureSecret) Validate() error {
	a.TenantID = strings.ToLower(strings.TrimSpace(a.TenantID))
	a.SSHPublicKey = strings.TrimSpace(a.SSHPublicKey)
	switch {
	case !azureTenantRe.MatchString(a.TenantID):
		return secretField("tenant_id", "directory (tenant) ID GUID or domain")
	case !guidRe.MatchString(a.ClientID):
		return secretField("client_id", "application (client) ID GUID")
	case len(a.ClientSecret) < 8 || len(a.ClientSecret) > 1024 || strings.ContainsAny(a.ClientSecret, "\r\n"):
		return secretField("client_secret", "required, 8-1024 characters on one line")
	case a.SubscriptionID != "" && !guidRe.MatchString(a.SubscriptionID):
		return secretField("subscription_id", "subscription ID GUID")
	case !azureRGRe.MatchString(a.ResourceGroup):
		return secretField("resource_group", "name of an existing resource group")
	case a.SSHPublicKey != "" && (len(a.SSHPublicKey) > MaxSSHPublicKey || strings.ContainsAny(a.SSHPublicKey, "\r\n") || !sshKeyTypeRe.MatchString(a.SSHPublicKey)):
		return secretField("ssh_public_key", "one OpenSSH public key line (ssh-ed25519 AAAA… or ssh-rsa AAAA…)")
	}
	if err := validPlaces("locations", a.Locations); err != nil {
		return err
	}
	for _, l := range a.Locations {
		if !azureLocationRe.MatchString(l) {
			return secretField("locations", "Azure location names are lowercase letters and digits without hyphens (for example westeurope)")
		}
	}
	if len(a.VMSizes) > MaxAzureVMSizes {
		return secretField("vm_sizes", fmt.Sprintf("at most %d VM sizes", MaxAzureVMSizes))
	}
	for _, s := range a.VMSizes {
		if !azureVMSizeRe.MatchString(s) {
			return secretField("vm_sizes", "VM size names such as Standard_D2s_v5")
		}
	}
	if a.DiskSKU != "" && !slices.Contains(AzureDiskSKUs, a.DiskSKU) {
		return secretField("disk_sku", "Premium_LRS, StandardSSD_LRS or Standard_LRS")
	}
	return nil
}

// Validate checks the GCP key file's shape.
func (g *CloudGCPSecret) Validate() error {
	if len(g.ServiceAccountKey) > MaxCloudSecretKey {
		return secretField("service_account_key", "key file is larger than 16 KiB")
	}
	var k struct {
		Type        string `json:"type"`
		ProjectID   string `json:"project_id"`
		PrivateKey  string `json:"private_key"`
		ClientEmail string `json:"client_email"`
	}
	if err := json.Unmarshal([]byte(g.ServiceAccountKey), &k); err != nil {
		return secretField("service_account_key", "paste the whole service account JSON key file")
	}
	switch {
	case k.Type != "service_account":
		return secretField("service_account_key", `type must be "service_account" (a service account key file)`)
	case k.ClientEmail == "" || !strings.Contains(k.ClientEmail, "@"):
		return secretField("service_account_key", "client_email missing")
	case k.ProjectID == "":
		return secretField("service_account_key", "project_id missing")
	case !strings.Contains(k.PrivateKey, "PRIVATE KEY-----"):
		return secretField("service_account_key", "private_key missing")
	}
	return validPlaces("zones", g.Zones)
}

// CloudOption is one selectable catalog entry (image, network). Regions,
// when set, limits where it is available.
type CloudOption struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Regions []string `json:"regions,omitempty"`
	// OS/Arch describe images ("linux"/"windows", "amd64"/"arm64").
	OS   string `json:"os,omitempty"`
	Arch string `json:"arch,omitempty"`
	// Eridian marks images with Eridian preinstalled (the account's own
	// images tagged or labelled eridian-image; v28): they need no
	// first-boot package.
	Eridian bool `json:"eridian,omitempty"`
	// v29 (catalog v2) image metadata: the curated family
	// (CloudImageFamilies ID), where the image comes from (official,
	// account, shared, specific), the package format its OS installs (deb,
	// rpm, msi), its publisher and version.
	Family        string `json:"family,omitempty"`
	Source        string `json:"source,omitempty"`
	PackageFormat string `json:"package_format,omitempty"`
	Publisher     string `json:"publisher,omitempty"`
	Version       string `json:"version,omitempty"`
	// Disabled options are listed but cannot be picked; Reason
	// (no_package, unsupported ...) and Detail say why (v29).
	Disabled bool   `json:"disabled,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// AvailableIn reports whether the option can be used in region.
func (o CloudOption) AvailableIn(region string) bool {
	return len(o.Regions) == 0 || slices.Contains(o.Regions, region)
}

// CloudRegion is a provider region.
type CloudRegion struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// CloudSize is an instance size with its list price. Prices are integer
// micro-USD (1 USD = 1,000,000) per month, excluding traffic.
type CloudSize struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	VCPU      int    `json:"vcpu,omitempty"`
	MemoryMiB int    `json:"memory_mib,omitempty"`
	Arch      string `json:"arch,omitempty"`
	// OS, when set, is the image OS the price applies to ("linux",
	// "windows": license-included sizes cost more); the size can then only
	// be combined with images of that OS.
	OS               string   `json:"os,omitempty"`
	MonthlyUSDMicros int64    `json:"monthly_usd_micros"`
	Regions          []string `json:"regions,omitempty"`
	// v29 (catalog v2): the provider instance type ("t3.small",
	// "Standard_D2s_v5", "e2-standard-2"; allow-lists match it), its
	// family or series, GPUs and accelerator flags.
	Type        string `json:"type,omitempty"`
	Family      string `json:"family,omitempty"`
	GPUs        int    `json:"gpus,omitempty"`
	GPUModel    string `json:"gpu_model,omitempty"`
	Accelerated bool   `json:"accelerated,omitempty"` // GPU, FPGA or other accelerator
	// PriceState is known, loading (MonthlyUSDMicros not known yet) or
	// unavailable (v2 only; v1 catalogs list priced sizes only).
	PriceState string `json:"price_state,omitempty"`
	Disabled   bool   `json:"disabled,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Detail     string `json:"detail,omitempty"`
	// v49 (budget clouds). IncludedDiskGiB is the boot disk that comes
	// with the size (0: the disk is priced separately by CloudDisk); with
	// it, disk_gib follows the size and estimates add no disk cost.
	IncludedDiskGiB int `json:"included_disk_gib,omitempty"`
	// IncludedTrafficBytes is the monthly outbound traffic included with
	// the size. Absent means unknown, never zero included.
	IncludedTrafficBytes *int64 `json:"included_traffic_bytes,omitempty"`
	// NativeCurrency and MonthlyNativeMicros are the provider's own price
	// (ISO 4217, micro-units) when it does not bill in USD; then
	// MonthlyUSDMicros is the USD equivalent at the controller's rate for
	// that currency (cloud settings currency_rates). CurrencyRateMissing:
	// no rate is set, MonthlyUSDMicros is 0 and price_state unavailable.
	NativeCurrency      string `json:"native_currency,omitempty"`
	MonthlyNativeMicros int64  `json:"monthly_native_micros,omitempty"`
	CurrencyRateMissing bool   `json:"currency_rate_missing,omitempty"`
}

// PriceIsKnown reports whether MonthlyUSDMicros is a real list price.
func (s CloudSize) PriceIsKnown() bool { return s.PriceState == "" || s.PriceState == PriceKnown }

// AvailableIn reports whether the size can be used in region.
func (s CloudSize) AvailableIn(region string) bool {
	return len(s.Regions) == 0 || slices.Contains(s.Regions, region)
}

// CloudDisk is the boot disk type and its price per GiB-month. Disk types
// billed by size tier (Azure managed disks: a 40 GiB disk costs the 64 GiB
// tier) list Tiers; estimates then price the smallest tier that holds the
// requested size, and MonthlyUSDMicrosPerGiB is informational.
type CloudDisk struct {
	Type                   string          `json:"type"`
	MinGiB                 int             `json:"min_gib"`
	MaxGiB                 int             `json:"max_gib"`
	MonthlyUSDMicrosPerGiB int64           `json:"monthly_usd_micros_per_gib"`
	Tiers                  []CloudDiskTier `json:"tiers,omitempty"`
	// MonthlyNativeMicrosPerGiB is the per-GiB price in the catalog's
	// native currency (v49; set only when it is not USD).
	MonthlyNativeMicrosPerGiB int64 `json:"monthly_native_micros_per_gib,omitempty"`
}

// CloudDiskTier is one billing tier: disks up to MaxGiB cost
// MonthlyUSDMicros a month. Tiers are sorted by MaxGiB.
type CloudDiskTier struct {
	Name             string `json:"name"`
	MaxGiB           int    `json:"max_gib"`
	MonthlyUSDMicros int64  `json:"monthly_usd_micros"`
	// MonthlyNativeMicros is the tier price in the native currency (v49).
	MonthlyNativeMicros int64 `json:"monthly_native_micros,omitempty"`
}

// MonthlyUSDMicros is the list price of a disk of gib GiB: the smallest
// tier holding it when tiers are listed, else gib × the per-GiB price.
// ok is false when no tier is large enough.
func (d CloudDisk) MonthlyUSDMicros(gib int) (int64, bool) {
	if len(d.Tiers) == 0 {
		return d.MonthlyUSDMicrosPerGiB * int64(gib), true
	}
	for _, t := range d.Tiers {
		if gib <= t.MaxGiB {
			return t.MonthlyUSDMicros, true
		}
	}
	return 0, false
}

// MonthlyNativeMicros is MonthlyUSDMicros in the native currency (v49).
func (d CloudDisk) MonthlyNativeMicros(gib int) (int64, bool) {
	if len(d.Tiers) == 0 {
		return d.MonthlyNativeMicrosPerGiB * int64(gib), true
	}
	for _, t := range d.Tiers {
		if gib <= t.MaxGiB {
			return t.MonthlyNativeMicros, true
		}
	}
	return 0, false
}

// CloudCatalog is what an account can provision
// (eridian.cloud_catalog/v1, GET /api/v1/cloud-accounts/{id}/catalog).
type CloudCatalog struct {
	Schema    string        `json:"schema"`
	AccountID string        `json:"account_id"`
	Provider  CloudProvider `json:"provider"`
	Currency  string        `json:"currency"` // "USD"
	Regions   []CloudRegion `json:"regions"`
	Images    []CloudOption `json:"images"`
	Sizes     []CloudSize   `json:"sizes"`
	Networks  []CloudOption `json:"networks"`
	Disk      CloudDisk     `json:"disk"`
	// v49: the native currency, the controller's USD rate for it and
	// whether that rate is missing (see CloudRegionCatalog).
	NativeCurrency      string `json:"native_currency,omitempty"`
	CurrencyRate        string `json:"currency_rate,omitempty"`
	CurrencyRateMissing bool   `json:"currency_rate_missing,omitempty"`
}

// CloudPlacement is where new servers join once they enroll: their site
// and groups (card 34). The engine writes it to each node while the node
// is still pending with delivery held; it never approves or releases.
type CloudPlacement struct {
	SiteID   string   `json:"site_id,omitempty"`
	GroupIDs []string `json:"group_ids,omitempty"`
}

// Empty reports whether the placement sets nothing.
func (p *CloudPlacement) Empty() bool { return p == nil || (p.SiteID == "" && len(p.GroupIDs) == 0) }

// CloudShareAssignment adds every new server to a share with a role and a
// node-local folder (card 34), written when the server enrolls. Replication
// starts only after the node is approved; publication stays separate.
type CloudShareAssignment struct {
	ShareID string    `json:"share_id"`
	Role    ShareRole `json:"role"`
	Path    string    `json:"path"`
}

var windowsAbsRe = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

func validatePlacement(p *CloudPlacement, shares []CloudShareAssignment) error {
	if p != nil {
		if p.SiteID != "" {
			if err := ValidateID(p.SiteID, PrefixSite); err != nil {
				return err.(*Error).WithField("placement.site_id")
			}
		}
		if err := validateIDList(p.GroupIDs, PrefixGroup, "placement.group_ids", MaxCloudGroups); err != nil {
			return err
		}
	}
	if len(shares) > MaxCloudShares {
		return Errorf(CodeInvalidArgument, "at most %d share assignments", MaxCloudShares).WithField("shares")
	}
	seen := map[string]bool{}
	for i, s := range shares {
		f := fmt.Sprintf("shares[%d]", i)
		if err := ValidateID(s.ShareID, PrefixShare); err != nil {
			return err.(*Error).WithField(f + ".share_id")
		}
		if seen[s.ShareID] {
			return Errorf(CodeInvalidArgument, "share %s assigned twice", s.ShareID).WithField(f + ".share_id")
		}
		seen[s.ShareID] = true
		if !s.Role.Valid() {
			return Errorf(CodeInvalidArgument, "unknown role %q", s.Role).WithField(f + ".role")
		}
		if len(s.Path) > maxCloudSharePath || !utf8.ValidString(s.Path) || strings.ContainsAny(s.Path, "\r\n\t\x00") ||
			!(strings.HasPrefix(s.Path, "/") || windowsAbsRe.MatchString(s.Path)) {
			return NewError(CodeInvalidArgument, "path must be an absolute folder on the new servers (/srv/... or C:\\...)").WithField(f + ".path")
		}
	}
	return nil
}

// CloudProvisionRequest asks for servers through an account (POST
// /api/v1/cloud-provisions, and POST /api/v1/cloud-provisions/estimate
// which ignores confirm_monthly_usd_micros and idempotency_key).
type CloudProvisionRequest struct {
	Schema    string `json:"schema"`
	AccountID string `json:"account_id"`
	Region    string `json:"region"`
	Image     string `json:"image"`
	Size      string `json:"size"`
	Network   string `json:"network"`
	DiskGiB   int    `json:"disk_gib"`
	Quantity  int    `json:"quantity"`
	// NamePrefix names the nodes "<prefix>-<n>" (default "cloud").
	NamePrefix string `json:"name_prefix,omitempty"`
	// Roles installed on the servers (default agent; never controller).
	Roles []Role `json:"roles,omitempty"`
	// ConfirmMonthlyUSDMicros repeats the estimate the operator reviewed;
	// creation fails with failed_precondition (reason=cost_changed) when the
	// current estimate differs.
	ConfirmMonthlyUSDMicros int64 `json:"confirm_monthly_usd_micros,omitempty"`
	// ConfirmHighCost acknowledges an estimate above the controller's
	// high-cost threshold (cloud settings; v29): without it such a request
	// fails with failed_precondition, reason high_cost_unconfirmed.
	ConfirmHighCost bool `json:"confirm_high_cost,omitempty"`
	// ConfirmCurrencyRate repeats the estimate's currency_rate (v49) for
	// providers that bill in another currency than USD: creation fails
	// with failed_precondition, reason currency_rate_changed, when the
	// controller's rate changed since the review.
	ConfirmCurrencyRate string `json:"confirm_currency_rate,omitempty"`
	// IdempotencyKey makes a retried POST return the provision the first
	// one created instead of provisioning again (per user).
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	MaxAttempts    int    `json:"max_attempts,omitempty"` // default 3, at most 10
	// Placement and Shares are applied to each server's node when it
	// enrolls (pending, delivery held). Referenced sites, groups and shares
	// must exist when the provision is created.
	Placement *CloudPlacement        `json:"placement,omitempty"`
	Shares    []CloudShareAssignment `json:"shares,omitempty"`
	// Approval is the approval policy (v37): manual (default; the nodes
	// wait pending for an operator) or auto (the controller approves each
	// node with the fingerprint it verified over the pinned connection).
	// Delivery stays held either way.
	Approval string `json:"approval,omitempty"`
	// OpenWeb opens TCP 80 and 443 from anywhere to edge servers (v37),
	// for ACME http-01 and serving; only with the edge role.
	OpenWeb bool `json:"open_web,omitempty"`
}

// Approval policies (CloudProvisionRequest.Approval, v37).
const (
	CloudApprovalManual = "manual"
	CloudApprovalAuto   = "auto"
)

// ApprovalPolicy returns Approval with the default applied.
func (r *CloudProvisionRequest) ApprovalPolicy() string {
	if r.Approval == "" {
		return CloudApprovalManual
	}
	return r.Approval
}

// Validate checks CloudProvisionRequest invariants.
func (r *CloudProvisionRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaCloudProvisionRequest); err != nil {
		return err
	}
	if err := ValidateID(r.AccountID, PrefixCloudAccount); err != nil {
		return err.(*Error).WithField("account_id")
	}
	for _, f := range []struct{ name, v string }{{"region", r.Region}, {"size", r.Size}, {"network", r.Network}} {
		if !validOptionID(f.v) {
			return Errorf(CodeInvalidArgument, "%s required", f.name).WithField(f.name)
		}
	}
	if !ValidImageRef(r.Image) {
		return Errorf(CodeInvalidArgument, "image required: a catalog image ID or an image reference up to %d characters without spaces", MaxCloudImageRef).WithField("image")
	}
	if r.DiskGiB < 1 || r.DiskGiB > MaxCloudDiskGiB {
		return Errorf(CodeInvalidArgument, "disk_gib must be 1-%d", MaxCloudDiskGiB).WithField("disk_gib")
	}
	if r.Quantity < 1 || r.Quantity > MaxCloudQuantity {
		return Errorf(CodeInvalidArgument, "quantity must be 1-%d", MaxCloudQuantity).WithField("quantity")
	}
	if r.NamePrefix != "" && !nodePrefixRe.MatchString(r.NamePrefix) {
		return NewError(CodeInvalidArgument, "name_prefix: 1-40 lowercase letters, digits or '-'").WithField("name_prefix")
	}
	seen := map[Role]bool{}
	for i, role := range r.Roles {
		if (role != RoleAgent && role != RoleEdge && role != RoleLookup) || seen[role] {
			return Errorf(CodeInvalidArgument, "roles[%d]: agent, edge or lookup, each once", i).WithField("roles")
		}
		seen[role] = true
	}
	if r.ConfirmMonthlyUSDMicros < 0 {
		return NewError(CodeInvalidArgument, "confirm_monthly_usd_micros must not be negative").WithField("confirm_monthly_usd_micros")
	}
	if r.IdempotencyKey != "" && !idempotencyKeyRe.MatchString(r.IdempotencyKey) {
		return Errorf(CodeInvalidArgument, "idempotency_key: 1-%d of A-Z a-z 0-9 . _ : -", maxCloudIdempotencyKey).WithField("idempotency_key")
	}
	if r.MaxAttempts < 0 || r.MaxAttempts > MaxCloudAttempts {
		return Errorf(CodeInvalidArgument, "max_attempts must be 1-%d", MaxCloudAttempts).WithField("max_attempts")
	}
	if r.Approval != "" && r.Approval != CloudApprovalManual && r.Approval != CloudApprovalAuto {
		return NewError(CodeInvalidArgument, "approval: manual or auto").WithField("approval")
	}
	if r.OpenWeb && !slices.Contains(r.Roles, RoleEdge) {
		return NewError(CodeInvalidArgument, "open_web needs the edge role").WithField("open_web")
	}
	return validatePlacement(r.Placement, r.Shares)
}

// Attempts returns MaxAttempts with the default applied.
func (r *CloudProvisionRequest) Attempts() int {
	if r.MaxAttempts == 0 {
		return DefaultCloudAttempts
	}
	return r.MaxAttempts
}

// ServerRoles returns Roles with the default applied.
func (r *CloudProvisionRequest) ServerRoles() []Role {
	if len(r.Roles) == 0 {
		return []Role{RoleAgent}
	}
	return r.Roles
}

// Prefix returns NamePrefix with the default applied.
func (r *CloudProvisionRequest) Prefix() string {
	if r.NamePrefix == "" {
		return "cloud"
	}
	return r.NamePrefix
}

// CloudEstimate is the monthly cost of a provisioning request
// (eridian.cloud_estimate/v1). Amounts are micro-USD, excluding traffic.
type CloudEstimate struct {
	Schema    string        `json:"schema"`
	AccountID string        `json:"account_id"`
	Provider  CloudProvider `json:"provider"`
	Currency  string        `json:"currency"`
	Quantity  int           `json:"quantity"`
	// Per server: compute + disk.
	ComputeUSDMicros   int64 `json:"compute_usd_micros"`
	DiskUSDMicros      int64 `json:"disk_usd_micros"`
	PerServerUSDMicros int64 `json:"per_server_usd_micros"`
	// MonthlyUSDMicros = per server × quantity; repeat it as
	// confirm_monthly_usd_micros to provision.
	MonthlyUSDMicros int64  `json:"monthly_usd_micros"`
	Note             string `json:"note,omitempty"`
	// Warnings are problems that do not block provisioning but may keep
	// the new servers from enrolling (v28), for example a network without
	// public addresses the controller cannot reach.
	Warnings []CloudWarning `json:"warnings,omitempty"`
	// HighCost is set when MonthlyUSDMicros is above the controller's
	// threshold (v29): creating it needs confirm_high_cost=true.
	HighCost                   bool  `json:"high_cost,omitempty"`
	HighCostThresholdUSDMicros int64 `json:"high_cost_threshold_usd_micros,omitempty"`
	// Firewall is the inbound firewall the servers get (v34): rules the
	// adapter creates or reuses, their ports and sources. Absent when the
	// adapter cannot plan it.
	Firewall *CloudFirewallPlan `json:"firewall,omitempty"`
	// v49 (budget clouds). DiskGiB is the disk the servers get (the
	// size's included disk when DiskIncluded; DiskUSDMicros is then 0).
	DiskGiB      int  `json:"disk_gib,omitempty"`
	DiskIncluded bool `json:"disk_included,omitempty"`
	// IncludedTrafficBytes per server (absent: unknown).
	IncludedTrafficBytes *int64 `json:"included_traffic_bytes,omitempty"`
	// NativeCurrency is the provider's billing currency when it is not
	// USD; the *_native_micros amounts are in it, and the *_usd_micros
	// amounts (which limits, the high-cost check and the confirmation
	// use) are converted at CurrencyRate (USD per unit, cloud settings
	// currency_rates). Repeat CurrencyRate as confirm_currency_rate.
	// CurrencyRateMissing: no rate is set; USD amounts are 0 and creation
	// is refused until one is (reason currency_rate_missing).
	NativeCurrency        string `json:"native_currency,omitempty"`
	ComputeNativeMicros   int64  `json:"compute_native_micros,omitempty"`
	DiskNativeMicros      int64  `json:"disk_native_micros,omitempty"`
	PerServerNativeMicros int64  `json:"per_server_native_micros,omitempty"`
	MonthlyNativeMicros   int64  `json:"monthly_native_micros,omitempty"`
	CurrencyRate          string `json:"currency_rate,omitempty"`
	CurrencyRateMissing   bool   `json:"currency_rate_missing,omitempty"`
}

// CloudWarning is a non-blocking problem with a request.
type CloudWarning struct {
	Code    string `json:"code"` // network_no_egress, no_public_address ...
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
}

// CloudProvisionState is the progress of a provisioning request.
type CloudProvisionState string

const (
	CloudQueued  CloudProvisionState = "queued"  // waiting for a worker (also between retries)
	CloudRunning CloudProvisionState = "running" // creating servers and waiting for them to enroll
	// CloudAwaitingApproval: every server enrolled; nodes are pending with
	// delivery held until an operator approves them.
	CloudAwaitingApproval CloudProvisionState = "awaiting_approval"
	CloudCompleted        CloudProvisionState = "completed" // derived: every kept server's node was approved
	CloudFailed           CloudProvisionState = "failed"    // out of attempts or a permanent error
	CloudCanceled         CloudProvisionState = "canceled"  // canceled by an operator, or awaiting approval and every server removed
)

// Terminal reports whether the provision no longer runs.
func (s CloudProvisionState) Terminal() bool {
	switch s {
	case CloudAwaitingApproval, CloudCompleted, CloudFailed, CloudCanceled:
		return true
	}
	return false
}

func (s CloudProvisionState) valid() bool {
	return s == CloudQueued || s == CloudRunning || s.Terminal()
}

// CloudServerState is the progress of one server of a provision.
type CloudServerState string

const (
	CloudServerPending  CloudServerState = "pending"  // not created yet
	CloudServerCreating CloudServerState = "creating" // bootstrap credential made, create call in flight
	CloudServerBooting  CloudServerState = "booting"  // instance exists, waiting for it to run with an address
	// Card PD2 (v37): the controller dials every server itself.
	// CloudServerConnecting: running; the controller dials SSH/WinRM
	// (bounded by cloud.reach_timeout) and pins the host key.
	CloudServerConnecting CloudServerState = "connecting"
	// CloudServerInstalling: connected; the package is copied and
	// installed with a control listener.
	CloudServerInstalling CloudServerState = "installing"
	// CloudServerEnrolling: installed; the controller dials the control
	// listener and the node enrolls over that connection.
	CloudServerEnrolling CloudServerState = "enrolling"
	// CloudServerEnrolled: node_id is set; the node is pending (delivery
	// held) until approved.
	CloudServerEnrolled CloudServerState = "enrolled"
	CloudServerApproved CloudServerState = "approved" // derived: node approved
	CloudServerRejected CloudServerState = "rejected" // derived: node revoked or decommissioned
	CloudServerFailed   CloudServerState = "failed"   // this server could not be created, reached or enrolled
	CloudServerDeleting CloudServerState = "deleting" // cleanup queued
	CloudServerDeleted  CloudServerState = "deleted"  // instance deleted (or never created)
)

func (s CloudServerState) valid() bool {
	switch s {
	case CloudServerPending, CloudServerCreating, CloudServerBooting, CloudServerConnecting, CloudServerInstalling,
		CloudServerEnrolling, CloudServerEnrolled, CloudServerApproved,
		CloudServerRejected, CloudServerFailed, CloudServerDeleting, CloudServerDeleted:
		return true
	}
	return false
}

// InFlight reports whether the server is still being brought up.
func (s CloudServerState) InFlight() bool {
	switch s {
	case CloudServerBooting, CloudServerConnecting, CloudServerInstalling, CloudServerEnrolling:
		return true
	}
	return false
}

// Host key sources (CloudServer.HostKeySource, v37).
const (
	HostKeyConsole   = "console_output" // published by the server on its serial console, read through the provider API
	HostKeyGenerated = "generated"      // the controller generated the identity (WinRM certificate; v49 also the first SSH host key) and injected it
	HostKeyFirstUse  = "first_use"      // trusted on first use: recorded and shown, not verified out of band
)

// Host firewall results (CloudServer.HostFirewall, B9). Other values name
// the Linux firewalls found active and opened ("ufw", "firewalld").
const (
	HostFirewallNone    = "none"    // no active ufw or firewalld; nothing changed on the server
	HostFirewallWindows = "windows" // Windows Firewall: the MSI adds the Eridian rules (53 included)
	// HostFirewallEridian (card B11): the server's only inbound filter is
	// the nftables table Eridian loaded from the first-boot data (the
	// provider filters nothing, CloudFirewallHost); port 53 follows the
	// nameserver switch through a root-only unit on the server.
	HostFirewallEridian = "eridian-nftables"
)

// Host key rotation results (CloudServer.HostKeyRotation, v49).
const (
	HostKeyReplaced      = "replaced" // the server made a new host key; the controller verified it over the pinned connection and pinned it
	HostKeyReplaceFailed = "failed"   // the controller-made key is still in use; Error says why
)

// Bootstrap credential states (CloudServer.Bootstrap, v37).
const (
	BootstrapActive       = "active"        // the one-time key or password still opens the server
	BootstrapRevoked      = "revoked"       // removed from the server after install
	BootstrapRevokeFailed = "revoke_failed" // removal failed; Error says why (the instance metadata keeps no secret)
)

// MayExist reports whether the server's instance may exist at the
// provider (it counts as an account dependent and needs cleanup).
func (s CloudServerState) MayExist() bool {
	return s != CloudServerPending && s != CloudServerDeleted
}

// CloudServer is one server of a provision (eridian.cloud_server/v1 when
// listed as an account dependent).
type CloudServer struct {
	Schema      string `json:"schema,omitempty"` // set in dependent listings only
	ProvisionID string `json:"provision_id,omitempty"`
	Index       int    `json:"index"` // 1-based
	Name        string `json:"name"`  // node name
	// Generation counts recreations by retry; it is part of the provider
	// idempotency token so a retried server never resolves to the instance
	// an earlier generation created (and cleanup deleted).
	Generation int              `json:"generation,omitempty"`
	State      CloudServerState `json:"state"`
	// Step says what the controller is doing with the server now (v37).
	Step       string `json:"step,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	Address    string `json:"address,omitempty"` // provider-reported address the controller dials
	// Transport is how the controller installs: ssh (Linux) or winrm
	// (Windows) (v37).
	Transport string `json:"transport,omitempty"`
	// HostKey is the pinned identity of the server's SSH host key (OpenSSH
	// SHA256:...) or WinRM certificate (sha256:<hex>), HostKeySource where
	// it came from (v37). Operators compare first_use keys out of band.
	HostKey       string `json:"host_key,omitempty"`
	HostKeySource string `json:"host_key_source,omitempty"`
	// Bootstrap is the state of the one-time SSH key or WinRM password
	// (v37): active, revoked or revoke_failed.
	Bootstrap string `json:"bootstrap,omitempty"`
	// HostKeyRotation (v49) is set for host_key_source generated: the
	// controller-made first SSH host key was "replaced" by one made on the
	// server (verified and pinned again) when the bootstrap was revoked,
	// or the replacement "failed" (Error says why).
	HostKeyRotation string `json:"host_key_rotation,omitempty"`
	// ControlAddress is the node control listener the controller dials
	// (public address:7405) and ReachEnrollmentID the enrollment that
	// dialed it (v37).
	ControlAddress    string `json:"control_address,omitempty"`
	ReachEnrollmentID string `json:"reach_enrollment_id,omitempty"`
	// InvitationID is the invitation of the enrollment (v37: issued by the
	// reach enrollment, never part of any first-boot data).
	InvitationID string `json:"invitation_id,omitempty"`
	// BootStartedAt is when the instance was created; the server fails if
	// it has not enrolled within controller.cloud.enroll_timeout.
	BootStartedAt *time.Time `json:"boot_started_at,omitempty"`
	NodeID        string     `json:"node_id,omitempty"`
	Fingerprint   string     `json:"fingerprint,omitempty"` // confirm when approving
	// Membership and Delivery mirror the node (derived, responses only).
	Membership MembershipState `json:"membership,omitempty"`
	Delivery   DeliveryState   `json:"delivery,omitempty"`
	ErrorCode  Code            `json:"error_code,omitempty"`
	Error      string          `json:"error,omitempty"`
	// Setup reports writing the provision's placement and share
	// assignments to the enrolled node: "" (nothing to write or not
	// enrolled yet), "applied" or "failed" (SetupError says why; fix it on
	// the server's page).
	Setup      string `json:"setup,omitempty"`
	SetupError string `json:"setup_error,omitempty"`
	// HostFirewall (B9) is what the install found and opened in the
	// server's own firewall: HostFirewallNone, "ufw", "firewalld" (or
	// both, space-separated) with the control, role and nameserver ports
	// opened, or HostFirewallWindows (the MSI adds the rules). "" means
	// the server was installed by a controller before 1.4.0, which did
	// not open UDP/TCP 53 there.
	HostFirewall string `json:"host_firewall,omitempty"`
}

// CloudProvision is one provisioning request (eridian.cloud_provision/v1,
// resource kind "cloud_provision", ID cprv_...). It never carries
// credentials or invitation tokens.
type CloudProvision struct {
	Schema     string        `json:"schema"`
	ID         string        `json:"id"`
	Revision   uint64        `json:"revision"`
	AccountID  string        `json:"account_id"`
	Provider   CloudProvider `json:"provider"`
	Region     string        `json:"region"`
	Image      string        `json:"image"`
	Size       string        `json:"size"`
	Network    string        `json:"network"`
	DiskGiB    int           `json:"disk_gib"`
	Quantity   int           `json:"quantity"`
	NamePrefix string        `json:"name_prefix"`
	// Placement and Shares are written to each node when it enrolls.
	Placement *CloudPlacement        `json:"placement,omitempty"`
	Shares    []CloudShareAssignment `json:"shares,omitempty"`
	Roles     []Role                 `json:"roles"`
	// Approval and OpenWeb are the request's (v37; "" for provisions
	// created before: manual).
	Approval string `json:"approval,omitempty"`
	OpenWeb  bool   `json:"open_web,omitempty"`
	// Estimate is the reviewed cost; MonthlyUSDMicros equals the confirmed
	// amount.
	Estimate CloudEstimate `json:"estimate"`
	// Firewall is the inbound firewall plan reviewed when the provision
	// was created (v34; the estimate's firewall). Absent for provisions
	// created before v34 or through adapters without a planner.
	Firewall *CloudFirewallPlan  `json:"firewall,omitempty"`
	State    CloudProvisionState `json:"state"`
	Step     string              `json:"step,omitempty"`
	// Attempts counts started attempts across retries; MaxAttempts bounds
	// the current run.
	Attempts    int    `json:"attempts"`
	MaxAttempts int    `json:"max_attempts"`
	JobID       string `json:"job_id,omitempty"`
	// Cleanup reports deletion of instances that are not kept after a
	// failure, cancel or server removal: "" (nothing to clean), "pending",
	// "done" or "failed" (retried by the cleanup job).
	Cleanup        string        `json:"cleanup,omitempty"`
	CleanupJobID   string        `json:"cleanup_job_id,omitempty"`
	Servers        []CloudServer `json:"servers"`
	IdempotencyKey string        `json:"idempotency_key,omitempty"`
	ErrorCode      Code          `json:"error_code,omitempty"`
	Error          string        `json:"error,omitempty"`
	CreatedBy      string        `json:"created_by"`
	CreatedAt      time.Time     `json:"created_at"`
	UpdatedAt      time.Time     `json:"updated_at"`
}

// Validate checks CloudProvision invariants.
func (p *CloudProvision) Validate() error {
	if err := CheckSchema(p.Schema, SchemaCloudProvision); err != nil {
		return err
	}
	if err := ValidateID(p.ID, PrefixCloudProvision); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(p.AccountID, PrefixCloudAccount); err != nil {
		return err.(*Error).WithField("account_id")
	}
	if !p.Provider.Valid() {
		return Errorf(CodeInvalidArgument, "invalid provider %q", p.Provider).WithField("provider")
	}
	if !p.State.valid() {
		return Errorf(CodeInvalidArgument, "unknown state %q", p.State).WithField("state")
	}
	if p.Quantity < 1 || p.Quantity > MaxCloudQuantity || len(p.Servers) != p.Quantity {
		return Errorf(CodeInvalidArgument, "quantity must be 1-%d with one server entry each", MaxCloudQuantity).WithField("servers")
	}
	if p.MaxAttempts < 1 || p.MaxAttempts > MaxCloudAttempts || p.Attempts < 0 {
		return Errorf(CodeInvalidArgument, "max_attempts must be 1-%d", MaxCloudAttempts).WithField("max_attempts")
	}
	for i, s := range p.Servers {
		if s.Index != i+1 || !s.State.valid() {
			return Errorf(CodeInvalidArgument, "servers[%d]: index must be %d and state known", i, i+1).WithField("servers")
		}
		if s.NodeID != "" {
			if err := ValidateID(s.NodeID, PrefixNode); err != nil {
				return err.(*Error).WithField("servers.node_id")
			}
		}
		switch s.Setup {
		case "", "applied", "failed":
		default:
			return Errorf(CodeInvalidArgument, "servers[%d]: unknown setup %q", i, s.Setup).WithField("servers.setup")
		}
	}
	if err := validatePlacement(p.Placement, p.Shares); err != nil {
		return err
	}
	if err := p.Firewall.Validate(); err != nil {
		return err
	}
	switch p.Cleanup {
	case "", "pending", "done", "failed":
	default:
		return Errorf(CodeInvalidArgument, "unknown cleanup %q", p.Cleanup).WithField("cleanup")
	}
	if err := ValidateID(p.CreatedBy, PrefixUser); err != nil {
		return err.(*Error).WithField("created_by")
	}
	if p.CreatedAt.IsZero() {
		return NewError(CodeInvalidArgument, "created_at required").WithField("created_at")
	}
	return nil
}

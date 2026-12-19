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

// CloudProviderInfo lists a provider as shown to operators
// (eridian.cloud_provider/v1, GET /api/v1/cloud-providers): whether this
// build has its adapter and which credential references are configured for
// it (names only).
type CloudProviderInfo struct {
	Schema         string        `json:"schema"`
	Provider       CloudProvider `json:"provider"`
	Available      bool          `json:"available"` // adapter compiled in
	CredentialRefs []string      `json:"credential_refs"`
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
	Missing   []string `json:"missing,omitempty"`
	ErrorCode Code     `json:"error_code,omitempty"`
	Error     string   `json:"error,omitempty"` // non-secret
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
	// ActiveProvisions counts queued or running provisions (derived).
	ActiveProvisions int        `json:"active_provisions"`
	DisconnectedAt   *time.Time `json:"disconnected_at,omitempty"`
	CreatedBy        string     `json:"created_by"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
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

// CloudCredentialKind maps a provider to its stored-credential kind (""
// when the provider has none).
func CloudCredentialKind(p CloudProvider) string {
	switch p {
	case CloudAWS:
		return CredentialKindAWS
	case CloudAzure:
		return CredentialKindAzure
	case CloudGCP:
		return CredentialKindGCP
	}
	return ""
}

// CloudAWSSecret is an IAM user access key (kind cloud.aws; card 31 file
// format).
type CloudAWSSecret struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	// SessionToken is for temporary keys; they stop working when they
	// expire, so long-lived IAM user keys are recommended.
	SessionToken string `json:"session_token,omitempty"`
	// Regions limits the catalog (default: every enabled region).
	Regions []string `json:"regions,omitempty"`
}

// CloudAzureSecret is a service principal with a client secret (kind
// cloud.azure; card 32).
type CloudAzureSecret struct {
	TenantID       string   `json:"tenant_id"`
	ClientID       string   `json:"client_id"`
	ClientSecret   string   `json:"client_secret"`
	SubscriptionID string   `json:"subscription_id,omitempty"`
	ResourceGroup  string   `json:"resource_group"`
	Locations      []string `json:"locations,omitempty"`
}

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

// Validate checks the Azure service principal's shape.
func (a *CloudAzureSecret) Validate() error {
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
	}
	return validPlaces("locations", a.Locations)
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
}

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
}

// CloudDiskTier is one billing tier: disks up to MaxGiB cost
// MonthlyUSDMicros a month. Tiers are sorted by MaxGiB.
type CloudDiskTier struct {
	Name             string `json:"name"`
	MaxGiB           int    `json:"max_gib"`
	MonthlyUSDMicros int64  `json:"monthly_usd_micros"`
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
	// IdempotencyKey makes a retried POST return the provision the first
	// one created instead of provisioning again (per user).
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	MaxAttempts    int    `json:"max_attempts,omitempty"` // default 3, at most 10
	// Placement and Shares are applied to each server's node when it
	// enrolls (pending, delivery held). Referenced sites, groups and shares
	// must exist when the provision is created.
	Placement *CloudPlacement        `json:"placement,omitempty"`
	Shares    []CloudShareAssignment `json:"shares,omitempty"`
}

// Validate checks CloudProvisionRequest invariants.
func (r *CloudProvisionRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaCloudProvisionRequest); err != nil {
		return err
	}
	if err := ValidateID(r.AccountID, PrefixCloudAccount); err != nil {
		return err.(*Error).WithField("account_id")
	}
	for _, f := range []struct{ name, v string }{{"region", r.Region}, {"image", r.Image}, {"size", r.Size}, {"network", r.Network}} {
		if !validOptionID(f.v) {
			return Errorf(CodeInvalidArgument, "%s required", f.name).WithField(f.name)
		}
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
	CloudCanceled         CloudProvisionState = "canceled"  // canceled by an operator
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
	CloudServerCreating CloudServerState = "creating" // invitation issued, create call in flight
	CloudServerBooting  CloudServerState = "booting"  // instance exists, waiting for the agent to enroll
	// CloudServerEnrolled: node_id is set; the node is pending (delivery
	// held) until approved.
	CloudServerEnrolled CloudServerState = "enrolled"
	CloudServerApproved CloudServerState = "approved" // derived: node approved
	CloudServerRejected CloudServerState = "rejected" // derived: node revoked or decommissioned
	CloudServerFailed   CloudServerState = "failed"   // this server could not be created or never enrolled
	CloudServerDeleting CloudServerState = "deleting" // cleanup queued
	CloudServerDeleted  CloudServerState = "deleted"  // instance deleted (or never created)
)

func (s CloudServerState) valid() bool {
	switch s {
	case CloudServerPending, CloudServerCreating, CloudServerBooting, CloudServerEnrolled, CloudServerApproved,
		CloudServerRejected, CloudServerFailed, CloudServerDeleting, CloudServerDeleted:
		return true
	}
	return false
}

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
	InstanceID string           `json:"instance_id,omitempty"`
	Address    string           `json:"address,omitempty"` // provider-reported address
	// InvitationID is the single-use invitation in the server's bootstrap.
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
	// Estimate is the reviewed cost; MonthlyUSDMicros equals the confirmed
	// amount.
	Estimate CloudEstimate       `json:"estimate"`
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

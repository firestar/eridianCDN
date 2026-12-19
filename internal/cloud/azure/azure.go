// Package azure is the Azure Resource Manager provisioning adapter (card
// 32). It speaks the ARM REST API directly over HTTPS with an Entra ID
// service principal (client credentials grant, no SDK): subscription and
// resource group selection, locations, Ubuntu/Windows/own images, VM sizes
// with Retail Prices API list prices, virtual network subnets, Premium or
// Standard SSD managed boot disks priced by tier, tags, and first-boot
// custom data that enrolls the agent.
//
// Each server is one ARM template deployment in the configured resource
// group, named after the engine's idempotency token: ARM creates the
// public IP, network interface, VM and (Windows) the bootstrap script
// extension in order, asynchronously. Create starts the deployment, Get
// follows it, Delete cancels a running one and deletes every resource it
// made. Retrying any call is safe. Tests run against a mocked API; this
// package never creates anything by itself.
package azure

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	apiv1 "meridian/api/v1"
	"meridian/internal/cloud"
)

// Credential is the credential file format (controller.cloud.credentials
// file for provider "azure"), readable only by the controller's user.
type Credential struct {
	TenantID     string `json:"tenant_id"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	// SubscriptionID selects the subscription; it may be omitted when the
	// service principal can see exactly one enabled subscription.
	SubscriptionID string `json:"subscription_id,omitempty"`
	// ResourceGroup is the existing resource group servers are created in
	// (VM, network interface, public IP, OS disk, deployment record).
	ResourceGroup string `json:"resource_group"`
	// Locations limits the catalog (default: every physical location of
	// the subscription). Listing only the locations in use keeps catalog
	// reads fast.
	Locations []string `json:"locations,omitempty"`
	// VMSizes offered (default DefaultVMSizes).
	VMSizes []string `json:"vm_sizes,omitempty"`
	// DiskSKU is the OS disk type: Premium_LRS (default) or StandardSSD_LRS.
	DiskSKU string `json:"disk_sku,omitempty"`
	// PublicIP gives each server a Standard static public IPv4 address
	// (default true; its list price is included in size prices). Without
	// one the subnet needs outbound access (NAT gateway, firewall).
	PublicIP *bool `json:"public_ip,omitempty"`
	// SSHPublicKey is installed for AdminUsername on Linux servers; when
	// empty a throwaway key is generated and nobody can sign in by SSH.
	SSHPublicKey string `json:"ssh_public_key,omitempty"`
}

func (c Credential) publicIP() bool { return c.PublicIP == nil || *c.PublicIP }

// DefaultVMSizes are the sizes offered when the credential file names
// none: burstable, general-purpose and compute families, x64 and Arm64.
var DefaultVMSizes = []string{
	"Standard_B2s", "Standard_B2ms", "Standard_B4ms",
	"Standard_D2s_v5", "Standard_D4s_v5", "Standard_D8s_v5",
	"Standard_D2as_v5", "Standard_D4as_v5",
	"Standard_D2ps_v5", "Standard_D4ps_v5", "Standard_D8ps_v5",
	"Standard_F2s_v2", "Standard_F4s_v2",
}

// AdminUsername is the local administrator of created servers (never
// "meridian": the Linux package's service account has that name).
const AdminUsername = "meridianadmin"

// Disk SKUs.
const (
	DiskPremium     = "Premium_LRS"
	DiskStandardSSD = "StandardSSD_LRS"
)

// Options configures the adapter. Zero values are production defaults.
type Options struct {
	Logger *slog.Logger
	// HTTPClient sends requests (default: 30s timeout).
	HTTPClient *http.Client
	// LoginURL, ManagementURL and PricesURL are the Entra ID, Resource
	// Manager and Retail Prices endpoints (defaults: Azure public cloud).
	// Tests point them at a mock.
	LoginURL, ManagementURL, PricesURL string
	Now                                func() time.Time
	// Attempts per request for transient failures (default 4).
	Attempts int
	// Backoff before the first retry, doubling (default 500ms).
	Backoff time.Duration
	// PollInterval between long-running operation polls when Azure sends
	// no Retry-After (default 2s); MaxPoll caps Retry-After (default 15s).
	PollInterval, MaxPoll time.Duration
	// CatalogTTL caches catalogs per credential (default 10m); prices are
	// cached for PriceTTL (default 24h).
	CatalogTTL time.Duration
	PriceTTL   time.Duration
	// RollbackTimeout bounds deleting the resources of a failed create
	// (default 3m).
	RollbackTimeout time.Duration
	// Concurrency bounds locations read at once (default 4).
	Concurrency int
	// GenerateKey makes the throwaway SSH key (tests use a fixed one).
	GenerateKey func() (ssh.PublicKey, error)
}

// Provider is the Azure adapter.
type Provider struct {
	opts Options
	c    *client
	log  *slog.Logger

	mu      sync.Mutex
	subs    map[string]string        // credential hash -> subscription ID
	catalog map[string]cachedCatalog // by credential hash
	prices  map[string]cachedPrices  // by location + disk SKU
}

var _ cloud.Provider = (*Provider)(nil)

// New returns the adapter.
func New(opts Options) *Provider {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if opts.LoginURL == "" {
		opts.LoginURL = "https://login.microsoftonline.com"
	}
	if opts.ManagementURL == "" {
		opts.ManagementURL = "https://management.azure.com"
	}
	if opts.PricesURL == "" {
		opts.PricesURL = "https://prices.azure.com"
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Attempts <= 0 {
		opts.Attempts = 4
	}
	if opts.Backoff <= 0 {
		opts.Backoff = 500 * time.Millisecond
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 2 * time.Second
	}
	if opts.MaxPoll <= 0 {
		opts.MaxPoll = 15 * time.Second
	}
	if opts.CatalogTTL <= 0 {
		opts.CatalogTTL = 10 * time.Minute
	}
	if opts.PriceTTL <= 0 {
		opts.PriceTTL = 24 * time.Hour
	}
	if opts.RollbackTimeout <= 0 {
		opts.RollbackTimeout = 3 * time.Minute
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 4
	}
	if opts.GenerateKey == nil {
		opts.GenerateKey = throwawayKey
	}
	return &Provider{opts: opts, log: opts.Logger,
		c: &client{http: opts.HTTPClient, ep: endpoints{login: opts.LoginURL, management: opts.ManagementURL, prices: opts.PricesURL},
			now: opts.Now, attempts: opts.Attempts, backoff: opts.Backoff, poll: opts.PollInterval, maxPoll: opts.MaxPoll,
			userAgent: "meridian-controller", tokens: map[string]cachedToken{}},
		subs: map[string]string{}, catalog: map[string]cachedCatalog{}, prices: map[string]cachedPrices{}}
}

func (p *Provider) Name() apiv1.CloudProvider { return apiv1.CloudAzure }

var (
	guidRe     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	tenantRe   = regexp.MustCompile(`^([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[a-z0-9][a-z0-9.-]{1,250}\.[a-z]{2,})$`)
	rgRe       = regexp.MustCompile(`^[A-Za-z0-9._()-]{0,89}[A-Za-z0-9_()-]$`)
	locationRe = regexp.MustCompile(`^[a-z][a-z0-9]{2,39}$`)
	vmSizeRe   = regexp.MustCompile(`^(Standard|Basic)_[A-Za-z0-9_-]{1,60}$`)
	nameRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,78}[A-Za-z0-9_]$|^[A-Za-z0-9]$`)
	tokenRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,54}$`)
	instanceRe = regexp.MustCompile(`^mrd-[a-z0-9-]{1,54}[a-z0-9]$`)
	hostRe     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
)

func parseCredential(cred cloud.Credential) (Credential, error) {
	var c Credential
	bad := func(why string) (Credential, error) {
		return c, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "azure credential %s: %s", cred.Ref, why))
	}
	if err := json.Unmarshal(cred.Data, &c); err != nil {
		return bad("not a JSON object with tenant_id, client_id, client_secret and resource_group")
	}
	switch {
	case !tenantRe.MatchString(c.TenantID):
		return bad("tenant_id missing or malformed (directory GUID or domain)")
	case !guidRe.MatchString(c.ClientID):
		return bad("client_id missing or malformed (application GUID)")
	case len(c.ClientSecret) < 8 || strings.ContainsAny(c.ClientSecret, "\r\n"):
		return bad("client_secret missing or malformed")
	case c.SubscriptionID != "" && !guidRe.MatchString(c.SubscriptionID):
		return bad("subscription_id is not a GUID")
	case !rgRe.MatchString(c.ResourceGroup):
		return bad("resource_group missing or not a resource group name")
	}
	for _, l := range c.Locations {
		if !locationRe.MatchString(l) {
			return bad(fmt.Sprintf("locations: %q is not a location name (for example westeurope)", l))
		}
	}
	for _, s := range c.VMSizes {
		if !vmSizeRe.MatchString(s) {
			return bad(fmt.Sprintf("vm_sizes: %q is not a VM size (for example Standard_D2s_v5)", s))
		}
	}
	if len(c.VMSizes) == 0 {
		c.VMSizes = DefaultVMSizes
	}
	switch c.DiskSKU {
	case "":
		c.DiskSKU = DiskPremium
	case DiskPremium, DiskStandardSSD:
	default:
		return bad("disk_sku must be Premium_LRS or StandardSSD_LRS")
	}
	if c.SSHPublicKey != "" {
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(c.SSHPublicKey)); err != nil {
			return bad("ssh_public_key is not an OpenSSH public key")
		}
	}
	c.SubscriptionID = strings.ToLower(c.SubscriptionID)
	return c, nil
}

func credKey(cred cloud.Credential) string {
	h := sha256.Sum256(cred.Data)
	return hex.EncodeToString(h[:])
}

// session parses the credential, signs in and resolves the subscription
// (cached per credential).
func (p *Provider) session(ctx context.Context, cred cloud.Credential) (*session, error) {
	c, err := parseCredential(cred)
	if err != nil {
		return nil, err
	}
	s := &session{ck: credKey(cred), cred: c, c: p.c}
	p.mu.Lock()
	sub, ok := p.subs[s.ck]
	p.mu.Unlock()
	if ok {
		s.sub = sub
		return s, nil
	}
	if c.SubscriptionID != "" {
		var out struct {
			ID    string `json:"subscriptionId"`
			State string `json:"state"`
		}
		_, err := s.do(ctx, http.MethodGet, "/subscriptions/"+c.SubscriptionID, url.Values{"api-version": {subscriptionsVersion}}, nil, &out)
		if statusOf(err) == http.StatusNotFound || codeOf(err) == "SubscriptionNotFound" {
			return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "azure: subscription %s not found or not visible to this service principal", c.SubscriptionID))
		}
		if err != nil {
			return nil, classify(err)
		}
		if !strings.EqualFold(out.State, "Enabled") {
			return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "azure: subscription %s is %s, not Enabled", c.SubscriptionID, out.State))
		}
		s.sub = c.SubscriptionID
	} else {
		var enabled []string
		err := s.list(ctx, "/subscriptions", url.Values{"api-version": {subscriptionsVersion}}, func(raw json.RawMessage) error {
			var v struct {
				ID    string `json:"subscriptionId"`
				State string `json:"state"`
			}
			if json.Unmarshal(raw, &v) == nil && guidRe.MatchString(v.ID) && strings.EqualFold(v.State, "Enabled") {
				enabled = append(enabled, strings.ToLower(v.ID))
			}
			return nil
		})
		if err != nil {
			return nil, classify(err)
		}
		sort.Strings(enabled)
		switch len(enabled) {
		case 1:
			s.sub = enabled[0]
		case 0:
			return nil, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "azure: the service principal sees no enabled subscription; grant it a role on one"))
		default:
			shown := enabled[:min(len(enabled), 5)]
			return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
				"azure: the service principal sees %d enabled subscriptions (%s); set subscription_id in the credential file", len(enabled), strings.Join(shown, ", ")))
		}
	}
	p.mu.Lock()
	p.subs[s.ck] = s.sub
	p.mu.Unlock()
	return s, nil
}

// ---- resource paths ----

func (s *session) rgPath() string {
	return "/subscriptions/" + s.sub + "/resourceGroups/" + url.PathEscape(s.cred.ResourceGroup)
}

// rgID is the resource group as it appears inside resource IDs.
func (s *session) rgID() string {
	return "/subscriptions/" + s.sub + "/resourceGroups/" + s.cred.ResourceGroup
}

const (
	vmType   = "/providers/Microsoft.Compute/virtualMachines/"
	nicType  = "/providers/Microsoft.Network/networkInterfaces/"
	pipType  = "/providers/Microsoft.Network/publicIPAddresses/"
	diskType = "/providers/Microsoft.Compute/disks/"
	depType  = "/providers/Microsoft.Resources/deployments/"
	extName  = "meridian-bootstrap"
)

// instanceName maps the engine token ("<cprv_…>-<index>[-g<gen>]") to the
// server's resource name: deployment and VM share it; the NIC, public IP
// and OS disk add -nic, -ip and -osdisk.
func instanceName(token string) (string, bool) {
	if !tokenRe.MatchString(token) {
		return "", false
	}
	n := "mrd-" + strings.ToLower(strings.ReplaceAll(token, "_", "-"))
	return n, instanceRe.MatchString(n)
}

// ---- Validate ----

// Permissions the adapter needs, by scope.
var (
	groupActions = []string{
		"Microsoft.Resources/deployments/read", "Microsoft.Resources/deployments/write",
		"Microsoft.Resources/deployments/delete", "Microsoft.Resources/deployments/cancel/action",
		"Microsoft.Compute/virtualMachines/read", "Microsoft.Compute/virtualMachines/write",
		"Microsoft.Compute/virtualMachines/delete", "Microsoft.Compute/virtualMachines/extensions/write",
		"Microsoft.Compute/disks/read", "Microsoft.Compute/disks/write", "Microsoft.Compute/disks/delete",
		"Microsoft.Network/networkInterfaces/read", "Microsoft.Network/networkInterfaces/write",
		"Microsoft.Network/networkInterfaces/delete", "Microsoft.Network/networkInterfaces/join/action",
	}
	publicIPActions = []string{
		"Microsoft.Network/publicIPAddresses/read", "Microsoft.Network/publicIPAddresses/write",
		"Microsoft.Network/publicIPAddresses/delete", "Microsoft.Network/publicIPAddresses/join/action",
	}
	subscriptionActions = []string{
		"Microsoft.Compute/skus/read", "Microsoft.Compute/images/read",
		"Microsoft.Compute/locations/publishers/artifacttypes/offers/skus/versions/read",
		"Microsoft.Network/virtualNetworks/read",
	}
	joinSubnet = "Microsoft.Network/virtualNetworks/subnets/join/action"
)

type permission struct {
	Actions    []string `json:"actions"`
	NotActions []string `json:"notActions"`
}

// globMatch matches Azure action patterns ('*' wildcards), ignoring case.
func globMatch(pattern, action string) bool {
	pattern, action = strings.ToLower(pattern), strings.ToLower(action)
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == action
	}
	if !strings.HasPrefix(action, parts[0]) {
		return false
	}
	action = action[len(parts[0]):]
	for i, part := range parts[1:] {
		if i == len(parts)-2 {
			return strings.HasSuffix(action, part)
		}
		j := strings.Index(action, part)
		if j < 0 {
			return false
		}
		action = action[j+len(part):]
	}
	return true
}

func allowed(perms []permission, action string) bool {
	for _, p := range perms {
		ok := false
		for _, a := range p.Actions {
			ok = ok || globMatch(a, action)
		}
		for _, n := range p.NotActions {
			if globMatch(n, action) {
				ok = false
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func (s *session) permissions(ctx context.Context, scope string) ([]permission, error) {
	var out []permission
	err := s.list(ctx, scope+"/providers/Microsoft.Authorization/permissions", url.Values{"api-version": {permissionsVersion}}, func(raw json.RawMessage) error {
		var p permission
		if err := json.Unmarshal(raw, &p); err == nil {
			out = append(out, p)
		}
		return nil
	})
	return out, err
}

// Validate signs in, resolves the subscription, checks the resource group
// exists and reads the caller's effective permissions on the resource
// group, the subscription and the resource groups of visible virtual
// networks (Microsoft.Authorization/permissions). Nothing is created.
func (p *Provider) Validate(ctx context.Context, cred cloud.Credential) (cloud.Access, error) {
	// Resolve the subscription again: its state may have changed.
	p.mu.Lock()
	delete(p.subs, credKey(cred))
	p.mu.Unlock()
	s, err := p.session(ctx, cred)
	if err != nil {
		return cloud.Access{}, err
	}
	var rg struct {
		Location string `json:"location"`
	}
	_, err = s.do(ctx, http.MethodGet, s.rgPath(), url.Values{"api-version": {resourcesVersion}}, nil, &rg)
	if statusOf(err) == http.StatusNotFound {
		return cloud.Access{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"azure: resource group %s not found in subscription %s; create it or fix resource_group", s.cred.ResourceGroup, s.sub))
	}
	if err != nil {
		return cloud.Access{}, classify(err)
	}
	acc := cloud.Access{ProviderAccount: s.sub}
	need := append([]string{}, groupActions...)
	if s.cred.publicIP() {
		need = append(need, publicIPActions...)
	}
	perms, err := s.permissions(ctx, s.rgPath())
	if err != nil {
		return cloud.Access{}, classify(err)
	}
	for _, a := range need {
		if !allowed(perms, a) {
			acc.Missing = append(acc.Missing, a+" on resource group "+s.cred.ResourceGroup)
		}
	}
	subPerms, err := s.permissions(ctx, "/subscriptions/"+s.sub)
	if err != nil {
		return cloud.Access{}, classify(err)
	}
	for _, a := range subscriptionActions {
		if !allowed(subPerms, a) {
			acc.Missing = append(acc.Missing, a+" on subscription")
		}
	}
	// Joining a subnet is checked where the virtual networks live.
	if allowed(subPerms, "Microsoft.Network/virtualNetworks/read") {
		vnets, err := s.vnets(ctx)
		if err != nil {
			return cloud.Access{}, classify(err)
		}
		groups := map[string]bool{}
		for _, v := range vnets {
			groups[strings.ToLower(v.group)] = true
		}
		join := allowed(subPerms, joinSubnet)
		names := make([]string, 0, len(groups))
		for g := range groups {
			names = append(names, g)
		}
		sort.Strings(names)
		for i, g := range names {
			if join || i == 20 {
				break
			}
			gp, err := s.permissions(ctx, "/subscriptions/"+s.sub+"/resourceGroups/"+url.PathEscape(g))
			if err != nil {
				return cloud.Access{}, classify(err)
			}
			join = allowed(gp, joinSubnet)
		}
		if len(names) > 0 && !join {
			acc.Missing = append(acc.Missing, joinSubnet+" on any virtual network")
		}
	}
	return acc, nil
}

// ---- catalog references ----

// sizeRef is a catalog size ID: "<VM size>@<location>" for Linux prices,
// with ".windows" appended for license-included Windows prices.
type sizeRef struct {
	Size, Location, OS string
}

func (s sizeRef) id() string {
	id := s.Size + "@" + s.Location
	if s.OS == "windows" {
		id += ".windows"
	}
	return id
}

func parseSize(id string) (sizeRef, bool) {
	sz, rest, ok := strings.Cut(id, "@")
	if !ok || !vmSizeRe.MatchString(sz) {
		return sizeRef{}, false
	}
	os := "linux"
	if r, ok := strings.CutSuffix(rest, ".windows"); ok {
		rest, os = r, "windows"
	}
	if !locationRe.MatchString(rest) {
		return sizeRef{}, false
	}
	return sizeRef{Size: sz, Location: rest, OS: os}, true
}

// imageRef is a catalog image ID: a marketplace URN
// "<publisher>:<offer>:<sku>:<version>" or "image:<resource group>:<name>"
// for a managed image tagged meridian-image.
type imageRef struct {
	Publisher, Offer, SKU, Version string
	Group, Name                    string // managed image
}

var urnPartRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func parseImage(id string) (imageRef, bool) {
	parts := strings.Split(id, ":")
	switch {
	case len(parts) == 3 && parts[0] == "image" && rgRe.MatchString(parts[1]) && nameRe.MatchString(parts[2]):
		return imageRef{Group: parts[1], Name: parts[2]}, true
	case len(parts) == 4:
		for _, x := range parts {
			if !urnPartRe.MatchString(x) {
				return imageRef{}, false
			}
		}
		return imageRef{Publisher: parts[0], Offer: parts[1], SKU: parts[2], Version: parts[3]}, true
	}
	return imageRef{}, false
}

func (r imageRef) managed() bool { return r.Name != "" }

// networkRef is a catalog network ID: "<resource group>:<vnet>:<subnet>".
type networkRef struct {
	Group, VNet, Subnet string
}

func parseNetwork(id string) (networkRef, bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 3 || !rgRe.MatchString(parts[0]) || !nameRe.MatchString(parts[1]) || !nameRe.MatchString(parts[2]) {
		return networkRef{}, false
	}
	return networkRef{Group: parts[0], VNet: parts[1], Subnet: parts[2]}, true
}

func (n networkRef) id() string { return n.Group + ":" + n.VNet + ":" + n.Subnet }

func (s *session) subnetID(n networkRef) string {
	return "/subscriptions/" + s.sub + "/resourceGroups/" + n.Group + "/providers/Microsoft.Network/virtualNetworks/" + n.VNet + "/subnets/" + n.Subnet
}

func invalid(field, format string, a ...any) error {
	return cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, format, a...).WithField(field))
}

// ---- Create ----

// imageInfo is what Create needs to know about an image.
type imageInfo struct {
	os, arch string
	minGiB   int
	ref      map[string]any // ARM imageReference
}

// image resolves a catalog image in location: the marketplace version
// ("latest" = newest) or the managed image.
func (s *session) image(ctx context.Context, location string, r imageRef) (imageInfo, error) {
	if r.managed() {
		var im struct {
			ID         string `json:"id"`
			Location   string `json:"location"`
			Tags       map[string]string
			Properties struct {
				StorageProfile struct {
					OSDisk struct {
						OSType     string `json:"osType"`
						DiskSizeGB int    `json:"diskSizeGB"`
					} `json:"osDisk"`
				} `json:"storageProfile"`
			} `json:"properties"`
		}
		_, err := s.do(ctx, http.MethodGet, "/subscriptions/"+s.sub+"/resourceGroups/"+url.PathEscape(r.Group)+"/providers/Microsoft.Compute/images/"+url.PathEscape(r.Name),
			url.Values{"api-version": {computeVersion}}, nil, &im)
		if statusOf(err) == http.StatusNotFound {
			return imageInfo{}, invalid("image", "azure: image %s not found in resource group %s", r.Name, r.Group)
		}
		if err != nil {
			return imageInfo{}, classify(err)
		}
		if !strings.EqualFold(im.Location, location) {
			return imageInfo{}, invalid("image", "azure: image %s is in %s, not %s", r.Name, im.Location, location)
		}
		return imageInfo{os: strings.ToLower(im.Properties.StorageProfile.OSDisk.OSType), arch: managedArch(im.Tags),
			minGiB: max(im.Properties.StorageProfile.OSDisk.DiskSizeGB, diskMinGiB), ref: map[string]any{"id": im.ID}}, nil
	}
	base := "/subscriptions/" + s.sub + "/providers/Microsoft.Compute/locations/" + location + "/publishers/" + url.PathEscape(r.Publisher) +
		"/artifacttypes/vmimage/offers/" + url.PathEscape(r.Offer) + "/skus/" + url.PathEscape(r.SKU) + "/versions"
	version := r.Version
	if strings.EqualFold(version, "latest") {
		v, err := s.latestVersion(ctx, base)
		if err != nil {
			return imageInfo{}, classify(err)
		}
		if v == "" {
			return imageInfo{}, invalid("image", "azure: image %s:%s:%s is not offered in %s", r.Publisher, r.Offer, r.SKU, location)
		}
		version = v
	}
	var v struct {
		Properties struct {
			OSDiskImage struct {
				OS     string `json:"operatingSystem"`
				SizeGB int    `json:"sizeInGb"`
			} `json:"osDiskImage"`
			Architecture string `json:"architecture"`
		} `json:"properties"`
	}
	_, err := s.do(ctx, http.MethodGet, base+"/"+url.PathEscape(version), url.Values{"api-version": {computeVersion}}, nil, &v)
	if statusOf(err) == http.StatusNotFound {
		return imageInfo{}, invalid("image", "azure: image %s:%s:%s:%s is not offered in %s", r.Publisher, r.Offer, r.SKU, r.Version, location)
	}
	if err != nil {
		return imageInfo{}, classify(err)
	}
	return imageInfo{os: strings.ToLower(v.Properties.OSDiskImage.OS), arch: armArch(v.Properties.Architecture),
		minGiB: max(v.Properties.OSDiskImage.SizeGB, diskMinGiB),
		ref:    map[string]any{"publisher": r.Publisher, "offer": r.Offer, "sku": r.SKU, "version": r.Version}}, nil
}

// latestVersion returns the newest version name under a marketplace SKU
// ("" when the SKU is not offered there).
func (s *session) latestVersion(ctx context.Context, base string) (string, error) {
	var vs []struct {
		Name string `json:"name"`
	}
	_, err := s.do(ctx, http.MethodGet, base, url.Values{"api-version": {computeVersion}, "$top": {"1"}, "$orderby": {"name desc"}}, nil, &vs)
	if statusOf(err) == http.StatusNotFound {
		return "", nil
	}
	if err != nil || len(vs) == 0 {
		return "", err
	}
	return vs[0].Name, nil
}

func armArch(a string) string {
	if strings.EqualFold(a, "Arm64") {
		return "arm64"
	}
	return "amd64"
}

// managedArch reads the meridian-image tag ("arm64" marks Arm images;
// managed images do not record their architecture).
func managedArch(tags map[string]string) string {
	for k, v := range tags {
		if strings.EqualFold(k, ImageTag) && strings.EqualFold(v, "arm64") {
			return "arm64"
		}
	}
	return "amd64"
}

// deployment is the subset of a deployment resource the adapter reads.
type deployment struct {
	Tags       map[string]string `json:"tags"`
	Properties struct {
		ProvisioningState string       `json:"provisioningState"`
		Error             armErrorBody `json:"error"`
	} `json:"properties"`
}

func (s *session) getDeployment(ctx context.Context, name string) (*deployment, error) {
	var d deployment
	_, err := s.do(ctx, http.MethodGet, s.rgPath()+depType+name, url.Values{"api-version": {resourcesVersion}}, nil, &d)
	if statusOf(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func deploymentState(d *deployment) string { return strings.ToLower(d.Properties.ProvisioningState) }

func deploymentDone(state string) bool {
	return state == "succeeded" || state == "failed" || state == "canceled"
}

// Create starts the server's deployment. The deployment and every resource
// are named after req.Token, so a retry finds what an earlier call
// started: a running or finished deployment is returned as is, a failed
// one is rolled back (its resources deleted) and deployed again.
// Synchronous rejections (template validation, quota preflight) roll back
// too. The instance is returned pending; Get follows the deployment.
func (p *Provider) Create(ctx context.Context, cred cloud.Credential, req cloud.CreateRequest) (cloud.Instance, error) {
	s, err := p.session(ctx, cred)
	if err != nil {
		return cloud.Instance{}, err
	}
	size, sizeOK := parseSize(req.Size)
	img, imgOK := parseImage(req.Image)
	nw, nwOK := parseNetwork(req.Network)
	name, nameOK := instanceName(req.Token)
	switch {
	case !locationRe.MatchString(req.Region):
		return cloud.Instance{}, invalid("region", "azure: %q is not a location", req.Region)
	case !sizeOK || size.Location != req.Region:
		return cloud.Instance{}, invalid("size", "azure: size %q is not offered in %s", req.Size, req.Region)
	case !imgOK:
		return cloud.Instance{}, invalid("image", "azure: %q is not an image reference", req.Image)
	case !nwOK:
		return cloud.Instance{}, invalid("network", "azure: %q is not a <resource group>:<vnet>:<subnet> reference", req.Network)
	case !nameOK:
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "azure: idempotency token has an unexpected format"))
	case req.DiskGiB > diskMaxGiB:
		return cloud.Instance{}, invalid("disk_gib", "azure: OS disks hold at most %d GiB", diskMaxGiB)
	}
	d, err := s.getDeployment(ctx, name)
	if err != nil {
		return cloud.Instance{}, classify(err)
	}
	if d != nil {
		if d.Tags["meridian-token"] != req.Token {
			return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "azure: deployment %s exists and was not made for this server", name))
		}
		switch st := deploymentState(d); st {
		case "failed", "canceled":
			code, _ := d.Properties.Error.cause()
			p.log.Info("azure deployment failed earlier; rolling back before redeploying", "deployment", name, "code", code)
			if err := p.rollback(ctx, s, name); err != nil {
				return cloud.Instance{}, err
			}
		default:
			return cloud.Instance{ID: name, State: cloud.InstancePending}, nil
		}
	}
	im, err := s.image(ctx, req.Region, img)
	if err != nil {
		return cloud.Instance{}, err
	}
	if im.os != size.OS {
		return cloud.Instance{}, invalid("size", "azure: size %q is priced for %s but image %s runs %s", req.Size, size.OS, req.Image, im.os)
	}
	if req.DiskGiB < im.minGiB {
		return cloud.Instance{}, invalid("disk_gib", "azure: image %s needs an OS disk of at least %d GiB", req.Image, im.minGiB)
	}
	if err := s.checkSubnet(ctx, nw, req.Region); err != nil {
		return cloud.Instance{}, err
	}
	var script string
	if size.OS == "windows" {
		script, err = cloud.WindowsScript(req.Bootstrap)
	} else {
		script, err = cloud.LinuxUserData(req.Bootstrap)
	}
	if err != nil {
		return cloud.Instance{}, err
	}
	if len(script) > 48<<10 {
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInvalidArgument, "azure: bootstrap script exceeds the 64 KiB custom data limit"))
	}
	body, err := p.deploymentBody(s, name, req, size, im, nw, script)
	if err != nil {
		return cloud.Instance{}, err
	}
	_, err = s.do(ctx, http.MethodPut, s.rgPath()+depType+name, url.Values{"api-version": {resourcesVersion}}, body, nil)
	if codeOf(err) == "DeploymentActive" {
		// A lost answer to an earlier PUT: that deployment is running.
		err = nil
	}
	if err != nil {
		if ctx.Err() == nil && statusOf(err) != 0 && !retryable(err) {
			// Rejected before anything was created, or preflight failed
			// after a partial start: remove whatever exists.
			if rerr := p.rollback(ctx, s, name); rerr != nil {
				p.log.Warn("azure rollback after rejected deployment", "deployment", name, "err", rerr)
			}
		}
		return cloud.Instance{}, classify(err)
	}
	return cloud.Instance{ID: name, State: cloud.InstancePending}, nil
}

// checkSubnet confirms the subnet exists in a virtual network in location.
func (s *session) checkSubnet(ctx context.Context, n networkRef, location string) error {
	var v struct {
		Location   string `json:"location"`
		Properties struct {
			Subnets []struct {
				Name string `json:"name"`
			} `json:"subnets"`
		} `json:"properties"`
	}
	_, err := s.do(ctx, http.MethodGet, "/subscriptions/"+s.sub+"/resourceGroups/"+url.PathEscape(n.Group)+"/providers/Microsoft.Network/virtualNetworks/"+url.PathEscape(n.VNet),
		url.Values{"api-version": {networkVersion}}, nil, &v)
	if statusOf(err) == http.StatusNotFound {
		return invalid("network", "azure: virtual network %s not found in resource group %s", n.VNet, n.Group)
	}
	if err != nil {
		return classify(err)
	}
	if !strings.EqualFold(v.Location, location) {
		return invalid("network", "azure: virtual network %s is in %s, not %s", n.VNet, v.Location, location)
	}
	for _, sn := range v.Properties.Subnets {
		if strings.EqualFold(sn.Name, n.Subnet) {
			return nil
		}
	}
	return invalid("network", "azure: subnet %s not found in virtual network %s", n.Subnet, n.VNet)
}

// windowsCommand runs the custom data script once (Azure writes custom
// data to C:\AzureData\CustomData.bin but does not run it on Windows) and
// deletes the file, so the token is not left on disk. It contains no
// secret.
const windowsCommand = `powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -Command "$p = 'C:\AzureData\CustomData.bin'; $s = [IO.File]::ReadAllText($p); Remove-Item -LiteralPath $p -Force; & ([scriptblock]::Create($s))"`

// computerName is the guest host name: the node name when it is a valid
// host name (Linux), else derived from the resource name (Windows allows
// 15 characters).
func computerName(name, nodeName, os string) string {
	if os == "windows" {
		h := sha256.Sum256([]byte(name))
		return "mrd" + hex.EncodeToString(h[:])[:12]
	}
	n := strings.ToLower(nodeName)
	if len(n) > 0 && len(n) <= 63 && hostRe.MatchString(n) {
		return n
	}
	return name
}

// deploymentBody renders the deployment: an incremental template with the
// public IP, NIC, VM (OS disk, NIC and IP deleted with it) and, on
// Windows, the script extension. Custom data and the generated Windows
// password are secureString parameters, which Resource Manager never
// returns.
func (p *Provider) deploymentBody(s *session, name string, req cloud.CreateRequest, size sizeRef, im imageInfo, nw networkRef, script string) (map[string]any, error) {
	tags := map[string]string{"meridian-token": req.Token}
	for k, v := range req.Tags {
		tags[k] = v
	}
	nicID := s.rgID() + nicType + name + "-nic"
	pipID := s.rgID() + pipType + name + "-ip"
	ipConfig := map[string]any{"subnet": map[string]any{"id": s.subnetID(nw)}, "privateIPAllocationMethod": "Dynamic"}
	var resources []any
	nicDeps := []string{}
	if s.cred.publicIP() {
		resources = append(resources, map[string]any{
			"type": "Microsoft.Network/publicIPAddresses", "apiVersion": networkVersion, "name": name + "-ip",
			"location": req.Region, "tags": tags, "sku": map[string]any{"name": "Standard", "tier": "Regional"},
			"properties": map[string]any{"publicIPAllocationMethod": "Static", "publicIPAddressVersion": "IPv4"},
		})
		ipConfig["publicIPAddress"] = map[string]any{"id": pipID}
		nicDeps = append(nicDeps, pipID)
	}
	resources = append(resources, map[string]any{
		"type": "Microsoft.Network/networkInterfaces", "apiVersion": networkVersion, "name": name + "-nic",
		"location": req.Region, "tags": tags, "dependsOn": nicDeps,
		"properties": map[string]any{"ipConfigurations": []any{map[string]any{"name": "ipconfig1", "properties": ipConfig}}},
	})
	osProfile := map[string]any{
		"computerName": computerName(name, req.Name, size.OS), "adminUsername": AdminUsername,
		"customData": "[base64(parameters('customData'))]",
	}
	params := map[string]any{"customData": map[string]any{"value": script}}
	paramDefs := map[string]any{"customData": map[string]any{"type": "secureString"}}
	if size.OS == "windows" {
		pw, err := randomPassword()
		if err != nil {
			return nil, err
		}
		osProfile["adminPassword"] = "[parameters('adminPassword')]"
		osProfile["windowsConfiguration"] = map[string]any{"provisionVMAgent": true, "enableAutomaticUpdates": true}
		params["adminPassword"] = map[string]any{"value": pw}
		paramDefs["adminPassword"] = map[string]any{"type": "secureString"}
	} else {
		key := strings.TrimSpace(s.cred.SSHPublicKey)
		if key == "" {
			k, err := p.opts.GenerateKey()
			if err != nil {
				return nil, err
			}
			key = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
		}
		osProfile["linuxConfiguration"] = map[string]any{"disablePasswordAuthentication": true,
			"ssh": map[string]any{"publicKeys": []any{map[string]any{"path": "/home/" + AdminUsername + "/.ssh/authorized_keys", "keyData": key}}}}
	}
	resources = append(resources, map[string]any{
		"type": "Microsoft.Compute/virtualMachines", "apiVersion": computeVersion, "name": name,
		"location": req.Region, "tags": tags, "dependsOn": []string{nicID},
		"properties": map[string]any{
			"hardwareProfile": map[string]any{"vmSize": size.Size},
			"storageProfile": map[string]any{
				"imageReference": im.ref,
				"osDisk": map[string]any{"name": name + "-osdisk", "createOption": "FromImage", "diskSizeGB": req.DiskGiB,
					"caching": "ReadWrite", "deleteOption": "Delete", "managedDisk": map[string]any{"storageAccountType": s.cred.DiskSKU}},
			},
			"osProfile": osProfile,
			"networkProfile": map[string]any{"networkInterfaces": []any{map[string]any{"id": nicID,
				"properties": map[string]any{"primary": true, "deleteOption": "Delete"}}}},
		},
	})
	if size.OS == "windows" {
		resources = append(resources, map[string]any{
			"type": "Microsoft.Compute/virtualMachines/extensions", "apiVersion": computeVersion, "name": name + "/" + extName,
			"location": req.Region, "tags": tags, "dependsOn": []string{s.rgID() + vmType + name},
			"properties": map[string]any{"publisher": "Microsoft.Compute", "type": "CustomScriptExtension",
				"typeHandlerVersion": "1.10", "autoUpgradeMinorVersion": true,
				"protectedSettings": map[string]any{"commandToExecute": windowsCommand}},
		})
	}
	return map[string]any{
		"tags": tags,
		"properties": map[string]any{
			"mode": "Incremental",
			"template": map[string]any{
				"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
				"contentVersion": "1.0.0.0", "parameters": paramDefs, "resources": resources,
			},
			"parameters": params,
		},
	}, nil
}

// throwawayKey makes an RSA key whose private half is discarded, so Linux
// servers accept no SSH sign-in unless ssh_public_key is configured.
func throwawayKey() (ssh.PublicKey, error) {
	k, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		return nil, err
	}
	return ssh.NewPublicKey(&k.PublicKey)
}

// randomPassword makes a Windows administrator password that is never
// stored or shown (reset it in Azure to sign in).
func randomPassword() (string, error) {
	const (
		lower = "abcdefghijkmnopqrstuvwxyz"
		upper = "ABCDEFGHJKLMNPQRSTUVWXYZ"
		digit = "23456789"
		sym   = "!#%+-=@^_~"
	)
	pick := func(set string) (byte, error) {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
		if err != nil {
			return 0, err
		}
		return set[n.Int64()], nil
	}
	all := lower + upper + digit + sym
	out := make([]byte, 0, 28)
	for _, set := range []string{lower, upper, digit, sym} {
		b, err := pick(set)
		if err != nil {
			return "", err
		}
		out = append(out, b)
	}
	for len(out) < 28 {
		b, err := pick(all)
		if err != nil {
			return "", err
		}
		out = append(out, b)
	}
	return string(out), nil
}

// ---- Find / Get / Delete ----

// Find returns the server created with token: its deployment, or the VM
// when the deployment record was removed; nil if neither exists.
func (p *Provider) Find(ctx context.Context, cred cloud.Credential, region, token string) (*cloud.Instance, error) {
	s, err := p.session(ctx, cred)
	if err != nil {
		return nil, err
	}
	if !locationRe.MatchString(region) {
		return nil, invalid("region", "azure: %q is not a location", region)
	}
	name, ok := instanceName(token)
	if !ok {
		return nil, nil
	}
	d, err := s.getDeployment(ctx, name)
	if err != nil {
		return nil, classify(err)
	}
	if d != nil && d.Tags["meridian-token"] != token {
		return nil, nil
	}
	inst, err := p.state(ctx, s, name, d)
	return inst, classify(err)
}

// Get returns the server's state: pending while its deployment runs,
// failed when the deployment failed or was canceled, then the VM's state;
// nil once neither exists.
func (p *Provider) Get(ctx context.Context, cred cloud.Credential, region, id string) (*cloud.Instance, error) {
	s, err := p.session(ctx, cred)
	if err != nil {
		return nil, err
	}
	if !locationRe.MatchString(region) || !instanceRe.MatchString(id) {
		return nil, invalid("instance_id", "azure: %q in %q is not a Meridian server", id, region)
	}
	d, err := s.getDeployment(ctx, id)
	if err != nil {
		return nil, classify(err)
	}
	inst, err := p.state(ctx, s, id, d)
	return inst, classify(err)
}

func (p *Provider) state(ctx context.Context, s *session, name string, d *deployment) (*cloud.Instance, error) {
	if d != nil {
		switch st := deploymentState(d); st {
		case "failed", "canceled":
			code, msg := d.Properties.Error.cause()
			p.log.Info("azure deployment did not complete", "deployment", name, "state", st, "code", code, "message", trim(msg))
			return &cloud.Instance{ID: name, State: cloud.InstanceFailed}, nil
		case "succeeded":
		default:
			return &cloud.Instance{ID: name, State: cloud.InstancePending}, nil
		}
	}
	var vm struct {
		Properties struct {
			ProvisioningState string `json:"provisioningState"`
			InstanceView      struct {
				Statuses []struct {
					Code string `json:"code"`
				} `json:"statuses"`
			} `json:"instanceView"`
		} `json:"properties"`
	}
	_, err := s.do(ctx, http.MethodGet, s.rgPath()+vmType+name, url.Values{"api-version": {computeVersion}, "$expand": {"instanceView"}}, nil, &vm)
	if statusOf(err) == http.StatusNotFound {
		if d != nil {
			// Deployed, then the VM was deleted outside Meridian.
			return &cloud.Instance{ID: name, State: cloud.InstanceTerminated}, nil
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	inst := &cloud.Instance{ID: name, State: cloud.InstancePending}
	switch strings.ToLower(vm.Properties.ProvisioningState) {
	case "failed":
		inst.State = cloud.InstanceFailed
		return inst, nil
	case "deleting":
		inst.State = cloud.InstanceTerminated
		return inst, nil
	}
	for _, st := range vm.Properties.InstanceView.Statuses {
		switch strings.ToLower(st.Code) {
		case "powerstate/running":
			inst.State = cloud.InstanceRunning
		case "powerstate/stopped", "powerstate/stopping", "powerstate/deallocated", "powerstate/deallocating":
			inst.State = cloud.InstanceTerminated
		}
	}
	if inst.State == cloud.InstanceRunning {
		inst.Address = s.address(ctx, name)
	}
	return inst, nil
}

// address reads the public IP, else the private one (best effort).
func (s *session) address(ctx context.Context, name string) string {
	if s.cred.publicIP() {
		var pip struct {
			Properties struct {
				IPAddress string `json:"ipAddress"`
			} `json:"properties"`
		}
		if _, err := s.do(ctx, http.MethodGet, s.rgPath()+pipType+name+"-ip", url.Values{"api-version": {networkVersion}}, nil, &pip); err == nil && pip.Properties.IPAddress != "" {
			return pip.Properties.IPAddress
		}
	}
	var nic struct {
		Properties struct {
			IPConfigurations []struct {
				Properties struct {
					PrivateIPAddress string `json:"privateIPAddress"`
				} `json:"properties"`
			} `json:"ipConfigurations"`
		} `json:"properties"`
	}
	if _, err := s.do(ctx, http.MethodGet, s.rgPath()+nicType+name+"-nic", url.Values{"api-version": {networkVersion}}, nil, &nic); err == nil && len(nic.Properties.IPConfigurations) > 0 {
		return nic.Properties.IPConfigurations[0].Properties.PrivateIPAddress
	}
	return ""
}

// Delete cancels the server's deployment if it is still running, then
// deletes the VM, NIC, public IP, OS disk and the deployment record,
// waiting for each asynchronous delete. Missing resources count as
// deleted, so a partial create is removed too.
func (p *Provider) Delete(ctx context.Context, cred cloud.Credential, region, id string) error {
	s, err := p.session(ctx, cred)
	if err != nil {
		return err
	}
	if !locationRe.MatchString(region) || !instanceRe.MatchString(id) {
		return invalid("instance_id", "azure: %q in %q is not a Meridian server", id, region)
	}
	return classify(p.remove(ctx, s, id))
}

// rollback removes a failed create's resources with its own deadline, so
// it finishes even when the caller's call timeout is nearly spent.
func (p *Provider) rollback(ctx context.Context, s *session, name string) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.opts.RollbackTimeout)
	defer cancel()
	if err := p.remove(rctx, s, name); err != nil {
		// Not permanent: the engine retries, and the next attempt rolls
		// back again before deploying.
		return apiv1.Errorf(apiv1.CodeUnavailable, "azure: removing the partial server %s failed: %s", name, errorText(classify(err)))
	}
	return nil
}

func errorText(err error) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return err.Error()
}

func (p *Provider) remove(ctx context.Context, s *session, name string) error {
	q := url.Values{"api-version": {resourcesVersion}}
	d, err := s.getDeployment(ctx, name)
	if err != nil {
		return err
	}
	if d != nil && !deploymentDone(deploymentState(d)) {
		if _, err := s.do(ctx, http.MethodPost, s.rgPath()+depType+name+"/cancel", q, nil, nil); err != nil && statusOf(err) != http.StatusConflict && statusOf(err) != http.StatusNotFound {
			return err
		}
		// Resources the deployment is creating right now must exist before
		// they can be deleted: wait for it to stop.
		for {
			if d, err = s.getDeployment(ctx, name); err != nil {
				return err
			}
			if d == nil || deploymentDone(deploymentState(d)) {
				break
			}
			if err := s.c.sleep(ctx, s.c.poll); err != nil {
				return err
			}
		}
	}
	paths := []struct{ path, version string }{
		{s.rgPath() + vmType + name, computeVersion},
		{s.rgPath() + nicType + name + "-nic", networkVersion},
		{s.rgPath() + pipType + name + "-ip", networkVersion},
		{s.rgPath() + diskType + name + "-osdisk", computeVersion},
		{s.rgPath() + depType + name, resourcesVersion},
	}
	for _, x := range paths {
		r, err := s.do(ctx, http.MethodDelete, x.path, url.Values{"api-version": {x.version}}, nil, nil)
		if statusOf(err) == http.StatusNotFound {
			continue
		}
		if err != nil {
			return err
		}
		if err := s.wait(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

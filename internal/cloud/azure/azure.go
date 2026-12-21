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
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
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
	// the subscription). Deprecated: the engine strips it before calling
	// the adapter (allowed_regions is the limit); only direct adapter use
	// sets it.
	Locations []string `json:"locations,omitempty"`
	// VMSizes is an optional allow-list of VM sizes (exact names). Empty:
	// the catalog lists every size of the location (catalog v2); the
	// legacy single-response catalog then offers DefaultVMSizes. Deprecated
	// (ST2 gap): the engine strips it before calling the adapter and moves
	// it to the account's allowed_sizes.
	VMSizes []string `json:"vm_sizes,omitempty"`
	// DiskSKU is the OS disk type: Premium_LRS (default), StandardSSD_LRS
	// or Standard_LRS (Standard HDD). Set in the console credential form
	// (Cloud > Accounts), like VMSizes and PublicIP.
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

// legacySizes are the sizes the v1 Catalog offers: the allow-list, else
// DefaultVMSizes.
func (c Credential) legacySizes() []string {
	if len(c.VMSizes) > 0 {
		return c.VMSizes
	}
	return DefaultVMSizes
}

// allowsSize reports whether the vm_sizes allow-list (empty: all) holds
// size.
func (c Credential) allowsSize(size string) bool {
	if len(c.VMSizes) == 0 {
		return true
	}
	for _, s := range c.VMSizes {
		if strings.EqualFold(s, size) {
			return true
		}
	}
	return false
}

// allowsLocation reports whether the locations limit (empty: all) holds
// location.
func (c Credential) allowsLocation(location string) bool {
	return len(c.Locations) == 0 || slices.Contains(c.Locations, location)
}

// DefaultVMSizes are the sizes the legacy single-response catalog (v1
// Catalog) offers when the credential file names none. Catalog v2 lists
// every size and does not use them.
var DefaultVMSizes = []string{
	"Standard_B2s", "Standard_B2ms", "Standard_B4ms",
	"Standard_D2s_v5", "Standard_D4s_v5", "Standard_D8s_v5",
	"Standard_D2as_v5", "Standard_D4as_v5",
	"Standard_D2ps_v5", "Standard_D4ps_v5", "Standard_D8ps_v5",
	"Standard_F2s_v2", "Standard_F4s_v2",
}

// AdminUsername is the local administrator of created servers (never
// "eridian": the Linux package's service account has that name).
const AdminUsername = "eridianadmin"

// Disk SKUs.
const (
	DiskPremium     = "Premium_LRS"
	DiskStandardSSD = "StandardSSD_LRS"
	DiskStandardHDD = "Standard_LRS"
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
	// Concurrency bounds locations read at once by the v1 catalog
	// (default 4); ImageConcurrency the image listing requests of one
	// location (default 8).
	Concurrency      int
	ImageConcurrency int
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
	if opts.ImageConcurrency <= 0 {
		opts.ImageConcurrency = 8
	}
	if opts.GenerateKey == nil {
		opts.GenerateKey = throwawayKey
	}
	return &Provider{opts: opts, log: opts.Logger,
		c: &client{http: opts.HTTPClient, ep: endpoints{login: opts.LoginURL, management: opts.ManagementURL, prices: opts.PricesURL},
			now: opts.Now, attempts: opts.Attempts, backoff: opts.Backoff, poll: opts.PollInterval, maxPoll: opts.MaxPoll,
			userAgent: "eridian-controller", tokens: map[string]cachedToken{}},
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
	bad := func(field, why string) (Credential, error) {
		return c, cloud.CredentialError(apiv1.CloudAzure, cred.Ref, field, why)
	}
	if err := json.Unmarshal(cred.Data, &c); err != nil {
		return bad("", "not a JSON object with tenant_id, client_id, client_secret and resource_group")
	}
	// Domains are case-insensitive (Contoso.onmicrosoft.com); GUIDs too.
	c.TenantID = strings.ToLower(strings.TrimSpace(c.TenantID))
	switch {
	case !tenantRe.MatchString(c.TenantID):
		return bad("tenant_id", "tenant_id missing or malformed (directory GUID or domain)")
	case !guidRe.MatchString(c.ClientID):
		return bad("client_id", "client_id missing or malformed (application GUID)")
	case len(c.ClientSecret) < 8 || strings.ContainsAny(c.ClientSecret, "\r\n"):
		return bad("client_secret", "client_secret missing or malformed")
	case c.SubscriptionID != "" && !guidRe.MatchString(c.SubscriptionID):
		return bad("subscription_id", "subscription_id is not a GUID")
	case !rgRe.MatchString(c.ResourceGroup):
		return bad("resource_group", "resource_group missing or not a resource group name")
	}
	for _, l := range c.Locations {
		if !locationRe.MatchString(l) {
			return bad("locations", fmt.Sprintf("locations: %q is not an Azure location name (lowercase letters and digits, no spaces or hyphens, for example westeurope)", l))
		}
	}
	for _, s := range c.VMSizes {
		if !vmSizeRe.MatchString(s) {
			return bad("vm_sizes", fmt.Sprintf("vm_sizes: %q is not a VM size (for example Standard_D2s_v5)", s))
		}
	}
	switch c.DiskSKU {
	case "":
		c.DiskSKU = DiskPremium
	case DiskPremium, DiskStandardSSD, DiskStandardHDD:
	default:
		return bad("disk_sku", "disk_sku must be Premium_LRS, StandardSSD_LRS or Standard_LRS")
	}
	if c.SSHPublicKey != "" {
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(c.SSHPublicKey)); err != nil {
			return bad("ssh_public_key", "ssh_public_key is not an OpenSSH public key")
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
			return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "azure: subscription %s not found or not visible to this service principal", c.SubscriptionID).WithField("data.subscription_id"))
		}
		if err != nil {
			return nil, classify(err)
		}
		if !strings.EqualFold(out.State, "Enabled") {
			return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "azure: subscription %s is %s, not Enabled", c.SubscriptionID, out.State).WithField("data.subscription_id"))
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
			return nil, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "azure: the service principal sees no enabled subscription; grant it a role on one").WithField("data.subscription_id"))
		default:
			shown := enabled[:min(len(enabled), 5)]
			return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
				"azure: the service principal sees %d enabled subscriptions (%s); enter the subscription ID to use", len(enabled), strings.Join(shown, ", ")).WithField("data.subscription_id"))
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
	nsgType  = "/providers/Microsoft.Network/networkSecurityGroups/"
	diskType = "/providers/Microsoft.Compute/disks/"
	depType  = "/providers/Microsoft.Resources/deployments/"
	extName  = "eridian-bootstrap"
)

// instanceName maps the engine token ("<cprv_…>-<index>[-g<gen>]") to the
// server's resource name: deployment and VM share it; the NIC, public IP,
// network security group and OS disk add -nic, -ip, -nsg and -osdisk.
func instanceName(token string) (string, bool) {
	if !tokenRe.MatchString(token) {
		return "", false
	}
	n := "mrd-" + strings.ToLower(strings.ReplaceAll(token, "_", "-"))
	return n, instanceRe.MatchString(n)
}

// rolePorts are the inbound TCP ports each node role listens on by default
// (docs/operator-guide.md "Ports"): peer transfers, lookup, edge.
var rolePorts = []struct {
	role apiv1.Role
	port int
	name string
}{{apiv1.RoleAgent, 7401, "eridian-peer"}, {apiv1.RoleLookup, 7402, "eridian-lookup"}, {apiv1.RoleEdge, 7403, "eridian-edge"}}

// RolePorts returns the inbound ports a server with roles needs (agent
// when roles is empty; a lookup without the agent role also needs the
// peer port, cloud.PortRoles).
func RolePorts(roles []apiv1.Role) []int {
	roles = cloud.PortRoles(roles)
	var out []int
	for _, rp := range rolePorts {
		if slices.Contains(roles, rp.role) {
			out = append(out, rp.port)
		}
	}
	return out
}

// securityRules allow the roles' ports from anywhere (peers and clients
// may be anywhere), the controller's admin port and the node control
// listener from its egress addresses only (card PD2), and 80/443 on edges
// when web is set; everything else inbound from the internet stays denied
// by Azure's default rules.
func securityRules(roles []apiv1.Role, os string, ctl cloud.ControlAccess, web bool) []any {
	roles = cloud.PortRoles(roles)
	out := []any{}
	for i, rp := range rolePorts {
		if !slices.Contains(roles, rp.role) {
			continue
		}
		out = append(out, map[string]any{"name": rp.name, "properties": map[string]any{
			"description": fmt.Sprintf("Eridian %s (TCP %d)", rp.role, rp.port),
			"priority":    1000 + 10*i, "direction": "Inbound", "access": "Allow", "protocol": "Tcp",
			"sourceAddressPrefix": "*", "sourcePortRange": "*", "destinationAddressPrefix": "*",
			"destinationPortRange": fmt.Sprint(rp.port),
		}})
	}
	if len(ctl.Sources) > 0 {
		ports := []string{}
		for _, p := range ctl.Ports(os) {
			ports = append(ports, fmt.Sprint(p))
		}
		out = append(out, map[string]any{"name": ControlRule, "properties": map[string]any{
			"description": "Eridian controller: SSH/WinRM and the node control listener, from its egress addresses only",
			"priority":    900, "direction": "Inbound", "access": "Allow", "protocol": "Tcp",
			"sourceAddressPrefixes": slices.Clone(ctl.Sources), "sourcePortRange": "*", "destinationAddressPrefix": "*",
			"destinationPortRanges": ports,
		}})
	}
	if web && slices.Contains(roles, apiv1.RoleEdge) {
		out = append(out, map[string]any{"name": WebRule, "properties": map[string]any{
			"description": "Eridian edge HTTP/HTTPS (ACME http-01 and serving)",
			"priority":    1100, "direction": "Inbound", "access": "Allow", "protocol": "Tcp",
			"sourceAddressPrefix": "*", "sourcePortRange": "*", "destinationAddressPrefix": "*",
			"destinationPortRanges": []string{"80", "443"},
		}})
	}
	return out
}

// Security rule names of the controller's access and the web ports.
const (
	ControlRule = "eridian-controller"
	WebRule     = "eridian-web"
)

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
		// The per-server inbound firewall (network security group on the NIC).
		"Microsoft.Network/networkSecurityGroups/read", "Microsoft.Network/networkSecurityGroups/write",
		"Microsoft.Network/networkSecurityGroups/delete", "Microsoft.Network/networkSecurityGroups/join/action",
	}
	publicIPActions = []string{
		"Microsoft.Network/publicIPAddresses/read", "Microsoft.Network/publicIPAddresses/write",
		"Microsoft.Network/publicIPAddresses/delete", "Microsoft.Network/publicIPAddresses/join/action",
	}
	subscriptionActions = []string{
		"Microsoft.Resources/subscriptions/locations/read",
		"Microsoft.Compute/skus/read", "Microsoft.Compute/images/read",
		"Microsoft.Compute/galleries/read", "Microsoft.Compute/galleries/images/read", "Microsoft.Compute/galleries/images/versions/read",
		"Microsoft.Compute/locations/publishers/artifacttypes/offers/read",
		"Microsoft.Compute/locations/publishers/artifacttypes/offers/skus/read",
		"Microsoft.Compute/locations/publishers/artifacttypes/offers/skus/versions/read",
		// Polling the asynchronous deletes (VM/NIC/IP/NSG, disk, deployment).
		"Microsoft.Compute/locations/operations/read", "Microsoft.Compute/locations/diskOperations/read",
		"Microsoft.Network/locations/operations/read", "Microsoft.Resources/subscriptions/operationresults/read",
		// Reading whether marketplace plan terms are accepted (Rocky, Alma).
		"Microsoft.MarketplaceOrdering/offerTypes/publishers/offers/plans/agreements/read",
		"Microsoft.Network/virtualNetworks/read",
	}
	joinSubnet = "Microsoft.Network/virtualNetworks/subnets/join/action"
	// readGroup and listSubscriptions are needed before Validate can read
	// effective permissions (it fails without them, so they are never
	// reported as missing).
	readGroup         = "Microsoft.Resources/subscriptions/resourceGroups/read"
	listSubscriptions = "Microsoft.Resources/subscriptions/read"
)

// RequiredPermissions lists every Azure action the adapter needs: the
// resource group role's actions (including public IP addresses), then the
// subscription reader's actions and joining subnets. The console guide's
// list and role JSON are checked against it
// (web/src/cloud/guides/permissions.json).
func RequiredPermissions() []string {
	out := append([]string{readGroup}, groupActions...)
	out = append(out, publicIPActions...)
	out = append(out, listSubscriptions)
	out = append(out, subscriptionActions...)
	return append(out, joinSubnet)
}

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
			"azure: resource group %s not found in subscription %s; create it or fix resource_group", s.cred.ResourceGroup, s.sub).WithField("data.resource_group"))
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
	// Listed locations must exist (bound to the locations field).
	if len(s.cred.Locations) > 0 {
		if _, _, err := s.locations(ctx); err != nil {
			return cloud.Access{}, classify(err)
		}
	}
	// Servers join an existing subnet: at least one must be usable, and
	// joining is checked where the virtual networks live (any resource
	// group of the subscription, not only the servers' group).
	if allowed(subPerms, "Microsoft.Network/virtualNetworks/read") {
		vnets, err := s.vnets(ctx)
		if err != nil {
			return cloud.Access{}, classify(err)
		}
		groups := map[string]bool{}
		for _, v := range vnets {
			if len(v.subnets) > 0 && s.cred.allowsLocation(strings.ToLower(v.location)) {
				groups[strings.ToLower(v.group)] = true
			}
		}
		if len(groups) == 0 {
			acc.Missing = append(acc.Missing, noSubnetItem)
			acc.Help = append(acc.Help, apiv1.CloudAccessHelp{Item: noSubnetItem, Text: VNetHowTo, URL: vnetDocsURL})
			return acc, nil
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
		if !join {
			item := joinSubnet + " on any virtual network"
			acc.Missing = append(acc.Missing, item)
			acc.Help = append(acc.Help, apiv1.CloudAccessHelp{Item: item, Text: "Assign the subscription role (or Network Contributor) on the resource group of the virtual network servers join: " +
				strings.Join(names[:min(len(names), 5)], ", ") + "."})
		}
	}
	return acc, nil
}

// The check's entry and hint when no virtual network has a usable subnet.
const (
	noSubnetItem = "a usable subnet: no virtual network in this subscription has a subnet servers can join"
	// VNetHowTo is the how-to-create-a-virtual-network hint (also shown by
	// the console for locations without a subnet).
	VNetHowTo = "Create a virtual network with a subnet in each location servers will run in (Azure-reserved and delegated subnets do not count), " +
		"for example: az network vnet create -g <group> -n eridian-vnet -l <location> --address-prefixes 10.42.0.0/16 " +
		"--subnet-name servers --subnet-prefixes 10.42.0.0/24. It may live in another resource group; grant the subscription role there."
	vnetDocsURL = "https://learn.microsoft.com/azure/virtual-network/quick-create-cli"
)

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

func armArch(a string) string {
	if strings.EqualFold(a, "Arm64") {
		return "arm64"
	}
	return "amd64"
}

// managedArch reads the eridian-image tag ("arm64" marks Arm images;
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
		if d.Tags["eridian-token"] != req.Token {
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
	if im.plan != nil {
		// Marketplace plan images (Rocky, Alma ...) deploy only once the
		// subscription accepted their terms; an unreadable answer is left to
		// Resource Manager's own check.
		if ok, err := s.termsAccepted(ctx, *im.plan); err == nil && !ok {
			return cloud.Instance{}, invalid("image", "azure: image %s needs its marketplace terms accepted first: %s", req.Image, TermsCommand(*im.plan))
		}
	}
	if len(req.Control.Sources) == 0 {
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "azure: the controller's egress address is required to open SSH/WinRM to it"))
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
	vnetPath := "/subscriptions/" + s.sub + "/resourceGroups/" + url.PathEscape(n.Group) + "/providers/Microsoft.Network/virtualNetworks/" + url.PathEscape(n.VNet)
	_, err := s.do(ctx, http.MethodGet, vnetPath, url.Values{"api-version": {networkVersion}}, nil, &v)
	if statusOf(err) == http.StatusNotFound {
		return invalid("network", "azure: virtual network %s not found in resource group %s", n.VNet, n.Group)
	}
	if err != nil {
		return classify(err)
	}
	if !strings.EqualFold(v.Location, location) {
		return invalid("network", "azure: virtual network %s is in %s, not %s", n.VNet, v.Location, location)
	}
	found := false
	for _, sn := range v.Properties.Subnets {
		found = found || strings.EqualFold(sn.Name, n.Subnet)
	}
	if !found {
		return invalid("network", "azure: subnet %s not found in virtual network %s", n.Subnet, n.VNet)
	}
	// The chosen network may live in another resource group: joining it
	// needs subnets/join/action there (effective permissions on the vnet).
	perms, err := s.permissions(ctx, vnetPath)
	if err != nil {
		return classify(err)
	}
	if !allowed(perms, joinSubnet) {
		return cloud.Permanent(apiv1.Errorf(apiv1.CodePermissionDenied,
			"azure: the service principal may not join subnets of virtual network %s in resource group %s (%s); assign the subscription role, or Network Contributor, on that resource group",
			n.VNet, n.Group, joinSubnet).WithField("network"))
	}
	return nil
}

// windowsCommand runs the custom data script once (Azure writes custom
// data to C:\AzureData\CustomData.bin but does not run it on Windows) and
// deletes the file, so the bootstrap password is not left on disk. It
// contains no secret.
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
	tags := map[string]string{"eridian-token": req.Token}
	for k, v := range req.Tags {
		tags[k] = v
	}
	nicID := s.rgID() + nicType + name + "-nic"
	pipID := s.rgID() + pipType + name + "-ip"
	ipConfig := map[string]any{"subnet": map[string]any{"id": s.subnetID(nw)}, "privateIPAllocationMethod": "Dynamic"}
	nsgID := s.rgID() + nsgType + name + "-nsg"
	// The managed inbound firewall: a network security group per server on
	// its NIC allowing the ports of its roles (deleted with the server).
	resources := []any{map[string]any{
		"type": "Microsoft.Network/networkSecurityGroups", "apiVersion": networkVersion, "name": name + "-nsg",
		"location": req.Region, "tags": tags,
		"properties": map[string]any{"securityRules": securityRules(req.Bootstrap.Roles, size.OS, req.Control, req.Web)},
	}}
	nicDeps := []string{nsgID}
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
		"properties": map[string]any{"networkSecurityGroup": map[string]any{"id": nsgID},
			"ipConfigurations": []any{map[string]any{"name": "ipconfig1", "properties": ipConfig}}},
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
	vm := map[string]any{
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
	}
	if im.plan != nil {
		// Marketplace plan images need the plan on the VM.
		vm["plan"] = map[string]any{"name": im.plan.Name, "product": im.plan.Product, "publisher": im.plan.Publisher}
	}
	resources = append(resources, vm)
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
	if d != nil && d.Tags["eridian-token"] != token {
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
		return nil, invalid("instance_id", "azure: %q in %q is not an Eridian server", id, region)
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
			StorageProfile    struct {
				OSDisk struct {
					OSType string `json:"osType"`
				} `json:"osDisk"`
			} `json:"storageProfile"`
			InstanceView struct {
				Statuses []struct {
					Code string `json:"code"`
				} `json:"statuses"`
			} `json:"instanceView"`
		} `json:"properties"`
	}
	_, err := s.do(ctx, http.MethodGet, s.rgPath()+vmType+name, url.Values{"api-version": {computeVersion}, "$expand": {"instanceView"}}, nil, &vm)
	if statusOf(err) == http.StatusNotFound {
		if d != nil {
			// Deployed, then the VM was deleted outside Eridian.
			return &cloud.Instance{ID: name, State: cloud.InstanceTerminated}, nil
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	inst := &cloud.Instance{ID: name, State: cloud.InstancePending, OS: "linux"}
	if strings.EqualFold(vm.Properties.StorageProfile.OSDisk.OSType, "windows") {
		inst.OS = "windows"
	}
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
		inst.Address, inst.Public = s.address(ctx, name)
	}
	return inst, nil
}

// address reads the public IP, else the private one (best effort), and
// whether it is the public one.
func (s *session) address(ctx context.Context, name string) (string, bool) {
	if s.cred.publicIP() {
		var pip struct {
			Properties struct {
				IPAddress string `json:"ipAddress"`
			} `json:"properties"`
		}
		if _, err := s.do(ctx, http.MethodGet, s.rgPath()+pipType+name+"-ip", url.Values{"api-version": {networkVersion}}, nil, &pip); err == nil && pip.Properties.IPAddress != "" {
			return pip.Properties.IPAddress, true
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
		return nic.Properties.IPConfigurations[0].Properties.PrivateIPAddress, false
	}
	return "", false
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
		return invalid("instance_id", "azure: %q in %q is not an Eridian server", id, region)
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
		// After the NIC: a security group still attached cannot be deleted.
		{s.rgPath() + nsgType + name + "-nsg", networkVersion},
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

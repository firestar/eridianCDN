// Package gcp is the Google Compute Engine provisioning adapter (cards 33,
// CS4). It speaks the Compute Engine, Cloud Resource Manager and Cloud
// Billing Catalog REST APIs directly over HTTPS with a service-account key
// (signed JWT exchanged for an OAuth access token; no SDK): every zone,
// every machine type (GPU and large families included), the latest image of
// every public family of the supported OS projects, the project's own
// images, typed image references, on-demand list prices from the Billing
// Catalog SKUs, subnetworks, pd-balanced boot disks, labels, network tags
// with Eridian-managed inbound firewall rules for the role ports and the
// controller's access (SSH/WinRM and the node control listener from its
// egress addresses only, card PD2), and a startup script that only lets
// the controller in with a one-time credential. HostKeys reads the host
// keys a new server printed on its serial console; ClearBootstrap removes
// the startup script once the controller installed the server.
//
// Every call may be retried: the instance name derives from the engine's
// token, so a lost insert response or a retry answers alreadyExists and the
// existing instance is returned, and Find locates it by name. Role
// firewall rules have fixed names per network and are only ever created,
// never changed or deleted. Tests run against a mocked API; this package
// never creates anything by itself.
package gcp

import (
	"cmp"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Credential is the credential file format (controller.cloud.credentials
// file for provider "gcp"): a service account key file as downloaded from
// Google Cloud, optionally with the Eridian fields below added. Readable
// only by the controller's user.
type Credential struct {
	Type         string `json:"type"` // "service_account"
	ProjectID    string `json:"project_id"`
	PrivateKeyID string `json:"private_key_id"`
	PrivateKey   string `json:"private_key"`
	ClientEmail  string `json:"client_email"`
	// Project is where instances are created (default project_id).
	Project string `json:"project,omitempty"`
	// Zones limits the catalog (default: every zone of the project). Each
	// entry must be a zone (us-central1-a), not a region. Deprecated: the
	// engine strips it before calling the adapter (allowed_regions is the
	// limit); only direct adapter use sets it.
	Zones []string `json:"zones,omitempty"`
	// MachineTypes is an optional allow-list of machine types. Catalog v2
	// (region catalogs) offers every machine type of a zone when it is
	// empty; the v1 catalog then falls back to DefaultMachineTypes.
	// Deprecated (ST2 gap): the engine strips it before calling the adapter
	// and moves it to the account's allowed_sizes.
	MachineTypes []string `json:"machine_types,omitempty"`
	// NoExternalIP creates instances without an ephemeral public address.
	// The controller then reaches the server only on its internal address
	// (controller inside the VPC, or a VPN/interconnect routing to it).
	NoExternalIP bool `json:"no_external_ip,omitempty"`
}

// DefaultMachineTypes are the sizes the v1 catalog offers when the
// credential file names none: general-purpose families that boot from
// pd-balanced, x86 and Arm (T2A). Catalog v2 is not limited by them.
var DefaultMachineTypes = []string{
	"e2-small", "e2-medium", "e2-standard-2", "e2-standard-4", "e2-standard-8",
	"n2-standard-2", "n2-standard-4", "n2-standard-8",
	"n2d-standard-2", "n2d-standard-4",
	"t2d-standard-1", "t2d-standard-2", "t2d-standard-4",
	"t2a-standard-1", "t2a-standard-2", "t2a-standard-4",
	"c3-standard-4", "c3-standard-8",
}

// Options configures the adapter. Zero values are production defaults.
type Options struct {
	Logger *slog.Logger
	// HTTPClient sends requests (default: 30s timeout).
	HTTPClient *http.Client
	// Endpoint returns the base URL of service: "oauth2" (the token URL),
	// "compute", "crm" (Cloud Resource Manager) and "billing" (Cloud
	// Billing Catalog). Tests point it at a mock.
	Endpoint func(service string) string
	Now      func() time.Time
	// Attempts per request for transient failures (default 4).
	Attempts int
	// Backoff before the first retry, doubling (default 300ms).
	Backoff time.Duration
	// CatalogTTL caches catalogs per credential (default 10m); prices are
	// cached for PriceTTL (default 24h).
	CatalogTTL time.Duration
	PriceTTL   time.Duration
	// OpTimeout bounds how long Create and Delete wait for their zone
	// operation (default 45s, below the engine's per-call timeout).
	OpTimeout time.Duration
	// OpPoll pauses between operation waits (default 1s).
	OpPoll time.Duration
}

// Provider is the Google Cloud adapter.
type Provider struct {
	opts Options
	c    *client
	log  *slog.Logger

	mu       sync.Mutex
	accounts map[string]*account      // by credential hash (parsed key)
	catalog  map[string]cachedCatalog // by credential hash
	prices   map[string]cachedPrices  // by credential hash
	// images caches the public images (global, shared by every zone's
	// catalog) per credential for CatalogTTL.
	images map[string]cachedImages
	// firewalls remembers rules checked or created (account|rule -> until).
	firewalls map[string]time.Time
	// priceLoads serializes SKU downloads per credential, so concurrent
	// region price loads share one download.
	priceLoads map[string]*sync.Mutex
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
	if opts.Endpoint == nil {
		opts.Endpoint = defaultEndpoint
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Attempts <= 0 {
		opts.Attempts = 4
	}
	if opts.Backoff <= 0 {
		opts.Backoff = 300 * time.Millisecond
	}
	if opts.CatalogTTL <= 0 {
		opts.CatalogTTL = 10 * time.Minute
	}
	if opts.PriceTTL <= 0 {
		opts.PriceTTL = 24 * time.Hour
	}
	if opts.OpTimeout <= 0 {
		opts.OpTimeout = 45 * time.Second
	}
	if opts.OpPoll <= 0 {
		opts.OpPoll = time.Second
	}
	return &Provider{opts: opts, log: opts.Logger,
		c: &client{http: opts.HTTPClient, endpoint: opts.Endpoint, now: opts.Now, attempts: opts.Attempts,
			backoff: opts.Backoff, tokens: map[string]cachedToken{}},
		accounts: map[string]*account{}, catalog: map[string]cachedCatalog{}, prices: map[string]cachedPrices{},
		firewalls: map[string]time.Time{}, priceLoads: map[string]*sync.Mutex{}, images: map[string]cachedImages{}}
}

func (p *Provider) Name() apiv1.CloudProvider { return apiv1.CloudGCP }

var (
	projectRe     = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	zoneRe        = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+-[a-z]$`)
	regionRe      = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
	machineTypeRe = regexp.MustCompile(`^[a-z][a-z0-9]*-[a-z0-9-]*[a-z0-9]$`)
	nameRe        = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
	emailRe       = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
)

// account is a parsed credential.
type account struct {
	Credential
	project string
	key     *rsa.PrivateKey
	ck      string
	// allowTypes is the configured machine type allow-list (empty: all).
	allowTypes map[string]bool
	ref        string // credential_ref, for errors
}

func credKey(cred cloud.Credential) string {
	h := sha256.Sum256(cred.Data)
	return hex.EncodeToString(h[:])
}

func (p *Provider) account(cred cloud.Credential) (*account, error) {
	ck := credKey(cred)
	p.mu.Lock()
	a, ok := p.accounts[ck]
	p.mu.Unlock()
	if ok {
		return a, nil
	}
	a, err := parseCredential(cred)
	if err != nil {
		return nil, err
	}
	a.ck = ck
	p.mu.Lock()
	p.accounts[ck] = a
	p.mu.Unlock()
	return a, nil
}

func parseCredential(cred cloud.Credential) (*account, error) {
	var c Credential
	badField := func(field, why string) (*account, error) {
		return nil, cloud.CredentialError(apiv1.CloudGCP, cred.Ref, field, why)
	}
	// Everything but the place lists comes from the pasted key file.
	bad := func(why string) (*account, error) { return badField("service_account_key", why) }
	if err := json.Unmarshal(cred.Data, &c); err != nil {
		return bad("not a service account key file (JSON)")
	}
	if c.Type != "service_account" {
		return bad(`type must be "service_account" (a service account key file)`)
	}
	if !emailRe.MatchString(c.ClientEmail) {
		return bad("client_email missing or malformed")
	}
	project := c.Project
	if project == "" {
		project = c.ProjectID
	}
	if !projectRe.MatchString(project) {
		return bad("project_id (or project) missing or malformed")
	}
	block, _ := pem.Decode([]byte(c.PrivateKey))
	if block == nil {
		return bad("private_key is not a PEM private key")
	}
	var key any
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if key, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			return bad("private_key cannot be parsed")
		}
	}
	rk, ok := key.(*rsa.PrivateKey)
	if !ok || rk.N.BitLen() < 2048 {
		return bad("private_key must be an RSA key of at least 2048 bits")
	}
	for _, z := range c.Zones {
		if !zoneRe.MatchString(z) {
			return badField("zones", fmt.Sprintf("zones: %q is not a zone name (for example us-central1-a)", z))
		}
	}
	for _, t := range c.MachineTypes {
		if !machineTypeRe.MatchString(t) {
			return badField("machine_types", fmt.Sprintf("machine_types: %q is not a machine type", t))
		}
	}
	var allow map[string]bool
	if len(c.MachineTypes) > 0 {
		allow = set(c.MachineTypes...)
	} else {
		c.MachineTypes = DefaultMachineTypes
	}
	c.PrivateKey = "" // keep only the parsed key
	return &account{Credential: c, project: project, key: rk, allowTypes: allow, ref: cred.Ref}, nil
}

// zoneRegion is the region of zone ("us-central1-a" -> "us-central1").
func zoneRegion(zone string) string {
	if i := strings.LastIndexByte(zone, '-'); i > 0 {
		return zone[:i]
	}
	return zone
}

// lastSegment is the last path segment of a Google resource URL.
func lastSegment(s string) string {
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// requiredPermissions are the IAM permissions provisioning needs on the
// project (checked with testIamPermissions). Firewall rules: the rule is
// looked up by its fixed name (firewalls.get) and created when missing
// (firewalls.create plus networks.updatePolicy on the network); the
// controller access rule follows the egress addresses (firewalls.update,
// card PD2); the network is read from the subnetwork (subnetworks.get).
// Network tags on the instance need instances.setTags. The host keys a
// new server prints are read from its serial console
// (instances.getSerialPortOutput) and its startup script removed after
// install (instances.setMetadata).
var requiredPermissions = []string{
	"compute.projects.get", "compute.zones.list", "compute.machineTypes.list", "compute.images.list",
	"compute.images.get", "compute.images.getFromFamily", "compute.images.useReadOnly", "compute.subnetworks.list",
	"compute.subnetworks.get", "compute.subnetworks.use", "compute.subnetworks.useExternalIp",
	"compute.firewalls.get", "compute.firewalls.create", "compute.firewalls.update", "compute.networks.updatePolicy",
	"compute.instances.create", "compute.instances.get", "compute.instances.delete", "compute.instances.setMetadata",
	"compute.instances.getSerialPortOutput",
	"compute.instances.setLabels", "compute.instances.setTags", "compute.disks.create", "compute.disks.setLabels",
	"compute.zoneOperations.get",
}

// requiredServices are the APIs that must be enabled on the project.
var requiredServices = []string{"compute.googleapis.com", "cloudresourcemanager.googleapis.com", "cloudbilling.googleapis.com"}

// RequiredPermissions lists the IAM permissions the adapter needs on the
// project. The console guide's list and role YAML are checked against it
// (web/src/cloud/guides/permissions.json).
func RequiredPermissions() []string { return append([]string(nil), requiredPermissions...) }

// RequiredServices lists the APIs the guide tells operators to enable.
func RequiredServices() []string { return append([]string(nil), requiredServices...) }

// Missing entries other than permissions (Access.Missing).
const (
	missingService = "service:" // + API name: the API is disabled
	missingBilling = "billing:" // + project: no billing account linked
)

// Validate mints an access token from the key, asks Cloud Resource Manager
// which required permissions the service account holds on the project,
// and checks that the Compute Engine and Cloud Billing APIs answer. The
// three probes always all run, so every disabled API and missing
// permission is reported in one pass. With nothing missing, the zones the
// credential lists are checked against zones.list (an unknown or
// unavailable zone fails bound to data.zones). Nothing is created.
func (p *Provider) Validate(ctx context.Context, cred cloud.Credential) (cloud.Access, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Access{}, err
	}
	if _, err := p.c.token(ctx, a, false); err != nil {
		return cloud.Access{}, classify(err)
	}
	acc := cloud.Access{ProviderAccount: a.project}
	var perms struct {
		Permissions []string `json:"permissions"`
	}
	err = p.c.do(ctx, a, "crm", http.MethodPost, "projects/"+a.project+":testIamPermissions", nil,
		map[string]any{"permissions": requiredPermissions}, &perms)
	permsKnown := false
	switch {
	case serviceDisabled(err):
		acc.Missing = append(acc.Missing, missingService+"cloudresourcemanager.googleapis.com")
	case err != nil:
		return cloud.Access{}, classify(err)
	default:
		permsKnown = true
		granted := set(perms.Permissions...)
		for _, perm := range requiredPermissions {
			if !granted[perm] {
				acc.Missing = append(acc.Missing, perm)
			}
		}
	}
	var proj struct {
		Name string `json:"name"`
	}
	err = p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project, nil, nil, &proj)
	computeOK := err == nil
	switch {
	case serviceDisabled(err):
		acc.Missing = append(acc.Missing, missingService+"compute.googleapis.com")
	case reasonOf(err) == "BILLING_DISABLED":
		acc.Missing = append(acc.Missing, missingBilling+a.project)
	case statusOf(err) == 403:
		// testIamPermissions reports compute.projects.get; without it
		// (Resource Manager disabled) say so here.
		if !permsKnown {
			acc.Missing = append(acc.Missing, "compute.projects.get")
		}
	case err != nil:
		return cloud.Access{}, classify(err)
	}
	err = p.c.do(ctx, a, "billing", http.MethodGet, "services/"+computeServiceID+"/skus",
		url.Values{"pageSize": {"1"}, "currencyCode": {"USD"}}, nil, &skuPage{})
	switch {
	case serviceDisabled(err):
		acc.Missing = append(acc.Missing, missingService+"cloudbilling.googleapis.com")
	case statusOf(err) == 403:
		acc.Missing = append(acc.Missing, "cloudbilling.googleapis.com catalog read")
	case err != nil:
		return cloud.Access{}, classify(err)
	}
	if len(acc.Missing) == 0 && computeOK && len(a.Zones) > 0 {
		if err := p.checkZones(ctx, a); err != nil {
			return cloud.Access{}, err
		}
	}
	acc.Help = missingHelp(a, acc.Missing)
	return acc, nil
}

// checkZones fails, bound to data.zones, when a listed zone is not one of
// the project's zones or is not UP.
func (p *Provider) checkZones(ctx context.Context, a *account) error {
	all, err := p.listZones(ctx, a)
	if statusOf(err) == 403 {
		return nil // compute.zones.list is reported by testIamPermissions
	}
	if err != nil {
		return classify(err)
	}
	for _, z := range a.Zones {
		info, ok := all[z]
		switch {
		case !ok:
			return cloud.CredentialError(apiv1.CloudGCP, a.ref, "zones", fmt.Sprintf("zones: %s is not a zone of project %s", z, a.project))
		case !info.up():
			return cloud.CredentialError(apiv1.CloudGCP, a.ref, "zones", fmt.Sprintf("zones: %s is %s for project %s", z, info.state(), a.project))
		}
	}
	return nil
}

// missingHelp tells how to fix each disabled API (console link and gcloud
// command, for the key's own project too when a project override is set),
// an unlinked billing account, and the permission entries (IAM page).
func missingHelp(a *account, missing []string) []apiv1.CloudAccessHelp {
	var out []apiv1.CloudAccessHelp
	q := url.Values{"project": {a.project}}.Encode()
	projects := []string{a.project}
	if a.ProjectID != "" && a.ProjectID != a.project {
		projects = append(projects, a.ProjectID)
	}
	iam := false
	for _, m := range missing {
		switch {
		case strings.HasPrefix(m, missingService):
			svc := strings.TrimPrefix(m, missingService)
			var cmds []string
			for _, pr := range projects {
				cmds = append(cmds, "gcloud services enable "+svc+" --project "+pr)
			}
			where := "project " + a.project
			if len(projects) > 1 {
				where = "project " + a.project + " and the service account's project " + a.ProjectID
			}
			out = append(out, apiv1.CloudAccessHelp{Item: m,
				Text: "Enable the " + svc + " API for " + where + " (" + strings.Join(cmds, "; ") + "), then test again (it can take a few minutes).",
				URL:  "https://console.cloud.google.com/apis/library/" + svc + "?" + q})
		case strings.HasPrefix(m, missingBilling):
			out = append(out, apiv1.CloudAccessHelp{Item: m,
				Text: "Link a billing account to project " + a.project + " (gcloud billing projects link " + a.project + " --billing-account BILLING_ACCOUNT_ID), then test again.",
				URL:  "https://console.cloud.google.com/billing/linkedaccount?" + q})
		case strings.HasPrefix(m, "compute.") && !iam:
			iam = true
			out = append(out, apiv1.CloudAccessHelp{Item: m, Text: "Grant the service account the Eridian provisioner custom role from the setup guide on project " + a.project +
				" (gcloud iam roles update eridianProvisioner --project " + a.project + " --file eridian-provisioner-role.yaml when the role exists but lacks permissions).",
				URL: "https://console.cloud.google.com/iam-admin/iam?" + q})
		}
	}
	return out
}

// sizeRef is a catalog size ID: "<machine type>@<zone>" for Linux prices,
// with ".windows" appended for prices including the Windows license.
type sizeRef struct {
	Type, Zone, OS string
}

func (s sizeRef) id() string {
	id := s.Type + "@" + s.Zone
	if s.OS == "windows" {
		id += ".windows"
	}
	return id
}

func parseSize(id string) (sizeRef, bool) {
	t, rest, ok := strings.Cut(id, "@")
	if !ok || !machineTypeRe.MatchString(t) {
		return sizeRef{}, false
	}
	os := "linux"
	if r, ok := strings.CutSuffix(rest, ".windows"); ok {
		rest, os = r, "windows"
	}
	if !zoneRe.MatchString(rest) {
		return sizeRef{}, false
	}
	return sizeRef{Type: t, Zone: rest, OS: os}, true
}

// Catalog IDs without '/' (apiv1 option IDs cannot contain one): images
// are "<image project>:<image name>", networks "<region>:<subnetwork>".
func imageID(project, name string) string { return project + ":" + name }

// imageRef is a parsed image reference: one image, or the latest image of
// a family.
type imageRef struct {
	project, name, family string
}

// path is the reference relative to the Compute API root.
func (r imageRef) path() string {
	if r.family != "" {
		return "projects/" + r.project + "/global/images/family/" + r.family
	}
	return "projects/" + r.project + "/global/images/" + r.name
}

// selfLinkPrefixes are the Compute API roots self-links start with.
var selfLinkPrefixes = []string{"https://www.googleapis.com/compute/v1/", "https://compute.googleapis.com/compute/v1/",
	"https://www.googleapis.com/compute/beta/", "https://compute.googleapis.com/compute/beta/"}

// parseImageRef reads a catalog image ID ("<project>:<image>") or a typed
// reference: an image or family self-link or path
// (https://www.googleapis.com/compute/v1/projects/P/global/images/N,
// projects/P/global/images/family/F), or global/images/[family/]X in the
// account's own project.
func parseImageRef(ref, ownProject string) (imageRef, bool) {
	if p, n, ok := strings.Cut(ref, ":"); ok && !strings.Contains(ref, "/") {
		return imageRef{project: p, name: n}, projectRe.MatchString(p) && nameRe.MatchString(n)
	}
	s := ref
	for _, pre := range selfLinkPrefixes {
		if r, ok := strings.CutPrefix(s, pre); ok {
			s = r
			break
		}
	}
	project := ownProject
	if r, ok := strings.CutPrefix(s, "projects/"); ok {
		p, rest, ok := strings.Cut(r, "/")
		if !ok {
			return imageRef{}, false
		}
		project, s = p, rest
	}
	rest, ok := strings.CutPrefix(s, "global/images/")
	if !ok || !projectRe.MatchString(project) {
		return imageRef{}, false
	}
	if f, ok := strings.CutPrefix(rest, "family/"); ok {
		return imageRef{project: project, family: f}, nameRe.MatchString(f)
	}
	return imageRef{project: project, name: rest}, nameRe.MatchString(rest)
}

func networkID(region, subnet string) string { return region + ":" + subnet }

func parseNetworkID(id string) (region, subnet string, ok bool) {
	region, subnet, ok = strings.Cut(id, ":")
	return region, subnet, ok && regionRe.MatchString(region) && nameRe.MatchString(subnet)
}

// instanceName derives the instance name from the engine token
// ("cprv_<id>-<index>[-g<gen>]" -> "cprv-<id>-<index>[-g<gen>]"). Names
// are unique per zone, which makes inserts idempotent.
func instanceName(token string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(token) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	n := strings.Trim(b.String(), "-")
	if n == "" {
		return ""
	}
	if n[0] < 'a' || n[0] > 'z' {
		n = "m-" + n
	}
	if len(n) > 63 || !nameRe.MatchString(n) {
		h := sha256.Sum256([]byte(token))
		n = strings.TrimRight(n[:min(len(n), 50)], "-") + "-" + hex.EncodeToString(h[:6])
	}
	return n
}

// labelKey and labelValue fit Compute Engine label rules (lowercase
// letters, digits, '_' and '-', at most 63 characters; keys start with a
// letter).
func labelValue(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() == 63 {
			break
		}
	}
	return b.String()
}

func labelKey(s string) string {
	k := labelValue(s)
	if k == "" || k[0] < 'a' || k[0] > 'z' {
		k = labelValue("m-" + k)
	}
	return k
}

const tokenLabel = "eridian-token"

func invalid(field, format string, a ...any) error {
	return cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, format, a...).WithField(field))
}

// Compute Engine request bodies.
type insertBody struct {
	Name              string            `json:"name"`
	MachineType       string            `json:"machineType"`
	Labels            map[string]string `json:"labels"`
	Tags              *instanceTags     `json:"tags,omitempty"`
	Disks             []attachedDisk    `json:"disks"`
	NetworkInterfaces []networkIface    `json:"networkInterfaces"`
	Metadata          metadata          `json:"metadata"`
}

// instanceTags are the instance's network tags (firewall targets).
type instanceTags struct {
	Items []string `json:"items"`
}

type attachedDisk struct {
	Boot             bool       `json:"boot"`
	AutoDelete       bool       `json:"autoDelete"`
	InitializeParams diskParams `json:"initializeParams"`
}

type diskParams struct {
	SourceImage string            `json:"sourceImage"`
	DiskSizeGb  string            `json:"diskSizeGb"`
	DiskType    string            `json:"diskType"`
	Labels      map[string]string `json:"labels"`
}

type networkIface struct {
	Subnetwork    string         `json:"subnetwork"`
	AccessConfigs []accessConfig `json:"accessConfigs,omitempty"`
}

type accessConfig struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type metadata struct {
	Fingerprint string         `json:"fingerprint,omitempty"`
	Items       []metadataItem `json:"items"`
}

type metadataItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Create inserts one instance: pd-balanced boot disk deleted with the
// instance, the subnetwork (ephemeral public IP unless no_external_ip),
// labels, network tags (eridian-node plus one per role) with the managed
// firewall rules for the role ports ensured first, no service account, and
// the startup script. It waits for the zone operation so quota and
// capacity errors surface here.
func (p *Provider) Create(ctx context.Context, cred cloud.Credential, req cloud.CreateRequest) (cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Instance{}, err
	}
	size, sizeOK := parseSize(req.Size)
	ref, imgOK := parseImageRef(req.Image, a.project)
	netRegion, subnet, netOK := parseNetworkID(req.Network)
	name := instanceName(req.Token)
	switch {
	case !zoneRe.MatchString(req.Region):
		return cloud.Instance{}, invalid("region", "gcp: %q is not a zone", req.Region)
	case !sizeOK || size.Zone != req.Region:
		return cloud.Instance{}, invalid("size", "gcp: size %q is not offered in %s", req.Size, req.Region)
	case !imgOK:
		return cloud.Instance{}, invalid("image", "gcp: %q is not an image (<project>:<name>, an image or family self-link)", req.Image)
	case !netOK || netRegion != zoneRegion(req.Region):
		return cloud.Instance{}, invalid("network", "gcp: %q is not a subnetwork in %s", req.Network, zoneRegion(req.Region))
	case req.Token == "" || name == "":
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "gcp: idempotency token required"))
	}
	img, err := p.resolve(ctx, a, ref)
	if err != nil {
		return cloud.Instance{}, err
	}
	if img.os() != size.OS {
		return cloud.Instance{}, invalid("size", "gcp: size %q is priced for %s but image %s runs %s", req.Size, size.OS, req.Image, img.os())
	}
	if min := img.minDisk(); req.DiskGiB < min || req.DiskGiB > diskMaxGiB {
		return cloud.Instance{}, invalid("disk_gib", "gcp: image %s needs a boot disk of %d-%d GiB", req.Image, min, diskMaxGiB)
	}
	var key, script string
	if size.OS == "windows" {
		key = "windows-startup-script-ps1"
		script, err = windowsStartup(req.Bootstrap)
	} else {
		key = "startup-script"
		script, err = linuxStartup(req.Bootstrap)
	}
	if err != nil {
		return cloud.Instance{}, err
	}
	if len(script) > 256<<10 {
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInvalidArgument, "gcp: startup script exceeds the 256 KiB metadata value limit"))
	}
	labels := map[string]string{tokenLabel: labelValue(req.Token)}
	for k, v := range req.Tags {
		labels[labelKey(k)] = labelValue(v)
	}
	if req.Name != "" {
		labels["eridian-name"] = labelValue(req.Name)
	}
	if err := p.ensureFirewall(ctx, a, netRegion, subnet, req.Bootstrap.Roles, req.Control, req.Web); err != nil {
		return cloud.Instance{}, err
	}
	nic := networkIface{Subnetwork: "regions/" + netRegion + "/subnetworks/" + subnet}
	if !a.NoExternalIP {
		nic.AccessConfigs = []accessConfig{{Type: "ONE_TO_ONE_NAT", Name: "External NAT"}}
	}
	tags := append(networkTags(req.Bootstrap.Roles), ControlTag)
	if req.Web && slices.Contains(req.Bootstrap.Roles, apiv1.RoleEdge) {
		tags = append(tags, WebTag)
	}
	body := insertBody{
		Name: name, MachineType: "zones/" + req.Region + "/machineTypes/" + size.Type, Labels: labels,
		Tags: &instanceTags{Items: tags},
		Disks: []attachedDisk{{Boot: true, AutoDelete: true, InitializeParams: diskParams{
			SourceImage: "projects/" + img.project + "/global/images/" + img.Name, DiskSizeGb: strconv.Itoa(req.DiskGiB),
			DiskType: "zones/" + req.Region + "/diskTypes/" + diskType, Labels: labels}}},
		NetworkInterfaces: []networkIface{nic},
		Metadata:          metadata{Items: []metadataItem{{Key: key, Value: script}}},
	}
	var op operation
	err = p.c.do(ctx, a, "compute", http.MethodPost, "projects/"+a.project+"/zones/"+req.Region+"/instances", nil, body, &op)
	if reasonOf(err) == "alreadyExists" || reasonOf(err) == "RESOURCE_ALREADY_EXISTS" || statusOf(err) == 409 {
		// The token already created this instance (a lost response or a
		// retry): keep it rather than creating another.
		inst, gerr := p.get(ctx, a, req.Region, name)
		switch {
		case gerr != nil:
			return cloud.Instance{}, classify(gerr)
		case inst == nil:
			return cloud.Instance{}, apiv1.NewError(apiv1.CodeUnavailable, "gcp compute: instance "+name+" is being replaced; retrying")
		case inst.Labels[tokenLabel] != labelValue(req.Token):
			return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "gcp compute: instance name %s is taken by an instance Eridian did not create", name))
		}
		return inst.instance(), nil
	}
	if err != nil {
		return cloud.Instance{}, classify(err)
	}
	if err := p.wait(ctx, a, req.Region, op); err != nil && !errors.Is(err, errOpRunning) {
		return cloud.Instance{}, classify(err)
	}
	inst, err := p.get(ctx, a, req.Region, name)
	if err != nil {
		return cloud.Instance{}, classify(err)
	}
	if inst == nil {
		return cloud.Instance{}, apiv1.NewError(apiv1.CodeUnavailable, "gcp compute: created instance "+name+" not found yet")
	}
	return inst.instance(), nil
}

var errOpRunning = errors.New("operation still running")

// wait waits for a zone operation to finish (bounded by OpTimeout) and
// returns its error; errOpRunning when it is still running.
func (p *Provider) wait(ctx context.Context, a *account, zone string, op operation) error {
	wctx, cancel := context.WithTimeout(ctx, p.opts.OpTimeout)
	defer cancel()
	for op.Status != "DONE" {
		if op.Name == "" || !nameRe.MatchString(op.Name) && !strings.HasPrefix(op.Name, "operation-") {
			return &apiError{Service: "compute", Status: 502, Reason: "malformed", Message: "operation without a name"}
		}
		var next operation
		err := p.c.do(wctx, a, "compute", http.MethodPost,
			"projects/"+a.project+"/zones/"+zone+"/operations/"+url.PathEscape(op.Name)+"/wait", nil, nil, &next)
		if err != nil {
			if ctx.Err() == nil && wctx.Err() != nil {
				return errOpRunning
			}
			return err
		}
		if next.Name == "" {
			next.Name = op.Name
		}
		op = next
		if op.Status == "DONE" {
			break
		}
		t := time.NewTimer(p.opts.OpPoll)
		select {
		case <-wctx.Done():
			t.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errOpRunning
		case <-t.C:
		}
	}
	return op.err()
}
// gceInstance is the part of a Compute Engine instance the adapter reads.
type gceInstance struct {
	Name              string            `json:"name"`
	Status            string            `json:"status"`
	Labels            map[string]string `json:"labels"`
	Metadata          metadata          `json:"metadata"`
	NetworkInterfaces []struct {
		NetworkIP     string `json:"networkIP"`
		AccessConfigs []struct {
			NatIP string `json:"natIP"`
		} `json:"accessConfigs"`
	} `json:"networkInterfaces"`
}

func (g gceInstance) instance() cloud.Instance {
	inst := cloud.Instance{ID: g.Name, OS: "linux"}
	for _, it := range g.Metadata.Items {
		if it.Key == "windows-startup-script-ps1" {
			inst.OS = "windows"
		}
	}
	for _, n := range g.NetworkInterfaces {
		for _, ac := range n.AccessConfigs {
			if inst.Address == "" && ac.NatIP != "" {
				inst.Address, inst.Public = ac.NatIP, true
			}
		}
		if inst.Address == "" {
			inst.Address = n.NetworkIP
		}
	}
	switch g.Status {
	case "PROVISIONING", "STAGING", "REPAIRING", "":
		inst.State = cloud.InstancePending
	case "RUNNING":
		inst.State = cloud.InstanceRunning
	default: // STOPPING, STOPPED, SUSPENDING, SUSPENDED, TERMINATED
		inst.State = cloud.InstanceTerminated
	}
	return inst
}

func (p *Provider) get(ctx context.Context, a *account, zone, name string) (*gceInstance, error) {
	var g gceInstance
	err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/zones/"+zone+"/instances/"+name, nil, nil, &g)
	if statusOf(err) == 404 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// Find returns the instance created with token in zone, nil if none.
func (p *Provider) Find(ctx context.Context, cred cloud.Credential, region, token string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	name := instanceName(token)
	if !zoneRe.MatchString(region) || name == "" {
		return nil, invalid("region", "gcp: %q is not a zone", region)
	}
	g, err := p.get(ctx, a, region, name)
	if err != nil {
		return nil, classify(err)
	}
	if g == nil || g.Labels[tokenLabel] != labelValue(token) {
		return nil, nil
	}
	inst := g.instance()
	return &inst, nil
}

// Get returns the instance, nil once it no longer exists.
func (p *Provider) Get(ctx context.Context, cred cloud.Credential, region, id string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	if !zoneRe.MatchString(region) || !nameRe.MatchString(id) {
		return nil, invalid("instance_id", "gcp: %q in %q is not an instance", id, region)
	}
	g, err := p.get(ctx, a, region, id)
	if err != nil || g == nil {
		return nil, classify(err)
	}
	inst := g.instance()
	return &inst, nil
}

// Delete deletes the instance; its boot disk goes with it (autoDelete). An
// instance that no longer exists succeeds.
func (p *Provider) Delete(ctx context.Context, cred cloud.Credential, region, id string) error {
	a, err := p.account(cred)
	if err != nil {
		return err
	}
	if !zoneRe.MatchString(region) || !nameRe.MatchString(id) {
		return invalid("instance_id", "gcp: %q in %q is not an instance", id, region)
	}
	var op operation
	err = p.c.do(ctx, a, "compute", http.MethodDelete, "projects/"+a.project+"/zones/"+region+"/instances/"+id, nil, nil, &op)
	if statusOf(err) == 404 {
		return nil
	}
	if err != nil {
		return classify(err)
	}
	switch err := p.wait(ctx, a, region, op); {
	case err == nil, reasonOf(err) == "RESOURCE_NOT_FOUND":
		return nil
	case errors.Is(err, errOpRunning):
		return apiv1.NewError(apiv1.CodeUnavailable, "gcp compute: deletion of "+id+" still in progress")
	default:
		return classify(err)
	}
}

// resolve reads one image, or the latest of a family (images.get,
// images.getFromFamily): OS, architecture, minimum disk size. Unknown or
// unreadable images fail bound to the image field.
func (p *Provider) resolve(ctx context.Context, a *account, ref imageRef) (gceImage, error) {
	var im gceImage
	shown := ref.project + ":" + ref.name
	if ref.family != "" {
		shown = ref.project + " family " + ref.family
	}
	err := p.c.do(ctx, a, "compute", http.MethodGet, ref.path(), nil, nil, &im)
	switch {
	case statusOf(err) == 404:
		return im, invalid("image", "gcp: image %s does not exist", shown)
	case statusOf(err) == 403 && ref.project != a.project && !serviceDisabled(err):
		return im, invalid("image", "gcp: image %s is not readable by this service account (another project's image must be shared with it)", shown)
	case err != nil:
		return im, classify(err)
	case !im.usable() || !nameRe.MatchString(im.Name):
		return im, invalid("image", "gcp: image %s is not available (%s)", shown, cmp.Or(im.deprecation(), im.Status))
	}
	im.project = ref.project
	return im, nil
}

// sortedKeys returns m's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

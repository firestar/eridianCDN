// Package gcp is the Google Compute Engine provisioning adapter (card 33).
// It speaks the Compute Engine, Cloud Resource Manager and Cloud Billing
// Catalog REST APIs directly over HTTPS with a service-account key (signed
// JWT exchanged for an OAuth access token; no SDK): zones, Ubuntu/Windows/
// own images, machine types with on-demand list prices, subnetworks,
// pd-balanced boot disks, labels and a startup script that enrolls the
// agent.
//
// Every call may be retried: the instance name derives from the engine's
// token, so a lost insert response or a retry answers alreadyExists and the
// existing instance is returned, and Find locates it by name. Tests run
// against a mocked API; this package never creates anything by itself.
package gcp

import (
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/cloud"
)

// Credential is the credential file format (controller.cloud.credentials
// file for provider "gcp"): a service account key file as downloaded from
// Google Cloud, optionally with the Meridian fields below added. Readable
// only by the controller's user.
type Credential struct {
	Type         string `json:"type"` // "service_account"
	ProjectID    string `json:"project_id"`
	PrivateKeyID string `json:"private_key_id"`
	PrivateKey   string `json:"private_key"`
	ClientEmail  string `json:"client_email"`
	// Project is where instances are created (default project_id).
	Project string `json:"project,omitempty"`
	// Zones limits the catalog (default: every zone that is UP). Listing
	// only the zones in use keeps the catalog small.
	Zones []string `json:"zones,omitempty"`
	// MachineTypes offered (default DefaultMachineTypes).
	MachineTypes []string `json:"machine_types,omitempty"`
	// NoExternalIP creates instances without an ephemeral public address
	// (the subnetwork then needs Cloud NAT or a route to the controller).
	NoExternalIP bool `json:"no_external_ip,omitempty"`
}

// DefaultMachineTypes are the sizes offered when the credential file names
// none: general-purpose families that boot from pd-balanced, x86 and Arm
// (T2A).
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
		accounts: map[string]*account{}, catalog: map[string]cachedCatalog{}, prices: map[string]cachedPrices{}}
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
	bad := func(why string) (*account, error) {
		return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "gcp credential %s: %s", cred.Ref, why))
	}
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
			return bad(fmt.Sprintf("zones: %q is not a zone name", z))
		}
	}
	for _, t := range c.MachineTypes {
		if !machineTypeRe.MatchString(t) {
			return bad(fmt.Sprintf("machine_types: %q is not a machine type", t))
		}
	}
	if len(c.MachineTypes) == 0 {
		c.MachineTypes = DefaultMachineTypes
	}
	c.PrivateKey = "" // keep only the parsed key
	return &account{Credential: c, project: project, key: rk}, nil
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
// project (checked with testIamPermissions).
var requiredPermissions = []string{
	"compute.projects.get", "compute.zones.list", "compute.machineTypes.list", "compute.images.list",
	"compute.images.get", "compute.images.useReadOnly", "compute.subnetworks.list", "compute.subnetworks.use",
	"compute.subnetworks.useExternalIp", "compute.instances.create", "compute.instances.get",
	"compute.instances.delete", "compute.instances.setMetadata", "compute.instances.setLabels",
	"compute.disks.create", "compute.disks.setLabels", "compute.zoneOperations.get",
}

// Validate mints an access token from the key, asks Cloud Resource Manager
// which required permissions the service account holds on the project,
// and checks that the Compute Engine and Cloud Billing APIs answer.
// Nothing is created.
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
	switch {
	case serviceDisabled(err):
		acc.Missing = append(acc.Missing, "service:cloudresourcemanager.googleapis.com")
	case err != nil:
		return cloud.Access{}, classify(err)
	default:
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
	switch {
	case serviceDisabled(err):
		acc.Missing = append(acc.Missing, "service:compute.googleapis.com")
	case statusOf(err) == 403:
		// compute.projects.get is reported by testIamPermissions.
	case err != nil:
		return cloud.Access{}, classify(err)
	}
	err = p.c.do(ctx, a, "billing", http.MethodGet, "services/"+computeServiceID+"/skus",
		url.Values{"pageSize": {"1"}, "currencyCode": {"USD"}}, nil, &skuPage{})
	switch {
	case serviceDisabled(err):
		acc.Missing = append(acc.Missing, "service:cloudbilling.googleapis.com")
	case statusOf(err) == 403:
		acc.Missing = append(acc.Missing, "cloudbilling.googleapis.com catalog read")
	case err != nil:
		return cloud.Access{}, classify(err)
	}
	return acc, nil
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

func parseImageID(id string) (project, name string, ok bool) {
	project, name, ok = strings.Cut(id, ":")
	return project, name, ok && projectRe.MatchString(project) && nameRe.MatchString(name)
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

const tokenLabel = "meridian-token"

func invalid(field, format string, a ...any) error {
	return cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, format, a...).WithField(field))
}

// Compute Engine request bodies.
type insertBody struct {
	Name              string            `json:"name"`
	MachineType       string            `json:"machineType"`
	Labels            map[string]string `json:"labels"`
	Disks             []attachedDisk    `json:"disks"`
	NetworkInterfaces []networkIface    `json:"networkInterfaces"`
	Metadata          metadata          `json:"metadata"`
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
	Items []metadataItem `json:"items"`
}

type metadataItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Create inserts one instance: pd-balanced boot disk deleted with the
// instance, the subnetwork (ephemeral public IP unless no_external_ip),
// labels, no service account, and the startup script. It waits for the
// zone operation so quota and capacity errors surface here.
func (p *Provider) Create(ctx context.Context, cred cloud.Credential, req cloud.CreateRequest) (cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Instance{}, err
	}
	size, sizeOK := parseSize(req.Size)
	imgProject, imgName, imgOK := parseImageID(req.Image)
	netRegion, subnet, netOK := parseNetworkID(req.Network)
	name := instanceName(req.Token)
	switch {
	case !zoneRe.MatchString(req.Region):
		return cloud.Instance{}, invalid("region", "gcp: %q is not a zone", req.Region)
	case !sizeOK || size.Zone != req.Region:
		return cloud.Instance{}, invalid("size", "gcp: size %q is not offered in %s", req.Size, req.Region)
	case !imgOK:
		return cloud.Instance{}, invalid("image", "gcp: %q is not an image (<project>:<name>)", req.Image)
	case !netOK || netRegion != zoneRegion(req.Region):
		return cloud.Instance{}, invalid("network", "gcp: %q is not a subnetwork in %s", req.Network, zoneRegion(req.Region))
	case req.Token == "" || name == "":
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "gcp: idempotency token required"))
	}
	img, err := p.image(ctx, a, imgProject, imgName)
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
		labels["meridian-name"] = labelValue(req.Name)
	}
	nic := networkIface{Subnetwork: "regions/" + netRegion + "/subnetworks/" + subnet}
	if !a.NoExternalIP {
		nic.AccessConfigs = []accessConfig{{Type: "ONE_TO_ONE_NAT", Name: "External NAT"}}
	}
	body := insertBody{
		Name: name, MachineType: "zones/" + req.Region + "/machineTypes/" + size.Type, Labels: labels,
		Disks: []attachedDisk{{Boot: true, AutoDelete: true, InitializeParams: diskParams{
			SourceImage: "projects/" + imgProject + "/global/images/" + imgName, DiskSizeGb: strconv.Itoa(req.DiskGiB),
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
			return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "gcp compute: instance name %s is taken by an instance Meridian did not create", name))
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
	NetworkInterfaces []struct {
		NetworkIP     string `json:"networkIP"`
		AccessConfigs []struct {
			NatIP string `json:"natIP"`
		} `json:"accessConfigs"`
	} `json:"networkInterfaces"`
}

func (g gceInstance) instance() cloud.Instance {
	inst := cloud.Instance{ID: g.Name}
	for _, n := range g.NetworkInterfaces {
		for _, ac := range n.AccessConfigs {
			if inst.Address == "" && ac.NatIP != "" {
				inst.Address = ac.NatIP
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

// image reads one image (OS, architecture, minimum disk size).
func (p *Provider) image(ctx context.Context, a *account, project, name string) (gceImage, error) {
	var im gceImage
	err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+project+"/global/images/"+name, nil, nil, &im)
	if statusOf(err) == 404 {
		return im, invalid("image", "gcp: image %s:%s does not exist", project, name)
	}
	if err != nil {
		return im, classify(err)
	}
	if !im.usable() {
		return im, invalid("image", "gcp: image %s:%s is not available (%s)", project, name, im.Status)
	}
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

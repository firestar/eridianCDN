// Package aws is the Amazon EC2 provisioning adapter (cards 31, CS2). It
// speaks the EC2, STS and SSM APIs and the Price List Query API directly
// over HTTPS with Signature Version 4 (no SDK).
//
// Catalog v2 (cloud.RegionalProvider) lists every region the account can
// see (opt-in regions it has not enabled as unavailable), every instance
// type a region offers, the latest image of each official family (Ubuntu
// LTS, Debian, Amazon Linux 2023, RHEL, Rocky, AlmaLinux, SUSE, Windows
// Server Full and Core) plus the account's own and shared AMIs, and the
// subnets labelled public or private. Prices load separately.
//
// Create launches one instance into the chosen subnet with the managed
// security groups of its roles (eridian-nodes-agent/-lookup/-edge, created
// or reused per VPC and never deleted), the controller access group
// eridian-nodes-control (SSH/WinRM and the node control listener from the
// controller's egress addresses only, card PD2), a gp3 encrypted boot
// disk, tag-on-create and first-boot user data that only lets the
// controller in with a one-time credential. HostKeys reads the SSH host
// key fingerprints the instance printed on its console
// (ec2:GetConsoleOutput) so the controller pins them before connecting.
//
// Every call may be retried: RunInstances carries the engine's token as
// its ClientToken, so a lost response or retry returns the same instance,
// and Find locates it by that token. Tests run against a mocked API; this
// package never launches anything by itself.
package aws

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
// file for provider "aws"), readable only by the controller's user.
type Credential struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token,omitempty"`
	// Regions limits the catalog (default: every region the account can
	// see; account-wide calls then go to us-east-1). Deprecated: the engine
	// strips it before calling the adapter, so accounts see every region
	// and allowed_regions is the limit; only direct adapter use sets it.
	Regions []string `json:"regions,omitempty"`
	// InstanceTypes, when set, is an allow-list of the instance types
	// offered (exact names). Empty: every type each region offers (the
	// v1 one-shot catalog then lists DefaultInstanceTypes). Deprecated (ST2
	// gap): the engine strips it before calling the adapter and moves it to
	// the account's allowed_sizes; only direct adapter use still sets it.
	InstanceTypes []string `json:"instance_types,omitempty"`
}

// DefaultInstanceTypes is the short list the v1 one-shot catalog
// (GET …/catalog, every region in one response) offers when the
// credential names no instance types. Catalog v2 lists every type.
var DefaultInstanceTypes = []string{
	"t3.small", "t3.medium", "t3.large", "t3.xlarge",
	"t4g.small", "t4g.medium", "t4g.large", "t4g.xlarge",
	"m7i.large", "m7i.xlarge", "m7i.2xlarge",
	"m7g.large", "m7g.xlarge", "m7g.2xlarge",
	"c7i.large", "c7i.xlarge", "c7g.large", "c7g.xlarge",
}

// Options configures the adapter. Zero values are production defaults.
type Options struct {
	Logger *slog.Logger
	// HTTPClient sends requests (default: 30s timeout).
	HTTPClient *http.Client
	// Endpoint returns the base URL for service ("ec2", "sts", "ssm",
	// "pricing") in region. Tests point it at a mock; default is the
	// public endpoint.
	Endpoint func(service, region string) string
	Now      func() time.Time
	// Attempts per request for transient failures (default 4).
	Attempts int
	// Backoff before the first retry, doubling (default 300ms).
	Backoff time.Duration
	// CatalogTTL caches v1 catalogs per credential (default 10m); their
	// prices are cached for PriceTTL (default 24h). Catalog v2 is cached
	// by the engine, not here.
	CatalogTTL time.Duration
	PriceTTL   time.Duration
	// VisibleAfter is how long a created instance may be missing from
	// DescribeInstances (EC2 is eventually consistent) before Get reports
	// it gone (default 5m).
	VisibleAfter time.Duration
	// Concurrency bounds regions read at once (default 8).
	Concurrency int
}

// Provider is the AWS adapter.
type Provider struct {
	opts Options
	c    *client
	log  *slog.Logger

	mu      sync.Mutex
	catalog map[string]cachedCatalog // v1, by credential hash
	prices  map[string]cachedPrices  // v1, by credential hash + region
	created map[string]time.Time     // instance ID -> created (eventual consistency)
}

var (
	_ cloud.Provider         = (*Provider)(nil)
	_ cloud.RegionalProvider = (*Provider)(nil)
)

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
	if opts.VisibleAfter <= 0 {
		opts.VisibleAfter = 5 * time.Minute
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 8
	}
	return &Provider{opts: opts, log: opts.Logger,
		c:       &client{http: opts.HTTPClient, endpoint: opts.Endpoint, now: opts.Now, attempts: opts.Attempts, backoff: opts.Backoff},
		catalog: map[string]cachedCatalog{}, prices: map[string]cachedPrices{}, created: map[string]time.Time{}}
}

func (p *Provider) Name() apiv1.CloudProvider { return apiv1.CloudAWS }

// RegionPattern is the shape of an AWS region name.
const RegionPattern = `^[a-z]{2}(-[a-z]+)+-[0-9]$`

var (
	regionRe       = regexp.MustCompile(RegionPattern)
	instanceTypeRe = regexp.MustCompile(`^[a-z][a-z0-9-]*\.[a-z0-9-]+$`)
	amiRe          = regexp.MustCompile(`^ami-[0-9a-f]{8,17}$`)
	subnetRe       = regexp.MustCompile(`^subnet-[0-9a-f]{8,17}$`)
	vpcRe          = regexp.MustCompile(`^vpc-[0-9a-f]{8,17}$`)
	groupRe        = regexp.MustCompile(`^sg-[0-9a-f]{8,17}$`)
	instanceIDRe   = regexp.MustCompile(`^i-[0-9a-f]{8,17}$`)
	accessKeyRe    = regexp.MustCompile(`^[A-Z0-9]{16,128}$`)
	accountRe      = regexp.MustCompile(`^[0-9]{12}$`)
)

func parseCredential(cred cloud.Credential) (Credential, keys, error) {
	var c Credential
	bad := func(field, why string) (Credential, keys, error) {
		return c, keys{}, cloud.CredentialError(apiv1.CloudAWS, cred.Ref, field, why)
	}
	if err := json.Unmarshal(cred.Data, &c); err != nil {
		return bad("", "not a JSON object with access_key_id and secret_access_key")
	}
	if !accessKeyRe.MatchString(c.AccessKeyID) {
		return bad("access_key_id", "access_key_id missing or malformed (AKIA… for an IAM user, ASIA… for temporary keys)")
	}
	if len(c.SecretAccessKey) < 16 || strings.ContainsAny(c.SecretAccessKey, " \r\n\t") {
		return bad("secret_access_key", "secret_access_key missing or malformed")
	}
	for _, r := range c.Regions {
		if !regionRe.MatchString(r) {
			return bad("regions", fmt.Sprintf("regions: %q is not a region name (for example us-east-1)", r))
		}
	}
	for _, t := range c.InstanceTypes {
		if !instanceTypeRe.MatchString(t) {
			return bad("instance_types", fmt.Sprintf("instance_types: %q is not an instance type", t))
		}
	}
	return c, keys{AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken}, nil
}

// homeRegion is where account-wide calls (STS, DescribeRegions, SSM
// region names) go.
func homeRegion(c Credential) string {
	if len(c.Regions) > 0 {
		return c.Regions[0]
	}
	return "us-east-1"
}

// Permissions the adapter needs (IAM actions), in the order Validate
// reports them. sts:GetCallerIdentity needs no permission and is not
// listed.
var requiredActions = []string{
	"ec2:DescribeRegions", "ec2:DescribeImages", "ec2:DescribeInstanceTypes", "ec2:DescribeInstanceTypeOfferings",
	"ec2:DescribeSubnets", "ec2:DescribeRouteTables",
	"ec2:DescribeSecurityGroups", "ec2:CreateSecurityGroup", "ec2:AuthorizeSecurityGroupIngress", "ec2:RevokeSecurityGroupIngress",
	"ec2:DescribeInstances", "ec2:GetConsoleOutput", "ec2:RunInstances", "ec2:CreateTags", "ec2:TerminateInstances",
	"ssm:GetParameters", "pricing:GetProducts",
}

// RequiredPermissions lists the IAM actions the adapter needs, in the
// order Validate reports them. The console guide's list and policy JSON
// are checked against it (web/src/cloud/guides/permissions.json).
func RequiredPermissions() []string { return append([]string(nil), requiredActions...) }

// sizeRef is a catalog size ID: "<instance type>@<region>" for Linux
// prices, with ".windows" appended for license-included Windows prices.
type sizeRef struct {
	Type, Region, OS string
}

func (s sizeRef) id() string {
	id := s.Type + "@" + s.Region
	if s.OS == "windows" {
		id += ".windows"
	}
	return id
}

func parseSize(id string) (sizeRef, bool) {
	t, rest, ok := strings.Cut(id, "@")
	if !ok || !instanceTypeRe.MatchString(t) {
		return sizeRef{}, false
	}
	os := "linux"
	if r, ok := strings.CutSuffix(rest, ".windows"); ok {
		rest, os = r, "windows"
	}
	if !regionRe.MatchString(rest) {
		return sizeRef{}, false
	}
	return sizeRef{Type: t, Region: rest, OS: os}, true
}

func invalid(field, format string, a ...any) error {
	return cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, format, a...).WithField(field))
}

// Create launches one instance with RunInstances. ClientToken = req.Token
// makes it idempotent: AWS returns the instance an earlier call with the
// same token launched.
func (p *Provider) Create(ctx context.Context, cred cloud.Credential, req cloud.CreateRequest) (cloud.Instance, error) {
	_, k, err := parseCredential(cred)
	if err != nil {
		return cloud.Instance{}, err
	}
	size, ok := parseSize(req.Size)
	switch {
	case !regionRe.MatchString(req.Region):
		return cloud.Instance{}, invalid("region", "aws: %q is not a region", req.Region)
	case !ok || size.Region != req.Region:
		return cloud.Instance{}, invalid("size", "aws: size %q is not offered in %s", req.Size, req.Region)
	case !amiRe.MatchString(req.Image):
		return cloud.Instance{}, invalid("image", "aws: %q is not an AMI ID", req.Image)
	case !subnetRe.MatchString(req.Network):
		return cloud.Instance{}, invalid("network", "aws: %q is not a subnet ID", req.Network)
	case req.Token == "" || len(req.Token) > 64:
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "aws: client token must be 1-64 characters"))
	}
	img, err := p.image(ctx, k, req.Region, req.Image)
	if err != nil {
		return cloud.Instance{}, err
	}
	if img.os() != size.OS {
		return cloud.Instance{}, invalid("size", "aws: size %q is priced for %s but image %s runs %s", req.Size, size.OS, req.Image, img.os())
	}
	if min := img.rootSize(); req.DiskGiB < min {
		return cloud.Instance{}, invalid("disk_gib", "aws: image %s needs a boot disk of at least %d GiB", req.Image, min)
	}
	var userData string
	if size.OS == "windows" {
		userData, err = cloud.WindowsUserData(req.Bootstrap)
	} else {
		userData, err = cloud.LinuxUserData(req.Bootstrap)
	}
	if err != nil {
		return cloud.Instance{}, err
	}
	if len(userData) > 16<<10 {
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInvalidArgument, "aws: bootstrap script exceeds the 16 KiB user data limit"))
	}
	sub, err := p.subnet(ctx, k, req.Region, req.Network)
	if err != nil {
		return cloud.Instance{}, err
	}
	groups, err := p.ensureGroups(ctx, k, req.Region, sub.VPC, req.Bootstrap.Roles)
	if err != nil {
		return cloud.Instance{}, err
	}
	// Card PD2: the controller's own access (admin port and control
	// listener from its egress addresses only) and, when asked, 80/443
	// on edges.
	ctl, err := p.ensureControl(ctx, k, req.Region, sub.VPC, size.OS, req.Control)
	if err != nil {
		return cloud.Instance{}, err
	}
	groups = append(groups, ctl)
	if req.Web && slices.Contains(req.Bootstrap.Roles, apiv1.RoleEdge) {
		web, err := p.ensureWeb(ctx, k, req.Region, sub.VPC)
		if err != nil {
			return cloud.Instance{}, err
		}
		groups = append(groups, web)
	}
	v := url.Values{
		"Action": {"RunInstances"}, "ClientToken": {req.Token}, "ImageId": {req.Image}, "InstanceType": {size.Type},
		"MinCount": {"1"}, "MaxCount": {"1"},
		"UserData":                                     {base64.StdEncoding.EncodeToString([]byte(userData))},
		"NetworkInterface.1.DeviceIndex":               {"0"},
		"NetworkInterface.1.SubnetId":                  {req.Network},
		"NetworkInterface.1.DeleteOnTermination":       {"true"},
		"BlockDeviceMapping.1.DeviceName":              {img.RootDeviceName},
		"BlockDeviceMapping.1.Ebs.VolumeSize":          {strconv.Itoa(req.DiskGiB)},
		"BlockDeviceMapping.1.Ebs.VolumeType":          {"gp3"},
		"BlockDeviceMapping.1.Ebs.DeleteOnTermination": {"true"},
		"BlockDeviceMapping.1.Ebs.Encrypted":           {"true"},
		"MetadataOptions.HttpTokens":                   {"required"},
		"MetadataOptions.HttpEndpoint":                 {"enabled"},
	}
	for i, g := range groups {
		v.Set(fmt.Sprintf("NetworkInterface.1.SecurityGroupId.%d", i+1), g)
	}
	// A public subnet gets a public IPv4 address even when its
	// auto-assign setting is off (clients and peers must reach the
	// server); a private one never does. Unknown routing keeps the
	// subnet's own setting.
	switch sub.Route {
	case routePublic:
		v.Set("NetworkInterface.1.AssociatePublicIpAddress", "true")
	case routeEgress, routeNone:
		v.Set("NetworkInterface.1.AssociatePublicIpAddress", "false")
	}
	tags := map[string]string{"Name": req.Name, "eridian-token": req.Token}
	for key, val := range req.Tags {
		tags[key] = val
	}
	setTags(v, tags, "instance", "volume")
	var out struct {
		Instances []xmlInstance `xml:"instancesSet>item"`
	}
	err = p.c.query(ctx, k, "ec2", req.Region, v, &out)
	if codeOf(err) == "IdempotentParameterMismatch" {
		// The token already launched an instance (with an earlier
		// bootstrap); keep that one rather than launching another.
		if inst, ferr := p.find(ctx, k, req.Region, req.Token); ferr == nil && inst != nil {
			return *inst, nil
		}
	}
	if codeOf(err) == "OptInRequired" && img.marketplace() {
		return cloud.Instance{}, invalid("image", "aws: image %s is an AWS Marketplace product (%s); subscribe to it in AWS Marketplace with this account, then provision again",
			req.Image, img.productCode())
	}
	if err != nil {
		return cloud.Instance{}, classifyAction(err, "ec2:RunInstances")
	}
	if len(out.Instances) != 1 || !instanceIDRe.MatchString(out.Instances[0].ID) {
		return cloud.Instance{}, apiv1.NewError(apiv1.CodeUnavailable, "aws ec2: RunInstances returned no instance")
	}
	inst := out.Instances[0].instance()
	p.mu.Lock()
	p.created[inst.ID] = p.opts.Now()
	p.mu.Unlock()
	return inst, nil
}

// setTags adds TagSpecification entries (tag-on-create) for each
// resource type.
func setTags(v url.Values, tags map[string]string, resourceTypes ...string) {
	names := make([]string, 0, len(tags))
	for n := range tags {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, rt := range resourceTypes {
		pre := fmt.Sprintf("TagSpecification.%d.", i+1)
		v.Set(pre+"ResourceType", rt)
		for j, n := range names {
			v.Set(fmt.Sprintf("%sTag.%d.Key", pre, j+1), n)
			v.Set(fmt.Sprintf("%sTag.%d.Value", pre, j+1), tags[n])
		}
	}
}

// Find returns the instance launched with token (ClientToken), nil if none
// or it is already terminated.
func (p *Provider) Find(ctx context.Context, cred cloud.Credential, region, token string) (*cloud.Instance, error) {
	_, k, err := parseCredential(cred)
	if err != nil {
		return nil, err
	}
	if !regionRe.MatchString(region) {
		return nil, invalid("region", "aws: %q is not a region", region)
	}
	inst, err := p.find(ctx, k, region, token)
	return inst, classifyAction(err, "ec2:DescribeInstances")
}

func (p *Provider) find(ctx context.Context, k keys, region, token string) (*cloud.Instance, error) {
	insts, err := p.describe(ctx, k, region, url.Values{"Filter.1.Name": {"client-token"}, "Filter.1.Value.1": {token}})
	if err != nil {
		return nil, err
	}
	for _, x := range insts {
		if x.ClientToken == token && x.State != "terminated" {
			inst := x.instance()
			return &inst, nil
		}
	}
	return nil, nil
}

// Get returns the instance, nil once it no longer exists.
func (p *Provider) Get(ctx context.Context, cred cloud.Credential, region, id string) (*cloud.Instance, error) {
	_, k, err := parseCredential(cred)
	if err != nil {
		return nil, err
	}
	if !regionRe.MatchString(region) || !instanceIDRe.MatchString(id) {
		return nil, invalid("instance_id", "aws: %q in %q is not an instance", id, region)
	}
	insts, err := p.describe(ctx, k, region, url.Values{"InstanceId.1": {id}})
	if codeOf(err) == "InvalidInstanceID.NotFound" || (err == nil && len(insts) == 0) {
		p.mu.Lock()
		at, recent := p.created[id]
		p.mu.Unlock()
		if recent && p.opts.Now().Sub(at) < p.opts.VisibleAfter {
			// Launched moments ago; DescribeInstances has not caught up.
			return &cloud.Instance{ID: id, State: cloud.InstancePending}, nil
		}
		return nil, nil
	}
	if err != nil {
		return nil, classifyAction(err, "ec2:DescribeInstances")
	}
	inst := insts[0].instance()
	return &inst, nil
}

// Delete terminates the instance; its gp3 boot volume and network
// interface are deleted with it (DeleteOnTermination). The managed
// security groups are shared by every server in the VPC and kept. An
// instance that no longer exists succeeds.
func (p *Provider) Delete(ctx context.Context, cred cloud.Credential, region, id string) error {
	_, k, err := parseCredential(cred)
	if err != nil {
		return err
	}
	if !regionRe.MatchString(region) || !instanceIDRe.MatchString(id) {
		return invalid("instance_id", "aws: %q in %q is not an instance", id, region)
	}
	err = p.c.query(ctx, k, "ec2", region, url.Values{"Action": {"TerminateInstances"}, "InstanceId.1": {id}}, nil)
	if codeOf(err) == "InvalidInstanceID.NotFound" {
		err = nil
	}
	if err == nil {
		p.mu.Lock()
		delete(p.created, id)
		p.mu.Unlock()
	}
	return classifyAction(err, "ec2:TerminateInstances")
}

type xmlInstance struct {
	ID          string `xml:"instanceId"`
	State       string `xml:"instanceState>name"`
	Reason      string `xml:"stateReason>code"`
	PrivateIP   string `xml:"privateIpAddress"`
	PublicIP    string `xml:"ipAddress"`
	ClientToken string `xml:"clientToken"`
	Platform    string `xml:"platform"` // "windows" for Windows instances
}

func (x xmlInstance) instance() cloud.Instance {
	inst := cloud.Instance{ID: x.ID, Address: x.PublicIP, Public: x.PublicIP != "", OS: "linux"}
	if x.Platform == "windows" {
		inst.OS = "windows"
	}
	if inst.Address == "" {
		inst.Address = x.PrivateIP
	}
	switch x.State {
	case "pending", "":
		inst.State = cloud.InstancePending
	case "running":
		inst.State = cloud.InstanceRunning
	default: // shutting-down, terminated, stopping, stopped
		inst.State = cloud.InstanceTerminated
		if (strings.HasPrefix(x.Reason, "Server.") || strings.HasPrefix(x.Reason, "Client.")) &&
			x.Reason != "Client.UserInitiatedShutdown" && x.Reason != "Client.InstanceInitiatedShutdown" {
			inst.State = cloud.InstanceFailed
		}
	}
	return inst
}

func (p *Provider) describe(ctx context.Context, k keys, region string, filter url.Values) ([]xmlInstance, error) {
	var all []xmlInstance
	next := ""
	for range 20 {
		v := url.Values{"Action": {"DescribeInstances"}}
		for key, vals := range filter {
			v[key] = vals
		}
		if next != "" {
			v.Set("NextToken", next)
		}
		var out struct {
			Instances []xmlInstance `xml:"reservationSet>item>instancesSet>item"`
			Next      string        `xml:"nextToken"`
		}
		if err := p.c.query(ctx, k, "ec2", region, v, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Instances...)
		if next = out.Next; next == "" {
			break
		}
	}
	return all, nil
}

var errNoImage = errors.New("image not found")

// image reads one AMI (root device and size, platform, product codes).
func (p *Provider) image(ctx context.Context, k keys, region, id string) (xmlImage, error) {
	var out struct {
		Images []xmlImage `xml:"imagesSet>item"`
	}
	err := p.c.query(ctx, k, "ec2", region, url.Values{"Action": {"DescribeImages"}, "ImageId.1": {id}}, &out)
	switch codeOf(err) {
	case "InvalidAMIID.NotFound", "InvalidAMIID.Unavailable", "InvalidAMIID.Malformed":
		return xmlImage{}, invalid("image", "aws: image %s is not available in %s: %v", id, region, errNoImage)
	}
	if err != nil {
		return xmlImage{}, inRegion(region, "ec2:DescribeImages", err)
	}
	if len(out.Images) != 1 || out.Images[0].RootDeviceName == "" {
		return xmlImage{}, invalid("image", "aws: image %s is not available in %s: %v", id, region, errNoImage)
	}
	if st := out.Images[0].State; st != "" && st != "available" {
		return xmlImage{}, invalid("image", "aws: image %s in %s is %s, not available", id, region, st)
	}
	return out.Images[0], nil
}

// ---- console host keys (card PD2) ----

var _ cloud.HostKeyReader = (*Provider)(nil)

// HostKeys reads the instance's console output (ec2:GetConsoleOutput) and
// returns the SSH host key fingerprints its first-boot script printed;
// nil while it has not printed them. It asks for the latest output
// (Latest=true, Nitro instances): the default buffered snapshot is only
// posted after a state change and stays empty for many minutes after
// launch, which made every AWS server fall back to first-use pinning
// after cloud.reach_timeout. Instance types without it (Xen) answer
// UnsupportedOperation and are read buffered.
func (p *Provider) HostKeys(ctx context.Context, cred cloud.Credential, region, id string) ([]string, error) {
	_, k, err := parseCredential(cred)
	if err != nil {
		return nil, err
	}
	if !regionRe.MatchString(region) || !instanceIDRe.MatchString(id) {
		return nil, invalid("instance_id", "aws: %q in %q is not an instance", id, region)
	}
	var out struct {
		Output string `xml:"output"`
	}
	q := url.Values{"Action": {"GetConsoleOutput"}, "InstanceId": {id}, "Latest": {"true"}}
	err = p.c.query(ctx, k, "ec2", region, q, &out)
	if codeOf(err) == "UnsupportedOperation" {
		q.Del("Latest")
		err = p.c.query(ctx, k, "ec2", region, q, &out)
	}
	if err != nil {
		return nil, classifyAction(err, "ec2:GetConsoleOutput")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out.Output))
	if err != nil {
		return nil, nil
	}
	return cloud.ParseHostKeys(string(raw)), nil
}
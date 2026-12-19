// Package aws is the Amazon EC2 provisioning adapter (card 31). It speaks
// the EC2 and STS query APIs and the Price List Query API directly over
// HTTPS with Signature Version 4 (no SDK): regions, Ubuntu/Windows/own
// AMIs, instance types with on-demand list prices, subnets, gp3 boot
// disks, tag-on-create and first-boot user data that enrolls the agent.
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/cloud"
)

// Credential is the credential file format (controller.cloud.credentials
// file for provider "aws"), readable only by the controller's user.
type Credential struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token,omitempty"`
	// Regions limits the catalog (default: every region enabled for the
	// account). Listing only the regions in use keeps catalog reads fast.
	Regions []string `json:"regions,omitempty"`
	// InstanceTypes offered (default DefaultInstanceTypes).
	InstanceTypes []string `json:"instance_types,omitempty"`
}

// DefaultInstanceTypes are the sizes offered when the credential file
// names none: current general-purpose and compute families, x86 and
// Graviton.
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
	// Endpoint returns the base URL for service ("ec2", "sts", "pricing")
	// in region. Tests point it at a mock; default is the public endpoint.
	Endpoint func(service, region string) string
	Now      func() time.Time
	// Attempts per request for transient failures (default 4).
	Attempts int
	// Backoff before the first retry, doubling (default 300ms).
	Backoff time.Duration
	// CatalogTTL caches catalogs per credential (default 10m); prices are
	// cached for PriceTTL (default 24h).
	CatalogTTL time.Duration
	PriceTTL   time.Duration
	// VisibleAfter is how long a created instance may be missing from
	// DescribeInstances (EC2 is eventually consistent) before Get reports
	// it gone (default 5m).
	VisibleAfter time.Duration
	// Concurrency bounds regions read at once (default 4).
	Concurrency int
}

// Provider is the AWS adapter.
type Provider struct {
	opts Options
	c    *client
	log  *slog.Logger

	mu      sync.Mutex
	catalog map[string]cachedCatalog // by credential hash
	prices  map[string]cachedPrices  // by credential hash + region
	created map[string]time.Time     // instance ID -> created (eventual consistency)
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
	if opts.VisibleAfter <= 0 {
		opts.VisibleAfter = 5 * time.Minute
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 4
	}
	return &Provider{opts: opts, log: opts.Logger,
		c:       &client{http: opts.HTTPClient, endpoint: opts.Endpoint, now: opts.Now, attempts: opts.Attempts, backoff: opts.Backoff},
		catalog: map[string]cachedCatalog{}, prices: map[string]cachedPrices{}, created: map[string]time.Time{}}
}

func (p *Provider) Name() apiv1.CloudProvider { return apiv1.CloudAWS }

var (
	regionRe       = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
	instanceTypeRe = regexp.MustCompile(`^[a-z][a-z0-9-]*\.[a-z0-9]+$`)
	amiRe          = regexp.MustCompile(`^ami-[0-9a-f]{8,17}$`)
	subnetRe       = regexp.MustCompile(`^subnet-[0-9a-f]{8,17}$`)
	instanceIDRe   = regexp.MustCompile(`^i-[0-9a-f]{8,17}$`)
	accessKeyRe    = regexp.MustCompile(`^[A-Z0-9]{16,128}$`)
	accountRe      = regexp.MustCompile(`^[0-9]{12}$`)
)

func parseCredential(cred cloud.Credential) (Credential, keys, error) {
	var c Credential
	bad := func(why string) (Credential, keys, error) {
		return c, keys{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "aws credential %s: %s", cred.Ref, why))
	}
	if err := json.Unmarshal(cred.Data, &c); err != nil {
		return bad("not a JSON object with access_key_id and secret_access_key")
	}
	if !accessKeyRe.MatchString(c.AccessKeyID) {
		return bad("access_key_id missing or malformed")
	}
	if len(c.SecretAccessKey) < 16 || strings.ContainsAny(c.SecretAccessKey, " \r\n\t") {
		return bad("secret_access_key missing or malformed")
	}
	for _, r := range c.Regions {
		if !regionRe.MatchString(r) {
			return bad(fmt.Sprintf("regions: %q is not a region name", r))
		}
	}
	for _, t := range c.InstanceTypes {
		if !instanceTypeRe.MatchString(t) {
			return bad(fmt.Sprintf("instance_types: %q is not an instance type", t))
		}
	}
	if len(c.InstanceTypes) == 0 {
		c.InstanceTypes = DefaultInstanceTypes
	}
	return c, keys{AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken}, nil
}

// homeRegion is where account-wide calls (STS, DescribeRegions) go.
func homeRegion(c Credential) string {
	if len(c.Regions) > 0 {
		return c.Regions[0]
	}
	return "us-east-1"
}

// Permissions the adapter needs (IAM actions).
var requiredActions = []string{
	"ec2:DescribeRegions", "ec2:DescribeImages", "ec2:DescribeInstanceTypes", "ec2:DescribeInstanceTypeOfferings",
	"ec2:DescribeSubnets", "ec2:DescribeInstances", "ec2:RunInstances", "ec2:CreateTags", "ec2:TerminateInstances",
	"pricing:GetProducts",
}

// Validate checks the keys with STS GetCallerIdentity, then probes each EC2
// action with DryRun (DryRunOperation = allowed, UnauthorizedOperation =
// missing; other answers are inconclusive and not reported) and the Price
// List API with a one-item read. Nothing is created.
func (p *Provider) Validate(ctx context.Context, cred cloud.Credential) (cloud.Access, error) {
	c, k, err := parseCredential(cred)
	if err != nil {
		return cloud.Access{}, err
	}
	region := homeRegion(c)
	var id struct {
		Account string `xml:"GetCallerIdentityResult>Account"`
	}
	if err := p.c.query(ctx, k, "sts", region, url.Values{"Action": {"GetCallerIdentity"}}, &id); err != nil {
		return cloud.Access{}, classify(err)
	}
	if !accountRe.MatchString(id.Account) {
		return cloud.Access{}, apiv1.NewError(apiv1.CodeUnavailable, "aws sts: unexpected GetCallerIdentity response")
	}
	acc := cloud.Access{ProviderAccount: id.Account}
	// A real image makes the RunInstances probe meaningful.
	image := "ami-00000000000000000"
	if imgs, err := p.publicImages(ctx, k, region); err == nil {
		for _, im := range imgs {
			if im.family == "ubuntu-amd64" {
				image = im.ImageID
			}
		}
	}
	probes := []struct {
		action string
		params url.Values
	}{
		{"ec2:DescribeRegions", url.Values{"Action": {"DescribeRegions"}}},
		{"ec2:DescribeImages", url.Values{"Action": {"DescribeImages"}, "Owner.1": {"self"}}},
		{"ec2:DescribeInstanceTypes", url.Values{"Action": {"DescribeInstanceTypes"}, "InstanceType.1": {"t3.micro"}}},
		{"ec2:DescribeInstanceTypeOfferings", url.Values{"Action": {"DescribeInstanceTypeOfferings"}}},
		{"ec2:DescribeSubnets", url.Values{"Action": {"DescribeSubnets"}}},
		{"ec2:DescribeInstances", url.Values{"Action": {"DescribeInstances"}}},
		{"ec2:RunInstances", url.Values{"Action": {"RunInstances"}, "ImageId": {image}, "InstanceType": {"t3.micro"},
			"MinCount": {"1"}, "MaxCount": {"1"}}},
		{"ec2:CreateTags", url.Values{"Action": {"CreateTags"}, "ResourceId.1": {"i-00000000000000000"},
			"Tag.1.Key": {"meridian-check"}, "Tag.1.Value": {"1"}}},
		{"ec2:TerminateInstances", url.Values{"Action": {"TerminateInstances"}, "InstanceId.1": {"i-00000000000000000"}}},
	}
	for _, pr := range probes {
		pr.params.Set("DryRun", "true")
		err := p.c.query(ctx, k, "ec2", region, pr.params, nil)
		switch code := codeOf(err); {
		case err == nil, code == "DryRunOperation":
		case code == "UnauthorizedOperation" || code == "AccessDenied":
			acc.Missing = append(acc.Missing, pr.action)
		case code == "AuthFailure" || code == "OptInRequired" || code == "Blocked":
			return cloud.Access{}, classify(err)
		case codeOf(err) == "" && !retryable(err):
			return cloud.Access{}, classify(err)
		default:
			p.log.Debug("aws permission probe inconclusive", "action", pr.action, "code", code)
		}
	}
	var out priceResponse
	err = p.c.jsonCall(ctx, k, "pricing", pricingRegion, "AWSPriceListService.GetProducts",
		priceRequest{ServiceCode: "AmazonEC2", FormatVersion: "aws_v1", MaxResults: 1,
			Filters: []priceFilter{{Type: "TERM_MATCH", Field: "regionCode", Value: region}}}, &out)
	if authCodes[codeOf(err)] {
		acc.Missing = append(acc.Missing, "pricing:GetProducts")
	} else if err != nil {
		return cloud.Access{}, classify(err)
	}
	return acc, nil
}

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
	v := url.Values{
		"Action": {"RunInstances"}, "ClientToken": {req.Token}, "ImageId": {req.Image}, "InstanceType": {size.Type},
		"MinCount": {"1"}, "MaxCount": {"1"}, "SubnetId": {req.Network},
		"UserData":                                     {base64.StdEncoding.EncodeToString([]byte(userData))},
		"BlockDeviceMapping.1.DeviceName":              {img.RootDeviceName},
		"BlockDeviceMapping.1.Ebs.VolumeSize":          {strconv.Itoa(req.DiskGiB)},
		"BlockDeviceMapping.1.Ebs.VolumeType":          {"gp3"},
		"BlockDeviceMapping.1.Ebs.DeleteOnTermination": {"true"},
		"BlockDeviceMapping.1.Ebs.Encrypted":           {"true"},
		"MetadataOptions.HttpTokens":                   {"required"},
		"MetadataOptions.HttpEndpoint":                 {"enabled"},
	}
	tags := map[string]string{"Name": req.Name, "meridian-token": req.Token}
	for key, val := range req.Tags {
		tags[key] = val
	}
	names := make([]string, 0, len(tags))
	for n := range tags {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, rt := range []string{"instance", "volume"} {
		pre := fmt.Sprintf("TagSpecification.%d.", i+1)
		v.Set(pre+"ResourceType", rt)
		for j, n := range names {
			v.Set(fmt.Sprintf("%sTag.%d.Key", pre, j+1), n)
			v.Set(fmt.Sprintf("%sTag.%d.Value", pre, j+1), tags[n])
		}
	}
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
	if err != nil {
		return cloud.Instance{}, classify(err)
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
	return inst, classify(err)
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
		return nil, classify(err)
	}
	inst := insts[0].instance()
	return &inst, nil
}

// Delete terminates the instance; its gp3 boot volume is deleted with it
// (DeleteOnTermination). An instance that no longer exists succeeds.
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
	return classify(err)
}

type xmlInstance struct {
	ID          string `xml:"instanceId"`
	State       string `xml:"instanceState>name"`
	Reason      string `xml:"stateReason>code"`
	PrivateIP   string `xml:"privateIpAddress"`
	PublicIP    string `xml:"ipAddress"`
	ClientToken string `xml:"clientToken"`
}

func (x xmlInstance) instance() cloud.Instance {
	inst := cloud.Instance{ID: x.ID, Address: x.PublicIP}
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

// image reads one AMI (root device and size, platform).
func (p *Provider) image(ctx context.Context, k keys, region, id string) (xmlImage, error) {
	var out struct {
		Images []xmlImage `xml:"imagesSet>item"`
	}
	err := p.c.query(ctx, k, "ec2", region, url.Values{"Action": {"DescribeImages"}, "ImageId.1": {id}}, &out)
	if err != nil {
		return xmlImage{}, classify(err)
	}
	if len(out.Images) != 1 || out.Images[0].RootDeviceName == "" {
		return xmlImage{}, invalid("image", "aws: image %s is not available in %s: %v", id, region, errNoImage)
	}
	return out.Images[0], nil
}

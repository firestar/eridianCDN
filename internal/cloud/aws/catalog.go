package aws

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/cloud"
)

// Image owners and name patterns of the public images offered (latest of
// each family per region), plus the account's own AMIs tagged
// meridian-image (for example images with Meridian preinstalled).
const (
	ownerCanonical = "099720109477"
	ownerAmazon    = "amazon"
	// ImageTag marks an account's own AMIs to offer.
	ImageTag = "meridian-image"
)

var imageFamilies = []struct {
	family, pattern, label string
}{
	{"ubuntu-amd64", "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-*", "Ubuntu 24.04 LTS"},
	{"ubuntu-arm64", "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-arm64-server-*", "Ubuntu 24.04 LTS"},
	{"windows-2022", "Windows_Server-2022-English-Full-Base-*", "Windows Server 2022"},
}

// Disk bounds for gp3 boot volumes.
const (
	diskMinGiB = 16
	diskMaxGiB = 16384
	// hoursPerMonth converts hourly list prices (AWS bills 730 h/month).
	hoursPerMonth = 730
)

// regionNames are display names; unknown regions show their ID.
var regionNames = map[string]string{
	"us-east-1": "US East (N. Virginia)", "us-east-2": "US East (Ohio)", "us-west-1": "US West (N. California)",
	"us-west-2": "US West (Oregon)", "ca-central-1": "Canada (Central)", "ca-west-1": "Canada West (Calgary)",
	"sa-east-1": "South America (São Paulo)", "mx-central-1": "Mexico (Central)",
	"eu-west-1": "Europe (Ireland)", "eu-west-2": "Europe (London)", "eu-west-3": "Europe (Paris)",
	"eu-central-1": "Europe (Frankfurt)", "eu-central-2": "Europe (Zurich)", "eu-north-1": "Europe (Stockholm)",
	"eu-south-1": "Europe (Milan)", "eu-south-2": "Europe (Spain)",
	"ap-northeast-1": "Asia Pacific (Tokyo)", "ap-northeast-2": "Asia Pacific (Seoul)", "ap-northeast-3": "Asia Pacific (Osaka)",
	"ap-southeast-1": "Asia Pacific (Singapore)", "ap-southeast-2": "Asia Pacific (Sydney)", "ap-southeast-3": "Asia Pacific (Jakarta)",
	"ap-southeast-4": "Asia Pacific (Melbourne)", "ap-southeast-5": "Asia Pacific (Malaysia)", "ap-southeast-7": "Asia Pacific (Thailand)",
	"ap-south-1": "Asia Pacific (Mumbai)", "ap-south-2": "Asia Pacific (Hyderabad)", "ap-east-1": "Asia Pacific (Hong Kong)",
	"me-south-1": "Middle East (Bahrain)", "me-central-1": "Middle East (UAE)", "il-central-1": "Israel (Tel Aviv)",
	"af-south-1": "Africa (Cape Town)",
}

type cachedCatalog struct {
	c       apiv1.CloudCatalog
	expires time.Time
}

type cachedPrices struct {
	p       regionPrices
	expires time.Time
}

// regionPrices are monthly micro-USD list prices in one region.
type regionPrices struct {
	Linux   map[string]int64 // by instance type
	Windows map[string]int64
	GP3     int64 // per GiB-month
}

type xmlImage struct {
	ImageID         string `xml:"imageId"`
	Name            string `xml:"name"`
	Description     string `xml:"description"`
	CreationDate    string `xml:"creationDate"`
	Architecture    string `xml:"architecture"`
	Platform        string `xml:"platform"`
	PlatformDetails string `xml:"platformDetails"`
	RootDeviceName  string `xml:"rootDeviceName"`
	State           string `xml:"imageState"`
	Devices         []struct {
		Name string `xml:"deviceName"`
		Size int    `xml:"ebs>volumeSize"`
	} `xml:"blockDeviceMapping>item"`
	family string
}

func (im xmlImage) os() string {
	if im.Platform == "windows" || strings.Contains(strings.ToLower(im.PlatformDetails), "windows") {
		return "windows"
	}
	return "linux"
}

func (im xmlImage) arch() string {
	switch im.Architecture {
	case "x86_64":
		return "amd64"
	case "arm64":
		return "arm64"
	}
	return im.Architecture
}

// rootSize is the smallest boot disk the image allows.
func (im xmlImage) rootSize() int {
	min := diskMinGiB
	for _, d := range im.Devices {
		if d.Name == im.RootDeviceName && d.Size > min {
			min = d.Size
		}
	}
	return min
}

func credKey(cred cloud.Credential) string {
	h := sha256.Sum256(cred.Data)
	return hex.EncodeToString(h[:])
}

// Catalog lists regions, images, sizes with on-demand list prices, subnets
// and the gp3 disk. It is cached per credential for CatalogTTL.
func (p *Provider) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	c, k, err := parseCredential(cred)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	ck := credKey(cred)
	p.mu.Lock()
	if e, ok := p.catalog[ck]; ok && p.opts.Now().Before(e.expires) {
		p.mu.Unlock()
		return e.c, nil
	}
	p.mu.Unlock()
	regions, err := p.regions(ctx, k, c)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	types, err := p.instanceTypes(ctx, k, homeRegion(c), c.InstanceTypes)
	if err != nil {
		return apiv1.CloudCatalog{}, classify(err)
	}
	type regionResult struct {
		images  []xmlImage
		offered map[string]bool
		subnets []apiv1.CloudOption
		prices  regionPrices
		err     error
	}
	results := make([]regionResult, len(regions))
	sem := make(chan struct{}, p.opts.Concurrency)
	var wg sync.WaitGroup
	for i, r := range regions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res := &results[i]
			if res.images, res.err = p.regionImages(ctx, k, r); res.err != nil {
				return
			}
			if res.offered, res.err = p.offerings(ctx, k, r, c.InstanceTypes); res.err != nil {
				return
			}
			if res.subnets, res.err = p.subnets(ctx, k, r); res.err != nil {
				return
			}
			res.prices, res.err = p.regionPrices(ctx, k, ck, r)
		}()
	}
	wg.Wait()
	out := apiv1.CloudCatalog{Currency: "USD", Regions: []apiv1.CloudRegion{}, Images: []apiv1.CloudOption{},
		Sizes: []apiv1.CloudSize{}, Networks: []apiv1.CloudOption{},
		Disk: apiv1.CloudDisk{Type: "gp3", MinGiB: diskMinGiB, MaxGiB: diskMaxGiB}}
	for i, r := range regions {
		res := results[i]
		if res.err != nil {
			return apiv1.CloudCatalog{}, classify(fmt.Errorf("%s: %w", r, res.err))
		}
		name := regionNames[r]
		if name == "" {
			name = r
		}
		out.Regions = append(out.Regions, apiv1.CloudRegion{ID: r, Name: name})
		for _, im := range res.images {
			out.Images = append(out.Images, apiv1.CloudOption{ID: im.ImageID, Name: imageLabel(im), OS: im.os(), Arch: im.arch(), Regions: []string{r}})
		}
		out.Networks = append(out.Networks, res.subnets...)
		for _, t := range c.InstanceTypes {
			info, ok := types[t]
			if !ok || !res.offered[t] {
				continue
			}
			label := fmt.Sprintf("%s · %d vCPU · %s", t, info.vcpu, memLabel(info.memMiB))
			if m, ok := res.prices.Linux[t]; ok {
				out.Sizes = append(out.Sizes, apiv1.CloudSize{ID: sizeRef{t, r, "linux"}.id(), Name: label, VCPU: info.vcpu,
					MemoryMiB: info.memMiB, Arch: info.arch, OS: "linux", MonthlyUSDMicros: m, Regions: []string{r}})
			}
			if m, ok := res.prices.Windows[t]; ok && info.arch == "amd64" {
				out.Sizes = append(out.Sizes, apiv1.CloudSize{ID: sizeRef{t, r, "windows"}.id(), Name: label + " · Windows", VCPU: info.vcpu,
					MemoryMiB: info.memMiB, Arch: info.arch, OS: "windows", MonthlyUSDMicros: m, Regions: []string{r}})
			}
		}
		// One disk price for the catalog: the highest regional gp3 price,
		// so an estimate never understates the disk cost.
		out.Disk.MonthlyUSDMicrosPerGiB = max(out.Disk.MonthlyUSDMicrosPerGiB, res.prices.GP3)
	}
	if out.Disk.MonthlyUSDMicrosPerGiB == 0 {
		return apiv1.CloudCatalog{}, apiv1.NewError(apiv1.CodeUnavailable, "aws pricing: no gp3 list price found; cannot review cost")
	}
	p.mu.Lock()
	p.catalog[ck] = cachedCatalog{c: out, expires: p.opts.Now().Add(p.opts.CatalogTTL)}
	p.mu.Unlock()
	return out, nil
}

func imageLabel(im xmlImage) string {
	switch im.family {
	case "":
		n := im.Name
		if n == "" {
			n = im.Description
		}
		return fmt.Sprintf("%s · %s (%s)", trim(n), im.arch(), im.ImageID)
	default:
		for _, f := range imageFamilies {
			if f.family == im.family {
				return fmt.Sprintf("%s · %s (%s)", f.label, im.arch(), im.ImageID)
			}
		}
	}
	return im.ImageID
}

func memLabel(mib int) string {
	if mib%1024 == 0 {
		return fmt.Sprintf("%d GiB", mib/1024)
	}
	return fmt.Sprintf("%.1f GiB", float64(mib)/1024)
}

func (p *Provider) regions(ctx context.Context, k keys, c Credential) ([]string, error) {
	var out struct {
		Regions []string `xml:"regionInfo>item>regionName"`
	}
	if err := p.c.query(ctx, k, "ec2", homeRegion(c), url.Values{"Action": {"DescribeRegions"}}, &out); err != nil {
		return nil, err
	}
	enabled := set(out.Regions...)
	var rs []string
	if len(c.Regions) > 0 {
		for _, r := range c.Regions {
			if !enabled[r] {
				return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "aws: region %s is not enabled for this account", r))
			}
			rs = append(rs, r)
		}
	} else {
		rs = out.Regions
	}
	sort.Strings(rs)
	return slicesCompact(rs), nil
}

func slicesCompact(s []string) []string {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

type typeInfo struct {
	vcpu, memMiB int
	arch         string
}

func (p *Provider) instanceTypes(ctx context.Context, k keys, region string, names []string) (map[string]typeInfo, error) {
	out := map[string]typeInfo{}
	for start := 0; start < len(names); start += 100 {
		v := url.Values{"Action": {"DescribeInstanceTypes"}}
		for i, n := range names[start:min(start+100, len(names))] {
			v.Set(fmt.Sprintf("InstanceType.%d", i+1), n)
		}
		var res struct {
			Types []struct {
				Type   string   `xml:"instanceType"`
				VCPU   int      `xml:"vCpuInfo>defaultVCpus"`
				MemMiB int      `xml:"memoryInfo>sizeInMiB"`
				Arch   []string `xml:"processorInfo>supportedArchitectures>item"`
			} `xml:"instanceTypeSet>item"`
		}
		if err := p.c.query(ctx, k, "ec2", region, v, &res); err != nil {
			return nil, err
		}
		for _, t := range res.Types {
			info := typeInfo{vcpu: t.VCPU, memMiB: t.MemMiB}
			for _, a := range t.Arch {
				switch a {
				case "x86_64":
					info.arch = "amd64"
				case "arm64":
					info.arch = "arm64"
				}
			}
			if info.arch != "" {
				out[t.Type] = info
			}
		}
	}
	return out, nil
}

func (p *Provider) offerings(ctx context.Context, k keys, region string, names []string) (map[string]bool, error) {
	out := map[string]bool{}
	next := ""
	for range 20 {
		v := url.Values{"Action": {"DescribeInstanceTypeOfferings"}, "LocationType": {"region"}, "Filter.1.Name": {"instance-type"}}
		for i, n := range names {
			v.Set(fmt.Sprintf("Filter.1.Value.%d", i+1), n)
		}
		if next != "" {
			v.Set("NextToken", next)
		}
		var res struct {
			Types []string `xml:"instanceTypeOfferingSet>item>instanceType"`
			Next  string   `xml:"nextToken"`
		}
		if err := p.c.query(ctx, k, "ec2", region, v, &res); err != nil {
			return nil, err
		}
		for _, t := range res.Types {
			out[t] = true
		}
		if next = res.Next; next == "" {
			break
		}
	}
	return out, nil
}

// publicImages returns the latest available image of each family.
func (p *Provider) publicImages(ctx context.Context, k keys, region string) ([]xmlImage, error) {
	v := url.Values{"Action": {"DescribeImages"}, "Owner.1": {ownerCanonical}, "Owner.2": {ownerAmazon},
		"Filter.1.Name": {"state"}, "Filter.1.Value.1": {"available"}, "Filter.2.Name": {"name"}}
	for i, f := range imageFamilies {
		v.Set(fmt.Sprintf("Filter.2.Value.%d", i+1), f.pattern)
	}
	var res struct {
		Images []xmlImage `xml:"imagesSet>item"`
	}
	if err := p.c.query(ctx, k, "ec2", region, v, &res); err != nil {
		return nil, err
	}
	latest := map[string]xmlImage{}
	for _, im := range res.Images {
		for _, f := range imageFamilies {
			if ok, _ := matchGlob(f.pattern, im.Name); ok {
				im.family = f.family
				if cur, ok := latest[f.family]; !ok || im.CreationDate > cur.CreationDate {
					latest[f.family] = im
				}
			}
		}
	}
	var out []xmlImage
	for _, f := range imageFamilies {
		if im, ok := latest[f.family]; ok && amiRe.MatchString(im.ImageID) {
			out = append(out, im)
		}
	}
	return out, nil
}

// matchGlob matches AWS name filters (only '*' wildcards).
func matchGlob(pattern, s string) (bool, error) {
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(s, parts[0]) {
		return false, nil
	}
	s = s[len(parts[0]):]
	for i, part := range parts[1:] {
		if i == len(parts)-2 {
			return strings.HasSuffix(s, part), nil
		}
		j := strings.Index(s, part)
		if j < 0 {
			return false, nil
		}
		s = s[j+len(part):]
	}
	return s == "", nil
}

func (p *Provider) regionImages(ctx context.Context, k keys, region string) ([]xmlImage, error) {
	out, err := p.publicImages(ctx, k, region)
	if err != nil {
		return nil, err
	}
	var own struct {
		Images []xmlImage `xml:"imagesSet>item"`
	}
	v := url.Values{"Action": {"DescribeImages"}, "Owner.1": {"self"}, "Filter.1.Name": {"state"}, "Filter.1.Value.1": {"available"},
		"Filter.2.Name": {"tag-key"}, "Filter.2.Value.1": {ImageTag}}
	if err := p.c.query(ctx, k, "ec2", region, v, &own); err != nil {
		return nil, err
	}
	sort.Slice(own.Images, func(i, j int) bool { return own.Images[i].CreationDate > own.Images[j].CreationDate })
	for i, im := range own.Images {
		if i == 50 {
			break
		}
		if amiRe.MatchString(im.ImageID) && (im.arch() == "amd64" || im.arch() == "arm64") {
			out = append(out, im)
		}
	}
	return out, nil
}

func (p *Provider) subnets(ctx context.Context, k keys, region string) ([]apiv1.CloudOption, error) {
	var out []apiv1.CloudOption
	next := ""
	for range 20 {
		v := url.Values{"Action": {"DescribeSubnets"}, "Filter.1.Name": {"state"}, "Filter.1.Value.1": {"available"}}
		if next != "" {
			v.Set("NextToken", next)
		}
		var res struct {
			Subnets []struct {
				ID   string `xml:"subnetId"`
				VPC  string `xml:"vpcId"`
				AZ   string `xml:"availabilityZone"`
				CIDR string `xml:"cidrBlock"`
				Tags []struct {
					Key   string `xml:"key"`
					Value string `xml:"value"`
				} `xml:"tagSet>item"`
			} `xml:"subnetSet>item"`
			Next string `xml:"nextToken"`
		}
		if err := p.c.query(ctx, k, "ec2", region, v, &res); err != nil {
			return nil, err
		}
		for _, s := range res.Subnets {
			if !subnetRe.MatchString(s.ID) {
				continue
			}
			name := s.ID
			for _, t := range s.Tags {
				if t.Key == "Name" && t.Value != "" {
					name = trim(t.Value) + " (" + s.ID + ")"
				}
			}
			out = append(out, apiv1.CloudOption{ID: s.ID, Name: fmt.Sprintf("%s · %s · %s · %s", name, s.VPC, s.AZ, s.CIDR), Regions: []string{region}})
		}
		if next = res.Next; next == "" {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ---- Price List Query API ----

type priceFilter struct {
	Type  string `json:"Type"`
	Field string `json:"Field"`
	Value string `json:"Value"`
}

type priceRequest struct {
	ServiceCode   string        `json:"ServiceCode"`
	Filters       []priceFilter `json:"Filters"`
	FormatVersion string        `json:"FormatVersion"`
	MaxResults    int           `json:"MaxResults,omitempty"`
	NextToken     string        `json:"NextToken,omitempty"`
}

type priceResponse struct {
	PriceList []string `json:"PriceList"`
	NextToken string   `json:"NextToken"`
}

// priceItem is one PriceList entry (a JSON document in a string).
type priceItem struct {
	Product struct {
		Attributes map[string]string `json:"attributes"`
	} `json:"product"`
	Terms struct {
		OnDemand map[string]struct {
			PriceDimensions map[string]struct {
				Unit         string            `json:"unit"`
				PricePerUnit map[string]string `json:"pricePerUnit"`
			} `json:"priceDimensions"`
		} `json:"OnDemand"`
	} `json:"terms"`
}

// usdMicros converts a decimal USD amount times mult to micro-USD,
// rounding up (estimates never understate).
func usdMicros(dec string, mult int64) (int64, bool) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(dec))
	if !ok || r.Sign() < 0 {
		return 0, false
	}
	r.Mul(r, new(big.Rat).SetInt64(mult*1_000_000))
	q, m := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if m.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// onDemandPrice returns the item's on-demand price in micro-USD per unit
// times mult, when it has exactly the unit wanted.
func (it priceItem) onDemandPrice(unit string, mult int64) (int64, bool) {
	for _, term := range it.Terms.OnDemand {
		for _, d := range term.PriceDimensions {
			if !strings.EqualFold(d.Unit, unit) {
				continue
			}
			if v, ok := usdMicros(d.PricePerUnit["USD"], mult); ok && v > 0 {
				return v, true
			}
		}
	}
	return 0, false
}

func (p *Provider) products(ctx context.Context, k keys, filters []priceFilter, each func(priceItem)) error {
	next := ""
	for range 100 {
		var res priceResponse
		err := p.c.jsonCall(ctx, k, "pricing", pricingRegion, "AWSPriceListService.GetProducts",
			priceRequest{ServiceCode: "AmazonEC2", Filters: filters, FormatVersion: "aws_v1", MaxResults: 100, NextToken: next}, &res)
		if err != nil {
			return err
		}
		for _, s := range res.PriceList {
			var it priceItem
			if json.Unmarshal([]byte(s), &it) == nil {
				each(it)
			}
		}
		if next = res.NextToken; next == "" {
			return nil
		}
	}
	return nil
}

// regionPrices reads on-demand Linux and Windows (license included)
// shared-tenancy prices and the gp3 price for region, cached for PriceTTL.
func (p *Provider) regionPrices(ctx context.Context, k keys, ck, region string) (regionPrices, error) {
	key := ck + "/" + region
	p.mu.Lock()
	if e, ok := p.prices[key]; ok && p.opts.Now().Before(e.expires) {
		p.mu.Unlock()
		return e.p, nil
	}
	p.mu.Unlock()
	out := regionPrices{Linux: map[string]int64{}, Windows: map[string]int64{}}
	tm := func(field, value string) priceFilter {
		return priceFilter{Type: "TERM_MATCH", Field: field, Value: value}
	}
	for _, os := range []struct {
		operation string
		into      map[string]int64
	}{{"RunInstances", out.Linux}, {"RunInstances:0002", out.Windows}} {
		err := p.products(ctx, k, []priceFilter{tm("regionCode", region), tm("productFamily", "Compute Instance"),
			tm("operation", os.operation), tm("tenancy", "Shared"), tm("capacitystatus", "Used"), tm("marketoption", "OnDemand")},
			func(it priceItem) {
				t := it.Product.Attributes["instanceType"]
				if v, ok := it.onDemandPrice("Hrs", hoursPerMonth); ok && t != "" {
					os.into[t] = max(os.into[t], v)
				}
			})
		if err != nil {
			return out, err
		}
	}
	err := p.products(ctx, k, []priceFilter{tm("regionCode", region), tm("productFamily", "Storage"), tm("volumeApiName", "gp3")},
		func(it priceItem) {
			if v, ok := it.onDemandPrice("GB-Mo", 1); ok {
				out.GP3 = max(out.GP3, v)
			}
		})
	if err != nil {
		return out, err
	}
	p.mu.Lock()
	p.prices[key] = cachedPrices{p: out, expires: p.opts.Now().Add(p.opts.PriceTTL)}
	p.mu.Unlock()
	return out, nil
}

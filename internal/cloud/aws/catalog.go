package aws

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Disk bounds for gp3 boot volumes.
const (
	diskMinGiB = 16
	diskMaxGiB = 16384
)

// regionNames are display names used when SSM global-infrastructure
// parameters cannot be read; regions missing here show their ID.
var regionNames = map[string]string{
	"us-east-1": "US East (N. Virginia)", "us-east-2": "US East (Ohio)", "us-west-1": "US West (N. California)",
	"us-west-2": "US West (Oregon)", "ca-central-1": "Canada (Central)", "ca-west-1": "Canada West (Calgary)",
	"sa-east-1": "South America (São Paulo)", "mx-central-1": "Mexico (Central)",
	"eu-west-1": "Europe (Ireland)", "eu-west-2": "Europe (London)", "eu-west-3": "Europe (Paris)",
	"eu-central-1": "Europe (Frankfurt)", "eu-central-2": "Europe (Zurich)", "eu-north-1": "Europe (Stockholm)",
	"eu-south-1": "Europe (Milan)", "eu-south-2": "Europe (Spain)",
	"ap-northeast-1": "Asia Pacific (Tokyo)", "ap-northeast-2": "Asia Pacific (Seoul)", "ap-northeast-3": "Asia Pacific (Osaka)",
	"ap-southeast-1": "Asia Pacific (Singapore)", "ap-southeast-2": "Asia Pacific (Sydney)", "ap-southeast-3": "Asia Pacific (Jakarta)",
	"ap-southeast-4": "Asia Pacific (Melbourne)", "ap-southeast-5": "Asia Pacific (Malaysia)", "ap-southeast-6": "Asia Pacific (New Zealand)",
	"ap-southeast-7": "Asia Pacific (Thailand)", "ap-east-1": "Asia Pacific (Hong Kong)", "ap-east-2": "Asia Pacific (Taipei)",
	"ap-south-1": "Asia Pacific (Mumbai)", "ap-south-2": "Asia Pacific (Hyderabad)",
	"me-south-1": "Middle East (Bahrain)", "me-central-1": "Middle East (UAE)", "il-central-1": "Israel (Tel Aviv)",
	"af-south-1": "Africa (Cape Town)",
}

// geography groups a region by its name prefix.
func geography(region string) string {
	switch region[:2] {
	case "us", "ca", "mx":
		return "North America"
	case "sa":
		return "South America"
	case "eu":
		return "Europe"
	case "ap":
		return "Asia Pacific"
	case "me", "il":
		return "Middle East"
	case "af":
		return "Africa"
	}
	return ""
}

func credKey(cred cloud.Credential) string {
	h := sha256.Sum256(cred.Data)
	return hex.EncodeToString(h[:])
}

type awsRegion struct {
	Name   string `xml:"regionName"`
	OptIn  string `xml:"optInStatus"` // opt-in-not-required, opted-in, not-opted-in
	enable bool
}

// describeRegions lists every region, enabled or not (AllRegions).
func (p *Provider) describeRegions(ctx context.Context, k keys, home string) ([]awsRegion, error) {
	var out struct {
		Regions []awsRegion `xml:"regionInfo>item"`
	}
	if err := p.c.query(ctx, k, "ec2", home, url.Values{"Action": {"DescribeRegions"}, "AllRegions": {"true"}}, &out); err != nil {
		return nil, err
	}
	var list []awsRegion
	for _, r := range out.Regions {
		if !regionRe.MatchString(r.Name) {
			continue
		}
		r.enable = r.OptIn != "not-opted-in"
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

// displayNames reads the regions' long names from the SSM
// global-infrastructure parameters, falling back to regionNames and then
// the ID.
func (p *Provider) displayNames(ctx context.Context, k keys, home string, ids []string) map[string]string {
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = "/aws/service/global-infrastructure/regions/" + id + "/longName"
	}
	vals, err := p.ssmParameters(ctx, k, home, names)
	if err != nil {
		p.log.Debug("aws region names from SSM unavailable", "code", codeOf(err))
	}
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		n := trim(vals["/aws/service/global-infrastructure/regions/"+id+"/longName"])
		if n == "" {
			n = regionNames[id]
		}
		if n == "" {
			n = id
		}
		out[id] = n
	}
	return out
}

// Regions lists every region the account can see (catalog v2). Opt-in
// regions it has not enabled are unavailable (opt_in_required); enabled
// regions that refuse the credentials (a service control policy, an IAM
// region condition) are skipped as restricted, naming the error.
func (p *Provider) Regions(ctx context.Context, cred cloud.Credential) ([]apiv1.CloudRegionInfo, error) {
	c, k, err := parseCredential(cred)
	if err != nil {
		return nil, err
	}
	home := homeRegion(c)
	all, err := p.describeRegions(ctx, k, home)
	if err != nil {
		return nil, inRegion(home, "ec2:DescribeRegions", err)
	}
	if len(c.Regions) > 0 {
		known := map[string]awsRegion{}
		for _, r := range all {
			known[r.Name] = r
		}
		all = all[:0:0]
		for _, id := range slices.Compact(slices.Sorted(slices.Values(c.Regions))) {
			r, ok := known[id]
			if !ok {
				r = awsRegion{Name: id, OptIn: "unknown"}
			}
			all = append(all, r)
		}
	}
	ids := make([]string, len(all))
	for i, r := range all {
		ids[i] = r.Name
	}
	names := p.displayNames(ctx, k, home, ids)
	out := make([]apiv1.CloudRegionInfo, len(all))
	sem := make(chan struct{}, p.opts.Concurrency)
	var wg sync.WaitGroup
	for i, r := range all {
		info := apiv1.CloudRegionInfo{ID: r.Name, Name: names[r.Name], Geography: geography(r.Name), Available: r.enable}
		switch {
		case r.OptIn == "unknown":
			info.Available, info.Reason = false, apiv1.RegionRestricted
			info.Detail = "not a region this AWS account can see"
		case !r.enable:
			info.Reason = apiv1.RegionOptInRequired
			info.Detail = "opt-in region not enabled for this AWS account; enable it in AWS account settings (Account → AWS Regions), then refresh"
		}
		out[i] = info
		if !info.Available {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			err := p.c.query(ctx, k, "ec2", r.Name, url.Values{"Action": {"DescribeInstanceTypeOfferings"}, "LocationType": {"region"}, "MaxResults": {"5"}}, nil)
			if code := codeOf(err); authCodes[code] {
				out[i].Available, out[i].Reason = false, apiv1.RegionRestricted
				out[i].Detail = fmt.Sprintf("%s refused the credentials (%s on ec2:DescribeInstanceTypeOfferings); a service control policy or IAM region condition may block it", r.Name, code)
				p.log.Warn("aws region skipped", "region", r.Name, "code", code)
			} else if err != nil {
				p.log.Debug("aws region probe inconclusive", "region", r.Name, "err", err)
			}
		}()
	}
	wg.Wait()
	return out, nil
}

type typeInfo struct {
	Type        string
	VCPU        int
	MemMiB      int
	Arch        string
	Current     bool
	GPUs        int
	GPUModel    string
	Accelerated bool
}

type xmlType struct {
	Type    string   `xml:"instanceType"`
	Current bool     `xml:"currentGeneration"`
	VCPU    int      `xml:"vCpuInfo>defaultVCpus"`
	MemMiB  int      `xml:"memoryInfo>sizeInMiB"`
	Arch    []string `xml:"processorInfo>supportedArchitectures>item"`
	GPUs    []struct {
		Name         string `xml:"name"`
		Manufacturer string `xml:"manufacturer"`
		Count        int    `xml:"count"`
	} `xml:"gpuInfo>gpus>item"`
	FPGAs     []struct{} `xml:"fpgaInfo>fpgas>item"`
	Inference []struct{} `xml:"inferenceAcceleratorInfo>accelerators>item"`
	Neuron    []struct{} `xml:"neuronInfo>neuronDevices>item"`
	Media     []struct{} `xml:"mediaAcceleratorInfo>accelerators>item"`
}

func (t xmlType) info() (typeInfo, bool) {
	ti := typeInfo{Type: t.Type, VCPU: t.VCPU, MemMiB: t.MemMiB, Current: t.Current}
	for _, a := range t.Arch {
		switch a {
		case "x86_64":
			ti.Arch = "amd64"
		case "arm64":
			if ti.Arch == "" {
				ti.Arch = "arm64"
			}
		}
	}
	var models []string
	for _, g := range t.GPUs {
		ti.GPUs += g.Count
		if m := strings.TrimSpace(g.Manufacturer + " " + g.Name); m != "" && !slices.Contains(models, m) {
			models = append(models, m)
		}
	}
	ti.GPUModel = strings.Join(models, ", ")
	ti.Accelerated = ti.GPUs > 0 || len(t.FPGAs) > 0 || len(t.Inference) > 0 || len(t.Neuron) > 0 || len(t.Media) > 0
	// Mac instances need dedicated hosts; Eridian cannot launch them.
	return ti, ti.Arch != "" && instanceTypeRe.MatchString(t.Type) && !strings.HasPrefix(t.Type, "mac")
}

// regionTypes lists every instance type offered in region with its
// details (DescribeInstanceTypeOfferings, DescribeInstanceTypes; both
// paginated, no filter).
func (p *Provider) regionTypes(ctx context.Context, k keys, region string) ([]typeInfo, error) {
	offered := map[string]bool{}
	next := ""
	for range 100 {
		v := url.Values{"Action": {"DescribeInstanceTypeOfferings"}, "LocationType": {"region"}, "MaxResults": {"1000"}}
		if next != "" {
			v.Set("NextToken", next)
		}
		var res struct {
			Types []string `xml:"instanceTypeOfferingSet>item>instanceType"`
			Next  string   `xml:"nextToken"`
		}
		if err := p.c.query(ctx, k, "ec2", region, v, &res); err != nil {
			return nil, inRegion(region, "ec2:DescribeInstanceTypeOfferings", err)
		}
		for _, t := range res.Types {
			offered[t] = true
		}
		if next = res.Next; next == "" {
			break
		}
	}
	var out []typeInfo
	next = ""
	for range 200 {
		v := url.Values{"Action": {"DescribeInstanceTypes"}, "MaxResults": {"100"}}
		if next != "" {
			v.Set("NextToken", next)
		}
		var res struct {
			Types []xmlType `xml:"instanceTypeSet>item"`
			Next  string    `xml:"nextToken"`
		}
		if err := p.c.query(ctx, k, "ec2", region, v, &res); err != nil {
			return nil, inRegion(region, "ec2:DescribeInstanceTypes", err)
		}
		for _, t := range res.Types {
			if ti, ok := t.info(); ok && offered[t.Type] {
				out = append(out, ti)
			}
		}
		if next = res.Next; next == "" {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type < out[j].Type })
	return out, nil
}

func memLabel(mib int) string {
	if mib%1024 == 0 {
		return fmt.Sprintf("%d GiB", mib/1024)
	}
	return fmt.Sprintf("%.1f GiB", float64(mib)/1024)
}

// sizes are the catalog sizes of the types: a Linux size each, and a
// license-included Windows size for x86 types.
func sizes(region string, types []typeInfo, allow []string) []apiv1.CloudSize {
	var out []apiv1.CloudSize
	for _, t := range types {
		if len(allow) > 0 && !slices.Contains(allow, t.Type) {
			continue
		}
		family, _, _ := strings.Cut(t.Type, ".")
		label := fmt.Sprintf("%s · %d vCPU · %s", t.Type, t.VCPU, memLabel(t.MemMiB))
		if t.GPUs > 0 {
			label += fmt.Sprintf(" · %d× %s", t.GPUs, t.GPUModel)
		} else if t.Accelerated {
			label += " · accelerator"
		}
		if !t.Current {
			label += " · previous generation"
		}
		z := apiv1.CloudSize{Name: label, VCPU: t.VCPU, MemoryMiB: t.MemMiB, Arch: t.Arch, Regions: []string{region},
			Type: t.Type, Family: family, GPUs: t.GPUs, GPUModel: t.GPUModel, Accelerated: t.Accelerated}
		lz := z
		lz.ID, lz.OS = sizeRef{t.Type, region, "linux"}.id(), "linux"
		out = append(out, lz)
		if t.Arch == "amd64" {
			wz := z
			wz.ID, wz.OS, wz.Name = sizeRef{t.Type, region, "windows"}.id(), "windows", label+" · Windows"
			out = append(out, wz)
		}
	}
	return out
}

// RegionCatalog lists every size, image and subnet of region (catalog
// v2). Prices come from RegionPrices.
func (p *Provider) RegionCatalog(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionOffer, error) {
	c, k, err := parseCredential(cred)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	if !regionRe.MatchString(region) {
		return cloud.RegionOffer{}, invalid("region", "aws: %q is not a region", region)
	}
	var (
		types      []typeInfo
		imgs, nets []apiv1.CloudOption
		terr, ierr error
		nerr       error
		wg         sync.WaitGroup
	)
	wg.Add(3)
	go func() { defer wg.Done(); types, terr = p.regionTypes(ctx, k, region) }()
	go func() {
		defer wg.Done()
		if imgs, ierr = p.regionImages(ctx, k, region); ierr != nil {
			ierr = inRegion(region, "ec2:DescribeImages", ierr)
		}
	}()
	go func() {
		defer wg.Done()
		if nets, nerr = p.subnets(ctx, k, region); nerr != nil {
			nerr = inRegion(region, "ec2:DescribeSubnets", nerr)
		}
	}()
	wg.Wait()
	for _, err := range []error{terr, ierr, nerr} {
		if err != nil {
			return cloud.RegionOffer{}, err
		}
	}
	return cloud.RegionOffer{Sizes: sizes(region, types, c.InstanceTypes), Images: imgs, Networks: nets, Currency: "USD",
		Disk: apiv1.CloudDisk{Type: "gp3", MinGiB: diskMinGiB, MaxGiB: diskMaxGiB}}, nil
}

// ---- v1 one-shot catalog ----

type cachedCatalog struct {
	c       apiv1.CloudCatalog
	expires time.Time
}

// Catalog is the v1 catalog (GET …/catalog): every available region in
// one response, sizes limited to the credential's instance_types (default
// DefaultInstanceTypes) and listed only with a known price. Regions that
// refuse the credentials are skipped. Cached per credential for
// CatalogTTL.
func (p *Provider) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	c, _, err := parseCredential(cred)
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
	regions, err := p.Regions(ctx, cred)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	var use []apiv1.CloudRegionInfo
	for _, r := range regions {
		if r.Available {
			use = append(use, r)
		} else if len(c.Regions) > 0 && r.Reason != apiv1.RegionRestricted {
			return apiv1.CloudCatalog{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "aws: region %s is not enabled for this account", r.ID).WithField("data.regions"))
		} else if len(c.Regions) > 0 && r.Detail == "not a region this AWS account can see" {
			return apiv1.CloudCatalog{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "aws: region %s is not enabled for this account", r.ID).WithField("data.regions"))
		}
	}
	allow := c.InstanceTypes
	if len(allow) == 0 {
		allow = DefaultInstanceTypes
	}
	type result struct {
		offer  cloud.RegionOffer
		prices cloud.RegionPrices
		err    error
	}
	results := make([]result, len(use))
	sem := make(chan struct{}, p.opts.Concurrency)
	var wg sync.WaitGroup
	for i, r := range use {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res := &results[i]
			if res.offer, res.err = p.RegionCatalog(ctx, cred, r.ID); res.err == nil {
				res.prices, res.err = p.v1Prices(ctx, cred, r.ID)
			}
		}()
	}
	wg.Wait()
	out := apiv1.CloudCatalog{Currency: "USD", Regions: []apiv1.CloudRegion{}, Images: []apiv1.CloudOption{},
		Sizes: []apiv1.CloudSize{}, Networks: []apiv1.CloudOption{},
		Disk: apiv1.CloudDisk{Type: "gp3", MinGiB: diskMinGiB, MaxGiB: diskMaxGiB}}
	for i, r := range use {
		res := results[i]
		if res.err != nil {
			return apiv1.CloudCatalog{}, res.err
		}
		out.Regions = append(out.Regions, apiv1.CloudRegion{ID: r.ID, Name: r.Name})
		out.Images = append(out.Images, res.offer.Images...)
		out.Networks = append(out.Networks, res.offer.Networks...)
		for _, z := range sizes(r.ID, typesOf(res.offer.Sizes), allow) {
			if m, ok := res.prices.Sizes[z.ID]; ok {
				z.MonthlyUSDMicros = m
				out.Sizes = append(out.Sizes, z)
			}
		}
		// One disk price for the catalog: the highest regional gp3 price,
		// so an estimate never understates the disk cost.
		out.Disk.MonthlyUSDMicrosPerGiB = max(out.Disk.MonthlyUSDMicrosPerGiB, res.prices.DiskPerGiB)
	}
	if out.Disk.MonthlyUSDMicrosPerGiB == 0 {
		return apiv1.CloudCatalog{}, apiv1.NewError(apiv1.CodeUnavailable, "aws pricing: no gp3 list price found; cannot review cost")
	}
	p.mu.Lock()
	p.catalog[ck] = cachedCatalog{c: out, expires: p.opts.Now().Add(p.opts.CatalogTTL)}
	p.mu.Unlock()
	return out, nil
}

// typesOf recovers the type list from a region's sizes (Linux entries).
func typesOf(list []apiv1.CloudSize) []typeInfo {
	var out []typeInfo
	for _, z := range list {
		if z.OS == "linux" {
			out = append(out, typeInfo{Type: z.Type, VCPU: z.VCPU, MemMiB: z.MemoryMiB, Arch: z.Arch, Current: !strings.HasSuffix(z.Name, "previous generation"),
				GPUs: z.GPUs, GPUModel: z.GPUModel, Accelerated: z.Accelerated})
		}
	}
	return out
}

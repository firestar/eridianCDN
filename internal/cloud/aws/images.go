package aws

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Image sources: the latest image of each official family (AWS SSM public
// parameters where the publisher maintains them, otherwise the newest
// DescribeImages match of the publisher's owner ID and name pattern), the
// account's own AMIs (those tagged eridian-image have Eridian
// preinstalled), AMIs shared with the account, and any AMI ID typed in.
const (
	ownerCanonical = "099720109477" // Canonical (Ubuntu)
	ownerDebian    = "136693071363" // Debian
	ownerAmazon    = "amazon"       // Amazon Linux, Windows Server
	ownerRedHat    = "309956199498" // Red Hat (RHEL)
	ownerRocky     = "792107900819" // Rocky Enterprise Software Foundation
	ownerAlma      = "764336703387" // AlmaLinux OS Foundation
	ownerSUSE      = "013907871322" // SUSE (SLES)
	// ImageTag marks an account's own AMIs that have Eridian preinstalled.
	ImageTag = "eridian-image"
	// Own and shared AMIs listed per region (newest first).
	maxOwnImages = 200
)

// imageFamily is one curated family (apiv1.CloudImageFamilies ID) as AWS
// publishes it. ssm maps an architecture to the public parameter holding
// the latest AMI ID; patterns are DescribeImages name filters of owner,
// used for architectures without a parameter or when SSM fails.
type imageFamily struct {
	id        string
	owner     string
	publisher string
	ssm       map[string]string // arch (amd64, arm64) -> parameter name
	patterns  []string
	exclude   []string // name substrings that are other products (BYOS, SAP ...)
	archs     []string
}

func ubuntuSSM(version, store string) map[string]string {
	p := func(arch string) string {
		return "/aws/service/canonical/ubuntu/server/" + version + "/stable/current/" + arch + "/hvm/" + store + "/ami-id"
	}
	return map[string]string{"amd64": p("amd64"), "arm64": p("arm64")}
}

func debianSSM(version string) map[string]string {
	return map[string]string{"amd64": "/aws/service/debian/release/" + version + "/latest/amd64",
		"arm64": "/aws/service/debian/release/" + version + "/latest/arm64"}
}

func windowsSSM(name string) map[string]string {
	return map[string]string{"amd64": "/aws/service/ami-windows-latest/" + name}
}

var both = []string{"amd64", "arm64"}

// awsFamilies are the official families offered, in display order.
var awsFamilies = []imageFamily{
	{id: "ubuntu-24.04", owner: ownerCanonical, publisher: "Canonical", archs: both, ssm: ubuntuSSM("24.04", "ebs-gp3"),
		patterns: []string{"ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-*-server-*"}},
	{id: "ubuntu-22.04", owner: ownerCanonical, publisher: "Canonical", archs: both, ssm: ubuntuSSM("22.04", "ebs-gp2"),
		patterns: []string{"ubuntu/images/hvm-ssd*/ubuntu-jammy-22.04-*-server-*"}},
	{id: "ubuntu-20.04", owner: ownerCanonical, publisher: "Canonical", archs: both, ssm: ubuntuSSM("20.04", "ebs-gp2"),
		patterns: []string{"ubuntu/images/hvm-ssd/ubuntu-focal-20.04-*-server-*"}},
	{id: "debian-13", owner: ownerDebian, publisher: "Debian", archs: both, ssm: debianSSM("13"),
		patterns: []string{"debian-13-amd64-*", "debian-13-arm64-*"}},
	{id: "debian-12", owner: ownerDebian, publisher: "Debian", archs: both, ssm: debianSSM("12"),
		patterns: []string{"debian-12-amd64-*", "debian-12-arm64-*"}},
	{id: "debian-11", owner: ownerDebian, publisher: "Debian", archs: both, ssm: debianSSM("11"),
		patterns: []string{"debian-11-amd64-*", "debian-11-arm64-*"}},
	{id: "amazon-linux-2023", owner: ownerAmazon, publisher: "Amazon", archs: both,
		ssm: map[string]string{"amd64": "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64",
			"arm64": "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"},
		patterns: []string{"al2023-ami-2023.*-kernel-*-x86_64", "al2023-ami-2023.*-kernel-*-arm64"}},
	{id: "rhel-10", owner: ownerRedHat, publisher: "Red Hat", archs: both, patterns: []string{"RHEL-10.*_HVM-*-Hourly2-GP*"}},
	{id: "rhel-9", owner: ownerRedHat, publisher: "Red Hat", archs: both, patterns: []string{"RHEL-9.*_HVM-*-Hourly2-GP*"}},
	{id: "rhel-8", owner: ownerRedHat, publisher: "Red Hat", archs: both, patterns: []string{"RHEL-8.*_HVM-*-Hourly2-GP*"}},
	{id: "rocky-9", owner: ownerRocky, publisher: "Rocky Enterprise Software Foundation", archs: both, patterns: []string{"Rocky-9-EC2-Base-9.*"}},
	{id: "rocky-8", owner: ownerRocky, publisher: "Rocky Enterprise Software Foundation", archs: both, patterns: []string{"Rocky-8-EC2-Base-8.*"}},
	{id: "almalinux-9", owner: ownerAlma, publisher: "AlmaLinux OS Foundation", archs: both, patterns: []string{"AlmaLinux OS 9.*"}},
	{id: "almalinux-8", owner: ownerAlma, publisher: "AlmaLinux OS Foundation", archs: both, patterns: []string{"AlmaLinux OS 8.*"}},
	{id: "sles-15", owner: ownerSUSE, publisher: "SUSE", archs: both, patterns: []string{"suse-sles-15-sp*-v*-hvm-ssd-*"},
		exclude: []string{"byos", "-sap-", "-ecs-", "chost"}},
	{id: "windows-2025", owner: ownerAmazon, publisher: "Microsoft (Amazon)", archs: []string{"amd64"},
		ssm: windowsSSM("Windows_Server-2025-English-Full-Base"), patterns: []string{"Windows_Server-2025-English-Full-Base-*"}},
	{id: "windows-2025-core", owner: ownerAmazon, publisher: "Microsoft (Amazon)", archs: []string{"amd64"},
		ssm: windowsSSM("Windows_Server-2025-English-Core-Base"), patterns: []string{"Windows_Server-2025-English-Core-Base-*"}},
	{id: "windows-2022", owner: ownerAmazon, publisher: "Microsoft (Amazon)", archs: []string{"amd64"},
		ssm: windowsSSM("Windows_Server-2022-English-Full-Base"), patterns: []string{"Windows_Server-2022-English-Full-Base-*"}},
	{id: "windows-2022-core", owner: ownerAmazon, publisher: "Microsoft (Amazon)", archs: []string{"amd64"},
		ssm: windowsSSM("Windows_Server-2022-English-Core-Base"), patterns: []string{"Windows_Server-2022-English-Core-Base-*"}},
	{id: "windows-2019", owner: ownerAmazon, publisher: "Microsoft (Amazon)", archs: []string{"amd64"},
		ssm: windowsSSM("Windows_Server-2019-English-Full-Base"), patterns: []string{"Windows_Server-2019-English-Full-Base-*"}},
	{id: "windows-2019-core", owner: ownerAmazon, publisher: "Microsoft (Amazon)", archs: []string{"amd64"},
		ssm: windowsSSM("Windows_Server-2019-English-Core-Base"), patterns: []string{"Windows_Server-2019-English-Core-Base-*"}},
	{id: "windows-2016", owner: ownerAmazon, publisher: "Microsoft (Amazon)", archs: []string{"amd64"},
		ssm: windowsSSM("Windows_Server-2016-English-Full-Base"), patterns: []string{"Windows_Server-2016-English-Full-Base-*"}},
	{id: "windows-2016-core", owner: ownerAmazon, publisher: "Microsoft (Amazon)", archs: []string{"amd64"},
		ssm: windowsSSM("Windows_Server-2016-English-Core-Base"), patterns: []string{"Windows_Server-2016-English-Core-Base-*"}},
}

func familyByID(id string) (imageFamily, bool) {
	for _, f := range awsFamilies {
		if f.id == id {
			return f, true
		}
	}
	return imageFamily{}, false
}

// matches reports whether im (by owner and name) is an image of f.
func (f imageFamily) matches(im xmlImage) bool {
	if f.owner != ownerAmazon && im.OwnerID != "" && im.OwnerID != f.owner {
		return false
	}
	if f.owner == ownerAmazon && im.OwnerAlias != "" && im.OwnerAlias != "amazon" {
		return false
	}
	for _, x := range f.exclude {
		if strings.Contains(strings.ToLower(im.Name), x) {
			return false
		}
	}
	for _, pat := range f.patterns {
		if ok, _ := matchGlob(pat, im.Name); ok {
			return true
		}
	}
	return false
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
	OwnerID         string `xml:"imageOwnerId"`
	OwnerAlias      string `xml:"imageOwnerAlias"`
	Public          bool   `xml:"isPublic"`
	Devices         []struct {
		Name string `xml:"deviceName"`
		Size int    `xml:"ebs>volumeSize"`
	} `xml:"blockDeviceMapping>item"`
	ProductCodes []struct {
		Code string `xml:"productCode"`
		Type string `xml:"type"`
	} `xml:"productCodes>item"`
	Tags []struct {
		Key   string `xml:"key"`
		Value string `xml:"value"`
	} `xml:"tagSet>item"`
	family string
	source string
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

// supported: Eridian nodes run on amd64 and arm64 (not i386 or Mac).
func (im xmlImage) supported() bool {
	return amiRe.MatchString(im.ImageID) && (im.arch() == "amd64" || im.arch() == "arm64")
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

func (im xmlImage) tagged(key string) bool {
	for _, t := range im.Tags {
		if t.Key == key {
			return true
		}
	}
	return false
}

func (im xmlImage) marketplace() bool { return im.productCode() != "" }

func (im xmlImage) productCode() string {
	for _, c := range im.ProductCodes {
		if strings.EqualFold(c.Type, "marketplace") {
			return c.Code
		}
	}
	return ""
}

// packageFormat is the Eridian package format the image's OS installs:
// the family's, else guessed from the platform and name ("" unknown).
func (im xmlImage) packageFormat() string {
	if f, ok := apiv1.ImageFamily(im.family); ok {
		return f.PackageFormat
	}
	if im.os() == "windows" {
		return "msi"
	}
	s := strings.ToLower(im.PlatformDetails + " " + im.Name + " " + im.Description)
	for _, w := range []string{"ubuntu", "debian"} {
		if strings.Contains(s, w) {
			return "deb"
		}
	}
	for _, w := range []string{"red hat", "rhel", "suse", "sles", "amzn", "al2023", "amazon linux", "rocky", "alma", "centos", "fedora", "oracle linux"} {
		if strings.Contains(s, w) {
			return "rpm"
		}
	}
	return ""
}

// option is the catalog entry of im in region.
func (im xmlImage) option(region string) apiv1.CloudOption {
	o := apiv1.CloudOption{ID: im.ImageID, OS: im.os(), Arch: im.arch(), Regions: []string{region}, Family: im.family,
		Source: im.source, PackageFormat: im.packageFormat(), Version: im.Name}
	if f, ok := familyByID(im.family); ok {
		o.Publisher = f.publisher
	} else {
		o.Publisher = im.OwnerAlias
		if o.Publisher == "" {
			o.Publisher = im.OwnerID
		}
	}
	// The account's own AMIs tagged eridian-image have Eridian
	// preinstalled (tags of other accounts' AMIs are not visible).
	o.Eridian = im.source == apiv1.ImageAccount && im.tagged(ImageTag)
	o.Name = imageLabel(im)
	if code := im.productCode(); code != "" {
		o.Detail = "AWS Marketplace product " + code + ": the account must subscribe to it in AWS Marketplace before it can launch"
	}
	return o
}

func imageLabel(im xmlImage) string {
	if f, ok := apiv1.ImageFamily(im.family); ok {
		return fmt.Sprintf("%s · %s (%s)", f.Name, im.arch(), im.ImageID)
	}
	n := im.Name
	if n == "" {
		n = im.Description
	}
	if n == "" {
		n = im.ImageID
	}
	return fmt.Sprintf("%s · %s (%s)", trim(n), im.arch(), im.ImageID)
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

// describeImages runs one DescribeImages query (paginated) and keeps the
// available images.
func (p *Provider) describeImages(ctx context.Context, k keys, region string, v url.Values) ([]xmlImage, error) {
	var all []xmlImage
	next := ""
	for range 50 {
		q := url.Values{}
		for key, vals := range v {
			q[key] = vals
		}
		q.Set("Action", "DescribeImages")
		if next != "" {
			q.Set("NextToken", next)
		}
		if q.Get("ImageId.1") == "" {
			q.Set("MaxResults", "1000")
		}
		var res struct {
			Images []xmlImage `xml:"imagesSet>item"`
			Next   string     `xml:"nextToken"`
		}
		if err := p.c.query(ctx, k, "ec2", region, q, &res); err != nil {
			return nil, err
		}
		for _, im := range res.Images {
			if im.State == "" || im.State == "available" {
				all = append(all, im)
			}
		}
		if next = res.Next; next == "" {
			break
		}
	}
	return all, nil
}

// officialImages returns the latest image of each family and architecture
// in region: SSM parameters first, DescribeImages name patterns for what
// SSM did not answer.
func (p *Provider) officialImages(ctx context.Context, k keys, region string, families []imageFamily) ([]xmlImage, error) {
	type slot struct{ family, arch string }
	byParam := map[string]slot{}
	var names []string
	for _, f := range families {
		for arch, name := range f.ssm {
			byParam[name] = slot{f.id, arch}
			names = append(names, name)
		}
	}
	sort.Strings(names)
	found := map[slot]string{} // -> AMI ID
	if len(names) > 0 {
		vals, err := p.ssmParameters(ctx, k, region, names)
		if err != nil {
			// Not fatal: the name patterns below find the same images.
			p.log.Debug("aws ssm image parameters unavailable", "region", region, "code", codeOf(err))
		}
		for name, val := range vals {
			if s, ok := byParam[name]; ok && amiRe.MatchString(val) {
				found[s] = val
			}
		}
	}
	latest := map[slot]xmlImage{}
	if len(found) > 0 {
		ids := make([]string, 0, len(found))
		for _, id := range found {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for start := 0; start < len(ids); start += 100 {
			v := url.Values{}
			for i, id := range ids[start:min(start+100, len(ids))] {
				v.Set(fmt.Sprintf("ImageId.%d", i+1), id)
			}
			imgs, err := p.describeImages(ctx, k, region, v)
			if err != nil {
				return nil, err
			}
			for _, im := range imgs {
				for s, id := range found {
					if id == im.ImageID && im.supported() && im.arch() == s.arch {
						im.family, im.source = s.family, apiv1.ImageOfficial
						latest[s] = im
					}
				}
			}
		}
	}
	// Families and architectures SSM left open: one DescribeImages per
	// owner with every open name pattern.
	byOwner := map[string][]imageFamily{}
	var owners []string
	for _, f := range families {
		open := false
		for _, a := range f.archs {
			if _, ok := latest[slot{f.id, a}]; !ok {
				open = true
			}
		}
		if !open {
			continue
		}
		if _, ok := byOwner[f.owner]; !ok {
			owners = append(owners, f.owner)
		}
		byOwner[f.owner] = append(byOwner[f.owner], f)
	}
	sort.Strings(owners)
	type ownerResult struct {
		imgs []xmlImage
		err  error
	}
	results := make([]ownerResult, len(owners))
	var wg sync.WaitGroup
	for i, owner := range owners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v := url.Values{"Owner.1": {owner}, "Filter.1.Name": {"state"}, "Filter.1.Value.1": {"available"}, "Filter.2.Name": {"name"}}
			n := 0
			for _, f := range byOwner[owner] {
				for _, pat := range f.patterns {
					n++
					v.Set(fmt.Sprintf("Filter.2.Value.%d", n), pat)
				}
			}
			results[i].imgs, results[i].err = p.describeImages(ctx, k, region, v)
		}()
	}
	wg.Wait()
	for i, owner := range owners {
		if results[i].err != nil {
			return nil, results[i].err
		}
		for _, im := range results[i].imgs {
			if !im.supported() {
				continue
			}
			for _, f := range byOwner[owner] {
				s := slot{f.id, im.arch()}
				if !f.matches(im) || !containsStr(f.archs, s.arch) {
					continue
				}
				if _, viaSSM := found[s]; viaSSM {
					continue
				}
				if cur, ok := latest[s]; !ok || im.CreationDate > cur.CreationDate {
					im.family, im.source = f.id, apiv1.ImageOfficial
					latest[s] = im
				}
			}
		}
	}
	var out []xmlImage
	for _, f := range families {
		for _, a := range f.archs {
			if im, ok := latest[slot{f.id, a}]; ok {
				out = append(out, im)
			}
		}
	}
	return out, nil
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// accountImages returns the account's own AMIs and the AMIs shared with
// it (explicit launch permission, not public), newest first.
func (p *Provider) accountImages(ctx context.Context, k keys, region string) ([]xmlImage, error) {
	own, err := p.describeImages(ctx, k, region, url.Values{"Owner.1": {"self"}, "Filter.1.Name": {"state"}, "Filter.1.Value.1": {"available"}})
	if err != nil {
		return nil, err
	}
	shared, err := p.describeImages(ctx, k, region, url.Values{"ExecutableBy.1": {"self"},
		"Filter.1.Name": {"state"}, "Filter.1.Value.1": {"available"}, "Filter.2.Name": {"is-public"}, "Filter.2.Value.1": {"false"}})
	if err != nil {
		return nil, err
	}
	ownIDs := map[string]bool{}
	pick := func(list []xmlImage, source string) []xmlImage {
		sort.SliceStable(list, func(i, j int) bool { return list[i].CreationDate > list[j].CreationDate })
		var out []xmlImage
		for _, im := range list {
			if len(out) == maxOwnImages {
				break
			}
			if !im.supported() || (source == apiv1.ImageShared && ownIDs[im.ImageID]) {
				continue
			}
			if source == apiv1.ImageAccount {
				ownIDs[im.ImageID] = true
			}
			im.source = source
			// An own image of an official family keeps its family for
			// filters, but stays an account image.
			for _, f := range awsFamilies {
				if f.matches(im) {
					im.family = f.id
					break
				}
			}
			out = append(out, im)
		}
		return out
	}
	out := pick(own, apiv1.ImageAccount)
	return append(out, pick(shared, apiv1.ImageShared)...), nil
}

// ssmParameters reads public SSM parameters (GetParameters, 10 names per
// call); names AWS does not know are left out.
func (p *Provider) ssmParameters(ctx context.Context, k keys, region string, names []string) (map[string]string, error) {
	out := map[string]string{}
	for start := 0; start < len(names); start += 10 {
		var res struct {
			Parameters []struct {
				Name  string `json:"Name"`
				Value string `json:"Value"`
			} `json:"Parameters"`
		}
		in := map[string]any{"Names": names[start:min(start+10, len(names))]}
		if err := p.c.jsonCall(ctx, k, "ssm", region, "AmazonSSM.GetParameters", in, &res); err != nil {
			return out, err
		}
		for _, prm := range res.Parameters {
			out[prm.Name] = strings.TrimSpace(prm.Value)
		}
	}
	return out, nil
}

// regionImages lists every image offered in region.
func (p *Provider) regionImages(ctx context.Context, k keys, region string) ([]apiv1.CloudOption, error) {
	var official, account []xmlImage
	var oerr, aerr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); official, oerr = p.officialImages(ctx, k, region, awsFamilies) }()
	go func() { defer wg.Done(); account, aerr = p.accountImages(ctx, k, region) }()
	wg.Wait()
	if oerr != nil {
		return nil, oerr
	}
	if aerr != nil {
		return nil, aerr
	}
	out := make([]apiv1.CloudOption, 0, len(official)+len(account))
	for _, im := range append(official, account...) {
		out = append(out, im.option(region))
	}
	return out, nil
}

// ResolveImage validates a typed AMI ID in region with DescribeImages and
// describes it (catalog v2).
func (p *Provider) ResolveImage(ctx context.Context, cred cloud.Credential, region, ref string) (apiv1.CloudOption, error) {
	_, k, err := parseCredential(cred)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	if !regionRe.MatchString(region) {
		return apiv1.CloudOption{}, invalid("region", "aws: %q is not a region", region)
	}
	if !amiRe.MatchString(ref) {
		return apiv1.CloudOption{}, invalid("image", "aws: %q is not an AMI ID (ami- and 8 or 17 hexadecimal digits)", ref)
	}
	im, err := p.image(ctx, k, region, ref)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	if !im.supported() {
		return apiv1.CloudOption{}, invalid("image", "aws: image %s is %s; Eridian nodes run on x86_64 or arm64", ref, im.Architecture)
	}
	im.source = apiv1.ImageSpecific
	for _, f := range awsFamilies {
		if f.matches(im) && (im.OwnerID == f.owner || im.OwnerAlias == f.owner) {
			im.family = f.id
			break
		}
	}
	return im.option(region), nil
}

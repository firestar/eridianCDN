package ovh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// ---- region kinds ----

// Region kinds. OVHcloud sells three: 1-AZ regions (GRA11, SBG5, BHS5,
// US-EAST-VA-1), 3-AZ regions (EU-WEST-PAR, EU-SOUTH-MIL) and Local
// Zones (EU-WEST-LZ-BRU-A …). Their instances have different price plans
// (<flavor>.consumption, .consumption.3AZ, .consumption.LZ.*).
const (
	kind1AZ     = "1az"
	kind3AZ     = "3az"
	kindLocal   = "local_zone"
	kindUnknown = ""
)

var (
	classicRe  = regexp.MustCompile(`^[A-Z]{2,4}[0-9]{1,3}$`)
	numberedRe = regexp.MustCompile(`^[A-Z]{2}-[A-Z]+-[A-Z]+-[0-9]{1,2}$`)
	// threeAZ are the 3-AZ regions OVHcloud documents.
	threeAZ = map[string]bool{"EU-WEST-PAR": true, "EU-SOUTH-MIL": true}
)

func regionKind(r string) string {
	switch {
	case strings.Contains(r, "-LZ-"):
		return kindLocal
	case classicRe.MatchString(r), numberedRe.MatchString(r):
		return kind1AZ
	case threeAZ[r]:
		return kind3AZ
	}
	return kindUnknown
}

// LocalZoneDetail is why Local Zones are not offered.
const LocalZoneDetail = "OVHcloud Local Zone: OVHcloud's Local Zone documentation (features, capabilities and limitations, 2026-01-16) " +
	"does not say that security groups filter the public network there, so Eridian does not create servers in Local Zones"

var places = []struct{ prefix, city, country, geo string }{
	{"GRA", "Gravelines", "France", "Europe"}, {"SBG", "Strasbourg", "France", "Europe"}, {"RBX", "Roubaix", "France", "Europe"},
	{"EU-WEST-PAR", "Paris", "France", "Europe"}, {"EU-SOUTH-MIL", "Milan", "Italy", "Europe"}, {"DE", "Frankfurt", "Germany", "Europe"},
	{"UK", "London", "United Kingdom", "Europe"}, {"WAW", "Warsaw", "Poland", "Europe"}, {"BHS", "Beauharnois", "Canada", "North America"},
	{"CA-EAST-TOR", "Toronto", "Canada", "North America"}, {"US-EAST-VA", "Vint Hill", "United States", "North America"},
	{"US-WEST-OR", "Hillsboro", "United States", "North America"}, {"SGP", "Singapore", "Singapore", "Asia Pacific"},
	{"SYD", "Sydney", "Australia", "Asia Pacific"}, {"AP-SOUTH-MUM", "Mumbai", "India", "Asia Pacific"},
}

func describeRegion(r string) (name, geo string) {
	name = r
	for _, p := range places {
		if strings.HasPrefix(r, p.prefix) {
			name, geo = r+" ("+p.city+", "+p.country+")", p.geo
			break
		}
	}
	switch {
	case geo == "" && strings.HasPrefix(r, "EU-"):
		geo = "Europe"
	case geo == "" && (strings.HasPrefix(r, "US-") || strings.HasPrefix(r, "CA-")):
		geo = "North America"
	case geo == "" && strings.HasPrefix(r, "AP-"):
		geo = "Asia Pacific"
	case geo == "" && strings.HasPrefix(r, "AF-"):
		geo = "Africa"
	}
	switch regionKind(r) {
	case kind3AZ:
		name += " · 3-AZ"
	case kindLocal:
		name += " · Local Zone"
	}
	return name, geo
}

// ---- Validate ----

// Validate logs in (the credential works), then proves each service the
// adapter needs without creating anything billable: reads of flavors,
// servers, keypairs, networks, security groups and images in one region,
// and two free writes it undoes at once (a security group and a Nova
// keypair, both named eridian-access-check-<random>). A refused call
// names the missing OVHcloud role. What only a server create can show
// (quotas, flavor stock, the console log) is reported as unverified,
// never as passed.
func (p *Provider) Validate(ctx context.Context, cred cloud.Credential) (cloud.Access, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Access{}, err
	}
	s, err := p.login(ctx, a, false)
	if err != nil {
		return cloud.Access{}, err
	}
	acc := cloud.Access{ProviderAccount: fmt.Sprintf("OVHcloud Public Cloud project %s (%s), OpenStack user %s",
		cmpOr(s.project, "?"), s.projectID, cmpOr(s.user, a.sec.UserName))}
	if sub, ok := a.sec.SubsidiaryOrDefault(); ok {
		acc.ProviderAccount += ", prices of subsidiary " + sub.ID
	} else {
		acc.Unverified = append(acc.Unverified, "prices: no OVHcloud subsidiary is set in the credential, so prices show as unavailable until one is (Rotate credentials > subsidiary)")
	}
	var probe string
	for _, r := range s.regions() {
		if regionKind(r) != kindLocal {
			probe = r
			break
		}
	}
	if probe == "" {
		acc.Missing = append(acc.Missing, "compute, network and image endpoints in at least one region")
		acc.Help = append(acc.Help, apiv1.CloudAccessHelp{Item: acc.Missing[0], URL: "https://www.ovh.com/manager/#/public-cloud",
			Text: "The project's service catalog lists no region with Nova, Neutron and Glance on OVHcloud hosts. Enable a region in Public Cloud > Quota and Regions."})
		return acc, nil
	}
	missing := map[string]bool{}
	reads := []struct{ service, path, role string }{
		{svcCompute, "/flavors", RoleCompute}, {svcCompute, "/servers", RoleCompute}, {svcCompute, "/os-keypairs", RoleCompute},
		{svcNetwork, "/networks", RoleNetwork}, {svcNetwork, "/security-groups", RoleNetworkSecurity}, {svcImage, "/images", RoleImage},
	}
	for _, rd := range reads {
		err := p.do(ctx, a, rd.service, probe, http.MethodGet, rd.path, url.Values{"limit": {"1"}}, nil, nil)
		switch st := restapi.Status(err); {
		case err == nil:
		case st == http.StatusForbidden:
			missing[rd.role] = true
		default:
			return cloud.Access{}, classify(err, rd.role)
		}
	}
	suffix := randomSuffix()
	if err := p.writeCheckGroup(ctx, a, probe, "eridian-access-check-"+suffix); err != nil {
		if restapi.Status(err) == http.StatusForbidden {
			missing[RoleNetworkSecurity] = true
		} else if isQuota(err) {
			acc.Unverified = append(acc.Unverified, RoleNetworkSecurity+" (the free security group write check was refused by the project's quota, not by the role: "+
				cloud.ErrorMessage(classify(err, ""))+")")
			acc.Unverified = append(acc.Unverified, p.quotaSummary(ctx, a, s.regions()))
		} else {
			acc.Unverified = append(acc.Unverified, RoleNetworkSecurity+" (the free security group write check failed: "+cloud.ErrorMessage(classify(err, ""))+")")
		}
	}
	if err := p.writeCheckKeypair(ctx, a, probe, "eridian-access-check-"+suffix); err != nil {
		if restapi.Status(err) == http.StatusForbidden {
			missing[RoleCompute] = true
		} else {
			acc.Unverified = append(acc.Unverified, RoleCompute+" (the free keypair write check failed: "+cloud.ErrorMessage(classify(err, ""))+")")
		}
	}
	for _, r := range RequiredPermissions() {
		if missing[r] {
			acc.Missing = append(acc.Missing, r)
			acc.Help = append(acc.Help, apiv1.CloudAccessHelp{Item: r, URL: "https://www.ovh.com/manager/#/public-cloud",
				Text: "In the OVHcloud Control Panel open the project, Settings > Users & Roles, edit the OpenStack user and tick " + r + " (or Administrator)."})
		}
	}
	if len(s.rejected) > 0 {
		acc.Unverified = append(acc.Unverified, "service catalog endpoints not on OVHcloud https hosts were ignored: "+strings.Join(s.rejected, ", "))
	}
	acc.Unverified = append(acc.Unverified,
		"creating servers (Compute Operator): only a server create proves it",
		"project quotas (instances, cores, RAM, ports): OVHcloud reports a reached quota only when a create exceeds it",
		"flavor stock: a listed flavor can be sold out in a region when the server is created")
	return acc, nil
}

func randomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// writeCheckGroup creates and deletes an empty security group (free).
func (p *Provider) writeCheckGroup(ctx context.Context, a *account, region, name string) error {
	var r struct {
		SG sGroup `json:"security_group"`
	}
	if err := p.do(ctx, a, svcNetwork, region, http.MethodPost, "/security-groups", nil,
		map[string]any{"security_group": map[string]string{"name": name, "description": ManagedMarker + ": access check, deleted at once"}}, &r); err != nil {
		return err
	}
	err := p.do(ctx, a, svcNetwork, region, http.MethodDelete, "/security-groups/"+r.SG.ID, nil, nil, nil)
	if restapi.Status(err) == http.StatusNotFound {
		err = nil
	}
	return err
}

// writeCheckKeypair imports and deletes a keypair whose private key is
// thrown away at once (free).
func (p *Provider) writeCheckKeypair(ctx context.Context, a *account, region, name string) error {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		return err
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
	if err := p.do(ctx, a, svcCompute, region, http.MethodPost, "/os-keypairs", nil,
		map[string]any{"keypair": map[string]string{"name": name, "public_key": line}}, nil); err != nil {
		return err
	}
	err = p.do(ctx, a, svcCompute, region, http.MethodDelete, "/os-keypairs/"+name, nil, nil, nil)
	if restapi.Status(err) == http.StatusNotFound {
		err = nil
	}
	return err
}

// ---- catalog v2 ----

// Regions lists the project's regions with compute, network and image
// services. Local Zones are listed unavailable (LocalZoneDetail), and so
// are regions whose public network security groups cannot filter
// (publicNetwork), so the console never preselects a region whose
// catalog would be refused. Other probe failures (a missing role, a
// transient error) leave the region available: its catalog then shows
// the real error.
func (p *Provider) Regions(ctx context.Context, cred cloud.Credential) ([]apiv1.CloudRegionInfo, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	s, err := p.login(ctx, a, false)
	if err != nil {
		return nil, err
	}
	list := s.regions()
	out := make([]apiv1.CloudRegionInfo, len(list))
	var wg sync.WaitGroup
	sem := make(chan struct{}, regionProbes)
	for i, r := range list {
		name, geo := describeRegion(r)
		out[i] = apiv1.CloudRegionInfo{ID: r, Name: name, Geography: geo, Available: true}
		if regionKind(r) == kindLocal {
			out[i].Available, out[i].Reason, out[i].Detail = false, apiv1.RegionRestricted, LocalZoneDetail
			continue
		}
		wg.Add(1)
		go func(info *apiv1.CloudRegionInfo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if why := unusableRegion(p.publicNetwork(ctx, a, info.ID)); why != "" {
				info.Available, info.Reason, info.Detail = false, apiv1.RegionRestricted, why
			}
			// A region without room for Eridian's security groups stays
			// available (card B11): its firewall plan says the servers get
			// the default group and their own firewall.
		}(&out[i])
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, classify(err, "")
	}
	return out, nil
}

// regionProbes bounds the concurrent network checks of Regions.
const regionProbes = 8

// unusableRegion is why publicNetwork refused a region for good (no
// security groups, port security off, no single public network), ""
// for success and for errors that do not describe the region itself.
func unusableRegion(_ netInfo, err error) string {
	var e *apiv1.Error
	if err == nil || !errors.As(err, &e) || e.Code != apiv1.CodeFailedPrecondition || e.Field != "region" {
		return ""
	}
	// "ovh: <region>: <why>" -> "<why>": the region list names the region.
	msg := e.Message
	if rest, ok := strings.CutPrefix(msg, "ovh: "); ok {
		if _, why, ok := strings.Cut(rest, ": "); ok {
			msg = why
		}
	}
	return msg
}

// Network is the only network the adapter offers: OVHcloud's public
// network (Ext-Net, "Public Mode": an IPv4 and an IPv6 address per
// instance).
const Network = "public"

// ---- OpenStack shapes ----

type nFlavor struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	VCPUs    int    `json:"vcpus"`
	RAM      int    `json:"ram"`  // MiB
	Disk     int    `json:"disk"` // GB (local root disk)
	Disabled bool   `json:"OS-FLV-DISABLED:disabled"`
	Public   *bool  `json:"os-flavor-access:is_public"`
}

type gImage struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	Visibility  string   `json:"visibility"`
	Owner       string   `json:"owner"`
	OSType      string   `json:"os_type"`
	OSDistro    string   `json:"os_distro"`
	OSVersion   string   `json:"os_version"`
	Arch        string   `json:"architecture"`
	HWArch      string   `json:"hw_architecture"`
	Tags        []string `json:"tags"`
	EridianProp string   `json:"eridian-image"`
	MinDisk     int      `json:"min_disk"`
	MinRAM      int      `json:"min_ram"`
}

type nNetwork struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	External     bool   `json:"router:external"`
	PortSecurity *bool  `json:"port_security_enabled"`
	Status       string `json:"status"`
}

// netInfo is a region's public network and whether security groups
// filter it.
type netInfo struct {
	id   string
	name string
}

// publicNetwork returns the region's public network after checking that
// Neutron has security groups and that they are not switched off on the
// network (port_security_enabled false). Regions failing it are not
// offered: a server there could not be filtered.
func (p *Provider) publicNetwork(ctx context.Context, a *account, region string) (netInfo, error) {
	if regionKind(region) == kindLocal {
		return netInfo{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "ovh: "+region+": "+LocalZoneDetail).WithField("region"))
	}
	key := "net|" + region
	if v, ok := p.cachedVal(a, key); ok {
		id, name, _ := strings.Cut(v, "|")
		return netInfo{id: id, name: name}, nil
	}
	var ext struct {
		Extensions []struct {
			Alias string `json:"alias"`
		} `json:"extensions"`
	}
	if err := p.do(ctx, a, svcNetwork, region, http.MethodGet, "/extensions", nil, nil, &ext); err != nil {
		return netInfo{}, classify(err, RoleNetwork)
	}
	hasSG := false
	for _, e := range ext.Extensions {
		hasSG = hasSG || e.Alias == "security-group"
	}
	if !hasSG {
		return netInfo{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition,
			"ovh: "+region+": the network service has no security groups (extension security-group), so servers could not be filtered; region not offered").WithField("region"))
	}
	var nets struct {
		Networks []nNetwork `json:"networks"`
	}
	if err := p.do(ctx, a, svcNetwork, region, http.MethodGet, "/networks", url.Values{"router:external": {"true"}}, nil, &nets); err != nil {
		return netInfo{}, classify(err, RoleNetwork)
	}
	var pick *nNetwork
	var external []nNetwork
	for _, n := range nets.Networks {
		if n.External {
			external = append(external, n)
		}
	}
	for i := range external {
		if external[i].Name == "Ext-Net" {
			pick = &external[i]
		}
	}
	if pick == nil && len(external) == 1 {
		pick = &external[0]
	}
	switch {
	case pick == nil:
		return netInfo{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "ovh: "+region+": no single public network (Ext-Net) is listed").WithField("region"))
	case pick.PortSecurity != nil && !*pick.PortSecurity:
		return netInfo{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition,
			"ovh: "+region+": security groups are switched off on the public network (port_security_enabled false), so servers could not be filtered; region not offered").WithField("region"))
	}
	p.remember(a, key, pick.ID+"|"+pick.Name)
	return netInfo{id: pick.ID, name: pick.Name}, nil
}

func (p *Provider) flavors(ctx context.Context, a *account, region string) ([]nFlavor, error) {
	var r struct {
		Flavors []nFlavor `json:"flavors"`
	}
	if err := p.do(ctx, a, svcCompute, region, http.MethodGet, "/flavors/detail", nil, nil, &r); err != nil {
		return nil, classify(err, RoleCompute)
	}
	return r.Flavors, nil
}

// images lists the region's active images (public and the project's),
// following Glance's next links.
func (p *Provider) images(ctx context.Context, a *account, region string) ([]gImage, error) {
	var out []gImage
	marker := ""
	err := restapi.Cursor(ctx, 0, func(ctx context.Context, cur string) (string, error) {
		q := url.Values{"status": {"active"}, "limit": {"500"}}
		if cur != "" {
			q.Set("marker", cur)
		}
		var r struct {
			Images []gImage `json:"images"`
			Next   string   `json:"next"`
		}
		if err := p.do(ctx, a, svcImage, region, http.MethodGet, "/images", q, nil, &r); err != nil {
			return "", err
		}
		out = append(out, r.Images...)
		if r.Next == "" || len(r.Images) == 0 {
			return "", nil
		}
		u, err := url.Parse(r.Next)
		if err != nil {
			return "", nil
		}
		marker = u.Query().Get("marker")
		return marker, nil
	})
	return out, classify(err, RoleImage)
}

// ---- sizes ----

// hoursPerMonth converts hourly list prices (OVHcloud bills instances by
// the hour; 730 h/month as for AWS, Azure and GCP).
const hoursPerMonth = 730

// windowsFlavor: OVHcloud's Windows flavors carry the licence (win-…).
func windowsFlavor(name string) bool { return strings.HasPrefix(name, "win-") }

// family is the flavor's series: the part before the first '-' ("b3-8" -> "b3").
func family(name string) string {
	f, _, _ := strings.Cut(name, "-")
	return f
}

// planSuffix is the price plan suffix of region's kind ("" when the kind,
// hence the plan, is not known: no price).
func planSuffix(region string) string {
	switch regionKind(region) {
	case kind1AZ:
		return ".consumption"
	case kind3AZ:
		return ".consumption.3AZ"
	}
	return ""
}

// offerSize turns a flavor into the size offered in region with its
// hourly plan price from pl (nil: prices unavailable, why says so).
func offerSize(f nFlavor, region string, pl *priceList, why string) (apiv1.CloudSize, bool) {
	if windowsFlavor(f.Name) || f.Disabled || (f.Public != nil && !*f.Public) || f.Disk <= 0 || f.VCPUs <= 0 || f.RAM <= 0 {
		return apiv1.CloudSize{}, false
	}
	z := apiv1.CloudSize{ID: f.Name, Type: f.Name, Family: family(f.Name), VCPU: f.VCPUs, MemoryMiB: f.RAM, Arch: "amd64", OS: "linux",
		Regions: []string{region}, IncludedDiskGiB: f.Disk, PriceState: apiv1.PriceUnavailable}
	z.Name = fmt.Sprintf("%s · %d vCPU · %s GB · %d GB disk", strings.ToUpper(f.Name), f.VCPUs,
		strconv.FormatFloat(float64(f.RAM)/1024, 'f', -1, 64), f.Disk)
	suffix := planSuffix(region)
	switch {
	case pl == nil:
		z.Detail = why
	case suffix == "":
		z.Detail = "no price: the region's kind (1-AZ, 3-AZ) is not known, so its price plan cannot be matched safely"
	default:
		pp, ok := pl.Plans[f.Name+suffix]
		switch {
		case !ok:
			z.Detail = "no hourly price plan " + f.Name + suffix + " in the OVHcloud price catalog"
		case pp.Ambiguous:
			z.Detail = "the OVHcloud price catalog lists several hourly prices for " + f.Name + suffix + "; none is used"
		case pp.Windows:
			return apiv1.CloudSize{}, false
		default:
			z.MonthlyNativeMicros, z.PriceState = monthlyMicros(pp.Hourly), apiv1.PriceKnown
			z.GPUs, z.GPUModel = pp.GPUs, pp.GPUModel
		}
	}
	if z.GPUs > 0 {
		z.Accelerated = true
		z.Name += fmt.Sprintf(" · %d× %s", z.GPUs, z.GPUModel)
	}
	z.Name += " · traffic not metered in most regions"
	return z, true
}

// monthlyMicros converts an hourly catalog price (1e-8 currency units:
// 1000000000 = 10.00) to micro-units per month (730 h), rounded up.
func monthlyMicros(hourly int64) int64 {
	n := hourly * hoursPerMonth
	return (n + 99) / 100
}

// ---- images ----

var (
	ubuntuRe = regexp.MustCompile(`(?i)^ubuntu\s+(\d{2}\.\d{2})`)
	debianRe = regexp.MustCompile(`(?i)^debian\s+(\d+)`)
	rockyRe  = regexp.MustCompile(`(?i)^rocky(\s+linux)?\s+(\d+)`)
	almaRe   = regexp.MustCompile(`(?i)^alma\s*linux\s+(\d+)`)
	rpmRe    = regexp.MustCompile(`(?i)^(fedora|centos|rhel|red hat|opensuse|suse)`)
	winRe    = regexp.MustCompile(`(?i)windows`)
)

// imageFamily maps an OVHcloud image (os_distro/os_version properties,
// else its name: "Ubuntu 24.04", "Debian 12", "Rocky Linux 9") to a
// curated family and package format.
func imageFamily(im gImage) (fam, format, version string) {
	distro, ver := strings.ToLower(im.OSDistro), im.OSVersion
	major, _, _ := strings.Cut(ver, ".")
	switch distro {
	case "ubuntu":
		return "ubuntu-" + ver, "deb", ver
	case "debian":
		return "debian-" + major, "deb", ver
	case "rocky":
		return "rocky-" + major, "rpm", ver
	case "almalinux", "alma":
		return "almalinux-" + major, "rpm", ver
	case "fedora", "centos", "rhel", "opensuse", "sles":
		return "", "rpm", ver
	}
	switch n := strings.TrimSpace(im.Name); {
	case ubuntuRe.MatchString(n):
		v := ubuntuRe.FindStringSubmatch(n)[1]
		return "ubuntu-" + v, "deb", v
	case debianRe.MatchString(n):
		v := debianRe.FindStringSubmatch(n)[1]
		return "debian-" + v, "deb", v
	case rockyRe.MatchString(n):
		v := rockyRe.FindStringSubmatch(n)[2]
		return "rocky-" + v, "rpm", v
	case almaRe.MatchString(n):
		v := almaRe.FindStringSubmatch(n)[1]
		return "almalinux-" + v, "rpm", v
	case rpmRe.MatchString(n):
		return "", "rpm", ""
	}
	return "", "", ""
}

func isWindows(im gImage) bool {
	return strings.EqualFold(im.OSType, "windows") || winRe.MatchString(im.Name)
}

func eridianImage(im gImage) bool {
	if im.EridianProp != "" {
		return true
	}
	for _, t := range im.Tags {
		if t == ImageMarker || strings.HasPrefix(t, ImageMarker+"=") {
			return true
		}
	}
	return false
}

// imageOption describes a Glance image; Windows images are not offered
// (the budget providers are Linux only).
func imageOption(im gImage, project string) (apiv1.CloudOption, bool) {
	if im.Status != "" && im.Status != "active" {
		return apiv1.CloudOption{}, false
	}
	if isWindows(im) {
		return apiv1.CloudOption{}, false
	}
	arch := "amd64"
	switch strings.ToLower(cmpOr(im.Arch, im.HWArch)) {
	case "aarch64", "arm64":
		arch = "arm64"
	}
	fam, format, ver := imageFamily(im)
	if _, ok := apiv1.ImageFamily(fam); !ok {
		fam = ""
	}
	o := apiv1.CloudOption{ID: im.ID, Name: im.Name, OS: "linux", Arch: arch, Family: fam, PackageFormat: format, Version: ver}
	switch {
	case im.Visibility == "public" && im.Owner != project:
		o.Source, o.Publisher = apiv1.ImageOfficial, "OVHcloud"
	case im.Visibility == "shared" || im.Visibility == "community":
		o.Source = apiv1.ImageShared
	default:
		o.Source = apiv1.ImageAccount
	}
	o.Eridian = eridianImage(im)
	if arch == "arm64" {
		o.Disabled, o.Reason, o.Detail = true, apiv1.ReasonUnsupported, "arm64 image: OVHcloud Public Cloud flavors are x86-64"
	} else if format == "" && !o.Eridian {
		o.Disabled, o.Reason = true, apiv1.ReasonUnsupported
		o.Detail = "the image's operating system is unknown"
	}
	return o, true
}

// RegionCatalog lists a region's flavors (plan disk, hourly price of the
// account's subsidiary as a monthly figure), Linux images and the public
// network. Regions whose public network is not filtered by security
// groups (and Local Zones) answer failed_precondition.
func (p *Provider) RegionCatalog(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionOffer, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	if !regionRe.MatchString(region) {
		return cloud.RegionOffer{}, invalid("region", "ovh: %q is not a region", region)
	}
	s, err := p.login(ctx, a, false)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	found := false
	for _, r := range s.regions() {
		found = found || r == region
	}
	if !found {
		return cloud.RegionOffer{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "region %q is not offered by this project", region).WithField("region"))
	}
	net, err := p.publicNetwork(ctx, a, region)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	flavors, err := p.flavors(ctx, a, region)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	imgs, err := p.images(ctx, a, region)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	pl, why, err := p.priceListFor(ctx, a)
	if err != nil {
		return cloud.RegionOffer{}, err
	}
	o := cloud.RegionOffer{Currency: "EUR", PricesIncluded: true,
		Networks: []apiv1.CloudOption{{ID: Network, Name: "Public network " + net.name + " (IPv4 and IPv6)", Regions: []string{region}}}}
	if pl != nil {
		o.Currency = pl.Currency
	}
	for _, f := range flavors {
		if z, ok := offerSize(f, region, pl, why); ok {
			o.Sizes = append(o.Sizes, z)
		}
	}
	sort.SliceStable(o.Sizes, func(i, j int) bool {
		if o.Sizes[i].PriceIsKnown() != o.Sizes[j].PriceIsKnown() {
			return o.Sizes[i].PriceIsKnown()
		}
		return o.Sizes[i].MonthlyNativeMicros < o.Sizes[j].MonthlyNativeMicros
	})
	minDisk, maxDisk := 0, 0
	for _, z := range o.Sizes {
		if minDisk == 0 || z.IncludedDiskGiB < minDisk {
			minDisk = z.IncludedDiskGiB
		}
		maxDisk = max(maxDisk, z.IncludedDiskGiB)
	}
	// The boot disk is the flavor's local disk: no disk price and no
	// disk choice (Block Storage volumes are never used as boot disks).
	o.Disk = apiv1.CloudDisk{Type: "plan", MinGiB: max(minDisk, 1), MaxGiB: max(maxDisk, 1)}
	for _, im := range imgs {
		if opt, ok := imageOption(im, s.projectID); ok {
			opt.Regions = []string{region}
			o.Images = append(o.Images, opt)
		}
	}
	return o, nil
}

// RegionPrices is never needed (PricesIncluded); it answers from the
// region catalog for completeness.
func (p *Provider) RegionPrices(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionPrices, error) {
	o, err := p.RegionCatalog(ctx, cred, region)
	if err != nil {
		return cloud.RegionPrices{}, err
	}
	out := cloud.RegionPrices{Sizes: map[string]int64{}}
	for _, z := range o.Sizes {
		if z.PriceIsKnown() {
			out.Sizes[z.ID] = z.MonthlyNativeMicros
		}
	}
	return out, nil
}

var imageIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ResolveImage accepts a Glance image ID of the region.
func (p *Provider) ResolveImage(ctx context.Context, cred cloud.Credential, region, ref string) (apiv1.CloudOption, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	im, err := p.resolveImage(ctx, a, region, ref)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	s, err := p.login(ctx, a, false)
	if err != nil {
		return apiv1.CloudOption{}, err
	}
	o, ok := imageOption(*im, s.projectID)
	if !ok {
		return apiv1.CloudOption{}, invalid("image", "ovh: image %s cannot be used (Windows or not active)", ref)
	}
	o.Source, o.Regions = apiv1.ImageSpecific, []string{region}
	return o, nil
}

func (p *Provider) resolveImage(ctx context.Context, a *account, region, ref string) (*gImage, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if !imageIDRe.MatchString(ref) {
		return nil, invalid("image", "ovh: %q is not an image ID (a UUID from the region's image list)", ref)
	}
	var im gImage
	err := p.do(ctx, a, svcImage, region, http.MethodGet, "/images/"+ref, nil, nil, &im)
	if restapi.Status(err) == http.StatusNotFound {
		return nil, invalid("image", "ovh: image %s does not exist in %s", ref, region)
	}
	if err != nil {
		return nil, classify(err, RoleImage)
	}
	return &im, nil
}

// ---- catalog v1 ----

// Catalog is the v1 catalog: every offered region with its sizes and
// images. Prices are native (NativeCurrency/MonthlyNativeMicros); USD
// amounts are left to the v2 catalog (contract v49 section 5). Regions
// that cannot be filtered are left out.
func (p *Provider) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	regions, err := p.Regions(ctx, cred)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	c := apiv1.CloudCatalog{Currency: "USD"}
	for _, r := range regions {
		if !r.Available {
			continue
		}
		o, err := p.RegionCatalog(ctx, cred, r.ID)
		if apiv1.CodeOf(err) == apiv1.CodeFailedPrecondition {
			continue
		}
		if err != nil {
			return apiv1.CloudCatalog{}, err
		}
		c.Regions = append(c.Regions, apiv1.CloudRegion{ID: r.ID, Name: r.Name})
		c.NativeCurrency, c.Disk = o.Currency, o.Disk
		for _, z := range o.Sizes {
			if z.Disabled || !z.PriceIsKnown() {
				continue
			}
			z.NativeCurrency, z.MonthlyUSDMicros, z.PriceState, z.CurrencyRateMissing = o.Currency, 0, apiv1.PriceUnavailable, true
			z.ID = z.Type + "@" + r.ID
			c.Sizes = append(c.Sizes, z)
		}
		c.Images = append(c.Images, o.Images...)
	}
	c.Networks = []apiv1.CloudOption{{ID: Network, Name: "Public network Ext-Net (IPv4 and IPv6)"}}
	c.CurrencyRateMissing = c.NativeCurrency != "" && c.NativeCurrency != "USD"
	return c, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

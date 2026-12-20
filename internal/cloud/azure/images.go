package azure

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	apiv1 "eridian/api/v1"
)

// Images (card CS3): references, resolution for Create and typed IDs, and
// the per-location image list of catalog v2 — the latest version of every
// SKU of the supported publishers (listed through publishers/offers/skus/
// versions), the subscription's managed images and its Azure Compute
// Gallery images.

// imageRef is a catalog image ID: a marketplace URN
// "<publisher>:<offer>:<sku>:<version>" ("latest" = newest),
// "image:<resource group>:<name>" for a managed image of the subscription,
// or the resource ID of a managed image, an Azure Compute Gallery image
// definition (its latest version in the location) or gallery image
// version.
type imageRef struct {
	Publisher, Offer, SKU, Version string
	Group, Name                    string // managed image (image:<rg>:<name>)
	ID                             string // resource ID
}

var (
	urnPartRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	managedIDRe  = regexp.MustCompile(`(?i)^/subscriptions/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/resourceGroups/([^/]+)/providers/Microsoft\.Compute/images/([^/]+)$`)
	galleryIDRe  = regexp.MustCompile(`(?i)^/subscriptions/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/resourceGroups/([^/]+)/providers/Microsoft\.Compute/galleries/([^/]+)/images/([^/]+)(/versions/([^/]+))?$`)
	galleryVerRe = regexp.MustCompile(`^\d{1,9}\.\d{1,9}\.\d{1,9}$`)
)

func parseImage(id string) (imageRef, bool) {
	if strings.HasPrefix(id, "/") {
		if m := managedIDRe.FindStringSubmatch(id); m != nil {
			if rgRe.MatchString(m[2]) && nameRe.MatchString(m[3]) {
				return imageRef{ID: id}, true
			}
			return imageRef{}, false
		}
		if m := galleryIDRe.FindStringSubmatch(id); m != nil {
			if !rgRe.MatchString(m[2]) || !urnPartRe.MatchString(m[3]) || !urnPartRe.MatchString(m[4]) || (m[6] != "" && !galleryVerRe.MatchString(m[6])) {
				return imageRef{}, false
			}
			return imageRef{ID: id}, true
		}
		return imageRef{}, false
	}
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

func (r imageRef) gallery() bool { return r.ID != "" && galleryIDRe.MatchString(r.ID) }

// imagePlan is a marketplace plan an image is sold under: deploying it
// needs the plan in the VM and the subscription's acceptance of its terms.
type imagePlan struct {
	Name      string `json:"name"`
	Product   string `json:"product"`
	Publisher string `json:"publisher"`
}

// imageInfo is what Create (and the catalog) know about an image.
type imageInfo struct {
	os, arch, gen string // gen: V1, V2 or ""
	minGiB        int
	version       string
	ref           map[string]any // ARM imageReference
	plan          *imagePlan
	tagged        bool // eridian-image tag (Eridian preinstalled)
}

// image resolves an image in location: the marketplace version ("latest"
// = newest), the managed image or the gallery image version.
func (s *session) image(ctx context.Context, location string, r imageRef) (imageInfo, error) {
	switch {
	case r.managed():
		return s.managedImage(ctx, location, "/subscriptions/"+s.sub+"/resourceGroups/"+url.PathEscape(r.Group)+"/providers/Microsoft.Compute/images/"+url.PathEscape(r.Name), r.Name)
	case r.gallery():
		return s.galleryImage(ctx, location, r.ID)
	case r.ID != "":
		return s.managedImage(ctx, location, r.ID, path.Base(r.ID))
	}
	im, found, err := s.marketplaceImage(ctx, location, r.Publisher, r.Offer, r.SKU, r.Version)
	if err != nil {
		return imageInfo{}, classify(err)
	}
	if !found {
		return imageInfo{}, invalid("image", "azure: image %s:%s:%s:%s is not offered in %s", r.Publisher, r.Offer, r.SKU, r.Version, location)
	}
	return im, nil
}

func (s *session) managedImage(ctx context.Context, location, p, name string) (imageInfo, error) {
	var im struct {
		ID         string            `json:"id"`
		Location   string            `json:"location"`
		Tags       map[string]string `json:"tags"`
		Properties struct {
			HyperVGeneration string `json:"hyperVGeneration"`
			StorageProfile   struct {
				OSDisk struct {
					OSType     string `json:"osType"`
					DiskSizeGB int    `json:"diskSizeGB"`
				} `json:"osDisk"`
			} `json:"storageProfile"`
		} `json:"properties"`
	}
	_, err := s.do(ctx, http.MethodGet, p, url.Values{"api-version": {computeVersion}}, nil, &im)
	if statusOf(err) == http.StatusNotFound {
		return imageInfo{}, invalid("image", "azure: image %s not found", name)
	}
	if err != nil {
		return imageInfo{}, classify(err)
	}
	if !strings.EqualFold(im.Location, location) {
		return imageInfo{}, invalid("image", "azure: image %s is in %s, not %s", name, im.Location, location)
	}
	return imageInfo{os: strings.ToLower(im.Properties.StorageProfile.OSDisk.OSType), arch: managedArch(im.Tags), gen: im.Properties.HyperVGeneration,
		minGiB: max(im.Properties.StorageProfile.OSDisk.DiskSizeGB, diskMinGiB), ref: map[string]any{"id": im.ID}, tagged: hasTag(im.Tags)}, nil
}

func hasTag(tags map[string]string) bool {
	for k := range tags {
		if strings.EqualFold(k, ImageTag) {
			return true
		}
	}
	return false
}

// galleryDef is an Azure Compute Gallery image definition.
type galleryDef struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Tags       map[string]string `json:"tags"`
	Properties struct {
		OSType           string     `json:"osType"`
		HyperVGeneration string     `json:"hyperVGeneration"`
		Architecture     string     `json:"architecture"`
		PurchasePlan     *imagePlan `json:"purchasePlan"`
	} `json:"properties"`
}

// galleryVersion is an image version of a gallery image definition.
type galleryVersion struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Properties struct {
		ProvisioningState string `json:"provisioningState"`
		PublishingProfile struct {
			ExcludeFromLatest bool `json:"excludeFromLatest"`
			TargetRegions     []struct {
				Name string `json:"name"`
			} `json:"targetRegions"`
		} `json:"publishingProfile"`
		StorageProfile struct {
			OSDiskImage struct {
				SizeInGB int `json:"sizeInGB"`
			} `json:"osDiskImage"`
		} `json:"storageProfile"`
	} `json:"properties"`
}

// in reports whether the version is replicated to location (target
// regions carry display names such as "West Europe").
func (v galleryVersion) in(location string) bool {
	for _, r := range v.Properties.PublishingProfile.TargetRegions {
		if strings.EqualFold(strings.ReplaceAll(r.Name, " ", ""), location) {
			return true
		}
	}
	return false
}

// newerVersion compares gallery versions (major.minor.patch).
func newerVersion(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(pa), len(pb)) {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x > y
		}
	}
	return len(pa) > len(pb)
}

// latestGalleryVersion returns the newest version of def usable in
// location (replicated there, not excluded from latest, succeeded).
func (s *session) latestGalleryVersion(ctx context.Context, defID, location string) (*galleryVersion, error) {
	var best *galleryVersion
	err := s.list(ctx, defID+"/versions", url.Values{"api-version": {galleryVersionAPI}}, func(raw json.RawMessage) error {
		var v galleryVersion
		if json.Unmarshal(raw, &v) != nil || !galleryVerRe.MatchString(v.Name) || v.Properties.PublishingProfile.ExcludeFromLatest ||
			!strings.EqualFold(v.Properties.ProvisioningState, "Succeeded") || !v.in(location) {
			return nil
		}
		if best == nil || newerVersion(v.Name, best.Name) {
			best = &v
		}
		return nil
	})
	return best, err
}

func (s *session) galleryImage(ctx context.Context, location, id string) (imageInfo, error) {
	m := galleryIDRe.FindStringSubmatch(id)
	defID := strings.TrimSuffix(id, m[5])
	var def galleryDef
	_, err := s.do(ctx, http.MethodGet, defID, url.Values{"api-version": {galleryVersionAPI}}, nil, &def)
	if statusOf(err) == http.StatusNotFound {
		return imageInfo{}, invalid("image", "azure: gallery image %s not found", m[4])
	}
	if err != nil {
		return imageInfo{}, classify(err)
	}
	var v *galleryVersion
	if m[6] != "" {
		var one galleryVersion
		_, err = s.do(ctx, http.MethodGet, id, url.Values{"api-version": {galleryVersionAPI}}, nil, &one)
		if statusOf(err) == http.StatusNotFound {
			return imageInfo{}, invalid("image", "azure: gallery image version %s/%s not found", m[4], m[6])
		}
		if err != nil {
			return imageInfo{}, classify(err)
		}
		if !one.in(location) {
			return imageInfo{}, invalid("image", "azure: gallery image version %s/%s is not replicated to %s", m[4], m[6], location)
		}
		v = &one
	} else if v, err = s.latestGalleryVersion(ctx, defID, location); err != nil {
		return imageInfo{}, classify(err)
	} else if v == nil {
		return imageInfo{}, invalid("image", "azure: gallery image %s has no version replicated to %s", m[4], location)
	}
	return imageInfo{os: strings.ToLower(def.Properties.OSType), arch: armArch(def.Properties.Architecture), gen: def.Properties.HyperVGeneration,
		minGiB: max(v.Properties.StorageProfile.OSDiskImage.SizeInGB, diskMinGiB), version: v.Name,
		ref: map[string]any{"id": v.ID}, plan: def.Properties.PurchasePlan, tagged: hasTag(def.Tags)}, nil
}

func (s *session) versionsPath(location, publisher, offer, sku string) string {
	return "/subscriptions/" + s.sub + "/providers/Microsoft.Compute/locations/" + location + "/publishers/" + url.PathEscape(publisher) +
		"/artifacttypes/vmimage/offers/" + url.PathEscape(offer) + "/skus/" + url.PathEscape(sku) + "/versions"
}

// marketplaceImage reads one marketplace image version ("latest" =
// newest); found is false when the SKU or version is not offered in
// location.
func (s *session) marketplaceImage(ctx context.Context, location, publisher, offer, sku, version string) (imageInfo, bool, error) {
	base := s.versionsPath(location, publisher, offer, sku)
	resolved := version
	if strings.EqualFold(version, "latest") {
		v, err := s.latestVersion(ctx, base)
		if err != nil || v == "" {
			return imageInfo{}, false, err
		}
		resolved = v
	}
	var v struct {
		Properties struct {
			OSDiskImage struct {
				OS     string `json:"operatingSystem"`
				SizeGB int    `json:"sizeInGb"`
			} `json:"osDiskImage"`
			Architecture     string     `json:"architecture"`
			HyperVGeneration string     `json:"hyperVGeneration"`
			Plan             *imagePlan `json:"plan"`
		} `json:"properties"`
	}
	_, err := s.do(ctx, http.MethodGet, base+"/"+url.PathEscape(resolved), url.Values{"api-version": {computeVersion}}, nil, &v)
	if statusOf(err) == http.StatusNotFound {
		return imageInfo{}, false, nil
	}
	if err != nil {
		return imageInfo{}, false, err
	}
	if v.Properties.Plan != nil && v.Properties.Plan.Name == "" {
		v.Properties.Plan = nil
	}
	return imageInfo{os: strings.ToLower(v.Properties.OSDiskImage.OS), arch: armArch(v.Properties.Architecture), gen: v.Properties.HyperVGeneration,
		minGiB: max(v.Properties.OSDiskImage.SizeGB, diskMinGiB), version: resolved, plan: v.Properties.Plan,
		ref: map[string]any{"publisher": publisher, "offer": offer, "sku": sku, "version": version}}, true, nil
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

// names lists a marketplace listing (offers or SKUs): a JSON array of
// {"name"}; a publisher or offer missing in the location lists nothing.
func (s *session) names(ctx context.Context, p string) ([]string, error) {
	var vs []struct {
		Name string `json:"name"`
	}
	_, err := s.do(ctx, http.MethodGet, p, url.Values{"api-version": {computeVersion}}, nil, &vs)
	if statusOf(err) == http.StatusNotFound {
		return nil, nil
	}
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		if urnPartRe.MatchString(v.Name) {
			out = append(out, v.Name)
		}
	}
	return out, err
}

// ---- marketplace terms ----

// termsAccepted reads whether the subscription accepted the plan's
// marketplace terms (Microsoft.MarketplaceOrdering agreements).
func (s *session) termsAccepted(ctx context.Context, pl imagePlan) (bool, error) {
	var out struct {
		Properties struct {
			Accepted bool `json:"accepted"`
		} `json:"properties"`
	}
	_, err := s.do(ctx, http.MethodGet, "/subscriptions/"+s.sub+"/providers/Microsoft.MarketplaceOrdering/offerTypes/virtualmachine/publishers/"+
		url.PathEscape(pl.Publisher)+"/offers/"+url.PathEscape(pl.Product)+"/plans/"+url.PathEscape(pl.Name)+"/agreements/current",
		url.Values{"api-version": {marketplaceVersion}}, nil, &out)
	if statusOf(err) == http.StatusNotFound {
		return false, nil
	}
	return out.Properties.Accepted, err
}

// TermsCommand is the Azure CLI command that accepts a plan's terms.
func TermsCommand(pl imagePlan) string {
	return fmt.Sprintf("az vm image terms accept --publisher %s --offer %s --plan %s", pl.Publisher, pl.Product, pl.Name)
}

// termsDetail explains a plan image whose terms are not (known to be)
// accepted.
func termsDetail(pl imagePlan, err error) string {
	why := "its marketplace terms are not accepted in this subscription"
	if err != nil {
		why = "its marketplace terms could not be read (" + errorText(classify(err)) + ")"
	}
	return fmt.Sprintf("This image is sold under marketplace plan %s/%s/%s and %s. Accept them once per subscription: %s (or in the Azure portal), then reload the catalog.",
		pl.Publisher, pl.Product, pl.Name, why, TermsCommand(pl))
}

// ---- official images (catalog v2) ----

// imagePublisher is a publisher whose images are listed: offers (and
// SKUs) matching the patterns, latest version of each SKU.
type imagePublisher struct {
	name, format string
	offers       *regexp.Regexp
	skus         *regexp.Regexp // nil: every SKU
	skip         *regexp.Regexp // SKUs never listed
}

// ImagePublishers are the marketplace publishers catalog v2 lists.
var imagePublishers = []imagePublisher{
	// Every Ubuntu LTS server offer (20.04 and 22.04 use the 0001-com
	// offers); Ubuntu Pro (billed extra), confidential and FIPS SKUs are
	// left out.
	{name: "Canonical", format: "deb", offers: regexp.MustCompile(`(?i)^(ubuntu-\d\d_04-lts|0001-com-ubuntu-server-(focal|jammy))$`),
		skip: regexp.MustCompile(`(?i)(^|[-_])(pro|cvm|fips)($|[-_])`)},
	{name: "Debian", format: "deb", offers: regexp.MustCompile(`(?i)^debian-\d+(-arm64)?$`), skip: regexp.MustCompile(`(?i)daily`)},
	{name: "RedHat", format: "rpm", offers: regexp.MustCompile(`(?i)^(rhel|rhel-arm64)$`)},
	{name: "resf", format: "rpm", offers: regexp.MustCompile(`(?i)^rockylinux-(x86_64|aarch64)$`)},
	{name: "almalinux", format: "rpm", offers: regexp.MustCompile(`(?i)^almalinux(-x86_64|-arm)?$`)},
	{name: "SUSE", format: "rpm", offers: regexp.MustCompile(`(?i)^(sles-15-sp\d+(-arm64)?|opensuse-leap-15-\d+(-arm64)?)$`)},
	// Windows Server 2016-2025 Datacenter (desktop experience and Core,
	// Azure Edition, Gen1 and Gen2).
	{name: "MicrosoftWindowsServer", format: "msi", offers: regexp.MustCompile(`(?i)^windowsserver$`),
		skus: regexp.MustCompile(`(?i)^(2016|2019|2022|2025)-datacenter(-azure-edition)?(-server)?(-core)?(-smalldisk)?(-g2|-gensecond)?$`)},
}

func publisherSpec(name string) (imagePublisher, bool) {
	for _, p := range imagePublishers {
		if strings.EqualFold(p.name, name) {
			return p, true
		}
	}
	return imagePublisher{}, false
}

var (
	ubuntuOfferRe = regexp.MustCompile(`(?i)^ubuntu-(\d\d)_04-lts$`)
	leadDigitsRe  = regexp.MustCompile(`^(\d+)`)
	winYearRe     = regexp.MustCompile(`^(2016|2019|2022|2025)`)
)

// familyOf maps a marketplace image to its curated family
// (apiv1.CloudImageFamilies), "" when none fits.
func familyOf(publisher, offer, sku string) string {
	o, k := strings.ToLower(offer), strings.ToLower(sku)
	id := ""
	switch strings.ToLower(publisher) {
	case "canonical":
		switch {
		case ubuntuOfferRe.MatchString(o):
			id = "ubuntu-" + ubuntuOfferRe.FindStringSubmatch(o)[1] + ".04"
		case strings.HasSuffix(o, "-jammy"):
			id = "ubuntu-22.04"
		case strings.HasSuffix(o, "-focal"):
			id = "ubuntu-20.04"
		}
	case "debian":
		id = "debian-" + strings.TrimSuffix(strings.TrimPrefix(o, "debian-"), "-arm64")
	case "redhat":
		switch {
		case strings.HasPrefix(k, "10"):
			id = "rhel-10"
		case leadDigitsRe.MatchString(k):
			id = "rhel-" + k[:1]
		}
	case "resf":
		if m := leadDigitsRe.FindStringSubmatch(k); m != nil {
			id = "rocky-" + m[1]
		}
	case "almalinux":
		if m := leadDigitsRe.FindStringSubmatch(k); m != nil {
			id = "almalinux-" + m[1]
		}
	case "suse":
		switch {
		case strings.HasPrefix(o, "sles-15"):
			id = "sles-15"
		case strings.HasPrefix(o, "opensuse-leap-15"):
			id = "opensuse-leap-15"
		}
	case "microsoftwindowsserver":
		if m := winYearRe.FindStringSubmatch(k); m != nil {
			id = "windows-" + m[1]
			if strings.Contains(k, "core") {
				id += "-core"
			}
		}
	}
	if _, ok := apiv1.ImageFamily(id); !ok {
		return ""
	}
	return id
}

// genLabel is "Gen1"/"Gen2" from a Hyper-V generation.
func genLabel(gen string) string {
	switch strings.ToUpper(gen) {
	case "V1":
		return "Gen1"
	case "V2":
		return "Gen2"
	}
	return ""
}

func joinLabel(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " · ")
}

// marketplaceOption describes a resolved marketplace image as a catalog
// option; plan images whose terms are not accepted are disabled with the
// command that accepts them.
func (s *session) marketplaceOption(ctx context.Context, id, location, publisher, offer, sku string, im imageInfo, source string) apiv1.CloudOption {
	spec, _ := publisherSpec(publisher)
	fam := familyOf(publisher, offer, sku)
	title := offer
	if f, ok := apiv1.ImageFamily(fam); ok {
		title = f.Name
	}
	format := spec.format
	if format == "" && im.os == "windows" {
		format = "msi"
	}
	o := apiv1.CloudOption{ID: id, Name: joinLabel(title, sku, im.arch, genLabel(im.gen)) + " (" + im.version + ")", OS: im.os, Arch: im.arch,
		Regions: []string{location}, Family: fam, Source: source, PackageFormat: format, Publisher: publisher, Version: im.version}
	if im.plan != nil {
		o.Name += " · marketplace plan"
		if ok, err := s.termsAccepted(ctx, *im.plan); !ok || err != nil {
			o.Disabled, o.Reason, o.Detail = true, apiv1.ReasonTermsRequired, termsDetail(*im.plan, err)
		}
	}
	return o
}

// officialImages lists the latest version of every SKU of imagePublishers
// in location.
func (s *session) officialImages(ctx context.Context, location string, concurrency int) ([]apiv1.CloudOption, error) {
	type job struct {
		pub        imagePublisher
		offer, sku string
	}
	var (
		mu    sync.Mutex
		jobs  []job
		first error
	)
	fail := func(err error) {
		mu.Lock()
		if first == nil {
			first = err
		}
		mu.Unlock()
	}
	pubBase := "/subscriptions/" + s.sub + "/providers/Microsoft.Compute/locations/" + location + "/publishers/"
	sem := make(chan struct{}, max(concurrency, 1))
	var wg sync.WaitGroup
	for _, pub := range imagePublishers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			offers, err := s.names(ctx, pubBase+pub.name+"/artifacttypes/vmimage/offers")
			<-sem
			if err != nil {
				fail(err)
				return
			}
			for _, offer := range offers {
				if !pub.offers.MatchString(offer) {
					continue
				}
				sem <- struct{}{}
				skus, err := s.names(ctx, pubBase+pub.name+"/artifacttypes/vmimage/offers/"+url.PathEscape(offer)+"/skus")
				<-sem
				if err != nil {
					fail(err)
					return
				}
				mu.Lock()
				for _, sku := range skus {
					if (pub.skus == nil || pub.skus.MatchString(sku)) && (pub.skip == nil || !pub.skip.MatchString(sku)) {
						jobs = append(jobs, job{pub, offer, sku})
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if first != nil {
		return nil, first
	}
	out := make([]apiv1.CloudOption, len(jobs))
	keep := make([]bool, len(jobs))
	for i, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			im, found, err := s.marketplaceImage(ctx, location, j.pub.name, j.offer, j.sku, "latest")
			if err != nil {
				fail(err)
				return
			}
			if !found {
				return
			}
			out[i] = s.marketplaceOption(ctx, j.pub.name+":"+j.offer+":"+j.sku+":latest", location, j.pub.name, j.offer, j.sku, im, apiv1.ImageOfficial)
			keep[i] = true
		}()
	}
	wg.Wait()
	if first != nil {
		return nil, first
	}
	res := make([]apiv1.CloudOption, 0, len(out))
	for i, o := range out {
		if keep[i] {
			res = append(res, o)
		}
	}
	return res, nil
}

// ---- the subscription's own images (catalog v2) ----

// maxOwnImages bounds managed images and gallery versions listed per
// location.
const maxOwnImages = 500

// accountImages lists the subscription's managed images in location
// (every succeeded one; tagged eridian-image = Eridian preinstalled).
func (s *session) accountImages(ctx context.Context, location string) ([]apiv1.CloudOption, error) {
	var out []apiv1.CloudOption
	err := s.list(ctx, "/subscriptions/"+s.sub+"/providers/Microsoft.Compute/images", url.Values{"api-version": {computeVersion}}, func(raw json.RawMessage) error {
		var im struct {
			ID         string            `json:"id"`
			Name       string            `json:"name"`
			Location   string            `json:"location"`
			Tags       map[string]string `json:"tags"`
			Properties struct {
				ProvisioningState string `json:"provisioningState"`
				HyperVGeneration  string `json:"hyperVGeneration"`
				StorageProfile    struct {
					OSDisk struct {
						OSType string `json:"osType"`
					} `json:"osDisk"`
				} `json:"storageProfile"`
			} `json:"properties"`
		}
		if json.Unmarshal(raw, &im) != nil || !strings.EqualFold(im.Properties.ProvisioningState, "Succeeded") || !strings.EqualFold(im.Location, location) {
			return nil
		}
		g := groupOf(im.ID)
		id := "image:" + g + ":" + im.Name
		if !rgRe.MatchString(g) || !nameRe.MatchString(im.Name) || len(id) > 128 || len(out) >= maxOwnImages {
			return nil
		}
		os := strings.ToLower(im.Properties.StorageProfile.OSDisk.OSType)
		arch := managedArch(im.Tags)
		o := apiv1.CloudOption{ID: id, Name: joinLabel(trim(im.Name), arch, genLabel(im.Properties.HyperVGeneration)) + " (" + g + ")",
			OS: os, Arch: arch, Regions: []string{location}, Eridian: hasTag(im.Tags), Source: apiv1.ImageAccount}
		if os == "windows" {
			o.PackageFormat = "msi"
		}
		out = append(out, o)
		return nil
	})
	return out, err
}

// galleryImages lists the newest version in location of every image
// definition in the subscription's Azure Compute Galleries.
func (s *session) galleryImages(ctx context.Context, location string, concurrency int) ([]apiv1.CloudOption, error) {
	var galleries []string
	err := s.list(ctx, "/subscriptions/"+s.sub+"/providers/Microsoft.Compute/galleries", url.Values{"api-version": {galleryVersionAPI}}, func(raw json.RawMessage) error {
		var g struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &g) == nil && strings.HasPrefix(g.ID, "/subscriptions/") && len(galleries) < 50 {
			galleries = append(galleries, g.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var defs []galleryDef
	for _, gid := range galleries {
		err := s.list(ctx, gid+"/images", url.Values{"api-version": {galleryVersionAPI}}, func(raw json.RawMessage) error {
			var d galleryDef
			if json.Unmarshal(raw, &d) == nil && galleryIDRe.MatchString(d.ID) && len(defs) < maxOwnImages {
				defs = append(defs, d)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]*apiv1.CloudOption, len(defs))
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	sem := make(chan struct{}, max(concurrency, 1))
	for i, d := range defs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			v, err := s.latestGalleryVersion(ctx, d.ID, location)
			if err != nil {
				mu.Lock()
				first = err
				mu.Unlock()
				return
			}
			if v == nil || len(v.ID) > apiv1.MaxCloudImageRef {
				return
			}
			m := galleryIDRe.FindStringSubmatch(d.ID)
			os := strings.ToLower(d.Properties.OSType)
			arch := armArch(d.Properties.Architecture)
			o := apiv1.CloudOption{ID: v.ID, Name: joinLabel(d.Name+" "+v.Name, arch, genLabel(d.Properties.HyperVGeneration)) + " (gallery " + m[3] + ")",
				OS: os, Arch: arch, Regions: []string{location}, Eridian: hasTag(d.Tags), Source: apiv1.ImageAccount, Version: v.Name}
			if os == "windows" {
				o.PackageFormat = "msi"
			}
			if pl := d.Properties.PurchasePlan; pl != nil && pl.Name != "" {
				if ok, err := s.termsAccepted(ctx, *pl); !ok || err != nil {
					o.Disabled, o.Reason, o.Detail = true, apiv1.ReasonTermsRequired, termsDetail(*pl, err)
				}
			}
			out[i] = &o
		}()
	}
	wg.Wait()
	if first != nil {
		return nil, first
	}
	var res []apiv1.CloudOption
	for _, o := range out {
		if o != nil {
			res = append(res, *o)
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Name < res[j].Name })
	return res, nil
}

// imageOption describes a typed image reference resolved in location.
func (s *session) imageOption(ctx context.Context, ref, location string, r imageRef, im imageInfo) apiv1.CloudOption {
	if !r.managed() && r.ID == "" {
		return s.marketplaceOption(ctx, ref, location, r.Publisher, r.Offer, r.SKU, im, apiv1.ImageSpecific)
	}
	name := r.Name
	if name == "" {
		name = path.Base(r.ID)
	}
	o := apiv1.CloudOption{ID: ref, Name: joinLabel(name, im.arch, genLabel(im.gen)), OS: im.os, Arch: im.arch, Regions: []string{location},
		Eridian: im.tagged, Source: apiv1.ImageSpecific, Version: im.version}
	if im.os == "windows" {
		o.PackageFormat = "msi"
	}
	if im.plan != nil && im.plan.Name != "" {
		if ok, err := s.termsAccepted(ctx, *im.plan); !ok || err != nil {
			o.Disabled, o.Reason, o.Detail = true, apiv1.ReasonTermsRequired, termsDetail(*im.plan, err)
		}
	}
	return o
}

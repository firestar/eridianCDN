package azuremock

import (
	"net/http"
	"regexp"
	"strings"
)

// Mock marketplace, Compute Gallery and marketplace-terms routes for
// catalog v2 (card CS3). Names mirror real Azure publishers, offers and
// SKUs; listings include offers and SKUs the adapter must skip.

type image struct {
	pub, offer, sku, os, arch, gen, version string
	plan                                    bool
	only                                    string // only in this location ("" = everywhere)
}

var images = []image{
	{pub: "Canonical", offer: "ubuntu-24_04-lts", sku: "server", os: "Linux", arch: "x64", gen: "V2", version: "24.04.202412010"},
	{pub: "Canonical", offer: "ubuntu-24_04-lts", sku: "server-gen1", os: "Linux", arch: "x64", gen: "V1", version: "24.04.202412010"},
	{pub: "Canonical", offer: "ubuntu-24_04-lts", sku: "server-arm64", os: "Linux", arch: "Arm64", gen: "V2", version: "24.04.202412010", only: "westeurope"},
	{pub: "Canonical", offer: "ubuntu-24_04-lts", sku: "ubuntu-pro", os: "Linux", arch: "x64", gen: "V2", version: "24.04.202412010"},   // skipped (Pro)
	{pub: "Canonical", offer: "ubuntu-24_04-lts", sku: "cvm", os: "Linux", arch: "x64", gen: "V2", version: "24.04.202412010"},          // skipped (confidential)
	{pub: "Canonical", offer: "ubuntu-24_04-lts-daily", sku: "server", os: "Linux", arch: "x64", gen: "V2", version: "24.04.202412190"}, // skipped (daily offer)
	{pub: "Canonical", offer: "0001-com-ubuntu-server-jammy", sku: "22_04-lts-gen2", os: "Linux", arch: "x64", gen: "V2", version: "22.04.202412010"},
	{pub: "Canonical", offer: "0001-com-ubuntu-server-jammy", sku: "22_04-lts-arm64", os: "Linux", arch: "Arm64", gen: "V2", version: "22.04.202412010"},
	{pub: "Canonical", offer: "0001-com-ubuntu-server-focal", sku: "20_04-lts-gen2", os: "Linux", arch: "x64", gen: "V2", version: "20.04.202412010"},
	{pub: "Debian", offer: "debian-12", sku: "12-gen2", os: "Linux", arch: "x64", gen: "V2", version: "0.20241201.1948"},
	{pub: "Debian", offer: "debian-12", sku: "12-arm64", os: "Linux", arch: "Arm64", gen: "V2", version: "0.20241201.1948"},
	{pub: "Debian", offer: "debian-11", sku: "11-gen2", os: "Linux", arch: "x64", gen: "V2", version: "0.20241201.1948"},
	{pub: "Debian", offer: "debian-12-daily", sku: "12-gen2", os: "Linux", arch: "x64", gen: "V2", version: "0.20241219.1966"}, // skipped
	{pub: "RedHat", offer: "RHEL", sku: "9-lvm-gen2", os: "Linux", arch: "x64", gen: "V2", version: "9.5.2024120100"},
	{pub: "RedHat", offer: "RHEL", sku: "810-gen2", os: "Linux", arch: "x64", gen: "V2", version: "8.10.2024120100"},
	{pub: "RedHat", offer: "rhel-arm64", sku: "9_4-arm64", os: "Linux", arch: "Arm64", gen: "V2", version: "9.4.2024120100"},
	{pub: "RedHat", offer: "RHEL-SAP-HA", sku: "9_2", os: "Linux", arch: "x64", gen: "V2", version: "9.2.2024120100"}, // skipped
	{pub: "resf", offer: "rockylinux-x86_64", sku: "9-base", os: "Linux", arch: "x64", gen: "V2", version: "9.5.20241118", plan: true},
	{pub: "resf", offer: "rockylinux-aarch64", sku: "9-base", os: "Linux", arch: "Arm64", gen: "V2", version: "9.5.20241118", plan: true},
	{pub: "almalinux", offer: "almalinux-x86_64", sku: "9-gen2", os: "Linux", arch: "x64", gen: "V2", version: "9.5.2024111901"},
	{pub: "almalinux", offer: "almalinux", sku: "8_7-gen2", os: "Linux", arch: "x64", gen: "V2", version: "8.7.2022122001", plan: true},
	{pub: "SUSE", offer: "sles-15-sp6", sku: "gen2", os: "Linux", arch: "x64", gen: "V2", version: "2024.12.01"},
	{pub: "SUSE", offer: "sles-15-sp6-arm64", sku: "gen2", os: "Linux", arch: "Arm64", gen: "V2", version: "2024.12.01"},
	{pub: "SUSE", offer: "opensuse-leap-15-6", sku: "gen2", os: "Linux", arch: "x64", gen: "V2", version: "2024.12.01"},
	{pub: "SUSE", offer: "sles-15-sp6-byos", sku: "gen2", os: "Linux", arch: "x64", gen: "V2", version: "2024.12.01"}, // skipped
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2016-datacenter-gensecond", os: "Windows", arch: "x64", gen: "V2", version: "14393.7515.241203"},
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2016-datacenter-server-core-g2", os: "Windows", arch: "x64", gen: "V2", version: "14393.7515.241203"},
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2019-datacenter", os: "Windows", arch: "x64", gen: "V1", version: "17763.6532.241203"},
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2019-datacenter-core-g2", os: "Windows", arch: "x64", gen: "V2", version: "17763.6532.241203"},
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2022-datacenter-azure-edition", os: "Windows", arch: "x64", gen: "V2", version: "20348.2849.241203"},
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2022-datacenter-azure-edition-core", os: "Windows", arch: "x64", gen: "V2", version: "20348.2849.241203"},
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2025-datacenter-g2", os: "Windows", arch: "x64", gen: "V2", version: "26100.2605.241203"},
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2025-datacenter-azure-edition-core", os: "Windows", arch: "x64", gen: "V2", version: "26100.2605.241203"},
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2019-datacenter-with-containers", os: "Windows", arch: "x64", gen: "V1", version: "17763.6532.241203"}, // skipped
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2022-datacenter-zhcn", os: "Windows", arch: "x64", gen: "V1", version: "20348.2849.241203"},            // skipped
	{pub: "MicrosoftWindowsServer", offer: "WindowsServer", sku: "2012-r2-datacenter", os: "Windows", arch: "x64", gen: "V1", version: "9600.21620.231004"},              // skipped
	{pub: "MicrosoftWindowsServer", offer: "windows-cvm", sku: "2022-datacenter-cvm", os: "Windows", arch: "x64", gen: "V2", version: "20348.2849.241203"},               // skipped
}

func findImage(loc, pub, offer, sku string) (image, bool) {
	for _, im := range images {
		if strings.EqualFold(im.pub, pub) && strings.EqualFold(im.offer, offer) && strings.EqualFold(im.sku, sku) && (im.only == "" || im.only == loc) {
			return im, true
		}
	}
	return image{}, false
}

// Compute Gallery fixture IDs.
const (
	GalleryID    = "/subscriptions/" + Sub + "/resourceGroups/golden/providers/Microsoft.Compute/galleries/eridiangallery"
	GalleryDefID = GalleryID + "/images/eridian-node"
)

var (
	offersRe      = regexp.MustCompile(`^/subscriptions/[^/]+/providers/microsoft\.compute/locations/([^/]+)/publishers/([^/]+)/artifacttypes/vmimage/offers$`)
	skuListRe     = regexp.MustCompile(`^/subscriptions/[^/]+/providers/microsoft\.compute/locations/([^/]+)/publishers/([^/]+)/artifacttypes/vmimage/offers/([^/]+)/skus$`)
	agreementRe   = regexp.MustCompile(`^/subscriptions/[^/]+/providers/microsoft\.marketplaceordering/offertypes/virtualmachine/publishers/([^/]+)/offers/([^/]+)/plans/([^/]+)/agreements/current$`)
	galleryListRe = regexp.MustCompile(`^/subscriptions/[^/]+/providers/microsoft\.compute/galleries$`)
	galleryPathRe = regexp.MustCompile(`^/subscriptions/[^/]+/resourcegroups/golden/providers/microsoft\.compute/galleries/eridiangallery/images(/eridian-node(/versions(/[0-9.]+)?)?)?$`)
)

func galleryVersions() []any {
	v := func(name string, regions []string, exclude bool) map[string]any {
		var tr []any
		for _, r := range regions {
			tr = append(tr, map[string]any{"name": r})
		}
		return map[string]any{"id": GalleryDefID + "/versions/" + name, "name": name, "properties": map[string]any{"provisioningState": "Succeeded",
			"publishingProfile": map[string]any{"excludeFromLatest": exclude, "targetRegions": tr},
			"storageProfile":    map[string]any{"osDiskImage": map[string]any{"sizeInGB": 32}}}}
	}
	return []any{v("1.0.0", []string{"West Europe"}, false), v("1.10.0", []string{"West Europe", "East US"}, false),
		v("1.2.0", []string{"West Europe"}, false), v("2.0.0", []string{"West Europe"}, true)}
}

// catalogRoute answers catalog v2 requests; false when lp is not one.
func (m *Server) catalogRoute(w http.ResponseWriter, r *http.Request, lp string) bool {
	if r.Method != http.MethodGet {
		return false
	}
	switch {
	case offersRe.MatchString(lp):
		g := offersRe.FindStringSubmatch(lp)
		m.count1("offers")
		seen := map[string]bool{}
		out := []any{}
		for _, im := range images {
			if strings.EqualFold(im.pub, g[2]) && !seen[im.offer] && (im.only == "" || im.only == g[1]) {
				seen[im.offer] = true
				out = append(out, map[string]any{"name": im.offer, "location": g[1]})
			}
		}
		if len(out) == 0 {
			armErr(w, 404, "NotFound", "publisher not found", "")
			return true
		}
		writeJSON(w, 200, out)
	case skuListRe.MatchString(lp):
		g := skuListRe.FindStringSubmatch(lp)
		m.count1("skus list")
		out := []any{}
		for _, im := range images {
			if strings.EqualFold(im.pub, g[2]) && strings.EqualFold(im.offer, g[3]) && (im.only == "" || im.only == g[1]) {
				out = append(out, map[string]any{"name": im.sku, "location": g[1]})
			}
		}
		writeJSON(w, 200, out)
	case agreementRe.MatchString(lp):
		g := agreementRe.FindStringSubmatch(lp)
		m.Mu.Lock()
		ok := m.Accepted[g[1]+"/"+g[2]+"/"+g[3]]
		m.Calls["agreements"]++
		m.Mu.Unlock()
		writeJSON(w, 200, map[string]any{"name": g[3], "properties": map[string]any{"publisher": g[1], "product": g[2], "plan": g[3], "accepted": ok}})
	case galleryListRe.MatchString(lp):
		m.Mu.Lock()
		denied := m.NoGallery
		m.Mu.Unlock()
		if denied {
			armErr(w, 403, "AuthorizationFailed", "does not have authorization to perform action 'Microsoft.Compute/galleries/read'", "")
			return true
		}
		writeJSON(w, 200, map[string]any{"value": []any{map[string]any{"id": GalleryID, "name": "eridiangallery", "location": "westeurope"}}})
	case galleryPathRe.MatchString(lp):
		g := galleryPathRe.FindStringSubmatch(lp)
		def := map[string]any{"id": GalleryDefID, "name": "eridian-node", "tags": map[string]any{"eridian-image": "1"},
			"properties": map[string]any{"osType": "Linux", "hyperVGeneration": "V2", "architecture": "x64",
				"identifier": map[string]any{"publisher": "eridian", "offer": "node", "sku": "1"}}}
		switch {
		case g[1] == "":
			writeJSON(w, 200, map[string]any{"value": []any{def}})
		case g[2] == "":
			writeJSON(w, 200, def)
		case g[3] == "":
			writeJSON(w, 200, map[string]any{"value": galleryVersions()})
		default:
			for _, v := range galleryVersions() {
				if vm := v.(map[string]any); vm["name"] == strings.TrimPrefix(g[3], "/") {
					writeJSON(w, 200, vm)
					return true
				}
			}
			armErr(w, 404, "ResourceNotFound", "version not found", "")
		}
	default:
		return false
	}
	return true
}

func (m *Server) count1(op string) {
	m.Mu.Lock()
	m.Calls[op]++
	m.Mu.Unlock()
}

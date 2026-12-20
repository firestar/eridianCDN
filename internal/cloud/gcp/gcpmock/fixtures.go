package gcpmock

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Fixture data (read-only once the package is initialised).
var (
	zones = []struct{ name, status, deprecated string }{
		{"us-central1-a", "UP", ""}, {"us-central1-b", "UP", ""}, {"europe-west4-a", "UP", ""}, {"us-east1-b", "DOWN", ""},
		{"us-central1-z", "UP", "DEPRECATED"},
	}
	machineTypes = map[string]map[string]any{
		"e2-medium":     {"guestCpus": 2, "memoryMb": 4096, "isSharedCpu": true, "architecture": "X86_64"},
		"n2-standard-2": {"guestCpus": 2, "memoryMb": 8192, "isSharedCpu": false, "architecture": "X86_64"},
		// Arm comes from the API's architecture field.
		"t2a-standard-2": {"guestCpus": 2, "memoryMb": 8192, "isSharedCpu": false, "architecture": "ARM64"},
		"n1-standard-1":  {"guestCpus": 1, "memoryMb": 3840, "isSharedCpu": false, "architecture": "X86_64"},
		"g2-standard-4": {"guestCpus": 4, "memoryMb": 16384, "architecture": "X86_64",
			"accelerators": []map[string]any{{"guestAcceleratorType": "nvidia-l4", "guestAcceleratorCount": 1}}},
		"a2-highgpu-1g": {"guestCpus": 12, "memoryMb": 87040, "architecture": "X86_64",
			"accelerators": []map[string]any{{"guestAcceleratorType": "nvidia-tesla-a100", "guestAcceleratorCount": 1}}},
		"c4-standard-2":  {"guestCpus": 2, "memoryMb": 7680, "architecture": "X86_64"},
		"c4a-standard-1": {"guestCpus": 1, "memoryMb": 4096, "architecture": "ARM64"},
		"n1-old-1":       {"guestCpus": 1, "memoryMb": 3840, "architecture": "X86_64", "deprecated": map[string]string{"state": "OBSOLETE"}},
	}
	// offered lists machine types per zone.
	offered = map[string][]string{
		"us-central1-a": {"e2-medium", "n2-standard-2", "t2a-standard-2", "n1-standard-1", "g2-standard-4", "a2-highgpu-1g",
			"c4-standard-2", "c4a-standard-1", "n1-old-1"},
		"us-central1-b":  {"e2-medium", "n2-standard-2", "n1-standard-1"},
		"europe-west4-a": {"e2-medium", "n2-standard-2"},
		"us-east1-b":     {"e2-medium"},
	}
	// sharedSubnets are Shared VPC subnetworks (network in a host
	// project), reachable only by subnetworks.get.
	sharedSubnets = map[string][]map[string]string{
		"regions/us-central1": {{"name": "shared-sub", "network": "https://www.googleapis.com/compute/v1/projects/host-project-1/global/networks/shared",
			"ipCidrRange": "10.10.0.0/20"}},
	}
	images = map[string]map[string]any{
		"ubuntu-os-cloud/ubuntu-2404-noble-amd64-v20241115": {"family": "ubuntu-2404-lts-amd64", "architecture": "X86_64", "diskSizeGb": "10",
			"creationTimestamp": "2024-11-15T00:00:00.000-08:00"},
		"ubuntu-os-cloud/ubuntu-2404-noble-arm64-v20241115": {"family": "ubuntu-2404-lts-arm64", "architecture": "ARM64", "diskSizeGb": "10",
			"creationTimestamp": "2024-11-15T00:00:00.000-08:00"},
		"windows-cloud/windows-server-2022-dc-v20241112": {"family": "windows-2022", "architecture": "X86_64", "diskSizeGb": "50",
			"licenses":          []string{"https://www.googleapis.com/compute/v1/projects/windows-cloud/global/licenses/windows-server-2022-dc"},
			"guestOsFeatures":   []map[string]string{{"type": "WINDOWS"}, {"type": "UEFI_COMPATIBLE"}},
			"creationTimestamp": "2024-11-12T00:00:00.000-08:00"},
		Project + "/eridian-agent-v3": {"architecture": "X86_64", "diskSizeGb": "20", "labels": map[string]string{ImageLabel: "1"},
			"description": "Eridian agent", "creationTimestamp": "2024-12-01T00:00:00.000-08:00"},
		Project + "/eridian-agent-v2": {"architecture": "X86_64", "diskSizeGb": "20", "labels": map[string]string{ImageLabel: "1"},
			"deprecated": map[string]string{"state": "OBSOLETE"}, "creationTimestamp": "2024-10-01T00:00:00.000-08:00"},
		Project + "/scratch-image": {"architecture": "X86_64", "diskSizeGb": "10", "creationTimestamp": "2024-09-01T00:00:00.000-08:00"},
	}
	subnets = map[string][]map[string]string{
		"regions/us-central1": {
			{"name": "default", "network": "https://www.googleapis.com/compute/v1/projects/" + Project + "/global/networks/default",
				"ipCidrRange": "10.128.0.0/20", "region": "https://www.googleapis.com/compute/v1/projects/" + Project + "/regions/us-central1"},
			{"name": "proxy-only", "network": "default", "ipCidrRange": "10.129.0.0/23", "purpose": "REGIONAL_MANAGED_PROXY",
				"region": "https://www.googleapis.com/compute/v1/projects/" + Project + "/regions/us-central1"},
		},
		"regions/europe-west4": {{"name": "edge-eu", "network": "projects/" + Project + "/global/networks/eridian",
			"ipCidrRange": "10.164.0.0/20", "region": "projects/" + Project + "/regions/europe-west4"}},
		"regions/us-east1": {{"name": "default", "network": "default", "ipCidrRange": "10.142.0.0/20",
			"region": "projects/" + Project + "/regions/us-east1"}},
	}
)

// init adds the latest image of every family of every public image
// project (and older or deprecated ones) to images.
func init() {
	add := func(project, name, family, arch, created string, extra map[string]any) {
		im := map[string]any{"family": family, "architecture": arch, "diskSizeGb": "10", "creationTimestamp": created}
		for k, v := range extra {
			im[k] = v
		}
		images[project+"/"+name] = im
	}
	dep := map[string]any{"deprecated": map[string]string{"state": "DEPRECATED"}}
	const nov, sep = "2024-11-12T00:00:00.000-08:00", "2024-09-01T00:00:00.000-07:00"
	// Older image of a current family, a deprecated family, LTS and non-LTS.
	add("ubuntu-os-cloud", "ubuntu-2404-noble-amd64-v20240901", "ubuntu-2404-lts-amd64", "X86_64", sep, nil)
	add("ubuntu-os-cloud", "ubuntu-2204-jammy-v20241112", "ubuntu-2204-lts", "X86_64", nov, nil)
	add("ubuntu-os-cloud", "ubuntu-minimal-2404-noble-amd64-v20241112", "ubuntu-minimal-2404-lts-amd64", "X86_64", nov, nil)
	add("ubuntu-os-cloud", "ubuntu-2410-oracular-amd64-v20241112", "ubuntu-2410-amd64", "X86_64", nov, nil)
	add("ubuntu-os-cloud", "ubuntu-1804-bionic-v20230601", "ubuntu-1804-lts", "X86_64", sep, dep)
	add("ubuntu-os-pro-cloud", "ubuntu-pro-2404-noble-amd64-v20241112", "ubuntu-pro-2404-lts-amd64", "X86_64", nov, nil)
	add("debian-cloud", "debian-12-bookworm-v20241112", "debian-12", "X86_64", nov, nil)
	add("debian-cloud", "debian-12-bookworm-arm64-v20241112", "debian-12-arm64", "ARM64", nov, nil)
	add("debian-cloud", "debian-10-buster-v20240611", "debian-10", "X86_64", sep, dep)
	add("rhel-cloud", "rhel-9-v20241112", "rhel-9", "X86_64", nov, nil)
	add("rhel-cloud", "rhel-9-arm64-v20241112", "rhel-9-arm64", "ARM64", nov, nil)
	add("rocky-linux-cloud", "rocky-linux-9-v20241112", "rocky-linux-9", "X86_64", nov, nil)
	add("rocky-linux-cloud", "rocky-linux-9-optimized-gcp-arm64-v20241112", "rocky-linux-9-optimized-gcp-arm64", "ARM64", nov, nil)
	add("almalinux-cloud", "almalinux-9-v20241112", "almalinux-9", "X86_64", nov, nil)
	add("suse-cloud", "sles-15-sp6-v20241112", "sles-15", "X86_64", nov, nil)
	add("opensuse-cloud", "opensuse-leap-15-6-v20241112", "opensuse-leap", "X86_64", nov, nil)
	win := func(name, family string, extra map[string]any) {
		m := map[string]any{"diskSizeGb": "50", "guestOsFeatures": []map[string]string{{"type": "WINDOWS"}},
			"licenses": []string{"https://www.googleapis.com/compute/v1/projects/windows-cloud/global/licenses/" + name}}
		for k, v := range extra {
			m[k] = v
		}
		add("windows-cloud", name, family, "X86_64", nov, m)
	}
	for _, y := range []string{"2016", "2019", "2025"} {
		win("windows-server-"+y+"-dc-v20241112", "windows-"+y, nil)
	}
	for _, y := range []string{"2016", "2019", "2022", "2025"} {
		win("windows-server-"+y+"-dc-core-v20241112", "windows-"+y+"-core", nil)
	}
	win("windows-server-2012-r2-dc-v20230414", "windows-2012-r2", nil) // not a supported Windows Server family
	// The project's own Debian-derived image (license from debian-cloud).
	images[Project+"/golden-debian"] = map[string]any{"architecture": "X86_64", "diskSizeGb": "10",
		"family": "golden", "creationTimestamp": "2024-12-02T00:00:00.000-08:00",
		"licenses": []string{"https://www.googleapis.com/compute/v1/projects/debian-cloud/global/licenses/debian-12-bookworm"}}
	images[PrivateProject+"/secret"] = map[string]any{"architecture": "X86_64"}
}

// SKU is a Cloud Billing Catalog SKU (prices as decimal USD strings, one
// tier each).
func SKU(desc, family, group, usage string, regions []string, unit string, prices ...string) map[string]any {
	var tiers []map[string]any
	for i, pr := range prices {
		units, frac, _ := strings.Cut(pr, ".")
		frac = (frac + "000000000")[:9]
		nanos, _ := strconv.ParseInt(frac, 10, 64)
		tiers = append(tiers, map[string]any{"startUsageAmount": i * 100,
			"unitPrice": map[string]any{"currencyCode": "USD", "units": units, "nanos": nanos}})
	}
	return map[string]any{"name": "services/" + ComputeServiceID + "/skus/" + fmt.Sprintf("%X", sha256.Sum256([]byte(desc)))[:14],
		"description": desc, "serviceRegions": regions,
		"category":    map[string]string{"serviceDisplayName": "Compute Engine", "resourceFamily": family, "resourceGroup": group, "usageType": usage},
		"pricingInfo": []map[string]any{{"pricingExpression": map[string]any{"usageUnit": unit, "tieredRates": tiers}}}}
}

var (
	// Americas and EMEA are SKU service regions.
	Americas = []string{"us-central1", "us-east1"}
	EMEA     = []string{"europe-west4"}
	// SKUs are the Compute Engine SKUs the billing catalog lists.
	SKUs = []map[string]any{
		SKU("E2 Instance Core running in Americas", "Compute", "CPU", "OnDemand", Americas, "h", "0", "0.02181159"),
		SKU("E2 Instance Ram running in Americas", "Compute", "RAM", "OnDemand", Americas, "GiBy.h", "0.00292353"),
		SKU("E2 Instance Core running in EMEA", "Compute", "CPU", "OnDemand", EMEA, "h", "0.024"),
		SKU("E2 Instance Ram running in EMEA", "Compute", "RAM", "OnDemand", EMEA, "GiBy.h", "0.0032"),
		SKU("N2 Instance Core running in Americas", "Compute", "CPU", "OnDemand", Americas, "h", "0.031611"),
		SKU("N2 Instance Ram running in Americas", "Compute", "RAM", "OnDemand", Americas, "GiBy.h", "0.004237"),
		SKU("N2 Instance Core running in EMEA", "Compute", "CPU", "OnDemand", EMEA, "h", "0.0348"),
		SKU("N2 Instance Ram running in EMEA", "Compute", "RAM", "OnDemand", EMEA, "GiBy.h", "0.00466"),
		SKU("Tau T2A Arm Instance Core running in Americas", "Compute", "CPU", "OnDemand", Americas, "h", "0.0275"),
		SKU("Tau T2A Arm Instance Ram running in Americas", "Compute", "RAM", "OnDemand", Americas, "GiBy.h", "0.0034"),
		// Not list prices of predefined on-demand machine types: ignored.
		SKU("Spot Preemptible E2 Instance Core running in Americas", "Compute", "CPU", "Preemptible", Americas, "h", "0.0001"),
		SKU("Commitment v1: E2 Cpu in Americas for 1 Year", "Compute", "CPU", "Commit1Yr", Americas, "h", "0.0001"),
		SKU("N2 Custom Instance Core running in Americas", "Compute", "CPU", "OnDemand", Americas, "h", "0.9"),
		SKU("N2 Sole Tenancy Instance Core running in Americas", "Compute", "CPU", "OnDemand", Americas, "h", "0.9"),
		SKU("Licensing Fee for Windows Server 2022 Datacenter Edition (CPU cost)", "License", "WindowsServer", "OnDemand", []string{"global"}, "h", "0.046"),
		SKU("Balanced PD Capacity in Americas", "Storage", "SSD", "OnDemand", Americas, "GiBy.mo", "0.1"),
		SKU("Balanced PD Capacity in Netherlands", "Storage", "SSD", "OnDemand", EMEA, "GiBy.mo", "0.11"),
		SKU("Regional Balanced PD Capacity in Americas", "Storage", "SSD", "OnDemand", Americas, "GiBy.mo", "0.2"),
		// GPU family: core + RAM + per-GPU price. A2 has no A100 GPU SKU here, so
		// a2 types stay unpriced rather than understated.
		SKU("G2 Instance Core running in Americas", "Compute", "CPU", "OnDemand", Americas, "h", "0.024"),
		SKU("G2 Instance Ram running in Americas", "Compute", "RAM", "OnDemand", Americas, "GiBy.h", "0.003"),
		SKU("Nvidia L4 GPU running in Americas", "Compute", "GPU", "OnDemand", Americas, "h", "0.56"),
		SKU("Nvidia L4 GPU attached to Spot Preemptible VMs running in Americas", "Compute", "GPU", "OnDemand", Americas, "h", "0.01"),
		SKU("A2 Instance Core running in Americas", "Compute", "CPU", "OnDemand", Americas, "h", "0.031"),
		SKU("A2 Instance Ram running in Americas", "Compute", "RAM", "OnDemand", Americas, "GiBy.h", "0.004"),
		SKU("Compute optimized Core running in Americas", "Compute", "CPU", "OnDemand", Americas, "h", "0.03398"),
		SKU("Compute optimized Ram running in Americas", "Compute", "RAM", "OnDemand", Americas, "GiBy.h", "0.00455"),
	}
	filterNameRe = regexp.MustCompile(`name = "([^"]+)"`)
)

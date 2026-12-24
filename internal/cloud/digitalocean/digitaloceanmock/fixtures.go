package digitaloceanmock

// Fixture catalog: three regions (sfo2 not accepting new Droplets), sizes
// with included disk and transfer (one GPU size, one size unavailable
// everywhere, one size listed for ams3 but missing from ams3's available
// sizes = sold out there), the public Linux distributions and one private
// snapshot tagged eridian-image, and VPCs. Shapes follow GET /v2/regions,
// /v2/sizes, /v2/images and /v2/vpcs.

// VPC UUIDs.
const (
	VPCDefaultNYC3 = "5a4981aa-9653-4bd1-bef5-d6bff52042e4"
	VPCPrivateNYC3 = "0d3176ad-41e0-4021-b831-0c5c45c60959"
	VPCDefaultAMS3 = "c140286f-e6ce-4131-8b7b-df4590ce8d6a"
)

// SnapshotID is the private snapshot image's ID.
const SnapshotID = 9001

// Regions is GET /v2/regions.
func Regions() []map[string]any {
	return []map[string]any{
		{"slug": "nyc3", "name": "New York 3", "available": true, "features": []any{"backups", "ipv6", "metadata", "install_agent"},
			"sizes": []any{"s-1vcpu-1gb", "s-2vcpu-4gb", "g-2vcpu-8gb", "gpu-h100x1-80gb"}},
		{"slug": "ams3", "name": "Amsterdam 3", "available": true, "features": []any{"backups", "ipv6", "metadata"},
			"sizes": []any{"s-1vcpu-1gb", "s-2vcpu-4gb"}},
		{"slug": "sfo2", "name": "San Francisco 2", "available": false, "features": []any{"backups", "metadata"},
			"sizes": []any{}},
	}
}

// Sizes is GET /v2/sizes.
func Sizes() []map[string]any {
	return []map[string]any{
		{"slug": "s-1vcpu-512mb-10gb", "memory": 512, "vcpus": 1, "disk": 10, "transfer": 0.5, "price_monthly": 4.0,
			"price_hourly": 0.00595, "regions": []any{"nyc3", "ams3"}, "available": false, "description": "Basic"},
		{"slug": "s-1vcpu-1gb", "memory": 1024, "vcpus": 1, "disk": 25, "transfer": 1.0, "price_monthly": 6.0,
			"price_hourly": 0.00893, "regions": []any{"nyc3", "ams3", "sfo2"}, "available": true, "description": "Basic"},
		{"slug": "s-2vcpu-4gb", "memory": 4096, "vcpus": 2, "disk": 80, "transfer": 4.0, "price_monthly": 24.0,
			"price_hourly": 0.03571, "regions": []any{"nyc3", "ams3"}, "available": true, "description": "Basic"},
		{"slug": "g-2vcpu-8gb", "memory": 8192, "vcpus": 2, "disk": 25, "transfer": 4.0, "price_monthly": 63.0,
			"price_hourly": 0.09375, "regions": []any{"nyc3", "ams3"}, "available": true, "description": "General Purpose"},
		{"slug": "gpu-h100x1-80gb", "memory": 245760, "vcpus": 20, "disk": 720, "transfer": 15.0, "price_monthly": 2522.16,
			"price_hourly": 3.39, "regions": []any{"nyc3"}, "available": true, "description": "GPU",
			"gpu_info": map[string]any{"count": 1, "model": "nvidia_h100", "vram": map[string]any{"amount": 80, "unit": "gib"}}},
	}
}

func distro(id int, slug, dist, name string, regions ...string) map[string]any {
	rs := make([]any, len(regions))
	for i, r := range regions {
		rs[i] = r
	}
	return map[string]any{"id": id, "slug": slug, "distribution": dist, "name": name, "public": true, "type": "base",
		"status": "available", "min_disk_size": 7, "size_gigabytes": 2.36, "regions": rs, "tags": []any{}}
}

// Images is GET /v2/images (public distributions and the account's own).
func Images() []map[string]any {
	all := []string{"nyc3", "ams3", "sfo2"}
	return []map[string]any{
		distro(1001, "ubuntu-24-04-x64", "Ubuntu", "24.04 (LTS) x64", all...),
		distro(1002, "ubuntu-22-04-x64", "Ubuntu", "22.04 (LTS) x64", all...),
		distro(1003, "debian-12-x64", "Debian", "12 x64", all...),
		distro(1004, "rockylinux-9-x64", "Rocky Linux", "9 x64", all...),
		distro(1005, "almalinux-9-x64", "AlmaLinux OS", "9 x64", all...),
		distro(1006, "fedora-41-x64", "Fedora", "41 x64", all...),
		distro(1007, "centos-stream-9-x64", "CentOS", "Stream 9 x64", all...),
		{"id": SnapshotID, "slug": nil, "distribution": "Ubuntu", "name": "eridian-golden-1.4.0", "public": false, "type": "snapshot",
			"status": "available", "min_disk_size": 25, "size_gigabytes": 3.1, "regions": []any{"nyc3"}, "tags": []any{"eridian-image"}},
	}
}

// VPCs is GET /v2/vpcs.
func VPCs() []map[string]any {
	return []map[string]any{
		{"id": VPCDefaultNYC3, "name": "default-nyc3", "region": "nyc3", "ip_range": "10.110.0.0/20", "default": true},
		{"id": VPCPrivateNYC3, "name": "eridian-private", "region": "nyc3", "ip_range": "10.120.0.0/20", "default": false},
		{"id": VPCDefaultAMS3, "name": "default-ams3", "region": "ams3", "ip_range": "10.130.0.0/20", "default": true},
	}
}

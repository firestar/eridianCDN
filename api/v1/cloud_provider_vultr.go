package v1

// Vultr (card B3, v49). Owned by B3: flip Built once the adapter
// (internal/cloud/vultr) is finished and wired in
// internal/roles/controller/cloud_vultr.go.
const vultrBuilt = false

func init() {
	registerCloudProvider(CloudProviderSpec{ID: CloudVultr, Label: "Vultr", Region: "region", Regions: "regions",
		CredentialKind: CredentialKindVultr, NewSecret: func() CloudSecret { return NewCloudTokenSecret(CloudVultr) },
		Built: vultrBuilt, order: 60,
		Caps: CloudProviderCaps{HostKey: HostKeyGenerated, IncludedDisk: true, IncludedTraffic: true, Currency: "USD",
			FirewallKind: CloudFirewallObject, FirewallLifetime: FirewallKept},
		FixedAddressHint: "a reserved IP attached to the instance"})
}

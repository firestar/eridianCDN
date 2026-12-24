package v1

// DigitalOcean (card B2, v49). Owned by B2: flip Built once the adapter
// (internal/cloud/digitalocean) is finished and wired in
// internal/roles/controller/cloud_digitalocean.go.
const digitaloceanBuilt = false

func init() {
	registerCloudProvider(CloudProviderSpec{ID: CloudDigitalOcean, Label: "DigitalOcean", Region: "region", Regions: "regions",
		CredentialKind: CredentialKindDigitalOcean, NewSecret: func() CloudSecret { return NewCloudTokenSecret(CloudDigitalOcean) },
		Built: digitaloceanBuilt, order: 50,
		Caps: CloudProviderCaps{HostKey: HostKeyGenerated, IncludedDisk: true, IncludedTraffic: true, Currency: "USD",
			FirewallKind: CloudFirewallObject, FirewallLifetime: FirewallKept},
		FixedAddressHint: "a reserved IP assigned to the Droplet"})
}

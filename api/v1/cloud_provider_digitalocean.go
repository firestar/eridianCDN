package v1

// DigitalOcean (card B2, v49). Owned by B2. The adapter is
// internal/cloud/digitalocean, wired in
// internal/roles/controller/cloud_digitalocean.go.
const digitaloceanBuilt = true

func init() {
	registerCloudProvider(CloudProviderSpec{ID: CloudDigitalOcean, Label: "DigitalOcean", Region: "region", Regions: "regions",
		CredentialKind: CredentialKindDigitalOcean, NewSecret: func() CloudSecret { return NewCloudTokenSecret(CloudDigitalOcean) },
		Built: digitaloceanBuilt, order: 50,
		Caps: CloudProviderCaps{HostKey: HostKeyGenerated, IncludedDisk: true, IncludedTraffic: true, Currency: "USD",
			FirewallKind: CloudFirewallObject, FirewallLifetime: FirewallKept},
		FixedAddressHint: "a reserved IP assigned to the Droplet"})
}

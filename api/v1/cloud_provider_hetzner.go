package v1

// Hetzner Cloud (card B1, v49). Owned by B1: flip Built once the adapter
// (internal/cloud/hetzner) is finished and wired in
// internal/roles/controller/cloud_hetzner.go.
const hetznerBuilt = false

func init() {
	registerCloudProvider(CloudProviderSpec{ID: CloudHetzner, Label: "Hetzner Cloud", Region: "location", Regions: "locations",
		CredentialKind: CredentialKindHetzner, NewSecret: func() CloudSecret { return NewCloudTokenSecret(CloudHetzner) },
		Built: hetznerBuilt, order: 40,
		Caps: CloudProviderCaps{HostKey: HostKeyGenerated, IncludedDisk: true, IncludedTraffic: true, Currency: "EUR",
			FirewallKind: CloudFirewallObject, FirewallLifetime: FirewallKept},
		FixedAddressHint: "a Primary IP kept when the server is deleted (auto_delete off), assigned to the server"})
}

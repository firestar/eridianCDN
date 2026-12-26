package v1

// Hetzner Cloud (card B1, v49): adapter internal/cloud/hetzner, wired in
// internal/roles/controller/cloud_hetzner.go. The fixed address hint
// follows the spec: a primary IP with auto_delete off stays when the
// server is deleted (docs/evidence/b1-hetzner).
const hetznerBuilt = true

func init() {
	registerCloudProvider(CloudProviderSpec{ID: CloudHetzner, Label: "Hetzner Cloud", Region: "location", Regions: "locations",
		CredentialKind: CredentialKindHetzner, NewSecret: func() CloudSecret { return NewCloudTokenSecret(CloudHetzner) },
		Built: hetznerBuilt, order: 40,
		Caps: CloudProviderCaps{HostKey: HostKeyGenerated, IncludedDisk: true, IncludedTraffic: true, Currency: "EUR",
			FirewallKind: CloudFirewallObject, FirewallLifetime: FirewallKept},
		FixedAddressHint: "a Primary IP kept when the server is deleted (auto_delete off), assigned to the server"})
}

package v1

// Akamai Linode (card B4, v49). Owned by B4: flip Built once the adapter
// (internal/cloud/linode) is finished and wired in
// internal/roles/controller/cloud_linode.go.
const linodeBuilt = false

func init() {
	registerCloudProvider(CloudProviderSpec{ID: CloudLinode, Label: "Akamai Linode", Region: "region", Regions: "regions",
		CredentialKind: CredentialKindLinode, NewSecret: func() CloudSecret { return NewCloudTokenSecret(CloudLinode) },
		Built: linodeBuilt, order: 70,
		Caps: CloudProviderCaps{HostKey: HostKeyGenerated, IncludedDisk: true, IncludedTraffic: true, Currency: "USD",
			FirewallKind: CloudFirewallObject, FirewallLifetime: FirewallKept},
		FixedAddressHint: "its own IPv4 address (a Linode keeps its address while it exists; use IP sharing or a reserved IP to move it)"})
}

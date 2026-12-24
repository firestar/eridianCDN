package v1

// Akamai Linode (card B4, v49): adapter internal/cloud/linode, wired in
// internal/roles/controller/cloud_linode.go.
//
// Caps from the evidence (docs/evidence/b4-linode/README.md): a Linode
// has one enabled Cloud Firewall, so every server gets its own firewall,
// deleted with the server (lifetime deleted_with_server); only reserved
// IPs are documented as static, so the fixed-address hint names them.
const linodeBuilt = true

func init() {
	registerCloudProvider(CloudProviderSpec{ID: CloudLinode, Label: "Akamai Linode", Region: "region", Regions: "regions",
		CredentialKind: CredentialKindLinode, NewSecret: func() CloudSecret { return NewCloudTokenSecret(CloudLinode) },
		Built: linodeBuilt, order: 70,
		Caps: CloudProviderCaps{HostKey: HostKeyGenerated, IncludedDisk: true, IncludedTraffic: true, Currency: "USD",
			FirewallKind: CloudFirewallObject, FirewallLifetime: FirewallDeletedWithServer},
		FixedAddressHint: "a reserved IPv4 address (Linode reserved IPs stay with the account; the address a Linode gets at creation is ephemeral)"})
}
